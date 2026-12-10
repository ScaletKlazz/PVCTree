//go:build linux

package agent

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// L3-SW-08 probe (docs/design-rwo-switch-zerocopy.md 2.4): does a non-lazy umount of the origin mount fail with EBUSY while
// a process holds an open file under a propagated copy of it? Evidence gathering: the only assertion is that, after the fd
// is closed, the unmount succeeds. Needs root and mount(2); runs in the host mount namespace on temp directories.
func TestL3_SW08_UmountWithOpenFDOnPropagatedCopy(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	a, b := t.TempDir(), t.TempDir()
	if err := unix.Mount("tmpfs", a, "tmpfs", 0, "size=1m"); err != nil {
		t.Skipf("cannot mount tmpfs: %v", err)
	}
	t.Cleanup(func() { _ = unix.Unmount(b, unix.MNT_DETACH); _ = unix.Unmount(a, unix.MNT_DETACH) })
	// The kubelet's mount is shared with the node agent's view, which is a slave copy (mountPropagation: HostToContainer).
	if err := unix.Mount("", a, "", unix.MS_SHARED, ""); err != nil {
		t.Logf("make-shared A failed (%v): B will be a plain bind mount, not a propagated copy", err)
	}
	if err := unix.Mount(a, b, "", unix.MS_BIND, ""); err != nil {
		t.Skipf("bind mount not permitted: %v", err)
	}
	if err := unix.Mount("", b, "", unix.MS_SLAVE, ""); err != nil {
		t.Logf("make-slave B failed: %v", err)
	}
	must(t, os.WriteFile(filepath.Join(a, "f"), []byte("x"), 0o644))
	f, err := os.Open(filepath.Join(b, "f"))
	if err != nil {
		t.Fatalf("file not visible through the copy: %v", err)
	}

	err1 := unix.Unmount(a, 0)
	t.Logf("L3-SW-08 step 1: umount(A) with an open fd under copy B: err=%v EBUSY=%v", err1, err1 == unix.EBUSY)
	f.Close()

	// After the fd is closed the mounts must go away. If step 1 already removed A, remove B instead.
	target := a
	if err1 == nil {
		target = b
	}
	err2 := unix.Unmount(target, 0)
	t.Logf("L3-SW-08 step 2: umount(%s) after closing the fd: err=%v", map[bool]string{true: "B", false: "A"}[err1 == nil], err2)
	if err2 != nil {
		t.Fatalf("unmount after closing the fd must succeed, got %v", err2)
	}
}
