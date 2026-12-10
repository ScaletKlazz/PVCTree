package gateway

import (
	"encoding/json"
	"net/http"
	"testing"

	"pvc-gateway/internal/coordinator"
	"pvc-gateway/internal/indexer"
)

func (g *gw) unbound() {
	g.t.Helper()
	info, _ := g.r.PVC("uid-1")
	info.Access, info.Unbound, info.PVName, info.PVUID = coordinator.AccessUnbound, true, "", ""
	g.r.setPVC(info)
	g.r.resolve = func(string, coordinator.Demand) (coordinator.Route, error) {
		return coordinator.Route{}, coordinator.ErrNotBound
	}
}

func TestUnboundIsListedWithItsAccess(t *testing.T) {
	g := newGW(t)
	g.unbound()
	c, b := g.get("tok-alice", "/pvcs")
	if c != 200 {
		t.Fatalf("%d %s", c, b)
	}
	var items []struct{ UID, Access string }
	must(t, json.Unmarshal(b, &items))
	if len(items) != 1 || items[0].UID != "uid-1" || items[0].Access != "Unbound" {
		t.Fatalf("%s", b)
	}
}

func TestUnboundIsNotBoundOnEveryEndpoint(t *testing.T) { // 409 pvc_not_bound, except consumers and index-only browsing
	g := newGW(t)
	g.put("a.txt", "hello")
	g.unbound()
	for name, tc := range map[string]struct {
		method, path string
		body         any
	}{
		"files default":   {"GET", "/uid-1/files?path=/", nil},
		"files live":      {"GET", "/uid-1/files?path=/&consistency=live", nil},
		"stat":            {"GET", "/uid-1/stat?path=/a.txt", nil},
		"download-url":    {"POST", "/uid-1/download-url", map[string]string{"path": "/a.txt"}},
		"download":        {"GET", "/uid-1/download?path=/a.txt", nil},
		"refresh":         {"POST", "/uid-1/index/refresh", map[string]string{"path": "/"}},
		"mkdir":           {"POST", "/uid-1/mkdir", map[string]string{"path": "/d"}},
		"rename":          {"POST", "/uid-1/rename", map[string]string{"from": "/a.txt", "to": "/b.txt"}},
		"delete":          {"DELETE", "/uid-1/files?path=/a.txt", nil},
		"upload create":   {"POST", "/uid-1/uploads", map[string]any{"path": "/u", "size": 1}},
		"upload status":   {"GET", "/uid-1/uploads/nope", nil},
		"upload part":     {"PUT", "/uid-1/uploads/nope/parts/0", "abcd"},
		"upload complete": {"POST", "/uid-1/uploads/nope/complete", nil},
	} {
		c, b, _ := g.call("tok-alice", tc.method, base+tc.path, tc.body, "X-Content-SHA256", sha("abcd"))
		t.Run(name, func(t *testing.T) { g.wantErr(409, "pvc_not_bound", c, b) })
	}
	// search answers with an empty, Unindexed page: nothing is indexed before the volume exists
	if c, b := g.get("tok-alice", "/uid-1/index/search?path=/&q=a"); c != 200 {
		t.Fatalf("search on an unbound PVC: %d %s", c, b)
	}
	// aborting an upload is cleanup: it must stay possible (the session itself is gone, so 404)
	if c, b, _ := g.call("tok-alice", "DELETE", base+"/uid-1/uploads/nope", nil); c != 404 {
		t.Fatalf("abort on an unbound PVC: %d %s", c, b)
	}
	// index-only browsing is not an error: it is an unindexed PVC like any other
	p := g.page("tok-alice", "path=/&consistency=index-only")
	if p.Status != indexer.StatusIndexMiss || p.Coverage != indexer.CoverageUnindexed || len(p.Entries) != 0 || p.FilesystemAvailable {
		t.Fatalf("%+v", p)
	}
	// consumers works without a volume: it only reads pods
	if c, b := g.get("tok-alice", "/uid-1/consumers"); c != 200 || string(b) != "{\"tasks\":[]}\n" {
		t.Fatalf("%d %s", c, b)
	}
	// /dl: the link, issued while bound, is refused at use time
	g.r.resolve = nil
	g.r.setPVC(pvcInfo("uid-1", "team", "data"))
	dl := g.dlToken("tok-alice", "uid-1", "/a.txt")
	g.unbound()
	resp, b, _ := g.dl(dl)
	g.wantErr(409, "pvc_not_bound", resp.StatusCode, b)
}

func TestBoundPVCPolicyUnboundIsClearedWhenItBinds(t *testing.T) {
	g := newGW(t)
	g.unbound()
	g.get("tok-alice", "/uid-1/files?path=/&consistency=index-only")
	g.r.setPVC(pvcInfo("uid-1", "team", "data")) // bound now
	g.r.resolve = nil
	if p := g.page("tok-alice", "path=/&consistency=live"); p.Status != indexer.StatusOK {
		t.Fatalf("%+v", p.Page)
	}
	if c, b := g.get("tok-alice", "/uid-1/stat?path=/"); c != 200 {
		t.Fatalf("%d %s", c, b)
	}
}

func TestStaticRouterUnboundWouldBeRefused(t *testing.T) { // local mode: an unbound PVC cannot happen, but the guard is shared
	if _, code := classify(coordinator.ErrNotBound); code != "pvc_not_bound" {
		t.Fatalf("%s", code)
	}
	_ = http.StatusConflict
}
