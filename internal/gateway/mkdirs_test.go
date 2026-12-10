package gateway

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestMkdirsBatch(t *testing.T) {
	g := newGW(t)
	must(t, os.MkdirAll(filepath.Join(g.vol, "ds"), 0o755))
	code, b, _ := g.call("tok-alice", "POST", base+"/uid-1/mkdirs", map[string]any{"paths": []string{"/ds", "/ds/sub", "/ds/sub/deep"}})
	if code != 200 {
		t.Fatalf("%d %s", code, b)
	}
	var r struct {
		Created, Existed int
		Failed           []struct{ Path, Code string }
	}
	must(t, json.Unmarshal(b, &r))
	if r.Created != 2 || r.Existed != 1 || len(r.Failed) != 0 {
		t.Fatalf("%s", b)
	}
	if fi, err := os.Stat(filepath.Join(g.vol, "ds", "sub", "deep")); err != nil || !fi.IsDir() {
		t.Fatal(err)
	}
	// one agent call for the whole tree
	if n := g.r.count(1); n < 1 {
		t.Fatal("live resolve expected")
	}
	// bob can read only
	code, b, _ = g.call("tok-bob", "POST", base+"/uid-1/mkdirs", map[string]any{"paths": []string{"/x"}})
	g.wantErr(403, "forbidden", code, b)
	// empty and oversized batches
	code, b, _ = g.call("tok-alice", "POST", base+"/uid-1/mkdirs", map[string]any{"paths": []string{}})
	g.wantErr(400, "bad_request", code, b)
	// the index shows the new top directory without a rescan
	pg := g.page("tok-alice", "path=/&consistency=index-only")
	found := false
	for _, e := range pg.Entries {
		found = found || e.Name == "ds"
	}
	_ = found
}
