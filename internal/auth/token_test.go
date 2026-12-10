package auth

import (
	"errors"
	"testing"
	"time"
)

var secret = []byte("0123456789abcdef")

func TestSignVerify(t *testing.T) {
	now := time.Unix(1000, 0)
	s := Signer{Secret: secret, Now: func() time.Time { return now }}
	tok, err := s.Sign(AgentClaims{UID: "u1", Perm: PermWrite, Gen: 3, Exp: 1060})
	if err != nil {
		t.Fatal(err)
	}
	var c AgentClaims
	if err := s.Verify(tok, &c); err != nil || c.UID != "u1" || c.Perm != PermWrite || c.Gen != 3 {
		t.Fatalf("roundtrip: %v %+v", err, c)
	}

	bad := []byte(tok)
	bad[2] ^= 1
	if err := s.Verify(string(bad), &c); !errors.Is(err, ErrInvalid) {
		t.Fatalf("tampered: %v", err)
	}
	other := Signer{Secret: []byte("fedcba9876543210")}
	if err := other.Verify(tok, &c); !errors.Is(err, ErrInvalid) {
		t.Fatalf("wrong secret: %v", err)
	}
	now = time.Unix(1060, 0)
	if err := s.Verify(tok, &c); !errors.Is(err, ErrExpired) {
		t.Fatalf("expired: %v", err)
	}
}

func TestShortSecretFailsClosed(t *testing.T) {
	s := Signer{Secret: []byte("short")}
	if _, err := s.Sign(AgentClaims{Exp: 1 << 40}); err == nil {
		t.Fatal("sign with short secret must fail")
	}
	if err := s.Verify("a.b", &AgentClaims{}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("verify with short secret: %v", err)
	}
}

func TestAllows(t *testing.T) {
	cases := []struct {
		have, need string
		ok         bool
	}{
		{PermRead, PermRead, true}, {PermWrite, PermRead, true}, {PermRead, PermWrite, false},
		{PermWrite, PermWrite, true}, {PermFence, PermRead, false}, {PermWrite, PermFence, false},
		{PermFence, PermFence, true}, {"", PermRead, false},
	}
	for _, c := range cases {
		if Allows(c.have, c.need) != c.ok {
			t.Errorf("Allows(%q,%q) != %v", c.have, c.need, c.ok)
		}
	}
}

func TestReportPermIsSeparate(t *testing.T) { // T-AU-03 (node agent report token)
	if !Allows(PermReport, PermReport) || Allows(PermReport, PermRead) || Allows(PermWrite, PermReport) || Allows(PermRead, PermReport) {
		t.Fatal("report must be its own permission")
	}
}
