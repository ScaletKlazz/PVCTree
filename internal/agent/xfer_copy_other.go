//go:build !linux

package agent

import (
	"context"
	"io"
)

// copyFileRange: the kernel copy is a Linux feature; everywhere else the buffered loop is used.
func copyFileRange(context.Context, io.Writer, io.Reader, uintptr, uintptr, io.Writer, func(int64) error) (int64, error, bool) {
	return 0, nil, false
}
