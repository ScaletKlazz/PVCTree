//go:build linux

package agent

import (
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path"
	"sync"
	"sync/atomic"

	"golang.org/x/sys/unix"
)

// Linux hardening on top of os.Root:
//   - mount identity: the volume root must still be the mount the agent was told about (statx STATX_MNT_ID);
//   - openat2(RESOLVE_BENEATH|RESOLVE_NO_MAGICLINKS|RESOLVE_NO_XDEV): a path may not cross into another mount (bind mounts,
//     submounts) or leave through /proc magic links;
//   - renameat2(RENAME_NOREPLACE): renames never replace anything, atomically.

var (
	openat2Fn   = unix.Openat2 // replaced in tests
	openat2Down atomic.Bool    // openat2 is unusable here (old kernel, seccomp): os.Root alone is used
	warnOpenat2 sync.Once
	warnStatx   sync.Once
)

var errNoOpenat2 = errors.New("openat2 unavailable")

// rootFD opens the volume root as an O_PATH directory fd.
func rootFD(v Volume) (int, error) {
	fd, err := unix.Open(v.Path, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		if v.MountID != 0 && (errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR)) {
			return -1, fmt.Errorf("%w: %s is gone", ErrMountChanged, v.Path)
		}
		return -1, &fs.PathError{Op: "open", Path: v.Path, Err: err}
	}
	return fd, nil
}

// mountIDFD returns the mount ID of the mount that fd is on. ok=false: the kernel does not report it (before Linux 5.8).
// ponytail: mount IDs are recycled after an unmount. Linux 6.8+ has STATX_MNT_ID_UNIQUE, but mountinfo does not list the
// unique ID, so a reused ID can hide a remount on the same ID. Upgrade: compare unique IDs obtained via listmount(2).
func mountIDFD(fd int) (id uint64, ok bool, err error) {
	var st unix.Statx_t
	if err := unix.Statx(fd, "", unix.AT_EMPTY_PATH|unix.AT_STATX_SYNC_AS_STAT, unix.STATX_MNT_ID, &st); err != nil {
		if errors.Is(err, unix.ENOSYS) {
			return 0, false, nil
		}
		return 0, false, fmt.Errorf("statx: %w", err)
	}
	if st.Mask&unix.STATX_MNT_ID == 0 {
		return 0, false, nil
	}
	return st.Mnt_id, true, nil
}

func checkMount(v Volume, root int) error {
	if v.MountID == 0 {
		return nil
	}
	id, ok, err := mountIDFD(root)
	switch {
	case err != nil:
		return err
	case !ok:
		warnStatx.Do(func() { log.Printf("kernel does not report STATX_MNT_ID: mount identity checks are skipped") })
	case id != v.MountID:
		return fmt.Errorf("%w: volume %s is mount %d now, was %d", ErrMountChanged, v.UID, id, v.MountID)
	}
	return nil
}

// openUnder resolves rel (or its parent) below root without crossing mounts or magic links.
// Errors: ErrPathEscape (crossing or magic link), errNoOpenat2 (unusable here, remembered), or the raw errno.
func openUnder(root int, rel string, self bool) (int, error) {
	p, flags := path.Dir(rel), unix.O_PATH|unix.O_CLOEXEC|unix.O_DIRECTORY
	if self {
		p, flags = rel, unix.O_PATH|unix.O_CLOEXEC
	}
	how := unix.OpenHow{Flags: uint64(flags), Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_MAGICLINKS | unix.RESOLVE_NO_XDEV}
	fd, err := openat2Fn(root, p, &how)
	switch {
	case err == nil:
		return fd, nil
	case errors.Is(err, unix.EXDEV), errors.Is(err, unix.ELOOP):
		return -1, fmt.Errorf("%w: %s: %v", ErrPathEscape, rel, err)
	case errors.Is(err, unix.ENOSYS), errors.Is(err, unix.EPERM): // EPERM: a seccomp profile that does not know openat2
		warnOpenat2.Do(func() { log.Printf("openat2 unavailable (%v): mount crossing is not checked, os.Root only", err) })
		openat2Down.Store(true)
		return -1, errNoOpenat2
	}
	return -1, fmt.Errorf("openat2 %s: %w", rel, err)
}

// guard runs before an operation: mount identity (when v.MountID != 0), then openat2 for every path in rs.
func guard(v Volume, rs ...resolve) error {
	useAt2 := len(rs) > 0 && !openat2Down.Load()
	if v.MountID == 0 && !useAt2 {
		return nil
	}
	root, err := rootFD(v)
	if err != nil {
		return err
	}
	defer unix.Close(root)
	if err := checkMount(v, root); err != nil {
		return err
	}
	if !useAt2 {
		return nil
	}
	for _, r := range rs {
		fd, err := openUnder(root, r.rel, r.self)
		switch {
		case err == nil:
			_ = unix.Close(fd)
		case errors.Is(err, errNoOpenat2):
			return nil
		case errors.Is(err, unix.ENOENT), errors.Is(err, unix.ENOTDIR), errors.Is(err, unix.EACCES):
			// the operation itself reports these, in its own words, through os.Root
		default:
			return err
		}
	}
	return nil
}

// renameNoReplace renames from to to (both relative to the volume root) atomically and without replacing anything.
// handled=false: not possible here (openat2 or RENAME_NOREPLACE unsupported); the caller uses check-then-rename.
func renameNoReplace(v Volume, from, to string) (handled bool, err error) {
	if openat2Down.Load() {
		return false, nil
	}
	root, err := rootFD(v)
	if err != nil {
		return true, err
	}
	defer unix.Close(root)
	if err := checkMount(v, root); err != nil {
		return true, err
	}
	src, err := openUnder(root, from, false)
	if err != nil {
		return !errors.Is(err, errNoOpenat2), err
	}
	defer unix.Close(src)
	dst, err := openUnder(root, to, false)
	if err != nil {
		return !errors.Is(err, errNoOpenat2), err
	}
	defer unix.Close(dst)
	err = unix.Renameat2(src, path.Base(from), dst, path.Base(to), unix.RENAME_NOREPLACE)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, unix.EEXIST):
		return true, fs.ErrExist
	case errors.Is(err, unix.EINVAL), errors.Is(err, unix.ENOSYS): // the filesystem has no RENAME_NOREPLACE (some NFS, FUSE)
		return false, nil
	case errors.Is(err, unix.EXDEV):
		return true, fmt.Errorf("%w: %s -> %s: %v", ErrPathEscape, from, to, err)
	}
	return true, &os.LinkError{Op: "rename", Old: from, New: to, Err: err}
}

// OwnMountID is the mount ID of the mount at path in this process's own mount namespace, or 0 if unknown.
func OwnMountID(mountPoint string) uint64 {
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return 0
	}
	defer f.Close()
	id, err := MountIDIn(f, mountPoint)
	if err != nil {
		return 0
	}
	return id
}
