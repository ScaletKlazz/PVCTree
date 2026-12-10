package gateway

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"

	"pvc-gateway/internal/coordinator"
)

// Every successful live Resolve opens one demand in the coordinator and needs exactly one Release.

func TestDemandIsBalancedOnEveryPath(t *testing.T) {
	g := chunked(t)
	g.put("a.txt", alphabet)
	check := func(name string) {
		t.Helper()
		must(t, g.ix.Settle(context.Background())) // background prefetch scans hold a demand until they finish
		if n := g.r.openDemand(); n != 0 {
			t.Fatalf("%s: %d live demand(s) left open", name, n)
		}
	}
	g.call("tok-alice", "POST", base+"/uid-1/mkdir", map[string]string{"path": "/d"})
	check("mkdir ok")
	g.call("tok-alice", "POST", base+"/uid-1/mkdir", map[string]string{"path": "/d"}) // 409 from the agent
	check("mkdir conflict")
	g.call("tok-alice", "DELETE", base+"/uid-1/files?path=/nope", nil)
	check("delete missing")
	g.get("tok-alice", "/uid-1/stat?path=/nope")
	check("stat 404")
	g.page("tok-alice", "path=/&consistency=live") // scan
	check("scan")
	u := g.dlToken("tok-alice", "uid-1", "/a.txt")
	if _, b, err := g.dl(u); err != nil || string(b) != alphabet {
		t.Fatalf("%v %q", err, b)
	}
	check("download, 4 chunks")
	g.dl(u, "Range", "bytes=5-20")
	check("ranged download")
	g.dl(u, "Range", "bytes=999-")
	check("download 416")
	g.dl(g.dlToken("tok-alice", "uid-1", "/missing"))
	check("download 404")
	_, s, _ := g.createUpload("tok-alice", "uid-1", "/u.bin", 8, 4)
	g.putPart("tok-alice", "uid-1", s.UploadID, 0, "abcd", sha("abcd"))
	g.putPart("tok-alice", "uid-1", s.UploadID, 1, "efgh", sha("zzzz")) // checksum mismatch
	g.putPart("tok-alice", "uid-1", s.UploadID, 1, "efgh", sha("efgh"))
	g.call("tok-alice", "POST", base+"/uid-1/uploads/"+s.UploadID+"/complete", nil)
	check("upload with a failing part")
	g.call("tok-alice", "DELETE", base+"/uid-1/uploads/"+s.UploadID, nil)
	check("abort of a finished session")
	g.call("tok-alice", "POST", base+"/uid-1/rename", map[string]string{"from": "/d", "to": "/e"})
	check("rename")
	// a transfer refused by the caps never touched the coordinator
	g.srv.slots = newSlots(1, 1)
	g.srv.slots.acquire("uid-1")
	g.dl(u)
	check("429")
	g.srv.slots.release("uid-1")
	// a Resolve that fails opens nothing and nobody releases
	g.r.resolve = func(string, coordinator.Demand) (coordinator.Route, error) {
		return coordinator.Route{}, coordinator.ErrWaiting
	}
	g.call("tok-alice", "POST", base+"/uid-1/mkdir", map[string]string{"path": "/w"})
	g.dl(g.dlToken("tok-alice", "uid-1", "/a.txt"))
	check("failed resolves")
}

func TestDownloadHoldsOneDemandPerChunkNotPerDownload(t *testing.T) {
	g := chunked(t)
	g.put("a.txt", alphabet)
	seen := make(chan int, 16)
	addr := newCutter(t, g, func(n int, w http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/content") {
			seen <- g.r.openDemand()
		}
		return false
	})
	g.route(addr)
	if _, b, err := g.dl(g.dlToken("tok-alice", "uid-1", "/a.txt")); err != nil || string(b) != alphabet {
		t.Fatalf("%v %q", err, b)
	}
	close(seen)
	for n := range seen {
		if n != 1 {
			t.Fatalf("while a chunk is fetched exactly one demand is open, saw %d", n)
		}
	}
	if g.r.openDemand() != 0 || g.r.maxDemand != 1 {
		t.Fatalf("open=%d max=%d: demand must not pile up over the chunks of one download", g.r.openDemand(), g.r.maxDemand)
	}
}

func TestConcurrentOpsOneFinishesEarlyDemandStaysHeld(t *testing.T) { // the counter, seen through the HTTP API
	g := newGW(t)
	g.put("slow.txt", "x")
	release := make(chan struct{})
	entered := make(chan struct{}, 4)
	slow := newCutter(t, g, func(n int, w http.ResponseWriter, r *http.Request) bool {
		if r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/stat") && r.URL.Query().Get("path") == "/slow.txt" {
			entered <- struct{}{}
			<-release
		}
		return false
	})
	g.route(slow)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); g.get("tok-alice", "/uid-1/stat?path=/slow.txt") }() // op A: still running
	<-entered
	if c, _, _ := g.call("tok-alice", "POST", base+"/uid-1/mkdir", map[string]string{"path": "/fast"}); c != 200 { // op B: finishes early
		t.Fatal(c)
	}
	if n := g.r.openDemand(); n != 1 {
		t.Fatalf("B finished, A has not: exactly A's demand must remain open, got %d", n)
	}
	close(release)
	wg.Wait()
	if n := g.r.openDemand(); n != 0 {
		t.Fatalf("both finished: %d", n)
	}
	if g.r.maxDemand != 2 {
		t.Fatalf("the two operations overlapped, max concurrent demand was %d", g.r.maxDemand)
	}
}
