package gateway

import (
	"context"
	"crypto/hmac"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"pvc-gateway/internal/auth"
	"pvc-gateway/internal/coordinator"
)

const downloadTTL = 60 * time.Second

// ---------- signed download URLs ----------

type dlClaims struct {
	User string `json:"u"`
	UID  string `json:"i"`
	Path string `json:"p"`
	Exp  int64  `json:"x"`
}

// dlMAC signs a download URL with a key derived from the cursor secret (domain separation). The derived key is computed once.
func (s *Server) dlMAC(payload string) []byte {
	s.dlKeyOnce.Do(func() { s.dlKey = auth.MAC(nil, s.cfg.CursorSecret, "pvc-gateway/download-url/v1") })
	return auth.MAC(nil, s.dlKey, payload)
}

func (s *Server) downloadURL(w http.ResponseWriter, r *http.Request, p *pctx) {
	var body struct {
		Path string `json:"path"`
	}
	if _, err := readJSON(r, &body); err != nil {
		writeErr(w, err)
		return
	}
	target, err := notRoot(body.Path)
	if err != nil {
		writeErr(w, err)
		return
	}
	if p.info.Unbound { // do not mint a link that cannot work: /dl would refuse it anyway
		writeErr(w, coordinator.ErrNotBound)
		return
	}
	exp := s.cfg.Now().Add(downloadTTL)
	j, _ := json.Marshal(dlClaims{p.user.Name, p.info.UID, target, exp.Unix()})
	pl := base64.RawURLEncoding.EncodeToString(j)
	tok := pl + "." + base64.RawURLEncoding.EncodeToString(s.dlMAC(pl))
	writeJSON(w, map[string]any{"url": apiBase + "/dl?t=" + url.QueryEscape(tok), "expiresAt": exp.UTC()})
}

// dlHandler serves a signed URL without an Authorization header (a browser opens it). The user's grant is checked again.
func (s *Server) dlHandler(w http.ResponseWriter, r *http.Request) {
	pl, sig, ok := strings.Cut(r.URL.Query().Get("t"), ".")
	got, err := base64.RawURLEncoding.DecodeString(sig)
	if !ok || err != nil || !hmac.Equal(got, s.dlMAC(pl)) {
		writeErr(w, errUnauthorized)
		return
	}
	var c dlClaims
	j, err := base64.RawURLEncoding.DecodeString(pl)
	if err != nil || json.Unmarshal(j, &c) != nil || s.cfg.Now().Unix() >= c.Exp {
		writeErr(w, errUnauthorized)
		return
	}
	u := s.users.Load().ByName(c.User)
	if u == nil {
		writeErr(w, errUnauthorized)
		return
	}
	p, err := s.forPVC(u, c.UID, auth.PermRead)
	if err != nil {
		writeErr(w, err)
		return
	}
	s.download(w, r, p, c.Path)
}

// ---------- chunked download ----------

var bufPool = sync.Pool{New: func() any { b := make([]byte, 64<<10); return &b }}

// guard remembers write errors to the client, so a vanished client is not mistaken for an upstream failure.
type guard struct {
	w   io.Writer
	err error
}

func (g *guard) Write(b []byte) (int, error) {
	n, err := g.w.Write(b)
	if err != nil && g.err == nil {
		g.err = err
	}
	return n, err
}

type clientRange struct {
	kind       int   // 0 none, 1 simple, 2 suffix, 3 invalid
	start, end int64 // end < 0: open
}

func parseRange(h string) clientRange {
	spec, ok := strings.CutPrefix(h, "bytes=")
	if h == "" || !ok || strings.Contains(spec, ",") {
		return clientRange{} // multi-range is not supported: serve the whole file, which RFC 9110 allows
	}
	a, b, ok := strings.Cut(strings.TrimSpace(spec), "-")
	if !ok {
		return clientRange{kind: 3}
	}
	if a == "" {
		n, err := strconv.ParseInt(b, 10, 64)
		if err != nil || n <= 0 {
			return clientRange{kind: 3}
		}
		return clientRange{kind: 2, start: n}
	}
	st, err := strconv.ParseInt(a, 10, 64)
	if err != nil || st < 0 {
		return clientRange{kind: 3}
	}
	if b == "" {
		return clientRange{kind: 1, start: st, end: -1}
	}
	en, err := strconv.ParseInt(b, 10, 64)
	if err != nil || en < st {
		return clientRange{kind: 3}
	}
	return clientRange{kind: 1, start: st, end: en}
}

type chunkResp struct {
	resp       *http.Response
	release    func() // ends this chunk's route lease and its coordinator demand, exactly once
	start, end int64  // served range
	total      int64
	etag       string
}

func (c *chunkResp) close() {
	c.resp.Body.Close()
	c.release()
}

func parseContentRange(h string) (start, end, total int64, ok bool) {
	rest, found := strings.CutPrefix(h, "bytes ")
	if !found {
		return
	}
	rng, tot, found := strings.Cut(rest, "/")
	if !found {
		return
	}
	a, b, found := strings.Cut(rng, "-")
	if !found {
		return
	}
	var e1, e2, e3 error
	start, e1 = strconv.ParseInt(a, 10, 64)
	end, e2 = strconv.ParseInt(b, 10, 64)
	total, e3 = strconv.ParseInt(tot, 10, 64)
	return start, end, total, e1 == nil && e2 == nil && e3 == nil
}

var errFileChanged = errors.New("file changed during download")

// awaitRoute resolves a live route, waiting up to ResumeWait on the injected clock while the coordinator says "not yet".
func (s *Server) awaitRoute(ctx context.Context, uid string) (coordinator.Route, error) {
	deadline := s.cfg.Now().Add(s.cfg.ResumeWait)
	for {
		rt, err := s.cfg.Router.Resolve(ctx, uid, coordinator.DemandLive)
		if err == nil {
			return rt, nil
		}
		if !errors.Is(err, coordinator.ErrWaiting) && !errors.Is(err, coordinator.ErrNoRoute) {
			return rt, err
		}
		if !s.cfg.Now().Before(deadline) {
			return rt, err
		}
		if serr := s.cfg.Sleep(ctx, time.Second); serr != nil {
			return rt, serr
		}
	}
}

// fetch asks for bytes [from,to] with a fresh route and its own lease (lease scope = one chunk). It retries upstream
// failures up to MaxResumes times. etag, once known, goes out as If-Range and a different answer is errFileChanged.
func (s *Server) fetch(ctx context.Context, uid, file string, from, to int64, etag string) (*chunkResp, error) {
	var last error
	for attempt := 0; attempt <= s.cfg.MaxResumes; attempt++ {
		if attempt > 0 { // a route can resolve while its agent is still restarting: back off 1s, 2s, 3s
			if err := s.cfg.Sleep(ctx, time.Duration(attempt)*time.Second); err != nil {
				return nil, err
			}
		}
		rt, err := s.awaitRoute(ctx, uid)
		if err != nil {
			return nil, err
		}
		// Scope of one chunk: awaitRoute's successful Resolve opened a coordinator demand, so this chunk must end it, together with
		// its lease, on every path out (failed request, mismatch, or after the body has been copied).
		lease, uid2 := s.cfg.Router.Acquire(rt), uid
		var once sync.Once
		release := func() { once.Do(func() { lease.Release(); s.cfg.Router.Release(uid2) }) }
		hdr := http.Header{"Range": {fmt.Sprintf("bytes=%d-%d", from, to)}}
		if etag != "" {
			hdr.Set("If-Range", etag)
		}
		resp, err := s.cfg.Agents.client(rt).Content(ctx, uid, s.cfg.Agents.token(rt, auth.PermRead), file, hdr)
		if err != nil {
			release()
			if _, code := classify(err); (code != "route_changed" && code != "mount_changed") || ctx.Err() != nil {
				return nil, err
			}
			last = err
			continue
		}
		c := &chunkResp{resp: resp, release: release, etag: resp.Header.Get("ETag")}
		switch {
		case resp.StatusCode == http.StatusRequestedRangeNotSatisfiable:
			c.start, c.end, c.total = -1, -1, -1
			if _, rest, ok := strings.Cut(resp.Header.Get("Content-Range"), "*/"); ok {
				c.total, _ = strconv.ParseInt(rest, 10, 64)
			}
			return c, nil
		case resp.StatusCode == http.StatusOK && etag == "": // first request: the agent answered with the whole (or an empty) file
			c.start, c.end, c.total = 0, resp.ContentLength-1, resp.ContentLength
			if c.total < 0 {
				c.close()
				return nil, errRouteChanged
			}
			return c, nil
		case resp.StatusCode != http.StatusPartialContent: // 200 on a resume: If-Range did not match, the file is not what we started with
			c.close()
			return nil, errFileChanged
		}
		var ok bool
		if c.start, c.end, c.total, ok = parseContentRange(resp.Header.Get("Content-Range")); !ok || c.start != from || (etag != "" && c.etag != etag) {
			c.close()
			if ok && etag != "" && c.etag != etag {
				return nil, errFileChanged
			}
			last = errRouteChanged
			continue
		}
		return c, nil
	}
	return nil, fmt.Errorf("%w: %v", errRouteChanged, last)
}

// copyBody streams up to want bytes of the sub-response to the client with a pooled buffer. n is how many bytes reached the client.
func copyBody(g *guard, body io.Reader, want int64) (n int64, err error) {
	bp := bufPool.Get().(*[]byte)
	defer bufPool.Put(bp)
	n, err = io.CopyBuffer(g, io.LimitReader(body, want), *bp)
	if err == nil && n < want {
		err = io.ErrUnexpectedEOF
	}
	return
}

func contentDisposition(name string) string {
	fallback := strings.Map(func(r rune) rune {
		if r < 0x20 || r > 0x7e || r == '"' || r == '\\' || r == '%' {
			return '_'
		}
		return r
	}, name)
	var b strings.Builder
	for _, c := range []byte(name) {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("!#$&+-.^_`|~", c) >= 0 {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return fmt.Sprintf("attachment; filename=%q; filename*=UTF-8''%s", fallback, b.String())
}

// download proxies a file as a series of Range sub-requests of ChunkSize. Each sub-request re-resolves the route, so a
// route change between chunks is invisible. A failing sub-request is retried from the first byte the client has not
// received. Once the headers are sent, an unrecoverable failure aborts the connection instead of ending the body early.
func (s *Server) download(w http.ResponseWriter, r *http.Request, p *pctx, file string) {
	uid := p.info.UID
	if !s.slots.acquire(uid) {
		writeErr(w, errTooMany)
		return
	}
	defer s.slots.release(uid)
	ctx := r.Context()
	chunk := s.cfg.ChunkSize
	cr := parseRange(r.Header.Get("Range"))

	// First sub-request: it also tells us size and ETag.
	from, to := int64(0), chunk-1
	switch cr.kind {
	case 1:
		from, to = cr.start, cr.start+chunk-1
		if cr.end >= 0 {
			to = min(to, cr.end)
		}
	case 2, 3:
		from, to = 0, 0 // probe
	}
	cur, err := s.fetch(ctx, uid, file, from, to, "")
	if err != nil {
		writeErr(w, err)
		return
	}
	defer func() {
		if cur != nil {
			cur.close()
		}
	}()
	first := cur
	if ir := r.Header.Get("If-Range"); ir != "" && ir != first.etag && cr.kind != 0 {
		cr = clientRange{} // RFC 9110: a stale validator means "send the whole representation"
	}
	status := http.StatusOK
	var start, end int64
	switch {
	case first.total == 0 && cr.kind == 0: // empty file
		start, end = 0, -1
	case first.start < 0: // 416 from the agent
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", first.total))
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		return
	default:
		total := first.total
		switch cr.kind {
		case 0:
			start, end = 0, total-1
		case 1:
			start, end = cr.start, total-1
			if cr.end >= 0 {
				end = min(cr.end, total-1)
			}
			status = http.StatusPartialContent
		case 2:
			start, end = max(0, total-cr.start), total-1
			status = http.StatusPartialContent
		case 3:
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", total))
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
	}
	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Accept-Ranges", "bytes")
	h.Set("Content-Disposition", contentDisposition(path.Base(file)))
	h.Set("Content-Length", strconv.FormatInt(end-start+1, 10))
	etag := first.etag
	if etag != "" {
		h.Set("ETag", etag)
	}
	if lm := first.resp.Header.Get("Last-Modified"); lm != "" {
		h.Set("Last-Modified", lm)
	}
	if status == http.StatusPartialContent {
		h.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, first.total))
	}
	w.WriteHeader(status)
	if end < start {
		return
	}
	chunkEnd := min(end, start+chunk-1)
	if cr.kind == 2 || cr.kind == 3 || first.start != start { // the probe did not cover the first chunk of the answer
		cur.close()
		cur = nil
	} else {
		chunkEnd = min(first.end, end)
	}
	g := &guard{w: w}
	rc := http.NewResponseController(w)
	pos, fails := start, 0
	for pos <= end {
		if pos > chunkEnd { // previous chunk complete: next one
			chunkEnd = min(end, pos+chunk-1)
		}
		if cur == nil {
			var err error
			if cur, err = s.fetch(ctx, uid, file, pos, chunkEnd, etag); err != nil { // after a break: only the rest of this chunk
				s.cfg.Logf("download of %s on %s aborted after %d bytes: %v", file, uid, pos-start, err)
				panic(http.ErrAbortHandler) // headers are out: closing the connection is the only honest answer
			}
		}
		n, err := copyBody(g, cur.resp.Body, min(cur.end, chunkEnd)-pos+1)
		pos += n
		cur.close()
		cur = nil
		if g.err != nil {
			return // the client went away
		}
		if err != nil { // the chunk broke mid-body: ask again from the first byte the client lacks
			if fails++; fails > s.cfg.MaxResumes {
				s.cfg.Logf("download of %s on %s aborted after %d bytes: chunk failed %d times: %v", file, uid, pos-start, fails, err)
				panic(http.ErrAbortHandler)
			}
			continue
		}
		fails = 0
		_ = rc.Flush()
	}
}
