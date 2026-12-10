//go:build linux

package agent

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"

	"pvc-gateway/internal/indexer"
)

// mountIDOf is the path-based form of the statx check, for tests.
func mountIDOf(t *testing.T, path string) (id uint64, ok bool) {
	t.Helper()
	fd, err := unix.Open(path, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	id, ok, err = mountIDFD(fd)
	if err != nil {
		t.Fatal(err)
	}
	return
}

func TestL3_PS05_StatxMountIDStable(t *testing.T) {
	v := newVol(t, "u")
	id, ok := mountIDOf(t, v.Path)
	if !ok {
		t.Skip("kernel lacks STATX_MNT_ID (needs Linux 5.8)")
	}
	if id == 0 {
		t.Fatal("mount id must be non-zero")
	}
	if again, _ := mountIDOf(t, v.Path); again != id {
		t.Fatalf("mount id changed from %d to %d without a mount change", id, again)
	}
	sub := filepath.Join(v.Path, "sub")
	must(t, os.Mkdir(sub, 0o755))
	if inner, _ := mountIDOf(t, sub); inner != id {
		t.Fatalf("a plain subdirectory is on the same mount: %d vs %d", inner, id)
	}
}

func TestL3_PS05_VolumeDirGone(t *testing.T) { // unmounted and the mount point removed
	l, v := LocalFS{}, newVol(t, "u")
	v.MountID = 12345
	must(t, os.RemoveAll(v.Path))
	_, err := l.Stat(v, "/")
	isErr(t, err, ErrMountChanged)
	isErr(t, l.Mkdir(v, "/x"), ErrMountChanged)
	v.MountID = 0
	if _, err = l.Stat(v, "/"); err == nil || errors.Is(err, ErrMountChanged) {
		t.Fatalf("without a mount id the plain not-exist error stays: %v", err)
	}
}

func TestL3_PS05_MountChangedWhenIDIsWrong(t *testing.T) {
	l, v := LocalFS{}, newVol(t, "u")
	id, ok := mountIDOf(t, v.Path)
	if !ok {
		t.Skip("kernel lacks STATX_MNT_ID")
	}
	put(t, v, "a.txt", "x")
	v.MountID = id
	if _, err := l.Stat(v, "/a.txt"); err != nil {
		t.Fatalf("matching mount id must pass: %v", err)
	}
	v.MountID = id + 1
	_, err := l.Stat(v, "/a.txt")
	isErr(t, err, ErrMountChanged)
	_, err = l.Open(v, "/a.txt")
	isErr(t, err, ErrMountChanged)
	isErr(t, l.Mkdir(v, "/d"), ErrMountChanged)
	isErr(t, l.Rename(v, "/a.txt", "/b.txt"), ErrMountChanged)
	isErr(t, l.Remove(v, "/a.txt", false), ErrMountChanged)
	isErr(t, l.Scan(context.Background(), v, "/", 0, func([]indexer.Entry) error { return nil }), ErrMountChanged)
	isErr(t, l.PutPart(v, "up", 0, 1, nil, ""), ErrMountChanged)
	isErr(t, l.AbortUpload(v, "up"), ErrMountChanged)
	if _, err := os.Stat(filepath.Join(v.Path, "a.txt")); err != nil {
		t.Fatalf("nothing may be touched after a mount change: %v", err)
	}
}

func TestL3_PS04_BindMountIsNotCrossed(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root for mount(2)")
	}
	l, v := LocalFS{}, newVol(t, "u")
	other := t.TempDir()
	must(t, os.WriteFile(filepath.Join(other, "secret.txt"), []byte("secret"), 0o644))
	sub := filepath.Join(v.Path, "sub")
	must(t, os.Mkdir(sub, 0o755))
	if err := unix.Mount(other, sub, "", unix.MS_BIND, ""); err != nil {
		t.Skipf("bind mount not permitted here: %v", err)
	}
	t.Cleanup(func() { _ = unix.Unmount(sub, unix.MNT_DETACH) })
	put(t, v, "plain.txt", "ok")

	if _, err := l.Stat(v, "/plain.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Stat(v, "/sub"); err != nil { // the mount point itself is a directory of the volume
		t.Fatalf("stat of the mount point: %v", err)
	}
	_, err := l.Stat(v, "/sub/secret.txt")
	isErr(t, err, ErrPathEscape)
	_, err = l.Open(v, "/sub/secret.txt")
	isErr(t, err, ErrPathEscape)
	isErr(t, l.Scan(context.Background(), v, "/sub", 0, func([]indexer.Entry) error { return nil }), ErrPathEscape)
	isErr(t, l.Mkdir(v, "/sub/new"), ErrPathEscape)
	isErr(t, l.Remove(v, "/sub/secret.txt", false), ErrPathEscape)
	isErr(t, l.Rename(v, "/plain.txt", "/sub/plain.txt"), ErrPathEscape)
	isErr(t, l.Rename(v, "/sub/secret.txt", "/stolen"), ErrPathEscape)
	if b, err := os.ReadFile(filepath.Join(other, "secret.txt")); err != nil || string(b) != "secret" {
		t.Fatalf("the other mount must be untouched: %q %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(other, "new")); err == nil {
		t.Fatal("mkdir crossed the mount")
	}
}

func TestLinuxProcMagicLinkRejected(t *testing.T) { // T-PS-02 on Linux: /proc/self/root and friends
	l, v := LocalFS{}, newVol(t, "u")
	must(t, os.Symlink("/proc/self/root", filepath.Join(v.Path, "rootlink")))
	must(t, os.Symlink("/proc/self/cwd", filepath.Join(v.Path, "cwdlink")))
	for _, p := range []string{"/rootlink/etc/hostname", "/rootlink/etc", "/cwdlink/x"} {
		_, err := l.Stat(v, p)
		isErr(t, err, ErrPathEscape)
	}
	_, err := l.Open(v, "/rootlink/etc/hostname")
	isErr(t, err, ErrPathEscape)
	isErr(t, l.Scan(context.Background(), v, "/rootlink", 0, func([]indexer.Entry) error { return nil }), ErrPathEscape)
	if e, err := l.Stat(v, "/rootlink"); err != nil || e.Type != indexer.TypeSymlink { // the link itself is just a symlink entry
		t.Fatalf("%+v %v", e, err)
	}
}

func TestLinuxRenameNoReplace(t *testing.T) {
	l, v := LocalFS{}, newVol(t, "u")
	put(t, v, "a.txt", "AAA")
	put(t, v, "b.txt", "BBB")
	handled, err := renameNoReplace(v, "a.txt", "b.txt")
	if !handled {
		t.Skipf("filesystem lacks RENAME_NOREPLACE or openat2 (err %v): the check-then-rename fallback is used", err)
	}
	isErr(t, err, fs.ErrExist)
	for name, want := range map[string]string{"a.txt": "AAA", "b.txt": "BBB"} {
		if b, err := os.ReadFile(filepath.Join(v.Path, name)); err != nil || string(b) != want {
			t.Fatalf("%s must be intact: %q %v", name, b, err)
		}
	}
	isErr(t, l.Rename(v, "/a.txt", "/b.txt"), fs.ErrExist) // through the public API
	must(t, l.Mkdir(v, "/d1"))
	must(t, l.Mkdir(v, "/d2"))
	put(t, v, "d2/inner", "x")
	isErr(t, l.Rename(v, "/d1", "/d2"), fs.ErrExist) // a non-empty directory target is also refused, not merged
	must(t, l.Rename(v, "/a.txt", "/c.txt"))
	if _, err := os.Stat(filepath.Join(v.Path, "a.txt")); !os.IsNotExist(err) {
		t.Fatal("source must be gone after a successful rename")
	}
	handled, err = renameNoReplace(v, "missing", "x")
	if handled {
		isErr(t, err, fs.ErrNotExist)
	}
}

func TestLinuxUploadCommitNoReplace(t *testing.T) { // T-UP-04 on the atomic path
	l, v := LocalFS{}, newVol(t, "u")
	put(t, v, "t.txt", "old")
	must(t, l.PutPart(v, "u1", 0, 3, stringsReader("new"), ""))
	// the target appears after complete's own existence check would have passed: only RENAME_NOREPLACE catches this
	handled, err := renameNoReplace(v, ".pvcgw-uploads/u1", "t.txt")
	if !handled {
		t.Skipf("no RENAME_NOREPLACE here (%v)", err)
	}
	isErr(t, err, fs.ErrExist)
	if b, _ := os.ReadFile(filepath.Join(v.Path, "t.txt")); string(b) != "old" {
		t.Fatalf("existing file replaced: %q", b)
	}
	if _, err := os.Stat(filepath.Join(v.Path, ".pvcgw-uploads", "u1")); err != nil {
		t.Fatalf("temp file must survive a refused commit: %v", err)
	}
}

func TestLinuxOpenat2UnavailableFallsBackToOSRoot(t *testing.T) {
	l, v := LocalFS{}, newVol(t, "u")
	put(t, v, "a.txt", "x")
	outside := t.TempDir()
	must(t, os.Symlink(outside, filepath.Join(v.Path, "out")))
	saved, wasDown := openat2Fn, openat2Down.Load()
	t.Cleanup(func() { openat2Fn = saved; openat2Down.Store(wasDown) })
	openat2Down.Store(false)
	openat2Fn = func(int, string, *unix.OpenHow) (int, error) { return -1, unix.ENOSYS }
	if _, err := l.Stat(v, "/a.txt"); err != nil {
		t.Fatalf("ENOSYS must fall back, not fail: %v", err)
	}
	if !openat2Down.Load() {
		t.Fatal("the fallback must be remembered")
	}
	_, err := l.Stat(v, "/out/x") // os.Root alone still refuses to leave the volume
	isErr(t, err, ErrPathEscape)
	put(t, v, "b.txt", "y")
	isErr(t, l.Rename(v, "/a.txt", "/b.txt"), fs.ErrExist) // check-then-rename fallback
	// EPERM (seccomp) behaves the same
	openat2Down.Store(false)
	openat2Fn = func(int, string, *unix.OpenHow) (int, error) { return -1, unix.EPERM }
	if _, err := l.Stat(v, "/a.txt"); err != nil {
		t.Fatalf("EPERM from a seccomp filter must fall back: %v", err)
	}
	// an unexpected errno fails closed
	openat2Down.Store(false)
	openat2Fn = func(int, string, *unix.OpenHow) (int, error) { return -1, unix.EIO }
	put(t, v, "d/e.txt", "z")
	if _, err := l.Stat(v, "/d/e.txt"); !errors.Is(err, unix.EIO) {
		t.Fatalf("unknown openat2 failure must not be ignored: %v", err)
	}
}
