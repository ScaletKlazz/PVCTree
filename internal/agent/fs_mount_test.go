package agent

import (
	"context"
	"strings"
	"testing"

	"pvc-gateway/internal/indexer"
)

func TestMountIDZeroSkipsChecks(t *testing.T) { // L3-PS-05 (portable half): 0 = unknown, never checked
	l, v := LocalFS{}, newVol(t, "u")
	v.MountID = 0
	put(t, v, "a.txt", "x")
	if _, err := l.Stat(v, "/a.txt"); err != nil {
		t.Fatal(err)
	}
	must(t, l.Mkdir(v, "/d"))
	must(t, l.Scan(context.Background(), v, "/", 0, func([]indexer.Entry) error { return nil }))
	must(t, l.Rename(v, "/a.txt", "/b.txt"))
	must(t, l.PutPart(v, "up", 0, 1, strings.NewReader("z"), ""))
	_, _, err := l.CompleteUpload(v, "up", "/c.txt", 1)
	must(t, err)
}

func TestMountIDIn(t *testing.T) { // node/volume mode: own mount ID from /proc/self/mountinfo
	const mi = `22 28 0:21 / /sys rw - sysfs sysfs rw
310 28 8:16 / /data rw,relatime shared:1 - ext4 /dev/sdb rw
311 310 8:32 / /data rw,relatime - ext4 /dev/sdc rw
312 28 8:48 / /data/sub rw - ext4 /dev/sdd rw
`
	for path, want := range map[string]uint64{"/data": 311, "/data/": 311, "/data/sub": 312, "/sys": 22, "/nope": 0, "/dat": 0} {
		got, err := MountIDIn(strings.NewReader(mi), path)
		if err != nil || got != want {
			t.Errorf("MountIDIn(%q) = %d, %v; want %d (stacked mounts: topmost wins)", path, got, err, want)
		}
	}
	if _, err := MountIDIn(strings.NewReader("garbage\n"), "/data"); err == nil {
		t.Fatal("malformed mountinfo must fail")
	}
}

func stringsReader(s string) *strings.Reader { return strings.NewReader(s) }
