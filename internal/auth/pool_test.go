package auth

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

// HMAC states are pooled per secret. A state must never cross secrets, and concurrent use must be safe.
func TestPooledMACIsKeyedBySecret(t *testing.T) {
	now := func() time.Time { return time.Unix(1_700_000_000, 0) }
	a := Signer{Secret: []byte("secret-A-0123456789"), Now: now}
	b := Signer{Secret: []byte("secret-B-0123456789"), Now: now}
	c := AgentClaims{UID: "u", Perm: PermRead, Gen: 1, Exp: 1_700_000_060}
	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for i := range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s, other := a, b
			if i%2 == 1 {
				s, other = b, a
			}
			for range 200 {
				tok, err := s.Sign(c)
				if err != nil {
					errs <- err
					return
				}
				var out AgentClaims
				if err := s.Verify(tok, &out); err != nil || out != c {
					errs <- fmt.Errorf("own secret: %v %+v", err, out)
					return
				}
				if err := other.Verify(tok, &out); !errors.Is(err, ErrInvalid) {
					errs <- fmt.Errorf("token verified with the other secret: %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

// The same secret in a fresh Signer value (the gateway builds one per call) shares the pooled states and gives the same MAC.
func TestPooledMACStableAcrossSignerValues(t *testing.T) {
	now := func() time.Time { return time.Unix(1_700_000_000, 0) }
	c := AgentClaims{UID: "u", Perm: PermWrite, Gen: 7, Exp: 1_700_000_060}
	t1, err := Signer{Secret: []byte("0123456789abcdef!"), Now: now}.Sign(c)
	if err != nil {
		t.Fatal(err)
	}
	t2, _ := Signer{Secret: []byte("0123456789abcdef!"), Now: now}.Sign(c)
	if t1 != t2 {
		t.Fatalf("same claims and secret must give the same token:\n%s\n%s", t1, t2)
	}
}
