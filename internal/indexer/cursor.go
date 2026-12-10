package indexer

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"strings"

	"pvc-gateway/internal/auth"
)

// cursor is opaque to clients: base64(JSON) + "." + HMAC-SHA256.
type cursor struct {
	Epoch string `json:"e"`
	UID   string `json:"u"`
	Gen   uint64 `json:"g"`
	Path  string `json:"p"`
	Rev   uint64 `json:"r"`
	Dir   bool   `json:"d"`
	Name  string `json:"n"`
	Scope string `json:"s"`
	Exp   int64  `json:"x"`
}

var b64 = base64.RawURLEncoding

func (ix *Indexer) sign(payload string) string {
	var sum [sha256.Size]byte
	return b64.EncodeToString(auth.MAC(sum[:0], ix.cfg.CursorSecret, payload))
}

func (ix *Indexer) encodeCursor(c cursor) string {
	b, _ := json.Marshal(c)
	p := b64.EncodeToString(b)
	return p + "." + ix.sign(p)
}

func (ix *Indexer) decodeCursor(s string) (cursor, error) {
	var c cursor
	p, sig, ok := strings.Cut(s, ".")
	if !ok || !hmac.Equal([]byte(sig), []byte(ix.sign(p))) {
		return c, ErrCursorInvalid
	}
	b, err := b64.DecodeString(p)
	if err != nil || json.Unmarshal(b, &c) != nil {
		return c, ErrCursorInvalid
	}
	return c, nil
}

func (ix *Indexer) checkCursor(c cursor, req QueryRequest, pvc *pvcIndex, p string, d *dirIndex) error {
	switch {
	case c.Scope != req.Scope || c.UID != pvc.key.PVCUID || c.Path != p:
		return ErrCursorInvalid
	case c.Epoch != ix.cfg.Epoch, ix.cfg.Now().Unix() > c.Exp, d == nil, d.rev != c.Rev, pvc.gen != c.Gen:
		return ErrCursorExpired
	}
	return nil
}
