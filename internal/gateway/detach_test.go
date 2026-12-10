package gateway

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"

	"pvc-gateway/internal/agent"
	"pvc-gateway/internal/auth"
)

// slowRename blocks Rename until release is closed, then performs it.
type slowRename struct {
	agent.LocalFS
	entered chan struct{}
	release chan struct{}
	once    *sync.Once
}

func (s slowRename) Rename(v agent.Volume, from, to string) error {
	s.once.Do(func() { close(s.entered) })
	<-s.release
	return s.LocalFS.Rename(v, from, to)
}

// A browser that stops waiting (client timeout, closed tab) must not turn a write that succeeded into a
// failure on retry: the frontend retries with the same Idempotency-Key and must get the one real outcome.
// Rename is used because, unlike a recursive delete, executing it twice fails the second time.
func TestWriteSurvivesClientDisconnectAndRetryReplays(t *testing.T) {
	g := newGW(t)
	g.put("a.txt", "x")
	ops := slowRename{entered: make(chan struct{}), release: make(chan struct{}), once: &sync.Once{}}
	srv := &agent.Server{Ops: ops, Volumes: func(uid string) (agent.Volume, bool) { return agent.Volume{UID: uid, Path: g.vol}, true }, Tokens: auth.Signer{Secret: secret}}
	g.r.mu.Lock()
	g.r.route.Addr = strings.TrimPrefix(serve(t, srv.Handler()), "http://")
	g.r.mu.Unlock()

	body := `{"from":"/a.txt","to":"/b.txt"}`
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "POST", g.ts.URL+base+"/uid-1/rename", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer tok-alice")
	req.Header.Set("Idempotency-Key", "slow-rename")
	done := make(chan error, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			resp.Body.Close()
		}
		done <- err
	}()
	<-ops.entered
	cancel() // the browser gives up while the agent is still working
	if err := <-done; err == nil {
		t.Fatal("client request should have been cancelled")
	}
	close(ops.release)

	c, b, _ := g.call("tok-alice", "POST", base+"/uid-1/rename", body, "Idempotency-Key", "slow-rename")
	if c != http.StatusOK {
		t.Fatalf("retry with the same key after a disconnect must report the real outcome (renamed), got %d %s", c, b)
	}
	if _, err := os_stat(g, "b.txt"); err != nil {
		t.Fatalf("b.txt must exist: %v", err)
	}
	if _, err := os_stat(g, "a.txt"); err == nil {
		t.Fatal("a.txt must be gone")
	}
}
