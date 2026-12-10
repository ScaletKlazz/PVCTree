package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"pvc-gateway/internal/agent"
	"pvc-gateway/internal/auth"
	"pvc-gateway/internal/coordinator"
	"pvc-gateway/internal/indexer"
)

var secret = []byte("0123456789abcdef-agent")

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time          { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) advance(d time.Duration) { c.mu.Lock(); defer c.mu.Unlock(); c.t = c.t.Add(d) }
func (c *clock) sleep(ctx context.Context, d time.Duration) error {
	c.advance(d)
	return ctx.Err()
}

// fakeRouter implements Router with scriptable results.
type fakeRouter struct {
	mu        sync.Mutex
	pvcs      map[string]coordinator.PVCInfo
	route     coordinator.Route
	resolve   func(uid string, d coordinator.Demand) (coordinator.Route, error)
	calls     []coordinator.Demand
	acquired  int
	released  int
	relCalls  int
	consumers func(uid string) ([]coordinator.Task, error)
	demand    int // open live demands, counted like the coordinator: a successful live Resolve opens one, Release closes one
	maxDemand int
}

func (f *fakeRouter) PVCs() (out []coordinator.PVCInfo) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.pvcs {
		out = append(out, p)
	}
	return
}
func (f *fakeRouter) PVC(uid string) (coordinator.PVCInfo, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.pvcs[uid]
	return p, ok
}
func (f *fakeRouter) Resolve(_ context.Context, uid string, d coordinator.Demand) (coordinator.Route, error) {
	f.mu.Lock()
	f.calls = append(f.calls, d)
	h := f.resolve
	r := f.route
	f.mu.Unlock()
	var rt coordinator.Route
	var err error
	if h != nil {
		rt, err = h(uid, d)
	} else {
		r.PVCUID = uid
		rt = r
	}
	if err == nil && d != coordinator.DemandBrowse {
		f.mu.Lock()
		f.demand++
		f.maxDemand = max(f.maxDemand, f.demand)
		f.mu.Unlock()
	}
	return rt, err
}
func (f *fakeRouter) openDemand() int { f.mu.Lock(); defer f.mu.Unlock(); return f.demand }
func (f *fakeRouter) Release(string) {
	f.mu.Lock()
	f.relCalls++
	if f.demand > 0 {
		f.demand--
	}
	f.mu.Unlock()
}
func (f *fakeRouter) TokenSecretFor(coordinator.Route) []byte { return secret }
func (f *fakeRouter) Acquire(coordinator.Route) *coordinator.Lease {
	f.mu.Lock()
	f.acquired++
	f.mu.Unlock()
	return coordinator.NewLease(func() { f.mu.Lock(); f.released++; f.mu.Unlock() })
}
func (f *fakeRouter) count(d coordinator.Demand) (n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		if c == d {
			n++
		}
	}
	return
}
func (f *fakeRouter) setPVC(p coordinator.PVCInfo) { f.mu.Lock(); f.pvcs[p.UID] = p; f.mu.Unlock() }

const usersJSON = `{"users": [
 {"name": "alice", "token": "tok-alice", "grants": [{"namespace": "team", "pvc": "*", "perm": "write"}]},
 {"name": "bob",   "token": "tok-bob",   "grants": [{"namespace": "team", "pvc": "data", "perm": "read"}]},
 {"name": "carol", "token": "tok-carol", "grants": [{"namespace": "other", "pvc": "*", "perm": "write"}]}
]}`

type gw struct {
	t       testing.TB
	ts      *httptest.Server
	agent   *httptest.Server
	r       *fakeRouter
	clk     *clock
	ix      *indexer.Indexer
	srv     *Server
	vol     string
	cfg     Config
	cutters []*cutter
}

func pvcInfo(uid, ns, name string) coordinator.PVCInfo {
	return coordinator.PVCInfo{UID: uid, PVUID: "pv-" + uid, PVName: "pv-1", Namespace: ns, Name: name, Capacity: 1 << 30,
		AccessModes: []string{"ReadWriteMany"}, Access: coordinator.AccessNodeServing, Policy: coordinator.DefaultPolicy()}
}

func newGW(t testing.TB, mut ...func(*Config)) *gw {
	t.Helper()
	g := &gw{t: t, clk: &clock{t: time.Now()}, vol: t.TempDir()}
	v := agent.Volume{UID: "uid-1", Path: g.vol}
	as := &agent.Server{Ops: agent.LocalFS{}, Volumes: func(uid string) (agent.Volume, bool) {
		if uid == "uid-1" || uid == "uid-2" || uid == "uid-3" { // uid-2/3: more PVCs on the same storage
			v2 := v
			v2.UID = uid
			return v2, true
		}
		return v, false
	}, Tokens: auth.Signer{Secret: secret}, ScanBatch: 100}
	g.agent = httptest.NewServer(as.Handler())
	t.Cleanup(g.agent.Close)
	g.r = &fakeRouter{pvcs: map[string]coordinator.PVCInfo{"uid-1": pvcInfo("uid-1", "team", "data"), "uid-x": pvcInfo("uid-x", "other", "secret")}}
	g.r.route = coordinator.Route{Namespace: "team", Name: "data", Addr: strings.TrimPrefix(g.agent.URL, "http://"), Gen: 1, Source: coordinator.SourceWorkload}
	users, err := ParseUsers([]byte(usersJSON))
	if err != nil {
		t.Fatal(err)
	}
	ag := NewAgents(g.r, nil, g.clk.Now)
	g.ix = indexer.New(indexer.Config{Epoch: "e1", CursorSecret: secret, Now: g.clk.Now, MaxBytes: 1 << 30, MaxBytesPerPVC: 1 << 29, MaxEntriesPerPVC: 1_000_000}, ag)
	for _, p := range g.r.PVCs() {
		must(t, g.ix.Register(indexer.Key{ClusterID: "c1", PVCUID: p.UID, PVUID: p.PVUID}))
	}
	g.cfg = Config{Router: g.r, Users: users, Indexer: g.ix, Agents: ag, ClusterID: "c1", AgentSecret: secret, CursorSecret: secret,
		Now: g.clk.Now, Sleep: g.clk.sleep, ResumeWait: time.Minute, MaxResumes: 3, MaxTransfers: 64, MaxTransfersPerPVC: 8}
	for _, m := range mut {
		m(&g.cfg)
	}
	g.srv = New(g.cfg)
	g.ts = httptest.NewServer(g.srv.Handler())
	t.Cleanup(g.ts.Close)
	return g
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (g *gw) put(rel, data string) {
	g.t.Helper()
	p := filepath.Join(g.vol, filepath.FromSlash(rel))
	must(g.t, os.MkdirAll(filepath.Dir(p), 0o755))
	must(g.t, os.WriteFile(p, []byte(data), 0o644))
}

const base = "/api/v1/pvc-files"

// call sends one request; body may be nil, []byte, string, io.Reader or a JSON-marshalled value.
func (g *gw) call(tok, method, path string, body any, hdr ...string) (int, []byte, http.Header) {
	g.t.Helper()
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case []byte:
		rd = bytes.NewReader(b)
	case string:
		rd = strings.NewReader(b)
	case io.Reader:
		rd = b
	default:
		j, _ := json.Marshal(b)
		rd = bytes.NewReader(j)
	}
	req, err := http.NewRequest(method, g.ts.URL+path, rd)
	must(g.t, err)
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	must(g.t, err)
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b, resp.Header
}

func (g *gw) get(tok, path string) (int, []byte) {
	g.t.Helper()
	c, b, _ := g.call(tok, "GET", base+path, nil)
	return c, b
}

type errBody struct{ Code, Message string }

func (g *gw) wantErr(code int, name string, gotCode int, body []byte) {
	g.t.Helper()
	var e errBody
	_ = json.Unmarshal(body, &e)
	if gotCode != code || e.Code != name {
		g.t.Fatalf("want %d %s, got %d %s", code, name, gotCode, body)
	}
}

type pageResp struct {
	indexer.Page
	FilesystemAvailable bool `json:"filesystemAvailable"`
}

func (g *gw) page(tok, q string) pageResp {
	g.t.Helper()
	c, b := g.get(tok, "/uid-1/files?"+q)
	if c != 200 {
		g.t.Fatalf("files %s: %d %s", q, c, b)
	}
	var p pageResp
	must(g.t, json.Unmarshal(b, &p))
	return p
}

func names(es []indexer.Entry) (out []string) {
	for _, e := range es {
		out = append(out, e.Name)
	}
	return
}

func (u *Users) mustAdd(t *testing.T, name, token, ns, pvc, perm string) {
	t.Helper()
	if err := u.add(User{Name: name, Token: token, Grants: []Grant{{Namespace: ns, PVC: pvc, Perm: perm}}}); err != nil {
		t.Fatal(err)
	}
}

func (f *fakeRouter) Consumers(_ context.Context, uid string) ([]coordinator.Task, error) {
	f.mu.Lock()
	h := f.consumers
	f.mu.Unlock()
	if h == nil {
		return nil, nil
	}
	return h(uid)
}
