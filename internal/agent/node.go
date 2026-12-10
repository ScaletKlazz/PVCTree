package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sync"
	"time"

	"pvc-gateway/internal/auth"
	"pvc-gateway/internal/mountinfo"
)

// Wire types of POST /internal/v1/nodes/{node}/mounts (docs/api.md).
type MountInfo struct {
	PodUID     string `json:"podUid"`
	VolumeName string `json:"volumeName"`
	MountID    uint64 `json:"mountId"`
	MountPath  string `json:"mountPath"`
	ReadOnly   bool   `json:"readOnly"`
}

type MountReport struct {
	Addr   string      `json:"addr"`
	Mounts []MountInfo `json:"mounts"`
}

type ServedVolume struct {
	UID       string `json:"uid"`
	MountPath string `json:"mountPath"`
	ReadOnly  bool   `json:"readOnly"`
}

type MountReply struct {
	Volumes []ServedVolume `json:"volumes"`
}

// NodeSync reports this node's kubelet volume mounts to the gateway and serves only the volumes the
// gateway resolved to workload mounts AND whose mount path is in this node's own latest snapshot.
type NodeSync struct {
	Node, Addr, GatewayURL string
	PodsDir                string // kubelet pods dir as seen inside this container
	MountInfoPath          string // default /proc/self/mountinfo
	Signer                 auth.Signer
	HTTP                   *http.Client

	mu   sync.RWMutex
	vols map[string]Volume
}

func (s *NodeSync) Volume(uid string) (Volume, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	v, ok := s.vols[uid]
	return v, ok
}

func (s *NodeSync) snapshot() ([]MountInfo, error) {
	p := s.MountInfoPath
	if p == "" {
		p = "/proc/self/mountinfo"
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	ms, err := mountinfo.Parse(f)
	if err != nil {
		return nil, err
	}
	out := []MountInfo{}
	for _, m := range ms {
		if pod, _, vol, ok := mountinfo.Classify(m.MountPoint, s.PodsDir); ok {
			out = append(out, MountInfo{PodUID: pod, VolumeName: vol, MountID: m.ID, MountPath: m.MountPoint, ReadOnly: m.ReadOnly()})
		}
	}
	return out, nil
}

// Sync posts a full snapshot and replaces the served set. On any error the last good set stays.
// ponytail: interval polling only, so a new workload mount is noticed after up to one interval;
// upgrade: poll(POLLPRI) on /proc/self/mounts (linux) to sync on change.
// ponytail: a mount that disappears keeps being served until the next successful sync.
func (s *NodeSync) Sync(ctx context.Context) error {
	mounts, err := s.snapshot()
	if err != nil {
		return err
	}
	body, _ := json.Marshal(MountReport{Addr: s.Addr, Mounts: mounts})
	tok, err := s.Signer.Sign(auth.AgentClaims{UID: "node:" + s.Node, Perm: auth.PermReport, Exp: time.Now().Add(time.Minute).Unix()})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", s.GatewayURL+"/internal/v1/nodes/"+url.PathEscape(s.Node)+"/mounts", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	h := s.HTTP
	if h == nil {
		h = http.DefaultClient
	}
	resp, err := h.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
		return fmt.Errorf("gateway answered HTTP %d", resp.StatusCode)
	}
	var reply MountReply
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&reply); err != nil {
		return err
	}
	own := map[string]MountInfo{}
	for _, m := range mounts {
		own[m.MountPath] = m
	}
	vols := map[string]Volume{}
	for _, sv := range reply.Volumes {
		m, ok := own[sv.MountPath]
		if _, dup := vols[sv.UID]; !ok || dup {
			continue
		}
		vols[sv.UID] = Volume{UID: sv.UID, Path: sv.MountPath, ReadOnly: sv.ReadOnly || m.ReadOnly, MountID: m.MountID} // the ID from our own snapshot
	}
	s.mu.Lock()
	s.vols = vols
	s.mu.Unlock()
	return nil
}

// Volumes lists what is served right now.
func (s *NodeSync) Volumes() []Volume {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Volume, 0, len(s.vols))
	for _, v := range s.vols {
		out = append(out, v)
	}
	return out
}

// Drop stops serving uid until a later sync lists it again (called after a release).
func (s *NodeSync) Drop(uid string) {
	s.mu.Lock()
	delete(s.vols, uid)
	s.mu.Unlock()
}

// Run syncs now and then every interval until ctx ends.
func (s *NodeSync) Run(ctx context.Context, interval time.Duration, logf func(string, ...any)) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if err := s.Sync(ctx); err != nil && ctx.Err() == nil {
			logf("mount sync failed: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
