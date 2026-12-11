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
	"strconv"

	"pvc-gateway/internal/indexer"
)

// Client talks to a Server. Errors map back to the package sentinels and io/fs errors.
type Client struct {
	Base string
	HTTP *http.Client
}

func (c *Client) open(ctx context.Context, method, uid, tok, op string, q url.Values) (*http.Response, error) {
	return c.do(ctx, method, uid, tok, op, q, nil, -1, nil, false)
}

// do sends one request. bodyLen is the exact body length (required when body != nil, so nothing is chunked).
// passThrough returns 304 and 416 responses to the caller instead of turning them into errors.
func (c *Client) do(ctx context.Context, method, uid, tok, op string, q url.Values, body io.Reader, bodyLen int64, hdr http.Header, passThrough bool) (*http.Response, error) {
	u := c.Base + "/v1/volumes/" + url.PathEscape(uid) + "/" + op + "?" + q.Encode()
	if body != nil && bodyLen == 0 {
		body = http.NoBody
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.ContentLength = bodyLen
	}
	for k, v := range hdr {
		req.Header[k] = v
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	h := c.HTTP
	if h == nil {
		h = http.DefaultClient
	}
	resp, err := h.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 && !(passThrough && (resp.StatusCode == http.StatusNotModified || resp.StatusCode == http.StatusRequestedRangeNotSatisfiable)) {
		defer resp.Body.Close()
		var we wireErr
		if json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&we) != nil || we.Code == "" {
			return nil, fmt.Errorf("agent: HTTP %d", resp.StatusCode)
		}
		return nil, we.err()
	}
	return resp, nil
}

func (c *Client) call(ctx context.Context, method, uid, tok, op string, q url.Values, out any) error {
	resp, err := c.open(ctx, method, uid, tok, op, q)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func pathQ(p string) url.Values { return url.Values{"path": {p}} }

func (c *Client) Stat(ctx context.Context, uid, tok, p string) (e indexer.Entry, err error) {
	err = c.call(ctx, "GET", uid, tok, "stat", pathQ(p), &e)
	return
}

// Scan streams batches to emit; an emit error stops the stream and is returned.
func (c *Client) Scan(ctx context.Context, uid, tok, p string, emit func([]indexer.Entry) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	resp, err := c.open(ctx, "GET", uid, tok, "scan", pathQ(p))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	dec := json.NewDecoder(bufio.NewReader(resp.Body))
	for {
		var l scanLine
		if err := dec.Decode(&l); err != nil {
			if err == io.EOF {
				err = io.ErrUnexpectedEOF // stream ended without a done line
			}
			return err
		}
		switch {
		case l.Error != nil:
			return l.Error.err()
		case l.Done:
			return nil
		}
		if err := emit(l.Entries); err != nil {
			return err
		}
	}
}

func (c *Client) Mkdir(ctx context.Context, uid, tok, p string) error {
	return c.call(ctx, "POST", uid, tok, "mkdir", pathQ(p), nil)
}

// Mkdirs creates a batch of directories (with parents) in one call.
func (c *Client) Mkdirs(ctx context.Context, tok, uid string, paths []string) (MkdirsResult, error) {
	var res MkdirsResult
	body, err := json.Marshal(map[string][]string{"paths": paths})
	if err != nil {
		return res, err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", c.Base+"/v1/volumes/"+url.PathEscape(uid)+"/mkdirs", bytes.NewReader(body))
	if err != nil {
		return res, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	h := c.HTTP
	if h == nil {
		h = http.DefaultClient
	}
	resp, err := h.Do(req)
	if err != nil {
		return res, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return res, decodeErr(resp)
	}
	return res, json.NewDecoder(resp.Body).Decode(&res)
}

func (c *Client) Rename(ctx context.Context, uid, tok, from, to string) error {
	return c.call(ctx, "POST", uid, tok, "rename", url.Values{"from": {from}, "to": {to}}, nil)
}

func (c *Client) Remove(ctx context.Context, uid, tok, p string, recursive bool) error {
	q := pathQ(p)
	if recursive {
		q.Set("recursive", "true")
	}
	return c.call(ctx, "POST", uid, tok, "remove", q, nil)
}

func (c *Client) Fence(ctx context.Context, uid, tok string) error {
	return c.call(ctx, "POST", uid, tok, "fence", nil, nil)
}

func (c *Client) Generation(ctx context.Context, uid, tok string) (uint64, error) {
	var out struct {
		Gen uint64 `json:"gen"`
	}
	err := c.call(ctx, "GET", uid, tok, "fence", nil, &out)
	return out.Gen, err
}

// Content opens a file for streaming. Conditional and Range headers in hdr are forwarded; the caller
// owns resp.Body and must check resp.StatusCode (200, 206, 304 and 416 are returned as is).
func (c *Client) Content(ctx context.Context, uid, tok, p string, hdr http.Header) (*http.Response, error) {
	return c.do(ctx, "GET", uid, tok, "content", pathQ(p), nil, -1, hdr, true)
}

// PutPart streams one part (size bytes) into the upload's temp file at offset.
func (c *Client) PutPart(ctx context.Context, uid, tok, id string, n int, offset, size int64, sha256hex string, body io.Reader) error {
	hdr := http.Header{"X-Content-Sha256": {sha256hex}, "Content-Type": {"application/octet-stream"}}
	q := url.Values{"offset": {strconv.FormatInt(offset, 10)}, "size": {strconv.FormatInt(size, 10)}}
	resp, err := c.do(ctx, "PUT", uid, tok, "uploads/"+url.PathEscape(id)+"/parts/"+strconv.Itoa(n), q, body, size, hdr, false)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

// PutFile uploads a whole small file in one request.
func (c *Client) PutFile(ctx context.Context, uid, tok, p string, size int64, sha256hex string, body io.Reader) (PutFileResult, error) {
	hdr := http.Header{"X-Content-Sha256": {sha256hex}, "Content-Type": {"application/octet-stream"}}
	q := pathQ(p)
	q.Set("size", strconv.FormatInt(size, 10))
	resp, err := c.do(ctx, "PUT", uid, tok, "file", q, body, size, hdr, false)
	if err != nil {
		return PutFileResult{}, err
	}
	defer resp.Body.Close()
	var out PutFileResult
	err = json.NewDecoder(resp.Body).Decode(&out)
	return out, err
}

// CompleteUpload commits the temp file to path and returns the new entry and the whole-file SHA-256.
func (c *Client) CompleteUpload(ctx context.Context, uid, tok, id, p string, size int64) (indexer.Entry, string, error) {
	var out UploadResult
	q := pathQ(p)
	q.Set("size", strconv.FormatInt(size, 10))
	err := c.call(ctx, "POST", uid, tok, "uploads/"+url.PathEscape(id)+"/complete", q, &out)
	return out.Entry, out.SHA256, err
}

func (c *Client) AbortUpload(ctx context.Context, uid, tok, id string) error {
	return c.call(ctx, "DELETE", uid, tok, "uploads/"+url.PathEscape(id), nil, nil)
}

// Release cancels the volume's in-flight requests on the agent and makes it stop serving the volume.
func (c *Client) Release(ctx context.Context, uid, tok string) error {
	return c.call(ctx, "POST", uid, tok, "release", nil, nil)
}
