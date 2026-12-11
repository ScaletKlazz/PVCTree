package coordinator

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	corev1listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/util/workqueue"
)

// Coordinator keeps, per PVC UID, the published Route and the temporary-agent lifecycle.
//
// Locking: mu guards the maps and every pvcState field that Resolve/Release/PVCs read. Reconcile calls
// for one UID are serialized by a per-UID lock, so Reconcile may read the fields only it writes without mu.
// API calls and hooks never run under mu.
//
// ponytail: Reconcile reads PVC/PV/Pod state from the API (one Get, one pod List per namespace, one
// label-filtered pod List for quota); informers in Run only trigger it. Upgrade: read from the informer listers.
type Coordinator struct {
	cfg   Config
	cs    kubernetes.Interface
	hooks Hooks
	queue workqueue.TypedRateLimitingInterface[string]

	mu           sync.Mutex
	states       map[string]*pvcState
	keys         map[string][2]string // uid -> namespace, name
	byName       map[string]string    // namespace/name -> uid
	byPV         map[string]string    // PV name -> uid
	mounts       map[string]nodeSnap
	locks        map[string]*uidLock
	leases       map[leaseKey]int
	legacyWarned map[string]bool // PVC UID + legacy label keys already warned about

	// podListers are the pod informer caches of a running Run, by watched namespace ("" = all). nil when Run is not running.
	podListers map[string]corev1listers.PodLister
}

type nodeSnap struct {
	addr   string
	mounts []NodeMount
	at     time.Time // last report
}

type pvcState struct {
	info PVCInfo
	// written only by Reconcile
	route       *Route // published route
	prev        *Route // revoked workload route whose node agent still has to be fenced by the next publish
	gen         uint64 // monotonic per PVC
	deleting    bool   // DeletionTimestamp set or PVC gone
	readRevoked bool   // allow-read=false has been announced (OnPolicyRevoked) and not yet restored
	gone        bool
	notified    bool      // OnDeleted fired
	goneAt      time.Time // when the PVC object disappeared; the tombstone is pruned TombstoneTTL later
	registered  bool      // OnRegistered fired (only once the PVC is bound to a known PV)
	failures    int       // failed temporary-agent attempts
	quota       bool
	podStart    time.Time
	reason      string      // why Access is Unavailable/Waiting, shown in Resolve errors
	drain       *drainState // old temporary agent waiting for its leases
	release     *Route      // revoked workload route whose node agent still has to be told to release the volume
	// written by Resolve/Release/ReportMounts
	demand       int       // open live demands: successful live Resolves not yet Released
	wantUntil    time.Time // a live Resolve that failed (agent starting) keeps the agent coming up until then
	lastActivity time.Time // last live Resolve or Release
	touchedAt    time.Time // last change in the mounts reported for this PVC's volume
}

type drainState struct {
	gen   uint64
	since time.Time
}

func New(cfg Config, cs kubernetes.Interface, h Hooks) *Coordinator {
	if cfg.DrainTimeout == 0 {
		cfg.DrainTimeout = 30 * time.Second
	}
	if cfg.AgentPort == 0 {
		cfg.AgentPort = 8090
	}
	if cfg.StartupTimeout == 0 {
		cfg.StartupTimeout = time.Minute
	}
	if cfg.Debounce == 0 {
		cfg.Debounce = 3 * time.Second
	}
	if cfg.MaxCreateRetries <= 0 {
		cfg.MaxCreateRetries = 3
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.FenceTimeout <= 0 {
		cfg.FenceTimeout = 10 * time.Second
	}
	if cfg.NodeSyncInterval <= 0 {
		cfg.NodeSyncInterval = 30 * time.Second
	}
	if cfg.TombstoneTTL <= 0 {
		cfg.TombstoneTTL = 24 * time.Hour
	}
	if cfg.Logf == nil {
		cfg.Logf = log.Printf
	}
	return &Coordinator{cfg: cfg, cs: cs, hooks: h,
		queue:  workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]()),
		states: map[string]*pvcState{}, keys: map[string][2]string{}, byName: map[string]string{},
		byPV: map[string]string{}, mounts: map[string]nodeSnap{}, locks: map[string]*uidLock{}, leases: map[leaseKey]int{}}
}

func (c *Coordinator) now() time.Time { return c.cfg.Now() }

// watched reports whether namespace ns is in scope (WatchNamespaces empty = every namespace).
func (c *Coordinator) watched(ns string) bool {
	return len(c.cfg.WatchNamespaces) == 0 || slices.Contains(c.cfg.WatchNamespaces, ns)
}

// DeriveAgentSecret returns the token secret handed to the temporary agent of one PVC. It verifies only
// tokens for that PVC's UID, so the gateway's master secret never reaches a user namespace.
// A master secret shorter than 16 bytes yields nil (fail closed).
func DeriveAgentSecret(master []byte, uid string) []byte {
	if len(master) < 16 {
		return nil
	}
	m := hmac.New(sha256.New, master)
	m.Write([]byte("pvc-gateway/agent-secret/v1|" + uid))
	return []byte(hex.EncodeToString(m.Sum(nil)))
}

// TokenSecretFor is the secret that signs tokens for r: derived for a temporary agent, master for a node agent.
func (c *Coordinator) TokenSecretFor(r Route) []byte {
	if r.Source == SourceTemporaryAgent {
		return DeriveAgentSecret(c.cfg.TokenSecret, r.PVCUID)
	}
	return c.cfg.TokenSecret
}

// ---------- public queries ----------

func (c *Coordinator) PVCs() []PVCInfo {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []PVCInfo
	for _, st := range c.states {
		if !st.gone {
			out = append(out, st.info)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Namespace != out[j].Namespace {
			return out[i].Namespace < out[j].Namespace
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// PVC also returns PVCs that are gone (Access=Deleting) so late callers see the tombstone. A tombstone is kept for
// Config.TombstoneTTL (default 24h) after the PVC object disappeared, then forgotten (PruneTombstones, Run). Within that window a
// late Resolve gets ErrDeleting; afterwards the UID is simply unknown (ErrNotFound). UIDs are never reused by Kubernetes.
func (c *Coordinator) PVC(uid string) (PVCInfo, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if st := c.states[uid]; st != nil {
		return st.info, true
	}
	return PVCInfo{}, false
}

// ---------- inputs ----------

// ReportMounts replaces the snapshot of one node and queues the PVCs whose mounts changed.
func (c *Coordinator) ReportMounts(node, agentAddr string, mounts []NodeMount) {
	now := c.now()
	c.mu.Lock()
	old := c.mounts[node]
	c.mounts[node] = nodeSnap{addr: agentAddr, mounts: slices.Clone(mounts), at: now}
	group := func(ms []NodeMount) map[string][]NodeMount {
		g := map[string][]NodeMount{}
		for _, m := range ms {
			g[m.VolumeName] = append(g[m.VolumeName], m)
		}
		return g
	}
	was, is := group(old.mounts), group(mounts)
	var ids []string
	for _, name := range slices.Concat(keysOf(was), keysOf(is)) {
		if slices.Equal(was[name], is[name]) && old.addr == agentAddr {
			continue
		}
		if st := c.states[c.byPV[name]]; st != nil {
			st.touchedAt = now
			ids = append(ids, st.info.UID)
		}
	}
	c.mu.Unlock()
	for _, id := range ids {
		c.queue.Add(id)
	}
}

func keysOf[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// Release ends one live demand that a successful Resolve(Live/Scan) opened. Demand is a counter: the idle clock starts when
// the last open demand ends. An unmatched extra Release is ignored.
func (c *Coordinator) Release(uid string) {
	c.mu.Lock()
	if st := c.states[uid]; st != nil && st.demand > 0 {
		if st.demand--; st.demand == 0 {
			st.lastActivity = c.now()
		}
	}
	c.mu.Unlock()
	if c.cfg.IdleTTL > 0 {
		c.queue.AddAfter(uid, c.cfg.IdleTTL)
	}
}

// OpenDemands is the number of live demands not yet released (metrics, tests).
func (c *Coordinator) OpenDemands(uid string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if st := c.states[uid]; st != nil {
		return st.demand
	}
	return 0
}

// Resolve returns the route for uid.
//
// DemandBrowse never creates anything and never waits: it returns the published route or ErrNoRoute.
// DemandLive/DemandScan record a live demand, run a reconcile, and return the route if one is published;
// otherwise ErrWaiting (agent starting; the caller retries), ErrQuota (wraps ErrWaiting; temporary-agent
// quota is full), or ErrUnavailable (create retries exhausted or the token secret is unusable).
// ErrDeleting and ErrBlockVolume apply to every demand; ErrNotFound for an unknown UID.
//
// Demand accounting: a live Resolve that returns a route opens one demand and the caller must call Release exactly once.
// A live Resolve that returns an error opens none (the caller must not Release), but still asks for the agent to be started
// and kept for StartupTimeout, so a client that retries finds it ready.
// ponytail: an unknown UID costs one PVC list; upgrade: negative cache or informer index by UID.
func (c *Coordinator) Resolve(ctx context.Context, uid string, d Demand) (Route, error) {
	st := c.lookup(uid)
	if st == nil {
		if err := c.Reconcile(ctx, uid); err != nil {
			return Route{}, err
		}
		if st = c.lookup(uid); st == nil {
			return Route{}, ErrNotFound
		}
	}
	c.mu.Lock()
	if st.deleting {
		c.mu.Unlock()
		return Route{}, ErrDeleting
	}
	if !st.info.Policy.Read {
		c.mu.Unlock()
		return Route{}, ErrPolicyReadDenied
	}
	if st.info.Unbound {
		c.mu.Unlock()
		return Route{}, ErrNotBound
	}
	live := d != DemandBrowse
	if live {
		st.wantUntil = c.now().Add(c.cfg.StartupTimeout)
		st.lastActivity = c.now()
	}
	// Fast path: a published route stays correct without a synchronous reconcile. Every change that can invalidate it (PVC,
	// PV, pod events, node mount reports, policy labels) already queues a reconcile, and agents reject stale generations.
	// Reconciling here cost three API calls per file request, and client-go's limiter turned them into seconds of queueing.
	if live && st.route != nil && !st.deleting && !st.info.Unbound && !st.info.Block && st.info.Policy.Read {
		st.demand++
		rt := *st.route
		c.mu.Unlock()
		return rt, nil
	}
	c.mu.Unlock()
	if live {
		if err := c.Reconcile(ctx, uid); err != nil {
			c.queue.AddRateLimited(uid) // transient: the caller sees the state below and retries
		}
	}
	if live { // a client that was told to wait is likely to come back: re-check once its window and the idle time are over
		c.queue.AddAfter(uid, c.cfg.StartupTimeout+c.cfg.IdleTTL) // with IdleTTL 0: one re-check after the startup window
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case st.deleting:
		return Route{}, ErrDeleting
	case !st.info.Policy.Read:
		return Route{}, ErrPolicyReadDenied
	case st.info.Unbound:
		return Route{}, ErrNotBound
	case st.info.Block:
		return Route{}, ErrBlockVolume
	case st.route != nil:
		if live {
			st.demand++
		}
		return *st.route, nil
	case !live:
		return Route{}, ErrNoRoute
	case st.info.Policy.MountDenied() && st.info.Access != AccessWaiting: // a workload mount on its way is not a denial
		return Route{}, ErrPolicyMountDenied
	case st.quota:
		return Route{}, ErrQuota
	case st.info.Access == AccessUnavailable:
		if st.reason != "" {
			return Route{}, fmt.Errorf("%w: %s", ErrUnavailable, st.reason)
		}
		return Route{}, ErrUnavailable
	}
	if st.reason != "" {
		return Route{}, fmt.Errorf("%w: %s", ErrWaiting, st.reason)
	}
	return Route{}, fmt.Errorf("%w: %s", ErrWaiting, st.info.Access)
}

func (c *Coordinator) lookup(uid string) *pvcState {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.states[uid]
}

// uidLock serializes Reconcile per UID. Entries are reference counted and removed once nobody holds or waits for them and the
// UID has no state, so Resolve calls for random UIDs do not grow the table.
type uidLock struct {
	mu   sync.Mutex
	refs int
}

func (c *Coordinator) lockUID(uid string) (unlock func()) {
	c.mu.Lock()
	l := c.locks[uid]
	if l == nil {
		l = &uidLock{}
		c.locks[uid] = l
	}
	l.refs++
	c.mu.Unlock()
	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		c.mu.Lock()
		if l.refs--; l.refs == 0 && c.states[uid] == nil {
			delete(c.locks, uid)
		}
		c.mu.Unlock()
	}
}

// ---------- reconcile ----------

// Reconcile converges one PVC. It is idempotent; a returned error means "retry with backoff".
func (c *Coordinator) Reconcile(ctx context.Context, uid string) error {
	defer c.lockUID(uid)()

	pvc, err := c.findPVC(ctx, uid)
	if err != nil {
		return err
	}
	st := c.lookup(uid)
	if pvc != nil {
		info, err := c.infoOf(ctx, pvc, st)
		if err != nil {
			return err
		}
		if st == nil {
			st = &pvcState{info: info}
			c.mu.Lock()
			c.states[uid] = st
			c.mu.Unlock()
			c.indexPVC(pvc, info)
			c.register(st, info)
		} else if !st.deleting {
			info.Access = st.info.Access
			c.mu.Lock()
			st.info = info
			c.mu.Unlock()
			c.indexPVC(pvc, info)
			c.register(st, info)
		}
	}
	if st == nil {
		return nil
	}
	if pvc != nil && !st.deleting {
		if err := c.applyPolicy(st); err != nil {
			return err
		}
	}
	if pvc == nil || pvc.DeletionTimestamp != nil {
		if pvc == nil && c.prunable(st) {
			c.prune(st)
			return nil
		}
		return c.teardown(ctx, st, pvc == nil)
	}
	return c.converge(ctx, st, pvc)
}

// warnLegacy logs the stale pre-rename policy labels of a PVC once per process (map key: UID + labels), so a PVC that still
// carries pvc-aicloud.io/allow-* after the rename to pvc-gateway.io is visible in the log without flooding it.
func (c *Coordinator) warnLegacy(uid string, keys []string) {
	k := uid + "\x00" + strings.Join(keys, ",")
	c.mu.Lock()
	if c.legacyWarned == nil {
		c.legacyWarned = map[string]bool{}
	}
	warn := !c.legacyWarned[k]
	c.legacyWarned[k] = true
	c.mu.Unlock()
	if warn {
		c.cfg.Logf("coordinator: PVC %s still carries the pre-rename policy label(s) %s: only pvc-gateway.io/allow-* are read", uid, strings.Join(keys, ", "))
	}
}

// PolicyMountDenied reports whether allow-mount=False forbids mounting this PVC by a component.
func (p Policy) MountDenied() bool { return !p.Mount }

// applyPolicy reacts to a change of the PVC's labels. read=false revokes everything and notifies OnPolicyRevoked once per
// transition false-ward (also at first sight, so an index built by an earlier process is dropped); going back to true re-arms it.
// mount=false is enforced by converge (revoke and delete the temporary agent). The caller holds the UID lock.
func (c *Coordinator) applyPolicy(st *pvcState) error {
	p := st.info.Policy
	var notify bool
	c.mu.Lock()
	if !p.Read && !st.readRevoked {
		st.readRevoked, notify = true, true
	} else if p.Read && st.readRevoked {
		st.readRevoked = false
	}
	if notify {
		st.route, st.prev, st.drain, st.release = nil, nil, nil, nil
	}
	c.mu.Unlock()
	if notify && c.hooks.OnPolicyRevoked != nil {
		c.hooks.OnPolicyRevoked(st.info)
	}
	return nil
}

// register fires OnRegistered once the PVC is bound and its PV UID is known: the index key includes the PV UID.
func (c *Coordinator) register(st *pvcState, info PVCInfo) {
	if st.registered || info.PVUID == "" || info.Unbound { // the index key includes the PV UID: nothing to register before binding
		return
	}
	st.registered = true
	if c.hooks.OnRegistered != nil {
		c.hooks.OnRegistered(info)
	}
}

func (c *Coordinator) indexPVC(pvc *corev1.PersistentVolumeClaim, info PVCInfo) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.keys[info.UID] = [2]string{pvc.Namespace, pvc.Name}
	c.byName[pvc.Namespace+"/"+pvc.Name] = info.UID
	if info.PVName != "" {
		c.byPV[info.PVName] = info.UID
	}
}

// findPVC returns nil when the PVC is gone (not found, or the name now belongs to another UID).
func (c *Coordinator) findPVC(ctx context.Context, uid string) (*corev1.PersistentVolumeClaim, error) {
	c.mu.Lock()
	k, known := c.keys[uid]
	c.mu.Unlock()
	if known {
		p, err := c.cs.CoreV1().PersistentVolumeClaims(k[0]).Get(ctx, k[1], metav1.GetOptions{})
		if apierrors.IsNotFound(err) || err == nil && string(p.UID) != uid {
			return nil, nil
		}
		return p, err
	}
	l, err := c.cs.CoreV1().PersistentVolumeClaims("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	for i := range l.Items {
		if string(l.Items[i].UID) == uid && c.watched(l.Items[i].Namespace) {
			return &l.Items[i], nil
		}
	}
	return nil, nil
}

func (c *Coordinator) infoOf(ctx context.Context, pvc *corev1.PersistentVolumeClaim, prev *pvcState) (PVCInfo, error) {
	info := PVCInfo{UID: string(pvc.UID), PVName: pvc.Spec.VolumeName, Namespace: pvc.Namespace, Name: pvc.Name,
		Capacity: pvc.Status.Capacity.Storage().Value()}
	for _, m := range pvc.Spec.AccessModes {
		info.AccessModes = append(info.AccessModes, string(m))
	}
	info.ReadOnly = len(pvc.Spec.AccessModes) > 0 && !slices.ContainsFunc(pvc.Spec.AccessModes, func(m corev1.PersistentVolumeAccessMode) bool {
		return m != corev1.ReadOnlyMany
	})
	info.Block = pvc.Spec.VolumeMode != nil && *pvc.Spec.VolumeMode == corev1.PersistentVolumeBlock
	info.Policy = ParsePolicy(pvc.Labels)
	if legacy := legacyLabels(pvc.Labels); len(legacy) > 0 {
		c.warnLegacy(info.UID, legacy)
	}
	info.Unbound = Unbound(pvc)
	if prev != nil && prev.info.PVName == info.PVName && prev.info.PVUID != "" {
		info.PVUID, info.HostPath = prev.info.PVUID, prev.info.HostPath
	} else if info.PVName != "" {
		pv, err := c.cs.CoreV1().PersistentVolumes().Get(ctx, info.PVName, metav1.GetOptions{})
		switch {
		case err == nil:
			info.PVUID, info.HostPath = string(pv.UID), pv.Spec.HostPath != nil
		case !apierrors.IsNotFound(err):
			return info, err
		}
	}
	return info, nil
}

func (c *Coordinator) teardown(ctx context.Context, st *pvcState, gone bool) error {
	c.mu.Lock()
	st.route, st.prev, st.drain, st.release = nil, nil, nil, nil
	st.deleting = true
	st.gone = st.gone || gone
	if st.gone && st.goneAt.IsZero() {
		st.goneAt = c.now()
	}
	st.quota = false
	st.info.Access = AccessDeleting
	notify := !st.notified
	st.notified = true
	info := st.info
	if gone && c.byPV[info.PVName] == info.UID {
		delete(c.byPV, info.PVName)
	}
	c.mu.Unlock()
	if notify && c.hooks.OnDeleted != nil {
		c.hooks.OnDeleted(info)
	}
	return c.deleteAgent(ctx, info.Namespace, info.UID)
}

func (c *Coordinator) setAccess(st *pvcState, a AccessState) {
	c.mu.Lock()
	st.info.Access = a
	c.mu.Unlock()
}

func (c *Coordinator) update(st *pvcState, f func()) {
	c.mu.Lock()
	f()
	c.mu.Unlock()
}

func (c *Coordinator) revoke(st *pvcState) {
	c.update(st, func() {
		if st.route != nil && st.route.Source == SourceWorkload {
			st.prev = st.route // its node agent is alive and must still be fenced
		}
		st.route = nil
	})
}

func (c *Coordinator) later(uid string, d time.Duration) {
	if d > 0 {
		c.queue.AddAfter(uid, d+10*time.Millisecond)
	}
}

func hasMode(info PVCInfo, m corev1.PersistentVolumeAccessMode) bool {
	return slices.Contains(info.AccessModes, string(m))
}

// singleNode: the volume attaches to one node only (RWO, RWOP).
func singleNode(info PVCInfo) bool {
	return !hasMode(info, corev1.ReadWriteMany) && !hasMode(info, corev1.ReadOnlyMany)
}

func finished(p *corev1.Pod) bool {
	return p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed
}

func (c *Coordinator) converge(ctx context.Context, st *pvcState, pvc *corev1.PersistentVolumeClaim) error {
	now := c.now()
	var info PVCInfo
	var held bool // a live demand is open, or one was made recently enough that its client is still waiting
	var last, touched time.Time
	c.update(st, func() {
		info, held, last, touched = st.info, st.demand > 0 || now.Before(st.wantUntil), st.lastActivity, st.touchedAt
		st.quota = false
		st.reason = ""
		if st.failures >= c.cfg.MaxCreateRetries && !held && now.Sub(last) >= max(c.cfg.IdleTTL, c.cfg.StartupTimeout) {
			st.failures = 0 // demand lapsed: forget the failures
		}
	})
	route := st.route
	if info.Unbound { // no volume yet: nothing to serve, and never create an agent (it could bind the volume on a WaitForFirstConsumer class)
		c.update(st, func() { st.route, st.prev, st.drain, st.release = nil, nil, nil, nil })
		c.setAccess(st, AccessUnbound)
		return c.deleteAgent(ctx, info.Namespace, info.UID)
	}
	if !info.Policy.Read { // unreadable: no route, no agent, nothing to look at (the gateway refuses requests before asking)
		c.revoke(st)
		c.setAccess(st, AccessDormant)
		return c.deleteAgent(ctx, info.Namespace, info.UID)
	}
	if info.Block || info.PVName == "" { // nothing to serve (yet)
		if route != nil {
			c.revoke(st)
		}
		a := AccessDormant
		if info.Block {
			a = AccessUnavailable
		}
		c.setAccess(st, a)
		return nil
	}

	pl, err := c.cs.CoreV1().Pods(info.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	byUID := make(map[string]*corev1.Pod, len(pl.Items))
	// wl: every workload pod using the claim. holders: those that hold or are about to hold the volume, which
	// are the live ones (Pending, ContainerCreating, Running) and the terminating ones (kubelet is unmounting).
	var wl, holders, live []*corev1.Pod
	for i := range pl.Items {
		p := &pl.Items[i]
		byUID[string(p.UID)] = p
		if src, ok := sourceOf(p, pvc); ok && src == SourceWorkload {
			wl = append(wl, p)
			if p.DeletionTimestamp != nil || !finished(p) {
				holders = append(holders, p)
			}
			if p.DeletionTimestamp == nil && !finished(p) {
				live = append(live, p)
			}
		}
	}
	ok, dying := c.mountsOf(info, byUID, pvc)
	if info.HostPath && !hasMode(info, corev1.ReadWriteOncePod) {
		// A hostPath volume is bind-mounted by the container runtime, not mounted by the kubelet: no mount report will
		// ever name it and there is no attach conflict, so a workload pod neither blocks nor evicts the temporary agent.
		// The agent is pinned next to the workload instead (see place). RWOP keeps its single-pod rule.
		holders = nil
	}

	// RWOP: a single pod may use the volume. A workload pod owns it; we neither mount it ourselves nor reuse its mount.
	if hasMode(info, corev1.ReadWriteOncePod) && len(live) > 0 {
		c.update(st, func() {
			st.route, st.prev, st.drain = nil, nil, nil
			st.reason = "RWOP volume is held by a workload pod"
		})
		c.setAccess(st, AccessUnavailable)
		return c.deleteAgent(ctx, info.Namespace, info.UID) // no drain: the scheduler would reject the workload pod
	}

	// A workload pod that is terminating or gone must not keep its mount held by the node agent: revoke now, ask the
	// node agent to let go, and do not wait for a replacement route.
	if route != nil && route.Source == SourceWorkload && slices.ContainsFunc(dying, func(k candidate) bool {
		return k.node == route.Node && k.m.MountPath == route.MountPath
	}) {
		old := *route
		c.update(st, func() { st.release, st.route, st.prev = &old, nil, nil })
		route = nil
	}
	relErr := c.flushRelease(ctx, st)

	if hasMode(info, corev1.ReadWriteOncePod) {
		ok = nil // never reuse an RWOP mount
	}
	cand := choose(ok, route)
	if cand != nil { // a workload mount exists: Node Agent serves
		nr := cand.route(info)
		if route != nil && route.Source == SourceWorkload && route.Node == nr.Node && route.Addr == nr.Addr {
			nr.Gen = route.Gen // same endpoint: refresh mount details only, no generation change
			c.update(st, func() { st.route = &nr })
		} else if err := c.publish(ctx, st, nr); err != nil {
			return err
		}
		if err := c.finishDrain(ctx, st, info, now); err != nil {
			return err
		}
		return relErr
	}

	if route != nil && route.Source == SourceWorkload {
		if rem := c.cfg.Debounce - now.Sub(touched); rem > 0 { // flapping mount: hold the route
			c.later(info.UID, rem)
			c.setAccess(st, AccessNodeServing)
			return relErr
		}
		c.revoke(st)
		route = nil
	}
	if err := c.convergeAgent(ctx, st, pvc, info, route, held, last, now, wl, holders); err != nil {
		return err
	}
	return relErr
}

func (c *Coordinator) flushRelease(ctx context.Context, st *pvcState) error {
	old := st.release
	if old == nil {
		return nil
	}
	if c.hooks.ReleaseVolume != nil {
		hctx, cancel := context.WithTimeout(ctx, c.cfg.FenceTimeout)
		err := c.hooks.ReleaseVolume(hctx, *old, old.PVCUID)
		cancel()
		if err != nil {
			if !(transportFailure(err) && c.agentGone(ctx, *old)) {
				return fmt.Errorf("release volume on %s: %w", old.Addr, err)
			}
			// A node agent that is gone holds no file descriptors and serves nothing: nothing is left to release.
			c.cfg.Logf("coordinator: release of %s on %s failed (%v) but that agent is gone; dropping the obligation", old.PVCUID, old.Addr, err)
		}
	}
	c.update(st, func() { st.release = nil })
	return nil
}

// finishDrain runs after the Node Agent route is published. A temporary agent that served before is kept
// until the old generation's leases (one per in-flight chunk) are gone, or DrainTimeout has passed.
func (c *Coordinator) finishDrain(ctx context.Context, st *pvcState, info PVCInfo, now time.Time) error {
	if d := st.drain; d != nil {
		if elapsed := now.Sub(d.since); c.leaseCount(info.UID, d.gen) > 0 && elapsed < c.cfg.DrainTimeout {
			c.setAccess(st, AccessSwitching)
			c.later(info.UID, c.cfg.DrainTimeout-elapsed)
			return nil
		}
		c.update(st, func() { st.drain = nil })
	}
	c.setAccess(st, AccessNodeServing)
	return c.deleteAgent(ctx, info.Namespace, info.UID) // no-op unless a temporary agent is left over
}

// adoptable: a temporary agent pod worth adopting after a restart. That it is ours is checked by the caller (isOurAgent); a pod
// that is terminating or finished is not serving anything and takes the normal paths.
func adoptable(p *corev1.Pod) bool {
	return p.DeletionTimestamp == nil && p.Status.Phase != corev1.PodFailed && p.Status.Phase != corev1.PodSucceeded
}

func (c *Coordinator) convergeAgent(ctx context.Context, st *pvcState, pvc *corev1.PersistentVolumeClaim, info PVCInfo, route *Route, held bool, last, now time.Time, wl, holders []*corev1.Pod) error {
	if gone, err := c.removeLegacyAgent(ctx, info.Namespace, info.UID); err != nil {
		return err
	} else if gone && route != nil && route.Source == SourceTemporaryAgent {
		c.revoke(st) // the old pod served this route; the new one publishes its own
		route = nil
	}
	pod, err := c.cs.CoreV1().Pods(info.Namespace).Get(ctx, agentName(info.UID), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		pod, err = nil, nil
	}
	if err != nil {
		return err
	}
	if pod != nil && !info.Policy.Mount { // allow-mount=false while our agent serves: revoke and delete now, no drain (same as a yield)
		c.update(st, func() { st.drain = nil; st.reason = "allow-mount=false" })
		c.revoke(st)
		c.setAccess(st, AccessDormant)
		return c.deleteAgent(ctx, info.Namespace, info.UID)
	}
	max := c.cfg.MaxCreateRetries
	if pod != nil && !isOurAgent(pod, pvc) { // the deterministic name is taken by something else
		c.update(st, func() { st.failures = max })
		c.setAccess(st, AccessUnavailable)
		return nil
	}
	// Restart adoption: this pod is ours (checked above), is not dead and not terminating, and this process has never seen it
	// (no idle clock, no demand). The previous process created it and it may be serving right now. Adopt it - instead of
	// judging it idle since time zero - so its route and generation stay as they are (and, with an IdleTTL, it lives one IdleTTL from now).
	if pod != nil && adoptable(pod) && st.lastActivity.IsZero() && st.demand == 0 {
		c.update(st, func() {
			st.lastActivity = now
			st.failures = 0
		})
		last = now
		c.cfg.Logf("coordinator: adopted the agent pod of %s (%s, phase %s) left by a previous process", info.UID, pod.Name, pod.Status.Phase)
	}

	const holderReason = "a workload pod is using or about to use the volume"
	if len(holders) > 0 {
		// The workload owns the volume. A temporary agent leaves at once, without draining: its in-flight chunk is
		// retried by the gateway, and on RWO the volume cannot attach to the workload's node while we hold it.
		c.update(st, func() { st.drain = nil; st.reason = holderReason })
		c.revoke(st)
		if st.failures < max {
			c.setAccess(st, AccessWaiting)
		}
		if pod == nil {
			return nil
		}
		return c.deleteAgent(ctx, info.Namespace, info.UID)
	}
	// IdleTTL 0 (the default): a temporary agent stays until the PVC is deleted, a node agent takes over, a workload pod
	// needs the volume, or the policy forbids it. With an IdleTTL it is also reclaimed after that much idleness.
	keep := c.cfg.IdleTTL <= 0 || held || now.Sub(last) < c.cfg.IdleTTL || c.anyLeases(info.UID) // open requests keep the agent
	if pod != nil && !held && keep && c.cfg.IdleTTL > 0 {
		c.later(info.UID, last.Add(c.cfg.IdleTTL).Sub(now))
	}
	fail := func() error { // the current pod attempt failed
		c.update(st, func() { st.failures++ })
		c.revoke(st)
		return c.deleteAgent(ctx, info.Namespace, info.UID)
	}

	switch {
	case pod == nil:
		if route != nil {
			c.revoke(st)
		}
		switch {
		case st.failures >= max:
			c.setAccess(st, AccessUnavailable)
		case !held:
			c.setAccess(st, AccessDormant)
		case !info.Policy.Mount: // allow-mount=false: never create one, whatever the demand
			c.setAccess(st, AccessDormant)
		default:
			return c.createAgent(ctx, st, pvc, info, wl)
		}
	case pod.DeletionTimestamp != nil && route == nil:
		// Nobody serves it and nothing points at it (a fresh process, or a pod deleted while we were down): do not wait for it.
		c.setAccess(st, AccessDormant)
		return c.deleteAgent(ctx, info.Namespace, info.UID)
	case pod.DeletionTimestamp != nil:
		c.revoke(st)
		c.setAccess(st, AccessDraining) // pod events re-queue us when it is gone
	case pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded:
		return fail()
	case !keep:
		c.revoke(st)
		c.setAccess(st, AccessDormant)
		return c.deleteAgent(ctx, info.Namespace, info.UID)
	case podReady(pod):
		c.update(st, func() { st.failures = 0 })
		nr := Route{PVCUID: info.UID, PVUID: info.PVUID, Namespace: info.Namespace, Name: info.Name, Node: pod.Spec.NodeName,
			Addr: fmt.Sprintf("%s:%d", pod.Status.PodIP, c.cfg.AgentPort), Source: SourceTemporaryAgent, ReadOnly: info.ReadOnly}
		if route == nil || route.Source != SourceTemporaryAgent || route.Addr != nr.Addr {
			if err := c.publish(ctx, st, nr); err != nil {
				return err
			}
		}
		c.update(st, func() { st.drain = nil }) // the agent serves again: nothing left to drain
		c.setAccess(st, AccessAgentServing)
	default: // starting
		start := st.podStart
		if start.IsZero() {
			start = pod.CreationTimestamp.Time
			if start.IsZero() {
				start = now
			}
			c.update(st, func() { st.podStart = start })
		}
		if now.Sub(start) >= c.cfg.StartupTimeout {
			return fail()
		}
		if route != nil {
			c.revoke(st)
		}
		c.setAccess(st, AccessAgentStarting)
		c.later(info.UID, start.Add(c.cfg.StartupTimeout).Sub(now))
	}
	return nil
}

// publish installs nr with the next generation. If there is an old route (published, or a revoked workload
// route), its agent is fenced first, with FenceTimeout. If the fence fails, nothing changes and the caller retries with backoff,
// except when the failure is a transport failure (timeout, connection error) AND the old agent is provably gone (agentGone):
// an agent that does not exist cannot accept old-generation requests, so the switch goes ahead and is logged. A live old
// agent that merely does not answer keeps the old route: a new route is never published while it may still accept writes.
// A temporary agent replaced by a Node Agent route starts draining.
func (c *Coordinator) publish(ctx context.Context, st *pvcState, nr Route) error {
	old := st.route
	if old == nil {
		old = st.prev
	}
	high := st.gen
	if c.hooks.Generation != nil {
		routes := []Route{nr}
		if old != nil && old.Addr != nr.Addr {
			routes = append(routes, *old)
		}
		for i, rt := range routes {
			hctx, cancel := context.WithTimeout(ctx, c.cfg.FenceTimeout)
			gen, err := c.hooks.Generation(hctx, rt)
			cancel()
			if err != nil {
				if i > 0 && transportFailure(err) && c.agentGone(ctx, rt) {
					continue
				}
				return fmt.Errorf("read generation %s: %w", rt.Addr, err)
			}
			high = max(high, gen)
		}
	}
	if high == ^uint64(0) {
		return fmt.Errorf("route generation exhausted")
	}
	nr.Gen = high + 1
	if c.hooks.Generation != nil {
		if c.hooks.Fence == nil {
			return fmt.Errorf("generation recovery requires a fence hook")
		}
		hctx, cancel := context.WithTimeout(ctx, c.cfg.FenceTimeout)
		err := c.hooks.Fence(hctx, nr, nr.Gen)
		cancel()
		if err != nil {
			return fmt.Errorf("fence target %s gen %d: %w", nr.Addr, nr.Gen, err)
		}
	}
	var drain *drainState
	if old != nil {
		prevAccess := st.info.Access
		c.setAccess(st, AccessSwitching)
		if c.hooks.Fence != nil {
			hctx, cancel := context.WithTimeout(ctx, c.cfg.FenceTimeout)
			err := c.hooks.Fence(hctx, *old, nr.Gen)
			cancel()
			if err != nil {
				if !(transportFailure(err) && c.agentGone(ctx, *old)) {
					c.setAccess(st, prevAccess)
					return fmt.Errorf("fence %s gen %d: %w", old.Addr, nr.Gen, err)
				}
				c.cfg.Logf("coordinator: fence of %s gen %d failed (%v) but that agent is gone; switching anyway", old.Addr, nr.Gen, err)
			}
		}
		if old.Source == SourceTemporaryAgent && nr.Source == SourceWorkload {
			drain = &drainState{gen: old.Gen, since: c.now()}
		}
	}
	c.update(st, func() {
		st.gen, st.route, st.prev = nr.Gen, &nr, nil
		if drain != nil {
			st.drain = drain
		}
	})
	return nil
}

type candidate struct {
	node, addr string
	m          NodeMount
}

func (k candidate) route(info PVCInfo) Route {
	return Route{PVCUID: info.UID, PVUID: info.PVUID, Namespace: info.Namespace, Name: info.Name, Node: k.node, Addr: k.addr,
		MountPath: k.m.MountPath, MountID: k.m.MountID, Source: SourceWorkload, ReadOnly: info.ReadOnly || k.m.ReadOnly}
}

// mountsOf resolves the reported mounts of the PVC's volume. ok: mounts of live workload pods. dying: mounts whose
// pod is terminating or no longer exists. Temporary-agent and unknown-label mounts are in neither list.
func (c *Coordinator) mountsOf(info PVCInfo, byUID map[string]*corev1.Pod, pvc *corev1.PersistentVolumeClaim) (ok, dying []candidate) {
	var all []candidate
	c.mu.Lock()
	for node, s := range c.mounts {
		for _, m := range s.mounts {
			if m.VolumeName == info.PVName {
				all = append(all, candidate{node, s.addr, m})
			}
		}
	}
	c.mu.Unlock()
	sort.Slice(all, func(i, j int) bool {
		if all[i].node != all[j].node {
			return all[i].node < all[j].node
		}
		return all[i].m.MountID < all[j].m.MountID
	})
	for _, k := range all {
		p := byUID[k.m.PodUID]
		switch {
		case p == nil:
			dying = append(dying, k)
		case p.DeletionTimestamp != nil || finished(p): // kubelet is about to unmount, or already did
			if src, found := sourceOf(p, pvc); found && src == SourceWorkload {
				dying = append(dying, k)
			}
		default:
			if src, found := sourceOf(p, pvc); found && src == SourceWorkload {
				ok = append(ok, k)
			}
		}
	}
	return ok, dying
}

// choose prefers the node that already serves, then the lowest node name.
func choose(ok []candidate, cur *Route) *candidate {
	for i := range ok {
		if cur != nil && cur.Source == SourceWorkload && ok[i].node == cur.Node && ok[i].addr == cur.Addr {
			return &ok[i]
		}
	}
	if len(ok) > 0 {
		return &ok[0]
	}
	return nil
}

// sourceOf classifies a pod that mounts pvc. ok=false: the pod does not mount this claim.
// TemporaryAgent needs the role label AND a controller ownerRef to this very PVC UID; the label alone is Unknown.
func sourceOf(pod *corev1.Pod, pvc *corev1.PersistentVolumeClaim) (MountSource, bool) {
	if pod.Namespace != pvc.Namespace || !slices.ContainsFunc(pod.Spec.Volumes, func(v corev1.Volume) bool {
		return v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ClaimName == pvc.Name
	}) {
		return "", false
	}
	switch {
	case pod.Labels[labelRole] != roleAgent:
		return SourceWorkload, true
	case ownedBy(pod.OwnerReferences, pvc):
		return SourceTemporaryAgent, true
	}
	return SourceUnknown, true
}

func ownedBy(refs []metav1.OwnerReference, pvc *corev1.PersistentVolumeClaim) bool {
	return slices.ContainsFunc(refs, func(o metav1.OwnerReference) bool {
		return o.Kind == "PersistentVolumeClaim" && o.UID == pvc.UID && o.Controller != nil && *o.Controller
	})
}

func isOurAgent(pod *corev1.Pod, pvc *corev1.PersistentVolumeClaim) bool {
	return pod.Labels[labelRole] == roleAgent && pod.Labels[labelUID] == string(pvc.UID) && ownedBy(pod.OwnerReferences, pvc)
}

func podReady(p *corev1.Pod) bool {
	if p.Status.Phase != corev1.PodRunning || p.Status.PodIP == "" {
		return false
	}
	return slices.ContainsFunc(p.Status.Conditions, func(c corev1.PodCondition) bool {
		return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
	})
}

// ResolvedMount is a workload mount on a node that the node agent may serve.
type ResolvedMount struct {
	PVCUID    string
	MountPath string
	ReadOnly  bool
}

// ResolvedMounts resolves the node's last reported snapshot synchronously and returns only mounts of
// workload pods (Source=Workload) of live PVCs. Temporary-agent, unknown-label and unresolvable mounts
// are left out. ponytail: one pod list per namespace per call; upgrade: read from the pod informer.
func (c *Coordinator) ResolvedMounts(node string) []ResolvedMount {
	type item struct {
		m    NodeMount
		info PVCInfo
	}
	var items []item
	c.mu.Lock()
	for _, m := range c.mounts[node].mounts {
		if st := c.states[c.byPV[m.VolumeName]]; st != nil && !st.deleting && !st.gone && !hasMode(st.info, corev1.ReadWriteOncePod) {
			items = append(items, item{m, st.info})
		}
	}
	c.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pods := map[string]map[string]*corev1.Pod{} // namespace -> pod UID -> pod
	out := []ResolvedMount{}
	for _, it := range items {
		byUID, ok := pods[it.info.Namespace]
		if !ok {
			byUID = map[string]*corev1.Pod{}
			if l, err := c.cs.CoreV1().Pods(it.info.Namespace).List(ctx, metav1.ListOptions{}); err == nil {
				for i := range l.Items {
					byUID[string(l.Items[i].UID)] = &l.Items[i]
				}
			}
			pods[it.info.Namespace] = byUID
		}
		pod := byUID[it.m.PodUID]
		if pod == nil || pod.DeletionTimestamp != nil {
			continue
		}
		stub := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: it.info.Namespace, Name: it.info.Name, UID: types.UID(it.info.UID)}}
		if src, ok := sourceOf(pod, stub); ok && src == SourceWorkload {
			out = append(out, ResolvedMount{PVCUID: it.info.UID, MountPath: it.m.MountPath, ReadOnly: it.info.ReadOnly || it.m.ReadOnly})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].PVCUID != out[j].PVCUID {
			return out[i].PVCUID < out[j].PVCUID
		}
		return out[i].MountPath < out[j].MountPath
	})
	return out
}

// transportFailure: the call never got an answer from an agent (deadline, refused/reset connection, EOF). An answer that says no
// (forbidden, stale) is not one: that agent exists.
func transportFailure(err error) bool {
	var ne net.Error
	return errors.Is(err, context.DeadlineExceeded) || errors.As(err, &ne) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

// agentGone reports whether the agent behind r provably no longer serves. When in doubt it says false.
//   - Temporary agent: its pod does not exist, has finished, no longer has the routed IP (replaced), or is not Running. A
//     Running pod that is terminating still counts as present: it may serve until it exits.
//   - Node agent: it never reported, has not reported for more than 2x the full sync interval, reports another address, or
//     its latest report no longer lists the mount.
func (c *Coordinator) agentGone(ctx context.Context, r Route) bool {
	if r.Source == SourceTemporaryAgent {
		pod, err := c.cs.CoreV1().Pods(r.Namespace).Get(ctx, agentName(r.PVCUID), metav1.GetOptions{})
		switch {
		case apierrors.IsNotFound(err):
			return true
		case err != nil:
			return false
		}
		host, _, _ := net.SplitHostPort(r.Addr)
		return pod.Status.Phase != corev1.PodRunning || (host != "" && pod.Status.PodIP != host)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	s, ok := c.mounts[r.Node]
	if !ok || c.now().Sub(s.at) > 2*c.cfg.NodeSyncInterval || s.addr != r.Addr {
		return true
	}
	return !slices.ContainsFunc(s.mounts, func(m NodeMount) bool { return m.MountPath == r.MountPath })
}

// ---------- tombstones ----------

func (c *Coordinator) prunable(st *pvcState) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return st.gone && !st.goneAt.IsZero() && !c.now().Before(st.goneAt.Add(c.cfg.TombstoneTTL))
}

// prune forgets a tombstone entirely. The caller holds the UID lock.
func (c *Coordinator) prune(st *pvcState) {
	c.mu.Lock()
	defer c.mu.Unlock()
	uid := st.info.UID
	delete(c.states, uid)
	if k, ok := c.keys[uid]; ok {
		if c.byName[k[0]+"/"+k[1]] == uid { // the name may belong to a re-created PVC by now
			delete(c.byName, k[0]+"/"+k[1])
		}
		delete(c.keys, uid)
	}
	if c.byPV[st.info.PVName] == uid {
		delete(c.byPV, st.info.PVName)
	}
	for k := range c.leases {
		if k.uid == uid {
			delete(c.leases, k)
		}
	}
}

// PruneTombstones forgets every deleted PVC older than TombstoneTTL and returns how many it dropped. Run calls it periodically.
func (c *Coordinator) PruneTombstones() (n int) {
	c.mu.Lock()
	var uids []string
	for uid, st := range c.states {
		if st.gone {
			uids = append(uids, uid)
		}
	}
	c.mu.Unlock()
	for _, uid := range uids {
		unlock := c.lockUID(uid)
		if st := c.lookup(uid); st != nil && c.prunable(st) {
			c.prune(st)
			n++
		}
		unlock()
	}
	return n
}
