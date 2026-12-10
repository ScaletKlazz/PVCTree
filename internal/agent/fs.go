package agent

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"runtime"
	"strings"
	"time"

	"pvc-gateway/internal/indexer"
)

// Volume is one mounted PVC. Path is the host directory; every access is confined to it.
type Volume struct {
	UID      string
	Path     string
	ReadOnly bool
	// MountID is the kernel mount ID of the volume root (the first field of its /proc/self/mountinfo line).
	// Non-zero: on Linux every operation first checks that the root is still that mount (ErrMountChanged otherwise).
	// 0 = unknown, never checked.
	MountID uint64
}

// Ops is the filesystem surface of an Agent. p is a volume-relative, slash-separated path.
type Ops interface {
	Stat(v Volume, p string) (indexer.Entry, error) // lstat semantics
	Open(v Volume, p string) (io.ReadSeekCloser, error)
	Mkdir(v Volume, p string) error
	Rename(v Volume, from, to string) error // never overwrites
	Remove(v Volume, p string, recursive bool) error
	// Scan emits one directory level in batches (batch<=0: 512). An emit error stops the scan and is returned. The batch slice is
	// reused for the next batch: emit must copy what it keeps.
	Scan(ctx context.Context, v Volume, dir string, batch int, emit func([]indexer.Entry) error) error

	// Uploads stage in uploadDir inside the volume, so both Agent kinds see the same temp files
	// and the final rename never crosses a filesystem.
	PutPart(v Volume, id string, offset, size int64, body io.Reader, sha256hex string) error
	CompleteUpload(v Volume, id, target string, size int64) (indexer.Entry, string, error)
	AbortUpload(v Volume, id string) error
	// PutFile writes a whole file (at most one part) in one call, atomically and without replacing anything.
	PutFile(v Volume, target string, size int64, body io.Reader, sha256hex string) (PutFileResult, error)
	// SweepUploads deletes upload temp files whose mtime is at least ttl older than now, and returns how many. ttl <= 0 does nothing.
	SweepUploads(v Volume, ttl time.Duration, now time.Time) (int, error)

	// Transfers and permission changes (docs/design-move-copy-chmod.md). Long-running: progress goes to emit; an emit error cancels.
	CopyLocalDetailed(ctx context.Context, srcVol Volume, srcPath string, dstVol Volume, dstPath string, c Conflict, emit func(Progress) error) (TransferResult, error)
	MoveLocalDetailed(ctx context.Context, srcVol Volume, srcPath string, dstVol Volume, dstPath string, c Conflict, emit func(Progress) error) (TransferResult, error)
	PullDetailed(ctx context.Context, dstVol Volume, dstPath, srcAgent, srcToken, srcPath, srcUID string, c Conflict, chunk int64, emit func(Progress) error) (TransferResult, error)
	Chmod(ctx context.Context, v Volume, paths []string, spec *ChmodSpec, emit func(Progress) error) (ChmodResult, error)
	// Mkdirs creates a batch of directories with their parents (folder upload).
	Mkdirs(ctx context.Context, v Volume, paths []string) (MkdirsResult, error)
}

// LocalFS implements Ops on os.Root, opened fresh per call.
type LocalFS struct{}

// relPath turns a client path into a clean volume-relative path ("." is the root).
func relPath(s string) (string, error) {
	if strings.ContainsRune(s, 0) || runtime.GOOS == "windows" && strings.ContainsAny(s, `\:`) {
		return "", ErrInvalidPath
	}
	for _, e := range strings.Split(s, "/") {
		if e == ".." {
			return "", ErrInvalidPath
		}
	}
	if r := strings.TrimPrefix(path.Clean("/"+s), "/"); r != "" {
		return r, nil
	}
	return ".", nil
}

// mapErr marks os.Root escape errors. ponytail: matches the error text because os does not export the sentinel.
func mapErr(err error) error {
	if err != nil && strings.Contains(err.Error(), "path escapes from parent") {
		return fmt.Errorf("%w: %v", ErrPathEscape, err)
	}
	return err
}

// resolve names a path whose resolution must stay on the volume's own mount (Linux, see guard). self=false checks the
// parent directory of rel, self=true rel itself.
type resolve struct {
	rel  string
	self bool
}

// with runs fn on an os.Root of the volume. On Linux guard runs first (mount identity, openat2 without mount crossing);
// os.Root stays the portable implementation of the operation itself.
// ponytail: guard and os.Root resolve the path one after the other, so a mount planted between the two calls is not caught;
// it takes mount privileges inside the volume. Upgrade: perform the operation on the fd that openat2 returned.
func (LocalFS) with(v Volume, p string, write, self bool, fn func(r *os.Root, rel string) error) error {
	if write && v.ReadOnly {
		return ErrReadOnly
	}
	rel, err := relPath(p)
	if err != nil {
		return err
	}
	if reserved(rel) {
		return ErrInvalidPath
	}
	if err := guard(v, resolve{rel, self}); err != nil {
		return err
	}
	r, err := os.OpenRoot(v.Path)
	if err != nil {
		return err
	}
	defer r.Close()
	return mapErr(fn(r, rel))
}

func entryOf(fi fs.FileInfo) indexer.Entry {
	m := fi.Mode()
	e := indexer.Entry{Name: fi.Name(), Type: indexer.TypeOther, ModTime: fi.ModTime().Unix(), Mode: uint32(m.Perm())}
	switch {
	case m&fs.ModeSymlink != 0:
		e.Type = indexer.TypeSymlink
	case m.IsDir():
		e.Type = indexer.TypeDir
	case m.IsRegular():
		e.Type, e.Size = indexer.TypeFile, fi.Size()
	}
	return e
}

func (l LocalFS) Stat(v Volume, p string) (e indexer.Entry, err error) {
	err = l.with(v, p, false, false, func(r *os.Root, rel string) error {
		fi, err := r.Lstat(rel)
		if err == nil {
			e = entryOf(fi)
		}
		return err
	})
	return
}

func (l LocalFS) Open(v Volume, p string) (f io.ReadSeekCloser, err error) {
	err = l.with(v, p, false, true, func(r *os.Root, rel string) error {
		if rel == "." {
			return ErrInvalidPath
		}
		of, err := r.Open(rel)
		if err != nil {
			return err
		}
		if fi, err := of.Stat(); err != nil || fi.IsDir() {
			of.Close()
			if err == nil {
				err = ErrInvalidPath
			}
			return err
		}
		f = of
		return nil
	})
	return
}

func (l LocalFS) Mkdir(v Volume, p string) error {
	return l.with(v, p, true, false, func(r *os.Root, rel string) error { return r.Mkdir(rel, 0o755) })
}

func (l LocalFS) Rename(v Volume, from, to string) error {
	dst, err := relPath(to)
	if err != nil {
		return err
	}
	if reserved(dst) {
		return ErrInvalidPath
	}
	return l.with(v, from, true, false, func(r *os.Root, src string) error {
		if src == "." || dst == "." {
			return ErrInvalidPath
		}
		if err := guard(v, resolve{dst, false}); err != nil {
			return err
		}
		if handled, err := renameNoReplace(v, src, dst); handled { // Linux: atomic, never replaces
			return err
		}
		// ponytail: where RENAME_NOREPLACE is unavailable (non-Linux, openat2 blocked, some NFS) check-then-rename races with a
		// concurrent create of the target.
		if _, err := r.Lstat(dst); err == nil {
			return fs.ErrExist
		} else if !os.IsNotExist(err) {
			return err
		}
		return r.Rename(src, dst)
	})
}

func (l LocalFS) Remove(v Volume, p string, recursive bool) error {
	return l.with(v, p, true, false, func(r *os.Root, rel string) error {
		if rel == "." {
			return ErrInvalidPath
		}
		if recursive {
			return r.RemoveAll(rel)
		}
		return r.Remove(rel)
	})
}

func (l LocalFS) Scan(ctx context.Context, v Volume, dir string, batch int, emit func([]indexer.Entry) error) error {
	if batch <= 0 {
		batch = 512
	}
	return l.with(v, dir, false, true, func(r *os.Root, rel string) error {
		fi, err := r.Lstat(rel) // lstat: a symlink to a directory is not scannable
		if err != nil {
			return err
		}
		if !fi.IsDir() {
			return fmt.Errorf("%w: not a directory", ErrInvalidPath)
		}
		d, err := r.Open(rel)
		if err != nil {
			return err
		}
		defer d.Close()
		// One batch slice per scan, reused: emit must not keep it after returning (every consumer encodes or copies it).
		out := make([]indexer.Entry, 0, batch)
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			des, err := d.ReadDir(batch)
			out = out[:0]
			for _, de := range des {
				if rel == "." && strings.EqualFold(de.Name(), uploadDir) {
					continue // scratch space is never listed
				}
				if fi, ierr := de.Info(); ierr == nil { // vanished since listing: skip
					out = append(out, entryOf(fi))
				}
			}
			if len(out) > 0 {
				if eerr := emit(out); eerr != nil {
					return eerr
				}
			}
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
		}
	})
}
