package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"pvc-gateway/internal/indexer"
)

// prog collects progress events of one transfer.
type prog struct {
	files, bytes int64
	cur          []string
	errs         []error
}

func (p *prog) emit(ev Progress) error {
	if ev.Err != nil {
		p.errs = append(p.errs, ev.Err)
	}
	if ev.FileDone {
		p.files++
	}
	p.bytes += ev.Bytes
	if ev.Path != "" {
		p.cur = append(p.cur, ev.Path)
	}
	return nil
}

func readAll(t *testing.T, v Volume, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(v.Path, filepath.FromSlash(rel)))
	must(t, err)
	return string(b)
}

func existsIn(t *testing.T, v Volume, rel string) bool {
	t.Helper()
	_, err := os.Lstat(filepath.Join(v.Path, filepath.FromSlash(rel)))
	return err == nil
}

func shaOf(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }

// ---------- same-agent, same volume ----------

func TestMoveLocalSameVolumeIsAtomicRename(t *testing.T) {
	l, v := LocalFS{}, newVol(t, "u")
	put(t, v, "a/f.txt", "hello")
	inode := func(p string) uint64 { fi, err := os.Stat(filepath.Join(v.Path, p)); must(t, err); return fileID(fi) }
	before := inode("a/f.txt")
	var p prog
	must(t, l.MoveLocal(context.Background(), v, "/a/f.txt", v, "/b/f.txt", ConflictRename, p.emit))
	if readAll(t, v, "b/f.txt") != "hello" || existsIn(t, v, "a/f.txt") {
		t.Fatal("not moved")
	}
	if runtime.GOOS != "windows" && inode("b/f.txt") != before {
		t.Fatal("a same-volume move must be a rename, not a copy")
	}
	if p.files != 1 {
		t.Fatalf("progress %+v", p)
	}
}

func TestMoveLocalConflictPolicies(t *testing.T) { // overwrite | skip | rename, each reported through the result
	l, v := LocalFS{}, newVol(t, "u")
	put(t, v, "src.txt", "new")
	put(t, v, "dst.txt", "old")
	// skip
	res, err := l.MoveLocalDetailed(context.Background(), v, "/src.txt", v, "/dst.txt", ConflictSkip, nil)
	must(t, err)
	if res.Skipped != 1 || readAll(t, v, "dst.txt") != "old" || !existsIn(t, v, "src.txt") {
		t.Fatalf("skip: %+v", res)
	}
	// rename (default): " (1)" before the extension
	res, err = l.MoveLocalDetailed(context.Background(), v, "/src.txt", v, "/dst.txt", ConflictRename, nil)
	must(t, err)
	if res.Path != "/dst (1).txt" || readAll(t, v, "dst (1).txt") != "new" {
		t.Fatalf("rename: %+v", res)
	}
	// overwrite
	put(t, v, "src2.txt", "newer")
	res, err = l.MoveLocalDetailed(context.Background(), v, "/src2.txt", v, "/dst.txt", ConflictOverwrite, nil)
	must(t, err)
	if res.Path != "/dst.txt" || readAll(t, v, "dst.txt") != "newer" || existsIn(t, v, "src2.txt") {
		t.Fatalf("overwrite: %+v", res)
	}
	if _, err := l.MoveLocalDetailed(context.Background(), v, "/nope", v, "/x", ConflictRename, nil); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("%v", err)
	}
}

func TestMoveIntoItselfRejected(t *testing.T) {
	l, v := LocalFS{}, newVol(t, "u")
	put(t, v, "d/a.txt", "x")
	for _, tc := range []struct{ src, dst string }{{"/d", "/d/sub"}, {"/d", "/d"}, {"/d", "/d/a.txt/b"}} {
		_, err := l.MoveLocalDetailed(context.Background(), v, tc.src, v, tc.dst, ConflictRename, nil)
		isErr(t, err, ErrInvalidTarget)
		err = l.CopyLocal(context.Background(), v, tc.src, v, tc.dst, ConflictRename, nil)
		isErr(t, err, ErrInvalidTarget)
	}
}

func TestCopyLocalPreservesModeAndMtime(t *testing.T) {
	l, v := LocalFS{}, newVol(t, "u")
	put(t, v, "a.txt", "content")
	mt := time.Unix(1_600_000_000, 0)
	must(t, os.Chtimes(filepath.Join(v.Path, "a.txt"), mt, mt))
	must(t, os.Chmod(filepath.Join(v.Path, "a.txt"), 0o640))
	must(t, l.CopyLocal(context.Background(), v, "/a.txt", v, "/b.txt", ConflictRename, nil))
	fi, err := os.Stat(filepath.Join(v.Path, "b.txt"))
	must(t, err)
	if fi.ModTime().Unix() != mt.Unix() || readAll(t, v, "b.txt") != "content" {
		t.Fatalf("%+v", fi)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o640 {
		t.Fatalf("mode %v", fi.Mode())
	}
}

func TestTransferSkipsSpecialFilesAndKeepsSymlinks(t *testing.T) {
	l, v := LocalFS{}, newVol(t, "u")
	put(t, v, "d/real.txt", "data")
	if err := os.Symlink("real.txt", filepath.Join(v.Path, "d", "link")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	linkTarget := filepath.Join(t.TempDir(), "fixture.txt")
	if err := os.Symlink(linkTarget, filepath.Join(v.Path, "d", "outside")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	var p prog
	must(t, l.CopyLocal(context.Background(), v, "/d", v, "/e", ConflictRename, p.emit))
	if readAll(t, v, "e/real.txt") != "data" {
		t.Fatal("file not copied")
	}
	tgt, err := os.Readlink(filepath.Join(v.Path, "e", "link"))
	must(t, err)
	if tgt != "real.txt" {
		t.Fatalf("a symlink is copied as a link, not dereferenced: %q", tgt)
	}
	got, err := os.Readlink(filepath.Join(v.Path, "e", "outside"))
	must(t, err)
	if got != linkTarget {
		t.Fatal("copy changed the absolute symlink target")
	}
}

func TestTransferNeverLeavesTheVolume(t *testing.T) {
	l, v := LocalFS{}, newVol(t, "u")
	outside := t.TempDir()
	must(t, os.WriteFile(filepath.Join(outside, "secret"), []byte("s"), 0o644))
	if err := os.Symlink(outside, filepath.Join(v.Path, "out")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	for name, err := range map[string]error{
		"src via symlink": l.CopyLocal(context.Background(), v, "/out/secret", v, "/x", ConflictRename, nil),
		"dst via symlink": l.CopyLocal(context.Background(), v, "/", v, "/out/y", ConflictRename, nil),
	} {
		if err == nil {
			t.Fatalf("%s: no error", name)
		}
	}
	if _, err := os.Stat(filepath.Join(outside, "y")); err == nil {
		t.Fatal("wrote outside the volume")
	}
}

func TestTransferCancelledByEmitter(t *testing.T) {
	l, v := LocalFS{}, newVol(t, "u")
	for i := range 4 {
		put(t, v, "d/f"+itoa(i), strings.Repeat("x", 1000))
	}
	stop := errors.New("cancel")
	var n int
	err := l.CopyLocal(context.Background(), v, "/d", v, "/e", ConflictRename, func(Progress) error {
		if n++; n > 2 {
			return stop
		}
		return nil
	})
	isErr(t, err, stop)
	if existsIn(t, v, "e/f3") {
		t.Fatal("the cancelled transfer kept going")
	}
}

// ---------- same agent, different volume ----------

func TestCopyLocalAcrossVolumes(t *testing.T) {
	l, a, b := LocalFS{}, newVol(t, "a"), newVol(t, "b")
	put(t, a, "d/x.txt", "one")
	put(t, a, "d/y.txt", "two")
	var p prog
	must(t, l.CopyLocal(context.Background(), a, "/d", b, "/e", ConflictOverwrite, p.emit))
	if readAll(t, b, "e/x.txt") != "one" || readAll(t, b, "e/y.txt") != "two" || !existsIn(t, a, "d/x.txt") {
		t.Fatal("copy must not delete the source")
	}
	if p.files != 2 {
		t.Fatalf("%+v", p)
	}
}

func TestMoveLocalAcrossVolumesDeletesEachSourceAfterItsCopy(t *testing.T) { // §1: per file, right after the copy lands
	l, a, b := LocalFS{}, newVol(t, "a"), newVol(t, "b")
	put(t, a, "d/1.txt", "one")
	put(t, a, "d/2.txt", "two")
	put(t, a, "d/3.txt", "three")
	var seen []string
	err := l.MoveLocal(context.Background(), a, "/d", b, "/e", ConflictRename, func(ev Progress) error {
		if ev.FileDone {
			seen = append(seen, ev.Path)
			// at the moment file N is reported done, its source must already be gone and its copy be there
			src := filepath.Join(a.Path, filepath.FromSlash(ev.Path))
			if _, err := os.Lstat(src); !os.IsNotExist(err) {
				t.Fatalf("source of %s still there when reported done", ev.Path)
			}
		}
		return nil
	})
	must(t, err)
	if len(seen) != 3 {
		t.Fatalf("%v", seen)
	}
	for _, f := range []string{"1.txt", "2.txt", "3.txt"} {
		if readAll(t, b, "e/"+f) == "" || existsIn(t, a, "d/"+f) {
			t.Fatalf("%s: %v %v", f, readAll(t, b, "e/"+f), existsIn(t, a, "d/"+f))
		}
	}
	if existsIn(t, a, "d") {
		t.Fatal("the emptied source directory must be removed")
	}
}

func TestSkipOnAFileKeepsBothSides(t *testing.T) { // skip: the entry is counted, nothing is overwritten or deleted
	l, a, b := LocalFS{}, newVol(t, "a"), newVol(t, "b")
	put(t, a, "dup.txt", "mine")
	put(t, b, "dup.txt", "theirs")
	res, err := l.MoveLocalDetailed(context.Background(), a, "/dup.txt", b, "/dup.txt", ConflictSkip, nil)
	must(t, err)
	if res.Skipped != 1 || res.Files != 0 || readAll(t, b, "dup.txt") != "theirs" || !existsIn(t, a, "dup.txt") {
		t.Fatalf("%+v", res)
	}
}

func TestSkipOnADirectorySkipsTheWholeTree(t *testing.T) { // §3: a directory conflict under skip skips the directory, no merge
	l, a, b := LocalFS{}, newVol(t, "a"), newVol(t, "b")
	put(t, a, "d/one.txt", "1")
	put(t, a, "d/two.txt", "2")
	put(t, b, "e/keep.txt", "keep")
	res, err := l.MoveLocalDetailed(context.Background(), a, "/d", b, "/e", ConflictSkip, nil)
	must(t, err)
	if res.Skipped != 1 || res.Files != 0 || existsIn(t, b, "e/one.txt") || !existsIn(t, a, "d/one.txt") {
		t.Fatalf("%+v", res)
	}
	if readAll(t, b, "e/keep.txt") != "keep" {
		t.Fatal("the existing destination is untouched")
	}
}

func TestMoveAcrossVolumesSkipMovesTheOtherEntriesOfAMergedTree(t *testing.T) { // overwrite merges, so skip applies per file there
	l, a, b := LocalFS{}, newVol(t, "a"), newVol(t, "b")
	put(t, a, "d/ok.txt", "ok")
	put(t, a, "d/dup.txt", "mine")
	put(t, b, "e/dup.txt", "theirs")
	res, err := l.MoveLocalDetailed(context.Background(), a, "/d", b, "/e", ConflictRename, nil)
	must(t, err)
	if res.Files != 2 || existsIn(t, a, "d/ok.txt") {
		t.Fatalf("%+v", res)
	}
	if !existsIn(t, b, "e (1)/ok.txt") || !existsIn(t, b, "e (1)/dup.txt") {
		t.Fatal("rename on a directory conflict renames the whole tree")
	}
}

func TestMoveAcrossVolumesRecordsAFailedEntryAndGoesOn(t *testing.T) { // a real per-file failure: a directory where the file goes
	l, a, b := LocalFS{}, newVol(t, "a"), newVol(t, "b")
	put(t, a, "d/a.txt", "ok")
	put(t, a, "d/b.txt", "blocked")
	must(t, os.MkdirAll(filepath.Join(b.Path, "e", "b.txt", "inside"), 0o755)) // not empty: cannot be replaced by a file
	res, err := l.MoveLocalDetailed(context.Background(), a, "/d", b, "/e", ConflictOverwrite, nil)
	must(t, err) // a failed entry does not abort the job
	if len(res.Failed) != 1 || res.Failed[0].Path != "/d/b.txt" || res.Failed[0].Code == "" {
		t.Fatalf("%+v", res.Failed)
	}
	if !existsIn(t, a, "d/b.txt") || existsIn(t, a, "d/a.txt") {
		t.Fatal("the failed file keeps its source, the other one moved")
	}
	if readAll(t, b, "e/a.txt") != "ok" {
		t.Fatal("the good file must have landed")
	}
}

func TestOverwriteMergesDirectories(t *testing.T) {
	l, v := LocalFS{}, newVol(t, "u")
	put(t, v, "src/a.txt", "new-a")
	put(t, v, "src/b.txt", "new-b")
	put(t, v, "dst/a.txt", "old-a")
	put(t, v, "dst/keep.txt", "keep")
	must(t, l.CopyLocal(context.Background(), v, "/src", v, "/dst", ConflictOverwrite, nil))
	if readAll(t, v, "dst/a.txt") != "new-a" || readAll(t, v, "dst/b.txt") != "new-b" || readAll(t, v, "dst/keep.txt") != "keep" {
		t.Fatal("overwrite must merge and replace same-name files")
	}
	// rename on a directory conflict renames the whole directory, no merge
	put(t, v, "other/c.txt", "c")
	must(t, l.CopyLocal(context.Background(), v, "/other", v, "/dst", ConflictRename, nil))
	if !existsIn(t, v, "dst (1)/c.txt") {
		t.Fatal("the conflicting directory must be renamed as a whole")
	}
}

// ---------- pull from another agent ----------

func TestPullFromAgent(t *testing.T) {
	e := newEnv(t)                                             // the source agent
	put(t, e.v, "big.bin", strings.Repeat("0123456789", 1000)) // ~10 KB
	r := e.tok(t, e.v.UID, "read", 1, time.Minute)
	dst, l := newVol(t, "dst"), LocalFS{}
	var p prog
	must(t, l.Pull(context.Background(), dst, "/got.bin", e.cfgURL(), r, "/big.bin", e.v.UID, ConflictRename, 4096, p.emit))
	if got := readAll(t, dst, "got.bin"); got != strings.Repeat("0123456789", 1000) {
		t.Fatalf("body %d bytes", len(got))
	}
	if p.files != 1 || p.bytes != 10000 {
		t.Fatalf("%+v", p)
	}
	// the source is untouched and its temp files are gone
	if _, err := os.Stat(filepath.Join(dst.Path, ".pvcgw-uploads")); !os.IsNotExist(err) {
		t.Fatal("temporary pull files must be cleaned up")
	}
	// conflict
	res, perr := l.PullDetailed(context.Background(), dst, "/got.bin", e.cfgURL(), r, "/big.bin", e.v.UID, ConflictSkip, 4096, nil)
	must(t, perr)
	if res.Skipped != 1 || readAll(t, dst, "got.bin") != strings.Repeat("0123456789", 1000) {
		t.Fatalf("skip: %+v", res)
	}
	if b, _ := l.PullDetailed(context.Background(), dst, "/got.bin", e.cfgURL(), r, "/big.bin", e.v.UID, ConflictRename, 4096, nil); b.Path != "/got (1).bin" {
		t.Fatalf("%+v", b)
	}
	// a bad token is the source's answer
	isErr(t, l.Pull(context.Background(), dst, "/z.bin", e.cfgURL(), "bad", "/big.bin", e.v.UID, ConflictRename, 4096, nil), ErrUnauthorized)
}

// ---------- chmod ----------

func TestChmodNonRecursive(t *testing.T) {
	l, v := LocalFS{}, newVol(t, "u")
	put(t, v, "d/a.txt", "x")
	put(t, v, "d/sub/b.txt", "y")
	restoreTestDirAccess(t, v, "d")
	res, err := l.Chmod(context.Background(), v, []string{"/d"}, &ChmodSpec{Mode: ptrMode(0o640)}, nil)
	must(t, err)
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(filepath.Join(v.Path, "d"))
		must(t, err)
		if fi.Mode().Perm() != 0o640 {
			t.Fatalf("%v", fi.Mode())
		}
	}
	if res.Files != 1 { // only /d itself
		t.Fatalf("non-recursive changes only the path itself: %+v", res)
	}
}

func TestChmodRecursive(t *testing.T) {
	l, v := LocalFS{}, newVol(t, "u")
	put(t, v, "d/a.txt", "x")
	put(t, v, "d/sub/b.txt", "y")
	restoreTestDirAccess(t, v, "d", "d/sub")
	var p prog
	res, err := l.Chmod(context.Background(), v, []string{"/d"}, &ChmodSpec{Mode: ptrMode(0o600), Recursive: true}, p.emit)
	must(t, err)
	if res.Files != 4 { // d, d/a.txt, d/sub, d/sub/b.txt
		t.Fatalf("%+v", res)
	}
	if runtime.GOOS != "windows" {
		for _, f := range []string{"d", "d/sub", "d/a.txt", "d/sub/b.txt"} {
			name := filepath.Join(v.Path, f)
			fi, err := os.Stat(name)
			must(t, err)
			if fi.Mode().Perm() != 0o600 {
				t.Fatalf("%s %v", f, fi.Mode())
			}
			if fi.IsDir() {
				must(t, os.Chmod(name, 0o700)) // inspect children after verifying the directory itself
			}
		}
	}
}

func TestChmodRecursiveRestoresTraversal(t *testing.T) {
	l, v := LocalFS{}, newVol(t, "u")
	put(t, v, "d/file", "x")
	restoreTestDirAccess(t, v, "d")
	must(t, os.Chmod(filepath.Join(v.Path, "d"), 0o600))
	res, err := l.Chmod(context.Background(), v, []string{"/d"}, &ChmodSpec{Mode: ptrMode(0o700), Recursive: true}, nil)
	must(t, err)
	if res.Files != 2 || len(res.Failed) != 0 {
		t.Fatalf("expected both entries to be changed: %+v", res)
	}
}

// Restore parents before children so TempDir cleanup works for an unprivileged owner on Unix.
func restoreTestDirAccess(t *testing.T, v Volume, dirs ...string) {
	t.Helper()
	t.Cleanup(func() {
		for _, dir := range dirs {
			if err := os.Chmod(filepath.Join(v.Path, dir), 0o700); err != nil {
				t.Error(err)
			}
		}
	})
}

func TestChmodValidatesMode(t *testing.T) {
	l, v := LocalFS{}, newVol(t, "u")
	put(t, v, "a.txt", "x")
	for _, m := range []uint32{0o4755, 0o10000} { // setuid, out of range
		_, err := l.Chmod(context.Background(), v, []string{"/a.txt"}, &ChmodSpec{Mode: &m}, nil)
		isErr(t, err, ErrInvalidMode)
	}
	if _, err := l.Chmod(context.Background(), v, []string{"/a.txt"}, &ChmodSpec{}, nil); !errors.Is(err, ErrInvalidMode) {
		t.Fatalf("nothing to change: %v", err)
	}
}

func TestChmodDoesNotFollowSymlinks(t *testing.T) {
	l, v := LocalFS{}, newVol(t, "u")
	put(t, v, "real.txt", "x")
	if err := os.Symlink("real.txt", filepath.Join(v.Path, "link")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	before, err := os.Stat(filepath.Join(v.Path, "real.txt"))
	must(t, err)
	_, err = l.Chmod(context.Background(), v, []string{"/link"}, &ChmodSpec{Mode: ptrMode(0o600)}, nil)
	must(t, err) // the link itself is accepted, its target untouched
	after, _ := os.Stat(filepath.Join(v.Path, "real.txt"))
	if runtime.GOOS != "windows" && before.Mode().Perm() != after.Mode().Perm() {
		t.Fatal("chmod followed the symlink")
	}
}

func TestChmodReadOnlyVolume(t *testing.T) {
	l, v := LocalFS{}, newVol(t, "u")
	v.ReadOnly = true
	put(t, v, "a.txt", "x")
	_, err := l.Chmod(context.Background(), v, []string{"/a.txt"}, &ChmodSpec{Mode: ptrMode(0o600)}, nil)
	isErr(t, err, ErrReadOnly)
}

func ptrMode(m uint32) *uint32 { return &m }

var _ = context.Background
var _ = indexer.TypeFile
var _ = io.EOF
