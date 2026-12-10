package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"pvc-gateway/internal/auth"
	"pvc-gateway/internal/indexer"
)

func shaHex(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func (e env) put(t *testing.T, tok, id string, n int, off int64, data, sha string) error {
	t.Helper()
	return e.c.PutPart(context.Background(), e.v.UID, tok, id, n, off, int64(len(data)), sha, strings.NewReader(data))
}

func TestUploadFlow(t *testing.T) { // T-UP-01 (agent side)
	e := newEnv(t)
	w := e.tok(t, e.v.UID, auth.PermWrite, 1, time.Minute)
	ctx := context.Background()
	must(t, e.c.Mkdir(ctx, e.v.UID, w, "/up"))
	must(t, e.put(t, w, "up1", 1, 6, "world", shaHex("world"))) // out of order on purpose
	must(t, e.put(t, w, "up1", 0, 0, "hello ", shaHex("hello ")))
	ent, sum, err := e.c.CompleteUpload(ctx, e.v.UID, w, "up1", "/up/a.txt", 11)
	must(t, err)
	if sum != shaHex("hello world") || ent.Name != "a.txt" || ent.Size != 11 || ent.Type != indexer.TypeFile {
		t.Fatalf("complete: %+v %s", ent, sum)
	}
	b, err := os.ReadFile(filepath.Join(e.v.Path, "up", "a.txt"))
	if err != nil || string(b) != "hello world" {
		t.Fatalf("content %q %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(e.v.Path, ".pvcgw-uploads", "up1")); !os.IsNotExist(err) {
		t.Fatalf("temp file must be gone after commit: %v", err)
	}
}

func TestUploadChecksumAndSize(t *testing.T) { // T-UP-03
	e := newEnv(t)
	w := e.tok(t, e.v.UID, auth.PermWrite, 1, time.Minute)
	isErr(t, e.put(t, w, "u", 0, 0, "hello", shaHex("other")), ErrChecksum)
	isErr(t, e.put(t, w, "u", 0, 0, "hello", "not-hex"), ErrChecksum)
	if err := e.c.PutPart(context.Background(), e.v.UID, w, "u", 0, 0, 3, shaHex("hello"), strings.NewReader("hello")); err == nil {
		t.Fatal("a body longer than the declared size must be rejected")
	}
	must(t, e.put(t, w, "u", 0, 0, "hello", shaHex("hello")))
	_, _, err := e.c.CompleteUpload(context.Background(), e.v.UID, w, "u", "/t.txt", 6)
	isErr(t, err, ErrIncomplete)
	if _, err := os.Stat(filepath.Join(e.v.Path, "t.txt")); !os.IsNotExist(err) {
		t.Fatalf("no target file on a failed complete: %v", err)
	}
}

func TestUploadExistsAndAbort(t *testing.T) { // T-UP-04 / T-UP-05 (agent side)
	e := newEnv(t)
	w := e.tok(t, e.v.UID, auth.PermWrite, 1, time.Minute)
	ctx := context.Background()
	put(t, e.v, "t.txt", "old")
	must(t, e.put(t, w, "u", 0, 0, "new", shaHex("new")))
	_, _, err := e.c.CompleteUpload(ctx, e.v.UID, w, "u", "/t.txt", 3)
	isErr(t, err, fs.ErrExist)
	if b, _ := os.ReadFile(filepath.Join(e.v.Path, "t.txt")); string(b) != "old" {
		t.Fatalf("existing target was replaced: %q", b)
	}
	tmp := filepath.Join(e.v.Path, ".pvcgw-uploads", "u")
	if _, err := os.Stat(tmp); err != nil {
		t.Fatalf("temp file must survive a refused complete: %v", err)
	}
	must(t, e.c.AbortUpload(ctx, e.v.UID, w, "u"))
	if _, err := os.Stat(tmp); !os.IsNotExist(err) {
		t.Fatalf("abort must remove the temp file: %v", err)
	}
	must(t, e.c.AbortUpload(ctx, e.v.UID, w, "u")) // idempotent
}

func TestUploadConfinementAndAuth(t *testing.T) { // T-PS-01 (upload paths)
	l, v := LocalFS{}, newVol(t, "u")
	for _, id := range []string{"../x", "a/b", "", strings.Repeat("a", 65), "a b"} {
		isErr(t, l.PutPart(v, id, 0, 1, strings.NewReader("x"), ""), ErrInvalidPath)
	}
	isErr(t, l.AbortUpload(v, "../x"), ErrInvalidPath)
	ro := v
	ro.ReadOnly = true
	isErr(t, l.PutPart(ro, "ok", 0, 1, strings.NewReader("x"), ""), ErrReadOnly)
	must(t, l.PutPart(v, "ok", 0, 1, strings.NewReader("x"), ""))
	// the scratch directory is invisible and untouchable through the normal API
	var names []string
	must(t, l.Scan(context.Background(), v, "/", 0, func(es []indexer.Entry) error {
		for _, e := range es {
			names = append(names, e.Name)
		}
		return nil
	}))
	if len(names) != 0 {
		t.Fatalf("scratch dir listed: %v", names)
	}
	_, err := l.Stat(v, "/.pvcgw-uploads/ok")
	isErr(t, err, ErrInvalidPath)
	isErr(t, l.Remove(v, "/.pvcgw-uploads", true), ErrInvalidPath)
	isErr(t, l.Rename(v, "/.pvcgw-uploads/ok", "/stolen"), ErrInvalidPath)
	isErr(t, l.Mkdir(v, "/.pvcgw-uploads/x"), ErrInvalidPath)
	_, _, err = l.CompleteUpload(v, "ok", "/.pvcgw-uploads/y", 1)
	isErr(t, err, ErrInvalidPath)
	_, _, err = l.CompleteUpload(v, "ok", "/", 1)
	isErr(t, err, ErrInvalidPath)

	e := newEnv(t)
	r := e.tok(t, e.v.UID, auth.PermRead, 1, time.Minute)
	isErr(t, e.put(t, r, "u", 0, 0, "x", ""), ErrForbidden)
	isErr(t, e.c.AbortUpload(context.Background(), e.v.UID, r, "u"), ErrForbidden)
	f := e.tok(t, e.v.UID, auth.PermWrite, 1, time.Minute)
	must(t, e.c.Fence(context.Background(), e.v.UID, e.tok(t, e.v.UID, auth.PermFence, 5, time.Minute)))
	isErr(t, e.put(t, f, "u", 0, 0, "x", ""), ErrStaleRoute)
}

func TestContentPassthrough(t *testing.T) { // T-GW-05 (agent client side)
	e := newEnv(t)
	put(t, e.v, "f.bin", "0123456789")
	r := e.tok(t, e.v.UID, auth.PermRead, 1, time.Minute)
	resp, err := e.c.Content(context.Background(), e.v.UID, r, "/f.bin", map[string][]string{"Range": {"bytes=2-4"}})
	must(t, err)
	defer resp.Body.Close()
	if resp.StatusCode != 206 || resp.Header.Get("Content-Range") != "bytes 2-4/10" {
		t.Fatalf("%d %v", resp.StatusCode, resp.Header)
	}
	resp2, err := e.c.Content(context.Background(), e.v.UID, r, "/f.bin", map[string][]string{"Range": {"bytes=50-"}})
	must(t, err)
	resp2.Body.Close()
	if resp2.StatusCode != 416 {
		t.Fatalf("unsatisfiable range must pass through as 416, got %d", resp2.StatusCode)
	}
	_, err = e.c.Content(context.Background(), e.v.UID, r, "/missing", nil)
	isErr(t, err, fs.ErrNotExist)
}
