package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"

	"pvc-gateway/internal/agent"
	"pvc-gateway/internal/coordinator"
)

// Router is what the gateway needs from the Mount Coordinator. *coordinator.Coordinator implements it.
type Router interface {
	PVCs() []coordinator.PVCInfo
	PVC(uid string) (coordinator.PVCInfo, bool)
	Resolve(ctx context.Context, uid string, d coordinator.Demand) (coordinator.Route, error)
	Release(uid string)
	TokenSecretFor(r coordinator.Route) []byte
	Acquire(r coordinator.Route) *coordinator.Lease
	// Consumers lists the workloads that use the PVC (docs/api.md).
	Consumers(ctx context.Context, uid string) ([]coordinator.Task, error)
}

// NodeReporter is the part of the Coordinator behind the internal mounts endpoint (cluster mode only).
type NodeReporter interface {
	ReportMounts(node, agentAddr string, mounts []coordinator.NodeMount)
	ResolvedMounts(node string) []coordinator.ResolvedMount
}

var _ Router = (*coordinator.Coordinator)(nil)
var _ NodeReporter = (*coordinator.Coordinator)(nil)

// StaticRouter serves local mode: a fixed PVC list behind one agent, always NodeServing, generation 1.
type StaticRouter struct {
	consumers map[string][]coordinator.Task // demo data from local.json
	pvcs      []coordinator.PVCInfo
	addr      string
	secret    []byte
}

func NewStaticRouter(cfg agent.LocalConfig, secret []byte) (*StaticRouter, error) {
	u, err := url.Parse(cfg.Agent)
	if err != nil {
		return nil, err
	}
	s := &StaticRouter{addr: u.Host, secret: secret, consumers: map[string][]coordinator.Task{}}
	for _, p := range cfg.PVCs {
		if len(p.Consumers) > 0 {
			var ts []coordinator.Task
			if err := json.Unmarshal(p.Consumers, &ts); err != nil {
				return nil, fmt.Errorf("local config: consumers of %s: %w", p.UID, err)
			}
			s.consumers[p.UID] = ts
		}
		s.pvcs = append(s.pvcs, coordinator.PVCInfo{UID: p.UID, PVUID: p.PVUID, PVName: "pv-" + p.UID, Namespace: p.Namespace, Name: p.Name,
			Capacity: p.Capacity, AccessModes: p.AccessModes, ReadOnly: p.ReadOnly, Access: coordinator.AccessNodeServing, Policy: coordinator.ParsePolicy(p.Labels)})
	}
	return s, nil
}

func (s *StaticRouter) PVCs() []coordinator.PVCInfo {
	return append([]coordinator.PVCInfo(nil), s.pvcs...)
}

func (s *StaticRouter) PVC(uid string) (coordinator.PVCInfo, bool) {
	for _, p := range s.pvcs {
		if p.UID == uid {
			return p, true
		}
	}
	return coordinator.PVCInfo{}, false
}

func (s *StaticRouter) Resolve(_ context.Context, uid string, d coordinator.Demand) (coordinator.Route, error) {
	p, ok := s.PVC(uid)
	if !ok {
		return coordinator.Route{}, coordinator.ErrNotFound
	}
	if !p.Policy.Read { // local mode has no coordinator: the same policy rules apply here
		return coordinator.Route{}, coordinator.ErrPolicyReadDenied
	}
	if d != coordinator.DemandBrowse && !p.Policy.Mount {
		return coordinator.Route{}, coordinator.ErrPolicyMountDenied
	}
	return coordinator.Route{PVCUID: p.UID, PVUID: p.PVUID, Namespace: p.Namespace, Name: p.Name, Node: "local", Addr: s.addr, Gen: 1,
		Source: coordinator.SourceWorkload, ReadOnly: p.ReadOnly}, nil
}

func (s *StaticRouter) Release(string)                               {}
func (s *StaticRouter) TokenSecretFor(coordinator.Route) []byte      { return s.secret }
func (s *StaticRouter) Acquire(coordinator.Route) *coordinator.Lease { return nil }

// Consumers returns the hand-written tasks of local.json (empty when the PVC has none), as a copy.
func (s *StaticRouter) Consumers(_ context.Context, uid string) ([]coordinator.Task, error) {
	if _, ok := s.PVC(uid); !ok {
		return nil, coordinator.ErrNotFound
	}
	out := make([]coordinator.Task, 0, len(s.consumers[uid]))
	for _, t := range s.consumers[uid] {
		t.Pods = slices.Clone(t.Pods)
		for i := range t.Pods {
			t.Pods[i].Mounts = slices.Clone(t.Pods[i].Mounts)
		}
		out = append(out, t)
	}
	return out, nil
}
