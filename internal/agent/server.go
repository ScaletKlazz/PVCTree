package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"pvc-gateway/internal/auth"
	"pvc-gateway/internal/indexer"
)

// Server exposes Ops over HTTP under /v1/volumes/{uid}/.
type Server struct {
	Ops       Ops
	Volumes   func(uid string) (Volume, bool)
	Tokens    auth.Signer
	ScanBatch int

	// OnRelease runs after Release cancelled the volume's in-flight requests; the node agent uses it to
	// kill the volume's worker and stop serving it until the next mount report re-adds it.
	OnRelease func(uid string)

	// UploadTTL: upload temp files not written to for this long are deleted, lazily from upload calls (at most once per SweepEvery
	// per volume, default 1h). 0 = never. Now is the clock for that (default time.Now).
	UploadTTL  time.Duration
	SweepEvery time.Duration
	Now        func() time.Time
	sweep      lazySweep

	mu         sync.Mutex
	fence      map[string]uint64 // uid -> minimum accepted route generation (monotonic)
	inflight   map[string]map[*bool]context.CancelFunc
	releasing  map[string]bool
	readLeases map[string]*readLease
}

// scanLine is one NDJSON line of a scan stream. The stream is complete only after a line with Done.
type scanLine struct {
	Entries []indexer.Entry `json:"entries,omitempty"`
	Done    bool            `json:"done,omitempty"`
	Error   *wireErr        `json:"error,omitempty"`
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	route := func(pattern, perm string, h func(http.ResponseWriter, *http.Request, Volume)) {
		mux.HandleFunc(pattern, s.guard(perm, h))
	}
	route("GET /v1/volumes/{uid}/stat", auth.PermRead, s.stat)
	route("GET /v1/volumes/{uid}/scan", auth.PermRead, s.scan)
	route("GET /v1/volumes/{uid}/content", auth.PermRead, s.content)
	route("POST /v1/volumes/{uid}/mkdirs", auth.PermWrite, func(w http.ResponseWriter, r *http.Request, v Volume) {
		var b struct {
			Paths []string `json:"paths"`
		}
		raw, err := readBody(r, 1<<20)
		if err == nil && json.Unmarshal(raw, &b) != nil {
			err = fmt.Errorf("%w: body must be {\"paths\": [...]}", ErrBadRequest)
		}
		if err != nil {
			writeErr(w, err)
			return
		}
		res, err := s.Ops.Mkdirs(r.Context(), v, b.Paths)
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, res)
	})
	route("POST /v1/volumes/{uid}/mkdir", auth.PermWrite, func(w http.ResponseWriter, r *http.Request, v Volume) {
		done(w, s.Ops.Mkdir(v, r.URL.Query().Get("path")))
	})
	route("POST /v1/volumes/{uid}/rename", auth.PermWrite, func(w http.ResponseWriter, r *http.Request, v Volume) {
		q := r.URL.Query()
		done(w, s.Ops.Rename(v, q.Get("from"), q.Get("to")))
	})
	route("POST /v1/volumes/{uid}/remove", auth.PermWrite, func(w http.ResponseWriter, r *http.Request, v Volume) {
		q := r.URL.Query()
		done(w, s.Ops.Remove(v, q.Get("path"), q.Get("recursive") == "true"))
	})
	route("PUT /v1/volumes/{uid}/uploads/{id}/parts/{n}", auth.PermWrite, func(w http.ResponseWriter, r *http.Request, v Volume) {
		q := r.URL.Query()
		off, err1 := strconv.ParseInt(q.Get("offset"), 10, 64)
		size, err2 := strconv.ParseInt(q.Get("size"), 10, 64)
		if err1 != nil || err2 != nil {
			writeErr(w, fmt.Errorf("%w: offset and size are required integers", ErrBadPart))
			return
		}
		s.sweepLazily(v)
		done(w, s.Ops.PutPart(v, r.PathValue("id"), off, size, r.Body, r.Header.Get("X-Content-SHA256")))
	})
	route("POST /v1/volumes/{uid}/uploads/{id}/complete", auth.PermWrite, func(w http.ResponseWriter, r *http.Request, v Volume) {
		q := r.URL.Query()
		size, err := strconv.ParseInt(q.Get("size"), 10, 64)
		if err != nil {
			writeErr(w, fmt.Errorf("%w: size is a required integer", ErrBadPart))
			return
		}
		e, sum, err := s.Ops.CompleteUpload(v, r.PathValue("id"), q.Get("path"), size)
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, UploadResult{Entry: e, SHA256: sum})
	})
	route("PUT /v1/volumes/{uid}/file", auth.PermWrite, func(w http.ResponseWriter, r *http.Request, v Volume) {
		q := r.URL.Query()
		size, err := strconv.ParseInt(q.Get("size"), 10, 64)
		if err != nil || size < 0 {
			writeErr(w, fmt.Errorf("%w: size is a required integer", ErrBadPart))
			return
		}
		res, err := s.Ops.PutFile(v, q.Get("path"), size, r.Body, r.Header.Get("X-Content-SHA256"))
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, res)
	})
	route("DELETE /v1/volumes/{uid}/uploads/{id}", auth.PermWrite, func(w http.ResponseWriter, r *http.Request, v Volume) {
		done(w, s.Ops.AbortUpload(v, r.PathValue("id")))
	})
	s.xferRoutes(mux)
	s.readLeaseRoutes(mux)
	mux.HandleFunc("GET /v1/volumes/{uid}/fence", s.generationHandler)
	mux.HandleFunc("POST /v1/volumes/{uid}/fence", s.fenceHandler)
	mux.HandleFunc("POST /v1/volumes/{uid}/release", s.releaseHandler)
	return mux
}

// readBody reads at most limit bytes of the request body.
func readBody(r *http.Request, limit int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("%w: cannot read the request body", ErrBadRequest)
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("%w: request body too large", ErrBadRequest)
	}
	return b, nil
}

func writeErr(w http.ResponseWriter, err error) {
	we := toWire(err)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(we.status())
	_ = json.NewEncoder(w).Encode(we)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func done(w http.ResponseWriter, err error) {
	if err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// authorize checks the signed token, UID binding and permission. begin enforces the generation.
func (s *Server) authorize(r *http.Request, perm string) (auth.AgentClaims, error) {
	var c auth.AgentClaims
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || s.Tokens.Verify(tok, &c) != nil {
		return c, ErrUnauthorized
	}
	if c.UID != r.PathValue("uid") || !auth.Allows(c.Perm, perm) {
		return c, ErrForbidden
	}
	return c, nil
}

func (s *Server) guard(perm string, h func(http.ResponseWriter, *http.Request, Volume)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var c auth.AgentClaims
		var err error
		parent := r.Context()
		tok, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if strings.HasPrefix(tok, readLeasePrefix) {
			var leaseCtx context.Context
			c, leaseCtx, err = s.readLeaseAccess(r, tok, perm)
			if err == nil {
				var cancel context.CancelFunc
				parent, cancel = context.WithCancel(parent)
				stop := context.AfterFunc(leaseCtx, cancel)
				defer func() { stop(); cancel() }()
			}
		} else {
			c, err = s.authorize(r, perm)
		}
		if err != nil {
			writeErr(w, err)
			return
		}
		ctx, v, finish, err := s.begin(parent, c)
		if err != nil {
			writeErr(w, err)
			return
		}
		defer finish()
		stop := context.AfterFunc(ctx, func() { _ = r.Body.Close() })
		defer stop()
		h(w, r.WithContext(ctx), v)
	}
}

// begin checks the fence and registers cancellation under the same lock as release.
func (s *Server) begin(parent context.Context, c auth.AgentClaims) (context.Context, Volume, func(), error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := parent.Err(); err != nil {
		return nil, Volume{}, nil, err
	}
	if c.Gen < s.fence[c.UID] {
		return nil, Volume{}, nil, ErrStaleRoute
	}
	if s.releasing[c.UID] {
		return nil, Volume{}, nil, ErrReleased
	}
	v, ok := s.Volumes(c.UID)
	if !ok {
		return nil, Volume{}, nil, ErrUnknownVolume
	}
	if s.fence == nil {
		s.fence = map[string]uint64{}
	}
	s.fence[c.UID] = c.Gen
	ctx, cancel := context.WithCancel(parent)
	untrack := s.trackLocked(c.UID, cancel)
	return ctx, v, func() { cancel(); untrack() }, nil
}

// generationHandler permits a restarted gateway to discover the surviving
// agent's high-water mark. Only control tokens may query it, regardless of Gen.
func (s *Server) generationHandler(w http.ResponseWriter, r *http.Request) {
	c, err := s.authorize(r, auth.PermFence)
	if err != nil {
		writeErr(w, err)
		return
	}
	s.mu.Lock()
	gen := s.fence[c.UID]
	s.mu.Unlock()
	writeJSON(w, struct {
		Gen uint64 `json:"gen"`
	}{gen})
}

func (s *Server) fenceHandler(w http.ResponseWriter, r *http.Request) {
	c, err := s.authorize(r, auth.PermFence)
	if err != nil {
		writeErr(w, err)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if c.Gen < s.fence[c.UID] {
		writeErr(w, ErrStaleRoute)
		return
	}
	if s.fence == nil {
		s.fence = map[string]uint64{}
	}
	s.fence[c.UID] = c.Gen
	w.WriteHeader(http.StatusNoContent)
}

// trackLocked registers a cancel func under mu and returns its unregister func.
func (s *Server) trackLocked(uid string, cancel context.CancelFunc) func() {
	// Non-zero-sized keys: distinct zero-sized allocations may share an address.
	k := new(bool)
	if s.inflight == nil {
		s.inflight = map[string]map[*bool]context.CancelFunc{}
	}
	if s.inflight[uid] == nil {
		s.inflight[uid] = map[*bool]context.CancelFunc{}
	}
	s.inflight[uid][k] = cancel
	return func() {
		s.mu.Lock()
		delete(s.inflight[uid], k)
		if len(s.inflight[uid]) == 0 {
			delete(s.inflight, uid)
		}
		s.mu.Unlock()
	}
}

// releaseHandler cancels every in-flight request of the volume, then runs OnRelease. It takes a fence-class
// token without the generation check: the gateway calls it on a route it has already revoked.
func (s *Server) releaseHandler(w http.ResponseWriter, r *http.Request) {
	c, err := s.authorize(r, auth.PermFence)
	if err != nil {
		writeErr(w, err)
		return
	}
	s.mu.Lock()
	if s.releasing == nil {
		s.releasing = map[string]bool{}
	}
	if s.releasing[c.UID] {
		s.mu.Unlock()
		writeErr(w, ErrReleased)
		return
	}
	s.releasing[c.UID] = true
	for id, lease := range s.readLeases {
		if lease.uid == c.UID {
			lease.cancel()
			delete(s.readLeases, id)
		}
	}
	defer func() {
		s.mu.Lock()
		delete(s.releasing, c.UID)
		s.mu.Unlock()
	}()
	cancels := make([]context.CancelFunc, 0, len(s.inflight[c.UID]))
	for _, cancel := range s.inflight[c.UID] {
		cancels = append(cancels, cancel)
	}
	s.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	if s.OnRelease != nil {
		s.OnRelease(c.UID)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) stat(w http.ResponseWriter, r *http.Request, v Volume) {
	e, err := s.Ops.Stat(v, r.URL.Query().Get("path"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, e)
}

func (s *Server) scan(w http.ResponseWriter, r *http.Request, v Volume) {
	enc := json.NewEncoder(w)
	started := false
	err := s.Ops.Scan(r.Context(), v, r.URL.Query().Get("path"), s.ScanBatch, func(es []indexer.Entry) error {
		if !started {
			w.Header().Set("Content-Type", "application/x-ndjson")
			started = true
		}
		if err := enc.Encode(scanLine{Entries: es}); err != nil {
			return err
		}
		return http.NewResponseController(w).Flush()
	})
	switch {
	case err != nil && !started:
		writeErr(w, err) // nothing sent yet: use a real status code
	case err != nil:
		_ = enc.Encode(scanLine{Error: toWire(err)})
	default:
		w.Header().Set("Content-Type", "application/x-ndjson")
		_ = enc.Encode(scanLine{Done: true})
	}
}

func (s *Server) content(w http.ResponseWriter, r *http.Request, v Volume) {
	p := r.URL.Query().Get("path")
	f, err := s.Ops.Open(v, p)
	if err != nil {
		writeErr(w, err)
		return
	}
	defer f.Close()
	// A cancelled request (release, client gone) must interrupt a read stuck in the filesystem: closing the file does that.
	stop := context.AfterFunc(r.Context(), func() { f.Close() })
	defer stop()
	// ETag = size-mtime(ns). Both agents see the same file, so a resumed download can use If-Range across them.
	var mod time.Time
	if st, ok := f.(interface{ Stat() (fs.FileInfo, error) }); ok {
		if fi, err := st.Stat(); err == nil {
			mod = fi.ModTime()
			w.Header().Set("ETag", fmt.Sprintf(`"%d-%d"`, fi.Size(), mod.UnixNano()))
		}
	}
	http.ServeContent(w, r, path.Base(p), mod, f)
}

// UploadResult is the body of a successful complete.
type UploadResult struct {
	Entry  indexer.Entry `json:"entry"`
	SHA256 string        `json:"sha256"`
}
