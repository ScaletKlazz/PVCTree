package agent

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"pvc-gateway/internal/indexer"
)

// The test binary doubles as the worker process.
func TestMain(m *testing.M) {
	if d, err := time.ParseDuration(os.Getenv("PVCGW_TEST_WORKER_START_DELAY")); err == nil {
		time.Sleep(d) // simulates a slow exec / runtime init on a loaded node
	}
	if os.Getenv("PVCGW_TEST_WORKER") == "1" {
		if err := ServeWorker(os.Stdin, os.Stdout, hangOps{}); err != nil {
			os.Exit(2)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// hangOps simulates an I/O hang (e.g. a dead NFS server) on any path containing "hang".
type hangOps struct{ LocalFS }

func (h hangOps) Stat(v Volume, p string) (indexer.Entry, error) {
	if strings.Contains(p, "hang") {
		time.Sleep(time.Hour)
	}
	return h.LocalFS.Stat(v, p)
}

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time          { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) advance(d time.Duration) { c.mu.Lock(); defer c.mu.Unlock(); c.t = c.t.Add(d) }

func newPool(t *testing.T) (*WorkerPool, *fakeClock) {
	clk := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	p := &WorkerPool{
		Command: func() *exec.Cmd {
			c := exec.Command(os.Args[0], "-test.run=^$")
			c.Env = append(os.Environ(), "PVCGW_TEST_WORKER=1")
			return c
		},
		Timeout: 500 * time.Millisecond, Quarantine: time.Minute, MaxStuck: 4, Now: clk.Now,
	}
	t.Cleanup(p.Close)
	return p, clk
}

func collect(t *testing.T, o Ops, v Volume, p string, batch int) []string {
	t.Helper()
	var out []string
	must(t, o.Scan(context.Background(), v, p, batch, func(es []indexer.Entry) error {
		for _, e := range es {
			out = append(out, e.Name)
		}
		return nil
	}))
	slices.Sort(out)
	return out
}

func TestWorkerMatchesLocal(t *testing.T) {
	p, _ := newPool(t)
	v := newVol(t, "u1")
	for i := range 1200 {
		put(t, v, "d/f"+itoa(i), "x")
	}
	if got, want := collect(t, p, v, "/d", 500), collect(t, LocalFS{}, v, "/d", 500); !slices.Equal(got, want) || len(got) != 1200 {
		t.Fatalf("worker scan %d entries, local %d", len(got), len(want))
	}
	e, err := p.Stat(v, "/d/f1")
	if err != nil || e.Name != "f1" || e.Size != 1 {
		t.Fatalf("stat: %+v %v", e, err)
	}
	_, err = p.Stat(v, "/missing")
	isErr(t, err, fs.ErrNotExist)
	_, err = p.Stat(v, "/../x")
	isErr(t, err, ErrInvalidPath)
	must(t, p.Mkdir(v, "/n"))
	must(t, p.Rename(v, "/n", "/m"))
	must(t, p.Remove(v, "/m", false))
}

func TestWorkerScanStopKeepsProcess(t *testing.T) {
	p, _ := newPool(t)
	v := newVol(t, "u1")
	for i := range 1200 {
		put(t, v, "f"+itoa(i), "")
	}
	_, err := p.Stat(v, "/")
	must(t, err)
	pid := p.pid(v.UID)
	stop := errors.New("stop")
	calls := 0
	err = p.Scan(context.Background(), v, "/", 100, func([]indexer.Entry) error { calls++; return stop })
	if !errors.Is(err, stop) || calls != 1 {
		t.Fatalf("want stop after 1 batch, got %v calls=%d", err, calls)
	}
	if _, err := p.Stat(v, "/"); err != nil || p.pid(v.UID) != pid {
		t.Fatalf("worker must survive a stopped scan: %v pid %d->%d", err, pid, p.pid(v.UID))
	}
}

func TestWorkerConcurrentCallsSerialize(t *testing.T) {
	p, _ := newPool(t)
	v := newVol(t, "u1")
	put(t, v, "a", "x")
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for range 16 {
		wg.Add(1)
		go func() { defer wg.Done(); _, err := p.Stat(v, "/a"); errs <- err }()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		must(t, err)
	}
}

func TestWorkerHangIsIsolated(t *testing.T) { // T-WK-01 / T-WK-02
	p, clk := newPool(t)
	v1, v2 := newVol(t, "u1"), newVol(t, "u2")

	start := time.Now()
	_, err := p.Stat(v1, "/hang")
	isErr(t, err, ErrTimeout)
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("timeout took %s", d)
	}

	start = time.Now()
	_, err = p.Stat(v1, "/")
	isErr(t, err, ErrQuarantined)
	if d := time.Since(start); d > 100*time.Millisecond {
		t.Fatalf("quarantined call must fail fast, took %s", d)
	}

	if _, err := p.Stat(v2, "/"); err != nil {
		t.Fatalf("other volume must be unaffected: %v", err)
	}

	clk.advance(61 * time.Second)
	if _, err := p.Stat(v1, "/"); err != nil {
		t.Fatalf("after quarantine a new worker must serve: %v", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for p.Stuck() != 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if n := p.Stuck(); n != 0 {
		t.Fatalf("killed worker not reaped: stuck=%d", n)
	}
}

// A worker that is slow to start (loaded node, cold page cache) is not a hung filesystem:
// start-up must not be charged to the operation timeout, and must not quarantine the volume.
func TestWorkerSlowStartIsNotAHang(t *testing.T) {
	p, _ := newPool(t)
	p.Command = func() *exec.Cmd {
		c := exec.Command(os.Args[0], "-test.run=^$")
		c.Env = append(os.Environ(), "PVCGW_TEST_WORKER=1", "PVCGW_TEST_WORKER_START_DELAY=1500ms")
		return c
	}
	v := newVol(t, "u1")
	put(t, v, "a", "x")
	if _, err := p.Stat(v, "/a"); err != nil {
		t.Fatalf("first call on a slow-starting worker: %v", err)
	}
	if _, err := p.Stat(v, "/a"); err != nil {
		t.Fatalf("second call: %v", err)
	}
}

// A worker that never becomes ready is reported as a start failure, not as a filesystem hang.
func TestWorkerNeverReadyFailsWithoutQuarantine(t *testing.T) {
	p, _ := newPool(t)
	p.StartTimeout = 300 * time.Millisecond
	p.Command = func() *exec.Cmd {
		c := exec.Command(os.Args[0], "-test.run=^$")
		c.Env = append(os.Environ(), "PVCGW_TEST_WORKER=1", "PVCGW_TEST_WORKER_START_DELAY=1h")
		return c
	}
	v := newVol(t, "u1")
	_, err := p.Stat(v, "/")
	isErr(t, err, ErrWorkerStart)
	// The 300ms limit only exists to make the first start fail; a healthy start on a loaded
	// test machine can take longer than that, so the retry gets the normal limit.
	p.StartTimeout = 30 * time.Second
	p.Command = func() *exec.Cmd {
		c := exec.Command(os.Args[0], "-test.run=^$")
		c.Env = append(os.Environ(), "PVCGW_TEST_WORKER=1")
		return c
	}
	if _, err := p.Stat(v, "/"); err != nil {
		t.Fatalf("a start failure must not quarantine the volume: %v", err)
	}
}
