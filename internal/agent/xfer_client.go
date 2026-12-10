package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
)

// NDJSONStream is a long agent operation in progress: Next reads one progress event, Result the summary line, Close aborts the
// operation (the agent stops at the next event it cannot write) and releases the connection.
type NDJSONStream struct {
	resp   *http.Response
	dec    *json.Decoder
	cancel context.CancelFunc
	sum    *summaryLine
	done   bool
	err    error
}

// Next decodes one line into v and reports whether there was one. When the summary line has been read, Next returns false.
func (s *NDJSONStream) Next(v any) (bool, error) {
	if s.done {
		return false, nil
	}
	var raw json.RawMessage
	if err := s.dec.Decode(&raw); err != nil {
		s.done = true
		if err == io.EOF {
			return false, nil
		}
		return false, err
	}
	var probe struct {
		Done  bool     `json:"done"`
		Error *wireErr `json:"error"`
	}
	if json.Unmarshal(raw, &probe) == nil && probe.Done {
		var sum summaryLine
		if err := json.Unmarshal(raw, &sum); err != nil {
			return false, err
		}
		if sum.Error != nil {
			s.err = sum.Error.err()
		}
		s.sum, s.done = &sum, true
		return false, nil
	}
	return true, json.Unmarshal(raw, v)
}

// Result is the summary, if the stream has reached it. err is the operation's final error (from the summary line).
func (s *NDJSONStream) Result() (summaryLine, bool, error) {
	if !s.done {
		for {
			var discard json.RawMessage
			ok, err := s.Next(&discard)
			if err != nil {
				return summaryLine{}, false, err
			}
			if !ok {
				break
			}
		}
	}
	if s.err != nil {
		return summaryLine{}, false, s.err
	}
	if s.sum == nil {
		return summaryLine{}, false, fmt.Errorf("agent: the progress stream ended without a summary")
	}
	return *s.sum, true, nil
}

// Close aborts the operation and closes the connection. It is idempotent.
func (s *NDJSONStream) Close() error {
	if s.cancel != nil {
		s.cancel()
	}
	if s.resp != nil && s.resp.Body != nil {
		return s.resp.Body.Close()
	}
	return nil
}

// TransferResult is what Copy, Move and Pull return in their summary (Summary().Path/…).
func (s *NDJSONStream) Summary() (TransferResult, error) {
	sum, ok, err := s.Result()
	if err != nil {
		return TransferResult{}, err
	}
	if !ok {
		return TransferResult{}, fmt.Errorf("agent: no summary")
	}
	return TransferResult{Path: sum.Path, Files: sum.Files, Bytes: sum.Bytes, Skipped: sum.Skipped, Failed: sum.Failed}, nil
}

// ChmodSummary is what a recursive chmod returns.
func (s *NDJSONStream) ChmodSummary() (ChmodResult, error) {
	sum, ok, err := s.Result()
	if err != nil {
		return ChmodResult{}, err
	}
	if !ok || sum.Chmod == nil {
		return ChmodResult{Files: sum.Files, Failed: sum.Failed}, nil
	}
	return *sum.Chmod, nil
}

// post starts a streamed operation. A non-200 answer before the stream starts is returned as an error.
func (c *Client) post(ctx context.Context, uid, tok, op string, body any, srcTok ...string) (*NDJSONStream, error) {
	j, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	u := c.Base + "/v1/volumes/" + url.PathEscape(uid) + "/" + op
	req, err := http.NewRequestWithContext(ctx, "POST", u, bytes.NewReader(j))
	if err != nil {
		cancel()
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	if len(srcTok) > 0 && srcTok[0] != "" {
		req.Header.Set(SourceTokenHeader, srcTok[0])
	}
	h := c.HTTP
	if h == nil {
		h = http.DefaultClient
	}
	resp, err := h.Do(req)
	if err != nil {
		cancel()
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		defer cancel()
		return nil, decodeErr(resp)
	}
	return &NDJSONStream{resp: resp, dec: json.NewDecoder(bufio.NewReader(resp.Body)), cancel: cancel}, nil
}

// Copy copies within one agent: same volume or two volumes it serves. tok is a write token for DstUID; srcTok a read token for
// SrcUID, required when the volumes differ.
func (c *Client) Copy(ctx context.Context, tok, srcTok string, r CopyRequest) (*NDJSONStream, error) {
	return c.post(ctx, r.DstUID, tok, "copy", transferBody{SrcUID: r.SrcUID, SrcPath: r.SrcPath, DstUID: r.DstUID, DstPath: r.DstPath, Conflict: r.Conflict}, srcTok)
}

// Move is Copy that deletes each source file as it lands; srcTok must carry write when the volumes differ.
func (c *Client) Move(ctx context.Context, tok, srcTok string, r MoveRequest) (*NDJSONStream, error) {
	return c.post(ctx, r.DstUID, tok, "move", transferBody{SrcUID: r.SrcUID, SrcPath: r.SrcPath, DstUID: r.DstUID, DstPath: r.DstPath, Conflict: r.Conflict}, srcTok)
}

// Pull makes this agent fetch from another agent.
func (c *Client) Pull(ctx context.Context, tok string, r PullRequest) (*NDJSONStream, error) {
	return c.post(ctx, r.DstUID, tok, "pull", transferBody{SrcUID: r.SrcUID, SrcPath: r.SrcPath, SrcAgent: r.SrcAgent, SrcToken: r.SrcToken,
		DstUID: r.DstUID, DstPath: r.DstPath, Conflict: r.Conflict, Chunk: r.Chunk})
}

// Chmod changes permissions and ownership. Non-recursive calls complete synchronously on the agent but travel as the same stream.
func (c *Client) Chmod(ctx context.Context, tok string, r ChmodRequest) (ChmodResult, error) {
	st, err := c.ChmodStream(ctx, tok, r)
	if err != nil {
		return ChmodResult{}, err
	}
	defer st.Close()
	return st.ChmodSummary()
}

// ChmodStream is Chmod with progress, for recursive calls.
func (c *Client) ChmodStream(ctx context.Context, tok string, r ChmodRequest) (*NDJSONStream, error) {
	return c.post(ctx, r.VolUID, tok, "chmod", r)
}
