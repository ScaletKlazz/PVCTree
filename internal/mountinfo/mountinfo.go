// Package mountinfo parses /proc/self/mountinfo and recognises kubelet pod volume mounts.
package mountinfo

import (
	"bufio"
	"fmt"
	"io"
	"path"
	"slices"
	"strconv"
	"strings"
)

type Mount struct {
	ID, ParentID uint64
	Dev          string // major:minor
	Root         string
	MountPoint   string
	Options      string // per-mount options
	Optional     []string
	FSType       string
	Source       string
	SuperOptions string
}

func (m Mount) ReadOnly() bool { return slices.Contains(strings.Split(m.Options, ","), "ro") }

// unescape decodes the kernel's octal escapes (\040 space, \011 tab, \012 newline, \134 backslash).
func unescape(s string) string {
	if !strings.Contains(s, "\\") {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+4 <= len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// Parse reads mountinfo. Blank lines are skipped; any malformed line is an error.
func Parse(r io.Reader) ([]Mount, error) {
	var out []Mount
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		f := strings.Fields(line)
		sep := slices.Index(f, "-")
		if len(f) < 10 || sep < 6 || len(f)-sep < 4 {
			return nil, fmt.Errorf("mountinfo line %d: malformed", n)
		}
		id, err1 := strconv.ParseUint(f[0], 10, 64)
		pid, err2 := strconv.ParseUint(f[1], 10, 64)
		if err1 != nil || err2 != nil {
			return nil, fmt.Errorf("mountinfo line %d: bad mount id", n)
		}
		m := Mount{ID: id, ParentID: pid, Dev: f[2], Root: unescape(f[3]), MountPoint: unescape(f[4]), Options: f[5],
			FSType: f[sep+1], Source: unescape(f[sep+2]), SuperOptions: f[sep+3]}
		if sep > 6 {
			m.Optional = slices.Clone(f[6:sep])
		}
		out = append(out, m)
	}
	return out, sc.Err()
}

// Classify recognises <kubeletPodsDir>/<pod-uid>/volumes/<plugin>/<volume>[/mount]:
// kubernetes.io~csi requires the trailing /mount, kubernetes.io~nfs must not have it.
// Any other plugin or shape yields ok=false.
func Classify(mountPoint, kubeletPodsDir string) (podUID, volumeDir, volumeName string, ok bool) {
	base := strings.TrimSuffix(kubeletPodsDir, "/")
	rest, found := strings.CutPrefix(mountPoint, base+"/")
	if !found || path.Clean(rest) != rest {
		return
	}
	p := strings.Split(rest, "/")
	if len(p) < 4 || p[1] != "volumes" || p[0] == "" || p[3] == "" {
		return
	}
	switch {
	case p[2] == "kubernetes.io~csi" && len(p) == 5 && p[4] == "mount":
	case p[2] == "kubernetes.io~nfs" && len(p) == 4:
	default:
		return
	}
	return p[0], p[2], p[3], true
}
