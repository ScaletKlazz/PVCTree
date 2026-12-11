package agent

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"io/fs"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"pvc-gateway/internal/auth"
	"pvc-gateway/internal/indexer"
)

func TestAllTransferEndpointsEnforceFence(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	old := e.tok(t, e.v.UID, auth.PermWrite, 1, time.Minute)
	must(t, e.c.Fence(ctx, e.v.UID, e.tok(t, e.v.UID, auth.PermFence, 2, time.Minute)))
	req := CopyRequest{SrcUID: e.v.UID, SrcPath: "/a", DstUID: e.v.UID, DstPath: "/b"}
	for name, start := range map[string]func() (*NDJSONStream, error){
		"copy": func() (*NDJSONStream, error) { return e.c.Copy(ctx, old, "", req) },
		"move": func() (*NDJSONStream, error) { return e.c.Move(ctx, old, "", req) },
		"pull": func() (*NDJSONStream, error) {
			return e.c.Pull(ctx, old, PullRequest{DstUID: e.v.UID, DstPath: "/b", SrcUID: "src", SrcPath: "/a", SrcAgent: "127.0.0.1:1", SrcToken: "unused"})
		},
		"chmod": func() (*NDJSONStream, error) {
			m := uint32(0o644)
			return e.c.ChmodStream(ctx, old, ChmodRequest{VolUID: e.v.UID, Paths: []string{"/a"}, Mode: &m})
		},
	} {
		t.Run(name, func(t *testing.T) {
			stream, err := start()
			if stream != nil {
				stream.Close()
			}
			isErr(t, err, ErrStaleRoute)
		})
	}
	_, err := e.c.Generation(ctx, e.v.UID, old)
	isErr(t, err, ErrForbidden)
	gen, err := e.c.Generation(ctx, e.v.UID, e.tok(t, e.v.UID, auth.PermFence, 0, time.Minute))
	must(t, err)
	if gen != 2 {
		t.Fatalf("generation = %d", gen)
	}
}

type cancelTransferOps struct {
	LocalFS
	entered chan struct{}
}

func (o *cancelTransferOps) block(ctx context.Context) error {
	o.entered <- struct{}{}
	<-ctx.Done()
	return ctx.Err()
}
func (o *cancelTransferOps) Scan(ctx context.Context, _ Volume, _ string, _ int, _ func([]indexer.Entry) error) error {
	return o.block(ctx)
}
func (o *cancelTransferOps) CopyLocalDetailed(ctx context.Context, _ Volume, _ string, _ Volume, _ string, _ Conflict, _ func(Progress) error) (TransferResult, error) {
	return TransferResult{}, o.block(ctx)
}
func (o *cancelTransferOps) MoveLocalDetailed(ctx context.Context, _ Volume, _ string, _ Volume, _ string, _ Conflict, _ func(Progress) error) (TransferResult, error) {
	return TransferResult{}, o.block(ctx)
}
func (o *cancelTransferOps) PullDetailed(ctx context.Context, _ Volume, _, _, _, _, _ string, _ Conflict, _ int64, _ func(Progress) error) (TransferResult, error) {
	return TransferResult{}, o.block(ctx)
}
func (o *cancelTransferOps) Chmod(ctx context.Context, _ Volume, _ []string, _ *ChmodSpec, _ func(Progress) error) (ChmodResult, error) {
	return ChmodResult{}, o.block(ctx)
}

func TestReleaseCancelsEveryConcurrentOperation(t *testing.T) {
	for _, kind := range []string{"scan", "copy-source", "move-source", "pull", "chmod"} {
		t.Run(kind, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			v := newVol(t, "src")
			sg := auth.Signer{Secret: []byte("0123456789abcdef")}
			ops := &cancelTransferOps{entered: make(chan struct{}, 4)}
			s := &Server{Ops: ops, Tokens: sg, Volumes: func(uid string) (Volume, bool) { v := v; v.UID = uid; return v, uid == "src" || uid == "dst" }}
			ts := httptest.NewServer(s.Handler())
			defer ts.Close()
			c := &Client{Base: ts.URL}
			token := func(uid, perm string) string {
				tok, err := sg.Sign(auth.AgentClaims{UID: uid, Perm: perm, Gen: 1, Exp: time.Now().Add(time.Minute).Unix()})
				must(t, err)
				return tok
			}
			read, write, dst := token("src", auth.PermRead), token("src", auth.PermWrite), token("dst", auth.PermWrite)
			done := make(chan error, 4)
			for range 4 {
				go func() {
					var st *NDJSONStream
					var err error
					req := CopyRequest{SrcUID: "src", SrcPath: "/a", DstUID: "dst", DstPath: "/b"}
					switch kind {
					case "scan":
						err = c.Scan(ctx, "src", read, "/", func([]indexer.Entry) error { return nil })
					case "copy-source":
						st, err = c.Copy(ctx, dst, read, req)
					case "move-source":
						st, err = c.Move(ctx, dst, write, req)
					case "pull":
						st, err = c.Pull(ctx, dst, PullRequest{SrcUID: "src", SrcPath: "/a", SrcAgent: "127.0.0.1:1", SrcToken: "unused", DstUID: "dst", DstPath: "/b"})
					case "chmod":
						mode := uint32(0o644)
						st, err = c.ChmodStream(ctx, write, ChmodRequest{VolUID: "src", Paths: []string{"/a"}, Mode: &mode})
					}
					if st != nil {
						_, err = st.Summary()
						st.Close()
					}
					done <- err
				}()
			}
			for range 4 {
				select {
				case <-ops.entered:
				case <-ctx.Done():
					t.Fatal("operations did not start")
				}
			}
			uid := "src"
			if kind == "pull" {
				uid = "dst"
			}
			s.mu.Lock()
			count := len(s.inflight[uid])
			s.mu.Unlock()
			if count != 4 {
				t.Fatalf("tracked %d of 4 requests", count)
			}
			must(t, c.Release(ctx, uid, token(uid, auth.PermFence)))
			for range 4 {
				select {
				case err := <-done:
					if err == nil {
						t.Fatal("released request succeeded")
					}
				case <-ctx.Done():
					t.Fatal("release missed a request")
				}
			}
		})
	}
}

func TestVerifySumPropagatesReadFailure(t *testing.T) {
	v := newVol(t, "v")
	r, err := os.OpenRoot(v.Path)
	must(t, err)
	defer r.Close()
	x := &xfer{dstVol: v, dstRoot: r}
	sum := sha256.Sum256(nil)
	if err := x.verifySum("missing", sum[:]); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing target was accepted: %v", err)
	}
	put(t, v, "bad", "unexpected")
	isErr(t, x.verifySum("bad", sum[:]), ErrChecksum)
	if _, err := os.Stat(filepath.Join(v.Path, "bad")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("mismatched copy survived")
	}
}

type gatedPartReader struct {
	entered, resume chan struct{}
	body            io.Reader
}

func (r *gatedPartReader) Read(p []byte) (int, error) {
	if r.entered != nil {
		close(r.entered)
		r.entered = nil
		<-r.resume
	}
	return r.body.Read(p)
}

func TestFailedLatePartCannotDamageCommittedFile(t *testing.T) {
	v := newVol(t, "v")
	l := LocalFS{}
	r := &gatedPartReader{entered: make(chan struct{}), resume: make(chan struct{}), body: strings.NewReader("EVIL")}
	entered := r.entered
	done := make(chan error, 1)
	go func() { done <- l.PutPart(v, "upload", 0, 4, r, shaHex("GOOD")) }()
	<-entered
	must(t, l.PutPart(v, "upload", 0, 4, strings.NewReader("GOOD"), shaHex("GOOD")))
	_, _, err := l.CompleteUpload(v, "upload", "/result", 4)
	must(t, err)
	close(r.resume)
	isErr(t, <-done, ErrChecksum)
	b, err := os.ReadFile(filepath.Join(v.Path, "result"))
	must(t, err)
	if string(b) != "GOOD" {
		t.Fatalf("late failed retry corrupted result: %q", b)
	}
}
