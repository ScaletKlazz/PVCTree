package agent

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"pvc-gateway/internal/auth"
)

type xferEnv struct {
	c    *Client
	sg   auth.Signer
	vols []Volume
}

func newXfer(t *testing.T, n int) (*xferEnv, func()) {
	t.Helper()
	sg := auth.Signer{Secret: []byte("0123456789abcdef")}
	var vols []Volume
	byUID := map[string]Volume{}
	for i := range n {
		v := newVol(t, "uid-"+itoa(i))
		vols = append(vols, v)
		byUID[v.UID] = v
	}
	s := &Server{Ops: LocalFS{}, Volumes: func(uid string) (Volume, bool) { v, ok := byUID[uid]; return v, ok }, Tokens: sg}
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	e := &xferEnv{c: &Client{Base: ts.URL}, sg: sg, vols: vols}
	return e, ts.Close
}

func (e *xferEnv) tok(t *testing.T, uid, perm string) string {
	t.Helper()
	s, err := e.sg.Sign(auth.AgentClaims{UID: uid, Perm: perm, Gen: 1, Exp: time.Now().Add(time.Minute).Unix()})
	must(t, err)
	return s
}

// events reads an NDJSON progress stream.
func events(t *testing.T, s *NDJSONStream) (out []Progress) {
	t.Helper()
	for {
		var p Progress
		ok, err := s.Next(&p)
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			return
		}
		out = append(out, p)
	}
}

func TestHTTPCopyStreamsProgress(t *testing.T) {
	e, done := newXfer(t, 2)
	defer done()
	put(t, e.vols[0], "d/a.txt", strings.Repeat("a", 3000))
	put(t, e.vols[0], "d/b.txt", "b")
	st, err := e.c.Copy(context.Background(), e.tok(t, e.vols[1].UID, auth.PermWrite), e.tok(t, e.vols[0].UID, auth.PermRead), CopyRequest{
		SrcUID: e.vols[0].UID, SrcPath: "/d", DstUID: e.vols[1].UID, DstPath: "/e", Conflict: ConflictRename})
	must(t, err)
	defer st.Close()
	var files int
	var last Progress
	for _, p := range events(t, st) {
		last = p
		if p.FileDone {
			files++
		}
		if p.Err != nil {
			t.Fatalf("%+v", p)
		}
	}
	if files != 2 || last.Files != 2 {
		t.Fatalf("files=%d last=%+v", files, last)
	}
	if readAll(t, e.vols[1], "e/a.txt") != strings.Repeat("a", 3000) {
		t.Fatal("content")
	}
	// the final line carries the summary
	sum, ok, err := st.Result()
	must(t, err)
	if !ok || sum.Files != 2 || sum.Bytes != 3001 || sum.Path != "/e" {
		t.Fatalf("%+v %v", sum, ok)
	}
}

func TestHTTPMoveSameVolume(t *testing.T) {
	e, done := newXfer(t, 1)
	defer done()
	put(t, e.vols[0], "a.txt", "x")
	st, err := e.c.Move(context.Background(), e.tok(t, e.vols[0].UID, auth.PermWrite), "", MoveRequest{
		SrcUID: e.vols[0].UID, SrcPath: "/a.txt", DstUID: e.vols[0].UID, DstPath: "/b.txt", Conflict: ConflictOverwrite})
	must(t, err)
	defer st.Close()
	sum, ok, err := st.Result()
	must(t, err)
	if !ok || sum.Path != "/b.txt" || readAll(t, e.vols[0], "b.txt") != "x" {
		t.Fatalf("%+v", sum)
	}
}

func TestHTTPTransferAuthAndErrors(t *testing.T) {
	e, done := newXfer(t, 2)
	defer done()
	put(t, e.vols[0], "a.txt", "x")
	put(t, e.vols[1], "blocked.txt", "y")
	ctx := context.Background()
	A, B := e.vols[0].UID, e.vols[1].UID
	rd, wr := func(u string) string { return e.tok(t, u, auth.PermRead) }, func(u string) string { return e.tok(t, u, auth.PermWrite) }
	req := func(dst string, c Conflict) CopyRequest {
		return CopyRequest{SrcUID: A, SrcPath: "/a.txt", DstUID: B, DstPath: dst, Conflict: c}
	}
	// copy across volumes: write on the destination (bearer) + read on the source (X-Source-Token)
	_, err := e.c.Copy(ctx, wr(B), rd(A), req("/z.txt", ""))
	must(t, err)
	// a read token never authorises writing the destination
	_, err = e.c.Copy(ctx, rd(B), rd(A), req("/w.txt", ""))
	isErr(t, err, ErrForbidden)
	// a token for the source volume is not a token for the destination
	_, err = e.c.Copy(ctx, wr(A), rd(A), req("/w.txt", ""))
	isErr(t, err, ErrForbidden)
	// the source token is required across volumes
	_, err = e.c.Copy(ctx, wr(B), "", req("/w.txt", ""))
	isErr(t, err, ErrUnauthorized)
	// moving needs write on the source too
	_, err = e.c.Move(ctx, wr(B), rd(A), req("/w.txt", ""))
	isErr(t, err, ErrForbidden)
	// bad paths and policies are plain HTTP errors, before any streaming
	_, err = e.c.Copy(ctx, wr(B), rd(A), req("/", ""))
	isErr(t, err, ErrInvalidPath)
	_, err = e.c.Copy(ctx, wr(B), rd(A), req("/x", "bogus"))
	isErr(t, err, ErrInvalidPath)
	_, err = e.c.Copy(ctx, "bad", rd(A), req("/x", ""))
	isErr(t, err, ErrUnauthorized)
	// the source volume is not served here
	_, err = e.c.Copy(ctx, wr(B), rd("other"), CopyRequest{SrcUID: "other", SrcPath: "/a.txt", DstUID: B, DstPath: "/x"})
	isErr(t, err, ErrUnknownVolume)
}

func TestHTTPPull(t *testing.T) { // destination agent pulls from a source agent
	src, doneSrc := newXfer(t, 1)
	defer doneSrc()
	dst, doneDst := newXfer(t, 1)
	defer doneDst()
	put(t, src.vols[0], "big.bin", strings.Repeat("z", 9000))
	st, err := dst.c.Pull(context.Background(), dst.tok(t, dst.vols[0].UID, auth.PermWrite), PullRequest{
		SrcUID: src.vols[0].UID, SrcPath: "/big.bin", SrcAgent: strings.TrimPrefix(src.c.Base, "http://"),
		SrcToken: src.tok(t, src.vols[0].UID, auth.PermRead), DstUID: dst.vols[0].UID, DstPath: "/pulled.bin", Conflict: ConflictRename})
	must(t, err)
	defer st.Close()
	sum, ok, err := st.Result()
	must(t, err)
	if !ok || sum.Bytes != 9000 || readAll(t, dst.vols[0], "pulled.bin") != strings.Repeat("z", 9000) {
		t.Fatalf("%+v", sum)
	}
	// a bad source token is the source's answer
	_, err = dst.c.Pull(context.Background(), dst.tok(t, dst.vols[0].UID, auth.PermWrite), PullRequest{
		SrcUID: src.vols[0].UID, SrcPath: "/big.bin", SrcAgent: strings.TrimPrefix(src.c.Base, "http://"), SrcToken: "nope", DstUID: dst.vols[0].UID, DstPath: "/q.bin"})
	isErr(t, err, ErrUnauthorized)
}

func TestHTTPChmod(t *testing.T) {
	e, done := newXfer(t, 1)
	defer done()
	put(t, e.vols[0], "d/a.txt", "x")
	mode := uint32(0o600)
	res, err := e.c.Chmod(context.Background(), e.tok(t, e.vols[0].UID, auth.PermWrite), ChmodRequest{VolUID: e.vols[0].UID, Paths: []string{"/d/a.txt"}, Mode: &mode})
	must(t, err)
	if res.Files != 1 {
		t.Fatalf("%+v", res)
	}
	setuid := uint32(0o4755)
	_, err = e.c.Chmod(context.Background(), e.tok(t, e.vols[0].UID, auth.PermWrite), ChmodRequest{VolUID: e.vols[0].UID, Paths: []string{"/d/a.txt"}, Mode: &setuid})
	isErr(t, err, ErrInvalidMode)
	// recursive is a stream
	must(t, os.MkdirAll(filepath.Join(e.vols[0].Path, "d", "sub"), 0o755))
	must(t, os.WriteFile(filepath.Join(e.vols[0].Path, "d", "sub", "b.txt"), []byte("y"), 0o644))
	restoreTestDirAccess(t, e.vols[0], "d", "d/sub")
	st, err := e.c.ChmodStream(context.Background(), e.tok(t, e.vols[0].UID, auth.PermWrite), ChmodRequest{VolUID: e.vols[0].UID, Paths: []string{"/d"}, Mode: &mode, Recursive: true})
	must(t, err)
	defer st.Close()
	sum, ok, err := st.Result()
	must(t, err)
	if !ok || sum.Files != 4 {
		t.Fatalf("%+v", sum)
	}
}

func TestHTTPTransferCancelByClosingTheRequest(t *testing.T) {
	e, done := newXfer(t, 2)
	defer done()
	for i := range 20 {
		put(t, e.vols[0], "d/f"+itoa(i), strings.Repeat("x", 50000))
	}
	ctx, cancel := context.WithCancel(context.Background())
	st, err := e.c.Copy(ctx, e.tok(t, e.vols[1].UID, auth.PermWrite), e.tok(t, e.vols[0].UID, auth.PermRead), CopyRequest{SrcUID: e.vols[0].UID, SrcPath: "/d", DstUID: e.vols[1].UID, DstPath: "/e"})
	must(t, err)
	var p Progress
	_, err = st.Next(&p) // the first event: the transfer has started
	must(t, err)
	cancel() // the gateway aborted the job: the agent must stop
	st.Close()
	deadline := time.Now().Add(10 * time.Second)
	for {
		n := 0
		ents, _ := os.ReadDir(filepath.Join(e.vols[1].Path, "e"))
		n = len(ents)
		if n < 20 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the agent kept copying after the request was cancelled: %d files", n)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
