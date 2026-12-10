package gateway

import (
	"errors"
	"fmt"
	"net/http"
	"path"
	"pvc-gateway/internal/auth"
	"strconv"

	"pvc-gateway/internal/agent"
	"pvc-gateway/internal/coordinator"
	"pvc-gateway/internal/indexer"
)

type pageOut struct {
	indexer.Page
	FilesystemAvailable bool `json:"filesystemAvailable"`
}

func (s *Server) available(r *http.Request, uid string) bool {
	_, err := s.cfg.Router.Resolve(r.Context(), uid, coordinator.DemandBrowse)
	return err == nil
}

func queryPath(r *http.Request) string {
	if p := r.URL.Query().Get("path"); p != "" {
		return p
	}
	return "/"
}

func (s *Server) listFiles(w http.ResponseWriter, r *http.Request, p *pctx) {
	q := r.URL.Query()
	cons := indexer.Consistency(q.Get("consistency"))
	switch cons {
	case "":
		cons = indexer.ConsistencyPreferIndex
	case indexer.ConsistencyPreferIndex, indexer.ConsistencyIndexOnly, indexer.ConsistencyLive:
	default:
		writeErr(w, badReq("consistency must be prefer-index, index-only or live"))
		return
	}
	limit := 0
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			writeErr(w, badReq("limit must be a non-negative integer"))
			return
		}
		limit = n
	}
	if p.info.Unbound && cons != indexer.ConsistencyIndexOnly { // no volume: only the (always empty) index can answer
		writeErr(w, coordinator.ErrNotBound)
		return
	}
	pg, err := s.cfg.Indexer.Query(r.Context(), indexer.QueryRequest{Key: p.key, Path: queryPath(r), Cursor: q.Get("cursor"), Limit: limit,
		Consistency: cons, Scope: p.user.Name + ":" + p.perm})
	switch {
	case p.info.Unbound && errors.Is(err, indexer.ErrNotRegistered):
		// Nothing is registered before the volume exists: answer like any never-scanned directory instead of 404.
		writeJSON(w, pageOut{Page: indexer.Page{Path: path.Clean("/" + queryPath(r)), Status: indexer.StatusIndexMiss, Coverage: indexer.CoverageUnindexed,
			Epoch: s.cfg.Indexer.Epoch(), Entries: []indexer.Entry{}}})
		return
	case errors.Is(err, coordinator.ErrWaiting) || errors.Is(err, coordinator.ErrNoRoute):
		// Never an empty list for something we could not read: say that the mount is not ready.
		writeJSON(w, pageOut{Page: indexer.Page{Path: path.Clean("/" + queryPath(r)), Status: "WaitingForMount", Coverage: indexer.CoverageUnindexed,
			Epoch: s.cfg.Indexer.Epoch(), Entries: []indexer.Entry{}}})
		return
	case err != nil:
		writeErr(w, err)
		return
	}
	writeJSON(w, pageOut{Page: pg, FilesystemAvailable: s.available(r, p.info.UID)})
}

func (s *Server) stat(w http.ResponseWriter, r *http.Request, p *pctx) {
	var e indexer.Entry
	err := s.live(r.Context(), p.info.UID, "read", func(c *agent.Client, tok string, _ coordinator.Route) (err error) {
		e, err = c.Stat(r.Context(), p.info.UID, tok, queryPath(r))
		return
	})
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, e)
}

func (s *Server) search(w http.ResponseWriter, r *http.Request, p *pctx) {
	if p.info.Unbound { // nothing is indexed before the volume exists; an empty, Unindexed page says so without pretending
		writeJSON(w, indexer.SearchPage{Hits: []indexer.Hit{}, Coverage: indexer.CoverageUnindexed})
		return
	}
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	sp, err := s.cfg.Indexer.Search(r.Context(), indexer.SearchRequest{Key: p.key, Path: queryPath(r), Query: q.Get("q"), Limit: limit})
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, sp)
}

func (s *Server) refresh(w http.ResponseWriter, r *http.Request, p *pctx) {
	if p.info.Unbound { // a rescan needs a volume; the binding reason is more useful than "not registered"
		writeErr(w, coordinator.ErrNotBound)
		return
	}
	var body struct {
		Path string `json:"path"`
	}
	if _, err := readJSON(r, &body); err != nil {
		writeErr(w, err)
		return
	}
	if body.Path == "" {
		body.Path = "/"
	}
	if err := s.cfg.Indexer.Refresh(r.Context(), p.key, body.Path); err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// apply updates the index after a successful file operation. Index trouble never fails the API (T-IX-07):
// the indexer marks the directory stale itself when it cannot apply a change.
func (s *Server) apply(p *pctx, ch indexer.Change) {
	if err := s.cfg.Indexer.ApplyChange(p.key, ch); err != nil {
		s.cfg.Logf("index update after %s %s failed: %v", ch.Type, ch.Path, err)
	}
}

func notRoot(p string) (string, error) {
	c := path.Clean("/" + p)
	if c == "/" {
		return "", agent.ErrInvalidPath
	}
	return c, nil
}

func (s *Server) mkdir(w http.ResponseWriter, r *http.Request, p *pctx) {
	var body struct {
		Path string `json:"path"`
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
	s.idempotent(w, r, p, raw, func(w http.ResponseWriter, r *http.Request) {
		var e indexer.Entry
		err := s.live(r.Context(), p.info.UID, "write", func(c *agent.Client, tok string, _ coordinator.Route) error {
			if err := c.Mkdir(r.Context(), p.info.UID, tok, target); err != nil {
				return err
			}
			e = s.statNew(r, c, p, tok, target, indexer.TypeDir)
			return nil
		})
		if err != nil {
			writeErr(w, err)
			return
		}
		s.apply(p, indexer.Change{Type: indexer.ChangeCreated, Path: target, Entry: e})
		writeJSON(w, e)
	})
}

// statNew reads the entry just created. If that fails the operation still succeeded, so a minimal entry is returned.
func (s *Server) statNew(r *http.Request, c *agent.Client, p *pctx, tok, target string, t indexer.EntryType) indexer.Entry {
	if e, err := c.Stat(r.Context(), p.info.UID, tok, target); err == nil {
		return e
	}
	return indexer.Entry{Name: path.Base(target), Type: t}
}

func (s *Server) rename(w http.ResponseWriter, r *http.Request, p *pctx) {
	var body struct{ From, To string }
	raw, err := readJSON(r, &body)
	if err != nil {
		writeErr(w, err)
		return
	}
	from, err1 := notRoot(body.From)
	to, err2 := notRoot(body.To)
	if err := errors.Join(err1, err2); err != nil {
		writeErr(w, agent.ErrInvalidPath)
		return
	}
	s.idempotent(w, r, p, raw, func(w http.ResponseWriter, r *http.Request) {
		var e indexer.Entry
		err := s.live(r.Context(), p.info.UID, "write", func(c *agent.Client, tok string, _ coordinator.Route) error {
			if err := c.Rename(r.Context(), p.info.UID, tok, from, to); err != nil {
				return err
			}
			e = s.statNew(r, c, p, tok, to, indexer.TypeFile)
			return nil
		})
		if err != nil {
			writeErr(w, err)
			return
		}
		s.apply(p, indexer.Change{Type: indexer.ChangeRenamed, Path: from, NewPath: to, Entry: e})
		writeJSON(w, e)
	})
}

func (s *Server) deleteFile(w http.ResponseWriter, r *http.Request, p *pctx) {
	target, err := notRoot(r.URL.Query().Get("path"))
	if err != nil {
		writeErr(w, err)
		return
	}
	rec := r.URL.Query().Get("recursive") == "true"
	s.idempotent(w, r, p, nil, func(w http.ResponseWriter, r *http.Request) {
		err := s.live(r.Context(), p.info.UID, "write", func(c *agent.Client, tok string, _ coordinator.Route) error {
			return c.Remove(r.Context(), p.info.UID, tok, target, rec)
		})
		if err != nil {
			writeErr(w, err)
			return
		}
		s.apply(p, indexer.Change{Type: indexer.ChangeDeleted, Path: target})
		w.WriteHeader(http.StatusNoContent)
	})
}

// mkdirs creates a folder tree in one agent call (folder upload). Existing directories are fine; per-path failures come back
// in the result. The parent directories that received new children are dropped from the index so they reload.
func (s *Server) mkdirs(w http.ResponseWriter, r *http.Request, p *pctx) {
	var body struct {
		Paths []string `json:"paths"`
	}
	raw, err := readJSON(r, &body)
	if err != nil {
		writeErr(w, err)
		return
	}
	if len(body.Paths) == 0 || len(body.Paths) > agent.MaxMkdirs {
		writeErr(w, badReq(fmt.Sprintf("paths must hold 1 to %d directories", agent.MaxMkdirs)))
		return
	}
	paths := make([]string, 0, len(body.Paths))
	for _, x := range body.Paths {
		c, err := notRoot(x)
		if err != nil {
			writeErr(w, err)
			return
		}
		paths = append(paths, c)
	}
	s.idempotent(w, r, p, raw, func(w http.ResponseWriter, r *http.Request) {
		var res agent.MkdirsResult
		err := s.live(r.Context(), p.info.UID, auth.PermWrite, func(c *agent.Client, tok string, _ coordinator.Route) error {
			var err error
			res, err = c.Mkdirs(r.Context(), tok, p.info.UID, paths)
			return err
		})
		if err != nil {
			writeErr(w, err)
			return
		}
		parents := map[string]bool{}
		for _, x := range paths {
			parents[path.Dir(x)] = true
		}
		for d := range parents {
			if err := s.cfg.Indexer.Evict(p.key, d); err != nil {
				s.cfg.Logf("index evict %s after mkdirs: %v", d, err)
			}
		}
		writeJSON(w, res)
	})
}
