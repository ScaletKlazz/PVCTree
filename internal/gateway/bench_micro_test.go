package gateway

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"testing"
	"time"

	"pvc-gateway/internal/agent"
	"pvc-gateway/internal/coordinator"
)

// Hot paths inside the gateway: every API request authenticates and authorises; every error is classified; every
// keyed write goes through the idempotency cache; every transfer part takes a slot.

func BenchmarkAuthenticate(b *testing.B) {
	u, err := ParseUsers([]byte(usersJSON))
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if u.Authenticate("tok-alice") == nil {
			b.Fatal("no user")
		}
	}
}

func BenchmarkGrantPerm(b *testing.B) {
	u, err := ParseUsers([]byte(usersJSON))
	if err != nil {
		b.Fatal(err)
	}
	a := u.Authenticate("tok-alice")
	b.ReportAllocs()
	for b.Loop() {
		_ = a.perm("team", "data")
	}
}

func BenchmarkClassify(b *testing.B) {
	errs := []error{fs.ErrNotExist, coordinator.ErrWaiting, agent.ErrReadOnly, fmt.Errorf("wrapped: %w", agent.ErrStaleRoute), errors.New("unknown")}
	b.ReportAllocs()
	for b.Loop() {
		for _, e := range errs {
			_, _ = classify(e)
		}
	}
}

func BenchmarkIdempotency(b *testing.B) {
	c := newIdem(10_000, 10*time.Minute, time.Now)
	i := 0
	b.ReportAllocs()
	for b.Loop() {
		k := fmt.Sprintf("alice\x00key-%d", i%5000)
		i++
		if e, owner, _ := c.begin(k, "POST /x {}"); owner {
			c.finish(k, e, 200, []byte("{}"), "application/json")
		}
	}
}

func BenchmarkSlots(b *testing.B) {
	s := newSlots(64, 8)
	b.ReportAllocs()
	for b.Loop() {
		if !s.acquire("uid-1") {
			b.Fatal("no slot")
		}
		s.release("uid-1")
	}
}

func BenchmarkAgentToken(b *testing.B) {
	g := newGW(b)
	rt := g.r.route
	rt.PVCUID = "uid-1"
	b.ReportAllocs()
	for b.Loop() {
		if g.cfg.Agents.token(rt, "write") == "" {
			b.Fatal("empty token")
		}
	}
}

// End to end through the HTTP handler (real loopback agent): the requests a page makes most.
func BenchmarkHTTP(b *testing.B) {
	g := newGW(b)
	for i := range 2000 {
		g.put(fmt.Sprintf("d/f-%05d.bin", i), "x")
	}
	hc := &http.Client{Transport: NewTransport()}
	get := func(path string) {
		req, _ := http.NewRequest("GET", g.ts.URL+base+path, nil)
		req.Header.Set("Authorization", "Bearer tok-alice")
		resp, err := hc.Do(req)
		if err != nil {
			b.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			b.Fatalf("%s: %d", path, resp.StatusCode)
		}
	}
	get("/uid-1/files?path=/d&consistency=live&limit=200") // build the index once
	for _, c := range []struct{ name, path string }{
		{"files-index", "/uid-1/files?path=/d&limit=200"},
		{"stat", "/uid-1/stat?path=/d/f-00042.bin"},
		{"pvcs", "/pvcs"},
	} {
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				get(c.path)
			}
		})
	}
}
