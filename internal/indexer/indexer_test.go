package indexer

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"regexp"
	"slices"
	"sync"
	"testing"
	"time"
)

// ---------- test doubles ----------

var errNoDir = errors.New("no such directory")

// fakeFS serves directory listings from memory. If gate is set, Scan blocks
// after emitting its first batch until gate is closed (or ctx is cancelled).
type fakeFS struct {
	mu      sync.Mutex
	dirs    map[string][]Entry
	calls   map[string]int
	batch   int
	gate    chan struct{}
	started chan struct{}
	once    *sync.Once
}

func newFakeFS() *fakeFS {
	return &fakeFS{dirs: map[string][]Entry{}, calls: map[string]int{}, batch: 512}
}

func (f *fakeFS) set(dir string, es ...Entry) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dirs[dir] = es
}

func (f *fakeFS) remove(dir string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.dirs, dir)
}

// block makes the next scans pause after their first batch; returns started and release.
func (f *fakeFS) block() (started chan struct{}, release func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gate = make(chan struct{})
	f.started = make(chan struct{})
	f.once = &sync.Once{}
	g := f.gate
	return f.started, func() { close(g) }
}

func (f *fakeFS) unblock() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gate, f.started, f.once = nil, nil, nil
}

func (f *fakeFS) callCount(dir string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[dir]
}

func (f *fakeFS) Scan(ctx context.Context, _ Key, dir string, emit func([]Entry) error) error {
	f.mu.Lock()
	f.calls[dir]++
	es, ok := f.dirs[dir]
	es = slices.Clone(es)
	gate, started, once, batch := f.gate, f.started, f.once, f.batch
	f.mu.Unlock()
	if !ok {
		return errNoDir
	}
	for i := 0; i < len(es); i += batch {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := emit(es[i:min(i+batch, len(es))]); err != nil {
			return err
		}
		if i == 0 && gate != nil {
			once.Do(func() { close(started) })
			select {
			case <-gate:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	return nil
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time          { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) advance(d time.Duration) { c.mu.Lock(); defer c.mu.Unlock(); c.t = c.t.Add(d) }

var (
	key1 = Key{ClusterID: "c1", PVCUID: "uid-1", PVUID: "pv-1"}
	key2 = Key{ClusterID: "c1", PVCUID: "uid-2", PVUID: "pv-2"}
)

func baseConfig(clk *clock) Config {
	return Config{PrefetchDepth: -1, // these tests exercise on-demand scanning; prefetch_test.go covers the default depth

		Epoch: "epoch-1", CursorSecret: []byte("secret"), CursorTTL: time.Minute,
		MaxBytes: 1 << 40, MaxBytesPerPVC: 1 << 40, MaxEntriesPerPVC: 1 << 40,
		SoftWatermark: 1, Now: clk.Now,
	}
}

func newTestIndexer(t *testing.T, f Scanner, mod func(*Config)) (*Indexer, *clock) {
	t.Helper()
	clk := &clock{t: time.Unix(1_700_000_000, 0)}
	cfg := baseConfig(clk)
	if mod != nil {
		mod(&cfg)
	}
	ix := New(cfg, f)
	for _, k := range []Key{key1, key2} {
		if err := ix.Register(k); err != nil {
			t.Fatal(err)
		}
	}
	return ix, clk
}

func file(name string) Entry { return Entry{Name: name, Type: TypeFile, Size: 1} }
func dirE(name string) Entry { return Entry{Name: name, Type: TypeDir} }

func files(prefix string, n int) []Entry {
	es := make([]Entry, n)
	for i := range es {
		es[i] = file(fmt.Sprintf("%s%04d", prefix, i))
	}
	return es
}

func names(es []Entry) []string {
	out := make([]string, len(es))
	for i, e := range es {
		out[i] = e.Name
	}
	return out
}

func query(t *testing.T, ix *Indexer, k Key, p string, c Consistency) Page {
	t.Helper()
	pg, err := ix.Query(context.Background(), QueryRequest{Key: k, Path: p, Consistency: c, Limit: 1000})
	if err != nil {
		t.Fatalf("query %s %s: %v", p, c, err)
	}
	return pg
}

func eb(name string) int64 { return entryBytes(file(name)) }

// ---------- R-F02 / R-F03 ----------

func TestIndexOnlyMissDoesNotScan(t *testing.T) { // T-IX-02
	f := newFakeFS()
	f.set("/", file("a"))
	ix, _ := newTestIndexer(t, f, nil)
	pg := query(t, ix, key1, "/", ConsistencyIndexOnly)
	if pg.Status != StatusIndexMiss || pg.Coverage != CoverageUnindexed || len(pg.Entries) != 0 {
		t.Fatalf("want IndexMiss/Unindexed/empty, got %+v", pg)
	}
	if n := f.callCount("/"); n != 0 {
		t.Fatalf("index-only must not scan, scans=%d", n)
	}
}

func TestEmptyDirectoryIsCompleteNotMiss(t *testing.T) { // T-IX-04
	f := newFakeFS()
	f.set("/empty")
	ix, _ := newTestIndexer(t, f, nil)
	query(t, ix, key1, "/empty", ConsistencyPreferIndex)
	pg := query(t, ix, key1, "/empty", ConsistencyIndexOnly)
	if pg.Status != StatusOK || pg.Coverage != CoverageComplete || len(pg.Entries) != 0 {
		t.Fatalf("empty dir must be OK/Complete/0, got %+v", pg)
	}
}

func TestPreferIndexScansOnceThenServesFromIndex(t *testing.T) { // T-IX-01
	f := newFakeFS()
	f.set("/", file("a"), dirE("b"))
	ix, _ := newTestIndexer(t, f, nil)
	p1 := query(t, ix, key1, "/", ConsistencyPreferIndex)
	if p1.Source != SourceLive || !slices.Equal(names(p1.Entries), []string{"b", "a"}) {
		t.Fatalf("first query: want live [b a], got %s %v", p1.Source, names(p1.Entries))
	}
	p2 := query(t, ix, key1, "/", ConsistencyPreferIndex)
	if p2.Source != SourceIndex || p2.Freshness != FreshnessFresh || p2.Epoch != "epoch-1" {
		t.Fatalf("second query: want memory-index/Fresh/epoch-1, got %+v", p2)
	}
	if n := f.callCount("/"); n != 1 {
		t.Fatalf("scans=%d, want 1", n)
	}
}

func TestConcurrentMissesShareOneScan(t *testing.T) { // T-IX-03
	f := newFakeFS()
	f.set("/", files("f", 1000)...)
	started, release := f.block()
	ix, _ := newTestIndexer(t, f, nil)
	var wg sync.WaitGroup
	errs := make(chan error, 100)
	for range 100 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			pg, err := ix.Query(context.Background(), QueryRequest{Key: key1, Path: "/", Consistency: ConsistencyPreferIndex, Limit: 1000})
			if err == nil && len(pg.Entries) != 1000 {
				err = fmt.Errorf("got %d entries", len(pg.Entries))
			}
			errs <- err
		}()
	}
	<-started
	release()
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if n := f.callCount("/"); n != 1 {
		t.Fatalf("scans=%d, want 1", n)
	}
}

// ---------- R-F04 pagination & cursor ----------

func TestPaginationDirsFirstNoDuplicates(t *testing.T) { // T-IX-05
	f := newFakeFS()
	var es []Entry
	for i := range 1000 {
		es = append(es, dirE(fmt.Sprintf("d%05d", i)))
	}
	for i := range 99000 {
		es = append(es, file(fmt.Sprintf("f%06d", i)))
	}
	rand.New(rand.NewSource(1)).Shuffle(len(es), func(i, j int) { es[i], es[j] = es[j], es[i] })
	f.set("/", es...)
	ix, _ := newTestIndexer(t, f, nil)

	var got []Entry
	cur := ""
	for {
		pg, err := ix.Query(context.Background(), QueryRequest{Key: key1, Path: "/", Cursor: cur, Limit: 1000, Consistency: ConsistencyPreferIndex})
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, pg.Entries...)
		if !pg.HasMore {
			break
		}
		cur = pg.NextCursor
	}
	if len(got) != 100000 {
		t.Fatalf("got %d entries", len(got))
	}
	if !slices.IsSortedFunc(got, cmpEntry) {
		t.Fatal("entries not sorted dirs-first by name")
	}
	if got[999].Type != TypeDir || got[1000].Type != TypeFile {
		t.Fatal("dirs must come first")
	}
	if len(slices.CompactFunc(slices.Clone(got), func(a, b Entry) bool { return a.Name == b.Name })) != len(got) {
		t.Fatal("duplicates")
	}
}

func firstCursor(t *testing.T, ix *Indexer, scope string) string {
	t.Helper()
	pg, err := ix.Query(context.Background(), QueryRequest{Key: key1, Path: "/", Limit: 1, Scope: scope, Consistency: ConsistencyPreferIndex})
	if err != nil || pg.NextCursor == "" {
		t.Fatalf("need a cursor: %v %+v", err, pg)
	}
	return pg.NextCursor
}

func next(ix *Indexer, cur, scope string) error {
	_, err := ix.Query(context.Background(), QueryRequest{Key: key1, Path: "/", Limit: 1, Cursor: cur, Scope: scope})
	return err
}

func TestCursorTamperedIsInvalid(t *testing.T) { // T-CU-01
	f := newFakeFS()
	f.set("/", files("f", 3)...)
	ix, _ := newTestIndexer(t, f, nil)
	cur := []byte(firstCursor(t, ix, ""))
	if cur[3] == 'A' {
		cur[3] = 'B'
	} else {
		cur[3] = 'A'
	}
	if err := next(ix, string(cur), ""); !errors.Is(err, ErrCursorInvalid) {
		t.Fatalf("want ErrCursorInvalid, got %v", err)
	}
}

func TestCursorBoundToScope(t *testing.T) {
	f := newFakeFS()
	f.set("/", files("f", 3)...)
	ix, _ := newTestIndexer(t, f, nil)
	cur := firstCursor(t, ix, "alice:rw")
	if err := next(ix, cur, "bob:r"); !errors.Is(err, ErrCursorInvalid) {
		t.Fatalf("want ErrCursorInvalid, got %v", err)
	}
	if err := next(ix, cur, "alice:rw"); err != nil {
		t.Fatalf("same scope must work: %v", err)
	}
}

func TestCursorExpiresWhenRevisionChanges(t *testing.T) { // T-CU-02
	f := newFakeFS()
	f.set("/", files("f", 3)...)
	ix, _ := newTestIndexer(t, f, nil)
	cur := firstCursor(t, ix, "")
	if err := ix.ApplyChange(key1, Change{Type: ChangeCreated, Path: "/new", Entry: file("")}); err != nil {
		t.Fatal(err)
	}
	if err := next(ix, cur, ""); !errors.Is(err, ErrCursorExpired) {
		t.Fatalf("want ErrCursorExpired, got %v", err)
	}
}

func TestCursorExpiresAfterIndexerRestart(t *testing.T) { // T-CU-03 / T-IX-12
	f := newFakeFS()
	f.set("/", files("f", 3)...)
	ix, clk := newTestIndexer(t, f, nil)
	cur := firstCursor(t, ix, "")
	cfg := baseConfig(clk)
	cfg.Epoch = "epoch-2"
	ix2 := New(cfg, f)
	if err := ix2.Register(key1); err != nil {
		t.Fatal(err)
	}
	if err := next(ix2, cur, ""); !errors.Is(err, ErrCursorExpired) {
		t.Fatalf("want ErrCursorExpired, got %v", err)
	}
}

func TestCursorExpiresAfterTTL(t *testing.T) { // T-CU-04
	f := newFakeFS()
	f.set("/", files("f", 3)...)
	ix, clk := newTestIndexer(t, f, nil)
	cur := firstCursor(t, ix, "")
	clk.advance(61 * time.Second)
	if err := next(ix, cur, ""); !errors.Is(err, ErrCursorExpired) {
		t.Fatalf("want ErrCursorExpired, got %v", err)
	}
}

// ---------- Staging + Commit, generations ----------

func TestRefreshReplacesAtomically(t *testing.T) { // T-IX-08
	f := newFakeFS()
	f.set("/", file("a"), file("b"))
	ix, _ := newTestIndexer(t, f, nil)
	before := query(t, ix, key1, "/", ConsistencyPreferIndex)

	f.set("/", file("c"), file("d"))
	started, release := f.block()
	done := make(chan error, 1)
	go func() { done <- ix.Refresh(context.Background(), key1, "/") }()
	<-started
	if got := names(query(t, ix, key1, "/", ConsistencyIndexOnly).Entries); !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("during refresh old version must be served, got %v", got)
	}
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	after := query(t, ix, key1, "/", ConsistencyIndexOnly)
	if !slices.Equal(names(after.Entries), []string{"c", "d"}) || after.Revision == before.Revision {
		t.Fatalf("after refresh want [c d] with new revision, got %v rev %d->%d", names(after.Entries), before.Revision, after.Revision)
	}
}

func TestScanAfterPVCDeleteIsRejected(t *testing.T) { // T-IX-10 / R-F12
	f := newFakeFS()
	f.set("/", files("f", 1000)...)
	started, release := f.block()
	ix, _ := newTestIndexer(t, f, nil)
	done := make(chan error, 1)
	go func() {
		_, err := ix.Query(context.Background(), QueryRequest{Key: key1, Path: "/", Consistency: ConsistencyPreferIndex})
		done <- err
	}()
	<-started
	if err := ix.Delete(key1); err != nil {
		t.Fatal(err)
	}
	release()
	if err := <-done; !errors.Is(err, ErrPVCDeleted) {
		t.Fatalf("want ErrPVCDeleted, got %v", err)
	}
	if s := ix.Stats(); s.UsedBytes != 0 || s.Entries != 0 || s.Directories != 0 {
		t.Fatalf("budget leaked after delete: %+v", s)
	}
	if _, err := ix.Query(context.Background(), QueryRequest{Key: key1, Path: "/"}); !errors.Is(err, ErrPVCDeleted) {
		t.Fatalf("query after delete: want ErrPVCDeleted, got %v", err)
	}
	if err := ix.Register(key1); !errors.Is(err, ErrPVCDeleted) {
		t.Fatalf("re-register deleted UID: want ErrPVCDeleted, got %v", err)
	}
	if st, _ := ix.Status(key1); st.State != StateTombstoned {
		t.Fatalf("state %s, want Tombstoned", st.State)
	}
}

func TestSupersededScanDoesNotOverwrite(t *testing.T) { // ScanGeneration
	f := newFakeFS()
	f.set("/", file("old"))
	started, release := f.block()
	ix, _ := newTestIndexer(t, f, nil)
	done := make(chan Page, 1)
	go func() { done <- query(t, ix, key1, "/", ConsistencyPreferIndex) }()
	<-started

	f.unblock()
	f.set("/", file("new"))
	if err := ix.Refresh(context.Background(), key1, "/"); err != nil {
		t.Fatal(err)
	}
	release()
	if got := names((<-done).Entries); !slices.Equal(got, []string{"new"}) {
		t.Fatalf("superseded scan result leaked to caller: %v", got)
	}
	if got := names(query(t, ix, key1, "/", ConsistencyIndexOnly).Entries); !slices.Equal(got, []string{"new"}) {
		t.Fatalf("superseded scan overwrote index: %v", got)
	}
}

func TestFailedRescanKeepsCommittedIndex(t *testing.T) { // T-IX-11
	f := newFakeFS()
	f.set("/", file("a"))
	ix, _ := newTestIndexer(t, f, nil)
	query(t, ix, key1, "/", ConsistencyPreferIndex)
	f.remove("/") // source unavailable (unmounted / agent gone)
	if err := ix.Refresh(context.Background(), key1, "/"); !errors.Is(err, errNoDir) {
		t.Fatalf("want scan error, got %v", err)
	}
	pg := query(t, ix, key1, "/", ConsistencyIndexOnly)
	if !slices.Equal(names(pg.Entries), []string{"a"}) || pg.Coverage != CoverageComplete {
		t.Fatalf("committed index lost: %+v", pg)
	}
}

// ---------- R-N01 memory budget ----------

func TestPerPVCBudgetCommitsPartial(t *testing.T) { // T-MB-01
	f := newFakeFS()
	f.batch = 50
	f.set("/", files("f", 1000)...)
	ix, _ := newTestIndexer(t, f, func(c *Config) { c.MaxBytesPerPVC = 100 * eb("f0000") })
	pg := query(t, ix, key1, "/", ConsistencyPreferIndex)
	if pg.Status != StatusOK || pg.Coverage != CoveragePartial || len(pg.Entries) != 100 {
		t.Fatalf("want OK/Partial/100, got %s/%s/%d", pg.Status, pg.Coverage, len(pg.Entries))
	}
}

func TestBudgetKeepsCompleteOldVersion(t *testing.T) { // T-MB-01
	f := newFakeFS()
	f.batch = 50
	f.set("/", files("f", 100)...)
	ix, _ := newTestIndexer(t, f, func(c *Config) { c.MaxBytesPerPVC = 300 * eb("f0000") })
	query(t, ix, key1, "/", ConsistencyPreferIndex)
	f.set("/", files("f", 1000)...)
	if err := ix.Refresh(context.Background(), key1, "/"); !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("want ErrBudgetExceeded, got %v", err)
	}
	pg := query(t, ix, key1, "/", ConsistencyIndexOnly)
	if pg.Coverage != CoverageComplete || len(pg.Entries) != 100 {
		t.Fatalf("old complete version must be kept, got %s/%d", pg.Coverage, len(pg.Entries))
	}
	if s := ix.Stats(); s.UsedBytes != 100*eb("f0000") {
		t.Fatalf("staging not released: used=%d", s.UsedBytes)
	}
}

func TestGlobalLRUEvictsLeastRecentlyUsed(t *testing.T) { // T-MB-02
	f := newFakeFS()
	for _, d := range []string{"/a", "/b", "/c"} {
		f.set(d, files("f", 100)...)
	}
	ix, _ := newTestIndexer(t, f, func(c *Config) { c.MaxBytes = 250 * eb("f0000") })
	query(t, ix, key1, "/a", ConsistencyPreferIndex)
	query(t, ix, key2, "/b", ConsistencyPreferIndex)
	query(t, ix, key1, "/a", ConsistencyIndexOnly) // touch a
	query(t, ix, key1, "/c", ConsistencyPreferIndex)
	if pg := query(t, ix, key2, "/b", ConsistencyIndexOnly); pg.Status != StatusIndexMiss {
		t.Fatalf("/b (LRU) should be evicted, got %s", pg.Status)
	}
	for _, d := range []string{"/a", "/c"} {
		if pg := query(t, ix, key1, d, ConsistencyIndexOnly); pg.Status != StatusOK {
			t.Fatalf("%s should stay, got %s", d, pg.Status)
		}
	}
}

func TestSoftWatermarkEvicts(t *testing.T) {
	f := newFakeFS()
	f.set("/a", files("f", 300)...)
	f.set("/b", files("f", 300)...)
	ix, _ := newTestIndexer(t, f, func(c *Config) { c.MaxBytes = 1000 * eb("f0000"); c.SoftWatermark = 0.5 })
	query(t, ix, key1, "/a", ConsistencyPreferIndex)
	query(t, ix, key1, "/b", ConsistencyPreferIndex)
	if pg := query(t, ix, key1, "/a", ConsistencyIndexOnly); pg.Status != StatusIndexMiss {
		t.Fatalf("/a should be evicted above soft watermark, got %s", pg.Status)
	}
	if pg := query(t, ix, key1, "/b", ConsistencyIndexOnly); pg.Status != StatusOK {
		t.Fatalf("/b should stay, got %s", pg.Status)
	}
}

func TestEvictedDirectoryIsMissNotEmpty(t *testing.T) { // T-MB-03
	f := newFakeFS()
	f.set("/", file("a"))
	ix, _ := newTestIndexer(t, f, nil)
	query(t, ix, key1, "/", ConsistencyPreferIndex)
	if err := ix.Evict(key1, "/"); err != nil {
		t.Fatal(err)
	}
	if pg := query(t, ix, key1, "/", ConsistencyIndexOnly); pg.Status != StatusIndexMiss {
		t.Fatalf("want IndexMiss after evict, got %+v", pg)
	}
}

func TestScanCancelReleasesBudget(t *testing.T) { // T-MB-04
	f := newFakeFS()
	f.set("/", files("f", 1000)...)
	started, _ := f.block()
	ix, _ := newTestIndexer(t, f, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := ix.Query(ctx, QueryRequest{Key: key1, Path: "/", Consistency: ConsistencyPreferIndex})
		done <- err
	}()
	<-started
	if ix.Stats().UsedBytes == 0 {
		t.Fatal("staging should hold budget while scanning")
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
	if s := ix.Stats(); s.UsedBytes != 0 || s.Entries != 0 {
		t.Fatalf("budget leaked: %+v", s)
	}
}

func TestRepeatedBuildEvictReturnsToZero(t *testing.T) { // T-MB-05 / T-IX-09
	f := newFakeFS()
	f.set("/", files("f", 50)...)
	ix, _ := newTestIndexer(t, f, nil)
	for i := range 1000 {
		query(t, ix, key1, "/", ConsistencyPreferIndex)
		if ix.Stats().Entries != 50 {
			t.Fatalf("cycle %d: entries=%d", i, ix.Stats().Entries)
		}
		if err := ix.EvictPVC(key1); err != nil {
			t.Fatal(err)
		}
	}
	if s := ix.Stats(); s.UsedBytes != 0 || s.Entries != 0 || s.Directories != 0 {
		t.Fatalf("not back to zero: %+v", s)
	}
	if st, _ := ix.Status(key1); st.State != StateEvicted {
		t.Fatalf("state %s, want Evicted", st.State)
	}
	query(t, ix, key1, "/", ConsistencyPreferIndex)
	if st, _ := ix.Status(key1); st.State != StateReady {
		t.Fatalf("state %s, want Ready after rebuild", st.State)
	}
}

// ---------- R-F07 incremental changes ----------

func TestApplyChangeCreateBumpsRevision(t *testing.T) { // T-IX-06
	f := newFakeFS()
	f.set("/", file("a"))
	ix, _ := newTestIndexer(t, f, nil)
	before := query(t, ix, key1, "/", ConsistencyPreferIndex)
	if err := ix.ApplyChange(key1, Change{Type: ChangeCreated, Path: "/b", Entry: file("")}); err != nil {
		t.Fatal(err)
	}
	after := query(t, ix, key1, "/", ConsistencyIndexOnly)
	if !slices.Equal(names(after.Entries), []string{"a", "b"}) || after.Revision == before.Revision {
		t.Fatalf("want [a b] with new revision, got %v %d->%d", names(after.Entries), before.Revision, after.Revision)
	}
	if err := ix.ApplyChange(key1, Change{Type: ChangeModified, Path: "/b", Entry: Entry{Type: TypeFile, Size: 42}}); err != nil {
		t.Fatal(err)
	}
	if pg := query(t, ix, key1, "/", ConsistencyIndexOnly); pg.Entries[1].Size != 42 || len(pg.Entries) != 2 {
		t.Fatalf("modify failed: %+v", pg.Entries)
	}
}

func TestApplyChangeOverBudgetMarksStale(t *testing.T) { // T-IX-07
	f := newFakeFS()
	f.set("/", file("a"))
	ix, _ := newTestIndexer(t, f, func(c *Config) { c.MaxBytesPerPVC = eb("a") })
	query(t, ix, key1, "/", ConsistencyPreferIndex)
	err := ix.ApplyChange(key1, Change{Type: ChangeCreated, Path: "/bbbb", Entry: file("")})
	if !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("want ErrBudgetExceeded, got %v", err)
	}
	pg := query(t, ix, key1, "/", ConsistencyIndexOnly)
	if pg.Freshness != FreshnessStale || !slices.Equal(names(pg.Entries), []string{"a"}) {
		t.Fatalf("want Stale [a], got %s %v", pg.Freshness, names(pg.Entries))
	}
}

func TestApplyChangeDirectoryRenameAndDelete(t *testing.T) {
	f := newFakeFS()
	f.set("/", dirE("x"))
	f.set("/x", dirE("y"), file("f"))
	f.set("/x/y", file("g"))
	ix, _ := newTestIndexer(t, f, nil)
	for _, d := range []string{"/", "/x", "/x/y"} {
		query(t, ix, key1, d, ConsistencyPreferIndex)
	}
	if err := ix.ApplyChange(key1, Change{Type: ChangeRenamed, Path: "/x", NewPath: "/z", Entry: dirE("")}); err != nil {
		t.Fatal(err)
	}
	if got := names(query(t, ix, key1, "/", ConsistencyIndexOnly).Entries); !slices.Equal(got, []string{"z"}) {
		t.Fatalf("root after rename: %v", got)
	}
	if got := names(query(t, ix, key1, "/z/y", ConsistencyIndexOnly).Entries); !slices.Equal(got, []string{"g"}) {
		t.Fatalf("subtree not moved: %v", got)
	}
	if pg := query(t, ix, key1, "/x", ConsistencyIndexOnly); pg.Status != StatusIndexMiss {
		t.Fatal("old path must be gone")
	}
	if err := ix.ApplyChange(key1, Change{Type: ChangeDeleted, Path: "/z"}); err != nil {
		t.Fatal(err)
	}
	if got := query(t, ix, key1, "/", ConsistencyIndexOnly).Entries; len(got) != 0 {
		t.Fatalf("root after delete: %v", names(got))
	}
	for _, d := range []string{"/z", "/z/y"} {
		if pg := query(t, ix, key1, d, ConsistencyIndexOnly); pg.Status != StatusIndexMiss {
			t.Fatalf("%s must be dropped with its parent", d)
		}
	}
	if s := ix.Stats(); s.Entries != 0 {
		t.Fatalf("entries leaked: %d", s.Entries)
	}
}

// ---------- R-F08 search ----------

func TestSearch(t *testing.T) { // T-SE-01..03
	f := newFakeFS()
	f.set("/", dirE("data"), file("README.md"))
	f.set("/data", dirE("raw"), file("train.csv"), file("test.csv"))
	f.set("/data/raw", file("x.csv"))
	ix, _ := newTestIndexer(t, f, nil)
	query(t, ix, key1, "/", ConsistencyPreferIndex)
	query(t, ix, key1, "/data", ConsistencyPreferIndex)

	search := func(q string, limit int) SearchPage {
		sp, err := ix.Search(context.Background(), SearchRequest{Key: key1, Path: "/", Query: q, Limit: limit})
		if err != nil {
			t.Fatal(err)
		}
		return sp
	}
	sp := search("CSV", 100)
	if len(sp.Hits) != 2 || sp.Coverage != CoveragePartial {
		t.Fatalf("want 2 hits Partial (raw unindexed), got %d %s", len(sp.Hits), sp.Coverage)
	}
	if sp.Hits[0].Path != "/data/test.csv" {
		t.Fatalf("hit path: %s", sp.Hits[0].Path)
	}
	if sp := search("readme", 100); len(sp.Hits) != 1 || sp.Hits[0].Path != "/README.md" {
		t.Fatalf("case-insensitive search failed: %+v", sp.Hits)
	}
	query(t, ix, key1, "/data/raw", ConsistencyPreferIndex)
	if sp := search("csv", 100); len(sp.Hits) != 3 || sp.Coverage != CoverageComplete {
		t.Fatalf("want 3 hits Complete, got %d %s", len(sp.Hits), sp.Coverage)
	}
	if sp := search("csv", 1); len(sp.Hits) != 1 || !sp.Truncated {
		t.Fatalf("limit not applied: %+v", sp)
	}
	sp2, err := ix.Search(context.Background(), SearchRequest{Key: key2, Path: "/", Query: "csv"})
	if err != nil || sp2.Coverage != CoverageUnindexed || len(sp2.Hits) != 0 {
		t.Fatalf("other PVC must not see results: %+v %v", sp2, err)
	}
}

// ---------- registration / identity ----------

func TestUnknownPVC(t *testing.T) {
	ix, _ := newTestIndexer(t, newFakeFS(), nil)
	_, err := ix.Query(context.Background(), QueryRequest{Key: Key{ClusterID: "c1", PVCUID: "nope"}, Path: "/"})
	if !errors.Is(err, ErrNotRegistered) {
		t.Fatalf("want ErrNotRegistered, got %v", err)
	}
	if _, err := ix.Query(context.Background(), QueryRequest{Key: Key{ClusterID: "c1", PVCUID: "uid-1", PVUID: "other-pv"}, Path: "/"}); !errors.Is(err, ErrNotRegistered) {
		t.Fatalf("PV mismatch must not match index, got %v", err)
	}
}

func TestNoDatabaseDependency(t *testing.T) { // R-N06
	b, err := os.ReadFile("../../go.mod")
	if err != nil {
		t.Fatal(err)
	}
	if m := regexp.MustCompile(`(?i)sqlite|bolt|badger|redis|mysql|postgres|pgx|rocksdb|storm`).Find(b); m != nil {
		t.Fatalf("go.mod must not depend on a database: %s", m)
	}
}
