package coordinator

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ktesting "k8s.io/client-go/testing"
)

const gwNS = "pvc-gateway"

func dockerSecret(ns, name string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, Labels: map[string]string{"x": "y"}},
		Type:       corev1.SecretTypeDockerConfigJson,
		Data:       map[string][]byte{corev1.DockerConfigJsonKey: []byte(`{"auths":{"registry.example":{"auth":"dTpw"}}}`)},
	}
}

func (f *fix) addSecret(s *corev1.Secret) {
	f.t.Helper()
	_, err := f.cs.CoreV1().Secrets(s.Namespace).Create(context.Background(), s, metav1.CreateOptions{})
	must(f.t, err)
}

func pullCfg(gatewayNS string, names ...string) func(*Config) {
	return func(c *Config) { c.Namespace, c.ImagePullSecrets = gatewayNS, names }
}

func refNames(p corev1.Pod) (out []string) {
	for _, r := range p.Spec.ImagePullSecrets {
		out = append(out, r.Name)
	}
	return
}

func TestPullSecretSameNamespaceIsReferencedDirectly(t *testing.T) { // pull secrets, gateway namespace == PVC namespace
	f := newFix(t, pullCfg(ns, "reg"))
	f.std()
	_, err := f.resolve(DemandLive)
	isErr(t, err, ErrWaiting)
	if got := refNames(f.agentPod()); !slices.Equal(got, []string{"reg"}) {
		t.Fatalf("imagePullSecrets %v", got)
	}
	if n := f.creates("secrets"); n != 1 { // only the token secret
		t.Fatalf("no copy is needed in the gateway's own namespace, secrets created: %d", n)
	}
	if _, err := f.cs.CoreV1().Secrets(ns).Get(context.Background(), "reg", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatal("the gateway must not read or create the secret in its own namespace")
	}
}

func TestPullSecretIsCopiedIntoPVCNamespace(t *testing.T) { // pull secrets, different namespace
	f := newFix(t, pullCfg(gwNS, "reg-a", "reg-b"))
	f.addSecret(dockerSecret(gwNS, "reg-a"))
	f.addSecret(dockerSecret(gwNS, "reg-b"))
	f.std()
	setup := len(f.cs.Actions()) // the fixture's own creates are not the gateway's
	_, err := f.resolve(DemandLive)
	isErr(t, err, ErrWaiting)
	p := f.agentPod()
	names := refNames(p)
	if len(names) != 2 || names[0] == "reg-a" || names[0] == names[1] {
		t.Fatalf("the pod must reference the copies in its own namespace: %v", names)
	}
	for i, src := range []string{"reg-a", "reg-b"} {
		cp, err := f.cs.CoreV1().Secrets(ns).Get(context.Background(), names[i], metav1.GetOptions{})
		must(t, err)
		orig, _ := f.cs.CoreV1().Secrets(gwNS).Get(context.Background(), src, metav1.GetOptions{})
		if cp.Type != corev1.SecretTypeDockerConfigJson || string(cp.Data[corev1.DockerConfigJsonKey]) != string(orig.Data[corev1.DockerConfigJsonKey]) {
			t.Fatalf("copy of %s: type %s data %q", src, cp.Type, cp.Data)
		}
		if len(cp.OwnerReferences) != 1 || cp.OwnerReferences[0].Kind != "PersistentVolumeClaim" || cp.OwnerReferences[0].UID != "uid-1" || cp.Labels[labelUID] != "uid-1" {
			t.Fatalf("the copy is owned by the PVC: %+v labels %v", cp.OwnerReferences, cp.Labels)
		}
		if !strings.Contains(cp.Name, src) {
			t.Fatalf("name %q should say which secret it copies", cp.Name)
		}
	}
	if _, err := f.cs.CoreV1().Secrets(gwNS).Get(context.Background(), "reg-a", metav1.GetOptions{}); err != nil {
		t.Fatal("the source secret must stay untouched")
	}
	for _, a := range f.cs.Actions()[setup:] {
		if a.GetResource().Resource == "secrets" && a.GetNamespace() == gwNS && a.GetVerb() != "get" {
			t.Fatalf("only get is needed in the gateway namespace, saw %s", a.GetVerb())
		}
	}

	// the copies go away with the agent: registry credentials do not stay in a user namespace
	f.markReady("uid-1")
	f.rec("uid-1")
	f.c.Release("uid-1")
	f.clk.advance(3 * time.Minute)
	f.rec("uid-1")
	if f.hasPod(agentName("uid-1")) {
		t.Fatal("setup: idle agent not reclaimed")
	}
	for _, n := range names {
		if _, err := f.cs.CoreV1().Secrets(ns).Get(context.Background(), n, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			t.Fatalf("pull secret copy %s must be deleted with the agent: %v", n, err)
		}
	}
}

func TestPullSecretCopiesAreUniquePerPVC(t *testing.T) { // two PVCs in one namespace must not share (and delete) one copy
	f := newFix(t, pullCfg(gwNS, "reg"))
	f.addSecret(dockerSecret(gwNS, "reg"))
	f.std()
	f.add(mkPV("pv-2", "pv-uid-2"), mkPVC("other", "uid-2", "pv-2"))
	_, _ = f.resolve(DemandLive)
	_, _ = f.c.Resolve(context.Background(), "uid-2", DemandLive)
	ps := f.agentPods()
	if len(ps) != 2 {
		t.Fatalf("%d agents", len(ps))
	}
	if a, b := refNames(ps[0]), refNames(ps[1]); a[0] == b[0] {
		t.Fatalf("both agents reference the same copy %q", a[0])
	}
}

func TestPullSecretProblemsFailTheAttempt(t *testing.T) { // a pod that cannot pull is never created
	for name, tc := range map[string]struct{ setup func(f *fix) }{
		"missing": {func(f *fix) {}},
		"wrong type": {func(f *fix) {
			s := dockerSecret(gwNS, "reg")
			s.Type = corev1.SecretTypeOpaque
			f.addSecret(s)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFix(t, pullCfg(gwNS, "reg"))
			tc.setup(f)
			f.std()
			_, _ = f.resolve(DemandLive)
			for range 6 {
				_ = f.c.Reconcile(context.Background(), "uid-1")
			}
			if len(f.agentPods()) != 0 {
				t.Fatal("no pod without a usable pull secret")
			}
			if got := f.access("uid-1"); got != AccessUnavailable {
				t.Fatalf("after the retries the state is %s", got)
			}
			if _, err := f.resolve(DemandLive); err == nil || !strings.Contains(err.Error(), "reg") && name == "missing" {
				t.Logf("resolve error: %v", err)
			}
		})
	}
}

func TestNoPullSecretsConfigured(t *testing.T) {
	f := newFix(t)
	f.std()
	_, _ = f.resolve(DemandLive)
	if got := refNames(f.agentPod()); len(got) != 0 {
		t.Fatalf("%v", got)
	}
	g := newFix(t, pullCfg("", "reg")) // gateway namespace unknown: reference directly, copying is impossible
	g.std()
	_, _ = g.resolve(DemandLive)
	if got := refNames(g.agentPod()); !slices.Equal(got, []string{"reg"}) {
		t.Fatalf("%v", got)
	}
}

// ---------- WatchNamespaces ----------

func (f *fix) addIn(ns string, objs ...runtime.Object) {
	f.t.Helper()
	for _, o := range objs {
		switch o := o.(type) {
		case *corev1.PersistentVolumeClaim:
			o.Namespace = ns
			_, err := f.cs.CoreV1().PersistentVolumeClaims(ns).Create(context.Background(), o, metav1.CreateOptions{})
			must(f.t, err)
		case *corev1.PersistentVolume:
			_, err := f.cs.CoreV1().PersistentVolumes().Create(context.Background(), o, metav1.CreateOptions{})
			must(f.t, err)
		}
	}
}

func watchCfg(nss ...string) func(*Config) { return func(c *Config) { c.WatchNamespaces = nss } }

func TestWatchNamespacesLimitReconcileAndResolve(t *testing.T) {
	f := newFix(t, watchCfg("team"))
	f.add(mkPV("pv-1", "pv-uid-1"), mkPVC("data", "uid-1", "pv-1"))
	f.addIn("kube-other", mkPV("pv-2", "pv-uid-2"), mkPVC("secret", "uid-2", "pv-2"))
	f.rec("uid-1")
	f.rec("uid-2") // not watched: must be ignored, not registered
	if _, ok := f.c.PVC("uid-2"); ok {
		t.Fatal("a PVC outside the watched namespaces must stay invisible")
	}
	_, err := f.c.Resolve(context.Background(), "uid-2", DemandLive)
	isErr(t, err, ErrNotFound)
	if len(f.reg) != 1 || f.reg[0].UID != "uid-1" || len(f.agentPods()) != 0 {
		t.Fatalf("registered %+v, agents %d", f.reg, len(f.agentPods()))
	}
	if ps := f.c.PVCs(); len(ps) != 1 || ps[0].UID != "uid-1" {
		t.Fatalf("PVCs %+v", ps)
	}
	g := newFix(t, watchCfg("team", "kube-other")) // several namespaces, and an empty list means all
	g.add(mkPV("pv-1", "pv-uid-1"), mkPVC("data", "uid-1", "pv-1"))
	g.addIn("kube-other", mkPV("pv-2", "pv-uid-2"), mkPVC("secret", "uid-2", "pv-2"))
	g.rec("uid-1")
	g.rec("uid-2")
	if len(g.c.PVCs()) != 2 {
		t.Fatalf("%+v", g.c.PVCs())
	}
	h := newFix(t)
	h.addIn("anywhere", mkPV("pv-9", "pv-uid-9"), mkPVC("x", "uid-9", "pv-9"))
	h.rec("uid-9")
	if _, ok := h.c.PVC("uid-9"); !ok {
		t.Fatal("no restriction means every namespace")
	}
}

func TestWatchNamespacesLimitInformers(t *testing.T) {
	f := newFix(t, watchCfg("team"))
	f.add(mkPV("pv-1", "pv-uid-1"), mkPVC("data", "uid-1", "pv-1"))
	f.addIn("kube-other", mkPV("pv-2", "pv-uid-2"), mkPVC("secret", "uid-2", "pv-2"))
	var namespaces []string
	f.cs.PrependReactor("list", "persistentvolumeclaims", func(a ktesting.Action) (bool, runtime.Object, error) {
		namespaces = append(namespaces, a.GetNamespace())
		return false, nil, nil
	})
	registered := make(chan string, 4)
	f.c.hooks.OnRegistered = func(i PVCInfo) { registered <- i.UID }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- f.c.Run(ctx) }()
	if uid := <-registered; uid != "uid-1" {
		t.Fatalf("registered %s", uid)
	}
	f.add(mkPV("pv-3", "pv-uid-3")) // a later PVC in the watched namespace proves the queue has drained the earlier events
	_, err := f.cs.CoreV1().PersistentVolumeClaims("team").Create(context.Background(), mkPVC("late", "uid-3", "pv-3"), metav1.CreateOptions{})
	must(t, err)
	if uid := <-registered; uid != "uid-3" {
		t.Fatalf("second registration was %s: the unwatched PVC leaked in", uid)
	}
	cancel()
	must(t, <-done)
	if _, ok := f.c.PVC("uid-2"); ok {
		t.Fatal("uid-2 is in an unwatched namespace")
	}
	for _, n := range namespaces {
		if n != "team" {
			t.Fatalf("an informer listed PVCs in namespace %q", n)
		}
	}
	if len(namespaces) == 0 {
		t.Fatal("expected a namespaced list")
	}
}
