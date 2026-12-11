package gateway

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"pvc-gateway/internal/agent"
	"pvc-gateway/internal/auth"
	"pvc-gateway/internal/coordinator"
	"pvc-gateway/internal/indexer"
)

const uploadTTL = 24 * time.Hour

// session is an upload in progress. The bytes live in the volume (.pvcgw-uploads/<id>), written by whichever Agent
// serves the next part; the gateway only remembers which parts arrived. Sessions are bound to user, PVC UID and PV UID.
// ponytail: the part set is in gateway memory, so a gateway restart forgets sessions (temp files stay until the volume
// is cleaned); upgrade: persist a manifest next to the temp file.
type session struct {
	mu                   sync.Mutex
	id, uid, pvUID, user string
	path                 string
	size, partSize       int64
	parts                map[int]bool
	last                 time.Time
	busy                 map[int]bool
	digests              map[int]partDigest
	closing, closed      bool
}

type partDigest struct {
	sum      string
	retained bool // an acknowledged or ambiguous attempt may have written this range
}

func (s *session) nparts() int {
	if s.size == 0 {
		return 1
	}
	return int((s.size + s.partSize - 1) / s.partSize)
}

type uploadOut struct {
	UploadID string `json:"uploadId"`
	Path     string `json:"path"`
	Size     int64  `json:"size"`
	PartSize int64  `json:"partSize"`
	Parts    []int  `json:"parts"`
}

func (s *Server) out(x *session) uploadOut {
	x.mu.Lock()
	parts := make([]int, 0, len(x.parts))
	for n := range x.parts {
		parts = append(parts, n)
	}
	x.mu.Unlock()
	slices.Sort(parts)
	return uploadOut{x.id, x.path, x.size, x.partSize, parts}
}

// notBound answers 409 for a PVC without a volume and reports whether it did. Upload calls check it before the session lookup,
// so an unbound PVC never reads as "no such upload".
func (s *Server) notBound(w http.ResponseWriter, p *pctx) bool {
	if !p.info.Unbound {
		return false
	}
	writeErr(w, coordinator.ErrNotBound)
	return true
}

var errNoSession = fmt.Errorf("upload session: %w", fs.ErrNotExist)

// session returns the caller's session, or errNoSession for any mismatch (unknown id, other user, other PVC or PV).
func (s *Server) session(r *http.Request, p *pctx) (*session, error) {
	s.umu.Lock()
	defer s.umu.Unlock()
	x := s.uploads[r.PathValue("id")]
	if x == nil || x.uid != p.info.UID || x.pvUID != p.info.PVUID || x.user != p.user.Name {
		return nil, errNoSession
	}
	return x, nil
}

func (s *Server) createUpload(w http.ResponseWriter, r *http.Request, p *pctx) {
	var body struct {
		Path     string `json:"path"`
		Size     int64  `json:"size"`
		PartSize int64  `json:"partSize"`
	}
	raw, err := readJSON(r, &body)
	if err != nil {
		writeErr(w, err)
		return
	}
	target, err := notRoot(body.Path)
	if err != nil {
		writeErr(w, err)
		return
	}
	if body.PartSize == 0 {
		body.PartSize = s.cfg.ChunkSize
	}
	if body.Size < 0 || body.PartSize < 0 || body.PartSize > s.cfg.MaxPartSize {
		writeErr(w, badReq(fmt.Sprintf("size must be >= 0 and partSize at most %d", s.cfg.MaxPartSize)))
		return
	}
	s.idempotent(w, r, p, raw, func(w http.ResponseWriter, r *http.Request) {
		err := s.live(r.Context(), p.info.UID, auth.PermRead, func(c *agent.Client, tok string, _ coordinator.Route) error {
			if _, err := c.Stat(r.Context(), p.info.UID, tok, target); err == nil {
				return fs.ErrExist
			} else if !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			parent, err := c.Stat(r.Context(), p.info.UID, tok, path.Dir(target))
			if err != nil {
				return err
			}
			if parent.Type != indexer.TypeDir {
				return agent.ErrInvalidPath
			}
			return nil
		})
		if err != nil {
			writeErr(w, err)
			return
		}
		var id [12]byte
		_, _ = rand.Read(id[:])
		x := &session{id: "up-" + hex.EncodeToString(id[:]), uid: p.info.UID, pvUID: p.info.PVUID, user: p.user.Name, path: target,
			size: body.Size, partSize: body.PartSize, parts: map[int]bool{}, last: s.cfg.Now()}
		s.umu.Lock()
		s.uploads[x.id] = x
		s.umu.Unlock()
		writeJSON(w, s.out(x))
	})
}

func (s *Server) getUpload(w http.ResponseWriter, r *http.Request, p *pctx) {
	if s.notBound(w, p) {
		return
	}
	x, err := s.session(r, p)
	if err != nil {
		writeErr(w, err)
		return
	}
	o := s.out(x)
	writeJSON(w, o)
}

// putPart streams the client's body straight into the Agent's request: no buffering, ContentLength set,
// so gateway memory does not depend on the part size. An upstream failure mid-part is retryable (503 route_changed).
func (s *Server) putPart(w http.ResponseWriter, r *http.Request, p *pctx) {
	if s.notBound(w, p) {
		return
	}
	x, err := s.session(r, p)
	if err != nil {
		writeErr(w, err)
		return
	}
	n, err := strconv.Atoi(r.PathValue("n"))
	if err != nil || n < 0 || n >= x.nparts() {
		writeErr(w, fmt.Errorf("%w: part %q is outside this upload", agent.ErrBadPart, r.PathValue("n")))
		return
	}
	size := min(x.partSize, x.size-int64(n)*x.partSize)
	if r.ContentLength != size {
		writeErr(w, fmt.Errorf("%w: part %d must be %d bytes (Content-Length)", agent.ErrBadPart, n, size))
		return
	}
	digest := strings.ToLower(r.Header.Get("X-Content-SHA256"))
	if digest == "" {
		writeErr(w, badReq("X-Content-SHA256 is required"))
		return
	}
	if !s.slots.acquire(p.info.UID) {
		writeErr(w, errTooMany)
		return
	}
	defer s.slots.release(p.info.UID)
	x.mu.Lock()
	if x.closed {
		x.mu.Unlock()
		writeErr(w, errNoSession)
		return
	}
	if x.closing || x.busy[n] {
		x.mu.Unlock()
		writeErr(w, errTooMany)
		return
	}
	binding := x.digests[n]
	if binding.sum != "" && binding.sum != digest {
		x.mu.Unlock()
		writeErr(w, fmt.Errorf("%w: part %d has a different SHA-256; start a new upload for changed content", agent.ErrBadPart, n))
		return
	}
	if x.busy == nil {
		x.busy = map[int]bool{}
		x.digests = map[int]partDigest{}
	}
	binding.sum = digest
	x.busy[n], x.digests[n] = true, binding
	x.last = s.cfg.Now()
	delete(x.parts, n) // until the Agent confirms, the part is not done; a failed rewrite may have damaged it
	x.mu.Unlock()
	err = s.live(r.Context(), p.info.UID, auth.PermWrite, func(c *agent.Client, tok string, _ coordinator.Route) error {
		return c.PutPart(r.Context(), p.info.UID, tok, x.id, n, int64(n)*x.partSize, size, digest, r.Body)
	})
	x.mu.Lock()
	delete(x.busy, n)
	x.last = s.cfg.Now()
	if err == nil {
		x.parts[n] = true
		binding.retained = true
	} else if !errors.Is(err, agent.ErrChecksum) && !errors.Is(err, agent.ErrBadPart) {
		binding.retained = true
	}
	if !binding.retained && err != nil {
		// Only a definitely rejected first attempt may release the digest. A
		// later bad retry cannot unpin an earlier, possibly still active writer.
		delete(x.digests, n)
	} else {
		x.digests[n] = binding
	}
	x.mu.Unlock()
	if err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) completeUpload(w http.ResponseWriter, r *http.Request, p *pctx) {
	if s.notBound(w, p) {
		return
	}
	x, err := s.session(r, p)
	if err != nil {
		writeErr(w, err)
		return
	}
	s.idempotent(w, r, p, nil, func(w http.ResponseWriter, r *http.Request) {
		x.mu.Lock()
		missing := x.nparts() - len(x.parts)
		if x.closed || x.closing || len(x.busy) > 0 || missing > 0 {
			x.mu.Unlock()
			writeErr(w, fmt.Errorf("%w: %d of %d parts missing", agent.ErrIncomplete, missing, x.nparts()))
			return
		}
		x.closing = true
		x.mu.Unlock()
		defer func() { x.mu.Lock(); x.closing = false; x.mu.Unlock() }()
		var res agent.UploadResult
		err := s.live(r.Context(), p.info.UID, auth.PermWrite, func(c *agent.Client, tok string, _ coordinator.Route) (err error) {
			res.Entry, res.SHA256, err = c.CompleteUpload(r.Context(), p.info.UID, tok, x.id, x.path, x.size)
			return
		})
		if err != nil {
			writeErr(w, err)
			return
		}
		x.mu.Lock()
		x.closed = true
		x.mu.Unlock()
		s.umu.Lock()
		delete(s.uploads, x.id)
		s.umu.Unlock()
		s.apply(p, indexer.Change{Type: indexer.ChangeCreated, Path: x.path, Entry: res.Entry})
		writeJSON(w, res)
	})
}

func (s *Server) abortUpload(w http.ResponseWriter, r *http.Request, p *pctx) {
	x, err := s.session(r, p)
	if err != nil {
		writeErr(w, err)
		return
	}
	x.mu.Lock()
	if x.closed || x.closing || len(x.busy) > 0 {
		x.mu.Unlock()
		writeErr(w, errTooMany)
		return
	}
	x.closing = true
	x.mu.Unlock()
	defer func() { x.mu.Lock(); x.closing = false; x.mu.Unlock() }()
	err = s.live(r.Context(), p.info.UID, auth.PermWrite, func(c *agent.Client, tok string, _ coordinator.Route) error {
		return c.AbortUpload(r.Context(), p.info.UID, tok, x.id)
	})
	if err != nil {
		writeErr(w, err)
		return
	}
	x.mu.Lock()
	x.closed = true
	x.mu.Unlock()
	s.umu.Lock()
	delete(s.uploads, x.id)
	s.umu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

// SweepUploads aborts sessions without a part for 24h. A session whose temp file cannot be removed (Agent unreachable)
// is dropped anyway and logged. ponytail: the orphaned temp file then stays in .pvcgw-uploads until someone removes it.
func (s *Server) SweepUploads(ctx context.Context) {
	now := s.cfg.Now()
	var dead []*session
	s.umu.Lock()
	sessions := make([]*session, 0, len(s.uploads))
	for _, x := range s.uploads {
		sessions = append(sessions, x)
	}
	s.umu.Unlock()
	for _, x := range sessions {
		x.mu.Lock()
		if !x.closed && !x.closing && len(x.busy) == 0 && now.Sub(x.last) >= uploadTTL {
			x.closed = true
			dead = append(dead, x)
		}
		x.mu.Unlock()
	}
	for _, x := range dead {
		s.umu.Lock()
		delete(s.uploads, x.id)
		s.umu.Unlock()
		err := s.live(ctx, x.uid, auth.PermWrite, func(c *agent.Client, tok string, _ coordinator.Route) error {
			return c.AbortUpload(ctx, x.uid, tok, x.id)
		})
		if err != nil {
			s.cfg.Logf("abort of expired upload %s on %s failed: %v", x.id, x.uid, err)
		}
	}
}

// putFile uploads a whole file of at most one part (ChunkSize) in one request: no session, no separate complete. Folder uploads of
// many small files spend their time in per-request round trips, so 3 requests per file become 1. Larger files must use the
// resumable chunked API. Same checks as a session: write permission, target must not exist, parent must exist, SHA-256 verified.
func (s *Server) putFile(w http.ResponseWriter, r *http.Request, p *pctx) {
	if s.notBound(w, p) {
		return
	}
	target, err := notRoot(r.URL.Query().Get("path"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if r.ContentLength < 0 {
		writeErr(w, badReq("Content-Length is required"))
		return
	}
	if r.ContentLength > s.cfg.ChunkSize {
		writeErr(w, fmt.Errorf("%w: files over %d bytes use the chunked upload API", errTooLarge, s.cfg.ChunkSize))
		return
	}
	digest := r.Header.Get("X-Content-SHA256")
	if digest == "" {
		writeErr(w, badReq("X-Content-SHA256 is required"))
		return
	}
	if !s.slots.acquire(p.info.UID) {
		writeErr(w, errTooMany)
		return
	}
	defer s.slots.release(p.info.UID)
	var res agent.PutFileResult
	err = s.live(r.Context(), p.info.UID, auth.PermWrite, func(c *agent.Client, tok string, _ coordinator.Route) (err error) {
		res, err = c.PutFile(r.Context(), p.info.UID, tok, target, r.ContentLength, digest, r.Body)
		return
	})
	if err != nil {
		writeErr(w, err)
		return
	}
	if !res.Existed {
		s.apply(p, indexer.Change{Type: indexer.ChangeCreated, Path: target, Entry: res.Entry})
	}
	writeJSON(w, res)
}
