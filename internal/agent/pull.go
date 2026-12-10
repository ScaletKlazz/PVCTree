package agent

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
)

// PullDetailed copies srcPath from the agent at srcAgent into dstPath of dstVol (design §4): 1 MiB ranges by default, with If-Range, so a
// source file that changes mid-pull fails the file instead of mixing two versions; a hidden temp file, hashed while writing,
// verified and renamed into place. chunk<=0 means 1 MiB. It never buffers a whole chunk.
func (l LocalFS) PullDetailed(ctx context.Context, dstVol Volume, dstPath, srcAgent, srcToken, srcPath, srcUID string, c Conflict, chunk int64, emit func(Progress) error) (TransferResult, error) {
	res := TransferResult{Path: dstPath, Failed: []Failed{}}
	c = c.or()
	if !c.Valid() {
		return res, fmt.Errorf("%w: conflict %q", ErrInvalidPath, c)
	}
	if dstVol.ReadOnly {
		return res, ErrReadOnly
	}
	dr, err := relPath(dstPath)
	if err != nil {
		return res, err
	}
	if dr == "." || reserved(dr) {
		return res, ErrInvalidPath
	}
	if err := guard(dstVol, resolve{dr, false}); err != nil {
		return res, err
	}
	if chunk <= 0 {
		chunk = 1 << 20
	}
	root, err := os.OpenRoot(dstVol.Path)
	if err != nil {
		return res, err
	}
	defer root.Close()
	t := &xfer{ctx: ctx, copyOnly: true, conflict: c, emit: emit, res: &res, dstVol: dstVol, dstRoot: root}
	if err := t.pullFile(dr, srcAgent, srcToken, srcPath, srcUID, chunk); err != nil {
		return res, err
	}
	return res, nil
}

// Pull copies one file; it is PullDetailed without the result.
func (l LocalFS) Pull(ctx context.Context, dstVol Volume, dstPath, srcAgent, srcToken, srcPath, srcUID string, c Conflict, chunk int64, emit func(Progress) error) error {
	_, err := l.PullDetailed(ctx, dstVol, dstPath, srcAgent, srcToken, srcPath, srcUID, c, chunk, emit)
	return err
}

func (t *xfer) pullFile(dst, srcAgent, srcToken, srcPath, srcUID string, chunk int64) error {
	target, skip, err := t.resolveName(dst)
	if err != nil || skip {
		return err
	}
	tmp, out, err := t.tempFor(target)
	if err != nil {
		return err
	}
	h := sha256.New()
	n, err := t.fetch(t.ctx, out, h, srcAgent, srcToken, srcUID, srcPath, chunk)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = t.root().Remove(tmp)
		return err
	}
	if err := t.root().Chmod(tmp, 0o644); err != nil && !errors.Is(err, fs.ErrPermission) {
		_ = t.root().Remove(tmp)
		return mapErr(err)
	}
	if err := t.commit(tmp, target); err != nil {
		_ = t.root().Remove(tmp)
		return err
	}
	if err := t.verifySum(target, h.Sum(nil)); err != nil {
		return err
	}
	t.res.Path = "/" + target
	t.res.Files = 1
	t.res.Bytes = n
	return t.progress(Progress{Path: "/" + srcPath, FileDone: true}) // bytes were reported per range
}

// fetch pulls the source in chunk-sized ranges. etag is pinned from the first answer and sent as If-Range from then on: a 200
// instead of a 206 means the file changed, which fails this file (errFileChanged) rather than mixing two versions.
func (t *xfer) fetch(ctx context.Context, out, h io.Writer, srcAgent, token, srcUID, srcPath string, chunk int64) (int64, error) {
	var total int64
	var etag string
	for {
		hdr := http.Header{"Range": {fmt.Sprintf("bytes=%d-%d", total, total+chunk-1)}}
		if etag != "" {
			hdr.Set("If-Range", etag)
		}
		resp, err := t.content(ctx, srcAgent, token, srcUID, srcPath, hdr)
		if err != nil {
			return total, err
		}
		err = func() error {
			defer resp.Body.Close()
			switch {
			case resp.StatusCode == http.StatusOK && etag != "":
				return fmt.Errorf("%w: %s", ErrFileChanged, srcPath)
			case resp.StatusCode != http.StatusPartialContent && resp.StatusCode != http.StatusOK:
				return decodeErr(resp)
			}
			if etag == "" {
				etag = resp.Header.Get("ETag")
			}
			k, _, cerr := copyStream(ctx, out, resp.Body, h, func(k int64) error {
				return t.progress(Progress{Path: "/" + srcPath, Bytes: k})
			})
			total += k
			if cerr != nil {
				return cerr
			}
			if resp.StatusCode == http.StatusOK || wholeRange(resp.Header.Get("Content-Range"), total) || k == 0 {
				return io.EOF // done: the last range covered the rest of the file
			}
			return nil
		}()
		if errors.Is(err, io.EOF) {
			return total, nil
		}
		if err != nil {
			return total, err
		}
	}
}

// wholeRange reports whether a Content-Range "bytes a-b/size" ends at the file's end (total == size).
func wholeRange(cr string, total int64) bool {
	_, size, ok := strings.Cut(cr, "/")
	if !ok {
		return false
	}
	n, err := strconv.ParseInt(size, 10, 64)
	return err == nil && n == total
}

// content asks the source agent for a byte range of the file.
func (t *xfer) content(ctx context.Context, srcAgent, token, uid, p string, hdr http.Header) (*http.Response, error) {
	if uid == "" {
		return nil, fmt.Errorf("%w: the source PVC UID is required", ErrInvalidPath)
	}
	u := "http://" + strings.TrimPrefix(strings.TrimPrefix(srcAgent, "http://"), "https://") +
		"/v1/volumes/" + url.PathEscape(uid) + "/content?path=" + url.QueryEscape(p)
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return nil, err
	}
	for k, v := range hdr {
		req.Header[k] = v
	}
	req.Header.Set("Authorization", "Bearer "+token)
	hc := t.http
	if hc == nil {
		hc = http.DefaultClient
	}
	return hc.Do(req)
}

// decodeErr turns an agent error body into its error.
func decodeErr(resp *http.Response) error {
	var we wireErr
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&we) == nil && we.Code != "" {
		return we.err()
	}
	return fmt.Errorf("agent: HTTP %d", resp.StatusCode)
}
