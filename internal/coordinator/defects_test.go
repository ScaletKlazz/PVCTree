package coordinator

import (
	"context"
	"errors"
	"net"
	"syscall"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ---------- demand is a counter (Release) ----------

func TestDemandIsACounter(t *testing.T) { // two concurrent callers: the first Release must not end the second one's demand
	f := newFix(t)
	f.std()
	f.startAgent()                  // caller A: successful live Resolve
	_, err := f.resolve(DemandLive) // caller B
	must(t, err)
	f.c.Release("uid-1") // A is done
	f.clk.advance(10 * time.Minute)
	f.rec("uid-1")
	if !f.hasPod(agentName("uid-1")) {
		t.Fatal("B still uses the agent: the idle clock must not run while one demand is open")
	}
	f.c.Release("uid-1") // B is done: the counter reaches 0, the idle clock starts
	f.clk.advance(119 * time.Second)
	f.rec("uid-1")
	if !f.hasPod(agentName("uid-1")) {
		t.Fatal("deleted before IdleTTL")
	}
	f.clk.advance(2 * time.Second)
	f.rec("uid-1")
	if f.hasPod(agentName("uid-1")) {
		t.Fatal("idle clock must start when the counter reaches 0")
	}
}

func TestFailedResolveLeavesNoDemand(t *testing.T) { // a Resolve that returned an error is never followed by a Release
	f := newFix(t)
	f.std()
	_, err := f.resolve(DemandLive)
	isErr(t, err, ErrWaiting) // creates the agent; the caller got an error and will not call Release
	f.markReady("uid-1")
	f.clk.advance(10 * time.Minute) // nobody asked again, well past IdleTTL + the startup grace
	f.rec("uid-1")
	if f.hasPod(agentName("uid-1")) {
		t.Fatal("an unanswered request must not keep the agent alive forever")
	}
}

func TestExtraReleaseDoesNotCancelLaterDemand(t *testing.T) {
	f := newFix(t)
	f.std()
	f.startAgent()
	f.c.Release("uid-1")
	f.c.Release("uid-1") // a stray extra Release must not push the counter below 0
	_, err := f.resolve(DemandLive)
	must(t, err)
	f.clk.advance(time.Hour)
	f.rec("uid-1")
	if !f.hasPod(agentName("uid-1")) {
		t.Fatal("the new demand was cancelled by the stray Release")
	}
}

// ---------- fence / release deadline ----------

type tcErr struct{ timeout bool }

func (tcErr) Error() string   { return "connection refused" }
func (e tcErr) Timeout() bool { return e.timeout }
func (tcErr) Temporary() bool { return true }

var _ net.Error = tcErr{}

func fenceCfg(c *Config) {
	c.FenceTimeout = 150 * time.Millisecond
	c.NodeSyncInterval = 30 * time.Second
}

func hangFence(ctx context.Context, _ Route, _ uint64) error { <-ctx.Done(); return ctx.Err() }

// reconcileWithin fails the test instead of hanging when a reconcile blocks.
func (f *fix) reconcileWithin(d time.Duration) error {
	f.t.Helper()
	done := make(chan error, 1)
	go func() { done <- f.c.Reconcile(context.Background(), "uid-1") }()
	select {
	case err := <-done:
		return err
	case <-time.After(d):
		f.t.Fatalf("Reconcile blocked for more than %v", d)
		return nil
	}
}

func TestFenceHangWithGoneAgentStillSwitches(t *testing.T) {
	f := newFix(t, fenceCfg)
	f.std()
	old := f.startAgent()
	f.c.hooks.Fence = hangFence
	must(t, f.cs.CoreV1().Pods(ns).Delete(context.Background(), agentName("uid-1"), metav1.DeleteOptions{})) // the agent is gone
	f.workload("n1", nodeAddr, 9)
	start := time.Now()
	must(t, f.reconcileWithin(10*time.Second))
	if el := time.Since(start); el < 100*time.Millisecond {
		t.Fatalf("the fence call must have been given its timeout first, took %v", el)
	}
	r, err := f.resolve(DemandBrowse)
	if err != nil || r.Source != SourceWorkload || r.Gen != old.Gen+1 {
		t.Fatalf("the switch must complete once the old agent is known to be gone: %+v %v", r, err)
	}
}

func TestFenceTimeoutWithLiveAgentKeepsOldRoute(t *testing.T) {
	f := newFix(t, fenceCfg)
	f.std()
	old := f.startAgent()
	f.c.hooks.Fence = hangFence
	f.workload("n1", nodeAddr, 9) // the old agent pod is still Running with the routed IP
	if err := f.reconcileWithin(10 * time.Second); err == nil {
		t.Fatal("a fence that times out against a live agent must fail the reconcile (retry with backoff)")
	}
	if r, _ := f.resolve(DemandBrowse); r != old {
		t.Fatalf("the old route must stay while an old-generation agent may still accept writes: %+v", r)
	}
	if !f.hasPod(agentName("uid-1")) {
		t.Fatal("the old agent must not be deleted")
	}
	// the agent answers again: the retry completes the switch
	f.c.hooks.Fence = func(context.Context, Route, uint64) error { return nil }
	f.rec("uid-1")
	if r, _ := f.resolve(DemandBrowse); r.Source != SourceWorkload || r.Gen != old.Gen+1 {
		t.Fatalf("%+v", r)
	}
}

func TestFenceConnectionErrorRules(t *testing.T) {
	for name, tc := range map[string]struct {
		err      error
		podGone  bool
		wantSwap bool
	}{
		"refused, agent gone":            {tcErr{}, true, true},
		"timeout error, agent gone":      {tcErr{timeout: true}, true, true},
		"refused, agent present":         {tcErr{}, false, false},
		"wrapped op error, agent gone":   {&net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}, true, true},
		"rejected by agent, agent gone":  {errors.New("agent: forbidden"), true, false}, // not a transport failure: do not guess
		"rejected by agent, agent there": {errors.New("agent: forbidden"), false, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFix(t, fenceCfg)
			f.std()
			f.startAgent()
			f.c.hooks.Fence = func(context.Context, Route, uint64) error { return tc.err }
			if tc.podGone {
				must(t, f.cs.CoreV1().Pods(ns).Delete(context.Background(), agentName("uid-1"), metav1.DeleteOptions{}))
			}
			f.workload("n1", nodeAddr, 9)
			err := f.c.Reconcile(context.Background(), "uid-1")
			r, _ := f.resolve(DemandBrowse)
			if tc.wantSwap && (err != nil || r.Source != SourceWorkload) {
				t.Fatalf("want a completed switch: %v %+v", err, r)
			}
			if !tc.wantSwap && (err == nil || r.Source == SourceWorkload) {
				t.Fatalf("want the old route kept: %v %+v", err, r)
			}
		})
	}
}

func TestReplacedAgentPodCountsAsGone(t *testing.T) { // same pod name, new IP: the routed agent no longer exists
	f := newFix(t, fenceCfg)
	f.std()
	f.startAgent()
	f.c.hooks.Fence = func(context.Context, Route, uint64) error { return tcErr{} }
	f.setPod(agentName("uid-1"), func(p *corev1.Pod) { p.Status.PodIP = "198.51.100.8" })
	f.workload("n1", nodeAddr, 9)
	f.rec("uid-1")
	if r, _ := f.resolve(DemandBrowse); r.Source != SourceWorkload {
		t.Fatalf("%+v", r)
	}
}

func TestAgentGoneForNodeAgents(t *testing.T) {
	f := newFix(t, fenceCfg)
	route := Route{Source: SourceWorkload, Node: "n1", Addr: nodeAddr, MountPath: "/m/1", PVCUID: "uid-1", Namespace: ns}
	gone := func() bool { return f.c.agentGone(context.Background(), route) }
	mount := NodeMount{PodUID: "p", VolumeName: "pv-1", MountPath: "/m/1"}
	if !gone() {
		t.Fatal("a node that never reported is gone")
	}
	f.c.ReportMounts("n1", nodeAddr, []NodeMount{mount})
	if gone() {
		t.Fatal("a fresh report that lists the mount means the agent serves it")
	}
	f.clk.advance(59 * time.Second)
	if gone() {
		t.Fatal("two sync intervals have not passed yet")
	}
	f.clk.advance(2 * time.Second)
	if !gone() {
		t.Fatal("no report for more than 2x the sync interval: the node agent is gone")
	}
	f.c.ReportMounts("n1", nodeAddr, []NodeMount{{PodUID: "p", VolumeName: "pv-1", MountPath: "/m/other"}})
	if !gone() {
		t.Fatal("the mount is no longer reported: the agent stops serving it")
	}
	f.c.ReportMounts("n1", "198.51.100.7:8090", []NodeMount{mount})
	if !gone() {
		t.Fatal("the node agent now has another address: the old one is gone")
	}
	f.c.ReportMounts("n1", nodeAddr, []NodeMount{mount})
	if gone() {
		t.Fatal("reporting again with the mount")
	}
}

func TestReleaseVolumeHangDoesNotBlockReconcile(t *testing.T) { // T-SW-03 with a hung node agent
	f := newFix(t, fenceCfg)
	f.rwo()
	f.va("va", "node-a", "pv-1", true)
	f.workload("node-a", nodeAddr, 9)
	f.rec("uid-1")
	if _, err := f.resolve(DemandLive); err != nil {
		t.Fatal(err)
	}
	f.c.hooks.ReleaseVolume = func(ctx context.Context, _ Route, _ string) error { <-ctx.Done(); return ctx.Err() }
	f.setPod("job-node-a", func(p *corev1.Pod) { now := metav1.NewTime(f.clk.Now()); p.DeletionTimestamp = &now })
	err := f.reconcileWithin(10 * time.Second)
	if err == nil {
		t.Fatal("the node agent is still reporting the mount: the release must be retried")
	}
	if _, rerr := f.resolve(DemandBrowse); !errors.Is(rerr, ErrNoRoute) {
		t.Fatalf("the route is revoked even though the release call hung: %v", rerr)
	}
	// the node agent stops reporting altogether: nothing is left to release
	f.clk.advance(61 * time.Second)
	if err := f.reconcileWithin(10 * time.Second); err != nil {
		t.Fatalf("a node agent that is gone cannot be asked to release: %v", err)
	}
	if f.c.lookup("uid-1").release != nil {
		t.Fatal("the release obligation must be dropped")
	}
}

func TestPVCDeletionIsNotBlockedByAHungRelease(t *testing.T) {
	f := newFix(t, fenceCfg)
	f.rwo()
	f.workload("node-a", nodeAddr, 9)
	f.rec("uid-1")
	f.c.hooks.ReleaseVolume = func(ctx context.Context, _ Route, _ string) error { <-ctx.Done(); return ctx.Err() }
	f.setPod("job-node-a", func(p *corev1.Pod) { now := metav1.NewTime(f.clk.Now()); p.DeletionTimestamp = &now })
	_ = f.reconcileWithin(10 * time.Second)
	f.markDeleting("data")
	if err := f.reconcileWithin(10 * time.Second); err != nil {
		t.Fatal(err)
	}
	if f.access("uid-1") != AccessDeleting || len(f.del) != 1 {
		t.Fatalf("access %s, OnDeleted %d", f.access("uid-1"), len(f.del))
	}
}

// ---------- tombstones ----------

func TestCoordinatorPrunesTombstones(t *testing.T) {
	f := newFix(t, func(c *Config) { c.TombstoneTTL = 24 * time.Hour })
	f.std()
	f.startAgent()
	must(t, f.cs.CoreV1().PersistentVolumeClaims(ns).Delete(context.Background(), "data", metav1.DeleteOptions{}))
	f.rec("uid-1")
	if len(f.del) != 1 {
		t.Fatal("setup")
	}
	f.clk.advance(23 * time.Hour)
	f.rec("uid-1")
	if _, ok := f.c.PVC("uid-1"); !ok {
		t.Fatal("the tombstone must survive the retention window")
	}
	if _, err := f.resolve(DemandLive); !errors.Is(err, ErrDeleting) {
		t.Fatalf("inside the window a late request is told the PVC is being deleted: %v", err)
	}
	f.clk.advance(2 * time.Hour)
	f.rec("uid-1")
	if _, ok := f.c.PVC("uid-1"); ok {
		t.Fatal("the tombstone must be pruned after TombstoneTTL")
	}
	if _, err := f.resolve(DemandLive); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after the window the UID is simply unknown: %v", err)
	}
	f.c.mu.Lock()
	n := len(f.c.states) + len(f.c.keys) + len(f.c.byPV) + len(f.c.locks)
	f.c.mu.Unlock()
	if n != 0 {
		t.Fatalf("pruning must free every per-UID map entry, %d left", n)
	}
	if len(f.del) != 1 {
		t.Fatal("OnDeleted must not fire again")
	}
	if len(f.agentPods()) != 0 {
		t.Fatal("no agent after deletion")
	}
}

func TestPruneKeepsTombstonesOfPVCsThatStillExistAndRecreatedNames(t *testing.T) {
	f := newFix(t, func(c *Config) { c.TombstoneTTL = time.Hour })
	f.std()
	f.rec("uid-1")
	f.markDeleting("data") // DeletionTimestamp set, object still there: not gone yet, never pruned
	f.rec("uid-1")
	f.clk.advance(5 * time.Hour)
	f.rec("uid-1")
	if _, ok := f.c.PVC("uid-1"); !ok {
		t.Fatal("a PVC that still exists is not a tombstone")
	}
	must(t, f.cs.CoreV1().PersistentVolumeClaims(ns).Delete(context.Background(), "data", metav1.DeleteOptions{}))
	f.add(mkPV("pv-2", "pv-uid-2"), mkPVC("data", "uid-2", "pv-2")) // same name, new UID
	f.rec("uid-1")
	f.rec("uid-2")
	f.clk.advance(2 * time.Hour)
	f.rec("uid-1")
	if _, ok := f.c.PVC("uid-1"); ok {
		t.Fatal("pruned")
	}
	if i, ok := f.c.PVC("uid-2"); !ok || i.Access == AccessDeleting {
		t.Fatalf("the re-created PVC must be untouched: %+v %v", i, ok)
	}
	f.c.mu.Lock()
	uid := f.c.byName[ns+"/data"]
	f.c.mu.Unlock()
	if uid != "uid-2" {
		t.Fatalf("byName must still point at the new UID, got %q", uid)
	}
}

func TestPruneSweepWithoutReconcile(t *testing.T) { // the periodic sweep prunes tombstones nobody reconciles any more
	f := newFix(t, func(c *Config) { c.TombstoneTTL = time.Hour })
	f.std()
	f.rec("uid-1")
	must(t, f.cs.CoreV1().PersistentVolumeClaims(ns).Delete(context.Background(), "data", metav1.DeleteOptions{}))
	f.rec("uid-1")
	f.c.PruneTombstones()
	if _, ok := f.c.PVC("uid-1"); !ok {
		t.Fatal("inside the window")
	}
	f.clk.advance(61 * time.Minute)
	f.c.PruneTombstones()
	if _, ok := f.c.PVC("uid-1"); ok {
		t.Fatal("expired tombstone must go")
	}
}

func TestUnknownUIDsLeaveNoLocks(t *testing.T) { // Resolve for random UIDs must not grow the lock table
	f := newFix(t)
	for i := range 20 {
		_, err := f.c.Resolve(context.Background(), "ghost-"+string(rune('a'+i)), DemandLive)
		isErr(t, err, ErrNotFound)
	}
	f.c.mu.Lock()
	n := len(f.c.locks)
	f.c.mu.Unlock()
	if n != 0 {
		t.Fatalf("%d lock entries leaked", n)
	}
}
