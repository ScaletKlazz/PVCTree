// Package auth signs and verifies short-lived Agent tokens (HMAC-SHA256).
package auth

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"strings"
	"sync"
	"time"
)

const (
	PermRead   = "read"
	PermWrite  = "write"  // implies read
	PermFence  = "fence"  // separate: may only fence
	PermReport = "report" // node agent -> gateway mount reports; UID is "node:<name>"
)

var (
	ErrInvalid = errors.New("auth: invalid token")
	ErrExpired = errors.New("auth: token expired")
)

const minSecret = 16

type AgentClaims struct {
	UID  string `json:"uid"`
	Perm string `json:"perm"`
	Gen  uint64 `json:"gen"` // route generation
	Exp  int64  `json:"exp"` // unix seconds
}

type Signer struct {
	Secret []byte
	Now    func() time.Time // nil: time.Now
}

// Allows reports whether permission have covers need.
func Allows(have, need string) bool {
	return have == need && have != "" || have == PermWrite && need == PermRead
}

// macs pools HMAC-SHA256 states per secret. Building one costs two SHA-256 states plus the padded key, and every agent call
// signs a token while every agent request verifies one. Secrets are few (the master, one derived per temporary agent), so the
// map stays small; a state is Reset before reuse and never crosses secrets.
var macs sync.Map // string(secret) -> *sync.Pool of hash.Hash

func macPool(secret []byte) *sync.Pool {
	if p, ok := macs.Load(string(secret)); ok {
		return p.(*sync.Pool)
	}
	key := bytes.Clone(secret)
	p, _ := macs.LoadOrStore(string(key), &sync.Pool{New: func() any { return hmac.New(sha256.New, key) }})
	return p.(*sync.Pool)
}

// MAC returns HMAC-SHA256(secret, data) using a pooled state; sum is appended to dst (nil is fine).
func MAC(dst, secret []byte, data ...string) []byte {
	p := macPool(secret)
	m := p.Get().(hash.Hash)
	m.Reset()
	for _, d := range data {
		m.Write([]byte(d))
	}
	out := m.Sum(dst)
	p.Put(m)
	return out
}

func (s Signer) mac(payload string) []byte { return MAC(nil, s.Secret, payload) }

var b64 = base64.RawURLEncoding

func (s Signer) Sign(c AgentClaims) (string, error) {
	if len(s.Secret) < minSecret {
		return "", fmt.Errorf("secret shorter than %d bytes: %w", minSecret, ErrInvalid)
	}
	j, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	p := b64.EncodeToString(j)
	return p + "." + b64.EncodeToString(s.mac(p)), nil
}

func (s Signer) Verify(tok string, out *AgentClaims) error {
	p, sig, ok := strings.Cut(tok, ".")
	if !ok || len(s.Secret) < minSecret {
		return ErrInvalid
	}
	got, err := b64.DecodeString(sig)
	if err != nil || !hmac.Equal(got, s.mac(p)) {
		return ErrInvalid
	}
	j, err := b64.DecodeString(p)
	if err != nil {
		return ErrInvalid
	}
	var c AgentClaims
	if json.Unmarshal(j, &c) != nil {
		return ErrInvalid
	}
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	if now().Unix() >= c.Exp {
		return ErrExpired
	}
	*out = c
	return nil
}
