package agent

import (
	cryptorand "crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
	"time"

	"pvc-gateway/internal/indexer"
)

var cryptoRand = cryptorand.Reader

// uploadDir holds in-flight upload temp files, one per upload id. Normal operations cannot address it.
const uploadDir = ".pvcgw-uploads"

func reserved(rel string) bool {
	first, _, _ := strings.Cut(rel, "/")
	return strings.EqualFold(first, uploadDir) // EqualFold: case-insensitive filesystems
}

func validID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for _, c := range id {
		if c != '-' && c != '_' && (c < '0' || c > '9') && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') {
			return false
		}
	}
	return true
}

// PutPart stages and verifies a part before writing its range into the upload.
// A failed or disconnected retry cannot damage a previously acknowledged range.
// An empty sha256hex skips verification (the gateway always requires a digest).
func (LocalFS) PutPart(v Volume, id string, offset, size int64, body io.Reader, sha256hex string) error {
	if v.ReadOnly {
		return ErrReadOnly
	}
	if !validID(id) {
		return ErrInvalidPath
	}
	if offset < 0 || size < 0 {
		return ErrBadPart
	}
	if err := guard(v, resolve{uploadDir + "/" + id, false}); err != nil {
		return err
	}
	var want []byte
	if sha256hex != "" {
		b, err := hex.DecodeString(sha256hex)
		if err != nil || len(b) != sha256.Size {
			return fmt.Errorf("%w: X-Content-SHA256 is not a hex SHA-256", ErrChecksum)
		}
		want = b
	}
	r, err := os.OpenRoot(v.Path)
	if err != nil {
		return err
	}
	defer r.Close()
	if err := r.Mkdir(uploadDir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return mapErr(err)
	}
	var nonce [16]byte
	if _, err := io.ReadFull(cryptoRand, nonce[:]); err != nil {
		return err
	}
	stage := uploadDir + "/part-" + hex.EncodeToString(nonce[:])
	f, err := r.OpenFile(stage, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return mapErr(err)
	}
	defer func() { _ = f.Close(); _ = r.Remove(stage) }()
	h := sha256.New()
	n, err := copyPooled(f, io.TeeReader(io.LimitReader(body, size+1), h))
	switch {
	case err != nil:
		return err
	case n != size:
		return fmt.Errorf("%w: got %d bytes, declared %d", ErrBadPart, n, size)
	case want != nil && !equal(h.Sum(nil), want):
		return ErrChecksum
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	out, err := r.OpenFile(uploadDir+"/"+id, os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		return mapErr(err)
	}
	_, err = copyPooled(io.NewOffsetWriter(out, offset), f)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return err
}

func equal(a, b []byte) bool { return hex.EncodeToString(a) == hex.EncodeToString(b) }

// CompleteUpload checks the temp file size, hashes it, and renames it to target without replacing anything.
// ponytail: the size check cannot prove every part arrived (sparse holes); the gateway tracks parts.
// ponytail: where RENAME_NOREPLACE is unavailable the exists check and the rename are not atomic together; a target created in
// between is replaced.
func (LocalFS) CompleteUpload(v Volume, id, target string, size int64) (indexer.Entry, string, error) {
	if v.ReadOnly {
		return indexer.Entry{}, "", ErrReadOnly
	}
	if !validID(id) {
		return indexer.Entry{}, "", ErrInvalidPath
	}
	rel, err := relPath(target)
	if err != nil {
		return indexer.Entry{}, "", err
	}
	if rel == "." || reserved(rel) {
		return indexer.Entry{}, "", ErrInvalidPath
	}
	if err := guard(v, resolve{rel, false}, resolve{uploadDir + "/" + id, false}); err != nil {
		return indexer.Entry{}, "", err
	}
	r, err := os.OpenRoot(v.Path)
	if err != nil {
		return indexer.Entry{}, "", err
	}
	defer r.Close()
	tmp := uploadDir + "/" + id
	fi, err := r.Lstat(tmp)
	if err != nil {
		return indexer.Entry{}, "", mapErr(err)
	}
	if !fi.Mode().IsRegular() || fi.Size() != size {
		return indexer.Entry{}, "", fmt.Errorf("%w: temp file is %d bytes, want %d", ErrIncomplete, fi.Size(), size)
	}
	if _, err := r.Lstat(rel); err == nil {
		return indexer.Entry{}, "", fs.ErrExist
	} else if !errors.Is(err, fs.ErrNotExist) {
		return indexer.Entry{}, "", mapErr(err)
	}
	f, err := r.Open(tmp)
	if err != nil {
		return indexer.Entry{}, "", mapErr(err)
	}
	h := sha256.New()
	_, err = copyPooled(h, f)
	f.Close()
	if err != nil {
		return indexer.Entry{}, "", err
	}
	if handled, err := renameNoReplace(v, tmp, rel); handled { // Linux: the exists check above cannot be raced
		if err != nil {
			return indexer.Entry{}, "", err
		}
	} else if err := r.Rename(tmp, rel); err != nil {
		return indexer.Entry{}, "", mapErr(err)
	}
	fi, err = r.Lstat(rel)
	if err != nil {
		return indexer.Entry{}, "", mapErr(err)
	}
	return entryOf(fi), hex.EncodeToString(h.Sum(nil)), nil
}

// AbortUpload removes the temp file; a missing file is success.
func (LocalFS) AbortUpload(v Volume, id string) error {
	if v.ReadOnly {
		return ErrReadOnly
	}
	if !validID(id) {
		return ErrInvalidPath
	}
	if err := guard(v, resolve{uploadDir + "/" + id, false}); err != nil {
		return err
	}
	r, err := os.OpenRoot(v.Path)
	if err != nil {
		return err
	}
	defer r.Close()
	if err := r.Remove(uploadDir + "/" + id); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return mapErr(err)
	}
	return nil
}

// SweepUploads removes temp files that no session has written to for ttl. Part writes refresh the mtime, so a live upload is never
// swept, however old its first part. Only regular files with ids we generate ourselves are touched; directories, symlinks and
// foreign names are left alone.
// ponytail: a session that sends no part for ttl is gone for good (the gateway forgets it after 24h as well); a client that resumes
// later gets 404 and starts over.
func (LocalFS) SweepUploads(v Volume, ttl time.Duration, now time.Time) (int, error) {
	if ttl <= 0 {
		return 0, nil
	}
	if v.ReadOnly {
		return 0, ErrReadOnly
	}
	if err := guard(v, resolve{uploadDir, true}); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return 0, err
	}
	r, err := os.OpenRoot(v.Path)
	if err != nil {
		return 0, err
	}
	defer r.Close()
	d, err := r.Open(uploadDir)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, mapErr(err)
	}
	ents, err := d.ReadDir(-1)
	d.Close()
	if err != nil {
		return 0, err
	}
	n := 0
	for _, e := range ents {
		if !e.Type().IsRegular() || !validID(e.Name()) {
			continue
		}
		fi, err := r.Lstat(uploadDir + "/" + e.Name())
		if err != nil || !fi.Mode().IsRegular() || now.Sub(fi.ModTime()) < ttl {
			continue
		}
		if err := r.Remove(uploadDir + "/" + e.Name()); err == nil {
			n++
		}
	}
	return n, nil
}

// PutFileResult is the outcome of a one-request upload. Existed: the target already held exactly these bytes, nothing was written.
type PutFileResult struct {
	Entry   indexer.Entry `json:"entry"`
	SHA256  string        `json:"sha256"`
	Existed bool          `json:"existed,omitempty"`
}

// PutFile writes a whole small file in one call: stream into a fresh temp file in uploadDir, verify size and SHA-256, then rename
// to target without replacing anything. It is PutPart + CompleteUpload for files that fit in one part, without the session.
//
// A target that already exists as a regular file with the same size and SHA-256 counts as success (Existed): a folder upload that
// is resumed after an interruption, or a retry whose first response was lost, must not fail on every file it already delivered.
// Any other existing target is fs.ErrExist and is left untouched.
func (l LocalFS) PutFile(v Volume, target string, size int64, body io.Reader, sha256hex string) (PutFileResult, error) {
	if v.ReadOnly {
		return PutFileResult{}, ErrReadOnly
	}
	rel, err := relPath(target)
	if err != nil {
		return PutFileResult{}, err
	}
	if rel == "." || reserved(rel) {
		return PutFileResult{}, ErrInvalidPath
	}
	if res, ok, err := l.sameFile(v, rel, size, sha256hex); err != nil || ok {
		return res, err
	}
	var id [12]byte
	if _, err := io.ReadFull(cryptoRand, id[:]); err != nil {
		return PutFileResult{}, err
	}
	tmpID := "pf-" + hex.EncodeToString(id[:])
	if err := l.PutPart(v, tmpID, 0, size, body, sha256hex); err != nil {
		_ = l.AbortUpload(v, tmpID)
		return PutFileResult{}, err
	}
	e, sum, err := l.CompleteUpload(v, tmpID, target, size)
	if err != nil {
		_ = l.AbortUpload(v, tmpID)
		if errors.Is(err, fs.ErrExist) { // created by someone else between the check and the rename: same rule as above
			if res, ok, serr := l.sameFile(v, rel, size, sha256hex); serr == nil && ok {
				return res, nil
			}
		}
		return PutFileResult{}, err
	}
	return PutFileResult{Entry: e, SHA256: sum}, nil
}

// sameFile reports whether rel is a regular file of exactly size bytes whose SHA-256 is sha256hex. ok=false with a nil error means
// "no such file, go ahead"; an existing target that differs (or is not a regular file) is fs.ErrExist.
func (l LocalFS) sameFile(v Volume, rel string, size int64, sha256hex string) (PutFileResult, bool, error) {
	if err := guard(v, resolve{rel, false}); err != nil {
		return PutFileResult{}, false, err
	}
	r, err := os.OpenRoot(v.Path)
	if err != nil {
		return PutFileResult{}, false, err
	}
	defer r.Close()
	fi, err := r.Lstat(rel)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return PutFileResult{}, false, nil
	case err != nil:
		return PutFileResult{}, false, mapErr(err)
	case !fi.Mode().IsRegular() || fi.Size() != size || sha256hex == "":
		return PutFileResult{}, false, fs.ErrExist
	}
	f, err := r.Open(rel)
	if err != nil {
		return PutFileResult{}, false, mapErr(err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := copyPooled(h, io.LimitReader(f, size+1)); err != nil {
		return PutFileResult{}, false, err
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if !strings.EqualFold(sum, sha256hex) {
		return PutFileResult{}, false, fs.ErrExist
	}
	return PutFileResult{Entry: entryOf(fi), SHA256: sum, Existed: true}, true, nil
}
