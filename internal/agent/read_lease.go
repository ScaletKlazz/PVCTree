package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"pvc-gateway/internal/auth"
)

const ReadLeaseTTL = time.Minute
const readLeasePrefix = "pvctree-read-lease."
const maxReadLeases = 4096

type readLease struct {
	uid, path string
	gen       uint64
	secret    [sha256.Size]byte
	expires   time.Time
	ctx       context.Context
	cancel    context.CancelFunc
}

type readLeaseBody struct {
	Path   string `json:"path"`
	Secret string `json:"secret"`
}

func ReadLeaseToken(id, secret string) string { return readLeasePrefix + id + "." + secret }

func (s *Server) leaseNow() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Server) readLeaseRoutes(mux *http.ServeMux) {
	mux.HandleFunc("PUT /v1/volumes/{uid}/read-leases/{id}", s.guard(auth.PermRead, s.renewReadLease))
	mux.HandleFunc("DELETE /v1/volumes/{uid}/read-leases/{id}", s.guard(auth.PermRead, s.deleteReadLease))
}

// A renewable, file-scoped capability lets the destination agent issue ranges
// without receiving a long-lived volume-wide token or the signing key.
func (s *Server) renewReadLease(w http.ResponseWriter, r *http.Request, v Volume) {
	var b readLeaseBody
	raw, err := readBody(r, 8<<10)
	if err != nil {
		writeErr(w, err)
		return
	}
	if json.Unmarshal(raw, &b) != nil {
		writeErr(w, ErrBadRequest)
		return
	}
	id := r.PathValue("id")
	secret, err := hex.DecodeString(b.Secret)
	if !validID(id) || len(id) < 16 || err != nil || len(secret) != 32 {
		writeErr(w, ErrBadRequest)
		return
	}
	p, err := relPath(b.Path)
	if err != nil || p == "." || reserved(p) {
		writeErr(w, ErrInvalidPath)
		return
	}
	c, err := s.authorize(r, auth.PermRead)
	if err != nil {
		writeErr(w, err)
		return
	}
	hash := sha256.Sum256([]byte(b.Secret))
	now := s.leaseNow()
	s.mu.Lock()
	defer s.mu.Unlock()
	if c.Gen < s.fence[v.UID] || s.releasing[v.UID] {
		writeErr(w, ErrStaleRoute)
		return
	}
	for key, lease := range s.readLeases {
		if !now.Before(lease.expires) {
			lease.cancel()
			delete(s.readLeases, key)
		}
	}
	lease := s.readLeases[id]
	if lease != nil {
		if lease.uid != v.UID || lease.path != p || lease.gen != c.Gen || subtle.ConstantTimeCompare(lease.secret[:], hash[:]) != 1 {
			writeErr(w, ErrForbidden)
			return
		}
	} else {
		if len(s.readLeases) >= maxReadLeases {
			writeErr(w, fmt.Errorf("%w: read lease limit reached", ErrBadRequest))
			return
		}
		ctx, cancel := context.WithCancel(context.Background())
		lease = &readLease{uid: v.UID, path: p, gen: c.Gen, secret: hash, ctx: ctx, cancel: cancel}
		if s.readLeases == nil {
			s.readLeases = map[string]*readLease{}
		}
		s.readLeases[id] = lease
	}
	lease.expires = now.Add(ReadLeaseTTL)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) deleteReadLease(w http.ResponseWriter, r *http.Request, v Volume) {
	s.mu.Lock()
	if lease := s.readLeases[r.PathValue("id")]; lease != nil && lease.uid == v.UID {
		lease.cancel()
		delete(s.readLeases, r.PathValue("id"))
	}
	s.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) readLeaseAccess(r *http.Request, token, perm string) (auth.AgentClaims, context.Context, error) {
	var c auth.AgentClaims
	if perm != auth.PermRead || r.Pattern != "GET /v1/volumes/{uid}/content" {
		return c, nil, ErrForbidden
	}
	id, secret, ok := strings.Cut(strings.TrimPrefix(token, readLeasePrefix), ".")
	if !ok {
		return c, nil, ErrUnauthorized
	}
	hash := sha256.Sum256([]byte(secret))
	p, err := relPath(r.URL.Query().Get("path"))
	if err != nil {
		return c, nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	lease := s.readLeases[id]
	if lease == nil || subtle.ConstantTimeCompare(lease.secret[:], hash[:]) != 1 {
		return c, nil, ErrUnauthorized
	}
	if !s.leaseNow().Before(lease.expires) {
		lease.cancel()
		delete(s.readLeases, id)
		return c, nil, ErrUnauthorized
	}
	if lease.uid != r.PathValue("uid") || lease.path != p {
		return c, nil, ErrForbidden
	}
	return auth.AgentClaims{UID: lease.uid, Gen: lease.gen, Perm: auth.PermRead}, lease.ctx, nil
}

func (c *Client) RenewReadLease(ctx context.Context, uid, token, id, path, secret string) error {
	b, err := json.Marshal(readLeaseBody{Path: path, Secret: secret})
	if err != nil {
		return err
	}
	resp, err := c.do(ctx, "PUT", uid, token, "read-leases/"+url.PathEscape(id), nil, bytes.NewReader(b), int64(len(b)), http.Header{"Content-Type": {"application/json"}}, false)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

func (c *Client) DeleteReadLease(ctx context.Context, uid, token, id string) error {
	return c.call(ctx, "DELETE", uid, token, "read-leases/"+url.PathEscape(id), nil, nil)
}
