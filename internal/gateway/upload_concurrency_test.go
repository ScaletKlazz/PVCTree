package gateway

import (
	"io"
	"slices"
	"sync"
	"testing"
	"time"

	"pvc-gateway/internal/agent"
	"pvc-gateway/internal/auth"
	"pvc-gateway/internal/indexer"
)

type gatedUploadOps struct {
	agent.LocalFS
	partStarted, partResume         chan struct{}
	completeStarted, completeResume chan struct{}
	once                            sync.Once
}

func (o *gatedUploadOps) PutPart(v agent.Volume, id string, off, size int64, r io.Reader, hash string) error {
	if off == 0 && o.partStarted != nil {
		o.once.Do(func() { close(o.partStarted); <-o.partResume })
	}
	return o.LocalFS.PutPart(v, id, off, size, r, hash)
}
func (o *gatedUploadOps) CompleteUpload(v agent.Volume, id, target string, size int64) (indexer.Entry, string, error) {
	if o.completeStarted != nil {
		close(o.completeStarted)
		<-o.completeResume
	}
	return o.LocalFS.CompleteUpload(v, id, target, size)
}

func uploadAgent(g *gw, ops agent.Ops) {
	s := &agent.Server{Ops: ops, Tokens: auth.Signer{Secret: secret}, Volumes: func(uid string) (agent.Volume, bool) { return agent.Volume{UID: uid, Path: g.vol}, uid == "uid-1" }}
	g.r.route.Addr = serve(g.t, s.Handler())
}

func TestUploadRejectsOverlappingPartAndCompletion(t *testing.T) {
	g := newGW(t)
	o := &gatedUploadOps{partStarted: make(chan struct{}), partResume: make(chan struct{})}
	uploadAgent(g, o)
	_, up, _ := g.createUpload("tok-alice", "uid-1", "/result", 8, 4)
	bad := make(chan int, 1)
	go func() { c, _ := g.putPart("tok-alice", "uid-1", up.UploadID, 0, "EVIL", sha("FAIL")); bad <- c }()
	<-o.partStarted
	c, b := g.putPart("tok-alice", "uid-1", up.UploadID, 0, "GOOD", sha("GOOD"))
	g.wantErr(429, "too_many_transfers", c, b)
	// A different part is independent, so multi-part uploads remain parallel.
	if c, b := g.putPart("tok-alice", "uid-1", up.UploadID, 1, "TAIL", sha("TAIL")); c != 204 {
		t.Fatalf("independent part: %d %s", c, b)
	}
	c, b, _ = g.call("tok-alice", "POST", base+"/uid-1/uploads/"+up.UploadID+"/complete", nil)
	g.wantErr(409, "incomplete", c, b)
	c, b, _ = g.call("tok-alice", "DELETE", base+"/uid-1/uploads/"+up.UploadID, nil)
	g.wantErr(429, "too_many_transfers", c, b)
	g.clk.advance(25 * time.Hour)
	g.srv.SweepUploads(t.Context())
	if c, _ := g.get("tok-alice", "/uid-1/uploads/"+up.UploadID); c != 200 {
		t.Fatal("swept an active upload")
	}
	close(o.partResume)
	if c := <-bad; c != 400 {
		t.Fatalf("checksum failure: %d", c)
	}
	if c, b := g.putPart("tok-alice", "uid-1", up.UploadID, 0, "GOOD", sha("GOOD")); c != 204 {
		t.Fatalf("retry: %d %s", c, b)
	}
	// A successful part's identity cannot change while an earlier remote retry may still finish.
	c, b = g.putPart("tok-alice", "uid-1", up.UploadID, 0, "SWAP", sha("SWAP"))
	g.wantErr(400, "bad_part", c, b)
	c, b, _ = g.call("tok-alice", "POST", base+"/uid-1/uploads/"+up.UploadID+"/complete", nil)
	if c != 200 || g.read("result") != "GOODTAIL" {
		t.Fatalf("complete: %d %s", c, b)
	}
}

func TestUploadPartCannotStartDuringCommit(t *testing.T) {
	g := newGW(t)
	o := &gatedUploadOps{completeStarted: make(chan struct{}), completeResume: make(chan struct{})}
	uploadAgent(g, o)
	_, up, _ := g.createUpload("tok-alice", "uid-1", "/result", 4, 4)
	if c, _ := g.putPart("tok-alice", "uid-1", up.UploadID, 0, "GOOD", sha("GOOD")); c != 204 {
		t.Fatal(c)
	}
	done := make(chan int, 1)
	go func() {
		c, _, _ := g.call("tok-alice", "POST", base+"/uid-1/uploads/"+up.UploadID+"/complete", nil)
		done <- c
	}()
	<-o.completeStarted
	c, b := g.putPart("tok-alice", "uid-1", up.UploadID, 0, "GOOD", sha("GOOD"))
	g.wantErr(429, "too_many_transfers", c, b)
	close(o.completeResume)
	if c := <-done; c != 200 {
		t.Fatal(c)
	}
	if g.read("result") != "GOOD" {
		t.Fatal("commit changed")
	}
}

type ambiguousPartOps struct {
	agent.LocalFS
	once sync.Once
}

func (o *ambiguousPartOps) PutPart(v agent.Volume, id string, off, size int64, r io.Reader, hash string) error {
	err := o.LocalFS.PutPart(v, id, off, size, r, hash)
	o.once.Do(func() {
		if err == nil {
			err = io.ErrUnexpectedEOF
		}
	})
	return err
}

func TestFailedRetryCannotUnpinAmbiguousPart(t *testing.T) {
	g := newGW(t)
	uploadAgent(g, &ambiguousPartOps{})
	_, up, _ := g.createUpload("tok-alice", "uid-1", "/result", 4, 4)
	if c, _ := g.putPart("tok-alice", "uid-1", up.UploadID, 0, "GOOD", sha("GOOD")); c < 400 {
		t.Fatal("expected ambiguous failure")
	}
	c, b := g.putPart("tok-alice", "uid-1", up.UploadID, 0, "EVIL", sha("GOOD"))
	g.wantErr(400, "checksum_mismatch", c, b)
	c, b = g.putPart("tok-alice", "uid-1", up.UploadID, 0, "SWAP", sha("SWAP"))
	g.wantErr(400, "bad_part", c, b)
	if c, b := g.putPart("tok-alice", "uid-1", up.UploadID, 0, "GOOD", sha("GOOD")); c != 204 {
		t.Fatalf("retry %d %s", c, b)
	}
	c, b, _ = g.call("tok-alice", "POST", base+"/uid-1/uploads/"+up.UploadID+"/complete", nil)
	if c != 200 || g.read("result") != "GOOD" {
		t.Fatalf("complete %d %s", c, b)
	}
}

func TestUploadStatusUsesSessionLockOnly(t *testing.T) {
	g := newGW(t)
	_, a, _ := g.createUpload("tok-alice", "uid-1", "/large", 65536, 1)
	_, b, _ := g.createUpload("tok-alice", "uid-1", "/other", 4, 4)
	g.srv.umu.Lock()
	x := g.srv.uploads[a.UploadID]
	g.srv.umu.Unlock()
	x.mu.Lock()
	for i := range 65536 {
		x.parts[i] = true
	}
	locked := true
	defer func() {
		if locked {
			x.mu.Unlock()
		}
	}()
	first := make(chan int, 1)
	go func() { code, _ := g.get("tok-alice", "/uid-1/uploads/"+a.UploadID); first <- code }()
	other := make(chan int, 1)
	go func() { code, _ := g.get("tok-alice", "/uid-1/uploads/"+b.UploadID); other <- code }()
	select {
	case code := <-other:
		if code != 200 {
			t.Fatal(code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("one session blocked the registry")
	}
	x.mu.Unlock()
	locked = false
	if code := <-first; code != 200 {
		t.Fatal(code)
	}
	out := g.srv.out(x)
	if len(out.Parts) != 65536 || !slices.IsSorted(out.Parts) {
		t.Fatal("status must be complete and sorted")
	}
}

func BenchmarkUploadStatus65536Parts(b *testing.B) {
	x := &session{parts: make(map[int]bool, 65536)}
	for i := range 65536 {
		x.parts[i] = true
	}
	s := &Server{}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		_ = s.out(x)
	}
}
