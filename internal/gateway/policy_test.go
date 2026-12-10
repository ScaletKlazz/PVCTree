package gateway

import (
	"encoding/json"
	"strings"
	"testing"

	"pvc-gateway/internal/agent"
	"pvc-gateway/internal/coordinator"
	"pvc-gateway/internal/indexer"
)

// policy changes the policy of PVC uid-1 the way an informer update would.
func (g *gw) policy(mut func(p *coordinator.Policy)) {
	g.t.Helper()
	info, _ := g.r.PVC("uid-1")
	mut(&info.Policy)
	g.r.setPVC(info)
}

func denyRead(p *coordinator.Policy)  { p.Read, p.Write = false, false }
func denyWrite(p *coordinator.Policy) { p.Write = false }
func allowAll(p *coordinator.Policy)  { *p = coordinator.DefaultPolicy() }

func TestPVCListCarriesPolicy(t *testing.T) {
	g := newGW(t)
	g.policy(denyWrite)
	bad := pvcInfo("uid-bad", "team", "typo")
	bad.Policy = coordinator.ParsePolicy(map[string]string{coordinator.LabelAllowRead: "no"})
	g.r.setPVC(bad)
	hidden := pvcInfo("uid-hidden", "team", "vault")
	hidden.Policy = coordinator.ParsePolicy(map[string]string{coordinator.LabelAllowRead: "false"})
	g.r.setPVC(hidden)
	c, b := g.get("tok-alice", "/pvcs")
	if c != 200 {
		t.Fatalf("%d %s", c, b)
	}
	var items []struct {
		UID    string
		Policy json.RawMessage
	}
	must(t, json.Unmarshal(b, &items))
	got := map[string]string{}
	for _, it := range items {
		got[it.UID] = string(it.Policy)
	}
	want := map[string]string{
		"uid-1":      `{"mount":true,"read":true,"write":false,"invalid":[]}`,
		"uid-bad":    `{"mount":true,"read":false,"write":false,"invalid":["pvc-gateway.io/allow-read"]}`,
		"uid-hidden": `{"mount":true,"read":false,"write":false,"invalid":[]}`, // still listed, so the user can see why
	}
	for uid, w := range want {
		if got[uid] != w {
			t.Errorf("%s: policy %s, want %s", uid, got[uid], w)
		}
	}
}

func TestReadDeniedBlocksEveryReadEndpoint(t *testing.T) {
	g := newGW(t)
	g.put("a.txt", "hello")
	g.page("tok-alice", "path=/") // an index exists before the label flips
	dl := g.dlToken("tok-alice", "uid-1", "/a.txt")
	g.policy(denyRead)
	calls := len(g.r.calls)
	for name, tc := range map[string]struct{ method, path string }{
		"files default":    {"GET", "/uid-1/files?path=/"},
		"files index-only": {"GET", "/uid-1/files?path=/&consistency=index-only"},
		"files live":       {"GET", "/uid-1/files?path=/&consistency=live"},
		"stat":             {"GET", "/uid-1/stat?path=/a.txt"},
		"download-url":     {"POST", "/uid-1/download-url"},
		"download":         {"GET", "/uid-1/download?path=/a.txt"},
		"search":           {"GET", "/uid-1/index/search?path=/&q=a"},
		"refresh":          {"POST", "/uid-1/index/refresh"},
		"consumers":        {"GET", "/uid-1/consumers"},
	} {
		var body any
		if tc.method == "POST" {
			body = map[string]string{"path": "/a.txt"}
		}
		c, b, _ := g.call("tok-alice", tc.method, base+tc.path, body)
		t.Run(name, func(t *testing.T) { g.wantErr(403, "policy_read_denied", c, b) })
	}
	resp, b, _ := g.dl(dl) // a link issued before the flip is checked again when it is used
	g.wantErr(403, "policy_read_denied", resp.StatusCode, b)
	if len(g.r.calls) != calls {
		t.Fatalf("a denied request must not reach the router: %d calls", len(g.r.calls)-calls)
	}
}

func TestReadDeniedAlsoDeniesWrites(t *testing.T) {
	g := newGW(t)
	g.policy(denyRead)
	for name, tc := range map[string]struct {
		method, path string
		body         any
	}{
		"mkdir":  {"POST", "/uid-1/mkdir", map[string]string{"path": "/d"}},
		"rename": {"POST", "/uid-1/rename", map[string]string{"from": "/a", "to": "/b"}},
		"delete": {"DELETE", "/uid-1/files?path=/a", nil},
		"upload": {"POST", "/uid-1/uploads", map[string]any{"path": "/u", "size": 1}},
	} {
		c, b, _ := g.call("tok-alice", tc.method, base+tc.path, tc.body)
		t.Run(name, func(t *testing.T) { g.wantErr(403, "policy_read_denied", c, b) })
	}
}

func TestWriteDeniedBlocksWritesButNotReads(t *testing.T) {
	g := newGW(t)
	g.put("a.txt", "hello")
	_, s, _ := g.createUpload("tok-alice", "uid-1", "/pending.bin", 4, 4)
	g.policy(denyWrite)
	for name, tc := range map[string]struct {
		method, path string
		body         any
	}{
		"mkdir":           {"POST", "/uid-1/mkdir", map[string]string{"path": "/d"}},
		"rename":          {"POST", "/uid-1/rename", map[string]string{"from": "/a.txt", "to": "/b.txt"}},
		"delete":          {"DELETE", "/uid-1/files?path=/a.txt", nil},
		"upload create":   {"POST", "/uid-1/uploads", map[string]any{"path": "/u", "size": 1}},
		"upload part":     {"PUT", "/uid-1/uploads/" + s.UploadID + "/parts/0", "abcd"},
		"upload complete": {"POST", "/uid-1/uploads/" + s.UploadID + "/complete", nil},
	} {
		c, b, _ := g.call("tok-alice", tc.method, base+tc.path, tc.body, "X-Content-SHA256", sha("abcd"))
		t.Run(name, func(t *testing.T) { g.wantErr(403, "policy_write_denied", c, b) })
	}
	// reads are untouched
	if c, _ := g.get("tok-alice", "/uid-1/files?path=/"); c != 200 {
		t.Fatalf("files: %d", c)
	}
	if c, _ := g.get("tok-alice", "/uid-1/stat?path=/a.txt"); c != 200 {
		t.Fatalf("stat: %d", c)
	}
	if c, _ := g.get("tok-alice", "/uid-1/uploads/"+s.UploadID); c != 200 {
		t.Fatalf("upload status is a read: %d", c)
	}
	resp, b, err := g.dl(g.dlToken("tok-alice", "uid-1", "/a.txt"))
	if must(t, err); resp.StatusCode != 200 || string(b) != "hello" {
		t.Fatalf("download: %d %q", resp.StatusCode, b)
	}
	if c, _ := g.get("tok-alice", "/uid-1/consumers"); c != 200 {
		t.Fatalf("consumers: %d", c)
	}
	if c, b, _ := g.call("tok-alice", "POST", base+"/uid-1/index/refresh", map[string]string{"path": "/"}); c != 204 {
		t.Fatalf("refresh: %d %s", c, b)
	}
	if _, err := os_stat(g, "a.txt"); err != nil {
		t.Fatal("nothing was deleted or renamed")
	}
}

func TestUploadPartRejectedAfterWriteFlipsMidSession(t *testing.T) {
	g := newGW(t)
	_, s, _ := g.createUpload("tok-alice", "uid-1", "/mid.bin", 8, 4)
	if c, b := g.putPart("tok-alice", "uid-1", s.UploadID, 0, "abcd", sha("abcd")); c != 204 {
		t.Fatalf("%d %s", c, b)
	}
	g.policy(denyWrite)
	c, b := g.putPart("tok-alice", "uid-1", s.UploadID, 1, "efgh", sha("efgh"))
	g.wantErr(403, "policy_write_denied", c, b)
	if _, err := os_stat(g, ".pvcgw-uploads/"+s.UploadID); err != nil {
		t.Fatal("the session and its temp file survive the denial")
	}
	g.policy(allowAll) // the label goes back: the same session continues
	if c, b := g.putPart("tok-alice", "uid-1", s.UploadID, 1, "efgh", sha("efgh")); c != 204 {
		t.Fatalf("%d %s", c, b)
	}
	c, b, _ = g.call("tok-alice", "POST", base+"/uid-1/uploads/"+s.UploadID+"/complete", nil)
	if c != 200 || !strings.Contains(string(b), sha("abcdefgh")) {
		t.Fatalf("%d %s", c, b)
	}
}

func TestAbortUploadIsAllowedUnderAnyPolicy(t *testing.T) {
	g := newGW(t)
	_, s1, _ := g.createUpload("tok-alice", "uid-1", "/a1.bin", 4, 4)
	g.putPart("tok-alice", "uid-1", s1.UploadID, 0, "abcd", sha("abcd"))
	g.policy(denyWrite)
	if c, b, _ := g.call("tok-alice", "DELETE", base+"/uid-1/uploads/"+s1.UploadID, nil); c != 204 {
		t.Fatalf("abort with allow-write=false: %d %s", c, b)
	}
	if _, err := os_stat(g, ".pvcgw-uploads/"+s1.UploadID); err == nil {
		t.Fatal("the temp file is removed")
	}
	g.policy(allowAll)
	_, s2, _ := g.createUpload("tok-alice", "uid-1", "/a2.bin", 4, 4)
	g.policy(denyRead)
	if c, b, _ := g.call("tok-alice", "DELETE", base+"/uid-1/uploads/"+s2.UploadID, nil); c != 204 {
		t.Fatalf("abort with allow-read=false: %d %s", c, b)
	}
	g.policy(allowAll)
	if c, _ := g.get("tok-alice", "/uid-1/uploads/"+s2.UploadID); c != 404 {
		t.Fatalf("the session is gone: %d", c)
	}
}

func TestMountDeniedAnswers503ButIndexStillServes(t *testing.T) {
	g := chunked(t)
	g.put("a.txt", "hello")
	g.page("tok-alice", "path=/") // indexed while the PVC was still mountable
	g.r.resolve = func(_ string, d coordinator.Demand) (coordinator.Route, error) {
		if d == coordinator.DemandBrowse {
			return coordinator.Route{}, coordinator.ErrNoRoute
		}
		return coordinator.Route{}, coordinator.ErrPolicyMountDenied
	}
	for name, tc := range map[string]struct {
		method, path string
		body         any
	}{
		"mkdir":     {"POST", "/uid-1/mkdir", map[string]string{"path": "/d"}},
		"stat":      {"GET", "/uid-1/stat?path=/a.txt", nil},
		"live list": {"GET", "/uid-1/files?path=/&consistency=live", nil},
		"download":  {"GET", "/uid-1/download?path=/a.txt", nil},
		"upload":    {"POST", "/uid-1/uploads", map[string]any{"path": "/u", "size": 1}},
	} {
		c, b, _ := g.call("tok-alice", tc.method, base+tc.path, tc.body)
		t.Run(name, func(t *testing.T) { g.wantErr(503, "policy_mount_denied", c, b) })
	}
	p := g.page("tok-alice", "path=/&consistency=index-only")
	if p.Status != indexer.StatusOK || p.FilesystemAvailable || len(p.Entries) != 1 {
		t.Fatalf("the index keeps serving: %+v", p)
	}
	if g.r.openDemand() != 0 {
		t.Fatal("no demand left open")
	}
}

func TestFlipBackRestoresAccessAndRescans(t *testing.T) {
	g := newGW(t)
	g.put("a.txt", "hello")
	g.page("tok-alice", "path=/")
	g.policy(denyRead)
	g.srv.cfg.Indexer.EvictPVC(indexer.Key{ClusterID: "c1", PVCUID: "uid-1", PVUID: "pv-uid-1"}) // what OnPolicyRevoked does in cmd/gateway
	if c, _ := g.get("tok-alice", "/uid-1/files?path=/&consistency=index-only"); c != 403 {
		t.Fatalf("%d", c)
	}
	g.policy(allowAll)
	p := g.page("tok-alice", "path=/&consistency=index-only")
	if p.Status != indexer.StatusIndexMiss {
		t.Fatalf("the evicted index is empty until it is rebuilt: %+v", p.Page)
	}
	p = g.page("tok-alice", "path=/")
	if p.Status != indexer.StatusOK || len(p.Entries) != 1 || p.Entries[0].Name != "a.txt" {
		t.Fatalf("a normal listing rescans: %+v", p.Page)
	}
}

func TestStaticRouterLabelsGiveThePolicy(t *testing.T) {
	cfg := agent.LocalConfig{Agent: "http://127.0.0.1:8090", PVCs: []agent.LocalPVC{
		{UID: "a", PVUID: "pa", Namespace: "ns", Name: "a", Path: "x"},
		{UID: "b", PVUID: "pb", Namespace: "ns", Name: "b", Path: "y", Labels: map[string]string{coordinator.LabelAllowWrite: "false"}},
		{UID: "c", PVUID: "pc", Namespace: "ns", Name: "c", Path: "z", Labels: map[string]string{coordinator.LabelAllowRead: "False"}},
	}}
	r, err := NewStaticRouter(cfg, secret)
	must(t, err)
	a, _ := r.PVC("a")
	b, _ := r.PVC("b")
	c, _ := r.PVC("c")
	if p := a.Policy; !p.Mount || !p.Read || !p.Write {
		t.Fatalf("default %+v", p)
	}
	if p := b.Policy; !p.Read || p.Write || !p.Mount {
		t.Fatalf("%+v", p)
	}
	if p := c.Policy; p.Read || len(p.Invalid) != 1 {
		t.Fatalf("%+v", p)
	}
	if _, err := r.Resolve(t.Context(), "c", coordinator.DemandBrowse); err == nil {
		t.Fatal("an unreadable PVC has no route in local mode either")
	}
}

func TestLocalConfigExampleHasAReadOnlyPolicyForVolB(t *testing.T) {
	cfg, err := agent.LoadLocalConfig("../../deploy/local/local.json")
	must(t, err)
	r, err := NewStaticRouter(cfg, secret)
	must(t, err)
	if b, _ := r.PVC("local-vol-b"); b.Policy.Write || !b.Policy.Read {
		t.Fatalf("vol-b must demonstrate allow-write=false: %+v", b.Policy)
	}
	if a, _ := r.PVC("local-vol-a"); !a.Policy.Write {
		t.Fatalf("vol-a stays writable: %+v", a.Policy)
	}
}
