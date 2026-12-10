package agent

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// Small files go up in one request: written to a temp file, checked, then renamed without replacing anything.
func TestPutFileWritesAtomically(t *testing.T) {
	dir := t.TempDir()
	v := Volume{UID: "u", Path: dir}
	must(t, os.MkdirAll(filepath.Join(dir, "d"), 0o755))
	data := []byte("hello small file")
	res, err := LocalFS{}.PutFile(v, "/d/a.txt", int64(len(data)), bytes.NewReader(data), shaHex(string(data)))
	must(t, err)
	if res.Entry.Name != "a.txt" || res.Entry.Size != int64(len(data)) || res.SHA256 != shaHex(string(data)) || res.Existed {
		t.Fatalf("%+v", res)
	}
	got, _ := os.ReadFile(filepath.Join(dir, "d", "a.txt"))
	if string(got) != string(data) {
		t.Fatalf("%q", got)
	}
	// nothing left in the staging dir
	if ents, _ := os.ReadDir(filepath.Join(dir, uploadDir)); len(ents) != 0 {
		t.Fatalf("temp files left: %d", len(ents))
	}
}

func TestPutFileRefusals(t *testing.T) {
	dir := t.TempDir()
	v := Volume{UID: "u", Path: dir}
	must(t, os.WriteFile(filepath.Join(dir, "x"), []byte("old"), 0o644))
	data := []byte("new")
	if _, err := (LocalFS{}).PutFile(v, "/x", 3, bytes.NewReader(data), shaHex(string(data))); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("existing target: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "x")); string(b) != "old" {
		t.Fatal("existing file was replaced")
	}
	if _, err := (LocalFS{}).PutFile(v, "/y", 3, bytes.NewReader(data), shaHex("zzz")); !errors.Is(err, ErrChecksum) {
		t.Fatalf("bad checksum: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "y")); err == nil {
		t.Fatal("file written despite checksum mismatch")
	}
	if _, err := (LocalFS{}).PutFile(v, "/z", 5, bytes.NewReader(data), ""); !errors.Is(err, ErrBadPart) {
		t.Fatalf("short body: %v", err)
	}
	if _, err := (LocalFS{}).PutFile(v, "/nodir/z", 3, bytes.NewReader(data), shaHex(string(data))); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing parent: %v", err)
	}
	if _, err := (LocalFS{}).PutFile(v, "/"+uploadDir+"/z", 3, bytes.NewReader(data), shaHex(string(data))); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("reserved dir: %v", err)
	}
	if _, err := (LocalFS{}).PutFile(Volume{UID: "u", Path: dir, ReadOnly: true}, "/r", 3, bytes.NewReader(data), shaHex(string(data))); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("read-only: %v", err)
	}
	if ents, _ := os.ReadDir(filepath.Join(dir, uploadDir)); len(ents) != 0 {
		t.Fatalf("temp files left after failures: %d", len(ents))
	}
}

func TestPutFileZeroBytes(t *testing.T) {
	dir := t.TempDir()
	res, err := LocalFS{}.PutFile(Volume{UID: "u", Path: dir}, "/empty", 0, bytes.NewReader(nil), shaHex(""))
	must(t, err)
	if res.Entry.Size != 0 {
		t.Fatalf("%+v", res)
	}
}

// Re-uploading a file that is already there with the same content succeeds without writing: a folder upload resumed after an
// interruption, or a retry whose first response was lost, must not fail on every file it already delivered.
func TestPutFileIdenticalExistingIsSuccess(t *testing.T) {
	dir := t.TempDir()
	v := Volume{UID: "u", Path: dir}
	data := []byte("same content")
	_, err := LocalFS{}.PutFile(v, "/a", int64(len(data)), bytes.NewReader(data), shaHex(string(data)))
	must(t, err)
	before, _ := os.Stat(filepath.Join(dir, "a"))
	res, err := LocalFS{}.PutFile(v, "/a", int64(len(data)), bytes.NewReader(data), shaHex(string(data)))
	must(t, err)
	if !res.Existed || res.SHA256 != shaHex(string(data)) || res.Entry.Name != "a" {
		t.Fatalf("%+v", res)
	}
	after, _ := os.Stat(filepath.Join(dir, "a"))
	if !after.ModTime().Equal(before.ModTime()) {
		t.Fatal("an identical file must not be rewritten")
	}
	// different content, same name: still a conflict, the file is untouched
	other := []byte("other content")
	if _, err := (LocalFS{}).PutFile(v, "/a", int64(len(other)), bytes.NewReader(other), shaHex(string(other))); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("different content: %v", err)
	}
	// same size, different bytes: compared by hash, not by size
	same := []byte("SAME CONTENT")
	if _, err := (LocalFS{}).PutFile(v, "/a", int64(len(same)), bytes.NewReader(same), shaHex(string(same))); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("same size, other bytes: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "a")); string(b) != string(data) {
		t.Fatalf("file changed: %q", b)
	}
	// a directory in the way is a conflict, never "identical"
	must(t, os.Mkdir(filepath.Join(dir, "d"), 0o755))
	if _, err := (LocalFS{}).PutFile(v, "/d", 0, bytes.NewReader(nil), shaHex("")); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("directory in the way: %v", err)
	}
}
