package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"pvc-gateway/internal/auth"
)

// Wire types of the agent transfer endpoints. The gateway API of design §6 is built on these; they are also used directly by the
// gateway for a cross-agent pull.

type CopyRequest struct {
	SrcUID, SrcPath string
	DstUID, DstPath string
	Conflict        Conflict
}

// MoveRequest is a CopyRequest: a move is a copy that also deletes each source as it lands.
type MoveRequest = CopyRequest

type PullRequest struct {
	SrcUID   string // the volume the source agent serves
	SrcPath  string
	SrcAgent string // host:port of the source agent (no scheme)
	SrcToken string // read token for the source agent, signed by the gateway
	DstUID   string // the volume this agent serves
	DstPath  string
	Conflict Conflict
	Chunk    int64 // 0 = 1 MiB
}

type ChmodRequest struct {
	VolUID    string   `json:"uid"`
	Paths     []string `json:"paths"`
	Mode      *uint32  `json:"mode,omitempty"`
	Owner     *int     `json:"owner,omitempty"` // uid to set
	Group     *int     `json:"group,omitempty"` // gid to set
	Recursive bool     `json:"recursive"`
}

type transferBody struct {
	SrcUID   string   `json:"srcUid"`
	SrcPath  string   `json:"srcPath"`
	DstUID   string   `json:"dstUid"`
	DstPath  string   `json:"dstPath"`
	Conflict Conflict `json:"conflict,omitempty"`
	SrcAgent string   `json:"srcAgent,omitempty"`
	SrcToken string   `json:"srcToken,omitempty"`
	Chunk    int64    `json:"chunk,omitempty"`
}

// summaryLine is the last NDJSON line of every long operation: the totals the gateway turns into job state.
type summaryLine struct {
	Done    bool         `json:"done"`
	Path    string       `json:"path,omitempty"`
	Files   int64        `json:"files"`
	Bytes   int64        `json:"bytes"`
	Skipped int          `json:"skipped"`
	Failed  []Failed     `json:"failed,omitempty"`
	Chmod   *ChmodResult `json:"chmod,omitempty"`
	Error   *wireErr     `json:"error,omitempty"`
}

// progressWriter streams NDJSON progress lines and the final summary, flushing each line so the gateway sees progress live.
type progressWriter struct {
	w       http.ResponseWriter
	enc     *json.Encoder
	rc      *http.ResponseController
	started bool
}

func newProgressWriter(w http.ResponseWriter) *progressWriter {
	return &progressWriter{w: w, enc: json.NewEncoder(w), rc: http.NewResponseController(w)}
}

// start sends the status line: from here on the body is a progress stream, so errors travel as a final line.
func (p *progressWriter) start() {
	p.w.Header().Set("Content-Type", "application/x-ndjson")
	p.w.WriteHeader(http.StatusOK)
}

// send starts the stream on first use: errors found before any progress (auth, paths, conflicts) stay plain HTTP errors.
func (p *progressWriter) send(v any) error {
	if !p.started {
		p.start()
		p.started = true
	}
	if err := p.enc.Encode(v); err != nil {
		return err
	}
	return p.rc.Flush()
}

// progress is the Ops callback. A failed entry is reported and the transfer goes on; a write error (the gateway closed the
// request) cancels the operation.
func (p *progressWriter) progress(ev Progress) error {
	if ev.Err == nil {
		return p.send(ev)
	}
	return p.send(struct {
		Progress
		Error *wireErr `json:"error,omitempty"`
	}{ev, toWire(ev.Err)})
}

func (s *Server) xferRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/volumes/{uid}/copy", s.xferHandler(s.doCopy))
	mux.HandleFunc("POST /v1/volumes/{uid}/move", s.xferHandler(s.doMove))
	mux.HandleFunc("POST /v1/volumes/{uid}/pull", s.xferHandler(s.doPull))
	mux.HandleFunc("POST /v1/volumes/{uid}/chmod", s.xferHandler(s.doChmod))
}

// xferHandler reads the JSON body, opens the progress stream, runs the operation and closes the stream with a summary or an error.
func (s *Server) xferHandler(op func(*progressWriter, *http.Request, []byte) error) http.HandlerFunc {
	return s.guard(auth.PermWrite, func(w http.ResponseWriter, r *http.Request, _ Volume) {
		body, err := readBody(r, 1<<20)
		if err != nil {
			writeErr(w, err) // nothing has been streamed yet: a normal error response
			return
		}
		pw := newProgressWriter(w)
		if err := op(pw, r, body); err != nil {
			if !pw.started {
				writeErr(w, err)
				return
			}
			_ = pw.send(summaryLine{Done: true, Error: toWire(err)})
		}
	})
}

// claims verifies the bearer token and returns it.
func (s *Server) claims(r *http.Request) (auth.AgentClaims, error) {
	var c auth.AgentClaims
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || s.Tokens.Verify(tok, &c) != nil {
		return c, ErrUnauthorized
	}
	return c, nil
}

// SourceTokenHeader carries the second token when an operation touches two volumes served by this agent: the bearer token
// authorises the destination (write), this one the source (read for copy, write for move). One leaked read token can never write.
const SourceTokenHeader = "X-Source-Token"

func (s *Server) checkTok(tok, uid, need string) (Volume, error) {
	var c auth.AgentClaims
	if tok == "" || s.Tokens.Verify(tok, &c) != nil {
		return Volume{}, ErrUnauthorized
	}
	if c.UID != uid || !auth.Allows(c.Perm, need) {
		return Volume{}, ErrForbidden
	}
	s.mu.Lock()
	stale := c.Gen < s.fence[c.UID]
	s.mu.Unlock()
	if stale {
		return Volume{}, ErrStaleRoute
	}
	v, ok := s.Volumes(uid)
	if !ok {
		return Volume{}, ErrUnknownVolume
	}
	return v, nil
}

// pair authorises src and dst: one bearer token when they are the same volume, otherwise bearer (dst, write) + X-Source-Token (src).
func (s *Server) pair(r *http.Request, srcUID, dstUID, srcNeed string) (src, dst Volume, err error) {
	bearer, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if srcUID == dstUID {
		v, err := s.checkTok(bearer, dstUID, auth.PermWrite)
		return v, v, err
	}
	if dst, err = s.checkTok(bearer, dstUID, auth.PermWrite); err != nil {
		return
	}
	src, err = s.checkTok(r.Header.Get(SourceTokenHeader), srcUID, srcNeed)
	return
}

// checkVols: the token is bound to one volume UID; the operation names the volumes it needs. The token must be for the volume
// whose permission is checked, with at least need.
func (s *Server) checkVols(r *http.Request, uid, need string) (Volume, error) {
	if uid != r.PathValue("uid") {
		return Volume{}, ErrForbidden
	}
	tok, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return s.checkTok(tok, uid, need)
}

// The outer guard tracks the destination. Cross-volume operations must also be
// cancelled when their source mount is released.
func (s *Server) beginPair(r *http.Request, b transferBody, need string) (context.Context, Volume, Volume, func(), error) {
	if b.DstUID != r.PathValue("uid") {
		return nil, Volume{}, Volume{}, nil, ErrForbidden
	}
	src, dst, err := s.pair(r, b.SrcUID, b.DstUID, need)
	if err != nil {
		return nil, src, dst, nil, err
	}
	if b.SrcUID == b.DstUID {
		return r.Context(), src, dst, func() {}, nil
	}
	var c auth.AgentClaims
	if err := s.Tokens.Verify(r.Header.Get(SourceTokenHeader), &c); err != nil {
		return nil, src, dst, nil, ErrUnauthorized
	}
	ctx, src, done, err := s.begin(r.Context(), c)
	return ctx, src, dst, done, err
}

func (s *Server) doCopy(pw *progressWriter, r *http.Request, body []byte) error {
	var b transferBody
	if err := json.Unmarshal(body, &b); err != nil {
		return fmt.Errorf("%w: body must be a JSON transfer request", ErrBadRequest)
	}
	ctx, src, dst, finish, err := s.beginPair(r, b, auth.PermRead)
	if err != nil {
		return err
	}
	defer finish()
	sum, err := s.Ops.CopyLocalDetailed(ctx, src, b.SrcPath, dst, b.DstPath, b.Conflict, pw.progress)
	if err != nil {
		return err
	}
	return pw.send(summary(sum))
}

func (s *Server) doMove(pw *progressWriter, r *http.Request, body []byte) error {
	var b transferBody
	if err := json.Unmarshal(body, &b); err != nil {
		return fmt.Errorf("%w: body must be a JSON transfer request", ErrBadRequest)
	}
	ctx, src, dst, finish, err := s.beginPair(r, b, auth.PermWrite) // moving deletes the source: write on both
	if err != nil {
		return err
	}
	defer finish()
	sum, err := s.Ops.MoveLocalDetailed(ctx, src, b.SrcPath, dst, b.DstPath, b.Conflict, pw.progress)
	if err != nil {
		return err
	}
	return pw.send(summary(sum))
}

func (s *Server) doPull(pw *progressWriter, r *http.Request, body []byte) error {
	var b transferBody
	if err := json.Unmarshal(body, &b); err != nil {
		return fmt.Errorf("%w: body must be a JSON transfer request", ErrBadRequest)
	}
	dst, err := s.checkVols(r, b.DstUID, auth.PermWrite) // this agent writes into its own volume
	if err != nil {
		return err
	}
	if b.SrcAgent == "" || b.SrcToken == "" {
		return fmt.Errorf("%w: srcAgent and srcToken are required", ErrBadRequest)
	}
	sum, err := s.Ops.PullDetailed(r.Context(), dst, b.DstPath, b.SrcAgent, b.SrcToken, b.SrcPath, b.SrcUID, b.Conflict, b.Chunk, pw.progress)
	if err != nil {
		return err
	}
	return pw.send(summary(sum))
}

func (s *Server) doChmod(pw *progressWriter, r *http.Request, body []byte) error {
	var b ChmodRequest
	if err := json.Unmarshal(body, &b); err != nil {
		return fmt.Errorf("%w: body must be a JSON chmod request", ErrBadRequest)
	}
	v, err := s.checkVols(r, b.VolUID, auth.PermWrite)
	if err != nil {
		return err
	}
	res, err := s.Ops.Chmod(r.Context(), v, b.Paths, &ChmodSpec{Mode: b.Mode, UID: b.Owner, GID: b.Group, Recursive: b.Recursive}, pw.progress)
	if err != nil {
		return err
	}
	return pw.send(summaryLine{Done: true, Files: res.Files, Failed: res.Failed, Chmod: &res})
}

func summary(r TransferResult) summaryLine {
	return summaryLine{Done: true, Path: r.Path, Files: r.Files, Bytes: r.Bytes, Skipped: r.Skipped, Failed: r.Failed}
}
