package agent

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
)

// LocalPVC is one demo volume of local mode. Path is used only by the agent.
type LocalPVC struct {
	UID         string   `json:"uid"`
	PVUID       string   `json:"pvUid"`
	Namespace   string   `json:"namespace"`
	Name        string   `json:"name"`
	Capacity    int64    `json:"capacity"`
	AccessModes []string `json:"accessModes"`
	ReadOnly    bool     `json:"readOnly"`
	Path        string   `json:"path"`
	// Consumers is an optional, hand-written list of tasks using this PVC, in the shape of GET /{uid}/consumers (demo data for
	// local mode; the gateway reads it, the agent ignores it).
	Consumers json.RawMessage `json:"consumers,omitempty"`
	// Labels are the PVC's labels (a local-mode stand-in for the Kubernetes object), e.g. pvc-gateway.io/allow-write=false.
	Labels map[string]string `json:"labels,omitempty"`
}

// LocalConfig is shared by the local-mode gateway and agent (PVCGW_LOCAL_CONFIG).
type LocalConfig struct {
	Agent string     `json:"agent"` // base URL of the agent, e.g. http://127.0.0.1:8090
	PVCs  []LocalPVC `json:"pvcs"`
}

func LoadLocalConfig(file string) (LocalConfig, error) {
	var c LocalConfig
	b, err := os.ReadFile(file)
	if err != nil {
		return c, err
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return c, fmt.Errorf("%s: %w", file, err)
	}
	if u, err := url.Parse(c.Agent); err != nil || u.Host == "" {
		return c, fmt.Errorf("%s: agent must be a URL with a host", file)
	}
	seen := map[string]bool{}
	for i := range c.PVCs {
		p := &c.PVCs[i]
		if p.UID == "" || p.Name == "" || p.Namespace == "" || p.Path == "" || seen[p.UID] {
			return c, fmt.Errorf("%s: pvcs[%d]: uid, namespace, name, path are required and uid must be unique", file, i)
		}
		seen[p.UID] = true
		if p.PVUID == "" {
			p.PVUID = "pv-" + p.UID
		}
	}
	return c, nil
}
