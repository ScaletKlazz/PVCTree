package agent

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"pvc-gateway/internal/auth"
)

func TestReadLeaseIsScopedRenewableAndRevocable(t *testing.T) {
	v := newVol(t, "uid-1")
	put(t, v, "source", "01234567")
	put(t, v, "other", "private")
	var seconds atomic.Int64
	seconds.Store(time.Now().Unix())
	now := func() time.Time { return time.Unix(seconds.Load(), 0) }
	sg := auth.Signer{Secret: []byte("0123456789abcdef"), Now: now}
	s := &Server{Ops: LocalFS{}, Tokens: sg, Now: now, Volumes: func(uid string) (Volume, bool) { return v, uid == v.UID }}
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()
	c := &Client{Base: ts.URL}
	token := func(perm string, gen uint64) string {
		tok, err := sg.Sign(auth.AgentClaims{UID: v.UID, Perm: perm, Gen: gen, Exp: now().Add(time.Minute).Unix()})
		must(t, err)
		return tok
	}
	id, key := "0123456789abcdef", strings.Repeat("ab", 32)
	lease := ReadLeaseToken(id, key)
	original := token(auth.PermRead, 1)
	must(t, c.RenewReadLease(t.Context(), v.UID, original, id, "/source", key))
	get := func(tok string) string {
		resp, err := c.Content(t.Context(), v.UID, tok, "/source", http.Header{"Range": {"bytes=4-7"}})
		must(t, err)
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		must(t, err)
		if resp.StatusCode != 206 {
			t.Fatalf("range: %d", resp.StatusCode)
		}
		return string(b)
	}
	if get(lease) != "4567" {
		t.Fatal("incorrect range")
	}
	_, err := c.Stat(t.Context(), v.UID, lease, "/source")
	isErr(t, err, ErrForbidden)
	_, err = c.Content(t.Context(), v.UID, lease, "/other", nil)
	isErr(t, err, ErrForbidden)
	_, err = c.Content(t.Context(), "uid-2", lease, "/source", nil)
	isErr(t, err, ErrForbidden)
	isErr(t, c.Mkdir(t.Context(), v.UID, lease, "/directory"), ErrForbidden)
	isErr(t, c.RenewReadLease(t.Context(), v.UID, lease, id, "/source", key), ErrForbidden)
	isErr(t, c.RenewReadLease(t.Context(), v.UID, original, id, "/other", key), ErrForbidden)
	seconds.Add(45)
	must(t, c.RenewReadLease(t.Context(), v.UID, token(auth.PermRead, 1), id, "/source", key))
	seconds.Add(30)
	_, err = c.Content(t.Context(), v.UID, original, "/source", nil)
	isErr(t, err, ErrUnauthorized)
	if get(lease) != "4567" {
		t.Fatal("renewed lease failed beyond original token expiration")
	}
	must(t, c.DeleteReadLease(t.Context(), v.UID, token(auth.PermRead, 1), id))
	_, err = c.Content(t.Context(), v.UID, lease, "/source", nil)
	isErr(t, err, ErrUnauthorized)
	must(t, c.RenewReadLease(t.Context(), v.UID, token(auth.PermRead, 1), id, "/source", key))
	seconds.Add(61)
	_, err = c.Content(t.Context(), v.UID, lease, "/source", nil)
	isErr(t, err, ErrUnauthorized)
	must(t, c.RenewReadLease(t.Context(), v.UID, token(auth.PermRead, 1), id, "/source", key))
	must(t, c.Fence(t.Context(), v.UID, token(auth.PermFence, 2)))
	_, err = c.Content(t.Context(), v.UID, lease, "/source", nil)
	isErr(t, err, ErrStaleRoute)
}

func TestReadLeaseRevocationCancelsActiveRead(t *testing.T) {
	v := newVol(t, "uid-1")
	sg := auth.Signer{Secret: []byte("0123456789abcdef")}
	s := &Server{Ops: blockOpen{}, Tokens: sg, Volumes: func(uid string) (Volume, bool) { return v, uid == v.UID }}
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()
	c := &Client{Base: ts.URL}
	tok, err := sg.Sign(auth.AgentClaims{UID: v.UID, Perm: auth.PermRead, Gen: 1, Exp: time.Now().Add(time.Minute).Unix()})
	must(t, err)
	id, key := "0123456789abcdef", strings.Repeat("ab", 32)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	must(t, c.RenewReadLease(ctx, v.UID, tok, id, "/source", key))
	done := make(chan error, 1)
	go func() {
		resp, err := c.Content(ctx, v.UID, ReadLeaseToken(id, key), "/source", nil)
		if err == nil {
			_, err = io.ReadAll(resp.Body)
			resp.Body.Close()
		}
		done <- err
	}()
	for {
		s.mu.Lock()
		active := len(s.inflight[v.UID])
		s.mu.Unlock()
		if active > 0 {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("read did not start")
		case <-time.After(time.Millisecond):
		}
	}
	must(t, c.DeleteReadLease(ctx, v.UID, tok, id))
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("revoked read succeeded")
		}
	case <-ctx.Done():
		t.Fatal("revoked read was not cancelled")
	}
}
