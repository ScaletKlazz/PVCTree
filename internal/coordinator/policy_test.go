package coordinator

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestParsePolicy(t *testing.T) {
	type want struct {
		mount, read, write bool
		invalid            []string
	}
	allow := want{true, true, true, nil}
	for name, tc := range map[string]struct {
		labels map[string]string
		want   want
	}{
		"no labels at all":        {nil, allow},
		"empty map":               {map[string]string{}, allow},
		"unrelated labels":        {map[string]string{"app": "x", "pvc-gateway.io/other": "false"}, allow},
		"all true":                {map[string]string{LabelAllowMount: "true", LabelAllowRead: "true", LabelAllowWrite: "true"}, allow},
		"write false":             {map[string]string{LabelAllowWrite: "false"}, want{true, true, false, nil}},
		"mount false":             {map[string]string{LabelAllowMount: "false"}, want{false, true, true, nil}},
		"read false forces write": {map[string]string{LabelAllowRead: "false", LabelAllowWrite: "true"}, want{true, false, false, nil}},
		"read false, write unset": {map[string]string{LabelAllowRead: "false"}, want{true, false, false, nil}},
		"capitalised False":       {map[string]string{LabelAllowWrite: "False"}, want{true, true, false, []string{LabelAllowWrite}}},
		"capitalised True":        {map[string]string{LabelAllowMount: "True"}, want{false, true, true, []string{LabelAllowMount}}},
		"no":                      {map[string]string{LabelAllowRead: "no"}, want{true, false, false, []string{LabelAllowRead}}},
		"empty value":             {map[string]string{LabelAllowMount: ""}, want{false, true, true, []string{LabelAllowMount}}},
		"padded":                  {map[string]string{LabelAllowWrite: " true"}, want{true, true, false, []string{LabelAllowWrite}}},
		"1":                       {map[string]string{LabelAllowWrite: "1"}, want{true, true, false, []string{LabelAllowWrite}}},
		"every key invalid, key order": {map[string]string{LabelAllowWrite: "x", LabelAllowRead: "y", LabelAllowMount: "z"},
			want{false, false, false, []string{LabelAllowMount, LabelAllowRead, LabelAllowWrite}}},
		"invalid write is listed even when read=false": {map[string]string{LabelAllowRead: "false", LabelAllowWrite: "oops"},
			want{true, false, false, []string{LabelAllowWrite}}},
	} {
		t.Run(name, func(t *testing.T) {
			p := ParsePolicy(tc.labels)
			if p.Mount != tc.want.mount || p.Read != tc.want.read || p.Write != tc.want.write || !slices.Equal(p.Invalid, tc.want.invalid) {
				t.Fatalf("got %+v, want %+v", p, tc.want)
			}
			if p.Invalid == nil {
				t.Fatal("Invalid must be an empty slice, not nil: it is serialised as []")
			}
		})
	}
	if d := DefaultPolicy(); !d.Mount || !d.Read || !d.Write || d.Invalid == nil || len(d.Invalid) != 0 {
		t.Fatalf("%+v", d)
	}
}

// label sets (value != nil) or removes (nil) labels on the PVC "data".
func (f *fix) label(kv map[string]*string) {
	f.t.Helper()
	p, err := f.cs.CoreV1().PersistentVolumeClaims(ns).Get(context.Background(), "data", metav1.GetOptions{})
	must(f.t, err)
	if p.Labels == nil {
		p.Labels = map[string]string{}
	}
	for k, v := range kv {
		if v == nil {
			delete(p.Labels, k)
		} else {
			p.Labels[k] = *v
		}
	}
	_, err = f.cs.CoreV1().PersistentVolumeClaims(ns).Update(context.Background(), p, metav1.UpdateOptions{})
	must(f.t, err)
}

func val(s string) *string { return &s }

func TestPolicyReachesPVCInfo(t *testing.T) {
	f := newFix(t)
	f.std()
	f.rec("uid-1")
	if i, _ := f.c.PVC("uid-1"); !i.Policy.Mount || !i.Policy.Read || !i.Policy.Write || i.Policy.Invalid == nil {
		t.Fatalf("default policy is allow: %+v", i.Policy)
	}
	f.label(map[string]*string{LabelAllowWrite: val("false"), LabelAllowMount: val("False")})
	f.rec("uid-1")
	i, _ := f.c.PVC("uid-1")
	if i.Policy.Write || i.Policy.Mount || !i.Policy.Read || !slices.Equal(i.Policy.Invalid, []string{LabelAllowMount}) {
		t.Fatalf("%+v", i.Policy)
	}
	if ps := f.c.PVCs(); len(ps) != 1 || ps[0].Policy.Write {
		t.Fatalf("PVCs() carries the policy too: %+v", ps)
	}
}

func TestMountDeniedBlocksTempAgent(t *testing.T) {
	f := newFix(t)
	f.std()
	f.label(map[string]*string{LabelAllowMount: val("false")})
	for _, d := range []Demand{DemandLive, DemandScan} {
		_, err := f.c.Resolve(context.Background(), "uid-1", d)
		isErr(t, err, ErrPolicyMountDenied)
		if errors.Is(err, ErrWaiting) {
			t.Fatal("a policy denial must not read as 'wait and retry'")
		}
	}
	if f.creates("pods") != 0 || f.creates("secrets") != 0 || len(f.agentPods()) != 0 {
		t.Fatal("no temporary agent may be created")
	}
	if f.access("uid-1") != AccessDormant {
		t.Fatalf("access %s", f.access("uid-1"))
	}
	if _, err := f.resolve(DemandBrowse); !errors.Is(err, ErrNoRoute) {
		t.Fatalf("browse is unaffected: %v", err)
	}
	if f.c.OpenDemands("uid-1") != 0 {
		t.Fatal("a refused Resolve opens no demand")
	}
}

func TestMountDeniedKeepsNodeAgentRoute(t *testing.T) {
	f := newFix(t)
	f.std()
	f.label(map[string]*string{LabelAllowMount: val("false")})
	f.workload("n1", nodeAddr, 9)
	f.rec("uid-1")
	r, err := f.resolve(DemandLive)
	if err != nil || r.Source != SourceWorkload || r.Addr != nodeAddr || f.access("uid-1") != AccessNodeServing {
		t.Fatalf("a workload mount is still served by the node agent: %+v %v access=%s", r, err, f.access("uid-1"))
	}
	f.c.Release("uid-1")
	f.dropWorkload("n1") // the workload ends: nothing may take its place
	f.clk.advance(4 * time.Second)
	f.rec("uid-1")
	_, err = f.resolve(DemandLive)
	isErr(t, err, ErrPolicyMountDenied)
	if f.creates("pods") != 0 {
		t.Fatal("no agent after the workload left")
	}
}

func TestMountDeniedWhileWorkloadStartsStillWaits(t *testing.T) { // the node agent will serve it: not a policy denial
	f := newFix(t)
	f.std()
	f.label(map[string]*string{LabelAllowMount: val("false")})
	f.add(wlPod("job", "node-a", corev1.PodPending))
	_, err := f.resolve(DemandLive)
	isErr(t, err, ErrWaiting)
	if errors.Is(err, ErrPolicyMountDenied) {
		t.Fatal("a workload pod is on its way")
	}
}

func TestMountFlipDeletesTempAgentAtOnce(t *testing.T) {
	f := newFix(t)
	f.std()
	old := f.startAgent()
	lease := f.c.Acquire(old) // an open chunk does not delay it: same as a workload pod appearing
	defer lease.Release()
	f.label(map[string]*string{LabelAllowMount: val("false")})
	f.rec("uid-1")
	if f.hasPod(agentName("uid-1")) {
		t.Fatal("the temporary agent must be deleted immediately, without draining")
	}
	if _, err := f.cs.CoreV1().Secrets(ns).Get(context.Background(), agentName("uid-1"), metav1.GetOptions{}); err == nil {
		t.Fatal("its token secret goes with it")
	}
	if _, err := f.resolve(DemandBrowse); !errors.Is(err, ErrNoRoute) {
		t.Fatalf("route revoked: %v", err)
	}
	_, err := f.resolve(DemandLive)
	isErr(t, err, ErrPolicyMountDenied)
	if len(f.fences) != 0 {
		t.Fatal("the agent is gone: nothing to fence")
	}
	// the label goes back: a live demand creates the agent again, with a newer generation
	f.label(map[string]*string{LabelAllowMount: nil})
	_, err = f.resolve(DemandLive)
	isErr(t, err, ErrWaiting)
	f.markReady("uid-1")
	f.rec("uid-1")
	r, err := f.resolve(DemandLive)
	if err != nil || r.Source != SourceTemporaryAgent || r.Gen <= old.Gen {
		t.Fatalf("%+v %v", r, err)
	}
}

func TestReadDeniedRevokesEverythingAndNotifiesOnce(t *testing.T) {
	f := newFix(t)
	f.std()
	f.workload("n1", nodeAddr, 9)
	f.rec("uid-1")
	r1, err := f.resolve(DemandLive)
	must(t, err)
	var revoked []PVCInfo
	f.c.hooks.OnPolicyRevoked = func(i PVCInfo) { revoked = append(revoked, i) }
	f.label(map[string]*string{LabelAllowRead: val("false")})
	f.rec("uid-1")
	f.rec("uid-1") // a second reconcile of the same state must not notify again
	if len(revoked) != 1 || revoked[0].UID != "uid-1" || revoked[0].Policy.Read {
		t.Fatalf("OnPolicyRevoked: %+v", revoked)
	}
	for _, d := range []Demand{DemandBrowse, DemandLive, DemandScan} {
		_, err := f.c.Resolve(context.Background(), "uid-1", d)
		isErr(t, err, ErrPolicyReadDenied)
	}
	if f.c.OpenDemands("uid-1") != 1 { // only the demand opened by r1 above, which the test never released
		t.Fatalf("refused Resolves must open no demand, open=%d", f.c.OpenDemands("uid-1"))
	}
	if len(f.del) != 0 {
		t.Fatalf("this is not a deletion: OnDeleted %+v", f.del)
	}
	if i, ok := f.c.PVC("uid-1"); !ok || i.Access == AccessDeleting || i.Policy.Read {
		t.Fatalf("the PVC stays listed, not tombstoned: %+v %v", i, ok)
	}
	if len(f.c.PVCs()) != 1 {
		t.Fatal("PVCs() still lists it")
	}
	// the label goes back: access returns, with a newer generation; restoring does not notify
	f.label(map[string]*string{LabelAllowRead: nil})
	f.rec("uid-1")
	r2, err := f.resolve(DemandLive)
	if err != nil || r2.Source != SourceWorkload || r2.Gen <= r1.Gen || f.access("uid-1") != AccessNodeServing {
		t.Fatalf("access must come back: %+v %v access=%s", r2, err, f.access("uid-1"))
	}
	if len(revoked) != 1 {
		t.Fatalf("restoring must not notify: %d", len(revoked))
	}
	f.label(map[string]*string{LabelAllowRead: val("false")}) // a second revocation notifies again
	f.rec("uid-1")
	if len(revoked) != 2 {
		t.Fatalf("a second revocation notifies again: %d", len(revoked))
	}
}

func TestReadDeniedDeletesTempAgentAndCreatesNone(t *testing.T) {
	f := newFix(t)
	f.std()
	old := f.startAgent()
	lease := f.c.Acquire(old)
	defer lease.Release()
	f.label(map[string]*string{LabelAllowRead: val("false")})
	f.rec("uid-1")
	if f.hasPod(agentName("uid-1")) {
		t.Fatal("the agent of an unreadable PVC is deleted at once")
	}
	if _, err := f.resolve(DemandLive); !errors.Is(err, ErrPolicyReadDenied) {
		t.Fatalf("%v", err)
	}
	if f.creates("pods") != 1 {
		t.Fatal("no new agent")
	}
	if f.access("uid-1") != AccessDormant {
		t.Fatalf("access %s", f.access("uid-1"))
	}
}

func TestReadDeniedAtFirstSightNotifiesToo(t *testing.T) { // the gateway may restart with the label already set: no index may survive
	f := newFix(t)
	f.add(mkPV("pv-1", "pv-uid-1"), mkPVC("data", "uid-1", "pv-1"))
	f.label(map[string]*string{LabelAllowRead: val("false")})
	var revoked int
	f.c.hooks.OnPolicyRevoked = func(PVCInfo) { revoked++ }
	f.rec("uid-1")
	if revoked != 1 || len(f.reg) != 1 {
		t.Fatalf("revoked=%d registered=%d", revoked, len(f.reg))
	}
}

func TestInvalidLabelDeniesAndIsListed(t *testing.T) {
	f := newFix(t)
	f.std()
	f.label(map[string]*string{LabelAllowRead: val("no")})
	f.rec("uid-1")
	_, err := f.resolve(DemandBrowse)
	isErr(t, err, ErrPolicyReadDenied)
	if i, _ := f.c.PVC("uid-1"); !slices.Equal(i.Policy.Invalid, []string{LabelAllowRead}) {
		t.Fatalf("%+v", i.Policy)
	}
}

func TestLabelChangeTriggersReconcileThroughTheInformer(t *testing.T) {
	f := newFix(t)
	f.std()
	f.startAgent()
	revoked := make(chan PVCInfo, 4)
	f.c.hooks.OnPolicyRevoked = func(i PVCInfo) { revoked <- i }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- f.c.Run(ctx) }()
	f.label(map[string]*string{LabelAllowRead: val("false")}) // nothing calls Reconcile here: only the PVC informer's update event
	select {
	case i := <-revoked:
		if i.UID != "uid-1" {
			t.Fatalf("%+v", i)
		}
	case <-time.After(10 * time.Second): // safety net only
		t.Fatal("a label change must reach Reconcile through the PVC informer")
	}
	cancel()
	must(t, <-done)
	if f.hasPod(agentName("uid-1")) {
		t.Fatal("and the temp agent is gone")
	}
}
