package mountinfo

import (
	"os"
	"strings"
	"testing"
)

const podsDir = "/var/lib/kubelet/pods"

func load(t *testing.T) []Mount {
	t.Helper()
	f, err := os.Open("testdata/mountinfo.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	ms, err := Parse(f)
	if err != nil {
		t.Fatal(err)
	}
	return ms
}

func TestParseSample(t *testing.T) {
	ms := load(t)
	if len(ms) != 7 {
		t.Fatalf("got %d mounts", len(ms))
	}
	m := ms[3] // csi mount with a bind root, two optional fields
	if m.ID != 312 || m.ParentID != 28 || m.Dev != "8:16" || m.Root != "/pvc-1b2c3d4e-0000-4000-8000-aaaaaaaaaaaa" ||
		m.FSType != "ext4" || m.Source != "/dev/sdb" || m.SuperOptions != "rw" || len(m.Optional) != 2 || m.Optional[1] != "master:5" {
		t.Fatalf("csi mount parsed wrong: %+v", m)
	}
	if m.ReadOnly() || !ms[4].ReadOnly() {
		t.Fatal("ReadOnly() must follow the per-mount options")
	}
	if ms[1].Optional[0] != "shared:1" || ms[5].Optional != nil {
		t.Fatalf("optional fields: %v / %v", ms[1].Optional, ms[5].Optional)
	}
	if ms[5].MountPoint != "/mnt/my disk" { // \040 decoded
		t.Fatalf("escape not decoded: %q", ms[5].MountPoint)
	}
}

func TestParseEscapes(t *testing.T) {
	ms, err := Parse(strings.NewReader("1 0 0:1 /a\\011b /m\\134n\\040o rw - ext4 /dev/x rw\n"))
	if err != nil || len(ms) != 1 || ms[0].Root != "/a\tb" || ms[0].MountPoint != "/m\\n o" {
		t.Fatalf("%+v %v", ms, err)
	}
}

func TestParseBad(t *testing.T) {
	for _, in := range []string{
		"1 0 0:1 / /x rw\n",             // no separator
		"x 0 0:1 / /x rw - ext4 s rw\n", // bad id
		"1 0 0:1 / /x rw - ext4\n",      // too few trailing fields
		"1 0 0:1 /\n",                   // truncated
	} {
		if _, err := Parse(strings.NewReader(in)); err == nil {
			t.Errorf("Parse(%q) should fail", in)
		}
	}
	if ms, err := Parse(strings.NewReader("\n")); err != nil || len(ms) != 0 {
		t.Fatalf("blank lines must be skipped: %v %v", ms, err)
	}
}

func TestClassify(t *testing.T) {
	ms := load(t)
	type want struct {
		pod, dir, vol string
		ok            bool
	}
	cases := []want{
		{"", "", "", false}, // sysfs
		{"", "", "", false}, // rootfs
		{"", "", "", false}, // projected: other plugin
		{"6d0f2a1e-3c4b-4d5e-9f10-111213141516", "kubernetes.io~csi", "pvc-1b2c3d4e-0000-4000-8000-aaaaaaaaaaaa", true},
		{"22222222-bbbb-4ccc-9ddd-000000000002", "kubernetes.io~nfs", "pv-nfs-data", true},
		{"", "", "", false}, // /mnt/my disk
		{"33333333-cccc-4ddd-8eee-000000000003", "kubernetes.io~csi", "pvc-with-ro", true},
	}
	for i, m := range ms {
		pod, dir, vol, ok := Classify(m.MountPoint, podsDir)
		if (want{pod, dir, vol, ok}) != cases[i] {
			t.Errorf("%s: got %q %q %q %v", m.MountPoint, pod, dir, vol, ok)
		}
	}
	for _, p := range []string{
		podsDir + "/u/volumes/kubernetes.io~csi/pv",           // csi without /mount
		podsDir + "/u/volumes/kubernetes.io~csi/pv/mount/sub", // below the mount
		podsDir + "/u/volumes/kubernetes.io~nfs/pv/extra",     // nfs below the volume
		podsDir + "/u/volume-subpaths/pv/c/0",                 // subpath bind
		podsDir + "/u/volumes/kubernetes.io~csi/../x/mount",   // cleaned path escapes pattern
		"/other/u/volumes/kubernetes.io~csi/pv/mount",         // outside kubelet dir
		podsDir + "x/u/volumes/kubernetes.io~csi/pv/mount",    // prefix lookalike
		podsDir + "/u/volumes/kubernetes.io~secret/pv",        // other plugin
	} {
		if _, _, _, ok := Classify(p, podsDir); ok {
			t.Errorf("Classify(%q) must be false", p)
		}
	}
	if _, _, v, ok := Classify(podsDir+"/u/volumes/kubernetes.io~csi/pv/mount", podsDir+"/"); !ok || v != "pv" {
		t.Error("trailing slash on kubeletPodsDir must be tolerated")
	}
}
