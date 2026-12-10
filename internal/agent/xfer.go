package agent

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// Conflict is what to do when the destination of a file or directory already exists.
type Conflict string

const (
	ConflictRename    Conflict = "rename" // default: append " (1)", " (2)", ... before the extension
	ConflictSkip      Conflict = "skip"
	ConflictOverwrite Conflict = "overwrite" // files replaced atomically; directories merged
)

// Valid reports whether c is one of the three policies ("" means the default).
func (c Conflict) Valid() bool {
	return c == "" || c == ConflictRename || c == ConflictSkip || c == ConflictOverwrite
}

func (c Conflict) or() Conflict {
	if c == "" {
		return ConflictRename
	}
	return c
}

// Progress is one NDJSON line of a long operation. Bytes is what this event covers, so a consumer adds events up;
// FileDone marks the last event of one path.
type Progress struct {
	Path     string `json:"path,omitempty"`
	Bytes    int64  `json:"bytes,omitempty"`
	FileDone bool   `json:"fileDone,omitempty"`
	Files    int64  `json:"filesDone"`
	Err      error  `json:"-"`
}

// TransferResult summarises one source path (a file or a whole directory tree).
type TransferResult struct {
	Path    string   `json:"path"` // where it landed (after a rename conflict)
	Files   int64    `json:"files"`
	Bytes   int64    `json:"bytes"`
	Skipped int      `json:"skipped"` // entries skipped by the policy, or special files
	Failed  []Failed `json:"failed,omitempty"`
}

// Failed is one entry that could not be transferred. The job continues; these are reported at the end.
type Failed struct {
	Path string `json:"path"`
	Code string `json:"code"`
	Err  error  `json:"-"`
}

// ChmodSpec is a permission change; at least one of Mode, UID, GID is set.
type ChmodSpec struct {
	Mode      *uint32 // 0..7777 without setuid
	UID, GID  *int
	Recursive bool // only meaningful for directories
}

// ChmodResult counts what a permission change touched.
type ChmodResult struct {
	Files  int64    `json:"files"`
	Failed []Failed `json:"failed,omitempty"`
}

// ---------- public transfer API ----------

// MoveLocal moves srcPath of srcVol to dstPath of dstVol. Same volume: one rename. Different volumes: per-file copy and
// immediate delete of that source file (design §1), then the emptied directories. Per-file failures are collected; only
// cancellation and path errors abort.
func (l LocalFS) MoveLocal(ctx context.Context, srcVol Volume, srcPath string, dstVol Volume, dstPath string, c Conflict, emit func(Progress) error) error {
	_, err := l.MoveLocalDetailed(ctx, srcVol, srcPath, dstVol, dstPath, c, emit)
	return err
}

func (l LocalFS) MoveLocalDetailed(ctx context.Context, srcVol Volume, srcPath string, dstVol Volume, dstPath string, c Conflict, emit func(Progress) error) (TransferResult, error) {
	return transfer(ctx, false, srcVol, srcPath, dstVol, dstPath, c, emit)
}

// CopyLocal copies srcPath (file or directory, recursively) within one agent, possibly across volumes.
func (l LocalFS) CopyLocal(ctx context.Context, srcVol Volume, srcPath string, dstVol Volume, dstPath string, c Conflict, emit func(Progress) error) error {
	_, err := l.CopyLocalDetailed(ctx, srcVol, srcPath, dstVol, dstPath, c, emit)
	return err
}

func (l LocalFS) CopyLocalDetailed(ctx context.Context, srcVol Volume, srcPath string, dstVol Volume, dstPath string, c Conflict, emit func(Progress) error) (TransferResult, error) {
	return transfer(ctx, true, srcVol, srcPath, dstVol, dstPath, c, emit)
}

// transfer is the one implementation of copy and move inside one agent.
func transfer(ctx context.Context, copyOnly bool, srcVol Volume, srcPath string, dstVol Volume, dstPath string, c Conflict, emit func(Progress) error) (TransferResult, error) {
	c = c.or()
	res := TransferResult{Path: dstPath, Failed: []Failed{}}
	if !c.Valid() {
		return res, fmt.Errorf("%w: conflict %q", ErrInvalidPath, c)
	}
	if dstVol.ReadOnly {
		return res, ErrReadOnly
	}
	sr, err := relPath(srcPath)
	if err != nil {
		return res, err
	}
	dr, err := relPath(dstPath)
	if err != nil {
		return res, err
	}
	if sr == "." || dr == "." || reserved(sr) || reserved(dr) {
		return res, ErrInvalidPath
	}
	if strings.HasPrefix(dr, sr+"/") { // strictly below: a directory into its own subtree
		return res, ErrInvalidTarget
	}
	if dr == sr { // onto itself: only a directory is an error; for a file the policy handles it
		if fi, err := os.Lstat(filepath.Join(srcVol.Path, filepath.FromSlash(sr))); err == nil && fi.IsDir() {
			return res, ErrInvalidTarget
		}
	}
	if err := guard(srcVol, resolve{sr, false}); err != nil {
		return res, err
	}
	if err := guard(dstVol, resolve{dr, false}); err != nil {
		return res, err
	}
	so, err := os.OpenRoot(srcVol.Path)
	if err != nil {
		return res, err
	}
	defer so.Close()
	x := &xfer{ctx: ctx, copyOnly: copyOnly, conflict: c, emit: emit, res: &res,
		srcVol: srcVol, dstVol: dstVol, srcRoot: so}
	if srcVol.UID == dstVol.UID && !copyOnly { // a move inside one volume is a single atomic rename; a copy never is
		if err := x.renameWhole(sr, dr); err != nil {
			return res, err
		}
		return res, nil
	}
	if srcVol.UID == dstVol.UID { // a copy inside one volume still needs both roots for temp files and stats
		x.dstRoot = so
		x.sameVol = true
	}
	if !x.sameVol {
		do, err := os.OpenRoot(dstVol.Path)
		if err != nil {
			return res, err
		}
		defer do.Close()
		x.dstRoot = do
	}
	x.walk(sr, dr)
	return res, x.err
}

type xfer struct {
	ctx      context.Context
	copyOnly bool
	conflict Conflict
	emit     func(Progress) error
	res      *TransferResult
	srcVol   Volume
	dstVol   Volume
	srcRoot  *os.Root
	sameVol  bool         // the destination is reached through srcRoot
	http     *http.Client // source agent calls (pull)
	dstRoot  *os.Root
	err      error // cancelled, or a fatal error: the task must stop
}

// progress reports one event. The emitter returning an error cancels the whole operation (the gateway does that when the client
// closes the request); the error is returned to the caller.
func (t *xfer) progress(p Progress) error {
	if t.emit == nil {
		return nil
	}
	p.Files = t.res.Files
	if err := t.emit(p); err != nil {
		t.err = err
		return err
	}
	return nil
}

func codeOf(err error) string {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "not_found"
	case errors.Is(err, fs.ErrExist):
		return "exists"
	case errors.Is(err, ErrPathEscape):
		return "path_escape"
	case errors.Is(err, ErrPermission), errors.Is(err, fs.ErrPermission):
		return "permission_denied"
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(err, ErrMountChanged):
		return "mount_changed"
	}
	return "failed"
}

// renameWhole is the same-volume move: an atomic rename, policy applied to the final name.
func (t *xfer) renameWhole(src, dst string) error {
	target, skip, err := t.resolveName(dst)
	if err != nil || skip {
		return err
	}
	if dir := path.Dir(target); dir != "." {
		if err := mapErr(t.srcRoot.MkdirAll(dir, 0o755)); err != nil {
			return err
		}
	}
	if handled, err := renameNoReplace(t.srcVol, src, target); handled {
		if err != nil {
			return err
		}
	} else if err := mapErr(t.srcRoot.Rename(src, target)); err != nil {
		return err
	}
	t.res.Path = "/" + target
	fi, err := t.dstVia(target)
	if err == nil {
		t.res.Files = 1
		if fi.Mode().IsRegular() {
			t.res.Bytes = fi.Size()
		}
	}
	return t.progress(Progress{Path: "/" + target, FileDone: true})
}

// dstVia stats a path of the destination volume through the source root when both are the same volume.
func (t *xfer) dstVia(rel string) (fs.FileInfo, error) {
	return t.srcRoot.Lstat(rel)
}

// resolveName applies the conflict policy to a destination path that must end up free (files, and whole directories on rename).
func (t *xfer) resolveName(dst string) (target string, skip bool, err error) {
	_, statErr := t.lstatDst(dst)
	switch {
	case errors.Is(statErr, fs.ErrNotExist):
		return dst, false, nil
	case statErr != nil:
		return "", false, statErr
	}
	switch t.conflict {
	case ConflictSkip:
		t.res.Skipped++
		return "", true, nil
	case ConflictOverwrite:
		return dst, false, nil
	}
	for i := 1; i < 10000; i++ {
		if cand := numbered(dst, i); !t.existsDst(cand) {
			return cand, false, nil
		}
	}
	return "", false, fmt.Errorf("%w: no free name for %s", fs.ErrExist, dst)
}

func (t *xfer) lstatDst(rel string) (fs.FileInfo, error) {
	r := t.dstRoot
	if r == nil {
		r = t.srcRoot // same volume
	}
	fi, err := r.Lstat(rel)
	return fi, mapErr(err)
}

func (t *xfer) existsDst(rel string) bool {
	_, err := t.lstatDst(rel)
	return err == nil
}

// numbered inserts " (i)" before the extension: "a.txt" -> "a (1).txt", "a" -> "a (1)".
func numbered(p string, i int) string {
	dir, base := path.Dir(p), path.Base(p)
	ext := path.Ext(base)
	n := fmt.Sprintf("%s (%d)%s", strings.TrimSuffix(base, ext), i, ext)
	if dir == "." {
		return n
	}
	return dir + "/" + n
}

// root returns the destination root (the source root for a same-volume move that never set one).
func (t *xfer) root() *os.Root {
	if t.dstRoot != nil {
		return t.dstRoot
	}
	return t.srcRoot
}

// walk transfers src to dst recursively. Symlinks are copied as links and never followed, other special files are skipped.
func (t *xfer) walk(src, dst string) {
	if t.err != nil {
		return
	}
	if err := t.ctx.Err(); err != nil {
		t.err = err
		return
	}
	fi, err := t.srcRoot.Lstat(src)
	if err != nil {
		t.fail(src, mapErr(err))
		return
	}
	switch {
	case fi.Mode()&fs.ModeSymlink != 0:
		t.copyLink(src, dst)
		return
	case fi.Mode().IsRegular():
		t.copyOne(src, dst)
		return
	case fi.IsDir():
	default:
		t.res.Skipped++ // device, FIFO, socket: never copied
		_ = t.progress(Progress{Path: "/" + src})
		return
	}
	target, skip, err := t.dirTarget(dst)
	if err != nil {
		t.fail(src, err)
		return
	}
	if skip {
		t.res.Skipped++
		return
	}
	if err := t.ensureDir(target, fi.Mode().Perm()); err != nil {
		t.fail(src, err)
		return
	}
	ents, err := t.readDir(src)
	if err != nil {
		t.fail(src, mapErr(err))
		return
	}
	for _, e := range ents {
		t.walk(path.Join(src, e.Name()), path.Join(target, e.Name()))
		if t.err != nil {
			return
		}
	}
	if !t.copyOnly { // the directory goes once everything under it has moved
		if left, _ := t.readDir(src); len(left) == 0 {
			if err := t.srcRoot.Remove(src); err != nil && !errors.Is(err, fs.ErrNotExist) {
				t.fail(src, mapErr(err))
			}
		}
	}
}

func (t *xfer) readDir(src string) ([]fs.DirEntry, error) {
	d, err := t.srcRoot.Open(src)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	ents, err := d.ReadDir(-1)
	slices.SortFunc(ents, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	return ents, err
}

// dirTarget applies the policy to a directory: overwrite merges, skip skips it whole, rename renames it whole.
func (t *xfer) dirTarget(dst string) (string, bool, error) {
	fi, err := t.lstatDst(dst)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return dst, false, nil
	case err != nil:
		return "", false, err
	case fi.IsDir():
		switch t.conflict {
		case ConflictSkip:
			return "", true, nil
		case ConflictOverwrite:
			return dst, false, nil // merge
		}
	}
	return t.resolveName(dst) // a file in the way, or rename: a free name
}

func (t *xfer) ensureDir(dst string, perm fs.FileMode) error {
	fi, err := t.root().Lstat(dst)
	if err == nil && fi.IsDir() {
		return nil
	}
	if err == nil && t.conflict == ConflictOverwrite {
		_ = t.root().Remove(dst) // a file is replaced by the directory
	}
	return mapErr(t.root().MkdirAll(dst, perm))
}

// copyOne copies one regular file, reports it, and deletes the source when moving.
func (t *xfer) copyOne(src, dst string) {
	target, skip, err := t.resolveName(dst)
	if err != nil {
		t.fail(src, err)
		return
	}
	if skip {
		return
	}
	fi, err := t.srcRoot.Lstat(src)
	if err != nil {
		t.fail(src, mapErr(err))
		return
	}
	n, err := t.copyRegular(src, target, fi)
	if err != nil {
		t.fail(src, err)
		return
	}
	if !t.copyOnly { // move: the source goes right after this file landed and was verified (design §1)
		if err := t.srcRoot.Remove(src); err != nil {
			t.fail(src, mapErr(err))
			return
		}
	}
	t.res.Files++
	t.res.Bytes += n
	_ = t.progress(Progress{Path: "/" + src, FileDone: true}) // bytes were reported while copying
}

// copyRegular: temp file in the destination directory, copy (copy_file_range where available), mode and mtime kept,
// SHA-256 verified from the committed file, renamed into place atomically.
func (t *xfer) copyRegular(src, dst string, fi fs.FileInfo) (int64, error) {
	in, err := t.srcRoot.Open(src)
	if err != nil {
		return 0, mapErr(err)
	}
	defer in.Close()
	tmp, out, err := t.tempFor(dst)
	if err != nil {
		return 0, err
	}
	cleanup := func() { _ = t.root().Remove(tmp) }
	h := sha256.New()
	nn, hashed, err := copyStream(t.ctx, out, in, h, func(k int64) error {
		return t.progress(Progress{Path: "/" + src, Bytes: k})
	})
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	n := nn
	if err != nil {
		cleanup()
		return 0, mapErr(err)
	}
	if err := t.root().Chmod(tmp, fi.Mode().Perm()); err != nil {
		cleanup()
		return 0, mapErr(err)
	}
	if err := t.root().Chtimes(tmp, fi.ModTime(), fi.ModTime()); err != nil {
		cleanup()
		return 0, mapErr(err)
	}
	if err := t.commit(tmp, dst); err != nil {
		cleanup()
		return 0, err
	}
	if !hashed { // copied by the kernel: read the finished file once to compute the SHA-256 the caller verifies
		if sum, err := t.hashFile(dst); err == nil {
			return n, t.verifySum(dst, sum)
		}
	}
	return n, t.verifySum(dst, h.Sum(nil))
}

// hashFile reads a committed file and returns its SHA-256.
func (t *xfer) hashFile(rel string) ([]byte, error) {
	f, err := t.root().Open(rel)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := copyPooled(h, f); err != nil {
		return nil, err
	}
	return h.Sum(nil), nil
}

// verifySum re-reads the committed file and compares it with the hash computed for it. A mismatch deletes the copy: a silent
// corruption is worse than a failed file.
func (t *xfer) verifySum(dst string, want []byte) error {
	if got, err := t.hashFile(dst); err == nil && !equals(got, want) {
		_ = t.root().Remove(dst)
		return fmt.Errorf("%w: %s", ErrChecksum, dst)
	}
	return nil
}

func equals(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	var d byte
	for i := range a {
		d |= a[i] ^ b[i]
	}
	return d == 0
}

// tempFor creates ".pvcgw-tmp-<name>-<n>" in the destination directory and returns its name and handle.
func (t *xfer) tempFor(dst string) (string, *os.File, error) {
	dir := path.Dir(dst)
	for i := 0; i < 1000; i++ {
		name := path.Join(dir, fmt.Sprintf(".pvcgw-tmp-%s-%d", path.Base(dst), i))
		if t.existsDst(name) {
			continue
		}
		f, err := t.root().OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return "", nil, mapErr(err)
		}
		return name, f, nil
	}
	return "", nil, fmt.Errorf("%w: no free temp name in %s", fs.ErrExist, dir)
}

// commit renames the temp file into place: no-replace unless the policy overwrites.
func (t *xfer) commit(tmp, dst string) error {
	if t.conflict != ConflictOverwrite {
		if handled, err := renameNoReplace(t.dstVol, tmp, dst); handled {
			return err
		}
	} else {
		// overwrite: rename over the target (atomic); renameNoReplace would refuse
	}
	r := t.root()
	if err := mapErr(r.Rename(tmp, dst)); err != nil {
		return err
	}
	return nil
}

func (t *xfer) copyLink(src, dst string) {
	target, err := t.srcRoot.Readlink(src)
	if err != nil {
		t.fail(src, mapErr(err))
		return
	}
	name, skip, err := t.resolveName(dst)
	if err != nil || skip {
		if err != nil {
			t.fail(src, err)
		}
		return
	}
	if err := t.root().Symlink(target, name); err != nil {
		t.fail(src, mapErr(err))
		return
	}
	t.res.Files++
	_ = t.progress(Progress{Path: "/" + src, FileDone: true})
	if !t.copyOnly {
		if err := t.srcRoot.Remove(src); err != nil {
			t.fail(src, mapErr(err))
		}
	}
}

// fail records one failed entry; the transfer goes on.
func (t *xfer) fail(p string, err error) {
	if err == nil {
		return
	}
	t.res.Failed = append(t.res.Failed, Failed{Path: "/" + p, Code: codeOf(err), Err: err})
	if t.emit != nil {
		_ = t.emit(Progress{Path: "/" + p, Files: t.res.Files, Err: err})
	}
}
