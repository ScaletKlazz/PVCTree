package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

var sweepNow = time.Unix(1_800_000_000, 0)

func upFile(t *testing.T, v Volume, id string, age time.Duration) string {
	t.Helper()
	dir := filepath.Join(v.Path, ".pvcgw-uploads")
	must(t, os.MkdirAll(dir, 0o700))
	p := filepath.Join(dir, id)
	must(t, os.WriteFile(p, []byte("partial"), 0o600))
	mt := sweepNow.Add(-age)
	must(t, os.Chtimes(p, mt, mt))
	return p
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

func TestSweepDeletesOldUploadTempFiles(t *testing.T) {
	l, v := LocalFS{}, newVol(t, "u")
	old := upFile(t, v, "old", 25*time.Hour)
	edge := upFile(t, v, "edge", 24*time.Hour)
	fresh := upFile(t, v, "fresh", time.Hour)
	other := filepath.Join(v.Path, "user-file.txt")
	must(t, os.WriteFile(other, []byte("mine"), 0o644))
	mt := sweepNow.Add(-100 * time.Hour)
	must(t, os.Chtimes(other, mt, mt))

	n, err := l.SweepUploads(v, 24*time.Hour, sweepNow)
	must(t, err)
	if n != 2 {
		t.Fatalf("swept %d, want 2 (older than the TTL, and exactly at it)", n)
	}
	if exists(old) || exists(edge) {
		t.Fatal("expired temp files must be deleted")
	}
	if !exists(fresh) {
		t.Fatal("a recent temp file must stay")
	}
	if !exists(other) {
		t.Fatal("only .pvcgw-uploads is ever swept")
	}
}

func TestSweepSparesFilesWithRecentPartWrites(t *testing.T) {
	l, v := LocalFS{}, newVol(t, "u")
	p := upFile(t, v, "live", 30*time.Hour) // created long ago
	// a part arrives now: the write refreshes mtime, so a long upload that keeps sending parts is never swept
	must(t, l.PutPart(v, "live", 0, 3, strings.NewReader("abc"), ""))
	n, err := l.SweepUploads(v, 24*time.Hour, time.Now())
	must(t, err)
	if n != 0 || !exists(p) {
		t.Fatalf("an upload that just received a part must survive: swept %d", n)
	}
	// and a part that overwrites bytes in the middle of an old file also counts
	old := upFile(t, v, "rewritten", 48*time.Hour)
	must(t, l.PutPart(v, "rewritten", 0, 2, strings.NewReader("zz"), ""))
	if n, _ := l.SweepUploads(v, 24*time.Hour, time.Now()); n != 0 || !exists(old) {
		t.Fatalf("rewriting a part refreshes mtime: swept %d", n)
	}
}

func TestSweepIgnoresWhatIsNotAnUploadFile(t *testing.T) {
	l, v := LocalFS{}, newVol(t, "u")
	if n, err := l.SweepUploads(v, time.Hour, sweepNow); err != nil || n != 0 { // no scratch directory yet
		t.Fatalf("%d %v", n, err)
	}
	dir := filepath.Join(v.Path, ".pvcgw-uploads")
	must(t, os.MkdirAll(filepath.Join(dir, "subdir"), 0o700))
	odd := upFile(t, v, "bad name!", 100*time.Hour) // not an id we ever create: left alone
	sub := filepath.Join(dir, "subdir")
	mt := sweepNow.Add(-100 * time.Hour)
	must(t, os.Chtimes(sub, mt, mt))
	outside := filepath.Join(t.TempDir(), "outside")
	must(t, os.WriteFile(outside, []byte("x"), 0o600))
	if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
		t.Logf("symlinks unavailable (%v): that part of the check is skipped", err) // Windows without the privilege
	}
	if n, err := l.SweepUploads(v, time.Hour, sweepNow); err != nil || n != 0 {
		t.Fatalf("swept %d, %v", n, err)
	}
	if !exists(odd) || !exists(sub) || !exists(outside) {
		t.Fatal("directories, odd names and symlink targets are never touched")
	}
	ro := v
	ro.ReadOnly = true
	if _, err := l.SweepUploads(ro, time.Hour, sweepNow); err != ErrReadOnly && err == nil {
		t.Fatal("a read-only volume cannot be swept")
	}
}

func TestSweepZeroOrNegativeTTLIsOff(t *testing.T) {
	l, v := LocalFS{}, newVol(t, "u")
	p := upFile(t, v, "x", 1000*time.Hour)
	if n, err := l.SweepUploads(v, 0, sweepNow); err != nil || n != 0 || !exists(p) {
		t.Fatalf("%d %v", n, err)
	}
}

func TestSweeperRunsHourlyOverAllVolumes(t *testing.T) {
	_, a := LocalFS{}, newVol(t, "a")
	b := newVol(t, "b")
	pa := upFile(t, a, "old", 30*time.Hour)
	pb := upFile(t, b, "old", 30*time.Hour)
	var now atomic.Value
	now.Store(sweepNow)
	ticks := make(chan time.Time)
	swept := make(chan string, 4)
	s := &UploadSweeper{
		Ops: LocalFS{}, TTL: 24 * time.Hour, Now: func() time.Time { return now.Load().(time.Time) },
		Volumes: func() []Volume { return []Volume{a, b} },
		Tick:    ticks, Logf: func(string, ...any) {}, OnSweep: func(uid string, n int) { swept <- uid },
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	for range 2 { // the first pass runs at start, without waiting an hour
		select {
		case <-swept:
		case <-time.After(5 * time.Second):
			t.Fatal("no initial sweep")
		}
	}
	if exists(pa) || exists(pb) {
		t.Fatal("both volumes must be swept")
	}
	late := upFile(t, a, "later", 0)
	now.Store(sweepNow.Add(25 * time.Hour))
	ticks <- time.Time{}
	for range 2 {
		select {
		case <-swept:
		case <-time.After(5 * time.Second):
			t.Fatal("no sweep after the tick")
		}
	}
	if exists(late) {
		t.Fatal("25h later the file is expired")
	}
	cancel()
	<-done
}

func TestUploadCallsSweepLazilyOncePerInterval(t *testing.T) {
	e := newEnv(t)
	// sweepAfter makes the server sweep on upload calls at most once per interval per volume, on its own clock
	clk := &fakeNow{t: sweepNow}
	srv := &Server{Ops: LocalFS{}, Volumes: func(uid string) (Volume, bool) { return e.v, uid == e.v.UID }, Tokens: e.sg, UploadTTL: 24 * time.Hour, SweepEvery: time.Hour, Now: clk.Now}
	old := upFile(t, e.v, "old", 30*time.Hour)
	srv.sweepLazily(e.v)
	if exists(old) {
		t.Fatal("the first upload call sweeps")
	}
	again := upFile(t, e.v, "again", 30*time.Hour)
	srv.sweepLazily(e.v)
	if !exists(again) {
		t.Fatal("a second call within the hour must not sweep again")
	}
	clk.advance(61 * time.Minute)
	srv.sweepLazily(e.v)
	if exists(again) {
		t.Fatal("after an hour it sweeps again")
	}
}

type fakeNow struct{ t time.Time }

func (f *fakeNow) Now() time.Time          { return f.t }
func (f *fakeNow) advance(d time.Duration) { f.t = f.t.Add(d) }
