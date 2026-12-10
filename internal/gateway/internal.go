package gateway

import (
	"encoding/json"
	"io"
	"net/http"

	"pvc-gateway/internal/agent"
	"pvc-gateway/internal/auth"
	"pvc-gateway/internal/coordinator"
)

// nodeMounts is POST /internal/v1/nodes/{node}/mounts: a node agent reports its kubelet volume mounts and learns which
// volumes the gateway resolved to workload mounts. Authenticated with an agent token (Perm=report, UID=node:<node>).
func (s *Server) nodeMounts(w http.ResponseWriter, r *http.Request) {
	node := r.PathValue("node")
	var c auth.AgentClaims
	if err := (auth.Signer{Secret: s.cfg.AgentSecret, Now: s.cfg.Now}).Verify(bearer(r), &c); err != nil {
		writeErr(w, errUnauthorized)
		return
	}
	if c.Perm != auth.PermReport || c.UID != "node:"+node {
		writeErr(w, errForbidden)
		return
	}
	var rep agent.MountReport
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&rep); err != nil || rep.Addr == "" {
		writeErr(w, badReq("body must be {addr, mounts}"))
		return
	}
	ms := make([]coordinator.NodeMount, 0, len(rep.Mounts))
	for _, m := range rep.Mounts {
		ms = append(ms, coordinator.NodeMount{PodUID: m.PodUID, VolumeName: m.VolumeName, MountID: m.MountID, MountPath: m.MountPath, ReadOnly: m.ReadOnly})
	}
	s.cfg.Nodes.ReportMounts(node, rep.Addr, ms)
	reply := agent.MountReply{Volumes: []agent.ServedVolume{}}
	for _, m := range s.cfg.Nodes.ResolvedMounts(node) {
		reply.Volumes = append(reply.Volumes, agent.ServedVolume{UID: m.PVCUID, MountPath: m.MountPath, ReadOnly: m.ReadOnly})
	}
	writeJSON(w, reply)
}
