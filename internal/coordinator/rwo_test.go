package coordinator

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func (f *fix) rwo(modes ...corev1.PersistentVolumeAccessMode) {
	if len(modes) == 0 {
		modes = []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}
	}
	f.std(modes...)
}

// wlPod is a workload pod using claim "data".
func wlPod(name, node string, phase corev1.PodPhase) *corev1.Pod {
	p := mkWorkload(name, name+"-uid", "data")
	p.Spec.NodeName = node
	p.Status.Phase = phase
	return p
}

func (f *fix) setPod(name string, mut func(*corev1.Pod)) {
	f.t.Helper()
	p, err := f.cs.CoreV1().Pods(ns).Get(context.Background(), name, metav1.GetOptions{})
	must(f.t, err)
	mut(p)
	_, err = f.cs.CoreV1().Pods(ns).Update(context.Background(), p, metav1.UpdateOptions{})
	must(f.t, err)
}

func (f *fix) agentPod() corev1.Pod {
	f.t.Helper()
	ps := f.agentPods()
	if len(ps) != 1 {
		f.t.Fatalf("want one agent pod, got %d", len(ps))
	}
	return ps[0]
}

func (f *fix) va(name, node, pv string, attached bool) {
	f.t.Helper()
	pvn := pv
	_, err := f.cs.StorageV1().VolumeAttachments().Create(context.Background(), &storagev1.VolumeAttachment{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       storagev1.VolumeAttachmentSpec{Attacher: "csi.test", NodeName: node, Source: storagev1.VolumeAttachmentSource{PersistentVolumeName: &pvn}},
		Status:     storagev1.VolumeAttachmentStatus{Attached: attached},
	}, metav1.CreateOptions{})
	must(f.t, err)
}

func pinnedHost(p corev1.Pod) string {
	a := p.Spec.Affinity
	if a == nil || a.NodeAffinity == nil || a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		return ""
	}
	for _, t := range a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms {
		for _, e := range t.MatchExpressions {
			if e.Key == "kubernetes.io/hostname" && e.Operator == corev1.NodeSelectorOpIn && len(e.Values) == 1 {
				return e.Values[0]
			}
		}
	}
	return ""
}

func TestWorkloadFirstNoAgent(t *testing.T) { // T-RWO-01
	for name, mut := range map[string]func(*corev1.Pod){
		"pending unscheduled": func(p *corev1.Pod) { p.Spec.NodeName, p.Status.Phase = "", corev1.PodPending },
		"container creating":  func(p *corev1.Pod) { p.Spec.NodeName, p.Status.Phase = "node-b", corev1.PodPending },
		"running":             func(p *corev1.Pod) { p.Spec.NodeName, p.Status.Phase = "node-a", corev1.PodRunning },
		"terminating": func(p *corev1.Pod) {
			now := metav1.Now()
			p.Spec.NodeName, p.Status.Phase, p.DeletionTimestamp = "node-a", corev1.PodRunning, &now
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFix(t)
			f.std() // RWX: the rule does not depend on the access mode
			p := wlPod("job", "", corev1.PodPending)
			mut(p)
			f.add(p)
			for range 3 {
				_, err := f.resolve(DemandLive)
				isErr(t, err, ErrWaiting)
				f.rec("uid-1")
			}
			if len(f.agentPods()) != 0 || f.creates("pods") != 0 || f.creates("secrets") != 0 {
				t.Fatal("no temporary agent while a workload pod uses or is about to use the PVC")
			}
			if got := f.access("uid-1"); got != AccessWaiting {
				t.Fatalf("access %s", got)
			}
		})
	}

	f := newFix(t) // a finished pod holds nothing
	f.rwo()
	f.add(wlPod("done", "node-a", corev1.PodSucceeded))
	_, err := f.resolve(DemandLive)
	isErr(t, err, ErrWaiting)
	if !f.hasPod(agentName("uid-1")) {
		t.Fatal("a Succeeded pod must not block the agent")
	}

	g := newFix(t) // the mount report moves Waiting to NodeServing
	g.rwo()
	g.add(wlPod("job", "node-a", corev1.PodPending))
	_, err = g.resolve(DemandLive)
	isErr(t, err, ErrWaiting)
	if !strings.Contains(err.Error(), "workload pod") {
		t.Fatalf("reason: %v", err)
	}
	g.setPod("job", func(p *corev1.Pod) { p.Status.Phase = corev1.PodRunning })
	g.c.ReportMounts("node-a", nodeAddr, []NodeMount{mnt("job-uid", "pv-1", 3)})
	g.rec("uid-1")
	r, err := g.resolve(DemandLive)
	if err != nil || r.Source != SourceWorkload || r.Node != "node-a" || g.access("uid-1") != AccessNodeServing || g.creates("pods") != 0 {
		t.Fatalf("%+v %v access=%s creates=%d", r, err, g.access("uid-1"), g.creates("pods"))
	}
}

func TestPlacement(t *testing.T) { // T-RWO-02
	f := newFix(t)
	f.rwo()
	older := wlPod("old", "node-x", corev1.PodSucceeded)
	older.CreationTimestamp = metav1.NewTime(f.clk.Now().Add(-time.Hour))
	older.Spec.Tolerations = []corev1.Toleration{{Key: "old", Operator: corev1.TolerationOpExists}}
	newer := wlPod("gpu", "node-z", corev1.PodFailed) // finished: does not block, and is the most recent user
	newer.CreationTimestamp = metav1.NewTime(f.clk.Now())
	newer.Spec.Tolerations = []corev1.Toleration{{Key: "nvidia.com/gpu", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule}}
	f.add(older, newer)
	f.va("va-0", "node-detached", "pv-1", false)
	f.va("va-1", "node-b", "pv-1", true)
	f.va("va-2", "node-other", "pv-other", true)
	_, _ = f.resolve(DemandLive)
	p := f.agentPod()
	if h := pinnedHost(p); h != "node-b" {
		t.Fatalf("pinned to %q, want the attached node-b (not the old workload node)", h)
	}
	if !slices.Equal(p.Spec.Tolerations, newer.Spec.Tolerations) {
		t.Fatalf("tolerations %+v", p.Spec.Tolerations)
	}

	g := newFix(t) // Local PV
	g.rwo()
	pv, err := g.cs.CoreV1().PersistentVolumes().Get(context.Background(), "pv-1", metav1.GetOptions{})
	must(t, err)
	pv.Spec.NodeAffinity = &corev1.VolumeNodeAffinity{Required: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{
		MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "kubernetes.io/hostname", Operator: corev1.NodeSelectorOpIn, Values: []string{"node-local"}}}}}}}
	_, err = g.cs.CoreV1().PersistentVolumes().Update(context.Background(), pv, metav1.UpdateOptions{})
	must(t, err)
	_, _ = g.resolve(DemandLive)
	if h := pinnedHost(g.agentPod()); h != "node-local" {
		t.Fatalf("local PV affinity not copied: %q", h)
	}

	h := newFix(t) // nothing known: not pinned
	h.rwo()
	_, _ = h.resolve(DemandLive)
	if p := h.agentPod(); p.Spec.Affinity != nil || len(p.Spec.Tolerations) != 0 {
		t.Fatalf("unexpected placement %+v", p.Spec)
	}

	i := newFix(t) // a multi-attach volume is not pinned to a stale attachment
	i.std()
	i.va("va", "node-b", "pv-1", true)
	_, _ = i.resolve(DemandLive)
	if h := pinnedHost(i.agentPod()); h != "" {
		t.Fatalf("RWX pinned to %q", h)
	}
}

func TestAgentYieldsToAnyWorkloadPod(t *testing.T) { // T-RWO-03
	for name, mode := range map[string]corev1.PersistentVolumeAccessMode{"RWO": corev1.ReadWriteOnce, "RWX": corev1.ReadWriteMany, "RWOP": corev1.ReadWriteOncePod} {
		t.Run(name, func(t *testing.T) {
			f := newFix(t)
			f.std(mode)
			r := f.startAgent()
			l := f.c.Acquire(r) // an open chunk never delays the yield
			defer l.Release()
			f.add(wlPod("job", "node-b", corev1.PodPending)) // not mounted yet, no mount report
			f.rec("uid-1")
			if f.hasPod(agentName("uid-1")) {
				t.Fatal("the agent must be deleted at once")
			}
			if _, err := f.cs.CoreV1().Secrets(ns).Get(context.Background(), agentName("uid-1"), metav1.GetOptions{}); err == nil {
				t.Fatal("token secret must go with the pod")
			}
			if _, err := f.resolve(DemandBrowse); !errors.Is(err, ErrNoRoute) {
				t.Fatalf("route must be revoked: %v", err)
			}
			_, err := f.resolve(DemandLive)
			if mode == corev1.ReadWriteOncePod {
				isErr(t, err, ErrUnavailable)
			} else {
				isErr(t, err, ErrWaiting)
			}
			if f.creates("pods") != 1 {
				t.Fatal("no recreation while the workload pod exists")
			}
			if len(f.fences) != 0 {
				t.Fatal("yield does not fence: the agent is gone")
			}
		})
	}
}

func TestRWOPNeverReusesWorkloadMount(t *testing.T) { // T-RWO-04
	f := newFix(t)
	f.rwo(corev1.ReadWriteOncePod)
	f.add(wlPod("job", "node-a", corev1.PodRunning))
	f.c.ReportMounts("node-a", nodeAddr, []NodeMount{mnt("job-uid", "pv-1", 1)})
	_, err := f.resolve(DemandLive)
	isErr(t, err, ErrUnavailable)
	if !strings.Contains(err.Error(), "RWOP") {
		t.Fatalf("reason missing: %v", err)
	}
	if f.creates("pods") != 0 || f.access("uid-1") != AccessUnavailable {
		t.Fatalf("no agent for RWOP: creates=%d access=%s", f.creates("pods"), f.access("uid-1"))
	}
	if _, err := f.resolve(DemandBrowse); !errors.Is(err, ErrNoRoute) {
		t.Fatalf("the workload mount must not be reused: %v", err)
	}
	if len(f.c.ResolvedMounts("node-a")) != 0 {
		t.Fatal("the node agent must not serve an RWOP volume")
	}
	f.setPod("job", func(p *corev1.Pod) { p.Status.Phase = corev1.PodSucceeded }) // workload done: the agent may start
	_, err = f.resolve(DemandLive)
	isErr(t, err, ErrWaiting)
	if !f.hasPod(agentName("uid-1")) {
		t.Fatal("without workload pods an RWOP volume gets an agent")
	}
}

func TestDrainWaitsForLeases(t *testing.T) { // T-SW-01
	f := newFix(t, func(c *Config) { c.DrainTimeout = 30 * time.Second })
	f.std()
	old := f.startAgent()
	chunk := f.c.Acquire(old)
	f.workload("n1", nodeAddr, 9)
	f.rec("uid-1")
	if r, _ := f.resolve(DemandBrowse); r.Source != SourceWorkload || r.Gen != old.Gen+1 {
		t.Fatalf("new route must be live while draining: %+v", r)
	}
	if !f.hasPod(agentName("uid-1")) || f.access("uid-1") != AccessSwitching {
		t.Fatalf("old agent must stay while its lease is open: pod=%v access=%s", f.hasPod(agentName("uid-1")), f.access("uid-1"))
	}
	f.clk.advance(29 * time.Second)
	f.rec("uid-1")
	if !f.hasPod(agentName("uid-1")) {
		t.Fatal("deleted before DrainTimeout")
	}
	f.clk.advance(2 * time.Second)
	f.rec("uid-1")
	if f.hasPod(agentName("uid-1")) || f.access("uid-1") != AccessNodeServing {
		t.Fatalf("DrainTimeout must end the drain: access=%s", f.access("uid-1"))
	}
	chunk.Release()
	chunk.Release() // idempotent

	g := newFix(t) // released lease ends the drain without waiting
	g.std()
	o := g.startAgent()
	l := g.c.Acquire(o)
	g.workload("n1", nodeAddr, 9)
	g.rec("uid-1")
	if !g.hasPod(agentName("uid-1")) {
		t.Fatal("must wait for the chunk")
	}
	l.Release()
	g.rec("uid-1")
	if g.hasPod(agentName("uid-1")) {
		t.Fatal("agent must go once the old generation has no leases")
	}

	h := newFix(t) // leases of the new generation do not hold the old agent
	h.std()
	o = h.startAgent()
	h.c.Acquire(o)
	h.workload("n1", nodeAddr, 9)
	h.rec("uid-1")
	h.c.Acquire(Route{PVCUID: "uid-1", Gen: o.Gen + 1})
	h.clk.advance(31 * time.Second)
	h.rec("uid-1")
	if h.hasPod(agentName("uid-1")) {
		t.Fatal("the single DrainTimeout covers every lease")
	}
}

func TestWorkloadPodTerminatingReleasesVolume(t *testing.T) { // T-SW-03
	f := newFix(t)
	f.rwo()
	var released []Route
	f.c.hooks.ReleaseVolume = func(_ context.Context, old Route, uid string) error {
		if uid != "uid-1" {
			t.Errorf("uid %s", uid)
		}
		released = append(released, old)
		return nil
	}
	f.va("va", "node-a", "pv-1", true)
	f.workload("node-a", nodeAddr, 9)
	f.rec("uid-1")
	old, err := f.resolve(DemandLive)
	must(t, err)
	f.setPod("job-node-a", func(p *corev1.Pod) {
		now := metav1.NewTime(f.clk.Now())
		p.Spec.NodeName, p.DeletionTimestamp = "node-a", &now
	})
	f.rec("uid-1") // no debounce wait, no new route needed
	if len(released) != 1 || released[0] != old {
		t.Fatalf("ReleaseVolume must receive the revoked route once: %+v", released)
	}
	if _, err := f.resolve(DemandBrowse); !errors.Is(err, ErrNoRoute) {
		t.Fatalf("route must be revoked at once: %v", err)
	}
	_, err = f.resolve(DemandLive)
	isErr(t, err, ErrWaiting)
	if f.creates("pods") != 0 || len(f.agentPods()) != 0 {
		t.Fatal("the agent must not be pre-created while the workload pod is terminating")
	}
	f.rec("uid-1")
	if len(released) != 1 {
		t.Fatalf("release hook fired %d times", len(released))
	}
	// the pod disappears; the unmount report empties the node's snapshot
	must(t, f.cs.CoreV1().Pods(ns).Delete(context.Background(), "job-node-a", metav1.DeleteOptions{}))
	f.c.ReportMounts("node-a", nodeAddr, nil)
	_, err = f.resolve(DemandLive)
	isErr(t, err, ErrWaiting)
	if !f.hasPod(agentName("uid-1")) {
		t.Fatal("after the workload pod is gone the live demand creates the agent")
	}
	if h := pinnedHost(f.agentPod()); h != "node-a" {
		t.Fatalf("agent pinned to %q, want the attached node-a", h)
	}
	f.markReady("uid-1")
	f.rec("uid-1")
	r, err := f.resolve(DemandLive)
	must(t, err)
	if r.Source != SourceTemporaryAgent || r.Gen != old.Gen+1 {
		t.Fatalf("route %+v", r)
	}
	if len(f.fences) != 0 {
		t.Fatal("a released volume is not fenced: the node agent no longer serves it")
	}
}

func TestResolvedMountsSkipTerminatingPods(t *testing.T) { // T-SW-03
	f := newFix(t)
	f.std()
	f.rec("uid-1")
	f.workload("n1", nodeAddr, 9)
	if len(f.c.ResolvedMounts("n1")) != 1 {
		t.Fatal("setup")
	}
	f.setPod("job-n1", func(p *corev1.Pod) { now := metav1.Now(); p.DeletionTimestamp = &now })
	if len(f.c.ResolvedMounts("n1")) != 0 {
		t.Fatal("a terminating pod's mount must not be served")
	}
}

func TestIdleTTLWaitsForOpenLeases(t *testing.T) { // T-CO-05 / T-SW-01
	f := newFix(t)
	f.std()
	r := f.startAgent()
	l := f.c.Acquire(r)
	f.c.Release("uid-1")
	f.clk.advance(time.Hour)
	f.rec("uid-1")
	if !f.hasPod(agentName("uid-1")) {
		t.Fatal("an open lease must keep the agent alive past IdleTTL")
	}
	l.Release()
	f.rec("uid-1")
	if f.hasPod(agentName("uid-1")) {
		t.Fatal("agent must be reclaimed once the last lease ends and the TTL has passed")
	}
}

// hostPathPV marks the PV of the standard fixture as hostPath-backed, optionally with a nodeAffinity to affinityNode.
func (f *fix) hostPathPV(affinityNode string) {
	f.t.Helper()
	pv, err := f.cs.CoreV1().PersistentVolumes().Get(context.Background(), "pv-1", metav1.GetOptions{})
	must(f.t, err)
	pv.Spec.HostPath = &corev1.HostPathVolumeSource{Path: "/opt/local-path-provisioner/pvc-1"}
	if affinityNode != "" {
		pv.Spec.NodeAffinity = &corev1.VolumeNodeAffinity{Required: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{
			MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "kubernetes.io/hostname", Operator: corev1.NodeSelectorOpIn, Values: []string{affinityNode}}}}}}}
	}
	_, err = f.cs.CoreV1().PersistentVolumes().Update(context.Background(), pv, metav1.UpdateOptions{})
	must(f.t, err)
}

func TestHostPathVolumeAllowsAgentBesideWorkload(t *testing.T) { // T-RWO-06
	for name, mode := range map[string]corev1.PersistentVolumeAccessMode{"RWO": corev1.ReadWriteOnce, "RWX": corev1.ReadWriteMany} {
		t.Run(name, func(t *testing.T) {
			f := newFix(t)
			f.hostPathPVFixture(mode, "")
			job := wlPod("job", "node-a", corev1.PodRunning)
			job.Spec.Tolerations = []corev1.Toleration{{Key: "nvidia.com/gpu", Operator: corev1.TolerationOpExists}}
			f.add(job)
			_, err := f.resolve(DemandLive) // no mount report will ever come for a hostPath volume
			isErr(t, err, ErrWaiting)
			if !f.hasPod(agentName("uid-1")) {
				t.Fatal("a workload pod must not block the agent on a hostPath volume")
			}
			p := f.agentPod()
			if h := pinnedHost(p); h != "node-a" {
				t.Fatalf("pinned to %q, want the workload pod's node-a", h)
			}
			if !slices.Equal(p.Spec.Tolerations, job.Spec.Tolerations) {
				t.Fatalf("tolerations %+v", p.Spec.Tolerations)
			}
			if i, _ := f.c.PVC("uid-1"); !i.HostPath {
				t.Fatal("PVCInfo.HostPath")
			}
			f.markReady("uid-1")
			f.rec("uid-1")
			r, err := f.resolve(DemandLive)
			if err != nil || r.Source != SourceTemporaryAgent || f.access("uid-1") != AccessAgentServing {
				t.Fatalf("%+v %v access=%s", r, err, f.access("uid-1"))
			}
		})
	}

	g := newFix(t) // an ordinary PV is not flagged
	g.rwo()
	g.rec("uid-1")
	if i, _ := g.c.PVC("uid-1"); i.HostPath {
		t.Fatal("HostPath must be false for a CSI/other PV")
	}
}

func (f *fix) hostPathPVFixture(mode corev1.PersistentVolumeAccessMode, affinityNode string) {
	f.t.Helper()
	f.std(mode)
	f.hostPathPV(affinityNode)
}

func TestHostPathWorkloadAppearingKeepsAgent(t *testing.T) { // T-RWO-06
	for name, mode := range map[string]corev1.PersistentVolumeAccessMode{"RWO": corev1.ReadWriteOnce, "RWX": corev1.ReadWriteMany} {
		t.Run(name, func(t *testing.T) {
			f := newFix(t)
			f.hostPathPVFixture(mode, "")
			old := f.startAgent()
			l := f.c.Acquire(old)
			defer l.Release()
			f.add(wlPod("job", "node-b", corev1.PodPending)) // starting
			f.rec("uid-1")
			f.setPod("job", func(p *corev1.Pod) { p.Status.Phase = corev1.PodRunning })
			f.rec("uid-1")
			f.setPod("job", func(p *corev1.Pod) { now := metav1.Now(); p.DeletionTimestamp = &now }) // terminating
			f.rec("uid-1")
			if !f.hasPod(agentName("uid-1")) {
				t.Fatal("the agent must stay: both use the same host directory, there is no attach conflict")
			}
			r, err := f.resolve(DemandLive)
			if err != nil || r != old || f.access("uid-1") != AccessAgentServing {
				t.Fatalf("route must not change: %+v %v access=%s", r, err, f.access("uid-1"))
			}
			if len(f.fences) != 0 || f.creates("pods") != 1 {
				t.Fatalf("fences=%d creates=%d", len(f.fences), f.creates("pods"))
			}
		})
	}
}

func TestHostPathPlacement(t *testing.T) { // T-RWO-06
	f := newFix(t) // PV nodeAffinity wins over the workload pod's node
	f.hostPathPVFixture(corev1.ReadWriteOnce, "node-data")
	f.add(wlPod("job", "node-a", corev1.PodRunning))
	_, _ = f.resolve(DemandLive)
	if h := pinnedHost(f.agentPod()); h != "node-data" {
		t.Fatalf("pinned to %q, PV nodeAffinity must win", h)
	}

	g := newFix(t) // workload pod not scheduled yet: no node to pin to, wait instead of landing on a node without the data
	g.hostPathPVFixture(corev1.ReadWriteOnce, "")
	g.add(wlPod("job", "", corev1.PodPending))
	_, err := g.resolve(DemandLive)
	isErr(t, err, ErrWaiting)
	if g.creates("pods") != 0 || g.access("uid-1") != AccessWaiting {
		t.Fatalf("creates=%d access=%s", g.creates("pods"), g.access("uid-1"))
	}
	g.setPod("job", func(p *corev1.Pod) { p.Spec.NodeName = "node-c" })
	_, err = g.resolve(DemandLive)
	isErr(t, err, ErrWaiting)
	if h := pinnedHost(g.agentPod()); h != "node-c" {
		t.Fatalf("pinned to %q once the pod is scheduled", h)
	}

	h := newFix(t) // several workload pods: the most recent live one decides; finished pods do not
	h.hostPathPVFixture(corev1.ReadWriteMany, "")
	oldPod := wlPod("old", "node-old", corev1.PodRunning)
	oldPod.CreationTimestamp = metav1.NewTime(h.clk.Now().Add(-time.Hour))
	done := wlPod("done", "node-done", corev1.PodSucceeded)
	done.CreationTimestamp = metav1.NewTime(h.clk.Now().Add(time.Hour))
	newest := wlPod("new", "node-new", corev1.PodRunning)
	newest.CreationTimestamp = metav1.NewTime(h.clk.Now())
	h.add(oldPod, done, newest)
	_, _ = h.resolve(DemandLive)
	if host := pinnedHost(h.agentPod()); host != "node-new" {
		t.Fatalf("pinned to %q", host)
	}
}

func TestHostPathRWOPStillSingleton(t *testing.T) { // T-RWO-06
	f := newFix(t)
	f.hostPathPVFixture(corev1.ReadWriteOncePod, "")
	f.add(wlPod("job", "node-a", corev1.PodRunning))
	_, err := f.resolve(DemandLive)
	isErr(t, err, ErrUnavailable)
	if !strings.Contains(err.Error(), "RWOP") || f.creates("pods") != 0 {
		t.Fatalf("RWOP hostPath with a workload pod gets no agent: %v creates=%d", err, f.creates("pods"))
	}

	g := newFix(t) // agent running, workload pod appears: yield at once, as for any RWOP volume
	g.hostPathPVFixture(corev1.ReadWriteOncePod, "")
	g.startAgent()
	g.add(wlPod("job", "node-a", corev1.PodPending))
	g.rec("uid-1")
	if g.hasPod(agentName("uid-1")) {
		t.Fatal("RWOP hostPath agent must yield to a workload pod")
	}
}
