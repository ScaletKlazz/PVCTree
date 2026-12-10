package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// One request creates a whole folder tree for a folder upload.
func TestMkdirsCreatesTreeAndReportsEach(t *testing.T) {
	dir := t.TempDir()
	v := Volume{UID: "u", Path: dir}
	must(t, os.MkdirAll(filepath.Join(dir, "ds"), 0o755))
	res, err := LocalFS{}.Mkdirs(context.Background(), v, []string{"/ds", "/ds/sub", "/ds/sub/deep", "/other/x/y"})
	must(t, err)
	// created: ds/sub, ds/sub/deep, and other, other/x, other/x/y (missing parents count too); ds already existed
	if res.Created != 5 || res.Existed != 1 || len(res.Failed) != 0 {
		t.Fatalf("%+v", res)
	}
	for _, p := range []string{"ds/sub/deep", "other/x/y"} {
		if fi, err := os.Stat(filepath.Join(dir, filepath.FromSlash(p))); err != nil || !fi.IsDir() {
			t.Fatalf("%s: %v", p, err)
		}
	}
}

func TestMkdirsPerPathFailures(t *testing.T) {
	dir := t.TempDir()
	v := Volume{UID: "u", Path: dir}
	must(t, os.WriteFile(filepath.Join(dir, "file"), []byte("x"), 0o644))
	res, err := LocalFS{}.Mkdirs(context.Background(), v, []string{"/ok", "/file/sub", "/../escape", "/.pvcgw-uploads/x"})
	must(t, err)
	if res.Created != 1 || len(res.Failed) != 3 {
		t.Fatalf("%+v", res)
	}
	codes := map[string]string{}
	for _, f := range res.Failed {
		codes[f.Path] = f.Code
	}
	if codes["/file/sub"] == "" || codes["/../escape"] == "" || codes["/.pvcgw-uploads/x"] == "" {
		t.Fatalf("%v", codes)
	}
}

func TestMkdirsLimits(t *testing.T) {
	v := Volume{UID: "u", Path: t.TempDir()}
	many := make([]string, MaxMkdirs+1)
	for i := range many {
		many[i] = "/d" + strings.Repeat("x", i%7)
	}
	if _, err := (LocalFS{}).Mkdirs(context.Background(), v, many); err == nil {
		t.Fatal("over the batch limit must be rejected")
	}
	if _, err := (LocalFS{}).Mkdirs(context.Background(), Volume{UID: "u", Path: v.Path, ReadOnly: true}, []string{"/a"}); err == nil {
		t.Fatal("read-only volume")
	}
}

func TestHTTPMkdirs(t *testing.T) {
	e, done := newXfer(t, 1)
	defer done()
	res, err := e.c.Mkdirs(context.Background(), e.tok(t, e.vols[0].UID, "write"), e.vols[0].UID, []string{"/a", "/a/b", "/a/b/c"})
	must(t, err)
	if res.Created != 3 {
		t.Fatalf("%+v", res)
	}
	if _, err := e.c.Mkdirs(context.Background(), e.tok(t, e.vols[0].UID, "read"), e.vols[0].UID, []string{"/z"}); err == nil {
		t.Fatal("read token must not create directories")
	}
}
