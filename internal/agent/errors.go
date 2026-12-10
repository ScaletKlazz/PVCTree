// Package agent serves one PVC filesystem over HTTP, optionally through isolated worker processes.
package agent

import (
	"errors"
	"io/fs"
	"net/http"
)

var (
	ErrInvalidPath   = errors.New("agent: invalid path")
	ErrPathEscape    = errors.New("agent: path escapes volume")
	ErrReadOnly      = errors.New("agent: volume is read-only")
	ErrTimeout       = errors.New("agent: operation timed out")
	ErrQuarantined   = errors.New("agent: volume quarantined")
	ErrWorkerPool    = errors.New("agent: too many stuck workers")
	ErrWorkerStart   = errors.New("agent: worker process did not start")
	ErrUnauthorized  = errors.New("agent: unauthorized")
	ErrForbidden     = errors.New("agent: forbidden")
	ErrStaleRoute    = errors.New("agent: stale route generation")
	ErrUnknownVolume = errors.New("agent: unknown volume")
	ErrMountChanged  = errors.New("agent: volume mount changed")
	ErrReleased      = errors.New("agent: volume released")
	ErrBadRequest    = errors.New("agent: bad request")
	ErrFileChanged   = errors.New("agent: the source file changed during the transfer")
	ErrInvalidTarget = errors.New("agent: destination is inside the source")
	ErrInvalidMode   = errors.New("agent: invalid mode")
	ErrPermission    = errors.New("agent: permission denied")
	ErrChecksum      = errors.New("agent: checksum mismatch")
	ErrIncomplete    = errors.New("agent: upload incomplete")
	ErrBadPart       = errors.New("agent: part does not match its declared size")
)

// codes is the stable wire vocabulary shared by the HTTP API and the worker pipe.
var codes = []struct {
	code   string
	err    error
	status int
}{
	{"unauthorized", ErrUnauthorized, http.StatusUnauthorized},
	{"forbidden", ErrForbidden, http.StatusForbidden},
	{"stale_route", ErrStaleRoute, http.StatusConflict},
	{"unknown_volume", ErrUnknownVolume, http.StatusNotFound},
	{"not_found", fs.ErrNotExist, http.StatusNotFound},
	{"exists", fs.ErrExist, http.StatusConflict},
	{"invalid_path", ErrInvalidPath, http.StatusBadRequest},
	{"path_escape", ErrPathEscape, http.StatusForbidden},
	{"read_only", ErrReadOnly, http.StatusForbidden},
	{"timeout", ErrTimeout, http.StatusGatewayTimeout},
	{"quarantined", ErrQuarantined, http.StatusServiceUnavailable},
	{"worker_pool", ErrWorkerPool, http.StatusServiceUnavailable},
	{"worker_start", ErrWorkerStart, http.StatusServiceUnavailable},
	{"mount_changed", ErrMountChanged, http.StatusConflict},
	{"released", ErrReleased, http.StatusServiceUnavailable},
	{"bad_request", ErrBadRequest, http.StatusBadRequest},
	{"file_changed", ErrFileChanged, http.StatusConflict},
	{"invalid_target", ErrInvalidTarget, http.StatusBadRequest},
	{"invalid_mode", ErrInvalidMode, http.StatusBadRequest},
	{"permission_denied", ErrPermission, http.StatusForbidden},
	{"checksum_mismatch", ErrChecksum, http.StatusBadRequest},
	{"incomplete", ErrIncomplete, http.StatusConflict},
	{"bad_part", ErrBadPart, http.StatusBadRequest},
}

type wireErr struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func toWire(err error) *wireErr {
	if err == nil {
		return nil
	}
	for _, c := range codes {
		if errors.Is(err, c.err) {
			return &wireErr{c.code, err.Error()}
		}
	}
	return &wireErr{"internal", err.Error()}
}

func (w *wireErr) status() int {
	for _, c := range codes {
		if c.code == w.Code {
			return c.status
		}
	}
	return http.StatusInternalServerError
}

// remoteErr keeps the remote message while errors.Is matches the sentinel.
type remoteErr struct {
	msg  string
	base error
}

func (e *remoteErr) Error() string { return e.msg }
func (e *remoteErr) Unwrap() error { return e.base }

func (w *wireErr) err() error {
	for _, c := range codes {
		if c.code == w.Code {
			return &remoteErr{w.Message, c.err}
		}
	}
	return &remoteErr{w.Message, nil}
}
