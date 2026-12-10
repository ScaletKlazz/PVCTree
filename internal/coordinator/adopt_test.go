package coordinator

import (
	"context"
	"errors"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// existingAgent creates the temp agent pod of pvc "data" the way a previous gateway process would have left it.
func (f *fix) existingAgent(phase corev1.PodPhase, ready bool) *corev1.Pod {
	f.t.Helper()
	pvc, err := f.cs.CoreV1().PersistentVolumeClaims(ns).Get(context.Background(), "data", metav1.GetOptions{})
	must(f.t, err)
	ctrl := true
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: agentName("uid-1"), UID: agentUID,
			Labels:          map[string]string{labelApp: appAgent, labelRole: roleAgent, labelUID: "uid-1"},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "PersistentVolumeClaim", Name: "data", UID: pvc.UID, Controller: &ctrl}}},
		Spec: corev1.PodSpec{NodeName: "node-a", Containers: []corev1.Container{{Name: "agent"}},
			Volumes: []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "data"}}}}},
		Status: corev1.PodStatus{Phase: phase, PodIP: agentIP},
	}
	if ready {
		p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	}
	f.add(p)
	return p
}

func (f *fix) hasAgent() bool {
	f.t.Helper()
	_, err := f.cs.CoreV1().Pods(ns).Get(context.Background(), agentName("uid-1"), metav1.GetOptions{})
	return err == nil
}

func TestRestartAdoptsServingAgent(t *testing.T) { // the bug seen on the cluster: a restart killed a serving agent
	f := newFix(t) // a fresh coordinator: no in-memory state at all
	f.std()
	f.existingAgent(corev1.PodRunning, true)
	f.rec("uid-1")
	if !f.hasAgent() {
		t.Fatal("a Running, Ready agent left by the previous process must be adopted, not deleted")
	}
	if got := f.access("uid-1"); got != AccessAgentServing {
		t.Fatalf("access %s", got)
	}
	r, err := f.resolve(DemandLive) // its route is published again
	if err != nil || r.Source != SourceTemporaryAgent || r.Addr != agentIP+":8090" || r.Gen != 1 {
		t.Fatalf("%+v %v", r, err)
	}
	// the idle clock starts at adoption: it survives a full IdleTTL, and not one second more
	f.c.Release("uid-1")
	f.clk.advance(119 * time.Second)
	f.rec("uid-1")
	if !f.hasAgent() {
		t.Fatal("deleted before IdleTTL from adoption")
	}
	f.clk.advance(2 * time.Second)
	f.rec("uid-1")
	if f.hasAgent() {
		t.Fatal("an adopted agent must be reclaimed after IdleTTL")
	}
	if got := f.access("uid-1"); got != AccessDormant {
		t.Fatalf("access %s", got)
	}
}

func TestRestartAdoptionIsNotRepeated(t *testing.T) { // a second reconcile keeps the original adoption time
	f := newFix(t)
	f.std()
	f.existingAgent(corev1.PodRunning, true)
	f.rec("uid-1")
	f.clk.advance(60 * time.Second)
	f.rec("uid-1") // adoption must not restart the clock here
	f.clk.advance(61 * time.Second)
	f.rec("uid-1")
	if f.hasAgent() {
		t.Fatal("re-adopting on every reconcile would keep the agent alive forever")
	}
}

func TestRestartAdoptsStartingAgent(t *testing.T) { // not Ready yet: adopted (not deleted), keeps its startup deadline
	f := newFix(t)
	f.std()
	f.existingAgent(corev1.PodPending, false)
	f.rec("uid-1")
	if !f.hasAgent() {
		t.Fatal("a starting agent must not be deleted on restart")
	}
	if got := f.access("uid-1"); got != AccessAgentStarting {
		t.Fatalf("access %s", got)
	}
	if _, err := f.resolve(DemandLive); !errors.Is(err, ErrWaiting) { // adopted, not deleted: it is starting, so a live Resolve waits
		t.Fatalf("live Resolve: %v", err)
	}
	f.markReady("uid-1")
	f.rec("uid-1")
	if r, err := f.resolve(DemandLive); err != nil || r.Source != SourceTemporaryAgent {
		t.Fatalf("%+v %v", r, err)
	}
}

func TestRestartDoesNotAdoptDeadOrForeignPods(t *testing.T) {
	for name, setup := range map[string]func(f *fix){
		"failed":    func(f *fix) { f.existingAgent(corev1.PodFailed, false) },
		"succeeded": func(f *fix) { f.existingAgent(corev1.PodSucceeded, false) },
		"terminating": func(f *fix) {
			f.existingAgent(corev1.PodRunning, true) // then marked for deletion through the API, as the kubelet would
			f.setPod(agentName("uid-1"), func(p *corev1.Pod) { now := metav1.NewTime(f.clk.Now()); p.DeletionTimestamp = &now })
		},
		"not ours": func(f *fix) { // the deterministic name is taken by a pod of somebody else
			pvc, _ := f.cs.CoreV1().PersistentVolumeClaims(ns).Get(context.Background(), "data", metav1.GetOptions{})
			f.add(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: agentName("uid-1"),
				Labels: map[string]string{labelRole: roleAgent, labelUID: "uid-1", labelApp: "other"}},
				Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: agentIP}})
			_ = pvc
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFix(t)
			f.std()
			setup(f)
			f.rec("uid-1")
			if name == "not ours" {
				if f.access("uid-1") == AccessAgentServing {
					t.Fatal("a pod we do not own must never be adopted")
				}
				return
			}
			if f.access("uid-1") == AccessAgentServing {
				t.Fatal("dead pods are not serving")
			}
			if _, err := f.resolve(DemandBrowse); !apierrors.IsNotFound(err) && err == nil {
				t.Fatal("no route may point at a dead pod")
			}
			if name == "terminating" {
				// The kubelet/GC removes it; we only have to stop waiting for it (a fresh process has nothing to wait for).
				if _, err := f.c.Resolve(context.Background(), "uid-1", DemandBrowse); !errors.Is(err, ErrNoRoute) {
					t.Fatalf("a terminating pod must not be adopted as the route: %v", err)
				}
				return
			}
			if _, err := f.cs.CoreV1().Pods(ns).Get(context.Background(), agentName("uid-1"), metav1.GetOptions{}); !apierrors.IsNotFound(err) {
				t.Fatalf("a %s agent pod must be cleaned up, got %v", name, err)
			}
		})
	}
}

func TestRestartReplacesFailedAgentOnDemand(t *testing.T) {
	f := newFix(t)
	f.std()
	f.existingAgent(corev1.PodFailed, false)
	_, err := f.resolve(DemandLive) // a live demand: the failed pod is replaced
	if err != nil {
		if f.c.OpenDemands("uid-1") != 0 {
			t.Fatal("no demand for a failed resolve")
		}
	}
	f.rec("uid-1")
	p, gerr := f.cs.CoreV1().Pods(ns).Get(context.Background(), agentName("uid-1"), metav1.GetOptions{})
	if gerr != nil || p.Status.Phase == corev1.PodFailed || p.UID == agentUID {
		t.Fatalf("want a fresh agent pod, got %+v %v", p, gerr)
	}
}

// ---------- unbound PVCs ----------

func TestUnboundPVC(t *testing.T) {
	for name, mut := range map[string]func(p *corev1.PersistentVolumeClaim, pv *corev1.PersistentVolume){
		"pending phase, no volume": func(p *corev1.PersistentVolumeClaim, _ *corev1.PersistentVolume) {
			p.Status.Phase = corev1.ClaimPending
			p.Spec.VolumeName = ""
		},
		"lost phase": func(p *corev1.PersistentVolumeClaim, _ *corev1.PersistentVolume) { p.Status.Phase = corev1.ClaimLost },
		"bound phase but empty volumeName": func(p *corev1.PersistentVolumeClaim, _ *corev1.PersistentVolume) {
			p.Status.Phase = corev1.ClaimBound
			p.Spec.VolumeName = ""
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFix(t)
			p, pv := mkPVC("data", "uid-1", "pv-1"), mkPV("pv-1", "pv-uid-1")
			mut(p, pv)
			f.add(pv, p)
			f.rec("uid-1")
			if i, ok := f.c.PVC("uid-1"); !ok || i.Access != AccessUnbound {
				t.Fatalf("access %q (%v)", i.Access, ok)
			}
			for _, d := range []Demand{DemandBrowse, DemandLive, DemandScan} {
				_, err := f.c.Resolve(context.Background(), "uid-1", d)
				isErr(t, err, ErrNotBound)
			}
			if f.creates("pods") != 0 || len(f.agentPods()) != 0 {
				t.Fatal("an unbound PVC never gets a temporary agent (local-path is WaitForFirstConsumer: the agent would bind it)")
			}
			if len(f.reg) != 0 {
				t.Fatalf("nothing to index before the volume exists: %+v", f.reg)
			}
			if ps := f.c.PVCs(); len(ps) != 1 || ps[0].Access != AccessUnbound {
				t.Fatalf("%+v", ps)
			}
			// once it binds, everything works as before
			p2, err := f.cs.CoreV1().PersistentVolumeClaims(ns).Get(context.Background(), "data", metav1.GetOptions{})
			must(t, err)
			p2.Status.Phase, p2.Spec.VolumeName = corev1.ClaimBound, "pv-1"
			_, err = f.cs.CoreV1().PersistentVolumeClaims(ns).Update(context.Background(), p2, metav1.UpdateOptions{})
			must(t, err)
			f.rec("uid-1")
			if i, _ := f.c.PVC("uid-1"); i.Access == AccessUnbound {
				t.Fatalf("still unbound: %+v", i)
			}
			if len(f.reg) != 1 {
				t.Fatal("registered once bound")
			}
			if r, err := f.c.Resolve(context.Background(), "uid-1", DemandLive); err != nil && !errors.Is(err, ErrWaiting) {
				t.Fatalf("after binding a live Resolve must not be a policy or binding error: %+v %v", r, err) // ErrWaiting: the agent is starting, as for any new agent
			}
		})
	}
}

func TestUnboundDeletesALeftoverAgent(t *testing.T) { // the PVC was bound, an agent ran, then the PVC was rebound to a new PV: do not keep the old agent
	f := newFix(t)
	f.std()
	f.startAgent()
	p, _ := f.cs.CoreV1().PersistentVolumeClaims(ns).Get(context.Background(), "data", metav1.GetOptions{})
	p.Status.Phase, p.Spec.VolumeName = corev1.ClaimPending, ""
	_, err := f.cs.CoreV1().PersistentVolumeClaims(ns).Update(context.Background(), p, metav1.UpdateOptions{})
	must(t, err)
	f.rec("uid-1")
	if f.hasAgent() {
		t.Fatal("an unbound PVC keeps no agent")
	}
	if i, _ := f.c.PVC("uid-1"); i.Access != AccessUnbound {
		t.Fatalf("access %s", i.Access)
	}
}
