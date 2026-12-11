package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"pvc-gateway/internal/agent"
	"pvc-gateway/internal/auth"
	"pvc-gateway/internal/coordinator"
	"pvc-gateway/internal/indexer"
)

const apiBase = "/api/v1/pvc-files"

type Config struct {
	Router    Router
	Users     *Users
	Indexer   *indexer.Indexer
	Agents    *Agents
	Nodes     NodeReporter // nil in local mode: the internal mounts endpoint is not registered
	ClusterID string

	AgentSecret  []byte // master secret: verifies node-agent report tokens
	CursorSecret []byte // derives the download-URL key

	Now   func() time.Time
	Sleep func(ctx context.Context, d time.Duration) error // injected in tests
	Logf  func(format string, args ...any)

	ChunkSize              int64         // upload default part size and download sub-request size; default 1 MiB
	MaxPartSize            int64         // default 16 MiB
	ResumeWait             time.Duration // how long a transfer waits for a route; default 60s
	MaxResumes             int           // per chunk; default 3
	MaxTransfers           int           // global; default 64
	MaxTransfersPerPVC     int           // default 32
	IdempotencyMax         int           // default 10000
	PolicyCheckInterval    time.Duration // running-job authorization check; default 1s
	ReadLeaseRenewInterval time.Duration // cross-agent source lease heartbeat; default 20s
}

type Server struct {
	dlKeyOnce sync.Once
	dlKey     []byte // download-URL signing key, derived from CursorSecret
	cfg       Config
	users     atomic.Pointer[Users]
	idem      *idemCache
	slots     *slots

	umu     sync.Mutex
	uploads map[string]*session

	jobsOnce sync.Once
	jobs     *jobStore
}

func New(cfg Config) *Server {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Sleep == nil {
		cfg.Sleep = func(ctx context.Context, d time.Duration) error {
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-t.C:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	if cfg.Logf == nil {
		cfg.Logf = log.Printf
	}
	def := func(p *int64, v int64) {
		if *p <= 0 {
			*p = v
		}
	}
	def(&cfg.ChunkSize, 1<<20)
	def(&cfg.MaxPartSize, 16<<20)
	if cfg.ResumeWait <= 0 {
		cfg.ResumeWait = time.Minute
	}
	if cfg.MaxResumes <= 0 {
		cfg.MaxResumes = 3
	}
	if cfg.MaxTransfers <= 0 {
		cfg.MaxTransfers = 64
	}
	if cfg.MaxTransfersPerPVC <= 0 {
		cfg.MaxTransfersPerPVC = 32 // small files go up 20 at a time from one page; their requests are short
	}
	if cfg.IdempotencyMax <= 0 {
		cfg.IdempotencyMax = 10000
	}
	if cfg.PolicyCheckInterval <= 0 {
		cfg.PolicyCheckInterval = time.Second
	}
	if cfg.ReadLeaseRenewInterval <= 0 || cfg.ReadLeaseRenewInterval > agent.ReadLeaseTTL/2 {
		cfg.ReadLeaseRenewInterval = agent.ReadLeaseTTL / 3
	}
	s := &Server{cfg: cfg, idem: newIdem(cfg.IdempotencyMax, 10*time.Minute, cfg.Now), slots: newSlots(cfg.MaxTransfers, cfg.MaxTransfersPerPVC),
		uploads: map[string]*session{}}
	s.users.Store(cfg.Users)
	return s
}

func (s *Server) SetUsers(u *Users) { s.users.Store(u) }

// Run sweeps abandoned uploads until ctx ends.
func (s *Server) Run(ctx context.Context) {
	t := time.NewTicker(10 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.SweepUploads(ctx)
		}
	}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") }) // touches no PVC
	mux.HandleFunc("GET "+apiBase+"/pvcs", s.listPVCs)
	mux.HandleFunc("GET "+apiBase+"/dl", s.dlHandler)
	pv := func(pattern, need string, h func(http.ResponseWriter, *http.Request, *pctx)) {
		mux.HandleFunc(pattern, s.pvc(need, h))
	}
	const u = apiBase + "/{uid}"
	pv("GET "+u+"/files", auth.PermRead, s.listFiles)
	pv("DELETE "+u+"/files", auth.PermWrite, s.deleteFile)
	pv("PUT "+u+"/file", auth.PermWrite, s.putFile) // one-request upload of a file up to one part
	pv("GET "+u+"/stat", auth.PermRead, s.stat)
	pv("GET "+u+"/consumers", auth.PermRead, s.consumers)
	pv("POST "+u+"/download-url", auth.PermRead, s.downloadURL)
	pv("GET "+u+"/download", auth.PermRead, func(w http.ResponseWriter, r *http.Request, p *pctx) { s.download(w, r, p, r.URL.Query().Get("path")) })
	pv("GET "+u+"/index/search", auth.PermRead, s.search)
	pv("POST "+u+"/index/refresh", auth.PermRead, s.refresh)
	pv("POST "+u+"/mkdir", auth.PermWrite, s.mkdir)
	pv("POST "+u+"/mkdirs", auth.PermWrite, s.mkdirs) // batch: a folder upload's whole tree in one call
	pv("POST "+u+"/rename", auth.PermWrite, s.rename)
	pv("POST "+u+"/uploads", auth.PermWrite, s.createUpload)
	pv("GET "+u+"/uploads/{id}", auth.PermRead, s.getUpload) // status is a read; the session is bound to the user anyway
	pv("PUT "+u+"/uploads/{id}/parts/{n}", auth.PermWrite, s.putPart)
	pv("POST "+u+"/uploads/{id}/complete", auth.PermWrite, s.completeUpload)
	mux.HandleFunc("DELETE "+u+"/uploads/{id}", s.pvcCleanup(s.abortUpload)) // cleanup: allowed even when the policy flipped
	s.jobRoutes(mux)
	if s.cfg.Nodes != nil {
		mux.HandleFunc("POST /internal/v1/nodes/{node}/mounts", s.nodeMounts)
	}
	return mux
}

// ---------- plumbing ----------

type pctx struct {
	user *Authed
	info coordinator.PVCInfo
	key  indexer.Key
	perm string
}

func bearer(r *http.Request) string {
	t, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return t
}

func (s *Server) authenticate(w http.ResponseWriter, r *http.Request) *Authed {
	u := s.users.Load().Authenticate(bearer(r))
	if u == nil {
		writeErr(w, errUnauthorized)
	}
	return u
}

var (
	errUnauthorized = errors.New("unauthorized")
	errForbidden    = errors.New("forbidden")
	errBadRequest   = errors.New("bad_request")
	errTooMany      = errors.New("too_many_transfers")
	errTooLarge     = errors.New("too_large")
	errRouteChanged = errors.New("route_changed")
	errReuse        = errors.New("idempotency_key_reuse")
	errInProgress   = errors.New("idempotency_in_progress")
)

func badReq(msg string) error { return &coded{errBadRequest, msg} }

type coded struct {
	base error
	msg  string
}

func (c *coded) Error() string { return c.msg }
func (c *coded) Unwrap() error { return c.base }

func (s *Server) forPVC(a *Authed, uid, need string) (*pctx, error) {
	return s.forPVCPolicy(a, uid, need, false)
}

// pvcCleanup is pvc() without the policy gate: aborting an upload must stay possible after allow-read or allow-write turned false,
// otherwise a half-written temp file could never be cleaned up. The user grant is still required.
func (s *Server) pvcCleanup(h func(http.ResponseWriter, *http.Request, *pctx)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		a := s.authenticate(w, r)
		if a == nil {
			return
		}
		p, err := s.forPVCPolicy(a, r.PathValue("uid"), auth.PermWrite, true)
		if err != nil {
			writeErr(w, err)
			return
		}
		h(w, r, p)
	}
}

// forPVCPolicy resolves the PVC and authorises the request. The PVC policy label can only narrow what the user grant allows, and it
// is checked here, before any handler runs. skipPolicy is used only by upload abort.
func (s *Server) forPVCPolicy(a *Authed, uid, need string, skipPolicy bool) (*pctx, error) {
	info, ok := s.cfg.Router.PVC(uid)
	if !ok {
		return nil, coordinator.ErrNotFound
	}
	perm := a.perm(info.Namespace, info.Name)
	if !auth.Allows(perm, need) {
		return nil, errForbidden
	}
	if skipPolicy && info.Unbound {
		return &pctx{user: a, info: info, perm: perm, key: indexer.Key{ClusterID: s.cfg.ClusterID, PVCUID: info.UID, PVUID: info.PVUID}}, nil // abort of an upload of a PVC that is not bound (any more): nothing to keep
	}
	if !skipPolicy && !info.Policy.Read {
		return nil, coordinator.ErrPolicyReadDenied
	}
	if !skipPolicy && need == auth.PermWrite && !info.Policy.Write {
		return nil, coordinator.ErrPolicyWriteDenied
	}
	if need == auth.PermWrite && info.ReadOnly {
		return nil, agent.ErrReadOnly
	}
	return &pctx{user: a, info: info, perm: perm, key: indexer.Key{ClusterID: s.cfg.ClusterID, PVCUID: info.UID, PVUID: info.PVUID}}, nil
}
func (s *Server) pvc(need string, h func(http.ResponseWriter, *http.Request, *pctx)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		a := s.authenticate(w, r)
		if a == nil {
			return
		}
		p, err := s.forPVC(a, r.PathValue("uid"), need)
		if err != nil {
			writeErr(w, err)
			return
		}
		h(w, r, p)
	}
}

type errJSON struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

var fixedMsg = map[string]string{
	"not_found": "no such file or directory", "exists": "already exists", "invalid_path": "invalid path", "path_escape": "path escapes the volume",
	"read_only": "the volume is read-only", "quarantined": "volume I/O is quarantined after a timeout", "timeout": "volume I/O timed out",
	"checksum_mismatch": "part checksum does not match", "incomplete": "upload is incomplete", "bad_part": "part does not match the session",
	"route_changed": "the access route changed, retry", "mount_changed": "the volume mount changed, retry",
	"pvc_not_bound":      "the PVC is not bound to storage yet; a WaitForFirstConsumer class binds it once a workload uses it",
	"policy_read_denied": "reading this PVC is disabled by its policy label", "policy_write_denied": "writing this PVC is disabled by its policy label",
	"policy_mount_denied": "the PVC policy forbids components from mounting it; access needs a workload mount", "internal": "internal error", "unauthorized": "missing or invalid token",
	"forbidden": "no permission for this PVC or operation", "cursor_expired": "cursor expired", "cursor_invalid": "cursor invalid",
	"too_many_transfers": "too many concurrent transfers", "too_large": "body too large for this endpoint", "pvc_not_found": "PVC not found",
}

// classify maps any error to (HTTP status, stable code). Agent errors keep their meaning across the proxy.
func classify(err error) (int, string) {
	var ue *url.Error
	var ne net.Error
	switch {
	case errors.Is(err, errUnauthorized):
		return 401, "unauthorized"
	case errors.Is(err, errForbidden):
		return 403, "forbidden"
	case errors.Is(err, errBadRequest):
		return 400, "bad_request"
	case errors.Is(err, errTooMany):
		return 429, "too_many_transfers"
	case errors.Is(err, errTooLarge):
		return 413, "too_large"
	case errors.Is(err, errFileChanged):
		return 409, "file_changed"
	case errors.Is(err, errReuse):
		return 422, "idempotency_key_reuse"
	case errors.Is(err, errInProgress):
		return 409, "idempotency_in_progress"
	case errors.Is(err, coordinator.ErrNotFound), errors.Is(err, indexer.ErrNotRegistered):
		return 404, "pvc_not_found"
	case errors.Is(err, coordinator.ErrDeleting), errors.Is(err, indexer.ErrPVCDeleted):
		return 410, "pvc_deleted"
	case errors.Is(err, indexer.ErrCursorExpired):
		return 410, "cursor_expired"
	case errors.Is(err, indexer.ErrCursorInvalid):
		return 400, "cursor_invalid"
	case errors.Is(err, coordinator.ErrPolicyReadDenied):
		return 403, "policy_read_denied"
	case errors.Is(err, coordinator.ErrPolicyWriteDenied):
		return 403, "policy_write_denied"
	case errors.Is(err, coordinator.ErrPolicyMountDenied):
		return 503, "policy_mount_denied"
	case errors.Is(err, coordinator.ErrNotBound):
		return 409, "pvc_not_bound"
	case errors.Is(err, coordinator.ErrBlockVolume):
		return 400, "block_volume"
	case errors.Is(err, coordinator.ErrUnavailable):
		return 503, "unavailable"
	case errors.Is(err, coordinator.ErrWaiting), errors.Is(err, coordinator.ErrNoRoute):
		return 503, "waiting_for_mount"
	case errors.Is(err, fs.ErrNotExist):
		return 404, "not_found"
	case errors.Is(err, fs.ErrExist):
		return 409, "exists"
	case errors.Is(err, agent.ErrInvalidPath):
		return 400, "invalid_path"
	case errors.Is(err, agent.ErrPathEscape):
		return 403, "path_escape"
	case errors.Is(err, agent.ErrReadOnly):
		return 423, "read_only"
	case errors.Is(err, agent.ErrQuarantined):
		return 503, "quarantined"
	case errors.Is(err, agent.ErrTimeout):
		return 503, "timeout"
	case errors.Is(err, agent.ErrInvalidTarget):
		return 400, "invalid_target"
	case errors.Is(err, agent.ErrInvalidMode):
		return 400, "invalid_mode"
	case errors.Is(err, agent.ErrPermission):
		return 403, "permission_denied"
	case errors.Is(err, agent.ErrFileChanged):
		return 409, "file_changed"
	case errors.Is(err, agent.ErrStaleRoute):
		return 503, "route_changed"
	case errors.Is(err, agent.ErrChecksum):
		return 400, "checksum_mismatch"
	case errors.Is(err, agent.ErrIncomplete):
		return 409, "incomplete"
	case errors.Is(err, agent.ErrBadPart):
		return 400, "bad_part"
	case errors.Is(err, agent.ErrMountChanged):
		return 503, "mount_changed"
	case errors.Is(err, agent.ErrStaleRoute), errors.Is(err, agent.ErrUnknownVolume), errors.Is(err, agent.ErrReleased), errors.Is(err, agent.ErrWorkerPool),
		errors.Is(err, agent.ErrUnauthorized), errors.Is(err, agent.ErrForbidden), errors.Is(err, errRouteChanged),
		errors.As(err, &ue), errors.As(err, &ne), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, io.EOF), errors.Is(err, context.Canceled):
		return 503, "route_changed"
	}
	return 500, "internal"
}

func writeErr(w http.ResponseWriter, err error) {
	status, code := classify(err)
	msg := fixedMsg[code]
	var c *coded
	switch {
	case errors.As(err, &c):
		msg = c.msg
	case strings.HasPrefix(code, "waiting") || code == "unavailable" || code == "pvc_deleted" || code == "block_volume":
		msg = err.Error() // coordinator messages carry the reason
	case msg == "":
		msg = code
	}
	if status == 500 {
		log.Printf("internal error: %v", err)
	}
	w.Header().Set("Content-Type", "application/json")
	if status == 503 || status == 429 {
		w.Header().Set("Retry-After", "1")
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(errJSON{code, msg})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func readJSON(r *http.Request, v any) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return nil, badReq("cannot read the request body")
	}
	if len(b) > 0 || r.Method == http.MethodPost && v != nil {
		if v != nil && json.Unmarshal(b, v) != nil {
			return b, badReq("the request body is not valid JSON")
		}
	}
	return b, nil
}

// live runs fn against the Agent that serves the PVC: resolve a live route, hold a lease, sign a token for that generation.
func (s *Server) live(ctx context.Context, uid, perm string, fn func(c *agent.Client, tok string, rt coordinator.Route) error) error {
	rt, err := s.cfg.Router.Resolve(ctx, uid, coordinator.DemandLive)
	if err != nil {
		return err
	}
	defer s.cfg.Router.Release(uid)
	defer s.cfg.Router.Acquire(rt).Release()
	return fn(s.cfg.Agents.client(rt), s.cfg.Agents.token(rt, perm), rt)
}

// detachedWriteTimeout bounds a keyed write that keeps running after its client disconnected.
const detachedWriteTimeout = 10 * time.Minute

// idempotent runs h once per (user, Idempotency-Key) and replays the first definitive answer afterwards.
func (s *Server) idempotent(w http.ResponseWriter, r *http.Request, p *pctx, body []byte, h func(w http.ResponseWriter, r *http.Request)) {
	key := r.Header.Get("Idempotency-Key")
	if key == "" {
		h(w, r)
		return
	}
	fp := r.Method + " " + r.URL.RequestURI() + " " + string(body)
	k := p.user.Name + "\x00" + key
	e, owner, conflict := s.idem.begin(k, fp)
	if conflict {
		writeErr(w, &coded{errReuse, "the Idempotency-Key was used for a different request"})
		return
	}
	if owner {
		// The first execution must finish even if this client goes away, so a retry with the same key
		// replays its real outcome instead of executing again (a second rename would fail with "exists").
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), detachedWriteTimeout)
		defer cancel()
		r = r.WithContext(ctx)
		cw := &capture{ResponseWriter: w}
		defer func() {
			if rec := recover(); rec != nil {
				s.idem.finish(k, e, 500, nil, "")
				panic(rec)
			}
		}()
		h(cw, r)
		if cw.status == 0 {
			cw.status = http.StatusOK
		}
		s.idem.finish(k, e, cw.status, cw.body, w.Header().Get("Content-Type"))
		return
	}
	<-e.done
	if e.status == 0 {
		writeErr(w, errInProgress)
		return
	}
	if e.ctype != "" {
		w.Header().Set("Content-Type", e.ctype)
	}
	w.WriteHeader(e.status)
	_, _ = w.Write(e.body)
}

// ---------- PVC list ----------

type pvcItem struct {
	UID         string             `json:"uid"`
	Namespace   string             `json:"namespace"`
	Name        string             `json:"name"`
	Capacity    int64              `json:"capacity"`
	AccessModes []string           `json:"accessModes"`
	ReadOnly    bool               `json:"readOnly"`
	Access      string             `json:"access"`
	Index       string             `json:"index"`
	Policy      coordinator.Policy `json:"policy"`
}

// listPVCs: index is the indexer's PVC state (Uninitialized, Ready, Evicted). Stale and Partial are per directory
// and appear on the page, not on the PVC, so the list never reports them.
func (s *Server) listPVCs(w http.ResponseWriter, r *http.Request) {
	a := s.authenticate(w, r)
	if a == nil {
		return
	}
	out := []pvcItem{}
	for _, p := range s.cfg.Router.PVCs() {
		if p.Access == coordinator.AccessDeleting || !a.Allows(p.Namespace, p.Name, auth.PermRead) {
			continue
		}
		state := indexer.StateUninitialized
		if st, err := s.cfg.Indexer.Status(indexer.Key{ClusterID: s.cfg.ClusterID, PVCUID: p.UID, PVUID: p.PVUID}); err == nil {
			state = st.State
		}
		if state == indexer.StateTombstoned {
			continue
		}
		modes := p.AccessModes
		if modes == nil {
			modes = []string{}
		}
		out = append(out, pvcItem{p.UID, p.Namespace, p.Name, p.Capacity, modes, p.ReadOnly, string(p.Access), string(state), p.Policy})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Namespace != out[j].Namespace {
			return out[i].Namespace < out[j].Namespace
		}
		return out[i].Name < out[j].Name
	})
	writeJSON(w, out)
}
