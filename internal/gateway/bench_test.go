package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"pvc-gateway/internal/agent"
	"pvc-gateway/internal/auth"
	"pvc-gateway/internal/coordinator"
	"pvc-gateway/internal/indexer"
)

// B-TR-01 / B-TR-02 measure the gateway's own memory. The gateway therefore runs in a child process (this test binary,
// re-executed); the agent and the load generator stay in the parent, so their allocations are not counted.
//
// Default run: small sizes, loose bounds, part of "go test". Full run (the numbers in docs/benchmark-report.md):
//   PVCGW_BENCH=1 go test -run 'TestB_TR' -v -timeout 30m ./internal/gateway/

const childEnv = "PVCGW_BENCH_CHILD_AGENT"

func TestMain(m *testing.M) {
	if addr := os.Getenv(childEnv); addr != "" {
		runBenchGateway(addr)
		return
	}
	os.Exit(m.Run())
}

type memStat struct {
	TotalAllocDelta uint64 `json:"totalAllocDelta"`
	HeapInuseNow    uint64 `json:"heapInuseNow"`
	HeapInusePeak   uint64 `json:"heapInusePeak"` // delta over the baseline taken at /bench/reset
	Mallocs         uint64 `json:"mallocs"`
}

// runBenchGateway: a gateway over the parent's agent with 8 PVCs, plus /bench/reset and /bench/stat. Prints its address and serves.
func runBenchGateway(agentAddr string) {
	cfg := agent.LocalConfig{Agent: "http://" + agentAddr}
	for i := range 8 {
		cfg.PVCs = append(cfg.PVCs, agent.LocalPVC{UID: fmt.Sprintf("u%d", i), PVUID: fmt.Sprintf("pv%d", i), Namespace: "ns", Name: fmt.Sprintf("p%d", i), Path: "-"})
	}
	rt, _ := NewStaticRouter(cfg, secret)
	users, _ := ParseUsers([]byte(`{"users":[{"name":"u","token":"t","grants":[{"namespace":"*","pvc":"*","perm":"write"}]}]}`))
	ag := NewAgents(rt, nil, nil)
	ix := indexer.New(indexer.Config{Epoch: "b", CursorSecret: secret, MaxBytes: 1 << 28, MaxBytesPerPVC: 1 << 27, MaxEntriesPerPVC: 1 << 20}, ag)
	srv := New(Config{Router: rt, Users: users, Indexer: ix, Agents: ag, ClusterID: "c", AgentSecret: secret, CursorSecret: secret,
		MaxTransfers: 64, MaxTransfersPerPVC: 8, Logf: func(string, ...any) {}})
	mux := http.NewServeMux()
	mux.Handle("/", srv.Handler())
	var mu sync.Mutex
	var base runtime.MemStats
	var peak atomic.Uint64
	var stop chan struct{}
	mux.HandleFunc("/bench/reset", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if stop != nil {
			close(stop)
		}
		runtime.GC()
		runtime.GC()
		runtime.ReadMemStats(&base)
		peak.Store(0)
		stop = make(chan struct{})
		go func(stop chan struct{}) {
			var ms runtime.MemStats
			for {
				runtime.ReadMemStats(&ms)
				if d := int64(ms.HeapInuse) - int64(base.HeapInuse); d > 0 && uint64(d) > peak.Load() {
					peak.Store(uint64(d))
				}
				select {
				case <-stop:
					return
				case <-time.After(2 * time.Millisecond):
				}
			}
		}(stop)
	})
	mux.HandleFunc("/bench/stat", func(w http.ResponseWriter, _ *http.Request) {
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		mu.Lock()
		defer mu.Unlock()
		p := peak.Load()
		if d := int64(ms.HeapInuse) - int64(base.HeapInuse); d > 0 && uint64(d) > p {
			p = uint64(d)
		}
		_ = json.NewEncoder(w).Encode(memStat{ms.TotalAlloc - base.TotalAlloc, ms.HeapInuse, p, ms.Mallocs - base.Mallocs})
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		os.Exit(3)
	}
	fmt.Println(ln.Addr().String())
	_ = http.Serve(ln, mux)
}

// genFile is a read-only file of n bytes made of a repeating pattern; Read allocates nothing.
type genFile struct {
	n, pos int64
}

var pattern = func() []byte {
	b := make([]byte, 1<<16)
	for i := range b {
		b[i] = byte(i * 7)
	}
	return b
}()

func (f *genFile) Read(p []byte) (int, error) {
	if f.pos >= f.n {
		return 0, io.EOF
	}
	n := min(int64(len(p)), f.n-f.pos, int64(len(pattern)))
	copy(p, pattern[:n])
	f.pos += n
	return int(n), nil
}
func (f *genFile) Close() error               { return nil }
func (f *genFile) Stat() (os.FileInfo, error) { return genInfo{f.n}, nil }
func (f *genFile) Seek(off int64, whence int) (int64, error) {
	switch whence {
	case io.SeekStart:
		f.pos = off
	case io.SeekCurrent:
		f.pos += off
	case io.SeekEnd:
		f.pos = f.n + off
	}
	return f.pos, nil
}

type genInfo struct{ n int64 }

func (g genInfo) Name() string       { return "big.bin" }
func (g genInfo) Size() int64        { return g.n }
func (g genInfo) Mode() os.FileMode  { return 0o644 }
func (g genInfo) ModTime() time.Time { return time.Unix(1_700_000_000, 0) }
func (g genInfo) IsDir() bool        { return false }
func (g genInfo) Sys() any           { return nil }

// genOps is an agent whose file content is generated and whose uploads are discarded (only counted).
type genOps struct {
	agent.LocalFS
	size   int64
	gotUp  *atomic.Int64
	active *atomic.Int64
}

func (o genOps) Stat(_ agent.Volume, p string) (indexer.Entry, error) {
	if strings.HasPrefix(p, "/big") {
		return indexer.Entry{Name: "big.bin", Type: indexer.TypeFile, Size: o.size, ModTime: 1_700_000_000}, nil
	}
	if p == "/" || p == "" {
		return indexer.Entry{Name: "/", Type: indexer.TypeDir}, nil
	}
	return indexer.Entry{}, fmt.Errorf("%w: %s", os.ErrNotExist, p)
}
func (o genOps) Open(agent.Volume, string) (io.ReadSeekCloser, error) {
	return &genFile{n: o.size}, nil
}
func (o genOps) PutPart(_ agent.Volume, _ string, _, size int64, body io.Reader, _ string) error {
	n, err := io.Copy(io.Discard, body)
	o.gotUp.Add(n)
	if err == nil && n != size {
		err = agent.ErrBadPart
	}
	return err
}
func (o genOps) CompleteUpload(agent.Volume, string, string, int64) (indexer.Entry, string, error) {
	return indexer.Entry{Name: "up.bin", Type: indexer.TypeFile, Size: o.gotUp.Load()}, "0", nil
}

func startChild(t *testing.T, ops genOps) (base string, stat func() memStat, reset func()) {
	t.Helper()
	as := &agent.Server{Ops: ops, Tokens: auth.Signer{Secret: secret}, Volumes: func(uid string) (agent.Volume, bool) { return agent.Volume{UID: uid, Path: t.TempDir()}, true }}
	addr := serve(t, as.Handler())
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), childEnv+"="+addr)
	out, err := cmd.StdoutPipe()
	must(t, err)
	must(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	buf := make([]byte, 64)
	n, err := out.Read(buf)
	must(t, err)
	base = "http://" + strings.TrimSpace(string(buf[:n]))
	get := func(path string) *http.Response {
		resp, err := http.Get(base + path)
		must(t, err)
		return resp
	}
	reset = func() { get("/bench/reset").Body.Close() }
	stat = func() (m memStat) {
		resp := get("/bench/stat")
		defer resp.Body.Close()
		must(t, json.NewDecoder(resp.Body).Decode(&m))
		return
	}
	return
}

func mib(n uint64) string { return fmt.Sprintf("%.2f MiB", float64(n)/(1<<20)) }

func benchSizes() (total int64, perFile int64, full bool) {
	if os.Getenv("PVCGW_BENCH") == "1" {
		return 1 << 30, 100 << 20, true
	}
	return 64 << 20, 8 << 20, false
}

func report(t *testing.T, line string) {
	t.Log(line)
	if f := os.Getenv("PVCGW_BENCH_OUT"); f != "" {
		if w, err := os.OpenFile(f, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
			fmt.Fprintln(w, line)
			w.Close()
		}
	}
}

func TestB_TR_01_UploadDownloadMemory(t *testing.T) { // B-TR-01
	total, _, full := benchSizes()
	ops := genOps{size: total, gotUp: new(atomic.Int64), active: new(atomic.Int64)}
	base, stat, reset := startChild(t, ops)
	hdr := http.Header{"Authorization": {"Bearer t"}}
	do := func(method, path string, body io.Reader, n int64, h http.Header) *http.Response {
		req, _ := http.NewRequest(method, base+path, body)
		req.ContentLength = n
		for k, v := range hdr {
			req.Header[k] = v
		}
		for k, v := range h {
			req.Header[k] = v
		}
		resp, err := http.DefaultClient.Do(req)
		must(t, err)
		return resp
	}
	const part = 1 << 20 // the default chunk size
	// ---- upload ----
	resp := do("POST", base2(base)+"/u0/uploads", strings.NewReader(fmt.Sprintf(`{"path":"/up.bin","size":%d}`, total)), -1, nil)
	var s upSession
	must(t, json.NewDecoder(resp.Body).Decode(&s))
	resp.Body.Close()
	if s.UploadID == "" || s.PartSize != part {
		t.Fatalf("session %+v", s)
	}
	reset()
	start := time.Now()
	for n := int64(0); n*part < total; n++ {
		sz := min(int64(part), total-n*part)
		r := do("PUT", fmt.Sprintf("%s/u0/uploads/%s/parts/%d", base2(base), s.UploadID, n), &genFile{n: sz}, sz, http.Header{"X-Content-Sha256": {"00"}})
		io.Copy(io.Discard, r.Body)
		r.Body.Close()
		if r.StatusCode != 204 {
			t.Fatalf("part %d: %d", n, r.StatusCode)
		}
	}
	up := stat()
	upDur := time.Since(start)
	if ops.gotUp.Load() != total {
		t.Fatalf("agent received %d of %d bytes", ops.gotUp.Load(), total)
	}
	report(t, fmt.Sprintf("B-TR-01 upload   %s in %d parts of 1 MiB: gateway TotalAlloc +%s, HeapInuse peak +%s, mallocs %d, %.0f MiB/s",
		mib(uint64(total)), total/part, mib(up.TotalAllocDelta), mib(up.HeapInusePeak), up.Mallocs, float64(total>>20)/upDur.Seconds()))
	// ---- download ----
	reset()
	start = time.Now()
	r := do("GET", base2(base)+"/u0/download?path=/big.bin", nil, 0, nil)
	nb, err := io.Copy(io.Discard, r.Body)
	r.Body.Close()
	must(t, err)
	down := stat()
	downDur := time.Since(start)
	if nb != total || r.StatusCode != 200 {
		t.Fatalf("download: %d bytes (%d)", nb, r.StatusCode)
	}
	report(t, fmt.Sprintf("B-TR-01 download %s in %d chunks of 1 MiB: gateway TotalAlloc +%s, HeapInuse peak +%s, mallocs %d, %.0f MiB/s",
		mib(uint64(total)), total/part, mib(down.TotalAllocDelta), mib(down.HeapInusePeak), down.Mallocs, float64(total>>20)/downDur.Seconds()))
	// Bound: memory must not scale with bytes, but every chunk request costs a constant ~43 KiB of allocations (HTTP headers,
	// token signing, goroutines), which adds up to ~11 MiB per GiB of upload. Allow 64 KiB per request; the measured values are reported above.
	perReq := uint64(64 << 10)
	for name, m := range map[string]memStat{"upload": up, "download": down} {
		if limit := uint64(total/part)*perReq + (1 << 20); m.TotalAllocDelta > limit {
			t.Errorf("%s: TotalAlloc +%s exceeds %s: memory is scaling with bytes", name, mib(m.TotalAllocDelta), mib(limit))
		}
		if m.HeapInusePeak > 4<<20 {
			t.Errorf("%s: HeapInuse peak +%s exceeds 4 MiB", name, mib(m.HeapInusePeak))
		}
	}
	_ = full
}

func base2(string) string { return apiBase } // do() prepends the child address

func TestB_TR_02_ConcurrentDownloads(t *testing.T) { // B-TR-02
	_, per, full := benchSizes()
	ops := genOps{size: per, gotUp: new(atomic.Int64), active: new(atomic.Int64)}
	base, stat, reset := startChild(t, ops)
	reset()
	const conns = 64 // 8 PVCs x 8
	gate := make(chan struct{})
	var started, finished sync.WaitGroup
	var bytesGot atomic.Int64
	var failed atomic.Int32
	for i := range conns {
		started.Add(1)
		finished.Add(1)
		go func() {
			defer finished.Done()
			req, _ := http.NewRequest("GET", fmt.Sprintf("%s%s/u%d/download?path=/big.bin", base, apiBase, i%8), nil)
			req.Header.Set("Authorization", "Bearer t")
			resp, err := http.DefaultClient.Do(req)
			if err != nil || resp.StatusCode != 200 {
				failed.Add(1)
				started.Done()
				return
			}
			defer resp.Body.Close()
			buf := make([]byte, 64<<10)
			n, _ := io.ReadFull(resp.Body, buf) // first bytes arrived: this download is in flight
			bytesGot.Add(int64(n))
			started.Done()
			<-gate // hold: the gateway now has all 64 transfers open and blocked on the client
			m, _ := io.Copy(io.Discard, resp.Body)
			bytesGot.Add(m)
		}()
	}
	started.Wait()
	if failed.Load() != 0 {
		t.Fatalf("%d of %d downloads failed to start", failed.Load(), conns)
	}
	// beyond the caps: the 65th transfer overall and a 9th on one PVC are refused
	for i, uid := range []string{"u0", "u3"} {
		req, _ := http.NewRequest("GET", fmt.Sprintf("%s%s/%s/download?path=/big.bin", base, apiBase, uid), nil)
		req.Header.Set("Authorization", "Bearer t")
		resp, err := http.DefaultClient.Do(req)
		must(t, err)
		var e errBody
		_ = json.NewDecoder(resp.Body).Decode(&e)
		resp.Body.Close()
		if resp.StatusCode != 429 || e.Code != "too_many_transfers" {
			t.Fatalf("probe %d beyond the cap: %d %+v", i, resp.StatusCode, e)
		}
	}
	held := stat()
	close(gate)
	finished.Wait()
	end := stat()
	if bytesGot.Load() != int64(conns)*per {
		t.Fatalf("received %d, want %d", bytesGot.Load(), int64(conns)*per)
	}
	report(t, fmt.Sprintf("B-TR-02 %d concurrent downloads of %s (8 PVCs x 8): HeapInuse peak +%s with all in flight (%s per transfer), whole run TotalAlloc +%s, 429 beyond cap: yes",
		conns, mib(uint64(per)), mib(held.HeapInusePeak), mib(held.HeapInusePeak/conns), mib(end.TotalAllocDelta)))
	// Bound: 64 x (64 KiB pool buffer + 32 KiB transport buffers + per-request structures ~ 128 KiB) + 1 MiB slack.
	if limit := uint64(conns)*(256<<10) + (1 << 20); held.HeapInusePeak > limit {
		t.Errorf("HeapInuse +%s exceeds %s for %d transfers", mib(held.HeapInusePeak), mib(limit), conns)
	}
	_ = full
	_ = strconv.Itoa
	_ = context.Background
	_ = coordinator.ErrWaiting
}
