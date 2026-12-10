package coordinator

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

const (
	ns       = "team"
	agentIP  = "198.51.100.3"
	agentUID = "agent-pod-uid"
	nodeAddr = "198.51.100.4:8090"
)

var master = []byte("0123456789abcdef-master")

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time          { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) advance(d time.Duration) { c.mu.Lock(); defer c.mu.Unlock(); c.t = c.t.Add(d) }

type fenceRec struct {
	Old    Route
	NewGen uint64
}

type fix struct {
	t       testing.TB
	cs      *fake.Clientset
	c       *Coordinator
	clk     *clock
	mu      sync.Mutex
	reg     []PVCInfo
	del     []PVCInfo
	fences  []fenceRec
	onFence func(old Route, newGen uint64) error
}

func newFix(t testing.TB, mut ...func(*Config)) *fix {
	f := &fix{t: t, cs: fake.NewSimpleClientset(), clk: &clock{t: time.Unix(1_700_000_000, 0)}}
	cfg := Config{ClusterID: "c1", AgentImage: "agent:test", AgentPort: 8090, TokenSecret: master, IdleTTL: 2 * time.Minute,
		StartupTimeout: time.Minute, Debounce: 3 * time.Second, MaxActive: 10, MaxPerNamespace: 5, MaxCreateRetries: 3, Now: f.clk.Now}
	for _, m := range mut {
		m(&cfg)
	}
	f.c = New(cfg, f.cs, Hooks{
		OnRegistered: func(i PVCInfo) { f.mu.Lock(); f.reg = append(f.reg, i); f.mu.Unlock() },
		OnDeleted:    func(i PVCInfo) { f.mu.Lock(); f.del = append(f.del, i); f.mu.Unlock() },
		Fence: func(_ context.Context, old Route, g uint64) error {
			f.mu.Lock()
			f.fences = append(f.fences, fenceRec{old, g})
			h := f.onFence
			f.mu.Unlock()
			if h != nil {
				return h(old, g)
			}
			return nil
		},
	})
	return f
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func isErr(t testing.TB, err, target error) {
	t.Helper()
	if !errors.Is(err, target) {
		t.Fatalf("want %v, got %v", target, err)
	}
}

func (f *fix) add(objs ...runtime.Object) {
	f.t.Helper()
	for _, o := range objs {
		var err error
		switch o := o.(type) {
		case *corev1.PersistentVolumeClaim:
			_, err = f.cs.CoreV1().PersistentVolumeClaims(o.Namespace).Create(context.Background(), o, metav1.CreateOptions{})
		case *corev1.PersistentVolume:
			_, err = f.cs.CoreV1().PersistentVolumes().Create(context.Background(), o, metav1.CreateOptions{})
		case *corev1.Pod:
			_, err = f.cs.CoreV1().Pods(o.Namespace).Create(context.Background(), o, metav1.CreateOptions{})
		}
		must(f.t, err)
	}
}

func mkPVC(name, uid, pv string, modes ...corev1.PersistentVolumeAccessMode) *corev1.PersistentVolumeClaim {
	if len(modes) == 0 {
		modes = []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany}
	}
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, UID: types.UID(uid)},
		Spec:       corev1.PersistentVolumeClaimSpec{VolumeName: pv, AccessModes: modes},
		Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound,
			Capacity: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("10Gi")}},
	}
}

func mkPV(name, uid string) *corev1.PersistentVolume {
	return &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(uid)}}
}

func mkWorkload(name, uid, claim string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, UID: types.UID(uid)},
		Spec: corev1.PodSpec{Volumes: []corev1.Volume{{Name: "v", VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim}}}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
}

func mnt(podUID, pv string, id uint64) NodeMount {
	return NodeMount{PodUID: podUID, VolumeName: pv, MountID: id, MountPath: "/var/lib/kubelet/pods/" + podUID + "/volumes/kubernetes.io~csi/" + pv + "/mount"}
}

// std registers pvc "data" (uid-1, pv-1, RWX) and its PV.
func (f *fix) std(modes ...corev1.PersistentVolumeAccessMode) {
	f.add(mkPV("pv-1", "pv-uid-1"), mkPVC("data", "uid-1", "pv-1", modes...))
}

func (f *fix) workload(node, addr string, id uint64) {
	f.t.Helper()
	f.add(mkWorkload("job-"+node, "job-uid-"+node, "data"))
	f.c.ReportMounts(node, addr, []NodeMount{mnt("job-uid-"+node, "pv-1", id)})
}

// dropWorkload ends the workload on node: the pod is gone and the node's mount snapshot empties.
func (f *fix) dropWorkload(node string) {
	f.t.Helper()
	must(f.t, f.cs.CoreV1().Pods(ns).Delete(context.Background(), "job-"+node, metav1.DeleteOptions{}))
	f.c.ReportMounts(node, nodeAddr, nil)
}

func (f *fix) rec(uid string) {
	f.t.Helper()
	must(f.t, f.c.Reconcile(context.Background(), uid))
}

func (f *fix) resolve(d Demand) (Route, error) {
	return f.c.Resolve(context.Background(), "uid-1", d)
}

func (f *fix) access(uid string) AccessState {
	i, ok := f.c.PVC(uid)
	if !ok {
		f.t.Fatalf("pvc %s unknown", uid)
	}
	return i.Access
}

func (f *fix) agentPods() []corev1.Pod {
	l, err := f.cs.CoreV1().Pods("").List(context.Background(), metav1.ListOptions{LabelSelector: "pvc-gateway/role=volume-agent"})
	must(f.t, err)
	return l.Items
}

func (f *fix) creates(resourceName string) (n int) {
	for _, a := range f.cs.Actions() {
		if a.GetVerb() != "create" || a.GetResource().Resource != resourceName {
			continue
		}
		// fixtures (workload pods, other agents) are created through the same clientset: count only ours
		if o, ok := a.(ktesting.CreateAction); ok && resourceName == "pods" {
			if pod, ok := o.GetObject().(*corev1.Pod); ok && pod.Labels["pvc-gateway/pvc-uid"] != "uid-1" {
				continue
			}
		}
		n++
	}
	return
}

func (f *fix) markReady(uid string) {
	f.t.Helper()
	p, err := f.cs.CoreV1().Pods(ns).Get(context.Background(), agentName(uid), metav1.GetOptions{})
	must(f.t, err)
	p.UID = agentUID
	p.Status.Phase = corev1.PodRunning
	p.Status.PodIP = agentIP
	p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	_, err = f.cs.CoreV1().Pods(ns).Update(context.Background(), p, metav1.UpdateOptions{})
	must(f.t, err)
}

// startAgent drives a PVC with live demand to AgentServing.
func (f *fix) startAgent() Route {
	f.t.Helper()
	_, err := f.resolve(DemandLive)
	isErr(f.t, err, ErrWaiting)
	f.markReady("uid-1")
	f.rec("uid-1")
	r, err := f.resolve(DemandLive)
	must(f.t, err)
	return r
}

func (f *fix) markDeleting(name string) {
	f.t.Helper()
	p, err := f.cs.CoreV1().PersistentVolumeClaims(ns).Get(context.Background(), name, metav1.GetOptions{})
	must(f.t, err)
	now := metav1.NewTime(f.clk.Now())
	p.DeletionTimestamp = &now
	_, err = f.cs.CoreV1().PersistentVolumeClaims(ns).Update(context.Background(), p, metav1.UpdateOptions{})
	must(f.t, err)
}

func (f *fix) hasPod(name string) bool {
	_, err := f.cs.CoreV1().Pods(ns).Get(context.Background(), name, metav1.GetOptions{})
	return err == nil
}

// ---------- T-MR ----------

func TestMountSource(t *testing.T) { // T-MR-01 / T-MR-02
	pvc := mkPVC("data", "uid-1", "pv-1")
	pod := mkWorkload("p", "pu", "data")
	if s, ok := sourceOf(pod, pvc); !ok || s != SourceWorkload {
		t.Fatalf("plain pod: %v %v", s, ok)
	}
	ctrl := true
	pod.Labels = map[string]string{"pvc-gateway/role": "volume-agent", "pvc-gateway/pvc-uid": "uid-1"}
	pod.OwnerReferences = []metav1.OwnerReference{{APIVersion: "v1", Kind: "PersistentVolumeClaim", Name: "data", UID: "uid-1", Controller: &ctrl}}
	if s, ok := sourceOf(pod, pvc); !ok || s != SourceTemporaryAgent {
		t.Fatalf("label+ownerRef+uid: %v %v", s, ok) // T-MR-01
	}
	bad := map[string]func(p *corev1.Pod){
		"label only":           func(p *corev1.Pod) { p.OwnerReferences = nil },
		"owner uid differs":    func(p *corev1.Pod) { p.OwnerReferences[0].UID = "uid-other" },
		"owner kind differs":   func(p *corev1.Pod) { p.OwnerReferences[0].Kind = "Pod" },
		"owner not controller": func(p *corev1.Pod) { p.OwnerReferences[0].Controller = nil },
	}
	for name, mut := range bad { // T-MR-02
		p := pod.DeepCopy()
		mut(p)
		if s, ok := sourceOf(p, pvc); !ok || s != SourceUnknown {
			t.Errorf("%s: got %v %v, want Unknown", name, s, ok)
		}
	}
	other := mkWorkload("p2", "pu2", "other-claim")
	if _, ok := sourceOf(other, pvc); ok {
		t.Error("pod that does not mount the claim must be unresolvable")
	}
}

func TestUnresolvableAndUnknownMountsAreIgnored(t *testing.T) { // T-MR-02
	f := newFix(t)
	f.std()
	ctrl := true
	p := mkWorkload("fake-agent", "fake-uid", "data")
	p.Labels = map[string]string{"pvc-gateway/role": "volume-agent"}
	p.OwnerReferences = []metav1.OwnerReference{{Kind: "PersistentVolumeClaim", Name: "data", UID: "someone-else", Controller: &ctrl}}
	f.add(p)
	f.c.ReportMounts("n1", nodeAddr, []NodeMount{mnt("fake-uid", "pv-1", 1), mnt("no-such-pod", "pv-1", 2), mnt("fake-uid", "pv-unrelated", 3)})
	f.rec("uid-1")
	_, err := f.resolve(DemandBrowse)
	isErr(t, err, ErrNoRoute)
	if got := f.access("uid-1"); got != AccessDormant {
		t.Fatalf("access %s", got)
	}
}

// ---------- T-CO-01..03 ----------

func TestRouteNodeAgent(t *testing.T) { // T-CO-01
	f := newFix(t)
	f.std()
	if len(f.reg) != 0 {
		t.Fatal("nothing registered yet")
	}
	f.workload("n1", nodeAddr, 77)
	f.rec("uid-1")
	r, err := f.resolve(DemandLive)
	must(t, err)
	want := Route{PVCUID: "uid-1", PVUID: "pv-uid-1", Namespace: ns, Name: "data", Node: "n1", Addr: nodeAddr,
		MountPath: mnt("job-uid-n1", "pv-1", 77).MountPath, MountID: 77, Gen: 1, Source: SourceWorkload}
	if r != want {
		t.Fatalf("route\n got %+v\nwant %+v", r, want)
	}
	if got := f.access("uid-1"); got != AccessNodeServing {
		t.Fatalf("access %s", got)
	}
	if len(f.agentPods()) != 0 || f.creates("pods") != 0 {
		t.Fatal("a healthy workload mount must not create pods")
	}
	if len(f.reg) != 1 || f.reg[0].UID != "uid-1" || f.reg[0].PVName != "pv-1" || f.reg[0].Capacity != 10<<30 {
		t.Fatalf("OnRegistered: %+v", f.reg)
	}
	f.rec("uid-1")
	if len(f.reg) != 1 {
		t.Fatal("OnRegistered must fire once")
	}
}

func TestRouteSticksToServingNodeAndFailsOver(t *testing.T) { // T-CO-01 (RWX / RWO preference)
	f := newFix(t)
	f.std()
	f.workload("n2", "198.51.100.5:8090", 5) // n2 reports first and gets chosen
	f.rec("uid-1")
	r, _ := f.resolve(DemandBrowse)
	if r.Node != "n2" {
		t.Fatalf("got %s", r.Node)
	}
	f.add(mkWorkload("job-n1", "job-uid-n1", "data"))
	f.c.ReportMounts("n1", nodeAddr, []NodeMount{mnt("job-uid-n1", "pv-1", 6)}) // sorts before n2, must not steal
	f.rec("uid-1")
	if r, _ := f.resolve(DemandBrowse); r.Node != "n2" || r.Gen != 1 {
		t.Fatalf("serving node must be preferred: %+v", r)
	}
	f.c.ReportMounts("n2", "198.51.100.5:8090", nil) // n2 loses its mount, n1 still has one: immediate move
	f.rec("uid-1")
	if r, _ := f.resolve(DemandBrowse); r.Node != "n1" || r.Gen != 2 {
		t.Fatalf("failover: %+v", r)
	}
}

func TestRouteReadOnlyAndBlock(t *testing.T) { // T-CO-01
	f := newFix(t)
	f.std(corev1.ReadOnlyMany)
	f.workload("n1", nodeAddr, 1)
	f.rec("uid-1")
	r, err := f.resolve(DemandBrowse)
	must(t, err)
	if !r.ReadOnly {
		t.Fatal("ROX must give a read-only route")
	}
	if i, _ := f.c.PVC("uid-1"); !i.ReadOnly {
		t.Fatal("PVCInfo.ReadOnly")
	}

	g := newFix(t)
	blk := corev1.PersistentVolumeBlock
	pvc := mkPVC("data", "uid-1", "pv-1")
	pvc.Spec.VolumeMode = &blk
	g.add(mkPV("pv-1", "pv-uid-1"), pvc)
	g.rec("uid-1")
	_, err = g.resolve(DemandLive)
	isErr(t, err, ErrBlockVolume)
	if len(g.agentPods()) != 0 {
		t.Fatal("block volume must not get an agent")
	}
	if i, _ := g.c.PVC("uid-1"); !i.Block {
		t.Fatal("PVCInfo.Block")
	}
}

func TestLiveDemandCreatesAgent(t *testing.T) { // T-CO-02
	f := newFix(t)
	f.std(corev1.ReadOnlyMany)
	_, err := f.resolve(DemandScan)
	isErr(t, err, ErrWaiting)
	if got := f.access("uid-1"); got != AccessAgentStarting {
		t.Fatalf("access %s", got)
	}
	pods := f.agentPods()
	if len(pods) != 1 {
		t.Fatalf("want 1 agent pod, got %d", len(pods))
	}
	p := pods[0]
	if p.Namespace != ns || p.Name != agentName("uid-1") {
		t.Fatalf("name %s/%s", p.Namespace, p.Name)
	}
	for k, v := range map[string]string{"app": "pvc-gateway-volume-agent", "pvc-gateway/role": "volume-agent", "pvc-gateway/pvc-uid": "uid-1"} {
		if p.Labels[k] != v {
			t.Errorf("label %s=%q", k, p.Labels[k])
		}
	}
	if len(p.OwnerReferences) != 1 {
		t.Fatalf("ownerRefs %+v", p.OwnerReferences)
	}
	or := p.OwnerReferences[0]
	if or.Kind != "PersistentVolumeClaim" || or.Name != "data" || or.UID != "uid-1" || or.Controller == nil || !*or.Controller {
		t.Fatalf("ownerRef %+v", or)
	}
	if or.BlockOwnerDeletion != nil && *or.BlockOwnerDeletion {
		t.Fatal("blockOwnerDeletion would need finalizers RBAC on PVCs")
	}
	if p.Spec.RestartPolicy != corev1.RestartPolicyNever || p.Spec.AutomountServiceAccountToken == nil || *p.Spec.AutomountServiceAccountToken {
		t.Fatalf("restart/automount: %+v", p.Spec)
	}
	if len(p.Spec.Containers) != 1 {
		t.Fatal("one container")
	}
	c := p.Spec.Containers[0]
	if c.Image != "agent:test" || !slices.Equal(c.Args, []string{"--mode=volume"}) {
		t.Fatalf("image/args %s %v", c.Image, c.Args)
	}
	env := map[string]corev1.EnvVar{}
	for _, e := range c.Env {
		env[e.Name] = e
	}
	for k, v := range map[string]string{"PVCGW_LISTEN": ":8090", "PVCGW_VOLUME_UID": "uid-1", "PVCGW_VOLUME_PATH": "/data"} {
		if env[k].Value != v {
			t.Errorf("env %s=%q", k, env[k].Value)
		}
	}
	ref := env["PVCGW_AGENT_TOKEN_SECRET"].ValueFrom
	if ref == nil || ref.SecretKeyRef == nil || ref.SecretKeyRef.Name != agentName("uid-1") || ref.SecretKeyRef.Key != "agent-token-secret" {
		t.Fatalf("token env %+v", env["PVCGW_AGENT_TOKEN_SECRET"])
	}
	if len(p.Spec.Volumes) != 1 || p.Spec.Volumes[0].PersistentVolumeClaim == nil ||
		p.Spec.Volumes[0].PersistentVolumeClaim.ClaimName != "data" || !p.Spec.Volumes[0].PersistentVolumeClaim.ReadOnly {
		t.Fatalf("volumes %+v", p.Spec.Volumes)
	}
	if len(c.VolumeMounts) != 1 || c.VolumeMounts[0].MountPath != "/data" || !c.VolumeMounts[0].ReadOnly {
		t.Fatalf("mounts %+v", c.VolumeMounts)
	}
	sc := c.SecurityContext // CHOWN: the UI changes owners (docs/design-move-copy-chmod.md §5)
	if sc == nil || sc.RunAsUser == nil || *sc.RunAsUser != 0 || sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation ||
		sc.Capabilities == nil || !slices.Equal(sc.Capabilities.Drop, []corev1.Capability{"ALL"}) ||
		!slices.Equal(sc.Capabilities.Add, []corev1.Capability{"DAC_OVERRIDE", "DAC_READ_SEARCH", "FOWNER", "CHOWN"}) ||
		sc.SeccompProfile == nil || sc.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
		t.Fatalf("securityContext %+v", sc)
	}
	if c.Resources.Requests.Cpu().IsZero() || c.Resources.Limits.Memory().IsZero() {
		t.Fatalf("resources %+v", c.Resources)
	}

	// pod becomes ready
	f.markReady("uid-1")
	f.rec("uid-1")
	r, err := f.resolve(DemandLive)
	must(t, err)
	if r.Source != SourceTemporaryAgent || r.Addr != agentIP+":8090" || r.Gen != 1 || r.MountPath != "" || !r.ReadOnly || r.PVCUID != "uid-1" {
		t.Fatalf("route %+v", r)
	}
	if got := f.access("uid-1"); got != AccessAgentServing {
		t.Fatalf("access %s", got)
	}
}

func TestAgentTokenSecretIsPerPVCAndOwned(t *testing.T) { // T-CO-02 (secret handling)
	f := newFix(t)
	f.std()
	_, err := f.resolve(DemandLive)
	isErr(t, err, ErrWaiting)
	s, err := f.cs.CoreV1().Secrets(ns).Get(context.Background(), agentName("uid-1"), metav1.GetOptions{})
	must(t, err)
	got := s.Data["agent-token-secret"]
	if len(got) < 16 || string(got) == string(master) || string(got) != string(DeriveAgentSecret(master, "uid-1")) {
		t.Fatalf("secret must be the derived per-PVC value, got %q", got)
	}
	if string(DeriveAgentSecret(master, "uid-2")) == string(got) {
		t.Fatal("derived secrets must differ per PVC")
	}
	if len(s.OwnerReferences) != 1 || s.OwnerReferences[0].UID != "uid-1" || s.OwnerReferences[0].Kind != "PersistentVolumeClaim" {
		t.Fatalf("secret ownerRefs %+v", s.OwnerReferences)
	}
	r := Route{Source: SourceTemporaryAgent, PVCUID: "uid-1"}
	if string(f.c.TokenSecretFor(r)) != string(got) || string(f.c.TokenSecretFor(Route{Source: SourceWorkload, PVCUID: "uid-1"})) != string(master) {
		t.Fatal("TokenSecretFor must pick derived for temporary agents and master for node agents")
	}

	h := newFix(t, func(c *Config) { c.TokenSecret = []byte("short") })
	h.std()
	_, err = h.resolve(DemandLive)
	isErr(t, err, ErrUnavailable)
	if len(h.agentPods()) != 0 {
		t.Fatal("a weak master secret must fail closed: no pod")
	}
}

func TestBrowseNeverCreatesPods(t *testing.T) { // T-CO-03
	f := newFix(t)
	f.std()
	for range 3 {
		_, err := f.resolve(DemandBrowse)
		isErr(t, err, ErrNoRoute)
		f.rec("uid-1")
	}
	if f.creates("pods") != 0 || f.creates("secrets") != 0 {
		t.Fatal("browse must not create anything")
	}
	if got := f.access("uid-1"); got != AccessDormant {
		t.Fatalf("access %s", got)
	}
	_, err := f.c.Resolve(context.Background(), "nope", DemandBrowse)
	isErr(t, err, ErrNotFound)
}

// ---------- T-CO-04..07 ----------

func TestAgentCreatedOnce(t *testing.T) { // T-CO-04
	f := newFix(t)
	f.std()
	for range 4 {
		_, _ = f.resolve(DemandLive)
		f.rec("uid-1")
	}
	if n := f.creates("pods"); n != 1 {
		t.Fatalf("pod created %d times", n)
	}
	if want := agentName("uid-1"); len(want) != len("pvc-attacher-")+10 || f.agentPods()[0].Name != want {
		t.Fatalf("name %s want %s", f.agentPods()[0].Name, want)
	}
}

func TestIdleTTL(t *testing.T) { // T-CO-05
	f := newFix(t)
	f.std()
	g1 := f.startAgent().Gen
	f.clk.advance(10 * time.Minute)
	f.rec("uid-1")
	if !f.hasPod(agentName("uid-1")) {
		t.Fatal("a held live demand must keep the agent alive")
	}
	f.c.Release("uid-1")
	f.clk.advance(119 * time.Second)
	f.rec("uid-1")
	if !f.hasPod(agentName("uid-1")) {
		t.Fatal("deleted before IdleTTL")
	}
	f.clk.advance(2 * time.Second)
	f.rec("uid-1")
	if f.hasPod(agentName("uid-1")) {
		t.Fatal("agent must be deleted after IdleTTL")
	}
	if _, err := f.cs.CoreV1().Secrets(ns).Get(context.Background(), agentName("uid-1"), metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("token secret must go with the pod: %v", err)
	}
	if got := f.access("uid-1"); got != AccessDormant {
		t.Fatalf("access %s", got)
	}
	_, err := f.resolve(DemandBrowse)
	isErr(t, err, ErrNoRoute)
	_, err = f.resolve(DemandLive) // demand returns: new agent, route changed => higher gen
	isErr(t, err, ErrWaiting)
	f.markReady("uid-1")
	f.rec("uid-1")
	if r, _ := f.resolve(DemandLive); r.Gen <= g1 {
		t.Fatalf("gen must grow across routes: %d -> %d", g1, r.Gen)
	}
}

func agentPod(ns, name, uid string, phase corev1.PodPhase, terminating bool) *corev1.Pod {
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name,
		Labels: map[string]string{"app": "pvc-gateway-volume-agent", "pvc-gateway/role": "volume-agent", "pvc-gateway/pvc-uid": uid}},
		Status: corev1.PodStatus{Phase: phase}}
	if terminating {
		now := metav1.Now()
		p.DeletionTimestamp = &now
	}
	return p
}

func TestQuota(t *testing.T) { // T-CO-06
	f := newFix(t, func(c *Config) { c.MaxActive = 2; c.MaxPerNamespace = 5 })
	f.std()
	f.add(agentPod("other1", "a", "x1", corev1.PodPending, false), agentPod("other2", "b", "x2", corev1.PodRunning, true))
	_, err := f.resolve(DemandLive)
	isErr(t, err, ErrQuota)
	isErr(t, err, ErrWaiting)
	if f.creates("pods") != 0 || len(f.agentPods()) != 2 { // only the two fixtures
		t.Fatalf("quota full must create nothing, pods=%d", len(f.agentPods()))
	}
	if got := f.access("uid-1"); got != AccessWaiting {
		t.Fatalf("access %s", got)
	}
	must(t, f.cs.CoreV1().Pods("other2").Delete(context.Background(), "b", metav1.DeleteOptions{}))
	f.rec("uid-1")
	if !f.hasPod(agentName("uid-1")) {
		t.Fatal("agent must be created once quota frees")
	}

	g := newFix(t, func(c *Config) { c.MaxActive = 100; c.MaxPerNamespace = 1 })
	g.std()
	g.add(agentPod(ns, "pending-peer", "x3", corev1.PodPending, false))
	_, err = g.resolve(DemandLive)
	isErr(t, err, ErrQuota)
	g.add(agentPod("elsewhere", "peer", "x4", corev1.PodRunning, false)) // other namespaces do not count per-namespace
	if g.hasPod(agentName("uid-1")) {
		t.Fatal("per-namespace quota exceeded")
	}
}

func TestCreateFailureStopsAfterRetries(t *testing.T) { // T-CO-07
	f := newFix(t)
	f.std()
	f.cs.PrependReactor("create", "pods", func(ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("boom")
	})
	_, _ = f.resolve(DemandLive)
	for range 6 {
		_ = f.c.Reconcile(context.Background(), "uid-1")
	}
	if n := f.creates("pods"); n != 3 {
		t.Fatalf("create attempts = %d, want 3", n)
	}
	if got := f.access("uid-1"); got != AccessUnavailable {
		t.Fatalf("access %s", got)
	}
	_, err := f.resolve(DemandLive)
	isErr(t, err, ErrUnavailable)
	if f.creates("pods") != 3 {
		t.Fatal("no further attempts while unavailable")
	}
	f.c.Release("uid-1") // demand lapses: failures are forgotten
	f.clk.advance(3 * time.Minute)
	_ = f.c.Reconcile(context.Background(), "uid-1")
	if got := f.access("uid-1"); got != AccessDormant {
		t.Fatalf("after cool-down access %s", got)
	}
}

func TestStartupTimeoutDeletesPod(t *testing.T) { // T-CO-07
	f := newFix(t, func(c *Config) { c.MaxCreateRetries = 2 })
	f.std()
	_, _ = f.resolve(DemandLive)
	f.clk.advance(59 * time.Second)
	f.rec("uid-1")
	if !f.hasPod(agentName("uid-1")) {
		t.Fatal("deleted before StartupTimeout")
	}
	f.clk.advance(2 * time.Second)
	f.rec("uid-1") // timeout 1: pod deleted
	if f.hasPod(agentName("uid-1")) {
		t.Fatal("not-ready pod must be deleted after StartupTimeout")
	}
	_, _ = f.resolve(DemandLive) // the client retries: attempt 2 (an unanswered client does not keep demand open forever)
	f.clk.advance(61 * time.Second)
	f.rec("uid-1") // timeout 2
	_, _ = f.resolve(DemandLive)
	f.rec("uid-1")
	if n := f.creates("pods"); n != 2 {
		t.Fatalf("creates=%d want 2", n)
	}
	if got := f.access("uid-1"); got != AccessUnavailable {
		t.Fatalf("access %s", got)
	}
}

// ---------- T-CO-08 / 09 / 15 ----------

func TestPVCDeletion(t *testing.T) { // T-CO-08
	f := newFix(t)
	f.std()
	f.startAgent()
	f.markDeleting("data")
	f.rec("uid-1")
	if got := f.access("uid-1"); got != AccessDeleting {
		t.Fatalf("access %s", got)
	}
	_, err := f.resolve(DemandBrowse)
	isErr(t, err, ErrDeleting)
	_, err = f.resolve(DemandLive)
	isErr(t, err, ErrDeleting)
	if f.hasPod(agentName("uid-1")) {
		t.Fatal("temporary agent must be deleted")
	}
	f.rec("uid-1")
	if len(f.del) != 1 || f.del[0].UID != "uid-1" {
		t.Fatalf("OnDeleted: %+v", f.del)
	}
	// PVC disappears entirely
	must(t, f.cs.CoreV1().PersistentVolumeClaims(ns).Delete(context.Background(), "data", metav1.DeleteOptions{}))
	f.rec("uid-1")
	if len(f.del) != 1 || f.access("uid-1") != AccessDeleting {
		t.Fatalf("gone PVC: del=%d access=%s", len(f.del), f.access("uid-1"))
	}
	if len(f.c.PVCs()) != 0 {
		t.Fatal("PVCs() must not list a PVC that no longer exists")
	}
}

func TestPVCGoneWithoutDeletionTimestamp(t *testing.T) { // T-CO-08
	f := newFix(t)
	f.std()
	f.startAgent()
	must(t, f.cs.CoreV1().PersistentVolumeClaims(ns).Delete(context.Background(), "data", metav1.DeleteOptions{}))
	f.rec("uid-1")
	_, err := f.resolve(DemandLive)
	isErr(t, err, ErrDeleting)
	if f.hasPod(agentName("uid-1")) || len(f.del) != 1 {
		t.Fatalf("pod must be removed and OnDeleted fired once: del=%d", len(f.del))
	}
}

func TestNoCreateWhileDeleting(t *testing.T) { // T-CO-09
	f := newFix(t)
	f.std()
	f.rec("uid-1")
	f.markDeleting("data")
	f.rec("uid-1")
	for range 3 {
		_, err := f.resolve(DemandScan)
		isErr(t, err, ErrDeleting)
		f.rec("uid-1")
	}
	if f.creates("pods") != 0 || f.creates("secrets") != 0 {
		t.Fatal("no pods or secrets while deleting")
	}
}

func TestRecreatedPVCGetsNewIdentity(t *testing.T) { // T-CO-15
	f := newFix(t)
	f.std()
	f.startAgent()
	must(t, f.cs.CoreV1().PersistentVolumeClaims(ns).Delete(context.Background(), "data", metav1.DeleteOptions{}))
	f.add(mkPV("pv-2", "pv-uid-2"), mkPVC("data", "uid-2", "pv-2"))
	f.rec("uid-2")
	f.rec("uid-1")
	if len(f.reg) != 2 || f.reg[1].UID != "uid-2" || f.reg[1].PVUID != "pv-uid-2" {
		t.Fatalf("OnRegistered: %+v", f.reg)
	}
	if len(f.del) != 1 || f.del[0].UID != "uid-1" {
		t.Fatalf("OnDeleted: %+v", f.del)
	}
	if f.access("uid-1") != AccessDeleting || f.access("uid-2") != AccessDormant {
		t.Fatalf("access %s / %s", f.access("uid-1"), f.access("uid-2"))
	}
	if ps := f.c.PVCs(); len(ps) != 1 || ps[0].UID != "uid-2" {
		t.Fatalf("PVCs: %+v", ps)
	}
	_, err := f.resolve(DemandLive)
	isErr(t, err, ErrDeleting)
	f.c.ReportMounts("n1", nodeAddr, []NodeMount{mnt("job-uid-n1", "pv-1", 3)}) // old volume's mount must not serve the new PVC
	f.add(mkWorkload("job-n1", "job-uid-n1", "data"))
	f.rec("uid-2")
	_, err = f.c.Resolve(context.Background(), "uid-2", DemandBrowse)
	isErr(t, err, ErrNoRoute)
	if f.hasPod(agentName("uid-1")) {
		t.Fatal("old agent must be gone")
	}
}

// ---------- T-CO-10..14 ----------

func TestSwitchToNodeMakeBeforeBreak(t *testing.T) { // T-CO-10 / T-CO-12
	f := newFix(t)
	f.std()
	old := f.startAgent()
	if old.Gen != 1 || old.Source != SourceTemporaryAgent {
		t.Fatalf("old route %+v", old)
	}
	f.onFence = func(o Route, newGen uint64) error {
		if !f.hasPod(agentName("uid-1")) {
			t.Error("agent pod deleted before the fence: not make-before-break")
		}
		if f.access("uid-1") != AccessSwitching {
			t.Errorf("access during switch = %s", f.access("uid-1"))
		}
		if r, err := f.resolve(DemandBrowse); err != nil || r != o {
			t.Errorf("old route must stay published until fenced: %+v %v", r, err)
		}
		return nil
	}
	f.workload("n1", nodeAddr, 9)
	f.rec("uid-1")
	if len(f.fences) != 1 || f.fences[0].Old != old || f.fences[0].NewGen != 2 {
		t.Fatalf("fences %+v", f.fences)
	}
	r, err := f.resolve(DemandLive)
	must(t, err)
	if r.Source != SourceWorkload || r.Gen != 2 || r.Addr != nodeAddr {
		t.Fatalf("new route %+v", r)
	}
	if f.hasPod(agentName("uid-1")) {
		t.Fatal("agent pod must be deleted after the switch")
	}
	if got := f.access("uid-1"); got != AccessNodeServing {
		t.Fatalf("access %s", got)
	}
}

func TestSwitchFenceFailureKeepsOldRoute(t *testing.T) { // T-CO-10
	f := newFix(t)
	f.std()
	old := f.startAgent()
	fail := true
	f.onFence = func(Route, uint64) error {
		if fail {
			return errors.New("agent unreachable")
		}
		return nil
	}
	f.workload("n1", nodeAddr, 9)
	if err := f.c.Reconcile(context.Background(), "uid-1"); err == nil {
		t.Fatal("fence failure must surface so the reconcile is retried")
	}
	if r, _ := f.resolve(DemandBrowse); r != old || !f.hasPod(agentName("uid-1")) {
		t.Fatalf("old route and pod must survive: %+v", r)
	}
	fail = false
	f.rec("uid-1")
	if r, _ := f.resolve(DemandBrowse); r.Source != SourceWorkload || r.Gen != 2 {
		t.Fatalf("retry must complete the switch: %+v", r)
	}
}

func TestLastWorkloadGoneWithDemandCreatesAgent(t *testing.T) { // T-CO-11
	f := newFix(t)
	f.std()
	f.workload("n1", nodeAddr, 9)
	f.rec("uid-1")
	r, err := f.resolve(DemandLive)
	must(t, err)
	f.dropWorkload("n1")
	f.clk.advance(4 * time.Second) // beyond Debounce
	f.rec("uid-1")
	_, err = f.resolve(DemandLive)
	isErr(t, err, ErrWaiting)
	if !f.hasPod(agentName("uid-1")) {
		t.Fatal("temporary agent must be created")
	}
	f.markReady("uid-1")
	f.rec("uid-1")
	r2, err := f.resolve(DemandLive)
	must(t, err)
	if r2.Source != SourceTemporaryAgent || r2.Gen != r.Gen+1 {
		t.Fatalf("route %+v after %+v", r2, r)
	}
}

func TestLastWorkloadGoneWithoutDemandGoesDormant(t *testing.T) { // T-CO-11
	f := newFix(t)
	f.std()
	f.workload("n1", nodeAddr, 9)
	f.rec("uid-1")
	r, _ := f.resolve(DemandBrowse)
	f.dropWorkload("n1")
	f.clk.advance(4 * time.Second)
	f.rec("uid-1")
	if got := f.access("uid-1"); got != AccessDormant {
		t.Fatalf("access %s", got)
	}
	if f.creates("pods") != 0 {
		t.Fatal("no demand: no pod")
	}
	if _, err := f.resolve(DemandBrowse); !errors.Is(err, ErrNoRoute) {
		t.Fatalf("route must be revoked: %v", err)
	}
	f.workload("n2", "198.51.100.5:8090", 4)
	f.rec("uid-1")
	if r2, _ := f.resolve(DemandBrowse); r2.Gen <= r.Gen || r2.Node != "n2" {
		t.Fatalf("gen must stay monotonic: %+v after %+v", r2, r)
	}
}

func TestGenerationMonotonicAcrossSwitches(t *testing.T) { // T-CO-12
	f := newFix(t)
	f.std()
	f.workload("n1", nodeAddr, 9)
	f.rec("uid-1")
	r1, _ := f.resolve(DemandLive)
	f.dropWorkload("n1")
	f.clk.advance(4 * time.Second)
	f.rec("uid-1")
	f.markReady("uid-1")
	f.rec("uid-1")
	r2, _ := f.resolve(DemandLive)
	f.workload("n3", "198.51.100.6:8090", 2)
	f.rec("uid-1")
	r3, _ := f.resolve(DemandLive)
	if !(r1.Gen < r2.Gen && r2.Gen < r3.Gen) || r2.Gen != r1.Gen+1 || r3.Gen != r2.Gen+1 {
		t.Fatalf("gens %d %d %d", r1.Gen, r2.Gen, r3.Gen)
	}
	if len(f.fences) != 2 || f.fences[0].NewGen != r2.Gen || f.fences[0].Old.Gen != r1.Gen ||
		f.fences[1].NewGen != r3.Gen || f.fences[1].Old.Gen != r2.Gen {
		t.Fatalf("every route change must fence the old route with the new generation: %+v", f.fences)
	}
}

func TestMountFlapWithinDebounce(t *testing.T) { // T-CO-13
	f := newFix(t)
	f.std()
	f.workload("n1", nodeAddr, 9)
	f.rec("uid-1")
	r1, _ := f.resolve(DemandLive)
	for i := range 3 { // flap repeatedly, each gap shorter than Debounce
		f.c.ReportMounts("n1", nodeAddr, nil)
		f.clk.advance(time.Second)
		f.rec("uid-1")
		if r, err := f.resolve(DemandLive); err != nil || r.Gen != r1.Gen {
			t.Fatalf("flap %d: route must hold during debounce: %+v %v", i, r, err)
		}
		f.c.ReportMounts("n1", nodeAddr, []NodeMount{mnt("job-uid-n1", "pv-1", uint64(10+i))})
		f.rec("uid-1")
	}
	r2, err := f.resolve(DemandLive)
	must(t, err)
	if r2.Gen != r1.Gen || r2.Source != SourceWorkload || r2.Node != "n1" {
		t.Fatalf("gen/source changed: %+v -> %+v", r1, r2)
	}
	if f.creates("pods") != 0 || len(f.fences) != 0 {
		t.Fatalf("flapping must not create pods (%d) or fence (%d)", f.creates("pods"), len(f.fences))
	}
}

func TestTemporaryAgentMountDoesNotTriggerRecycle(t *testing.T) { // T-CO-14
	f := newFix(t)
	f.std()
	old := f.startAgent()
	// the node agent on n1 sees the temporary agent's own mount, plus an impostor with only the label
	ctrl := true
	imp := mkWorkload("imp", "imp-uid", "data")
	imp.Labels = map[string]string{"pvc-gateway/role": "volume-agent"}
	imp.OwnerReferences = []metav1.OwnerReference{{Kind: "PersistentVolumeClaim", Name: "data", UID: "other", Controller: &ctrl}}
	f.add(imp)
	f.c.ReportMounts("n1", nodeAddr, []NodeMount{mnt(agentUID, "pv-1", 20), mnt("imp-uid", "pv-1", 21)})
	f.rec("uid-1")
	r, err := f.resolve(DemandLive)
	must(t, err)
	if r != old {
		t.Fatalf("route changed: %+v -> %+v", old, r)
	}
	if !f.hasPod(agentName("uid-1")) || len(f.fences) != 0 {
		t.Fatal("the agent's own mount must not recycle the agent")
	}
	// and when the agent stops, its mount vanishing is not a lost workload
	f.c.Release("uid-1") // startAgent opened one demand, the Resolve above a second one
	f.c.Release("uid-1")
	f.clk.advance(3 * time.Minute)
	f.rec("uid-1")
	if f.hasPod(agentName("uid-1")) || f.access("uid-1") != AccessDormant {
		t.Fatalf("idle agent must be reclaimed: %s", f.access("uid-1"))
	}
}

// ---------- Run ----------

func TestRunReconcilesFromInformers(t *testing.T) {
	f := newFix(t)
	f.std()
	f.workload("n1", nodeAddr, 9) // Run must pick up what exists at start
	registered := make(chan struct{})
	f.c.hooks.OnRegistered = func(PVCInfo) { close(registered) }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- f.c.Run(ctx) }()
	select {
	case <-registered:
	case <-time.After(10 * time.Second): // safety net only
		t.Fatal("informer-driven reconcile never registered the PVC")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestResolvedMounts(t *testing.T) { // T-MR-01 / T-MR-02 (what the node agent may serve)
	f := newFix(t)
	f.std()
	f.rec("uid-1")
	f.add(mkWorkload("job", "job-uid", "data"))
	ctrl := true
	tmp := mkWorkload("tmp", agentUID, "data")
	tmp.Labels = map[string]string{"pvc-gateway/role": "volume-agent"}
	tmp.OwnerReferences = []metav1.OwnerReference{{Kind: "PersistentVolumeClaim", Name: "data", UID: "uid-1", Controller: &ctrl}}
	imp := mkWorkload("imp", "imp-uid", "data")
	imp.Labels = map[string]string{"pvc-gateway/role": "volume-agent"}
	f.add(tmp, imp)
	f.c.ReportMounts("n1", nodeAddr, []NodeMount{
		mnt("job-uid", "pv-1", 1), mnt(agentUID, "pv-1", 2), mnt("imp-uid", "pv-1", 3), mnt("ghost", "pv-1", 4), mnt("job-uid", "pv-other", 5),
	})
	got := f.c.ResolvedMounts("n1")
	want := []ResolvedMount{{PVCUID: "uid-1", MountPath: mnt("job-uid", "pv-1", 1).MountPath}}
	if !slices.Equal(got, want) {
		t.Fatalf("got %+v want %+v", got, want)
	}
	if len(f.c.ResolvedMounts("unknown-node")) != 0 {
		t.Fatal("unknown node")
	}
	f.markDeleting("data")
	f.rec("uid-1")
	if len(f.c.ResolvedMounts("n1")) != 0 {
		t.Fatal("a deleting PVC must not be served")
	}

	g := newFix(t)
	g.std(corev1.ReadOnlyMany)
	g.rec("uid-1")
	g.add(mkWorkload("job", "job-uid", "data"))
	g.c.ReportMounts("n1", nodeAddr, []NodeMount{mnt("job-uid", "pv-1", 1)})
	if r := g.c.ResolvedMounts("n1"); len(r) != 1 || !r[0].ReadOnly {
		t.Fatalf("ROX must be read-only: %+v", r)
	}
}
