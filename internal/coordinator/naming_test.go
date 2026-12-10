package coordinator

import (
	"context"
	"regexp"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestAttacherNaming(t *testing.T) {
	n := agentName("uid-1")
	if !regexp.MustCompile(`^pvc-attacher-[0-9a-f]{10}$`).MatchString(n) {
		t.Fatalf("pod and token secret name %q, want pvc-attacher-<10 hex>", n)
	}
	if got := pullSecretName("uid-1", "reg"); got != n+"-pull-reg" {
		t.Fatalf("pull copy %q", got)
	}
	if agentName("uid-1") != agentName("uid-1") || agentName("uid-1") == agentName("uid-2") {
		t.Fatal("deterministic per PVC UID")
	}
}

// legacyPod is a temporary agent created by an older build under the pvcgw-<hash> name.
func (f *fix) legacyPod(running bool) {
	f.t.Helper()
	p := agentPod(ns, legacyAgentName("uid-1"), "uid-1", corev1.PodRunning, false)
	if !running {
		p.Status.Phase = corev1.PodPending
	}
	pvc, err := f.cs.CoreV1().PersistentVolumeClaims(ns).Get(context.Background(), "data", metav1.GetOptions{})
	must(f.t, err)
	p.OwnerReferences = []metav1.OwnerReference{ownerRef(pvc)}
	f.add(p, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: legacyAgentName("uid-1"), Labels: agentLabels("uid-1")}})
}

func TestLegacyAgentIsReplacedUnderTheNewName(t *testing.T) {
	f := newFix(t)
	f.std()
	f.legacyPod(true)
	_, _ = f.resolve(DemandLive)
	f.rec("uid-1")
	if _, err := f.cs.CoreV1().Pods(ns).Get(context.Background(), legacyAgentName("uid-1"), metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the legacy pvcgw-* pod must be deleted: %v", err)
	}
	if _, err := f.cs.CoreV1().Secrets(ns).Get(context.Background(), legacyAgentName("uid-1"), metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the legacy token secret must be deleted: %v", err)
	}
	if !f.hasPod(agentName("uid-1")) {
		t.Fatal("a pvc-attacher-* agent must be created for the live demand")
	}
}

func TestLegacyCleanupLeavesForeignPodsAlone(t *testing.T) {
	f := newFix(t)
	f.std()
	foreign := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: legacyAgentName("uid-1"), Labels: map[string]string{"app": "something-else"}}}
	f.add(foreign)
	f.rec("uid-1")
	if _, err := f.cs.CoreV1().Pods(ns).Get(context.Background(), legacyAgentName("uid-1"), metav1.GetOptions{}); err != nil {
		t.Fatalf("a pod that is not ours must not be deleted: %v", err)
	}
}
