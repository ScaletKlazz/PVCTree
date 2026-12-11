// Package coordinator decides, per PVC, which Agent serves it: the Node Agent that already sees a
// workload's mount, a temporary per-PVC Agent pod, or none. It owns RouteGeneration.
package coordinator

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Demand says why a caller wants a route.
type Demand int

const (
	DemandBrowse Demand = iota // index/metadata browsing: uses an existing route, never creates a pod
	DemandLive                 // live read/write
	DemandScan                 // directory scan
)

type MountSource string

const (
	SourceWorkload       MountSource = "Workload"
	SourceTemporaryAgent MountSource = "TemporaryAgent"
	SourceUnknown        MountSource = "Unknown"
)

// AccessState values equal the accessView keys in web/src/status.js.
type AccessState string

const (
	AccessDormant       AccessState = "Dormant"
	AccessWaiting       AccessState = "Waiting"
	AccessNodeServing   AccessState = "NodeServing"
	AccessAgentStarting AccessState = "AgentStarting"
	AccessAgentServing  AccessState = "AgentServing"
	AccessSwitching     AccessState = "Switching"
	AccessDraining      AccessState = "Draining"
	AccessUnavailable   AccessState = "Unavailable"
	AccessDeleting      AccessState = "Deleting"
	AccessUnbound       AccessState = "Unbound" // the PVC is not bound to a volume yet: nothing can be mounted or read
)

type PVCInfo struct {
	UID         string      `json:"uid"`
	PVUID       string      `json:"pvUid"`
	PVName      string      `json:"pvName"`
	Namespace   string      `json:"namespace"`
	Name        string      `json:"name"`
	Capacity    int64       `json:"capacity"` // bytes
	AccessModes []string    `json:"accessModes"`
	ReadOnly    bool        `json:"readOnly"` // ReadOnlyMany only
	Block       bool        `json:"block"`
	Policy      Policy      `json:"policy"`   // from the pvc-gateway.io/allow-* labels; use DefaultPolicy() for "everything allowed"
	Unbound     bool        `json:"unbound"`  // status.phase != Bound or no spec.volumeName: listed, but nothing can be served
	HostPath    bool        `json:"hostPath"` // the PV is a hostPath volume (e.g. local-path): no kubelet mount, see design 1.2
	Access      AccessState `json:"access"`
}

type Route struct {
	PVCUID, PVUID, Namespace, Name string
	Node                           string
	Addr                           string // agent host:port
	MountPath                      string // as reported by the node agent; empty for a temporary agent
	MountID                        uint64
	Gen                            uint64
	Source                         MountSource
	ReadOnly                       bool
}

// NodeMount is one kubelet volume mount reported by a node agent.
type NodeMount struct {
	PodUID     string
	VolumeName string // PV name taken from the kubelet path
	MountID    uint64
	MountPath  string
	ReadOnly   bool
}

type Config struct {
	ClusterID  string
	AgentImage string
	AgentPort  int // default 8090
	// Namespace is the gateway's own namespace (PVCGW_NAMESPACE). ImagePullSecrets name dockerconfigjson Secrets in it that
	// temporary agents need to pull AgentImage. A pod can only reference pull secrets of its own namespace, so for a PVC in
	// another namespace each one is copied there (owned by the PVC, deleted with the agent). Empty Namespace: referenced as is.
	Namespace        string
	ImagePullSecrets []string
	// WatchNamespaces limits the informers, Reconcile and Resolve to these namespaces; empty = all.
	WatchNamespaces []string
	// FenceTimeout bounds every Fence and ReleaseVolume call; default 10s. NodeSyncInterval is the node agents' full sync
	// interval (default 30s): a node agent that has not reported for 2x that is considered gone. TombstoneTTL is how long
	// a deleted PVC is remembered; default 24h.
	FenceTimeout     time.Duration
	NodeSyncInterval time.Duration
	TombstoneTTL     time.Duration
	Logf             func(format string, args ...any) // default log.Printf
	// TokenSecret is the gateway's master agent-token secret. It never leaves the gateway: temporary
	// agents receive DeriveAgentSecret(TokenSecret, pvcUID), which only verifies tokens for that PVC.
	TokenSecret      []byte
	IdleTTL          time.Duration // 0 (default): temporary agents are never reclaimed for idleness
	StartupTimeout   time.Duration // default 60s
	Debounce         time.Duration // a lost workload mount must stay lost this long before the route changes; default 3s
	MaxActive        int           // temporary pods in any phase, all namespaces; <=0 unlimited
	MaxPerNamespace  int           // <=0 unlimited
	MaxCreateRetries int           // failed pod attempts before Unavailable; default 3
	DrainTimeout     time.Duration // an old temporary agent is deleted at the latest this long after a switch; default 30s
	Now              func() time.Time
}

type Hooks struct {
	OnRegistered func(PVCInfo)
	OnDeleted    func(PVCInfo)
	// Fence tells the old agent to reject generations below newGen. It runs before the new route is
	// published; an error keeps the old route and the reconcile is retried.
	Fence func(ctx context.Context, old Route, newGen uint64) error
	// Generation reads an authenticated agent high-water mark before publication.
	// With this hook, both endpoints are fenced before the new route is exposed.
	Generation func(ctx context.Context, route Route) (uint64, error)
	// OnPolicyRevoked fires when allow-read turns false (again after it was true in between, and at first sight if it starts false):
	// the gateway evicts the PVC's index. It is NOT a deletion: the UID stays registered and the index can be rebuilt when the
	// label goes back to true.
	OnPolicyRevoked func(PVCInfo)
	// ReleaseVolume tells the node agent behind old that the workload pod holding the mount is terminating:
	// cancel in-flight requests, kill the volume's worker, stop serving it. Called once per revoked route; an
	// error is retried with the reconcile.
	ReleaseVolume func(ctx context.Context, old Route, uid string) error
}

var (
	ErrNotFound          = errors.New("coordinator: pvc not found")
	ErrDeleting          = errors.New("coordinator: pvc is being deleted")
	ErrWaiting           = errors.New("coordinator: agent not ready, retry")
	ErrQuota             = fmt.Errorf("%w: temporary agent quota full", ErrWaiting) // errors.Is(ErrQuota, ErrWaiting) holds
	ErrUnavailable       = errors.New("coordinator: temporary agent unavailable")
	ErrBlockVolume       = errors.New("coordinator: block volumes are not supported")
	ErrNoRoute           = errors.New("coordinator: no route")
	ErrPolicyReadDenied  = errors.New("coordinator: reading is denied by the PVC policy label")
	ErrPolicyWriteDenied = errors.New("coordinator: writing is denied by the PVC policy label")
	ErrPolicyMountDenied = errors.New("coordinator: mounting by components is denied by the PVC policy label")
	ErrNotBound          = errors.New("coordinator: pvc is not bound to a volume")
)

const (
	labelApp  = "app"
	labelRole = "pvc-gateway/role"
	labelUID  = "pvc-gateway/pvc-uid"
	appAgent  = "pvc-gateway-volume-agent"
	roleAgent = "volume-agent"
)

// Task is a workload (the controller of one or more pods) that uses a PVC. Shape: docs/api.md "使用中的任务".
type Task struct {
	Kind       string    `json:"kind"`
	APIVersion string    `json:"apiVersion"`
	Name       string    `json:"name"`
	Pods       []TaskPod `json:"pods"`
}

// TaskPod is one pod of a Task.
type TaskPod struct {
	Name        string     `json:"name"`
	Node        string     `json:"node"`
	Phase       string     `json:"phase"`
	Ready       bool       `json:"ready"`
	Terminating bool       `json:"terminating"`
	StartedAt   time.Time  `json:"startedAt,omitzero"`
	Mounts      []PodMount `json:"mounts"`
	Mounted     bool       `json:"mounted"` // the node agent reported this pod's mount of the volume (never true for hostPath volumes)
}

// PodMount is one volumeMount of a regular container that refers to the PVC.
type PodMount struct {
	Container string `json:"container"`
	MountPath string `json:"mountPath"`
	SubPath   string `json:"subPath"`
	ReadOnly  bool   `json:"readOnly"`
}
