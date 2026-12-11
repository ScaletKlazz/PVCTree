package gateway

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"pvc-gateway/internal/agent"
	"pvc-gateway/internal/auth"
)

type revokeJobOps struct {
	agent.LocalFS
	first            sync.Once
	afterFirst       func()
	started, stopped chan struct{}
}

func (o *revokeJobOps) wait(ctx context.Context) error {
	close(o.started)
	<-ctx.Done()
	close(o.stopped)
	return ctx.Err()
}
func (o *revokeJobOps) CopyLocalDetailed(ctx context.Context, src agent.Volume, from string, dst agent.Volume, to string, conflict agent.Conflict, emit func(agent.Progress) error) (agent.TransferResult, error) {
	if o.started != nil {
		return agent.TransferResult{}, o.wait(ctx)
	}
	r, err := o.LocalFS.CopyLocalDetailed(ctx, src, from, dst, to, conflict, emit)
	o.first.Do(o.afterFirst)
	return r, err
}
func (o *revokeJobOps) Chmod(ctx context.Context, _ agent.Volume, _ []string, _ *agent.ChmodSpec, _ func(agent.Progress) error) (agent.ChmodResult, error) {
	return agent.ChmodResult{}, o.wait(ctx)
}

func (o *revokeJobOps) PullDetailed(ctx context.Context, _ agent.Volume, _, _, _, _, _ string, _ agent.Conflict, _ int64, _ func(agent.Progress) error) (agent.TransferResult, error) {
	return agent.TransferResult{}, o.wait(ctx)
}

func TestJobRechecksPermissionsBeforeNextFile(t *testing.T) {
	for _, revoke := range []string{"policy", "grant", "rebind"} {
		t.Run(revoke, func(t *testing.T) {
			g := newGW(t, func(c *Config) { c.PolicyCheckInterval = time.Hour })
			g.put("first", "first")
			g.put("second", "second")
			g.put("dest/keep", "keep")
			o := &revokeJobOps{afterFirst: func() {
				if revoke == "grant" {
					u, err := ParseUsers([]byte(`{"users":[{"name":"alice","token":"tok-alice","grants":[{"namespace":"team","pvc":"*","perm":"read"}]}]}`))
					must(t, err)
					g.srv.SetUsers(u)
				} else {
					p, _ := g.r.PVC("uid-1")
					if revoke == "policy" {
						p.Policy.Write = false
					} else {
						p.PVUID = "replacement"
					}
					g.r.setPVC(p)
				}
			}}
			uploadAgent(g, o)
			j := g.startJob("tok-alice", "uid-1", map[string]any{"kind": "copy", "paths": []string{"/first", "/second"}, "dst": map[string]string{"uid": "uid-1", "dir": "/dest"}})
			j = g.waitJob("tok-alice", j)
			if j.State != "failed" || j.Error == nil || !g.exists("dest/first") || g.exists("dest/second") {
				t.Fatalf("job continued after revocation: %+v", j)
			}
		})
	}
}

func TestPolicyRevocationCancelsSilentRunningJobs(t *testing.T) {
	for _, kind := range []string{"copy", "chmod"} {
		t.Run(kind, func(t *testing.T) {
			g := newGW(t, func(c *Config) { c.PolicyCheckInterval = 10 * time.Millisecond })
			o := &revokeJobOps{started: make(chan struct{}), stopped: make(chan struct{})}
			uploadAgent(g, o)
			g.put("source", "source")
			g.put("dest/keep", "keep")
			var j jobJSON
			if kind == "copy" {
				j = g.startJob("tok-alice", "uid-1", map[string]any{"kind": "copy", "paths": []string{"/source"}, "dst": map[string]string{"uid": "uid-1", "dir": "/dest"}})
			} else {
				code, b, _ := g.call("tok-alice", "POST", base+"/uid-1/chmod", map[string]any{"paths": []string{"/source"}, "mode": "644", "recursive": true})
				if code != 200 {
					t.Fatalf("chmod %d %s", code, b)
				}
				must(t, json.Unmarshal(b, &j))
			}
			select {
			case <-o.started:
			case <-time.After(3 * time.Second):
				t.Fatal("job did not start")
			}
			p, _ := g.r.PVC("uid-1")
			p.Policy.Write = false
			g.r.setPVC(p)
			select {
			case <-o.stopped:
			case <-time.After(3 * time.Second):
				t.Fatal("silent agent operation was not cancelled")
			}
			j = g.waitJob("tok-alice", j)
			if j.State != "failed" || j.Error == nil || j.Error.Code != "policy_write_denied" {
				t.Fatalf("wrong terminal state: %+v", j)
			}
		})
	}
}

func TestJobAccessRejectsAlreadyRevokedPolicy(t *testing.T) {
	g := newGW(t)
	p, err := g.srv.forPVC(g.srv.users.Load().ByName("alice"), "uid-1", auth.PermWrite)
	must(t, err)
	info := p.info
	info.Policy.Write = false
	g.r.setPVC(info)
	ran := false
	err = g.srv.withJobAccess(t.Context(), "alice", []jobAccess{{p, auth.PermWrite}}, func(context.Context) error { ran = true; return nil })
	if err == nil || ran {
		t.Fatal("revoked operation was started")
	}
}

func TestCrossAgentRevocationCancelsPullAndPreservesMoveSource(t *testing.T) {
	g := newGW(t, func(c *Config) { c.PolicyCheckInterval = 10 * time.Millisecond })
	o := &revokeJobOps{started: make(chan struct{}), stopped: make(chan struct{})}
	crossAgentDestination(g, o)
	g.put("source", "source-content")
	j := g.startJob("tok-alice", "uid-1", map[string]any{"kind": "move", "paths": []string{"/source"}, "dst": map[string]string{"uid": "uid-2", "dir": "/"}})
	select {
	case <-o.started:
	case <-time.After(3 * time.Second):
		t.Fatal("pull did not start")
	}
	p, _ := g.r.PVC("uid-2")
	p.Policy.Write = false
	g.r.setPVC(p)
	select {
	case <-o.stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("pull survived destination revocation")
	}
	j = g.waitJob("tok-alice", j)
	if j.State != "failed" || j.Error == nil || j.Error.Code != "policy_write_denied" || !g.exists("source") {
		t.Fatalf("revoked move: %+v", j)
	}
}

type remoteCancelOps struct{ agent.LocalFS }

func (remoteCancelOps) CopyLocalDetailed(context.Context, agent.Volume, string, agent.Volume, string, agent.Conflict, func(agent.Progress) error) (agent.TransferResult, error) {
	return agent.TransferResult{}, context.Canceled
}

func TestRemoteCancellationCannotReportJobSuccess(t *testing.T) {
	g := newGW(t)
	uploadAgent(g, remoteCancelOps{})
	g.put("source", "source")
	g.put("dest/keep", "keep")
	j := g.startJob("tok-alice", "uid-1", map[string]any{"kind": "copy", "paths": []string{"/source"}, "dst": map[string]string{"uid": "uid-1", "dir": "/dest"}})
	j = g.waitJob("tok-alice", j)
	if j.State != "failed" || j.Error == nil || g.exists("dest/source") {
		t.Fatalf("remote cancellation reported success: %+v", j)
	}
}
