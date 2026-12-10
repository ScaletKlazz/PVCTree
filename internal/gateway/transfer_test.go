package gateway

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"pvc-gateway/internal/coordinator"
	"pvc-gateway/internal/indexer"
)

func sha(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

type upSession struct {
	UploadID string `json:"uploadId"`
	Path     string `json:"path"`
	Size     int64  `json:"size"`
	PartSize int64  `json:"partSize"`
	Parts    []int  `json:"parts"`
}

func (g *gw) createUpload(tok, uid, path string, size, partSize int64) (int, upSession, []byte) {
	g.t.Helper()
	c, b, _ := g.call(tok, "POST", base+"/"+uid+"/uploads", map[string]any{"path": path, "size": size, "partSize": partSize})
	var s upSession
	_ = json.Unmarshal(b, &s)
	return c, s, b
}

func (g *gw) putPart(tok, uid, id string, n int, data, digest string) (int, []byte) {
	g.t.Helper()
	c, b, _ := g.call(tok, "PUT", fmt.Sprintf("%s/%s/uploads/%s/parts/%d", base, uid, id, n), data, "X-Content-SHA256", digest)
	return c, b
}

func (g *gw) tmpFile(id string) string { return filepath.Join(g.vol, ".pvcgw-uploads", id) }

func TestUploadFlow(t *testing.T) { // T-UP-01 / T-UP-06
	g := newGW(t)
	g.put("in/x", "")
	g.page("tok-alice", "path=/in")
	c, s, b := g.createUpload("tok-alice", "uid-1", "/in/data.bin", 10, 4)
	if c != 200 || s.UploadID == "" || s.PartSize != 4 || s.Size != 10 || s.Parts == nil || len(s.Parts) != 0 {
		t.Fatalf("create: %d %s", c, b)
	}
	parts := []string{"0123", "4567", "89"}
	for _, n := range []int{2, 0, 1} { // any order
		if c, b := g.putPart("tok-alice", "uid-1", s.UploadID, n, parts[n], sha(parts[n])); c != 204 {
			t.Fatalf("part %d: %d %s", n, c, b)
		}
	}
	c, b = g.get("tok-alice", "/uid-1/uploads/"+s.UploadID)
	var got upSession
	must(t, json.Unmarshal(b, &got))
	if c != 200 || !slices.Equal(got.Parts, []int{0, 1, 2}) {
		t.Fatalf("session: %d %s", c, b)
	}
	c, b, _ = g.call("tok-alice", "POST", base+"/uid-1/uploads/"+s.UploadID+"/complete", nil)
	var res struct {
		Entry  indexer.Entry
		SHA256 string
	}
	must(t, json.Unmarshal(b, &res))
	if c != 200 || res.SHA256 != sha("0123456789") || res.Entry.Name != "data.bin" || res.Entry.Size != 10 {
		t.Fatalf("complete: %d %s", c, b)
	}
	if data, err := os.ReadFile(filepath.Join(g.vol, "in", "data.bin")); err != nil || string(data) != "0123456789" {
		t.Fatalf("file: %q %v", data, err)
	}
	if _, err := os.Stat(g.tmpFile(s.UploadID)); !os.IsNotExist(err) {
		t.Fatal("temp file must be gone")
	}
	// T-UP-06: the new file shows up in the index without a rescan
	p := g.page("tok-alice", "path=/in&consistency=index-only")
	if !slices.Contains(names(p.Entries), "data.bin") {
		t.Fatalf("index after complete: %v", names(p.Entries))
	}
	if c, _ := g.get("tok-alice", "/uid-1/uploads/"+s.UploadID); c != 404 {
		t.Fatalf("finished session must be gone: %d", c)
	}
	if g.r.acquired != g.r.released {
		t.Fatalf("leases leaked: %d/%d", g.r.acquired, g.r.released)
	}
}

func TestUploadEmptyFileAndDefaults(t *testing.T) { // T-UP-01
	g := newGW(t)
	c, s, b := g.createUpload("tok-alice", "uid-1", "/empty", 0, 0)
	if c != 200 || s.PartSize != 1<<20 {
		t.Fatalf("default part size must be 1 MiB (PVCGW_CHUNK_SIZE): %d %s", c, b)
	}
	if c, b := g.putPart("tok-alice", "uid-1", s.UploadID, 0, "", sha("")); c != 204 {
		t.Fatalf("%d %s", c, b)
	}
	c, b, _ = g.call("tok-alice", "POST", base+"/uid-1/uploads/"+s.UploadID+"/complete", nil)
	if c != 200 {
		t.Fatalf("%d %s", c, b)
	}
	if fi, err := os.Stat(filepath.Join(g.vol, "empty")); err != nil || fi.Size() != 0 {
		t.Fatalf("%v", err)
	}
	for name, tc := range map[string]struct {
		path       string
		size, part int64
	}{
		"part too big": {"/a", 1, 16<<20 + 1}, "negative size": {"/a", -1, 4}, "root": {"/", 1, 4}, "empty path": {"", 1, 4},
		"no parent": {"/missing-dir/a", 1, 4},
	} {
		c, _, b := g.createUpload("tok-alice", "uid-1", tc.path, tc.size, tc.part)
		if c < 400 {
			t.Errorf("%s: %d %s", name, c, b)
		}
	}
	if c, _, b := g.createUpload("tok-alice", "uid-1", "/ok", 5, 16<<20); c != 200 {
		t.Fatalf("16 MiB is the maximum part size: %d %s", c, b)
	}
}

func TestUploadResume(t *testing.T) { // T-UP-02
	g := newGW(t)
	_, s, _ := g.createUpload("tok-alice", "uid-1", "/r.bin", 8, 4)
	if c, _ := g.putPart("tok-alice", "uid-1", s.UploadID, 0, "abcd", sha("abcd")); c != 204 {
		t.Fatal(c)
	}
	// the browser restarts: it asks the gateway which parts exist and sends the missing ones
	_, b := g.get("tok-alice", "/uid-1/uploads/"+s.UploadID)
	var got upSession
	must(t, json.Unmarshal(b, &got))
	if !slices.Equal(got.Parts, []int{0}) {
		t.Fatalf("parts %v", got.Parts)
	}
	if c, _ := g.putPart("tok-alice", "uid-1", s.UploadID, 0, "abcd", sha("abcd")); c != 204 { // re-sending a part is idempotent
		t.Fatal(c)
	}
	if c, _ := g.putPart("tok-alice", "uid-1", s.UploadID, 1, "efgh", sha("efgh")); c != 204 {
		t.Fatal(c)
	}
	c, b, _ := g.call("tok-alice", "POST", base+"/uid-1/uploads/"+s.UploadID+"/complete", nil)
	if c != 200 || !strings.Contains(string(b), sha("abcdefgh")) {
		t.Fatalf("%d %s", c, b)
	}
}

func TestUploadChecksumAndIncomplete(t *testing.T) { // T-UP-03
	g := newGW(t)
	_, s, _ := g.createUpload("tok-alice", "uid-1", "/c.bin", 8, 4)
	c, b := g.putPart("tok-alice", "uid-1", s.UploadID, 0, "abcd", sha("zzzz"))
	g.wantErr(400, "checksum_mismatch", c, b)
	c, b = g.putPart("tok-alice", "uid-1", s.UploadID, 0, "abcd", "")
	g.wantErr(400, "bad_request", c, b)
	c, b = g.putPart("tok-alice", "uid-1", s.UploadID, 1, "abc", sha("abc")) // wrong length for part 1
	g.wantErr(400, "bad_part", c, b)
	c, b = g.putPart("tok-alice", "uid-1", s.UploadID, 2, "abcd", sha("abcd")) // out of range
	g.wantErr(400, "bad_part", c, b)
	if c, b := g.putPart("tok-alice", "uid-1", s.UploadID, 1, "efgh", sha("efgh")); c != 204 {
		t.Fatalf("%d %s", c, b)
	}
	c, b, _ = g.call("tok-alice", "POST", base+"/uid-1/uploads/"+s.UploadID+"/complete", nil)
	g.wantErr(409, "incomplete", c, b) // part 0 was rejected, so it is missing
	if _, err := os.Stat(filepath.Join(g.vol, "c.bin")); !os.IsNotExist(err) {
		t.Fatal("no target file after a failed upload")
	}
	// the bad part left no claim: re-sending it correctly finishes the upload
	if c, _ := g.putPart("tok-alice", "uid-1", s.UploadID, 0, "abcd", sha("abcd")); c != 204 {
		t.Fatal(c)
	}
	c, b, _ = g.call("tok-alice", "POST", base+"/uid-1/uploads/"+s.UploadID+"/complete", nil)
	if c != 200 || !strings.Contains(string(b), sha("abcdefgh")) {
		t.Fatalf("%d %s", c, b)
	}
}

func TestUploadTargetExists(t *testing.T) { // T-UP-04
	g := newGW(t)
	g.put("t.txt", "old")
	c, _, b := g.createUpload("tok-alice", "uid-1", "/t.txt", 3, 4)
	g.wantErr(409, "exists", c, b)
	_, s, _ := g.createUpload("tok-alice", "uid-1", "/race.txt", 3, 4)
	g.putPart("tok-alice", "uid-1", s.UploadID, 0, "new", sha("new"))
	g.put("race.txt", "other") // created by someone else meanwhile
	c, b, _ = g.call("tok-alice", "POST", base+"/uid-1/uploads/"+s.UploadID+"/complete", nil)
	g.wantErr(409, "exists", c, b)
	if data, _ := os.ReadFile(filepath.Join(g.vol, "race.txt")); string(data) != "other" {
		t.Fatalf("existing file was replaced: %q", data)
	}
	if _, err := os.Stat(g.tmpFile(s.UploadID)); err != nil {
		t.Fatal("the temp file survives so the user can pick another name or abort")
	}
}

func TestUploadAbort(t *testing.T) { // T-UP-05
	g := newGW(t)
	_, s, _ := g.createUpload("tok-alice", "uid-1", "/z.bin", 4, 4)
	g.putPart("tok-alice", "uid-1", s.UploadID, 0, "abcd", sha("abcd"))
	if _, err := os.Stat(g.tmpFile(s.UploadID)); err != nil {
		t.Fatal(err)
	}
	if c, _, _ := g.call("tok-alice", "DELETE", base+"/uid-1/uploads/"+s.UploadID, nil); c != 204 {
		t.Fatal(c)
	}
	if _, err := os.Stat(g.tmpFile(s.UploadID)); !os.IsNotExist(err) {
		t.Fatal("abort must remove the temp file")
	}
	if c, _ := g.get("tok-alice", "/uid-1/uploads/"+s.UploadID); c != 404 {
		t.Fatal(c)
	}
	c, b, _ := g.call("tok-alice", "DELETE", base+"/uid-1/uploads/"+s.UploadID, nil)
	g.wantErr(404, "not_found", c, b)
}

func TestUploadSessionBinding(t *testing.T) { // T-GW-08
	g := newGW(t)
	g.r.setPVC(pvcInfo("uid-2", "team", "data")) // same name, new UID and PV UID (re-created PVC)
	must(t, g.ix.Register(indexer.Key{ClusterID: "c1", PVCUID: "uid-2", PVUID: "pv-uid-2"}))
	_, s, _ := g.createUpload("tok-alice", "uid-1", "/b.bin", 4, 4)
	for _, uid := range []string{"uid-2"} {
		if c, _ := g.get("tok-alice", "/"+uid+"/uploads/"+s.UploadID); c != 404 {
			t.Fatalf("a session must not be visible under another PVC UID: %d", c)
		}
		if c, _ := g.putPart("tok-alice", uid, s.UploadID, 0, "abcd", sha("abcd")); c != 404 {
			t.Fatalf("part under a new UID: %d", c)
		}
		if c, _, _ := g.call("tok-alice", "POST", base+"/"+uid+"/uploads/"+s.UploadID+"/complete", nil); c != 404 {
			t.Fatalf("complete under a new UID: %d", c)
		}
	}
	// the same UID but the PV behind it changed (PVC UID is reused only in tests, but the check is on PV UID as well)
	p := pvcInfo("uid-1", "team", "data")
	p.PVUID = "pv-other"
	g.r.setPVC(p)
	if c, _ := g.get("tok-alice", "/uid-1/uploads/"+s.UploadID); c != 404 {
		t.Fatalf("PV UID change must invalidate sessions: %d", c)
	}
	g.r.setPVC(pvcInfo("uid-1", "team", "data"))
	// another user with write access to the same PVC cannot touch the session either
	g.cfg.Users.mustAdd(t, "dave", "tok-dave", "team", "*", "write")
	if c, _ := g.get("tok-dave", "/uid-1/uploads/"+s.UploadID); c != 404 {
		t.Fatalf("session of another user: %d", c)
	}
	if c, _ := g.get("tok-alice", "/uid-1/uploads/"+s.UploadID); c != 200 {
		t.Fatalf("owner: %d", c)
	}
}

func TestUploadSessionsExpire(t *testing.T) { // T-UP-05 (abandoned sessions)
	g := newGW(t)
	_, s, _ := g.createUpload("tok-alice", "uid-1", "/e.bin", 4, 4)
	g.putPart("tok-alice", "uid-1", s.UploadID, 0, "abcd", sha("abcd"))
	g.clk.advance(23 * time.Hour)
	g.srv.SweepUploads(t.Context())
	if c, _ := g.get("tok-alice", "/uid-1/uploads/"+s.UploadID); c != 200 {
		t.Fatal("alive before 24h")
	}
	g.putPart("tok-alice", "uid-1", s.UploadID, 0, "abcd", sha("abcd")) // activity renews the session
	g.clk.advance(23 * time.Hour)
	g.srv.SweepUploads(t.Context())
	if c, _ := g.get("tok-alice", "/uid-1/uploads/"+s.UploadID); c != 200 {
		t.Fatal("activity must renew the session")
	}
	g.clk.advance(2 * time.Hour)
	g.srv.SweepUploads(t.Context())
	if c, _ := g.get("tok-alice", "/uid-1/uploads/"+s.UploadID); c != 404 {
		t.Fatal("expired session must be gone")
	}
	if _, err := os.Stat(g.tmpFile(s.UploadID)); !os.IsNotExist(err) {
		t.Fatal("expired session must be aborted on the agent")
	}
}

// cutter proxies to the real agent, but lets a hook decide per request to answer itself.
type cutter struct {
	mu    sync.Mutex
	reqs  []*http.Request
	hook  func(n int, w http.ResponseWriter, r *http.Request) bool // true: handled
	proxy *httputil.ReverseProxy
}

func newCutter(t *testing.T, g *gw, hook func(n int, w http.ResponseWriter, r *http.Request) bool) string {
	t.Helper()
	u, _ := url.Parse(g.agent.URL)
	c := &cutter{hook: hook, proxy: httputil.NewSingleHostReverseProxy(u)}
	addr := serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		c.reqs = append(c.reqs, r.Clone(r.Context()))
		n := len(c.reqs)
		c.mu.Unlock()
		if c.hook != nil && c.hook(n, w, r) {
			return
		}
		c.proxy.ServeHTTP(w, r)
	}))
	g.cutters = append(g.cutters, c)
	return addr
}

func (c *cutter) ranges() (out []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, r := range c.reqs {
		if strings.HasSuffix(r.URL.Path, "/content") {
			out = append(out, strings.TrimPrefix(r.Header.Get("Range"), "bytes="))
		}
	}
	return
}

// agentGone answers like an agent that was released/stopped: a retryable 503. (Dropping the TCP connection before any
// response would be replayed silently by Go's transport, which hides the failure from the code under test.)
func agentGone(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(503)
	io.WriteString(w, `{"code":"released","message":"volume released"}`)
}

func (g *gw) route(addr string) {
	g.r.mu.Lock()
	g.r.route.Addr = addr
	g.r.mu.Unlock()
}

func TestUploadPartInterruptedByRouteChange(t *testing.T) { // T-SW-06
	g := newGW(t)
	puts := 0
	flaky := newCutter(t, g, func(n int, w http.ResponseWriter, r *http.Request) bool {
		if r.Method == "PUT" {
			if puts++; puts == 2 {
				io.CopyN(io.Discard, r.Body, 2) // the old agent dies mid-part
				conn, _, _ := http.NewResponseController(w).Hijack()
				conn.Close()
				return true
			}
		}
		return false
	})
	g.route(flaky)
	_, s, _ := g.createUpload("tok-alice", "uid-1", "/s.bin", 8, 4)
	g.putPart("tok-alice", "uid-1", s.UploadID, 0, "abcd", sha("abcd"))
	c, b := g.putPart("tok-alice", "uid-1", s.UploadID, 1, "efgh", sha("efgh"))
	g.wantErr(503, "route_changed", c, b)
	_, b = g.get("tok-alice", "/uid-1/uploads/"+s.UploadID)
	var got upSession
	must(t, json.Unmarshal(b, &got))
	if !slices.Equal(got.Parts, []int{0}) {
		t.Fatalf("the interrupted part must not count as done: %v", got.Parts)
	}
	g.route(strings.TrimPrefix(g.agent.URL, "http://")) // the new route is up
	if c, b := g.putPart("tok-alice", "uid-1", s.UploadID, 1, "efgh", sha("efgh")); c != 204 {
		t.Fatalf("retry: %d %s", c, b)
	}
	c, b, _ = g.call("tok-alice", "POST", base+"/uid-1/uploads/"+s.UploadID+"/complete", nil)
	if c != 200 || !strings.Contains(string(b), sha("abcdefgh")) {
		t.Fatalf("complete: %d %s", c, b)
	}
	if g.r.acquired != g.r.released {
		t.Fatalf("leases leaked: %d/%d", g.r.acquired, g.r.released)
	}
}

const alphabet = "abcdefghijklmnopqrstuvwxyz"

func (g *gw) dlToken(tok, uid, path string) string {
	g.t.Helper()
	c, b, _ := g.call(tok, "POST", base+"/"+uid+"/download-url", map[string]string{"path": path})
	var r struct {
		URL       string
		ExpiresAt time.Time
	}
	must(g.t, json.Unmarshal(b, &r))
	if c != 200 || !strings.HasPrefix(r.URL, base+"/dl?t=") || r.ExpiresAt.IsZero() {
		g.t.Fatalf("download-url: %d %s", c, b)
	}
	return r.URL
}

func (g *gw) dl(url string, hdr ...string) (*http.Response, []byte, error) {
	req, _ := http.NewRequest("GET", g.ts.URL+url, nil)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := http.DefaultClient.Do(req) // no Authorization: a browser opens this URL directly
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return resp, b, err
}

func TestDownloadURLAndRange(t *testing.T) { // T-GW-05
	g := newGW(t)
	g.put("docs/数据 集.txt", "0123456789")
	u := g.dlToken("tok-alice", "uid-1", "/docs/数据 集.txt")
	resp, b, err := g.dl(u)
	must(t, err)
	cd := resp.Header.Get("Content-Disposition")
	if resp.StatusCode != 200 || string(b) != "0123456789" || !strings.HasPrefix(cd, "attachment;") ||
		!strings.Contains(cd, "filename*=UTF-8''%E6%95%B0%E6%8D%AE%20%E9%9B%86.txt") || resp.Header.Get("Content-Length") != "10" ||
		resp.Header.Get("Accept-Ranges") != "bytes" || resp.Header.Get("ETag") == "" {
		t.Fatalf("full: %d %q %v", resp.StatusCode, b, resp.Header)
	}
	if strings.ContainsAny(cd, "\n\r") || !strings.Contains(cd, `filename="`) {
		t.Fatalf("header injection / fallback name: %q", cd)
	}
	for rng, want := range map[string]struct{ body, cr string }{
		"bytes=2-4": {"234", "bytes 2-4/10"}, "bytes=7-": {"789", "bytes 7-9/10"}, "bytes=-3": {"789", "bytes 7-9/10"},
		"bytes=0-0": {"0", "bytes 0-0/10"}, "bytes=8-100": {"89", "bytes 8-9/10"},
	} {
		resp, b, err := g.dl(u, "Range", rng)
		must(t, err)
		if resp.StatusCode != 206 || string(b) != want.body || resp.Header.Get("Content-Range") != want.cr || resp.Header.Get("Content-Length") != fmt.Sprint(len(want.body)) {
			t.Errorf("%s: %d %q %v", rng, resp.StatusCode, b, resp.Header)
		}
	}
	for _, rng := range []string{"bytes=10-", "bytes=50-60", "bytes=5-2"} {
		resp, _, err := g.dl(u, "Range", rng)
		must(t, err)
		if resp.StatusCode != 416 || resp.Header.Get("Content-Range") != "bytes */10" {
			t.Errorf("%s: %d %v", rng, resp.StatusCode, resp.Header)
		}
	}
	// If-Range with a stale validator serves the whole file
	resp, b, err = g.dl(u, "Range", "bytes=2-4", "If-Range", `"stale"`)
	if must(t, err); resp.StatusCode != 200 || string(b) != "0123456789" {
		t.Fatalf("stale If-Range: %d %q", resp.StatusCode, b)
	}
	resp, b, _ = g.dl(u, "Range", "bytes=2-4", "If-Range", resp.Header.Get("ETag"))
	if resp.StatusCode != 206 || string(b) != "234" {
		t.Fatalf("matching If-Range: %d %q", resp.StatusCode, b)
	}
	// the authorized variant used by API clients
	c, body, h := g.call("tok-alice", "GET", base+"/uid-1/download?path=/docs/"+url.PathEscape("数据 集.txt"), nil, "Range", "bytes=1-2")
	if c != 206 || string(body) != "12" || h.Get("Content-Range") != "bytes 1-2/10" {
		t.Fatalf("download with bearer: %d %q", c, body)
	}
	// empty file, directory, missing file
	g.put("empty", "")
	resp, b, _ = g.dl(g.dlToken("tok-alice", "uid-1", "/empty"))
	if resp.StatusCode != 200 || len(b) != 0 || resp.Header.Get("Content-Length") != "0" {
		t.Fatalf("empty: %d %q", resp.StatusCode, b)
	}
	resp, b, _ = g.dl(g.dlToken("tok-alice", "uid-1", "/docs"))
	g.wantErr(400, "invalid_path", resp.StatusCode, b)
	resp, b, _ = g.dl(g.dlToken("tok-alice", "uid-1", "/nope"))
	g.wantErr(404, "not_found", resp.StatusCode, b)
	if g.r.acquired != g.r.released {
		t.Fatalf("leases leaked: %d/%d", g.r.acquired, g.r.released)
	}
}

func TestDownloadTokenSecurity(t *testing.T) { // T-GW-05 / T-AU-01
	g := newGW(t)
	g.put("f.txt", "hello")
	u := g.dlToken("tok-alice", "uid-1", "/f.txt")
	if c, _, _ := g.call("tok-bob", "POST", base+"/uid-x/download-url", map[string]string{"path": "/f"}); c != 403 {
		t.Fatalf("download-url needs a grant: %d", c)
	}
	if c, _, _ := g.call("", "POST", base+"/uid-1/download-url", map[string]string{"path": "/f"}); c != 401 {
		t.Fatalf("download-url needs a token: %d", c)
	}
	tampered := u[:len(u)-3] + "AAA"
	for name, link := range map[string]string{"tampered": tampered, "garbage": base + "/dl?t=abc", "missing": base + "/dl", "empty": base + "/dl?t="} {
		resp, b, _ := g.dl(link)
		if resp.StatusCode != 401 {
			t.Errorf("%s: %d %s", name, resp.StatusCode, b)
		}
	}
	g.clk.advance(59 * time.Second)
	if resp, _, _ := g.dl(u); resp.StatusCode != 200 {
		t.Fatalf("within 60s: %d", resp.StatusCode)
	}
	g.clk.advance(2 * time.Second)
	resp, b, _ := g.dl(u)
	g.wantErr(401, "unauthorized", resp.StatusCode, b)
	// the grant is re-checked at download time
	u = g.dlToken("tok-alice", "uid-1", "/f.txt")
	users, err := ParseUsers([]byte(`{"users":[{"name":"alice","token":"tok-alice","grants":[{"namespace":"other","pvc":"*","perm":"read"}]}]}`))
	must(t, err)
	g.srv.SetUsers(users)
	resp, b, _ = g.dl(u)
	g.wantErr(403, "forbidden", resp.StatusCode, b)
	g.srv.SetUsers(nil2(g)) // removing the user entirely
	resp, b, _ = g.dl(u)
	g.wantErr(401, "unauthorized", resp.StatusCode, b)
}

func nil2(g *gw) *Users { u, _ := ParseUsers([]byte(`{"users":[]}`)); return u }

func chunked(t *testing.T, mut ...func(*Config)) *gw {
	return newGW(t, append([]func(*Config){func(c *Config) { c.ChunkSize = 8 }}, mut...)...)
}

func TestDownloadIsChunked(t *testing.T) { // T-SW-04
	g := chunked(t)
	g.put("a.txt", alphabet)
	spy := newCutter(t, g, nil)
	g.route(spy)
	resp, b, err := g.dl(g.dlToken("tok-alice", "uid-1", "/a.txt"))
	must(t, err)
	if string(b) != alphabet || resp.StatusCode != 200 || resp.Header.Get("Content-Length") != "26" {
		t.Fatalf("%d %q", resp.StatusCode, b)
	}
	if got := g.cutters[0].ranges(); !slices.Equal(got, []string{"0-7", "8-15", "16-23", "24-25"}) {
		t.Fatalf("sub-requests: %v", got)
	}
	for i, r := range g.cutters[0].reqs {
		if i > 0 && r.Header.Get("If-Range") == "" {
			t.Errorf("sub-request %d lacks If-Range", i)
		}
		if r.Header.Get("Authorization") == "" {
			t.Error("agent token missing")
		}
	}
	if g.r.acquired != 4 || g.r.released != 4 {
		t.Fatalf("one lease per chunk: acquired=%d released=%d", g.r.acquired, g.r.released)
	}
	if g.r.count(coordinator.DemandLive) != 4 {
		t.Fatalf("every chunk resolves the route again: %d", g.r.count(coordinator.DemandLive))
	}
	// client range inside the chunk grid
	g.cutters[0].reqs = nil
	_, b, _ = g.dl(g.dlToken("tok-alice", "uid-1", "/a.txt"), "Range", "bytes=5-20")
	if string(b) != alphabet[5:21] {
		t.Fatalf("range body %q", b)
	}
	if got := g.cutters[0].ranges(); !slices.Equal(got, []string{"5-12", "13-20"}) {
		t.Fatalf("range sub-requests: %v", got)
	}
}

func TestDownloadResumesAfterUpstreamBreak(t *testing.T) { // T-SW-04
	g := chunked(t)
	g.put("a.txt", alphabet)
	var broken bool
	flaky := newCutter(t, g, func(n int, w http.ResponseWriter, r *http.Request) bool {
		if n == 2 && !broken { // second chunk: send three bytes of 8, then die
			broken = true
			rec := httptest.NewRecorder()
			g.cutters[0].proxy.ServeHTTP(rec, r)
			conn, buf, err := http.NewResponseController(w).Hijack()
			if err != nil {
				return true
			}
			fmt.Fprintf(buf, "HTTP/1.1 206 Partial Content\r\nContent-Length: 8\r\nContent-Range: %s\r\nETag: %s\r\n\r\n", rec.Header().Get("Content-Range"), rec.Header().Get("ETag"))
			buf.Write(rec.Body.Bytes()[:3])
			buf.Flush()
			conn.Close()
			return true
		}
		return false
	})
	good := strings.TrimPrefix(g.agent.URL, "http://")
	g.route(flaky)
	// while the route is gone the gateway keeps asking; the clock moves with every wait
	var waits int
	g.r.resolve = func(uid string, d coordinator.Demand) (coordinator.Route, error) {
		g.r.mu.Lock()
		defer g.r.mu.Unlock()
		if broken && waits < 3 {
			waits++
			return coordinator.Route{}, fmt.Errorf("%w: AgentStarting", coordinator.ErrWaiting)
		}
		if broken {
			g.r.route.Addr = good // the new agent
		}
		r := g.r.route
		r.PVCUID = uid
		return r, nil
	}
	start := g.clk.Now()
	resp, b, err := g.dl(g.dlToken("tok-alice", "uid-1", "/a.txt"))
	must(t, err)
	if resp.StatusCode != 200 || string(b) != alphabet {
		t.Fatalf("client must see the identical bytes: %d %q", resp.StatusCode, b)
	}
	if got := g.cutters[0].ranges(); !slices.Equal(got, []string{"0-7", "8-15"}) {
		t.Fatalf("flaky agent saw %v", got)
	}
	if waits != 3 || g.clk.Now().Sub(start) <= 0 {
		t.Fatalf("waited %d times, clock moved %v", waits, g.clk.Now().Sub(start))
	}
	if g.r.acquired != g.r.released {
		t.Fatalf("leases leaked: %d/%d", g.r.acquired, g.r.released)
	}
}

// resumeRequests returns the Range headers the real agent saw, via a counting front.
func countingAgent(t *testing.T, g *gw, after func(n int)) (addr string, ranges func() []string) {
	var mu sync.Mutex
	var rs []string
	u, _ := url.Parse(g.agent.URL)
	p := httputil.NewSingleHostReverseProxy(u)
	addr = serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/content") {
			mu.Lock()
			rs = append(rs, strings.TrimPrefix(r.Header.Get("Range"), "bytes=")+"|"+r.Header.Get("If-Range"))
			n := len(rs)
			mu.Unlock()
			if after != nil {
				after(n)
			}
		}
		p.ServeHTTP(w, r)
	}))
	return addr, func() []string { mu.Lock(); defer mu.Unlock(); return slices.Clone(rs) }
}

func TestDownloadResumeUsesRangeAndIfRange(t *testing.T) { // T-SW-04
	g := chunked(t)
	g.put("a.txt", alphabet)
	addr, ranges := countingAgent(t, g, nil)
	cut := false
	flaky := newCutter(t, g, func(n int, w http.ResponseWriter, r *http.Request) bool {
		if n == 2 && !cut {
			cut = true
			rec := httptest.NewRecorder()
			g.cutters[0].proxy.ServeHTTP(rec, r)
			conn, buf, _ := http.NewResponseController(w).Hijack()
			fmt.Fprintf(buf, "HTTP/1.1 206 Partial Content\r\nContent-Length: 8\r\nContent-Range: %s\r\nETag: %s\r\n\r\n", rec.Header().Get("Content-Range"), rec.Header().Get("ETag"))
			buf.Write(rec.Body.Bytes()[:3])
			buf.Flush()
			conn.Close()
			return true
		}
		return false
	})
	g.r.resolve = func(uid string, d coordinator.Demand) (coordinator.Route, error) {
		r := g.r.route
		r.PVCUID = uid
		r.Addr = flaky
		if cut {
			r.Addr = addr
		}
		return r, nil
	}
	_, b, err := g.dl(g.dlToken("tok-alice", "uid-1", "/a.txt"))
	must(t, err)
	if string(b) != alphabet {
		t.Fatalf("%q", b)
	}
	got := ranges()
	if len(got) != 3 || got[0] != "11-15|"+etagOf(g, "a.txt") || got[1] != "16-23|"+etagOf(g, "a.txt") || got[2] != "24-25|"+etagOf(g, "a.txt") {
		t.Fatalf("after the break the gateway must continue at byte 11 with If-Range: %v", got)
	}
}

func etagOf(g *gw, rel string) string {
	fi, err := os.Stat(filepath.Join(g.vol, rel))
	must(g.t, err)
	return fmt.Sprintf(`"%d-%d"`, fi.Size(), fi.ModTime().UnixNano())
}

func TestDownloadAbortsWhenETagChanges(t *testing.T) { // T-SW-05
	g := chunked(t)
	g.put("a.txt", alphabet)
	cut := false
	flaky := newCutter(t, g, func(n int, w http.ResponseWriter, r *http.Request) bool {
		if n == 2 && !cut {
			cut = true
			rec := httptest.NewRecorder()
			g.cutters[0].proxy.ServeHTTP(rec, r)
			g.put("a.txt", strings.ToUpper(alphabet)+"!") // someone rewrites the file between the break and the resume
			conn, buf, _ := http.NewResponseController(w).Hijack()
			fmt.Fprintf(buf, "HTTP/1.1 206 Partial Content\r\nContent-Length: 8\r\nContent-Range: %s\r\nETag: %s\r\n\r\n", rec.Header().Get("Content-Range"), rec.Header().Get("ETag"))
			buf.Write(rec.Body.Bytes()[:3])
			buf.Flush()
			conn.Close()
			return true
		}
		return false
	})
	g.route(flaky)
	u := g.dlToken("tok-alice", "uid-1", "/a.txt")
	resp, b, err := g.dl(u)
	if err == nil || resp.StatusCode != 200 {
		t.Fatalf("the connection must be aborted, got err=%v status=%d", err, resp.StatusCode)
	}
	if !strings.HasPrefix(alphabet, string(b)) || len(b) >= 26 {
		t.Fatalf("only a clean prefix of the original may reach the client, got %q", b)
	}
	if g.r.acquired != g.r.released {
		t.Fatalf("leases leaked: %d/%d", g.r.acquired, g.r.released)
	}
}

func TestDownloadAbortsOnResumeTimeout(t *testing.T) { // T-SW-05
	g := chunked(t, func(c *Config) { c.ResumeWait = 30 * time.Second })
	g.put("a.txt", alphabet)
	cut := false
	flaky := newCutter(t, g, func(n int, w http.ResponseWriter, r *http.Request) bool {
		if n == 2 && !cut {
			cut = true
			agentGone(w)
			return true
		}
		return false
	})
	g.route(flaky)
	g.r.resolve = func(uid string, d coordinator.Demand) (coordinator.Route, error) {
		g.r.mu.Lock()
		defer g.r.mu.Unlock()
		if cut {
			return coordinator.Route{}, coordinator.ErrWaiting
		}
		r := g.r.route
		r.PVCUID = uid
		return r, nil
	}
	start := g.clk.Now()
	_, b, err := g.dl(g.dlToken("tok-alice", "uid-1", "/a.txt"))
	if err == nil || len(b) != 8 || string(b) != alphabet[:8] {
		t.Fatalf("want abort after chunk 1: err=%v %q", err, b)
	}
	if el := g.clk.Now().Sub(start); el < 30*time.Second || el > 40*time.Second {
		t.Fatalf("must give up after ResumeWait on the injected clock, waited %v", el)
	}
}

func TestDownloadMaxResumesPerChunk(t *testing.T) { // T-SW-04
	g := chunked(t)
	g.put("a.txt", alphabet)
	flaky := newCutter(t, g, func(n int, w http.ResponseWriter, r *http.Request) bool {
		if n >= 2 { // every attempt at chunk 2 dies
			agentGone(w)
			return true
		}
		return false
	})
	g.route(flaky)
	_, b, err := g.dl(g.dlToken("tok-alice", "uid-1", "/a.txt"))
	if err == nil || string(b) != alphabet[:8] {
		t.Fatalf("err=%v %q", err, b)
	}
	if got := g.cutters[0].ranges(); len(got) != 1+1+3 { // chunk 1, the failed first attempt, 3 resumes
		t.Fatalf("attempts: %v", got)
	}
}

func TestDownloadBeforeFirstByteReturnsJSONErrors(t *testing.T) { // T-SW-04
	g := chunked(t, func(c *Config) { c.ResumeWait = 10 * time.Second })
	g.put("a.txt", alphabet)
	u := g.dlToken("tok-alice", "uid-1", "/a.txt")
	g.r.resolve = func(string, coordinator.Demand) (coordinator.Route, error) {
		return coordinator.Route{}, coordinator.ErrWaiting
	}
	start := g.clk.Now()
	resp, b, _ := g.dl(u)
	g.wantErr(503, "waiting_for_mount", resp.StatusCode, b)
	if g.clk.Now().Sub(start) < 10*time.Second {
		t.Fatal("a new download waits for the route up to ResumeWait before giving up")
	}
	g.r.resolve = func(string, coordinator.Demand) (coordinator.Route, error) {
		return coordinator.Route{}, coordinator.ErrDeleting
	}
	resp, b, _ = g.dl(u)
	g.wantErr(410, "pvc_deleted", resp.StatusCode, b)
}

func TestTransferCaps(t *testing.T) { // T-GW-06 (cap side) / B-TR-02
	g := newGW(t, func(c *Config) { c.ChunkSize = 8; c.MaxTransfers = 3; c.MaxTransfersPerPVC = 2 })
	g.put("a.txt", alphabet)
	g.r.setPVC(pvcInfo("uid-3", "team", "second"))
	hold := make(chan struct{})
	var inflight sync.WaitGroup
	entered := make(chan struct{}, 8)
	slow := newCutter(t, g, func(n int, w http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/content") {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-hold
		}
		return false
	})
	g.route(slow)
	u := g.dlToken("tok-alice", "uid-1", "/a.txt")
	start := func(url string) {
		inflight.Add(1)
		go func() { defer inflight.Done(); g.dl(url) }()
		<-entered
	}
	start(u)
	start(u)
	resp, b, _ := g.dl(u)
	g.wantErr(429, "too_many_transfers", resp.StatusCode, b) // per-PVC cap
	if resp.Header.Get("Retry-After") == "" {
		t.Fatal("Retry-After missing")
	}
	// uploads count against the same caps
	_, s, _ := g.createUpload("tok-alice", "uid-1", "/c.bin", 4, 4)
	c, b := g.putPart("tok-alice", "uid-1", s.UploadID, 0, "abcd", sha("abcd"))
	g.wantErr(429, "too_many_transfers", c, b)
	// another PVC still has room, until the global cap is reached
	g.r.setPVC(pvcInfo("uid-3", "team", "second"))
	must(t, g.ix.Register(indexer.Key{ClusterID: "c1", PVCUID: "uid-3", PVUID: "pv-uid-3"}))
	start(g.dlToken("tok-alice", "uid-3", "/a.txt"))
	resp, b, _ = g.dl(g.dlToken("tok-alice", "uid-3", "/a.txt"))
	g.wantErr(429, "too_many_transfers", resp.StatusCode, b) // global cap 3
	close(hold)
	inflight.Wait()
	resp, b, err := g.dl(u) // slots are free again
	if must(t, err); resp.StatusCode != 200 || string(b) != alphabet {
		t.Fatalf("after release: %d %q", resp.StatusCode, b)
	}
	if g.srv.slots.active() != 0 {
		t.Fatalf("slot leak: %d", g.srv.slots.active())
	}
}
