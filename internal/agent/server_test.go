package agent

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"pvc-gateway/internal/auth"
	"pvc-gateway/internal/indexer"
)

type env struct {
	c   *Client
	url string
	sg  auth.Signer
	v   Volume
}

func newEnv(t *testing.T) env {
	v := newVol(t, "uid-1")
	sg := auth.Signer{Secret: []byte("0123456789abcdef")}
	s := &Server{Ops: LocalFS{}, Volumes: func(uid string) (Volume, bool) { return v, uid == v.UID }, Tokens: sg, ScanBatch: 100}
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return env{c: &Client{Base: ts.URL}, url: ts.URL, sg: sg, v: v}
}

func (e env) tok(t *testing.T, uid, perm string, gen uint64, ttl time.Duration) string {
	t.Helper()
	s, err := e.sg.Sign(auth.AgentClaims{UID: uid, Perm: perm, Gen: gen, Exp: time.Now().Add(ttl).Unix()})
	must(t, err)
	return s
}

func TestServerScanStatAndErrors(t *testing.T) {
	e := newEnv(t)
	for i := range 250 {
		put(t, e.v, "d/f"+itoa(i), "x")
	}
	r := e.tok(t, e.v.UID, auth.PermRead, 1, time.Minute)
	ctx := context.Background()
	n, batches := 0, 0
	must(t, e.c.Scan(ctx, e.v.UID, r, "/d", func(es []indexer.Entry) error { n += len(es); batches++; return nil }))
	if n != 250 || batches != 3 {
		t.Fatalf("scan: %d entries in %d batches", n, batches)
	}
	if st, err := e.c.Stat(ctx, e.v.UID, r, "/d/f7"); err != nil || st.Name != "f7" || st.Size != 1 {
		t.Fatalf("stat: %+v %v", st, err)
	}
	_, err := e.c.Stat(ctx, e.v.UID, r, "/missing")
	isErr(t, err, fs.ErrNotExist)
	isErr(t, e.c.Scan(ctx, e.v.UID, r, "/missing", func([]indexer.Entry) error { return nil }), fs.ErrNotExist)
	_, err = e.c.Stat(ctx, e.v.UID, r, "/a/../../x")
	isErr(t, err, ErrInvalidPath)
	_, err = e.c.Stat(ctx, "uid-x", e.tok(t, "uid-x", auth.PermRead, 1, time.Minute), "/")
	isErr(t, err, ErrUnknownVolume)

	stop := errors.New("stop")
	isErr(t, e.c.Scan(ctx, e.v.UID, r, "/d", func([]indexer.Entry) error { return stop }), stop)
}

func TestServerWriteOps(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	w := e.tok(t, e.v.UID, auth.PermWrite, 1, time.Minute)
	must(t, e.c.Mkdir(ctx, e.v.UID, w, "/a"))
	isErr(t, e.c.Mkdir(ctx, e.v.UID, w, "/a"), fs.ErrExist)
	must(t, e.c.Rename(ctx, e.v.UID, w, "/a", "/b"))
	must(t, e.c.Remove(ctx, e.v.UID, w, "/b", false))
}

func TestServerAuth(t *testing.T) { // T-AU-03
	e := newEnv(t)
	ctx := context.Background()
	resp, err := http.Get(e.url + "/v1/volumes/uid-1/stat?path=/")
	must(t, err)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no token: %d", resp.StatusCode)
	}
	_, err = e.c.Stat(ctx, e.v.UID, e.tok(t, "uid-2", auth.PermRead, 1, time.Minute), "/")
	isErr(t, err, ErrForbidden)
	isErr(t, e.c.Mkdir(ctx, e.v.UID, e.tok(t, e.v.UID, auth.PermRead, 1, time.Minute), "/x"), ErrForbidden)
	_, err = e.c.Stat(ctx, e.v.UID, e.tok(t, e.v.UID, auth.PermRead, 1, -time.Minute), "/")
	isErr(t, err, ErrUnauthorized)
	_, err = e.c.Stat(ctx, e.v.UID, e.tok(t, e.v.UID, auth.PermFence, 5, time.Minute), "/")
	isErr(t, err, ErrForbidden)

	must(t, e.c.Fence(ctx, e.v.UID, e.tok(t, e.v.UID, auth.PermFence, 5, time.Minute)))
	isErr(t, e.c.Mkdir(ctx, e.v.UID, e.tok(t, e.v.UID, auth.PermWrite, 4, time.Minute), "/x"), ErrStaleRoute)
	_, err = e.c.Stat(ctx, e.v.UID, e.tok(t, e.v.UID, auth.PermRead, 4, time.Minute), "/")
	isErr(t, err, ErrStaleRoute)
	must(t, e.c.Mkdir(ctx, e.v.UID, e.tok(t, e.v.UID, auth.PermWrite, 5, time.Minute), "/x"))
	isErr(t, e.c.Fence(ctx, e.v.UID, e.tok(t, e.v.UID, auth.PermFence, 3, time.Minute)), ErrStaleRoute)
}

func TestServerContentRange(t *testing.T) { // T-AG-01 / T-GW-05 (agent side)
	e := newEnv(t)
	put(t, e.v, "f.bin", "0123456789")
	req, _ := http.NewRequest("GET", e.url+"/v1/volumes/uid-1/content?path=/f.bin", nil)
	req.Header.Set("Authorization", "Bearer "+e.tok(t, e.v.UID, auth.PermRead, 1, time.Minute))
	req.Header.Set("Range", "bytes=2-4")
	resp, err := http.DefaultClient.Do(req)
	must(t, err)
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusPartialContent || string(b) != "234" {
		t.Fatalf("range: %d %q", resp.StatusCode, b)
	}
}
