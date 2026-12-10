//go:build linux

package agent

import (
	"context"
	"errors"
	"io"

	"golang.org/x/sys/unix"
)

// copyFileRange asks the kernel to copy; h is fed afterwards by the caller (the payload is hashed by reading the finished file,
// see xfer.copyRegular, which is what keeps the kernel path honest without a second user-space copy of the data).
// handled=false: not possible here (a filesystem without support, a cross-device pair): the caller uses the buffered loop.
func copyFileRange(ctx context.Context, dst io.Writer, src io.Reader, rfd, wfd uintptr, h io.Writer, report func(int64) error) (int64, error, bool) {
	var total, last int64
	for {
		if err := ctx.Err(); err != nil {
			return total, err, true
		}
		n, err := unix.CopyFileRange(int(rfd), nil, int(wfd), nil, 1<<20, 0)
		if n > 0 {
			total += int64(n)
			if report != nil && total-last >= progressEvery {
				if rerr := report(total - last); rerr != nil {
					return total, rerr, true
				}
				last = total
			}
		}
		switch {
		case err == nil && n == 0:
			if report != nil && total > last {
				if rerr := report(total - last); rerr != nil {
					return total, rerr, true
				}
			}
			return total, nil, true
		case err == nil:
		case errors.Is(err, unix.EXDEV), errors.Is(err, unix.ENOSYS), errors.Is(err, unix.EOPNOTSUPP), errors.Is(err, unix.EINVAL):
			if total == 0 {
				return 0, nil, false
			}
			return total, err, true
		default:
			return total, err, true
		}
	}
}
