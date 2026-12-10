package agent

import (
	"context"
	"io"
	"sync"
)

// bufPool is shared by every buffered copy in the agent (transfers, pulls): 64 KiB, reused, so memory does not grow with the
// number of concurrent jobs.
var bufPool = sync.Pool{New: func() any { b := make([]byte, 64<<10); return &b }}

// copyPooled is io.Copy with a buffer from bufPool. io.Copy allocates a fresh 32 KiB buffer whenever neither side implements
// ReaderFrom/WriterTo (an *os.File behind io.OffsetWriter, a hash.Hash): for a folder of small files that was most of the
// per-file garbage. The buffer type hides ReaderFrom/WriterTo on purpose, so the pooled buffer is always the one used.
func copyPooled(dst io.Writer, src io.Reader) (int64, error) {
	bp := bufPool.Get().(*[]byte)
	defer bufPool.Put(bp)
	return io.CopyBuffer(struct{ io.Writer }{dst}, struct{ io.Reader }{src}, *bp)
}

const progressEvery = 1 << 20 // one in-file progress event per MiB

// copyStream copies src to dst, writing the payload to h as it goes (the hash), and reports the byte deltas. On Linux, when both
// ends are *os.File, it asks the kernel to copy (copy_file_range); everywhere else, and when the kernel refuses
// (cross-device, a filesystem that does not support it), it falls back to a pooled 64 KiB buffer.
func copyStream(ctx context.Context, dst io.Writer, src io.Reader, h io.Writer, report func(int64) error) (n int64, hashed bool, err error) {
	rf, rok := src.(interface{ Fd() uintptr })
	wf, wok := dst.(interface{ Fd() uintptr })
	if rok && wok {
		n, err, handled := copyFileRange(ctx, dst, src, rf.Fd(), wf.Fd(), h, report)
		if handled {
			return n, false, err // the kernel copied the bytes; h saw nothing, the caller hashes the result
		}
	}
	n, err = copyBuffered(ctx, dst, src, h, report)
	return n, true, err
}

// copyBuffered is the portable copy.
func copyBuffered(ctx context.Context, dst io.Writer, src io.Reader, h io.Writer, report func(int64) error) (int64, error) {
	bp := bufPool.Get().(*[]byte)
	defer bufPool.Put(bp)
	var n, last int64
	for {
		if err := ctx.Err(); err != nil {
			return n, err
		}
		k, rerr := src.Read(*bp)
		if k > 0 {
			w, werr := dst.Write((*bp)[:k])
			if w > 0 {
				n += int64(w)
				if _, herr := h.Write((*bp)[:w]); herr != nil {
					return n, herr
				}
			}
			if werr != nil {
				return n, werr
			}
			if report != nil && n-last >= progressEvery {
				if err := report(n - last); err != nil {
					return n, err
				}
				last = n
			}
		}
		if rerr == io.EOF {
			if report != nil && n > last {
				if err := report(n - last); err != nil {
					return n, err
				}
			}
			return n, nil
		}
		if rerr != nil {
			return n, rerr
		}
	}
}
