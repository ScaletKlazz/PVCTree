package coordinator

import (
	"context"
	"testing"
	"time"
)

// A live Resolve on a PVC that already has a route must not call the API server: every file request goes through it, and
// client-go's default limiter (5 QPS) turned three calls per request into 1.5-3 s of queueing on a busy page.
func TestLiveResolveWithRouteMakesNoAPICalls(t *testing.T) {
	f := newFix(t)
	f.std()
	f.rec("uid-1")
	f.workload("n1", "198.51.100.1:8090", 7)
	f.rec("uid-1")
	rt, err := f.c.Resolve(context.Background(), "uid-1", DemandLive)
	must(t, err)
	f.c.Release("uid-1")
	f.cs.ClearActions()
	for range 20 {
		got, err := f.c.Resolve(context.Background(), "uid-1", DemandLive)
		must(t, err)
		if got.Gen != rt.Gen || got.Addr != rt.Addr {
			t.Fatalf("route changed: %+v vs %+v", got, rt)
		}
		f.c.Release("uid-1")
	}
	if n := len(f.cs.Actions()); n != 0 {
		t.Fatalf("%d API calls for 20 resolves with a route: %v", n, f.cs.Actions())
	}
}

// Without a route the request still reconciles right away (a temporary agent must be started for it).
func TestLiveResolveWithoutRouteStillReconciles(t *testing.T) {
	f := newFix(t)
	f.std()
	f.rec("uid-1")
	f.cs.ClearActions()
	_, err := f.c.Resolve(context.Background(), "uid-1", DemandLive)
	isErr(t, err, ErrWaiting)
	if len(f.cs.Actions()) == 0 {
		t.Fatal("a PVC without a route must be reconciled on a live request")
	}
	if f.creates("pods") != 1 {
		t.Fatalf("agent pods created: %d", f.creates("pods"))
	}
}

// The fast path keeps the demand bookkeeping: an idle-reclaim (when configured) still sees the activity.
func TestLiveResolveFastPathCountsDemandAndActivity(t *testing.T) {
	f := newFix(t)
	f.std()
	f.rec("uid-1")
	f.workload("n1", "198.51.100.1:8090", 7)
	f.rec("uid-1")
	f.clk.advance(time.Minute)
	_, err := f.c.Resolve(context.Background(), "uid-1", DemandLive)
	must(t, err)
	st := f.c.lookup("uid-1")
	f.c.mu.Lock()
	d, act := st.demand, st.lastActivity
	f.c.mu.Unlock()
	if d != 1 || !act.Equal(f.clk.Now()) {
		t.Fatalf("demand %d, activity %v (now %v)", d, act, f.clk.Now())
	}
	f.c.Release("uid-1")
}
