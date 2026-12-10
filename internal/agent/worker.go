package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"

	"pvc-gateway/internal/indexer"
)

// Wire format between WorkerPool and ServeWorker: one JSON value per line (json.Encoder framing).
// Parent sends wreq. Child answers with zero or more batch wmsg, each acknowledged by a wack, then one final wmsg.
type wreq struct {
	Op    string
	Vol   Volume
	P, To string
	Rec   bool
	Batch int
}

type wmsg struct {
	Ready   bool // first message of every child; start-up is timed separately from operations
	Batch   bool
	Entries []indexer.Entry
	Entry   *indexer.Entry
	Err     *wireErr
}

type wack struct{ Stop bool }

var errStopped = errors.New("agent: scan stopped by caller")

// ServeWorker is the child-process loop: it executes requests from r against ops and writes replies to w until r closes.
func ServeWorker(r io.Reader, w io.Writer, ops Ops) error {
	dec, enc := json.NewDecoder(r), json.NewEncoder(w)
	if err := enc.Encode(wmsg{Ready: true}); err != nil {
		return err
	}
	for {
		var q wreq
		if err := dec.Decode(&q); err == io.EOF {
			return nil
		} else if err != nil {
			return err
		}
		var m wmsg
		var err error
		switch q.Op {
		case "stat":
			var e indexer.Entry
			if e, err = ops.Stat(q.Vol, q.P); err == nil {
				m.Entry = &e
			}
		case "mkdir":
			err = ops.Mkdir(q.Vol, q.P)
		case "rename":
			err = ops.Rename(q.Vol, q.P, q.To)
		case "remove":
			err = ops.Remove(q.Vol, q.P, q.Rec)
		case "scan":
			err = ops.Scan(context.Background(), q.Vol, q.P, q.Batch, func(es []indexer.Entry) error {
				if err := enc.Encode(wmsg{Batch: true, Entries: es}); err != nil {
					return err
				}
				var a wack
				if err := dec.Decode(&a); err != nil {
					return err
				}
				if a.Stop {
					return errStopped
				}
				return nil
			})
		default:
			err = fmt.Errorf("unknown op %q", q.Op)
		}
		m.Err = toWire(err)
		if err := enc.Encode(m); err != nil {
			return err
		}
	}
}

// WorkerPool runs metadata operations in one long-lived child process per volume so a hung mount
// can only block (and be killed with) its own child.
type WorkerPool struct {
	Command      func() *exec.Cmd // must return a fresh command that runs ServeWorker on stdin/stdout
	Timeout      time.Duration    // max wait for any single reply; default 30s
	StartTimeout time.Duration    // max wait for a new child to report ready; default 30s. Not a hang: no quarantine
	Quarantine   time.Duration    // fail-fast period after a timeout
	MaxStuck     int              // refuse new children while this many killed ones are unreaped; <=0: unlimited
	Now          func() time.Time

	mu     sync.Mutex
	vols   map[string]*poolVol
	closed bool
	stuck  atomic.Int32
	reaper sync.WaitGroup
}

type poolVol struct {
	call  sync.Mutex // serializes calls; guards nothing else
	proc  *proc      // guarded by WorkerPool.mu
	until time.Time  // quarantine end, guarded by WorkerPool.mu
}

type proc struct {
	cmd      *exec.Cmd
	enc      *json.Encoder
	ch       chan wmsg
	done     chan struct{}
	ready    chan struct{} // closed once the child's ready message was received
	once     sync.Once
	released atomic.Bool
}

var _ Ops = (*WorkerPool)(nil)

// Stuck is the number of killed children not yet reaped by the OS.
func (p *WorkerPool) Stuck() int { return int(p.stuck.Load()) }

func (p *WorkerPool) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

func (p *WorkerPool) pid(uid string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	if pv := p.vols[uid]; pv != nil && pv.proc != nil {
		return pv.proc.cmd.Process.Pid
	}
	return 0
}

func (p *WorkerPool) kill(pr *proc) {
	pr.once.Do(func() {
		close(pr.done)
		_ = pr.cmd.Process.Kill()
		p.stuck.Add(1)
		p.reaper.Add(1)
		go func() {
			_ = pr.cmd.Wait()
			p.stuck.Add(-1)
			p.reaper.Done()
		}()
	})
}

// Release kills the volume's child at once and fails its in-flight call with ErrReleased. It does not
// quarantine: the volume may be served again by a fresh child after a later mount report.
func (p *WorkerPool) Release(uid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if pv := p.vols[uid]; pv != nil && pv.proc != nil {
		pv.proc.released.Store(true)
		p.kill(pv.proc)
		pv.proc = nil
	}
}

// Close kills every child and waits until they are reaped.
func (p *WorkerPool) Close() {
	p.mu.Lock()
	p.closed = true
	for _, pv := range p.vols {
		if pv.proc != nil {
			p.kill(pv.proc)
			pv.proc = nil
		}
	}
	p.mu.Unlock()
	p.reaper.Wait()
}

// drop discards a failed child and optionally quarantines its volume.
func (p *WorkerPool) drop(pv *poolVol, pr *proc, quarantine bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if pv.proc == pr {
		pv.proc = nil
	}
	if quarantine {
		pv.until = p.now().Add(p.Quarantine)
	}
	p.kill(pr)
}

func (p *WorkerPool) acquire(uid string) (*poolVol, *proc, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, nil, errors.New("agent: worker pool closed")
	}
	if p.vols == nil {
		p.vols = map[string]*poolVol{}
	}
	pv := p.vols[uid]
	if pv == nil {
		pv = &poolVol{}
		p.vols[uid] = pv
	}
	if p.now().Before(pv.until) {
		return pv, nil, ErrQuarantined
	}
	if pv.proc != nil {
		return pv, pv.proc, nil
	}
	if p.MaxStuck > 0 && p.Stuck() >= p.MaxStuck {
		return pv, nil, ErrWorkerPool
	}
	cmd := p.Command()
	in, err := cmd.StdinPipe()
	if err != nil {
		return pv, nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return pv, nil, err
	}
	if err := cmd.Start(); err != nil {
		return pv, nil, err
	}
	pr := &proc{cmd: cmd, enc: json.NewEncoder(in), ch: make(chan wmsg), done: make(chan struct{})}
	go func() {
		defer close(pr.ch)
		dec := json.NewDecoder(out)
		for {
			var m wmsg
			if dec.Decode(&m) != nil {
				return
			}
			select {
			case pr.ch <- m:
			case <-pr.done:
				return
			}
		}
	}()
	pr.ready = make(chan struct{})
	pv.proc = pr
	return pv, pr, nil
}

// awaitReady consumes the child's ready message the first time it is used. A child that does not
// come up within StartTimeout is killed and reported as ErrWorkerStart; the volume is not quarantined
// because a slow exec says nothing about the filesystem.
func (p *WorkerPool) awaitReady(ctx context.Context, pv *poolVol, pr *proc) error {
	select {
	case <-pr.ready:
		return nil
	default:
	}
	to := p.StartTimeout
	if to <= 0 {
		to = 30 * time.Second
	}
	t := time.NewTimer(to)
	defer t.Stop()
	select {
	case m, ok := <-pr.ch:
		if ok && m.Ready {
			close(pr.ready)
			return nil
		}
		p.drop(pv, pr, false)
		return fmt.Errorf("%w: unexpected first message", ErrWorkerStart)
	case <-t.C:
		p.drop(pv, pr, false)
		return ErrWorkerStart
	case <-ctx.Done():
		p.drop(pv, pr, false)
		return ctx.Err()
	}
}

// rpc performs one request. Calls to the same volume are serialized.
func (p *WorkerPool) rpc(ctx context.Context, v Volume, q wreq, onBatch func([]indexer.Entry) error) (wmsg, error) {
	q.Vol = v
	pv, pr, err := p.acquire(v.UID)
	if err != nil {
		return wmsg{}, err
	}
	pv.call.Lock()
	defer pv.call.Unlock()
	// Re-acquire under the call lock: the previous call may have timed out and quarantined the volume.
	if pv, pr, err = p.acquire(v.UID); err != nil {
		return wmsg{}, err
	}
	if err := p.awaitReady(ctx, pv, pr); err != nil {
		return wmsg{}, err
	}
	if err := pr.enc.Encode(q); err != nil {
		p.drop(pv, pr, false)
		return wmsg{}, fmt.Errorf("agent: worker write: %w", err)
	}
	timeout := p.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	var stop error
	for {
		t := time.NewTimer(timeout)
		var m wmsg
		var ok bool
		select {
		case m, ok = <-pr.ch:
			t.Stop()
			if !ok {
				p.drop(pv, pr, false)
				if pr.released.Load() {
					return wmsg{}, ErrReleased
				}
				return wmsg{}, errors.New("agent: worker exited")
			}
		case <-t.C:
			p.drop(pv, pr, true)
			return wmsg{}, ErrTimeout
		case <-ctx.Done():
			t.Stop()
			p.drop(pv, pr, false) // child state unknown mid-call
			return wmsg{}, ctx.Err()
		case <-pr.done:
			t.Stop()
			if pr.released.Load() {
				return wmsg{}, ErrReleased
			}
			return wmsg{}, errors.New("agent: worker pool closed")
		}
		if !m.Batch {
			if stop != nil {
				return wmsg{}, stop
			}
			if m.Err != nil {
				return wmsg{}, m.Err.err()
			}
			return m, nil
		}
		if stop == nil {
			stop = onBatch(m.Entries)
		}
		if err := pr.enc.Encode(wack{Stop: stop != nil}); err != nil {
			p.drop(pv, pr, false)
			return wmsg{}, fmt.Errorf("agent: worker write: %w", err)
		}
	}
}

func (p *WorkerPool) Stat(v Volume, path string) (indexer.Entry, error) {
	m, err := p.rpc(context.Background(), v, wreq{Op: "stat", P: path}, nil)
	if err != nil {
		return indexer.Entry{}, err
	}
	if m.Entry == nil {
		return indexer.Entry{}, errors.New("agent: worker returned no entry")
	}
	return *m.Entry, nil
}

// Open reads in-process. ponytail: reads are not hang-isolated; upgrade: pass an FD from the child or stream through a pipe.
func (p *WorkerPool) Open(v Volume, path string) (io.ReadSeekCloser, error) {
	return LocalFS{}.Open(v, path)
}

// Uploads run in-process for the same reason as Open. ponytail: not hang-isolated; upgrade: stream through the child.
func (p *WorkerPool) PutPart(v Volume, id string, offset, size int64, body io.Reader, sha string) error {
	return LocalFS{}.PutPart(v, id, offset, size, body, sha)
}

func (p *WorkerPool) CompleteUpload(v Volume, id, target string, size int64) (indexer.Entry, string, error) {
	return LocalFS{}.CompleteUpload(v, id, target, size)
}

func (p *WorkerPool) AbortUpload(v Volume, id string) error { return LocalFS{}.AbortUpload(v, id) }

func (p *WorkerPool) PutFile(v Volume, target string, size int64, body io.Reader, sha string) (PutFileResult, error) {
	return LocalFS{}.PutFile(v, target, size, body, sha)
}

func (p *WorkerPool) SweepUploads(v Volume, ttl time.Duration, now time.Time) (int, error) {
	return LocalFS{}.SweepUploads(v, ttl, now)
}

func (p *WorkerPool) Mkdir(v Volume, path string) error {
	_, err := p.rpc(context.Background(), v, wreq{Op: "mkdir", P: path}, nil)
	return err
}

func (p *WorkerPool) Rename(v Volume, from, to string) error {
	_, err := p.rpc(context.Background(), v, wreq{Op: "rename", P: from, To: to}, nil)
	return err
}

func (p *WorkerPool) Remove(v Volume, path string, recursive bool) error {
	_, err := p.rpc(context.Background(), v, wreq{Op: "remove", P: path, Rec: recursive}, nil)
	return err
}

func (p *WorkerPool) Scan(ctx context.Context, v Volume, dir string, batch int, emit func([]indexer.Entry) error) error {
	_, err := p.rpc(ctx, v, wreq{Op: "scan", P: dir, Batch: batch}, func(es []indexer.Entry) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return emit(es)
	})
	return err
}

// Transfers and chmod run in the agent process, like uploads.
// ponytail: not hang-isolated in the worker child; a hung source or target blocks this request only (ctx cancels the stream,
// not a blocked syscall). Upgrade: move the per-file loop into the worker protocol.
func (p *WorkerPool) CopyLocalDetailed(ctx context.Context, sv Volume, sp string, dv Volume, dp string, c Conflict, emit func(Progress) error) (TransferResult, error) {
	return LocalFS{}.CopyLocalDetailed(ctx, sv, sp, dv, dp, c, emit)
}

func (p *WorkerPool) MoveLocalDetailed(ctx context.Context, sv Volume, sp string, dv Volume, dp string, c Conflict, emit func(Progress) error) (TransferResult, error) {
	return LocalFS{}.MoveLocalDetailed(ctx, sv, sp, dv, dp, c, emit)
}

func (p *WorkerPool) PullDetailed(ctx context.Context, dv Volume, dp, sa, st, sp, su string, c Conflict, chunk int64, emit func(Progress) error) (TransferResult, error) {
	return LocalFS{}.PullDetailed(ctx, dv, dp, sa, st, sp, su, c, chunk, emit)
}

func (p *WorkerPool) Chmod(ctx context.Context, v Volume, paths []string, spec *ChmodSpec, emit func(Progress) error) (ChmodResult, error) {
	return LocalFS{}.Chmod(ctx, v, paths, spec, emit)
}

// Mkdirs runs in the agent process: mkdir does not read file data, so a hang is as unlikely as for Stat.
// ponytail: not worker-isolated; move into the worker protocol if NFS hangs show up here.
func (p *WorkerPool) Mkdirs(ctx context.Context, v Volume, paths []string) (MkdirsResult, error) {
	return LocalFS{}.Mkdirs(ctx, v, paths)
}
