package gateway

import (
	"net/http"

	"pvc-gateway/internal/coordinator"
)

// consumers lists the workloads that use the PVC. It reads Kubernetes state only: no route is resolved, no agent is started, and
// no demand is opened, so looking at who uses a volume never keeps a temporary agent alive.
func (s *Server) consumers(w http.ResponseWriter, r *http.Request, p *pctx) {
	ts, err := s.cfg.Router.Consumers(r.Context(), p.info.UID)
	if err != nil {
		writeErr(w, err)
		return
	}
	// Arrays are never null in the response, and the router's own slices are not modified.
	out := make([]coordinator.Task, len(ts))
	for i, t := range ts {
		t.Pods = append([]coordinator.TaskPod{}, t.Pods...)
		for j := range t.Pods {
			t.Pods[j].Mounts = append([]coordinator.PodMount{}, t.Pods[j].Mounts...)
		}
		out[i] = t
	}
	writeJSON(w, struct {
		Tasks []coordinator.Task `json:"tasks"`
	}{out})
}
