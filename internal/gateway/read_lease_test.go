package gateway

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"pvc-gateway/internal/agent"
	"pvc-gateway/internal/auth"
	"pvc-gateway/internal/coordinator"
	"pvc-gateway/internal/indexer"
)

func crossAgentDestination(g *gw, ops agent.Ops) string {
	dir := g.t.TempDir()
	s := &agent.Server{Ops: ops, Tokens: auth.Signer{Secret: secret, Now: g.clk.Now}, Now: g.clk.Now,
		Volumes: func(uid string) (agent.Volume, bool) { return agent.Volume{UID: uid, Path: dir}, uid == "uid-2" }}
	addr := serve(g.t, s.Handler())
	g.r.setPVC(pvcInfo("uid-2", "team", "other"))
	must(g.t, g.ix.Register(indexer.Key{ClusterID: "c1", PVCUID: "uid-2", PVUID: "pv-uid-2"}))
	g.r.resolve = func(uid string, _ coordinator.Demand) (coordinator.Route, error) {
		rt := g.r.route
		rt.PVCUID = uid
		if uid == "uid-2" {
			rt.Addr = addr
		}
		return rt, nil
	}
	return dir
}

func TestCrossAgentPullRenewsBeyondOneMinute(t *testing.T) {
	g := newGW(t, func(c *Config) { c.ChunkSize = 4; c.ReadLeaseRenewInterval = 10 * time.Millisecond })
	started := g.clk.Now()
	src := &agent.Server{Ops: agent.LocalFS{}, Tokens: auth.Signer{Secret: secret, Now: g.clk.Now}, Now: g.clk.Now,
		Volumes: func(uid string) (agent.Volume, bool) { return agent.Volume{UID: uid, Path: g.vol}, uid == "uid-1" }}
	h := src.Handler()
	renewed := make(chan struct{}, 1)
	var ranges, renewals atomic.Int32
	g.r.route.Addr = serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "PUT" && strings.Contains(r.URL.Path, "/read-leases/") {
			h.ServeHTTP(w, r)
			renewals.Add(1)
			if g.clk.Now().Sub(started) >= 45*time.Second {
				select {
				case renewed <- struct{}{}:
				default:
				}
			}
			return
		}
		if strings.HasSuffix(r.URL.Path, "/content") && ranges.Add(1) == 1 {
			h.ServeHTTP(w, r)
			g.clk.advance(45 * time.Second)
			select {
			case <-renewed:
				g.clk.advance(30 * time.Second)
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
			return
		}
		h.ServeHTTP(w, r)
	}))
	dst := crossAgentDestination(g, agent.LocalFS{})
	g.put("source", "0123456789ab")
	j := g.startJob("tok-alice", "uid-1", map[string]any{"kind": "copy", "paths": []string{"/source"}, "dst": map[string]string{"uid": "uid-2", "dir": "/"}})
	j = g.waitJob("tok-alice", j)
	b, err := os.ReadFile(filepath.Join(dst, "source"))
	must(t, err)
	if j.State != "done" || string(b) != "0123456789ab" || ranges.Load() < 3 || renewals.Load() < 2 || g.clk.Now().Sub(started) < 75*time.Second {
		t.Fatalf("long pull: job=%+v ranges=%d renewals=%d elapsed=%s", j, ranges.Load(), renewals.Load(), g.clk.Now().Sub(started))
	}
}

func TestCrossAgentMoveSkipDeletesSource(t *testing.T) {
	g := newGW(t)
	dst := crossAgentDestination(g, agent.LocalFS{})
	g.put("source", "source-content")
	must(t, os.WriteFile(filepath.Join(dst, "source"), []byte("existing-target"), 0o644))
	j := g.startJob("tok-alice", "uid-1", map[string]any{"kind": "move", "paths": []string{"/source"}, "dst": map[string]string{"uid": "uid-2", "dir": "/"}, "conflict": "skip"})
	j = g.waitJob("tok-alice", j)
	b, err := os.ReadFile(filepath.Join(dst, "source"))
	must(t, err)
	if j.State != "done" || j.Skipped != 1 || g.exists("source") || string(b) != "existing-target" {
		t.Fatalf("move + skip contract changed: %+v", j)
	}
}

func TestSourceReadLeaseRenewalFailureCancelsTransfer(t *testing.T) {
	g := newGW(t, func(c *Config) { c.ReadLeaseRenewInterval = 10 * time.Millisecond })
	src := &agent.Server{Ops: agent.LocalFS{}, Tokens: auth.Signer{Secret: secret}, Volumes: func(uid string) (agent.Volume, bool) { return agent.Volume{UID: uid, Path: g.vol}, uid == "uid-1" }}
	h := src.Handler()
	var renewals atomic.Int32
	g.r.route.Addr = serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "PUT" && strings.Contains(r.URL.Path, "/read-leases/") && renewals.Add(1) > 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"code":"forbidden","message":"revoked"}`))
			return
		}
		h.ServeHTTP(w, r)
	}))
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	route := g.r.route
	route.PVCUID = "uid-1"
	err := g.srv.withSourceReadLease(ctx, route, "/source", func(ctx context.Context, _ string) error { <-ctx.Done(); return ctx.Err() })
	if !errors.Is(err, agent.ErrForbidden) {
		t.Fatalf("renewal failure was not propagated: %v", err)
	}
}
