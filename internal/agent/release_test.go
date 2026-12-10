package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"pvc-gateway/internal/auth"
	"pvc-gateway/internal/indexer"
)

func TestContentETagAndIfRange(t *testing.T) { // T-SW-04 (agent side: validators for gateway resume)
	e := newEnv(t)
	put(t, e.v, "f.bin", "0123456789")
	fi, err := os.Stat(filepath.Join(e.v.Path, "f.bin"))
	must(t, err)
	want := fmt.Sprintf(`"%d-%d"`, fi.Size(), fi.ModTime().UnixNano())
	r := e.tok(t, e.v.UID, auth.PermRead, 1, time.Minute)
	get := func(h http.Header) (*http.Response, string) {
		resp, err := e.c.Content(context.Background(), e.v.UID, r, "/f.bin", h)
		must(t, err)
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, string(b)
	}
	resp, _ := get(nil)
	if resp.Header.Get("ETag") != want || resp.Header.Get("Last-Modified") == "" || resp.Header.Get("Accept-Ranges") != "bytes" {
		t.Fatalf("validators: %v want ETag %s", resp.Header, want)
	}
	resp, body := get(http.Header{"Range": {"bytes=4-"}, "If-Range": {want}})
	if resp.StatusCode != 206 || body != "456789" {
		t.Fatalf("matching If-Range: %d %q", resp.StatusCode, body)
	}
	resp, body = get(http.Header{"Range": {"bytes=4-"}, "If-Range": {`"1-1"`}})
	if resp.StatusCode != 200 || body != "0123456789" {
		t.Fatalf("stale If-Range must give the whole file: %d %q", resp.StatusCode, body)
	}
}

// blockOps blocks Scan and file reads until the request is cancelled.
type blockOps struct {
	LocalFS
	started chan struct{}
	seen    chan error
}

func (b blockOps) Scan(ctx context.Context, _ Volume, _ string, _ int, _ func([]indexer.Entry) error) error {
	close(b.started)
	<-ctx.Done()
	b.seen <- ctx.Err()
	return ctx.Err()
}

type blockFile struct {
	once sync.Once
	ch   chan struct{}
	pos  int64
}

func (f *blockFile) Read([]byte) (int, error) { <-f.ch; return 0, io.ErrClosedPipe }
func (f *blockFile) Close() error             { f.once.Do(func() { close(f.ch) }); return nil }
func (f *blockFile) Seek(off int64, whence int) (int64, error) {
	if whence == io.SeekEnd {
		return 100, nil
	}
	return off, nil
}

type blockOpen struct{ LocalFS }

func (blockOpen) Open(Volume, string) (io.ReadSeekCloser, error) {
	return &blockFile{ch: make(chan struct{})}, nil
}

func TestReleaseCancelsInFlight(t *testing.T) { // T-SW-07
	v := newVol(t, "uid-1")
	sg := auth.Signer{Secret: []byte("0123456789abcdef")}
	ops := blockOps{started: make(chan struct{}), seen: make(chan error, 1)}
	released := make(chan string, 1)
	s := &Server{Ops: ops, Volumes: func(uid string) (Volume, bool) { return v, uid == v.UID }, Tokens: sg, OnRelease: func(uid string) { released <- uid }}
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	c := &Client{Base: ts.URL}
	tok := func(perm string) string {
		s, err := sg.Sign(auth.AgentClaims{UID: v.UID, Perm: perm, Gen: 1, Exp: time.Now().Add(time.Minute).Unix()})
		must(t, err)
		return s
	}
	scanErr := make(chan error, 1)
	go func() {
		scanErr <- c.Scan(context.Background(), v.UID, tok(auth.PermRead), "/", func([]indexer.Entry) error { return nil })
	}()
	<-ops.started
	isErr(t, c.Release(context.Background(), v.UID, tok(auth.PermWrite)), ErrForbidden)
	must(t, c.Release(context.Background(), v.UID, tok(auth.PermFence)))
	select {
	case err := <-ops.seen:
		isErr(t, err, context.Canceled)
	case <-time.After(10 * time.Second):
		t.Fatal("in-flight scan was not cancelled by release")
	}
	if err := <-scanErr; err == nil {
		t.Fatal("client scan must fail once its volume is released")
	}
	if uid := <-released; uid != v.UID {
		t.Fatalf("OnRelease(%q)", uid)
	}

	// a blocked file read is interrupted too
	s.Ops = blockOpen{}
	done := make(chan error, 1)
	go func() {
		resp, err := c.Content(context.Background(), v.UID, tok(auth.PermRead), "/x", nil)
		if err == nil {
			_, err = io.ReadAll(resp.Body)
			resp.Body.Close()
		}
		done <- err
	}()
	time.Sleep(200 * time.Millisecond) // let the request reach the blocked read (only delays the happy path)
	must(t, c.Release(context.Background(), v.UID, tok(auth.PermFence)))
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("content stream must fail after release")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("blocked content read was not interrupted by release")
	}
	// the volume is served again afterwards unless OnRelease took it away
	_, err := c.Stat(context.Background(), v.UID, tok(auth.PermRead), "/")
	if err != nil && errors.Is(err, ErrUnknownVolume) {
		t.Fatal("release must not forget the volume by itself")
	}
}

func TestWorkerPoolRelease(t *testing.T) { // T-SW-07
	p, _ := newPool(t)
	p.Timeout = 10 * time.Second
	v := newVol(t, "u1")
	_, err := p.Stat(v, "/")
	must(t, err)
	pid := p.pid(v.UID)
	res := make(chan error, 1)
	go func() { _, err := p.Stat(v, "/hang"); res <- err }()
	time.Sleep(200 * time.Millisecond)
	p.Release(v.UID)
	select {
	case err := <-res:
		if err == nil || errors.Is(err, ErrTimeout) {
			t.Fatalf("in-flight call must fail with a release error, got %v", err)
		}
		isErr(t, err, ErrReleased)
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight call not interrupted")
	}
	if p.pid(v.UID) != 0 {
		t.Fatal("worker must be gone")
	}
	if _, err := p.Stat(v, "/"); err != nil { // not quarantined: a later mount may serve again
		t.Fatalf("fresh worker after release: %v", err)
	}
	if p.pid(v.UID) == pid {
		t.Fatal("expected a new worker process")
	}
	deadline := time.Now().Add(5 * time.Second)
	for p.Stuck() != 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if p.Stuck() != 0 {
		t.Fatal("released worker not reaped")
	}
}
