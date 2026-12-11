package coordinator

import (
	"context"
	"errors"
	"net"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"pvc-gateway/internal/agent"
	"pvc-gateway/internal/auth"
)

func TestRestartRecoversSurvivingAgentGeneration(t *testing.T) {
	for _, temporary := range []bool{false, true} {
		t.Run(strconv.FormatBool(temporary), func(t *testing.T) {
			f := newFix(t)
			secret := master
			if temporary {
				secret = DeriveAgentSecret(master, "uid-1")
			}
			signer := auth.Signer{Secret: secret, Now: f.clk.Now}
			v := agent.Volume{UID: "uid-1", Path: t.TempDir()}
			a := &agent.Server{Ops: agent.LocalFS{}, Tokens: signer, Volumes: func(uid string) (agent.Volume, bool) { return v, uid == v.UID }}
			ts := httptest.NewServer(a.Handler())
			defer ts.Close()
			client := &agent.Client{Base: ts.URL}
			tok := func(perm string, gen uint64) string {
				s, err := signer.Sign(auth.AgentClaims{UID: v.UID, Perm: perm, Gen: gen, Exp: f.clk.Now().Add(time.Minute).Unix()})
				must(t, err)
				return s
			}
			must(t, client.Fence(t.Context(), v.UID, tok(auth.PermFence, 8)))
			f.c.hooks.Generation = func(ctx context.Context, _ Route) (uint64, error) {
				return client.Generation(ctx, v.UID, tok(auth.PermFence, 0))
			}
			f.c.hooks.Fence = func(ctx context.Context, _ Route, gen uint64) error {
				return client.Fence(ctx, v.UID, tok(auth.PermFence, gen))
			}
			f.std()
			if temporary {
				host, port, err := net.SplitHostPort(strings.TrimPrefix(ts.URL, "http://"))
				must(t, err)
				n, err := strconv.Atoi(port)
				must(t, err)
				f.c.cfg.AgentPort = n
				pod := f.existingAgent(corev1.PodRunning, true)
				pod.Status.PodIP = host
				_, err = f.cs.CoreV1().Pods(ns).UpdateStatus(t.Context(), pod, metav1.UpdateOptions{})
				must(t, err)
			} else {
				f.workload("node-a", strings.TrimPrefix(ts.URL, "http://"), 7)
			}
			for range 3 {
				f.rec(v.UID)
			}
			rt, err := f.resolve(DemandLive)
			must(t, err)
			defer f.c.Release(v.UID)
			if rt.Gen != 9 {
				t.Fatalf("recovered generation = %d, want 9", rt.Gen)
			}
			_, err = client.Stat(t.Context(), v.UID, tok(auth.PermRead, rt.Gen), "/")
			must(t, err)
			_, err = client.Stat(t.Context(), v.UID, tok(auth.PermRead, 8), "/")
			isErr(t, err, agent.ErrStaleRoute)
		})
	}
}

func TestPublishUsesBothAgentHighWaterMarks(t *testing.T) {
	f := newFix(t)
	st := &pvcState{gen: 1, route: &Route{Addr: "old", Gen: 1}}
	var fenced []fenceRec
	f.c.hooks.Generation = func(_ context.Context, r Route) (uint64, error) {
		if r.Addr == "old" {
			return 20, nil
		}
		return 8, nil
	}
	f.c.hooks.Fence = func(_ context.Context, r Route, gen uint64) error {
		fenced = append(fenced, fenceRec{r, gen})
		return nil
	}
	must(t, f.c.publish(t.Context(), st, Route{Addr: "new"}))
	if st.route.Gen != 21 || len(fenced) != 2 || fenced[0].Old.Addr != "new" || fenced[1].Old.Addr != "old" || fenced[1].NewGen != 21 {
		t.Fatalf("route=%+v fences=%+v", st.route, fenced)
	}
}

func TestPublishFailsClosedOnRecoveryFailure(t *testing.T) {
	f := newFix(t)
	for _, failFence := range []bool{false, true} {
		st := &pvcState{}
		fail := errors.New("agent unavailable")
		f.c.hooks.Generation = func(context.Context, Route) (uint64, error) {
			if !failFence {
				return 0, fail
			}
			return 8, nil
		}
		f.c.hooks.Fence = func(context.Context, Route, uint64) error { return fail }
		if err := f.c.publish(t.Context(), st, Route{Addr: "new"}); err == nil || st.route != nil {
			t.Fatalf("published despite failed recovery: %+v %v", st.route, err)
		}
	}
}
