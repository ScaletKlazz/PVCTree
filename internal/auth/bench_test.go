package auth

import (
	"testing"
	"time"
)

// Every gateway -> agent call signs a token and every agent request verifies one (per 1 MiB part, per scan, per stat).

func benchSigner() Signer {
	now := time.Unix(1_700_000_000, 0)
	return Signer{Secret: []byte("0123456789abcdef-bench"), Now: func() time.Time { return now }}
}

func BenchmarkSign(b *testing.B) {
	s := benchSigner()
	c := AgentClaims{UID: "6f1c2a4e-0b7d-4a8e-9c3f-1a2b3c4d5e6f", Perm: PermWrite, Gen: 42, Exp: 1_700_000_060}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := s.Sign(c); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkVerify(b *testing.B) {
	s := benchSigner()
	tok, err := s.Sign(AgentClaims{UID: "6f1c2a4e-0b7d-4a8e-9c3f-1a2b3c4d5e6f", Perm: PermWrite, Gen: 42, Exp: 1_700_000_060})
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		var c AgentClaims
		if err := s.Verify(tok, &c); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkAllows(b *testing.B) {
	for b.Loop() {
		_ = Allows(PermWrite, PermRead)
	}
}
