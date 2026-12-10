package gateway

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"pvc-gateway/internal/agent"
	"pvc-gateway/internal/auth"
	"pvc-gateway/internal/coordinator"
)

// waitJob polls until the job is terminal (the gateway runs it in the background).
func (g *gw) waitJob(tok string, j0 jobJSON) jobJSON {
	id := j0.ID
	g.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		code, b := g.get(tok, "/"+j0.UID+"/jobs/"+id)
		if code != 200 {
			g.t.Fatalf("job %s: %d %s", id, code, b)
		}
		var j jobJSON
		must(g.t, json.Unmarshal(b, &j))
		if j.State == "done" || j.State == "failed" || j.State == "cancelled" {
			return j
		}
		if time.Now().After(deadline) {
			g.t.Fatalf("job did not finish: %+v", j)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (g *gw) startJob(tok, uid string, body any) jobJSON {
	g.t.Helper()
	code, b, _ := g.call(tok, "POST", base+"/"+uid+"/jobs", body)
	if code != 200 {
		g.t.Fatalf("create job: %d %s", code, b)
	}
	var j jobJSON
	must(g.t, json.Unmarshal(b, &j))
	return j
}

func (g *gw) read(rel string) string {
	g.t.Helper()
	b, err := os.ReadFile(filepath.Join(g.vol, filepath.FromSlash(rel)))
	must(g.t, err)
	return string(b)
}

func (g *gw) exists(rel string) bool {
	_, err := os.Lstat(filepath.Join(g.vol, filepath.FromSlash(rel)))
	return err == nil
}

func TestJobMoveSamePVC(t *testing.T) {
	g := newGW(t)
	g.put("a/x.txt", "x")
	g.put("b/keep.txt", "k")
	j := g.startJob("tok-alice", "uid-1", map[string]any{"kind": "move", "paths": []string{"/a/x.txt"}, "dst": map[string]string{"uid": "uid-1", "dir": "/b"}})
	j = g.waitJob("tok-alice", j)
	if j.State != "done" || j.FilesDone != 1 || g.exists("a/x.txt") || g.read("b/x.txt") != "x" {
		t.Fatalf("%+v", j)
	}
}

func TestJobCopyConflictPolicies(t *testing.T) {
	g := newGW(t)
	g.put("a.txt", "new")
	g.put("d/a.txt", "old")
	start := func(c string) jobJSON {
		j := g.startJob("tok-alice", "uid-1", map[string]any{"kind": "copy", "paths": []string{"/a.txt"}, "dst": map[string]string{"uid": "uid-1", "dir": "/d"}, "conflict": c})
		return g.waitJob("tok-alice", j)
	}
	// default is rename
	if j := start(""); j.State != "done" || g.read("d/a (1).txt") != "new" || g.read("d/a.txt") != "old" {
		t.Fatalf("rename: %+v", j)
	}
	if j := start("skip"); j.State != "done" || j.Skipped != 1 || g.read("d/a.txt") != "old" {
		t.Fatalf("skip: %+v", j)
	}
	if j := start("overwrite"); j.State != "done" || g.read("d/a.txt") != "new" {
		t.Fatalf("overwrite: %+v", j)
	}
	if code, b, _ := g.call("tok-alice", "POST", base+"/uid-1/jobs", map[string]any{"kind": "copy", "paths": []string{"/a.txt"}, "dst": map[string]string{"uid": "uid-1", "dir": "/d"}, "conflict": "merge"}); code != 400 {
		t.Fatalf("bad conflict: %d %s", code, b)
	}
}

func TestJobMoveIntoItselfRejected(t *testing.T) {
	g := newGW(t)
	g.put("d/sub/f", "x")
	code, b, _ := g.call("tok-alice", "POST", base+"/uid-1/jobs", map[string]any{"kind": "move", "paths": []string{"/d"}, "dst": map[string]string{"uid": "uid-1", "dir": "/d/sub"}})
	g.wantErr(400, "invalid_target", code, b)
}

func TestJobPermissions(t *testing.T) {
	g := newGW(t)
	g.put("a.txt", "x")
	g.r.setPVC(pvcInfo("uid-2", "team", "other"))
	// bob may read "data" (uid-1) only: copying out of it into a PVC he cannot write is refused
	code, b, _ := g.call("tok-bob", "POST", base+"/uid-1/jobs", map[string]any{"kind": "copy", "paths": []string{"/a.txt"}, "dst": map[string]string{"uid": "uid-2", "dir": "/"}})
	g.wantErr(403, "forbidden", code, b)
	// moving needs write on the source
	code, b, _ = g.call("tok-bob", "POST", base+"/uid-1/jobs", map[string]any{"kind": "move", "paths": []string{"/a.txt"}, "dst": map[string]string{"uid": "uid-1", "dir": "/x"}})
	g.wantErr(403, "forbidden", code, b)
	// the destination policy applies
	p := pvcInfo("uid-2", "team", "other")
	p.Policy.Write = false
	g.r.setPVC(p)
	code, b, _ = g.call("tok-alice", "POST", base+"/uid-1/jobs", map[string]any{"kind": "copy", "paths": []string{"/a.txt"}, "dst": map[string]string{"uid": "uid-2", "dir": "/"}})
	g.wantErr(403, "policy_write_denied", code, b)
	// a job is visible to its creator only
	j := g.startJob("tok-alice", "uid-1", map[string]any{"kind": "copy", "paths": []string{"/a.txt"}, "dst": map[string]string{"uid": "uid-1", "dir": "/"}})
	if code, _ := g.get("tok-carol", "/uid-1/jobs/"+j.ID); code != 404 {
		t.Fatalf("other user sees the job: %d", code)
	}
}

// Two PVCs behind one agent (the fixture's agent serves uid-1..3 from the same directory tree): a same-agent copy.
func TestJobCopyAcrossPVCsSameAgent(t *testing.T) {
	g := newGW(t)
	g.r.setPVC(pvcInfo("uid-2", "team", "other"))
	g.put("src/a.txt", strings.Repeat("a", 5000))
	must(t, os.MkdirAll(filepath.Join(g.vol, "dst"), 0o755)) // the picker only offers existing directories
	j := g.startJob("tok-alice", "uid-1", map[string]any{"kind": "copy", "paths": []string{"/src/a.txt"}, "dst": map[string]string{"uid": "uid-2", "dir": "/dst"}})
	j = g.waitJob("tok-alice", j)
	if j.State != "done" || j.Path != "same-agent" || g.read("dst/a.txt") != strings.Repeat("a", 5000) || j.BytesDone != 5000 {
		t.Fatalf("%+v", j)
	}
}

// Two agents: the destination agent pulls from the source agent; a cross-agent move deletes each source file after it lands.
func TestJobMoveAcrossAgents(t *testing.T) {
	g := newGW(t)
	vol2 := t.TempDir()
	as2 := &agent.Server{Ops: agent.LocalFS{}, Volumes: func(uid string) (agent.Volume, bool) { return agent.Volume{UID: uid, Path: vol2}, uid == "uid-2" },
		Tokens: auth.Signer{Secret: secret}, ScanBatch: 100}
	addr2 := serve(t, as2.Handler())
	g.r.setPVC(pvcInfo("uid-2", "team", "other"))
	g.r.resolve = func(uid string, d coordinator.Demand) (coordinator.Route, error) {
		rt := g.r.route
		rt.PVCUID = uid
		if uid == "uid-2" {
			rt.Addr = addr2
		}
		return rt, nil
	}
	g.put("d/one.txt", "1")
	g.put("d/two/three.txt", "3")
	must(t, os.MkdirAll(filepath.Join(vol2, "in"), 0o755))
	j := g.startJob("tok-alice", "uid-1", map[string]any{"kind": "move", "paths": []string{"/d"}, "dst": map[string]string{"uid": "uid-2", "dir": "/in"}})
	j = g.waitJob("tok-alice", j)
	rd := func(rel string) string {
		b, err := os.ReadFile(filepath.Join(vol2, filepath.FromSlash(rel)))
		must(t, err)
		return string(b)
	}
	if j.State != "done" || j.Path != "cross-agent" || j.FilesDone != 2 || rd("in/d/one.txt") != "1" || rd("in/d/two/three.txt") != "3" {
		t.Fatalf("%+v", j)
	}
	if g.exists("d/one.txt") || g.exists("d/two/three.txt") || g.exists("d") {
		t.Fatal("sources of a completed move must be gone")
	}
}

func TestJobMissingDestinationDirFails(t *testing.T) {
	g := newGW(t)
	g.put("a.txt", "x")
	j := g.startJob("tok-alice", "uid-1", map[string]any{"kind": "copy", "paths": []string{"/a.txt"}, "dst": map[string]string{"uid": "uid-1", "dir": "/nope"}})
	j = g.waitJob("tok-alice", j)
	if len(j.Failed) != 1 || j.Failed[0].Code != "not_found" || !g.exists("a.txt") {
		t.Fatalf("%+v", j)
	}
}

func TestJobCancel(t *testing.T) {
	g := newGW(t)
	for i := 0; i < 50; i++ {
		g.put("many/f"+strings.Repeat("x", i%3)+string(rune('a'+i%26))+string(rune('a'+i/26)), strings.Repeat("z", 1000))
	}
	j := g.startJob("tok-alice", "uid-1", map[string]any{"kind": "copy", "paths": []string{"/many"}, "dst": map[string]string{"uid": "uid-1", "dir": "/copy"}})
	code, b, _ := g.call("tok-alice", "DELETE", base+"/uid-1/jobs/"+j.ID, nil)
	if code != 200 {
		t.Fatalf("%d %s", code, b)
	}
	j = g.waitJob("tok-alice", j)
	if j.State != "cancelled" && j.State != "done" { // a fast copy may finish before the cancel lands
		t.Fatalf("%+v", j)
	}
}

func TestChmodNonRecursiveAndRecursive(t *testing.T) {
	g := newGW(t)
	g.put("d/a.txt", "x")
	g.put("d/sub/b.txt", "y")
	code, b, _ := g.call("tok-alice", "POST", base+"/uid-1/chmod", map[string]any{"paths": []string{"/d/a.txt"}, "mode": "600"})
	if code != 200 {
		t.Fatalf("%d %s", code, b)
	}
	if fi, _ := os.Stat(filepath.Join(g.vol, "d", "a.txt")); fi.Mode().Perm() != 0o600 && os.PathSeparator == '/' {
		t.Fatalf("mode %v", fi.Mode())
	}
	code, b, _ = g.call("tok-alice", "POST", base+"/uid-1/chmod", map[string]any{"paths": []string{"/d"}, "mode": "750", "recursive": true})
	if code != 200 {
		t.Fatalf("%d %s", code, b)
	}
	var j jobJSON
	must(t, json.Unmarshal(b, &j))
	if j.ID == "" || j.Kind != "chmod" {
		t.Fatalf("recursive chmod must be a job: %s", b)
	}
	if j = g.waitJob("tok-alice", j); j.State != "done" || j.FilesDone < 4 {
		t.Fatalf("%+v", j)
	}
	for _, bad := range []map[string]any{
		{"paths": []string{"/d"}},                 // nothing to change
		{"paths": []string{"/d"}, "mode": "4755"}, // setuid refused
		{"paths": []string{"/d"}, "mode": "rwx"},  // not octal
		{"paths": []string{"/d"}, "uid": -1},      // bad id
		{"paths": []string{}, "mode": "755"},      // no paths
	} {
		code, b, _ := g.call("tok-alice", "POST", base+"/uid-1/chmod", bad)
		if code != 400 {
			t.Fatalf("%v: %d %s", bad, code, b)
		}
	}
	code, b, _ = g.call("tok-bob", "POST", base+"/uid-1/chmod", map[string]any{"paths": []string{"/d"}, "mode": "700"})
	g.wantErr(403, "forbidden", code, b)
}

func TestJobListIsPerUser(t *testing.T) {
	g := newGW(t)
	g.put("a.txt", "x")
	g.startJob("tok-alice", "uid-1", map[string]any{"kind": "copy", "paths": []string{"/a.txt"}, "dst": map[string]string{"uid": "uid-1", "dir": "/"}})
	_, b := g.get("tok-alice", "/_jobs")
	var mine []jobJSON
	must(t, json.Unmarshal(b, &mine))
	_, b = g.get("tok-carol", "/_jobs")
	var theirs []jobJSON
	must(t, json.Unmarshal(b, &theirs))
	if len(mine) != 1 || len(theirs) != 0 {
		t.Fatalf("mine=%d theirs=%d", len(mine), len(theirs))
	}
	_ = http.StatusOK
}
