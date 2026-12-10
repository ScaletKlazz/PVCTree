package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"strings"
)

// MaxMkdirs bounds one batch: a folder upload with more directories sends several batches.
const MaxMkdirs = 2000

// MkdirsResult counts one batch; existing directories are not an error (folder upload merges into them).
type MkdirsResult struct {
	Created int      `json:"created"`
	Existed int      `json:"existed"`
	Failed  []Failed `json:"failed"`
}

// Mkdirs creates every path and any missing parents, in one root, with the same path checks as Mkdir.
// Per-path failures (a file in the way, an escaping path) are reported; they do not stop the batch.
func (l LocalFS) Mkdirs(ctx context.Context, v Volume, paths []string) (MkdirsResult, error) {
	res := MkdirsResult{Failed: []Failed{}}
	if v.ReadOnly {
		return res, ErrReadOnly
	}
	if len(paths) > MaxMkdirs {
		return res, fmt.Errorf("%w: at most %d directories per request", ErrBadRequest, MaxMkdirs)
	}
	root, err := os.OpenRoot(v.Path)
	if err != nil {
		return res, err
	}
	defer root.Close()
	done := map[string]bool{} // created or known to exist in this batch
	fail := func(p string, err error) {
		res.Failed = append(res.Failed, Failed{Path: p, Code: codeOf(err), Err: err})
	}
	for _, p := range paths {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		if strings.Contains(p, "..") { // reject instead of letting Clean fold it into something else
			fail(p, ErrInvalidPath)
			continue
		}
		rel, err := relPath(p)
		if err == nil && (rel == "." || reserved(rel)) {
			err = ErrInvalidPath
		}
		if err == nil {
			err = guard(v, resolve{rel, false})
		}
		if err != nil {
			fail(p, err)
			continue
		}
		parts := strings.Split(rel, "/")
		var perr error
		for i := range parts {
			sub := path.Join(parts[:i+1]...)
			if done[sub] {
				continue
			}
			err := root.Mkdir(sub, 0o755)
			switch {
			case err == nil:
				res.Created++
			case errors.Is(err, fs.ErrExist):
				if fi, serr := root.Lstat(sub); serr != nil || !fi.IsDir() {
					err = fmt.Errorf("%w: %s is not a directory", fs.ErrExist, sub)
					perr = err
				} else if i == len(parts)-1 {
					res.Existed++
				}
			default:
				perr = mapErr(err)
			}
			if perr != nil {
				break
			}
			done[sub] = true
		}
		if perr != nil {
			fail(p, perr)
		}
	}
	return res, nil
}
