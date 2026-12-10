package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"pvc-gateway/internal/indexer"
)

func newVol(t *testing.T, uid string) Volume {
	return Volume{UID: uid, Path: t.TempDir()}
}

func put(t *testing.T, v Volume, rel, data string) {
	t.Helper()
	p := filepath.Join(v.Path, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func isErr(t *testing.T, err, target error) {
	t.Helper()
	if !errors.Is(err, target) {
		t.Fatalf("want %v, got %v", target, err)
	}
}

func TestRelPath(t *testing.T) { // T-PS-01
	ok := map[string]string{"": ".", "/": ".", "/a/b/": "a/b", "a": "a", "/./a//b": "a/b"}
	for in, want := range ok {
		if got, err := relPath(in); err != nil || got != want {
			t.Errorf("relPath(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	bad := []string{"..", "../x", "/a/../b", "/a/..", "a\x00b"}
	if runtime.GOOS == "windows" {
		bad = append(bad, `a\..\b`, `C:\Windows`, "C:x")
	}
	for _, in := range bad {
		if _, err := relPath(in); !errors.Is(err, ErrInvalidPath) {
			t.Errorf("relPath(%q) should be invalid, got %v", in, err)
		}
	}
}

func TestHostAbsolutePathStaysInsideVolume(t *testing.T) { // T-PS-01
	v := newVol(t, "u")
	outside := filepath.Join(t.TempDir(), "outside.txt")
	must(t, os.WriteFile(outside, []byte("x"), 0o644))
	host := filepath.ToSlash(strings.TrimPrefix(outside, filepath.VolumeName(outside)))
	_, err := LocalFS{}.Stat(v, host)
	isErr(t, err, fs.ErrNotExist)
}

func TestOps(t *testing.T) { // T-AG-02
	l, v := LocalFS{}, newVol(t, "u")
	must(t, l.Mkdir(v, "/d"))
	isErr(t, l.Mkdir(v, "/d"), fs.ErrExist)
	put(t, v, "d/a.txt", "hello")
	e, err := l.Stat(v, "/d/a.txt")
	if err != nil || e.Name != "a.txt" || e.Type != indexer.TypeFile || e.Size != 5 {
		t.Fatalf("stat: %+v %v", e, err)
	}
	if e, _ := l.Stat(v, "/d"); e.Type != indexer.TypeDir {
		t.Fatalf("dir type: %+v", e)
	}
	must(t, l.Rename(v, "/d/a.txt", "/d/b.txt"))
	_, err = l.Stat(v, "/d/a.txt")
	isErr(t, err, fs.ErrNotExist)
	put(t, v, "d/c.txt", "c")
	isErr(t, l.Rename(v, "/d/b.txt", "/d/c.txt"), fs.ErrExist)
	isErr(t, l.Rename(v, "/", "/x"), ErrInvalidPath)
	if err := l.Remove(v, "/d", false); err == nil {
		t.Fatal("non-recursive remove of non-empty dir must fail")
	}
	must(t, l.Remove(v, "/d", true))
	_, err = l.Stat(v, "/d")
	isErr(t, err, fs.ErrNotExist)
	isErr(t, l.Remove(v, "/", true), ErrInvalidPath)
}

func TestReadOnlyVolume(t *testing.T) {
	v := newVol(t, "u")
	v.ReadOnly = true
	isErr(t, LocalFS{}.Mkdir(v, "/d"), ErrReadOnly)
	isErr(t, LocalFS{}.Remove(v, "/x", true), ErrReadOnly)
	if _, err := (LocalFS{}).Stat(v, "/"); err != nil {
		t.Fatal(err)
	}
}

func TestOpenContent(t *testing.T) { // T-AG-01
	l, v := LocalFS{}, newVol(t, "u")
	put(t, v, "a.txt", "hello")
	f, err := l.Open(v, "/a.txt")
	must(t, err)
	b, _ := io.ReadAll(f)
	f.Close()
	if string(b) != "hello" {
		t.Fatalf("content %q", b)
	}
	_, err = l.Open(v, "/")
	isErr(t, err, ErrInvalidPath)
	_, err = l.Open(v, "/missing")
	isErr(t, err, fs.ErrNotExist)
}

func TestSymlinks(t *testing.T) { // T-PS-02 / T-PS-03
	l, v := LocalFS{}, newVol(t, "u")
	outsideDir := t.TempDir()
	outside := filepath.Join(outsideDir, "secret.txt")
	must(t, os.WriteFile(outside, []byte("secret"), 0o644))
	if err := os.Symlink(outside, filepath.Join(v.Path, "out")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	must(t, os.Symlink(outsideDir, filepath.Join(v.Path, "outdir")))
	put(t, v, "target.txt", "inside")
	must(t, os.Symlink("target.txt", filepath.Join(v.Path, "in")))

	if e, err := l.Stat(v, "/out"); err != nil || e.Type != indexer.TypeSymlink {
		t.Fatalf("lstat symlink: %+v %v", e, err)
	}
	_, err := l.Open(v, "/out")
	isErr(t, err, ErrPathEscape)
	_, err = l.Stat(v, "/outdir/secret.txt")
	isErr(t, err, ErrPathEscape)
	if err := l.Scan(context.Background(), v, "/outdir", 0, func([]indexer.Entry) error { return nil }); err == nil {
		t.Fatal("scanning through a directory symlink must fail")
	}
	f, err := l.Open(v, "/in")
	must(t, err)
	b, _ := io.ReadAll(f)
	f.Close()
	if string(b) != "inside" {
		t.Fatalf("in-root symlink read %q", b)
	}

	var got []indexer.Entry
	must(t, l.Scan(context.Background(), v, "/", 0, func(es []indexer.Entry) error { got = append(got, es...); return nil }))
	for _, e := range got {
		if e.Name != "target.txt" && e.Type != indexer.TypeSymlink {
			t.Fatalf("%s listed as %s, want symlink", e.Name, e.Type)
		}
	}
}

func TestScanBatchesAndCancel(t *testing.T) {
	l, v := LocalFS{}, newVol(t, "u")
	for i := range 1200 {
		put(t, v, fmt.Sprintf("d/f%04d", i), "")
	}
	var sizes []int
	var all []string
	must(t, l.Scan(context.Background(), v, "/d", 500, func(es []indexer.Entry) error {
		sizes = append(sizes, len(es))
		for _, e := range es {
			all = append(all, e.Name)
		}
		return nil
	}))
	if len(all) != 1200 || len(sizes) < 3 || slices.Max(sizes) > 500 {
		t.Fatalf("entries=%d batches=%v", len(all), sizes)
	}

	stop := errors.New("stop")
	calls := 0
	err := l.Scan(context.Background(), v, "/d", 500, func([]indexer.Entry) error { calls++; return stop })
	if !errors.Is(err, stop) || calls != 1 {
		t.Fatalf("emit error must stop scan: %v calls=%d", err, calls)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	isErr(t, l.Scan(ctx, v, "/d", 500, func([]indexer.Entry) error { return nil }), context.Canceled)
	isErr(t, l.Scan(context.Background(), v, "/missing", 0, func([]indexer.Entry) error { return nil }), fs.ErrNotExist)
	if err := l.Scan(context.Background(), v, "/d/f0001", 0, func([]indexer.Entry) error { return nil }); err == nil {
		t.Fatal("scanning a file must fail")
	}
	empty := newVol(t, "e")
	must(t, l.Scan(context.Background(), empty, "/", 0, func([]indexer.Entry) error { t.Fatal("empty dir must emit nothing"); return nil }))
}

func itoa(i int) string { return strconv.Itoa(i) }
