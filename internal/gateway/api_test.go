package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"pvc-gateway/internal/agent"
	"pvc-gateway/internal/auth"
	"pvc-gateway/internal/coordinator"
	"pvc-gateway/internal/indexer"
)

func TestUsersAndTokens(t *testing.T) { // T-AU-01
	u, err := ParseUsers([]byte(usersJSON))
	must(t, err)
	if a := u.Authenticate("tok-alice"); a == nil || a.Name != "alice" {
		t.Fatalf("alice: %+v", a)
	}
	for _, bad := range []string{"", "tok-alic", "tok-alicee", "TOK-ALICE", "x"} {
		if u.Authenticate(bad) != nil {
			t.Errorf("token %q must not authenticate", bad)
		}
	}
	a := u.Authenticate("tok-alice")
	if !a.Allows("team", "any", auth.PermWrite) || !a.Allows("team", "any", auth.PermRead) || a.Allows("other", "x", auth.PermRead) {
		t.Fatal("wildcard pvc grant")
	}
	b := u.Authenticate("tok-bob")
	if !b.Allows("team", "data", auth.PermRead) || b.Allows("team", "data", auth.PermWrite) || b.Allows("team", "other", auth.PermRead) {
		t.Fatal("exact read grant")
	}
	for _, bad := range []string{`{"users":[{"name":"x","token":"","grants":[]}]}`, `{"users":[{"name":"x","token":"t","grants":[{"namespace":"a","pvc":"b","perm":"root"}]}]}`,
		`{"users":[{"name":"x","token":"t"},{"name":"y","token":"t"}]}`, `not json`} {
		if _, err := ParseUsers([]byte(bad)); err == nil {
			t.Errorf("ParseUsers(%s) must fail", bad)
		}
	}
}

func TestAuthHTTP(t *testing.T) { // T-GW-02 / T-AU-02 / T-GW-09
	g := newGW(t)
	c, b := g.get("", "/pvcs")
	g.wantErr(401, "unauthorized", c, b)
	c, b = g.get("forged", "/pvcs")
	g.wantErr(401, "unauthorized", c, b)
	c, b = g.get("tok-alice", "/uid-1/files?path=/")
	if c != 200 {
		t.Fatalf("alice: %d %s", c, b)
	}
	c, b = g.get("tok-carol", "/uid-1/files?path=/") // T-GW-09: another namespace
	g.wantErr(403, "forbidden", c, b)
	c, b = g.get("tok-alice", "/uid-x/files?path=/")
	g.wantErr(403, "forbidden", c, b)
	c, b = g.get("tok-alice", "/nope/files?path=/")
	g.wantErr(404, "pvc_not_found", c, b)
	c, b, _ = g.call("tok-bob", "POST", base+"/uid-1/mkdir", map[string]string{"path": "/x"}) // T-AU-02: read-only user
	g.wantErr(403, "forbidden", c, b)
	c, b, _ = g.call("tok-bob", "POST", base+"/uid-1/uploads", map[string]any{"path": "/x", "size": 1})
	g.wantErr(403, "forbidden", c, b)
	c, b, _ = g.call("tok-bob", "DELETE", base+"/uid-1/files?path=/x", nil)
	g.wantErr(403, "forbidden", c, b)
	if c, _ := g.get("tok-bob", "/uid-1/stat?path=/"); c != 200 {
		t.Fatalf("bob may read: %d", c)
	}
	if n := g.r.count(coordinator.DemandLive); n != 1 { // only bob's stat
		t.Fatalf("denied requests must not reach the router: %d live resolves", n)
	}
	// the healthz endpoint needs no auth and touches no PVC
	before := len(g.r.calls)
	resp, err := http.Get(g.ts.URL + "/healthz")
	must(t, err)
	resp.Body.Close()
	if resp.StatusCode != 200 || len(g.r.calls) != before {
		t.Fatalf("healthz: %d", resp.StatusCode)
	}
}

func TestListPVCs(t *testing.T) { // T-GW-01
	g := newGW(t)
	dead := pvcInfo("uid-dead", "team", "old")
	dead.Access = coordinator.AccessDeleting
	g.r.setPVC(dead)
	ro := pvcInfo("uid-ro", "team", "models")
	ro.ReadOnly, ro.AccessModes, ro.Access = true, []string{"ReadOnlyMany"}, coordinator.AccessDormant
	g.r.setPVC(ro)
	must(t, g.ix.Register(indexer.Key{ClusterID: "c1", PVCUID: "uid-ro", PVUID: "pv-uid-ro"}))
	must(t, g.ix.Delete(indexer.Key{ClusterID: "c1", PVCUID: "uid-dead", PVUID: "pv-uid-dead"}))
	type item struct {
		UID, Namespace, Name, Access, Index string
		Capacity                            int64
		AccessModes                         []string
		ReadOnly                            bool
	}
	list := func(tok string) (out []item) {
		c, b := g.get(tok, "/pvcs")
		if c != 200 {
			t.Fatalf("%d %s", c, b)
		}
		must(t, json.Unmarshal(b, &out))
		return
	}
	uids := func(is []item) (u []string) {
		for _, i := range is {
			u = append(u, i.UID)
		}
		slices.Sort(u)
		return
	}
	if got := uids(list("tok-alice")); !slices.Equal(got, []string{"uid-1", "uid-ro"}) {
		t.Fatalf("alice sees %v (no other namespace, no tombstones)", got)
	}
	if got := uids(list("tok-bob")); !slices.Equal(got, []string{"uid-1"}) {
		t.Fatalf("bob sees %v", got)
	}
	if got := uids(list("tok-carol")); !slices.Equal(got, []string{"uid-x"}) {
		t.Fatalf("carol sees %v", got)
	}
	for _, i := range list("tok-alice") {
		if i.UID == "uid-ro" && (!i.ReadOnly || i.Access != "Dormant" || i.Index != "Uninitialized" || i.Capacity != 1<<30 || i.AccessModes[0] != "ReadOnlyMany") {
			t.Fatalf("item %+v", i)
		}
	}
	g.page("tok-alice", "path=/") // builds the index
	for _, i := range list("tok-alice") {
		if i.UID == "uid-1" && i.Index != "Ready" {
			t.Fatalf("index state %+v", i)
		}
	}
	if c, b := g.get("tok-alice", "/pvcs"); !strings.HasPrefix(strings.TrimSpace(string(b)), "[") || c != 200 {
		t.Fatal("must be a JSON array")
	}
}

func TestConsistency(t *testing.T) { // T-GW-03
	g := newGW(t)
	g.put("d/a.txt", "a")
	g.put("d/b.txt", "b")
	p := g.page("tok-alice", "path=/d&consistency=index-only")
	if p.Status != indexer.StatusIndexMiss || p.Coverage != indexer.CoverageUnindexed || p.Entries == nil || len(p.Entries) != 0 {
		t.Fatalf("index-only on unindexed dir: %+v", p.Page)
	}
	if g.r.count(coordinator.DemandScan)+g.r.count(coordinator.DemandLive) != 0 {
		t.Fatal("index-only must never resolve a live route")
	}
	p = g.page("tok-alice", "path=/d") // default prefer-index: scans on miss
	if p.Status != indexer.StatusOK || !slices.Equal(names(p.Entries), []string{"a.txt", "b.txt"}) || !p.FilesystemAvailable || p.Epoch != "e1" {
		t.Fatalf("prefer-index miss: %+v", p)
	}
	g.put("d/c.txt", "c")
	p = g.page("tok-alice", "path=/d&consistency=prefer-index")
	if p.Source != indexer.SourceIndex || len(p.Entries) != 2 {
		t.Fatalf("prefer-index must serve the stale index: %+v", p.Page)
	}
	p = g.page("tok-alice", "path=/d&consistency=live")
	if p.Source != indexer.SourceLive || len(p.Entries) != 3 {
		t.Fatalf("live must rescan: %+v", p.Page)
	}
	p = g.page("tok-alice", "path=/d&consistency=index-only")
	if p.Source != indexer.SourceIndex || len(p.Entries) != 3 {
		t.Fatalf("index-only after rescan: %+v", p.Page)
	}
	c, b := g.get("tok-alice", "/uid-1/files?path=/d&consistency=bogus")
	g.wantErr(400, "bad_request", c, b)
	if g.r.relCalls == 0 || g.r.acquired != g.r.released {
		t.Fatalf("every live use must release its lease and demand: acquired=%d released=%d rel=%d", g.r.acquired, g.r.released, g.r.relCalls)
	}
}

func TestWaitingForMount(t *testing.T) { // T-GW-03 / R-F03
	g := newGW(t)
	g.r.resolve = func(_ string, d coordinator.Demand) (coordinator.Route, error) {
		if d == coordinator.DemandBrowse {
			return coordinator.Route{}, coordinator.ErrNoRoute
		}
		return coordinator.Route{}, fmt.Errorf("%w: AgentStarting", coordinator.ErrWaiting)
	}
	p := g.page("tok-alice", "path=/")
	if p.Status != "WaitingForMount" || p.Coverage != indexer.CoverageUnindexed || p.Entries == nil || len(p.Entries) != 0 || p.FilesystemAvailable {
		t.Fatalf("%+v", p)
	}
	g.r.resolve = func(string, coordinator.Demand) (coordinator.Route, error) {
		return coordinator.Route{}, coordinator.ErrQuota
	}
	if p := g.page("tok-alice", "path=/"); p.Status != "WaitingForMount" {
		t.Fatalf("quota must also read as waiting: %+v", p)
	}
	g.r.resolve = func(string, coordinator.Demand) (coordinator.Route, error) {
		return coordinator.Route{}, coordinator.ErrDeleting
	}
	c, b := g.get("tok-alice", "/uid-1/files?path=/&consistency=live")
	g.wantErr(410, "pvc_deleted", c, b)
}

func TestIndexOnlyWhenOffline(t *testing.T) { // T-GW-04
	g := newGW(t)
	g.put("d/a.txt", "a")
	g.page("tok-alice", "path=/d")
	g.r.resolve = func(string, coordinator.Demand) (coordinator.Route, error) {
		return coordinator.Route{}, coordinator.ErrNoRoute
	}
	liveBefore := g.r.count(coordinator.DemandLive) + g.r.count(coordinator.DemandScan)
	p := g.page("tok-alice", "path=/d&consistency=index-only")
	if p.Status != indexer.StatusOK || p.Source != indexer.SourceIndex || p.FilesystemAvailable || len(p.Entries) != 1 {
		t.Fatalf("%+v", p)
	}
	if g.r.count(coordinator.DemandLive)+g.r.count(coordinator.DemandScan) != liveBefore {
		t.Fatal("offline index-only must not request a live route")
	}
}

func TestPaginationAndCursors(t *testing.T) { // R-F04 / T-GW-08 (cursor side)
	g := newGW(t)
	for i := range 5 {
		g.put(fmt.Sprintf("d/f%d", i), "x")
	}
	p := g.page("tok-alice", "path=/d&limit=2")
	if len(p.Entries) != 2 || !p.HasMore || p.NextCursor == "" {
		t.Fatalf("%+v", p.Page)
	}
	p2 := g.page("tok-alice", "path=/d&limit=2&cursor="+p.NextCursor)
	if !slices.Equal(names(p2.Entries), []string{"f2", "f3"}) {
		t.Fatalf("page 2: %v", names(p2.Entries))
	}
	c, b := g.get("tok-bob", "/uid-1/files?path=/d&limit=2&cursor="+p.NextCursor) // scope is user+perm
	g.wantErr(400, "cursor_invalid", c, b)
	c, b = g.get("tok-alice", "/uid-1/files?path=/d&cursor=garbage")
	g.wantErr(400, "cursor_invalid", c, b)
	// the same cursor under a re-created PVC (new UID) is invalid
	g.r.setPVC(pvcInfo("uid-2", "team", "data"))
	must(t, g.ix.Register(indexer.Key{ClusterID: "c1", PVCUID: "uid-2", PVUID: "pv-uid-2"}))
	c, b = g.get("tok-alice", "/uid-2/files?path=/d&limit=2&cursor="+p.NextCursor)
	g.wantErr(400, "cursor_invalid", c, b)
	// a write bumps the directory revision: the old cursor expires
	c, _, _ = g.call("tok-alice", "POST", base+"/uid-1/mkdir", map[string]string{"path": "/d/new"})
	if c != 200 {
		t.Fatal(c)
	}
	c, b = g.get("tok-alice", "/uid-1/files?path=/d&limit=2&cursor="+p.NextCursor)
	g.wantErr(410, "cursor_expired", c, b)
	g.clk.advance(2 * time.Minute) // TTL
	p = g.page("tok-alice", "path=/d&limit=2")
	c, b = g.get("tok-alice", "/uid-1/files?path=/d&limit=2&cursor="+p.NextCursor)
	if c != 200 {
		t.Fatalf("fresh cursor: %d %s", c, b)
	}
}

func TestStatSearchRefresh(t *testing.T) { // R-F05 / R-F08 / R-F09
	g := newGW(t)
	g.put("docs/Report.pdf", "12345")
	c, b := g.get("tok-alice", "/uid-1/stat?path=/docs/Report.pdf")
	var e indexer.Entry
	must(t, json.Unmarshal(b, &e))
	if c != 200 || e.Name != "Report.pdf" || e.Size != 5 || e.Type != indexer.TypeFile {
		t.Fatalf("%d %s", c, b)
	}
	c, b = g.get("tok-alice", "/uid-1/stat?path=/nope")
	g.wantErr(404, "not_found", c, b)
	c, b = g.get("tok-alice", "/uid-1/stat?path=/a/../../x")
	g.wantErr(400, "invalid_path", c, b)

	var sp indexer.SearchPage
	c, b = g.get("tok-alice", "/uid-1/index/search?path=/&q=report")
	must(t, json.Unmarshal(b, &sp))
	if c != 200 || sp.Coverage != indexer.CoverageUnindexed || len(sp.Hits) != 0 || sp.Hits == nil {
		t.Fatalf("unindexed search must say Unindexed, not 'no result': %d %s", c, b)
	}
	g.page("tok-alice", "path=/")
	g.page("tok-alice", "path=/docs")
	c, b = g.get("tok-alice", "/uid-1/index/search?path=/&q=report")
	must(t, json.Unmarshal(b, &sp))
	if c != 200 || sp.Coverage != indexer.CoverageComplete || len(sp.Hits) != 1 || sp.Hits[0].Path != "/docs/Report.pdf" {
		t.Fatalf("%s", b)
	}
	g.put("docs/other.txt", "x")
	if st, b, _ := g.call("tok-alice", "POST", base+"/uid-1/index/refresh", map[string]string{"path": "/docs"}); st != 204 {
		t.Fatalf("refresh: %d %s", st, b)
	}
	if p := g.page("tok-alice", "path=/docs&consistency=index-only"); len(p.Entries) != 2 {
		t.Fatalf("refresh must rescan: %v", names(p.Entries))
	}
}

func TestWriteOpsUpdateIndex(t *testing.T) { // R-F07 / T-IX-06
	g := newGW(t)
	g.put("d/a.txt", "a")
	g.page("tok-alice", "path=/")
	g.page("tok-alice", "path=/d")
	rev := g.page("tok-alice", "path=/d&consistency=index-only").Revision
	c, b, _ := g.call("tok-alice", "POST", base+"/uid-1/mkdir", map[string]string{"path": "/d/sub"})
	var e indexer.Entry
	must(t, json.Unmarshal(b, &e))
	if c != 200 || e.Name != "sub" || e.Type != indexer.TypeDir {
		t.Fatalf("mkdir: %d %s", c, b)
	}
	c, b, _ = g.call("tok-alice", "POST", base+"/uid-1/mkdir", map[string]string{"path": "/d/sub"})
	g.wantErr(409, "exists", c, b)
	c, b, _ = g.call("tok-alice", "POST", base+"/uid-1/rename", map[string]string{"from": "/d/a.txt", "to": "/d/b.txt"})
	if c != 200 {
		t.Fatalf("rename: %d %s", c, b)
	}
	c, b, _ = g.call("tok-alice", "POST", base+"/uid-1/rename", map[string]string{"from": "/d/b.txt", "to": "/d/sub"})
	g.wantErr(409, "exists", c, b)
	c, b, _ = g.call("tok-alice", "POST", base+"/uid-1/rename", map[string]string{"from": "/d/zzz", "to": "/d/y"})
	g.wantErr(404, "not_found", c, b)
	p := g.page("tok-alice", "path=/d&consistency=index-only")
	if !slices.Equal(names(p.Entries), []string{"sub", "b.txt"}) || p.Revision <= rev {
		t.Fatalf("index after mkdir+rename: %v rev %d->%d", names(p.Entries), rev, p.Revision)
	}
	c, b, _ = g.call("tok-alice", "DELETE", base+"/uid-1/files?path=/d/sub&recursive=true", nil)
	if c != 204 {
		t.Fatalf("delete: %d %s", c, b)
	}
	if p := g.page("tok-alice", "path=/d&consistency=index-only"); !slices.Equal(names(p.Entries), []string{"b.txt"}) {
		t.Fatalf("index after delete: %v", names(p.Entries))
	}
	c, b, _ = g.call("tok-alice", "DELETE", base+"/uid-1/files?path=/d/sub&recursive=true", nil)
	if c != 204 && c != 404 {
		t.Fatalf("second delete: %d", c)
	}
	// writes to an unindexed directory succeed and leave the index alone (T-IX-07 semantics: index trouble never fails the API)
	c, _, _ = g.call("tok-alice", "POST", base+"/uid-1/mkdir", map[string]string{"path": "/unindexed"})
	if c != 200 {
		t.Fatal(c)
	}
	c, b, _ = g.call("tok-alice", "POST", base+"/uid-1/mkdir", map[string]string{"path": "/"})
	g.wantErr(400, "invalid_path", c, b)
	c, b, _ = g.call("tok-alice", "POST", base+"/uid-1/mkdir", `not json`)
	g.wantErr(400, "bad_request", c, b)
}

func TestWriteErrorMapping(t *testing.T) { // R-F07, error codes of docs/api.md
	g := newGW(t)
	ro := pvcInfo("uid-1", "team", "data")
	ro.ReadOnly, ro.AccessModes = true, []string{"ReadOnlyMany"}
	g.r.setPVC(ro)
	c, b, _ := g.call("tok-alice", "POST", base+"/uid-1/mkdir", map[string]string{"path": "/x"})
	g.wantErr(423, "read_only", c, b)
	g.r.setPVC(pvcInfo("uid-1", "team", "data"))

	for name, tc := range map[string]struct {
		err    error
		status int
		code   string
	}{
		"waiting":     {fmt.Errorf("%w: AgentStarting", coordinator.ErrWaiting), 503, "waiting_for_mount"},
		"quota":       {coordinator.ErrQuota, 503, "waiting_for_mount"},
		"unavailable": {coordinator.ErrUnavailable, 503, "unavailable"},
		"deleting":    {coordinator.ErrDeleting, 410, "pvc_deleted"},
		"notfound":    {coordinator.ErrNotFound, 404, "pvc_not_found"},
		"block":       {coordinator.ErrBlockVolume, 400, "block_volume"},
	} {
		g.r.resolve = func(string, coordinator.Demand) (coordinator.Route, error) { return coordinator.Route{}, tc.err }
		c, b, _ := g.call("tok-alice", "POST", base+"/uid-1/mkdir", map[string]string{"path": "/y"})
		t.Run(name, func(t *testing.T) { g.wantErr(tc.status, tc.code, c, b) })
	}
	g.r.resolve = nil

	// agent-side failures keep their meaning
	srv := &agent.Server{Ops: failOps{err: agent.ErrQuarantined}, Volumes: func(string) (agent.Volume, bool) { return agent.Volume{UID: "uid-1"}, true }, Tokens: auth.Signer{Secret: secret}}
	g.r.mu.Lock()
	g.r.route.Addr = serve(t, srv.Handler())
	g.r.mu.Unlock()
	c, b, _ = g.call("tok-alice", "POST", base+"/uid-1/mkdir", map[string]string{"path": "/z"})
	g.wantErr(503, "quarantined", c, b)
	srv.Ops = failOps{err: agent.ErrTimeout}
	c, b, _ = g.call("tok-alice", "POST", base+"/uid-1/mkdir", map[string]string{"path": "/z"})
	g.wantErr(503, "timeout", c, b)
}

func TestIdempotencyKey(t *testing.T) { // T-GW-07
	g := newGW(t)
	mk := func(user, key, path string) (int, []byte) {
		c, b, _ := g.call(user, "POST", base+"/uid-1/mkdir", map[string]string{"path": path}, "Idempotency-Key", key)
		return c, b
	}
	c1, b1 := mk("tok-alice", "k1", "/a")
	c2, b2 := mk("tok-alice", "k1", "/a")
	if c1 != 200 || c2 != 200 || string(b1) != string(b2) {
		t.Fatalf("replay must return the first result: %d %s / %d %s", c1, b1, c2, b2)
	}
	c3, b3, _ := g.call("tok-alice", "POST", base+"/uid-1/mkdir", map[string]string{"path": "/a"})
	g.wantErr(409, "exists", c3, b3) // without a key the second call really executes
	// a failed first attempt is replayed as failed, too
	c4, _ := mk("tok-alice", "k2", "/a")
	c5, _ := mk("tok-alice", "k2", "/a")
	if c4 != 409 || c5 != 409 {
		t.Fatalf("%d %d", c4, c5)
	}
	// keys are per user: bob has no write access, alice's key is not his
	c6, b6, _ := g.call("tok-bob", "POST", base+"/uid-1/mkdir", map[string]string{"path": "/a"}, "Idempotency-Key", "k1")
	g.wantErr(403, "forbidden", c6, b6)
	// the same key for a different request is refused instead of replaying the wrong result
	c7, b7 := mk("tok-alice", "k1", "/other")
	g.wantErr(422, "idempotency_key_reuse", c7, b7)
	// removal runs once, too
	g.put("f.txt", "x")
	d := func() int {
		c, _, _ := g.call("tok-alice", "DELETE", base+"/uid-1/files?path=/f.txt", nil, "Idempotency-Key", "del-1")
		return c
	}
	if d() != 204 || d() != 204 {
		t.Fatal("delete replay")
	}
	// transient failures are not cached
	g.r.resolve = func(string, coordinator.Demand) (coordinator.Route, error) {
		return coordinator.Route{}, coordinator.ErrWaiting
	}
	if c, _ := mk("tok-alice", "k3", "/w"); c != 503 {
		t.Fatal(c)
	}
	g.r.resolve = nil
	if c, _ := mk("tok-alice", "k3", "/w"); c != 200 {
		t.Fatalf("retry after a 503 must execute: %d", c)
	}
	// entries expire
	g.clk.advance(11 * time.Minute)
	if c, _ := mk("tok-alice", "k3", "/w"); c != 409 {
		t.Fatalf("expired key executes again: %d", c)
	}
}

func TestIdempotencyCapacityIsBounded(t *testing.T) { // T-GW-07
	g := newGW(t, func(c *Config) { c.IdempotencyMax = 8 })
	for i := range 40 {
		c, _, _ := g.call("tok-alice", "POST", base+"/uid-1/mkdir", map[string]string{"path": fmt.Sprintf("/d%d", i)}, "Idempotency-Key", fmt.Sprintf("k%d", i))
		if c != 200 {
			t.Fatal(c)
		}
	}
	if n := g.srv.idem.len(); n > 8 {
		t.Fatalf("cache grew to %d", n)
	}
}

func TestNodeMountsEndpoint(t *testing.T) { // R-F10 internal API, T-AU-03
	nodes := &fakeNodes{reply: []coordinator.ResolvedMount{{PVCUID: "uid-1", MountPath: "/m/1", ReadOnly: true}}}
	g := newGW(t, func(c *Config) { c.Nodes = nodes })
	sg := auth.Signer{Secret: secret}
	tok := func(uid, perm string, exp time.Time) string {
		s, err := sg.Sign(auth.AgentClaims{UID: uid, Perm: perm, Exp: exp.Unix()})
		must(t, err)
		return s
	}
	body := agent.MountReport{Addr: "198.51.100.2:8090", Mounts: []agent.MountInfo{{PodUID: "p1", VolumeName: "pv-1", MountID: 7, MountPath: "/m/1", ReadOnly: false}}}
	post := func(token string, node string) (int, []byte) {
		c, b, _ := g.call(token, "POST", "/internal/v1/nodes/"+node+"/mounts", body)
		return c, b
	}
	exp := time.Now().Add(time.Minute)
	c, b := post(tok("node:n1", auth.PermReport, exp), "n1")
	var reply agent.MountReply
	must(t, json.Unmarshal(b, &reply))
	if c != 200 || len(reply.Volumes) != 1 || reply.Volumes[0] != (agent.ServedVolume{UID: "uid-1", MountPath: "/m/1", ReadOnly: true}) {
		t.Fatalf("%d %s", c, b)
	}
	if nodes.node != "n1" || nodes.addr != "198.51.100.2:8090" || len(nodes.mounts) != 1 || nodes.mounts[0] != (coordinator.NodeMount{PodUID: "p1", VolumeName: "pv-1", MountID: 7, MountPath: "/m/1"}) {
		t.Fatalf("ReportMounts got %+v", nodes)
	}
	for name, tc := range map[string]struct {
		tok  string
		node string
		code int
	}{
		"none":         {"", "n1", 401},
		"user token":   {"tok-alice", "n1", 401},
		"expired":      {tok("node:n1", auth.PermReport, time.Now().Add(-time.Minute)), "n1", 401},
		"other node":   {tok("node:n2", auth.PermReport, exp), "n1", 403},
		"wrong perm":   {tok("node:n1", auth.PermRead, exp), "n1", 403},
		"volume token": {tok("uid-1", auth.PermReport, exp), "n1", 403},
	} {
		if c, b := post(tc.tok, tc.node); c != tc.code {
			t.Errorf("%s: %d %s", name, c, b)
		}
	}
	local := newGW(t) // local mode: the endpoint does not exist
	if c, _, _ := local.call(tok("node:n1", auth.PermReport, exp), "POST", "/internal/v1/nodes/n1/mounts", body); c != 404 {
		t.Fatalf("local mode must not register the internal endpoint: %d", c)
	}
}

type fakeNodes struct {
	node, addr string
	mounts     []coordinator.NodeMount
	reply      []coordinator.ResolvedMount
}

func (f *fakeNodes) ReportMounts(node, addr string, m []coordinator.NodeMount) {
	f.node, f.addr, f.mounts = node, addr, m
}
func (f *fakeNodes) ResolvedMounts(string) []coordinator.ResolvedMount { return f.reply }

type failOps struct {
	agent.LocalFS
	err error
}

func (f failOps) Mkdir(agent.Volume, string) error { return f.err }

var _ = context.Background

func TestMountChangedIsRetryable503(t *testing.T) { // L3-PS-05 (gateway mapping)
	if st, code := classify(fmt.Errorf("wrapped: %w", agent.ErrMountChanged)); st != 503 || code != "mount_changed" {
		t.Fatalf("%d %s", st, code)
	}
	g := newGW(t)
	srv := &agent.Server{Ops: failOps{err: agent.ErrMountChanged}, Volumes: func(string) (agent.Volume, bool) { return agent.Volume{UID: "uid-1"}, true }, Tokens: auth.Signer{Secret: secret}}
	g.r.mu.Lock()
	g.r.route.Addr = serve(t, srv.Handler())
	g.r.mu.Unlock()
	c, b, _ := g.call("tok-alice", "POST", base+"/uid-1/mkdir", map[string]string{"path": "/z"})
	g.wantErr(503, "mount_changed", c, b)
}
