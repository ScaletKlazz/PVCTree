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
	"strconv"
	"strings"
	"sync"
	"time"

	"pvc-gateway/internal/agent"
	"pvc-gateway/internal/auth"
	"pvc-gateway/internal/coordinator"
	"pvc-gateway/internal/indexer"
)

// Jobs: move, copy and recursive chmod run in the gateway's background, one agent stream per source path
// (docs/design-move-copy-chmod.md). Progress is polled through /jobs/{id}.
// ponytail: in memory only; a gateway restart loses job progress (files already transferred stay). Persist for production.

type jobJSON struct {
	ID        string         `json:"id"`
	UID       string         `json:"uid"` // the PVC the job was started on: its URL is /{uid}/jobs/{id}
	Kind      string         `json:"kind"`
	State     string         `json:"state"` // running | done | failed | cancelled
	Path      string         `json:"route"` // same-pvc | same-agent | cross-agent
	Files     int64          `json:"files"` // ponytail: no pre-scan, so files grows with filesDone; bytes unknown up front
	FilesDone int64          `json:"filesDone"`
	Bytes     int64          `json:"bytes"`
	BytesDone int64          `json:"bytesDone"`
	Skipped   int            `json:"skipped"`
	Failed    []agent.Failed `json:"failed"`
	Current   string         `json:"current"`
	Error     *errJSON       `json:"error,omitempty"`
	Created   time.Time      `json:"created"`
}

type job struct {
	mu     sync.Mutex
	j      jobJSON
	owner  string
	cancel context.CancelFunc
	ended  time.Time
}

func (x *job) view() jobJSON {
	x.mu.Lock()
	defer x.mu.Unlock()
	v := x.j
	v.Failed = append([]agent.Failed{}, x.j.Failed...)
	return v
}

func (x *job) update(f func(j *jobJSON)) {
	x.mu.Lock()
	f(&x.j)
	x.mu.Unlock()
}

type jobStore struct {
	mu   sync.Mutex
	jobs map[string]*job
}

// jobKeep is how long a finished job stays visible.
const jobKeep = time.Hour

func (s *Server) jobsStore() *jobStore {
	s.jobsOnce.Do(func() { s.jobs = &jobStore{jobs: map[string]*job{}} })
	return s.jobs
}

func (st *jobStore) add(x *job, now time.Time) {
	st.mu.Lock()
	defer st.mu.Unlock()
	for id, o := range st.jobs { // prune old finished jobs on the way in
		o.mu.Lock()
		ended := o.ended
		o.mu.Unlock()
		if !ended.IsZero() && now.Sub(ended) > jobKeep {
			delete(st.jobs, id)
		}
	}
	st.jobs[x.j.ID] = x
}

func (st *jobStore) get(uid, id, owner string) *job {
	st.mu.Lock()
	defer st.mu.Unlock()
	if x := st.jobs[id]; x != nil && x.owner == owner && x.j.UID == uid {
		return x
	}
	return nil
}

func newID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// ---------- HTTP ----------

func (s *Server) jobRoutes(mux *http.ServeMux) {
	const u = apiBase + "/{uid}"
	mux.HandleFunc("POST "+u+"/jobs", s.createJob)
	mux.HandleFunc("POST "+u+"/chmod", s.pvc(auth.PermWrite, s.chmodHandler))
	// A job lives under the PVC it was started on: "/jobs/{id}" would overlap "/{uid}/files" in the mux.
	mux.HandleFunc("GET "+apiBase+"/_jobs", s.listJobs) // all of the caller's jobs; "_" keeps it apart from PVC UIDs
	mux.HandleFunc("GET "+u+"/jobs/{id}", s.getJob)
	mux.HandleFunc("DELETE "+u+"/jobs/{id}", s.cancelJob)
}

type jobReq struct {
	Kind     string                    `json:"kind"`
	Paths    []string                  `json:"paths"`
	Dst      struct{ UID, Dir string } `json:"dst"`
	Conflict string                    `json:"conflict"`
}

func (s *Server) createJob(w http.ResponseWriter, r *http.Request) {
	a := s.authenticate(w, r)
	if a == nil {
		return
	}
	var req jobReq
	raw, err := readJSON(r, &req)
	if err != nil {
		writeErr(w, err)
		return
	}
	if req.Kind != "move" && req.Kind != "copy" {
		writeErr(w, badReq("kind must be move or copy"))
		return
	}
	if !agent.Conflict(req.Conflict).Valid() {
		writeErr(w, badReq("conflict must be rename, skip or overwrite"))
		return
	}
	if len(req.Paths) == 0 || req.Dst.UID == "" {
		writeErr(w, badReq("paths and dst.uid are required"))
		return
	}
	srcNeed := auth.PermRead
	if req.Kind == "move" {
		srcNeed = auth.PermWrite
	}
	src, err := s.forPVC(a, r.PathValue("uid"), srcNeed)
	if err != nil {
		writeErr(w, err)
		return
	}
	dst, err := s.forPVC(a, req.Dst.UID, auth.PermWrite)
	if err != nil {
		writeErr(w, err)
		return
	}
	dir := path.Clean("/" + req.Dst.Dir)
	paths := make([]string, 0, len(req.Paths))
	for _, p := range req.Paths {
		c, err := notRoot(p)
		if err != nil {
			writeErr(w, err)
			return
		}
		if src.info.UID == dst.info.UID && (dir == c || strings.HasPrefix(dir+"/", c+"/")) {
			if req.Kind == "move" || dir != path.Dir(c) {
				writeErr(w, agent.ErrInvalidTarget)
				return
			}
		}
		paths = append(paths, c)
	}
	s.idempotent(w, r, src, raw, func(w http.ResponseWriter, r *http.Request) {
		x := s.startJob(a.Name, src.info.UID, req.Kind, func(ctx context.Context, x *job) error {
			return s.withJobAccess(ctx, a.Name, []jobAccess{{src, srcNeed}, {dst, auth.PermWrite}}, func(ctx context.Context) error {
				return s.runTransfer(ctx, x, req.Kind, src, dst, paths, dir, agent.Conflict(req.Conflict))
			})
		})
		writeJSON(w, x.view())
	})
}

func (s *Server) startJob(owner, uid, kind string, run func(ctx context.Context, x *job) error) *job {
	ctx, cancel := context.WithCancel(context.Background())
	x := &job{owner: owner, cancel: cancel, j: jobJSON{ID: newID(), UID: uid, Kind: kind, State: "running", Failed: []agent.Failed{}, Created: s.cfg.Now()}}
	s.jobsStore().add(x, s.cfg.Now())
	go func() {
		defer cancel()
		err := run(ctx, x)
		x.update(func(j *jobJSON) {
			j.Current = ""
			switch {
			case errors.Is(ctx.Err(), context.Canceled) && (err == nil || errors.Is(err, context.Canceled) || isCancel(err)):
				j.State = "cancelled"
			case err != nil:
				j.State = "failed"
				st, code := classify(err)
				_ = st
				j.Error = &errJSON{code, err.Error()}
			default:
				j.State = "done"
			}
		})
		x.mu.Lock()
		x.ended = s.cfg.Now()
		x.mu.Unlock()
	}()
	return x
}

func isCancel(err error) bool {
	return err != nil && (errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "context canceled"))
}

func (s *Server) listJobs(w http.ResponseWriter, r *http.Request) {
	a := s.authenticate(w, r)
	if a == nil {
		return
	}
	st := s.jobsStore()
	st.mu.Lock()
	out := []jobJSON{}
	for _, x := range st.jobs {
		if x.owner == a.Name {
			out = append(out, x.view())
		}
	}
	st.mu.Unlock()
	writeJSON(w, out)
}

func (s *Server) getJob(w http.ResponseWriter, r *http.Request) {
	a := s.authenticate(w, r)
	if a == nil {
		return
	}
	x := s.jobsStore().get(r.PathValue("uid"), r.PathValue("id"), a.Name)
	if x == nil {
		writeErr(w, fsNotExist("no such job"))
		return
	}
	writeJSON(w, x.view())
}

func (s *Server) cancelJob(w http.ResponseWriter, r *http.Request) {
	a := s.authenticate(w, r)
	if a == nil {
		return
	}
	x := s.jobsStore().get(r.PathValue("uid"), r.PathValue("id"), a.Name)
	if x == nil {
		writeErr(w, fsNotExist("no such job"))
		return
	}
	x.cancel()
	writeJSON(w, x.view())
}

// ---------- transfer ----------

// runTransfer picks the path per source item (design §1) and streams it. Route changes retry the item (the agent's
// conflict policy makes a retried file land under the same rule; temp files of the aborted try are removed by the agent).
func (s *Server) runTransfer(ctx context.Context, x *job, kind string, src, dst *pctx, paths []string, dir string, c agent.Conflict) error {
	for _, p := range paths {
		target := path.Join(dir, path.Base(p))
		var err error
		for attempt := 0; attempt <= s.cfg.MaxResumes; attempt++ {
			if attempt > 0 {
				if serr := s.cfg.Sleep(ctx, time.Duration(attempt)*time.Second); serr != nil {
					return serr
				}
			}
			err = s.transferOne(ctx, x, kind, src, dst, p, target, c)
			if err == nil || !retryableRoute(err) {
				break
			}
		}
		if err != nil {
			if cause := context.Cause(ctx); cause != nil {
				return cause
			}
			if isCancel(err) {
				return err // a remote cancellation must not become a nil local ctx.Err()
			}
			if perItem(err) {
				x.update(func(j *jobJSON) {
					_, code := classify(err)
					j.Failed = append(j.Failed, agent.Failed{Path: p, Code: code})
				})
				continue
			}
			return err
		}
	}
	s.invalidate(src, path.Dir(paths[0]))
	s.invalidate(dst, dir)
	return nil
}

func retryableRoute(err error) bool {
	return errors.Is(err, agent.ErrStaleRoute) || errors.Is(err, agent.ErrReleased) || errors.Is(err, agent.ErrMountChanged) ||
		errors.Is(err, coordinator.ErrWaiting) || errors.Is(err, coordinator.ErrNoRoute)
}

// perItem errors fail one source path; the job goes on with the next.
func perItem(err error) bool {
	_, code := classify(err)
	switch code {
	case "not_found", "exists", "invalid_path", "path_escape", "file_changed", "permission_denied", "invalid_target":
		return true
	}
	return false
}

func (s *Server) invalidate(p *pctx, dir string) {
	if err := s.cfg.Indexer.Evict(p.key, dir); err != nil {
		s.cfg.Logf("index evict %s after a job: %v", dir, err)
	}
}

// transferOne runs one source path to completion on the right agent(s).
func (s *Server) transferOne(ctx context.Context, x *job, kind string, src, dst *pctx, from, to string, c agent.Conflict) error {
	if err := checkJobAccess(ctx); err != nil {
		return err
	}
	srt, err := s.awaitRoute(ctx, src.info.UID)
	if err != nil {
		return err
	}
	defer s.cfg.Router.Release(src.info.UID)
	defer s.cfg.Router.Acquire(srt).Release()
	drt := srt
	if dst.info.UID != src.info.UID {
		if drt, err = s.awaitRoute(ctx, dst.info.UID); err != nil {
			return err
		}
		defer s.cfg.Router.Release(dst.info.UID)
		defer s.cfg.Router.Acquire(drt).Release()
	}
	ag := s.cfg.Agents
	srcPerm := auth.PermRead
	if kind == "move" {
		srcPerm = auth.PermWrite
	}
	var st *agent.NDJSONStream
	if err := checkJobAccess(ctx); err != nil {
		return err
	}
	route := "cross-agent"
	switch {
	case src.info.UID == dst.info.UID:
		route = "same-pvc"
		fallthrough
	case srt.Addr == drt.Addr:
		if route != "same-pvc" {
			route = "same-agent"
		}
		cl := ag.client(drt)
		srcTok := ""
		if src.info.UID != dst.info.UID {
			srcTok = ag.token(srt, srcPerm)
		}
		req := agent.CopyRequest{SrcUID: src.info.UID, SrcPath: from, DstUID: dst.info.UID, DstPath: to, Conflict: c}
		if kind == "move" {
			st, err = cl.Move(ctx, ag.token(drt, auth.PermWrite), srcTok, req)
		} else {
			st, err = cl.Copy(ctx, ag.token(drt, auth.PermWrite), srcTok, req)
		}
	default:
		return s.pullTree(ctx, x, kind, src, dst, srt, drt, from, to, c)
	}
	x.update(func(j *jobJSON) { j.Path = route })
	if err != nil {
		return err
	}
	defer st.Close()
	return s.follow(ctx, x, st)
}

// follow folds an agent progress stream into the job.
func (s *Server) follow(ctx context.Context, x *job, st *agent.NDJSONStream) error {
	for {
		if err := checkJobAccess(ctx); err != nil {
			return err
		}
		var p agent.Progress
		ok, err := st.Next(&p)
		if err != nil {
			return err
		}
		if !ok {
			break
		}
		x.update(func(j *jobJSON) {
			j.BytesDone += p.Bytes
			j.Bytes = max(j.Bytes, j.BytesDone)
			j.Current = p.Path
			if p.FileDone {
				j.FilesDone++
				j.Files = max(j.Files, j.FilesDone)
			}
		})
	}
	sum, err := st.Summary()
	if err != nil {
		return err
	}
	x.update(func(j *jobJSON) { j.Skipped += sum.Skipped; j.Failed = append(j.Failed, sum.Failed...) })
	return nil
}

// pullTree walks the source through its agent's scan and has the destination agent pull file by file. A move deletes each
// source file right after it landed (design decision 3), then the emptied directories.
func (s *Server) pullTree(ctx context.Context, x *job, kind string, src, dst *pctx, srt, drt coordinator.Route, from, to string, c agent.Conflict) error {
	if err := checkJobAccess(ctx); err != nil {
		return err
	}
	x.update(func(j *jobJSON) { j.Path = "cross-agent" })
	ag := s.cfg.Agents
	sc, dc := ag.client(srt), ag.client(drt)
	fi, err := sc.Stat(ctx, src.info.UID, ag.token(srt, auth.PermRead), from)
	if err != nil {
		return err
	}
	if fi.Type != indexer.TypeDir {
		return s.pullFile(ctx, x, kind, src, dst, srt, drt, from, to, c, fi.Type)
	}
	// the top directory follows the conflict policy; below it, entries merge into what was just created
	target := to
	if err := dc.Mkdir(ctx, dst.info.UID, ag.token(drt, auth.PermWrite), target); err != nil {
		if !errors.Is(err, errExists()) {
			return err
		}
		switch c {
		case agent.ConflictSkip:
			x.update(func(j *jobJSON) { j.Skipped++ })
			return nil
		case agent.ConflictOverwrite: // merge
		default:
			for i := 1; ; i++ {
				cand := numberedPath(to, i)
				if err := dc.Mkdir(ctx, dst.info.UID, ag.token(drt, auth.PermWrite), cand); err == nil {
					target = cand
					break
				} else if !errors.Is(err, errExists()) || i > 9999 {
					return err
				}
			}
		}
	}
	var ents []indexer.Entry
	if err := sc.Scan(ctx, src.info.UID, ag.token(srt, auth.PermRead), from, func(b []indexer.Entry) error { ents = append(ents, b...); return nil }); err != nil {
		return err
	}
	inner := c
	if c == agent.ConflictRename && target != to {
		inner = agent.ConflictOverwrite // a freshly numbered directory is empty: nothing below can clash
	}
	for _, e := range ents {
		if err := ctx.Err(); err != nil {
			return err
		}
		sp, dp := path.Join(from, e.Name), path.Join(target, e.Name)
		var err error
		if e.Type == indexer.TypeDir {
			err = s.pullTree(ctx, x, kind, src, dst, srt, drt, sp, dp, inner)
		} else {
			err = s.pullFile(ctx, x, kind, src, dst, srt, drt, sp, dp, inner, e.Type)
		}
		if err != nil {
			if perItem(err) {
				x.update(func(j *jobJSON) {
					_, code := classify(err)
					j.Failed = append(j.Failed, agent.Failed{Path: sp, Code: code})
				})
				continue
			}
			return err
		}
	}
	if kind == "move" {
		if err := checkJobAccess(ctx); err != nil {
			return err
		}
		if err := sc.Remove(ctx, src.info.UID, ag.token(srt, auth.PermWrite), from, false); err != nil && !errors.Is(err, errNotExist()) {
			x.update(func(j *jobJSON) {
				_, code := classify(err)
				j.Failed = append(j.Failed, agent.Failed{Path: from, Code: code})
			})
		}
	}
	return nil
}

func (s *Server) pullFile(ctx context.Context, x *job, kind string, src, dst *pctx, srt, drt coordinator.Route, from, to string, c agent.Conflict, t indexer.EntryType) error {
	if err := checkJobAccess(ctx); err != nil {
		return err
	}
	if t != indexer.TypeFile { // symlinks and special files are not pulled across agents
		x.update(func(j *jobJSON) { j.Skipped++ })
		return nil
	}
	ag := s.cfg.Agents
	ferr := s.withSourceReadLease(ctx, srt, from, func(ctx context.Context, token string) error {
		st, err := ag.client(drt).Pull(ctx, ag.token(drt, auth.PermWrite), agent.PullRequest{
			SrcUID: src.info.UID, SrcPath: from, SrcAgent: srt.Addr, SrcToken: token,
			DstUID: dst.info.UID, DstPath: to, Conflict: c, Chunk: s.cfg.ChunkSize})
		if err != nil {
			return err
		}
		defer st.Close()
		return s.follow(ctx, x, st)
	})
	if ferr != nil {
		return ferr
	}
	if kind == "move" { // the gateway deletes the source: the destination agent never holds a write token for it
		if err := checkJobAccess(ctx); err != nil {
			return err
		}
		return ag.client(srt).Remove(ctx, src.info.UID, ag.token(srt, auth.PermWrite), from, false)
	}
	return nil
}

func numberedPath(p string, i int) string {
	dir, b := path.Split(p)
	ext := path.Ext(b)
	if ext == b { // ".env"
		ext = ""
	}
	return dir + fmt.Sprintf("%s (%d)%s", strings.TrimSuffix(b, ext), i, ext)
}

// ---------- chmod ----------

type chmodReq struct {
	Paths     []string `json:"paths"`
	Mode      string   `json:"mode"`
	UID       *int64   `json:"uid"`
	GID       *int64   `json:"gid"`
	Recursive bool     `json:"recursive"`
}

func (s *Server) chmodHandler(w http.ResponseWriter, r *http.Request, p *pctx) {
	var req chmodReq
	raw, err := readJSON(r, &req)
	if err != nil {
		writeErr(w, err)
		return
	}
	spec, paths, err := chmodSpec(req)
	if err != nil {
		writeErr(w, err)
		return
	}
	s.idempotent(w, r, p, raw, func(w http.ResponseWriter, r *http.Request) {
		run := func(ctx context.Context, x *job) error {
			return s.withJobAccess(ctx, p.user.Name, []jobAccess{{p, auth.PermWrite}}, func(ctx context.Context) error {
				for _, pth := range paths {
					if err := checkJobAccess(ctx); err != nil {
						return err
					}
					err := s.live(ctx, p.info.UID, auth.PermWrite, func(c *agent.Client, tok string, _ coordinator.Route) error {
						st, err := c.ChmodStream(ctx, tok, agent.ChmodRequest{VolUID: p.info.UID, Paths: []string{pth}, Mode: spec.Mode, Owner: spec.UID, Group: spec.GID, Recursive: spec.Recursive})
						if err != nil {
							return err
						}
						defer st.Close()
						for {
							if err := checkJobAccess(ctx); err != nil {
								return err
							}
							var ev agent.Progress
							ok, err := st.Next(&ev)
							if err != nil {
								return err
							}
							if !ok {
								break
							}
							if x != nil {
								x.update(func(j *jobJSON) { j.FilesDone++; j.Files = j.FilesDone; j.Current = ev.Path })
							}
						}
						res, err := st.ChmodSummary()
						if err != nil {
							return err
						}
						if x != nil {
							x.update(func(j *jobJSON) { j.Failed = append(j.Failed, res.Failed...) })
						} else if len(res.Failed) > 0 {
							return agent.ErrPermission
						}
						return nil
					})
					if err != nil {
						return err
					}
				}
				s.invalidate(p, path.Dir(paths[0]))
				return nil
			})
		}
		if !spec.Recursive {
			if err := run(r.Context(), nil); err != nil {
				writeErr(w, err)
				return
			}
			writeJSON(w, map[string]any{"paths": paths})
			return
		}
		x := s.startJob(p.user.Name, p.info.UID, "chmod", run)
		writeJSON(w, x.view())
	})
}

func chmodSpec(req chmodReq) (*agent.ChmodSpec, []string, error) {
	if len(req.Paths) == 0 {
		return nil, nil, badReq("paths is required")
	}
	paths := make([]string, 0, len(req.Paths))
	for _, p := range req.Paths {
		c := path.Clean("/" + p)
		paths = append(paths, c)
	}
	spec := &agent.ChmodSpec{Recursive: req.Recursive}
	if req.Mode != "" {
		m, err := strconv.ParseUint(req.Mode, 8, 32)
		if err != nil || m > 0o7777 || m&0o4000 != 0 || len(req.Mode) > 4 {
			return nil, nil, &coded{agent.ErrInvalidMode, "mode must be octal 0-7777 without setuid"}
		}
		mm := uint32(m)
		spec.Mode = &mm
	}
	id := func(v *int64, name string) (*int, error) {
		if v == nil {
			return nil, nil
		}
		if *v < 0 || *v > 4294967294 {
			return nil, badReq(name + " must be 0-4294967294")
		}
		n := int(*v)
		return &n, nil
	}
	var err error
	if spec.UID, err = id(req.UID, "uid"); err != nil {
		return nil, nil, err
	}
	if spec.GID, err = id(req.GID, "gid"); err != nil {
		return nil, nil, err
	}
	if spec.Mode == nil && spec.UID == nil && spec.GID == nil {
		return nil, nil, badReq("nothing to change: give mode, uid or gid")
	}
	return spec, paths, nil
}

func errExists() error            { return fs.ErrExist }
func errNotExist() error          { return fs.ErrNotExist }
func fsNotExist(msg string) error { return &coded{fs.ErrNotExist, msg} }
