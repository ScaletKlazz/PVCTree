package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"pvc-gateway/internal/auth"
)

const podsDir = "/host/kubelet/pods"

const nodeMountinfo = `22 28 0:21 / /sys rw,nosuid - sysfs sysfs rw
310 28 8:16 / /host/kubelet/pods/pod-a/volumes/kubernetes.io~csi/pv-a/mount rw,relatime shared:1 - ext4 /dev/sdb rw
311 28 8:32 / /host/kubelet/pods/pod-b/volumes/kubernetes.io~csi/pv-b/mount ro,relatime shared:2 - ext4 /dev/sdc ro
312 28 8:48 / /host/kubelet/pods/pod-c/volumes/kubernetes.io~projected/token rw - tmpfs tmpfs rw
`

func TestNodeSyncServesOnlyOwnMounts(t *testing.T) { // T-MR-01 (node side), T-AU-03
	dir := t.TempDir()
	mi := filepath.Join(dir, "mountinfo")
	must(t, os.WriteFile(mi, []byte(nodeMountinfo), 0o644))
	sg := auth.Signer{Secret: []byte("0123456789abcdef")}
	pathA := podsDir + "/pod-a/volumes/kubernetes.io~csi/pv-a/mount"

	var mu sync.Mutex
	var got MountReport
	reply := MountReply{Volumes: []ServedVolume{
		{UID: "uid-a", MountPath: pathA},
		{UID: "uid-evil", MountPath: "/etc"}, // not in the node's own snapshot
	}}
	status := 200
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		var c auth.AgentClaims
		if r.URL.Path != "/internal/v1/nodes/n1/mounts" || r.Method != "POST" ||
			sg.Verify(r.Header.Get("Authorization")[len("Bearer "):], &c) != nil || c.UID != "node:n1" || c.Perm != auth.PermReport {
			http.Error(w, "bad auth", 401)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(reply)
	}))
	defer gw.Close()

	s := &NodeSync{Node: "n1", Addr: "198.51.100.2:8090", GatewayURL: gw.URL, PodsDir: podsDir, MountInfoPath: mi, Signer: sg}
	must(t, s.Sync(context.Background()))
	if got.Addr != "198.51.100.2:8090" || len(got.Mounts) != 2 {
		t.Fatalf("report %+v", got)
	}
	if m := got.Mounts[1]; m.PodUID != "pod-b" || m.VolumeName != "pv-b" || m.MountID != 311 || !m.ReadOnly || m.MountPath != podsDir+"/pod-b/volumes/kubernetes.io~csi/pv-b/mount" {
		t.Fatalf("mount %+v", m)
	}
	v, ok := s.Volume("uid-a")
	if !ok || v.Path != pathA || v.UID != "uid-a" || v.MountID != 310 {
		t.Fatalf("uid-a: %+v %v", v, ok)
	}
	if _, ok := s.Volume("uid-evil"); ok {
		t.Fatal("a volume whose mountPath is not in the node's own snapshot must not be served")
	}

	// the gateway narrows the set; a failed sync keeps the last good set
	mu.Lock()
	reply = MountReply{Volumes: []ServedVolume{{UID: "uid-b", MountPath: podsDir + "/pod-b/volumes/kubernetes.io~csi/pv-b/mount", ReadOnly: true}}}
	mu.Unlock()
	must(t, s.Sync(context.Background()))
	if _, ok := s.Volume("uid-a"); ok {
		t.Fatal("uid-a must be dropped")
	}
	if v, ok := s.Volume("uid-b"); !ok || !v.ReadOnly || v.MountID != 311 {
		t.Fatalf("uid-b: %+v %v", v, ok)
	}
	mu.Lock()
	status = 500
	mu.Unlock()
	if err := s.Sync(context.Background()); err == nil {
		t.Fatal("gateway error must surface")
	}
	if _, ok := s.Volume("uid-b"); !ok {
		t.Fatal("last good set must survive a failed sync")
	}
	s.GatewayURL = "http://127.0.0.1:1"
	s.HTTP = &http.Client{Timeout: time.Second}
	if err := s.Sync(context.Background()); err == nil {
		t.Fatal("unreachable gateway must surface")
	}
}

func TestLoadLocalConfig(t *testing.T) {
	c, err := LoadLocalConfig("../../deploy/local/local.json")
	must(t, err)
	if c.Agent == "" || len(c.PVCs) != 2 || c.PVCs[0].UID == "" || c.PVCs[0].Path == "" || c.PVCs[0].Name == "" {
		t.Fatalf("%+v", c)
	}
	if _, err := LoadLocalConfig("nope.json"); err == nil {
		t.Fatal("missing file must fail")
	}
}
