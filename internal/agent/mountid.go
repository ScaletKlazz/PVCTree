package agent

import (
	"io"
	"path"
	"strings"

	"pvc-gateway/internal/mountinfo"
)

// MountIDIn returns the mount ID of the topmost mount at mountPoint in a mountinfo listing, or 0 if there is none.
// Later lines are mounted later, so the last match wins.
func MountIDIn(r io.Reader, mountPoint string) (uint64, error) {
	ms, err := mountinfo.Parse(r)
	if err != nil {
		return 0, err
	}
	want := path.Clean(strings.TrimRight(mountPoint, "/") + "/.")
	var id uint64
	for _, m := range ms {
		if path.Clean(m.MountPoint) == want {
			id = m.ID
		}
	}
	return id, nil
}
