package mountinfo

import (
	"bytes"
	"fmt"
	"os"
	"testing"
)

// The node agent parses /proc/self/mountinfo on every sync (default every 30s). A busy GPU node has hundreds of pods,
// each with several CSI and projected-volume mounts; 2,000 lines is a realistic upper range.

func syntheticMountinfo(n int) []byte {
	var buf bytes.Buffer
	for i := range n {
		fmt.Fprintf(&buf, "%d 28 8:%d /pvc-%08d /var/lib/kubelet/pods/%08d-0000-4000-8000-aaaaaaaaaaaa/volumes/kubernetes.io~csi/pv-%08d/mount rw,relatime shared:%d master:5 - ext4 /dev/sd%c rw\n",
			300+i, i%64, i, i, i, i, 'a'+byte(i%26))
	}
	return buf.Bytes()
}

func BenchmarkParse(b *testing.B) {
	sample, err := os.ReadFile("testdata/mountinfo.txt")
	if err != nil {
		b.Fatal(err)
	}
	cases := map[string][]byte{"sample": sample, "200": syntheticMountinfo(200), "2000": syntheticMountinfo(2000)}
	for _, name := range []string{"sample", "200", "2000"} {
		in := cases[name]
		b.Run(name, func(b *testing.B) {
			b.SetBytes(int64(len(in)))
			b.ReportAllocs()
			for b.Loop() {
				if _, err := Parse(bytes.NewReader(in)); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
