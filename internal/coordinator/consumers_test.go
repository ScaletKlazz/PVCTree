package coordinator

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ktesting "k8s.io/client-go/testing"
)

var started = time.Date(2026, 12, 3, 5, 44, 52, 0, time.UTC)

func ctrl(apiVersion, kind, name string) []metav1.OwnerReference {
	yes := true
	return []metav1.OwnerReference{{APIVersion: apiVersion, Kind: kind, Name: name, UID: types.UID("owner-" + name), Controller: &yes}}
}

// consumerPod is a Running, Ready workload pod of claim "data" on node18 with one container mounting the volume at /data.
func consumerPod(name string, owner []metav1.OwnerReference, mounts ...corev1.VolumeMount) *corev1.Pod {
	p := mkWorkload(name, name+"-uid", "data")
	p.Spec.NodeName = "node18"
	p.OwnerReferences = owner
	if len(mounts) == 0 {
		mounts = []corev1.VolumeMount{{Name: "v", MountPath: "/data"}}
	}
	p.Spec.Containers = []corev1.Container{{Name: "main", VolumeMounts: mounts}}
	st := metav1.NewTime(started)
	p.Status.StartTime = &st
	p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	return p
}

// summary renders tasks as "Kind/name[pod,pod]" for compact assertions.
func summary(ts []Task) (out []string) {
	for _, t := range ts {
		var ps []string
		for _, p := range t.Pods {
			ps = append(ps, p.Name)
		}
		out = append(out, fmt.Sprintf("%s/%s[%s]", t.Kind, t.Name, strings.Join(ps, ",")))
	}
	return
}

func (f *fix) consumers() []Task {
	f.t.Helper()
	ts, err := f.c.Consumers(context.Background(), "uid-1")
	must(f.t, err)
	return ts
}

func TestConsumersGroupByController(t *testing.T) {
	f := newFix(t)
	f.std()
	f.rec("uid-1")
	hash := map[string]string{"pod-template-hash": "5d8f7c9b6"}
	rs := consumerPod("web-5d8f7c9b6-abcde", ctrl("apps/v1", "ReplicaSet", "web-5d8f7c9b6"))
	rs.Labels = hash
	rs2 := consumerPod("web-5d8f7c9b6-fghij", ctrl("apps/v1", "ReplicaSet", "web-5d8f7c9b6"))
	rs2.Labels = hash
	f.add(
		consumerPod("train-llama-worker-1", ctrl("batch.volcano.sh/v1alpha1", "Job", "train-llama")),
		consumerPod("train-llama-worker-0", ctrl("batch.volcano.sh/v1alpha1", "Job", "train-llama")),
		rs2, rs,
		consumerPod("debug-shell", nil),
		consumerPod("bare-ReplicaSet-pod", ctrl("apps/v1", "ReplicaSet", "orphan-rs")), // no pod-template-hash: stays a ReplicaSet
	)
	ts := f.consumers()
	want := []string{
		"Deployment/web[web-5d8f7c9b6-abcde,web-5d8f7c9b6-fghij]",
		"Job/train-llama[train-llama-worker-0,train-llama-worker-1]",
		"Pod/debug-shell[debug-shell]",
		"ReplicaSet/orphan-rs[bare-ReplicaSet-pod]",
	}
	if got := summary(ts); !slices.Equal(got, want) {
		t.Fatalf("got  %v\nwant %v", got, want)
	}
	if ts[0].APIVersion != "apps/v1" || ts[1].APIVersion != "batch.volcano.sh/v1alpha1" || ts[2].APIVersion != "v1" {
		t.Fatalf("apiVersions %q %q %q", ts[0].APIVersion, ts[1].APIVersion, ts[2].APIVersion)
	}
}

func TestConsumersReplicaSetNameMustCarryTheHash(t *testing.T) {
	f := newFix(t)
	f.std()
	f.rec("uid-1")
	p := consumerPod("x-1", ctrl("apps/v1", "ReplicaSet", "web-other"))
	p.Labels = map[string]string{"pod-template-hash": "5d8f7c9b6"} // the label disagrees with the name: do not guess a Deployment name
	f.add(p)
	if got := summary(f.consumers()); !slices.Equal(got, []string{"ReplicaSet/web-other[x-1]"}) {
		t.Fatalf("%v", got)
	}
}

func TestConsumersOnlyControllerOwnerCounts(t *testing.T) {
	f := newFix(t)
	f.std()
	f.rec("uid-1")
	p := consumerPod("p1", []metav1.OwnerReference{{APIVersion: "v1", Kind: "ConfigMap", Name: "not-a-controller", UID: "x"}}) // Controller unset
	f.add(p)
	if got := summary(f.consumers()); !slices.Equal(got, []string{"Pod/p1[p1]"}) {
		t.Fatalf("%v", got)
	}
}

func TestConsumersExcludeTempAgentAndFinishedPods(t *testing.T) {
	f := newFix(t)
	f.std()
	_, err := f.resolve(DemandLive) // our own temp agent now exists and mounts the claim
	isErr(t, err, ErrWaiting)
	if !f.hasPod(agentName("uid-1")) {
		t.Fatal("setup: no temp agent")
	}
	// the agent pod in the fake carries the claim volume; give it a container so a missing filter would show up
	f.setPod(agentName("uid-1"), func(p *corev1.Pod) {
		p.Spec.Containers = []corev1.Container{{Name: "agent", VolumeMounts: []corev1.VolumeMount{{Name: "data", MountPath: "/data"}}}}
	})
	done, failed := consumerPod("done", nil), consumerPod("failed", nil)
	done.Status.Phase, failed.Status.Phase = corev1.PodSucceeded, corev1.PodFailed
	pending := consumerPod("pending", nil)
	pending.Status.Phase = corev1.PodPending
	pending.Spec.NodeName = ""
	pending.Status.Conditions, pending.Status.StartTime = nil, nil
	term := consumerPod("term", nil)
	now := metav1.NewTime(started)
	term.DeletionTimestamp = &now
	f.add(done, failed, pending, term, consumerPod("running", nil))
	got := summary(f.consumers())
	want := []string{"Pod/pending[pending]", "Pod/running[running]", "Pod/term[term]"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
	ts := f.consumers()
	byName := map[string]TaskPod{}
	for _, tk := range ts {
		byName[tk.Pods[0].Name] = tk.Pods[0]
	}
	if p := byName["pending"]; p.Phase != "Pending" || p.Ready || p.Node != "" || !p.StartedAt.IsZero() || p.Terminating {
		t.Fatalf("pending: %+v", p)
	}
	if p := byName["term"]; !p.Terminating || !p.Ready || p.Phase != "Running" {
		t.Fatalf("terminating: %+v", p)
	}
	if p := byName["running"]; p.Terminating || !p.Ready || p.Node != "node18" || !p.StartedAt.Equal(started) {
		t.Fatalf("running: %+v", p)
	}
}

func TestConsumersLabelOnlyImpostorIsListed(t *testing.T) { // a label alone must not hide a pod that uses the volume
	f := newFix(t)
	f.std()
	f.rec("uid-1")
	p := consumerPod("sneaky", nil)
	p.Labels = map[string]string{"pvc-gateway/role": "volume-agent"} // no controller ownerRef to this PVC: not ours
	f.add(p)
	if got := summary(f.consumers()); !slices.Equal(got, []string{"Pod/sneaky[sneaky]"}) {
		t.Fatalf("%v", got)
	}
}

func TestConsumersOtherClaimsAndNamespacesAreIgnored(t *testing.T) {
	f := newFix(t)
	f.std()
	f.rec("uid-1")
	other := consumerPod("other-claim", nil)
	other.Spec.Volumes[0].PersistentVolumeClaim.ClaimName = "something-else"
	same := consumerPod("same-claim-elsewhere", nil)
	same.Namespace = "not-" + ns // the claim name "data" exists in other namespaces too
	noVol := consumerPod("no-pvc", nil)
	noVol.Spec.Volumes = nil
	f.cs.CoreV1().Pods(same.Namespace).Create(context.Background(), same, metav1.CreateOptions{})
	f.add(other, noVol, consumerPod("mine", nil))
	if got := summary(f.consumers()); !slices.Equal(got, []string{"Pod/mine[mine]"}) {
		t.Fatalf("%v", got)
	}
	// "keep it to one namespace": the fallback path lists pods of this PVC's namespace only
	for _, a := range f.cs.Actions() {
		if a.GetVerb() == "list" && a.GetResource().Resource == "pods" && a.GetNamespace() == "" {
			t.Fatal("Consumers must not list pods cluster-wide")
		}
	}
}

func TestConsumersMountsAndReadOnly(t *testing.T) {
	f := newFix(t)
	f.std()
	f.rec("uid-1")
	p := consumerPod("multi", nil)
	p.Spec.Volumes = append(p.Spec.Volumes,
		corev1.Volume{Name: "ro-vol", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "data", ReadOnly: true}}},
		corev1.Volume{Name: "scratch", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}})
	p.Spec.Containers = []corev1.Container{
		{Name: "worker", VolumeMounts: []corev1.VolumeMount{
			{Name: "v", MountPath: "/data"},                                 // rw volume, rw mount
			{Name: "v", MountPath: "/data-ro", ReadOnly: true},              // mount says ro
			{Name: "v", MountPath: "/data/exp", SubPath: "exp-1"},           // subPath
			{Name: "v", MountPath: "/data/env", SubPathExpr: "$(POD_NAME)"}, // subPathExpr
			{Name: "ro-vol", MountPath: "/ro"},                              // volume says ro
			{Name: "scratch", MountPath: "/tmp"},                            // not this PVC
		}},
		{Name: "sidecar", VolumeMounts: []corev1.VolumeMount{{Name: "v", MountPath: "/side", SubPath: "both", SubPathExpr: "ignored"}}},
		{Name: "idle"}, // mounts nothing of ours
	}
	p.Spec.InitContainers = []corev1.Container{{Name: "init", VolumeMounts: []corev1.VolumeMount{{Name: "v", MountPath: "/init"}}}} // not listed
	f.add(p)
	ts := f.consumers()
	if len(ts) != 1 || len(ts[0].Pods) != 1 {
		t.Fatalf("%v", summary(ts))
	}
	got := ts[0].Pods[0].Mounts
	want := []PodMount{
		{Container: "worker", MountPath: "/data", SubPath: "", ReadOnly: false},
		{Container: "worker", MountPath: "/data-ro", SubPath: "", ReadOnly: true},
		{Container: "worker", MountPath: "/data/exp", SubPath: "exp-1", ReadOnly: false},
		{Container: "worker", MountPath: "/data/env", SubPath: "$(POD_NAME)", ReadOnly: false},
		{Container: "worker", MountPath: "/ro", SubPath: "", ReadOnly: true},
		{Container: "sidecar", MountPath: "/side", SubPath: "both", ReadOnly: false},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("mounts\n got %+v\nwant %+v", got, want)
	}
	// a pod that references the claim but mounts it nowhere in a regular container is still a consumer, with an empty list
	q := consumerPod("init-only", nil)
	q.Spec.Containers = []corev1.Container{{Name: "main"}}
	q.Spec.InitContainers = []corev1.Container{{Name: "init", VolumeMounts: []corev1.VolumeMount{{Name: "v", MountPath: "/init"}}}}
	f.add(q)
	for _, tk := range f.consumers() {
		if tk.Name == "init-only" && (tk.Pods[0].Mounts == nil || len(tk.Pods[0].Mounts) != 0) {
			t.Fatalf("want an empty, non-nil mounts list: %#v", tk.Pods[0].Mounts)
		}
	}
}

func TestConsumersMountedFlag(t *testing.T) {
	f := newFix(t)
	f.std()
	f.rec("uid-1")
	f.add(consumerPod("a", nil), consumerPod("b", nil), consumerPod("c", nil), consumerPod("d", nil))
	pods := func() map[string]bool {
		m := map[string]bool{}
		for _, tk := range f.consumers() {
			m[tk.Pods[0].Name] = tk.Pods[0].Mounted
		}
		return m
	}
	for n, v := range pods() {
		if v {
			t.Fatalf("%s mounted before any report", n)
		}
	}
	f.c.ReportMounts("node18", nodeAddr, []NodeMount{
		mnt("a-uid", "pv-1", 1),     // a: reported
		mnt("b-uid", "pv-other", 2), // b: a different volume
		mnt("zzz-uid", "pv-1", 3),   // not a consumer at all
	})
	f.c.ReportMounts("node-elsewhere", nodeAddr, []NodeMount{mnt("c-uid", "pv-1", 4)}) // c: reported by a node it does not run on
	got := pods()
	if !got["a"] || got["b"] || got["c"] || got["d"] {
		t.Fatalf("mounted flags %v", got)
	}
	f.c.ReportMounts("node18", nodeAddr, nil) // the node agent no longer sees it
	if pods()["a"] {
		t.Fatal("mounted must follow the latest snapshot")
	}
}

func TestConsumersHostPathIsNeverMounted(t *testing.T) { // kubelet does not mount hostPath PVs under its pods dir
	f := newFix(t)
	f.hostPathPVFixture("ReadWriteOnce", "")
	f.rec("uid-1")
	f.add(consumerPod("a", nil))
	f.c.ReportMounts("node18", nodeAddr, []NodeMount{mnt("a-uid", "pv-1", 1)}) // even a report that names the pod and the volume
	if f.consumers()[0].Pods[0].Mounted {
		t.Fatal("hostPath volumes are never reported by the node agent")
	}
}

func TestConsumersErrors(t *testing.T) {
	f := newFix(t)
	_, err := f.c.Consumers(context.Background(), "nope")
	isErr(t, err, ErrNotFound)
	f.std()
	f.rec("uid-1")
	f.markDeleting("data")
	f.rec("uid-1")
	_, err = f.c.Consumers(context.Background(), "uid-1")
	isErr(t, err, ErrDeleting)
	if got, err := newFix(t).c.Consumers(context.Background(), ""); got != nil || err == nil {
		t.Fatal("empty uid")
	}
}

func TestConsumersEmptyIsNotNil(t *testing.T) {
	f := newFix(t)
	f.std()
	f.rec("uid-1")
	if ts := f.consumers(); ts == nil || len(ts) != 0 {
		t.Fatalf("%#v", ts)
	}
}

func TestConsumersUseThePodInformerCache(t *testing.T) {
	f := newFix(t)
	f.std()
	f.add(consumerPod("before-run", nil)) // the informer sees this through its initial list
	// After the caches are synced the API is made unable to list pods (an atomic flag: the reactor runs on informer and worker
	// goroutines, so the test may not touch a plain bool). Everything below then proves the cache is used: a List would fail.
	var apiDown atomic.Bool
	f.cs.PrependReactor("list", "pods", func(ktesting.Action) (bool, runtime.Object, error) {
		if apiDown.Load() {
			return true, nil, errors.New("api unavailable: the informer cache must be used")
		}
		return false, nil, nil
	})
	want := make(chan struct{}, 8)
	f.c.hooks.OnRegistered = func(PVCInfo) { want <- struct{}{} }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- f.c.Run(ctx) }()
	<-want                                   // Run synced and reconciled
	deadline := time.After(10 * time.Second) // safety net only: the informer delivers events asynchronously
	waitFor := func(n int, what string) {
		t.Helper()
		for {
			if ts, err := f.c.Consumers(ctx, "uid-1"); err == nil && len(ts) == n {
				return
			}
			select {
			case <-deadline:
				t.Fatal(what)
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	waitFor(1, "the cache never showed the pod that existed before Run")
	f.add(consumerPod("after-run", nil)) // reaches the cache through the watch
	waitFor(2, "the cache never showed the pod created after Run")
	apiDown.Store(true)
	for range 20 { // Consumers itself must not list
		if ts, err := f.c.Consumers(ctx, "uid-1"); err != nil || len(ts) != 2 {
			t.Fatalf("Consumers must answer from the cache while the API is unusable: %v %v", summary(ts), err)
		}
	}
	cancel()
	must(t, <-done)
	if _, err := f.c.Consumers(context.Background(), "uid-1"); err == nil {
		t.Fatal("after Run ended the cache is stale: Consumers must fall back to the API, which fails here")
	}
}

func TestConsumersCacheIsScopedToWatchedNamespaces(t *testing.T) {
	f := newFix(t, watchCfg(ns))
	f.std()
	f.add(consumerPod("mine", nil))
	other := consumerPod("elsewhere", nil)
	other.Namespace = "kube-other"
	_, err := f.cs.CoreV1().Pods("kube-other").Create(context.Background(), other, metav1.CreateOptions{})
	must(t, err)
	registered := make(chan struct{}, 4)
	f.c.hooks.OnRegistered = func(PVCInfo) { registered <- struct{}{} }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- f.c.Run(ctx) }()
	<-registered
	deadline := time.After(10 * time.Second)
	for {
		ts, _ := f.c.Consumers(ctx, "uid-1")
		if len(ts) == 1 {
			if got := summary(ts); got[0] != "Pod/mine[mine]" {
				t.Fatalf("%v", got)
			}
			break
		}
		select {
		case <-deadline:
			t.Fatal("no pod from the namespaced informer")
		case <-time.After(10 * time.Millisecond):
		}
	}
	cancel()
	must(t, <-done)
}
