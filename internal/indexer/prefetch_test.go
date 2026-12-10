package indexer

import (
	"context"
	"path"
	"sync"
	"testing"
	"time"
)

// treeScanner serves a synthetic tree: every directory above maxDepth has dirs subdirectories d0..dN and one file.
type treeScanner struct {
	mu       sync.Mutex
	dirs     int
	maxDepth int
	scanned  map[string]int
}

func (s *treeScanner) Scan(ctx context.Context, _ Key, dir string, emit func([]Entry) error) error {
	s.mu.Lock()
	s.scanned[dir]++
	s.mu.Unlock()
	var es []Entry
	if depthOf(dir) < s.maxDepth {
		for i := range s.dirs {
			es = append(es, Entry{Name: "d" + string(rune('0'+i)), Type: TypeDir})
		}
	}
	es = append(es, Entry{Name: "f.txt", Type: TypeFile, Size: 1})
	return emit(es)
}

func (s *treeScanner) count(dir string) int { s.mu.Lock(); defer s.mu.Unlock(); return s.scanned[dir] }
func (s *treeScanner) total() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, v := range s.scanned {
		n += v
	}
	return n
}

func newPrefetchIndexer(t *testing.T, depth, maxDirs int) (*Indexer, *treeScanner) {
	t.Helper()
	sc := &treeScanner{dirs: 2, maxDepth: 6, scanned: map[string]int{}}
	ix := New(Config{Epoch: "e", CursorSecret: []byte("s"), MaxBytes: 1 << 30, MaxBytesPerPVC: 1 << 30, MaxEntriesPerPVC: 1 << 30,
		PrefetchDepth: depth, PrefetchMaxDirs: maxDirs}, sc)
	must(t, ix.Register(key1))
	return ix, sc
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func cached(ix *Indexer, p string) bool {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	return ix.pvcs[key1].dirs[p] != nil
}

func waitIdle(t *testing.T, ix *Indexer) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	must(t, ix.Settle(ctx))
}

// Default depth 3: the first access caches the root and everything down to three levels below it, nothing deeper.
func TestPrefetchDefaultsToThreeLevels(t *testing.T) {
	ix, sc := newPrefetchIndexer(t, 0, 0) // 0 = defaults
	if ix.cfg.PrefetchDepth != 3 {
		t.Fatalf("default depth %d", ix.cfg.PrefetchDepth)
	}
	_, err := ix.Query(context.Background(), QueryRequest{Key: key1, Path: "/", Consistency: ConsistencyLive})
	must(t, err)
	waitIdle(t, ix)
	// levels 1..3 ("/d0", "/d0/d0", "/d0/d0/d0") are cached
	for _, p := range []string{"/", "/d0", "/d1", "/d0/d0", "/d1/d1", "/d0/d0/d0", "/d1/d0/d1"} {
		if !cached(ix, p) {
			t.Fatalf("%s should be prefetched", p)
		}
	}
	for _, p := range []string{"/d0/d0/d0/d0", "/d1/d1/d1/d1"} { // level 4
		if cached(ix, p) || sc.count(p) != 0 {
			t.Fatalf("%s is below the prefetch depth: cached=%v scans=%d", p, cached(ix, p), sc.count(p))
		}
	}
	if got := sc.total(); got != 1+2+4+8 { // root + three levels of 2-way fan-out
		t.Fatalf("scans %d", got)
	}
}

// Deeper levels enter the cache only when visited; visiting one does not trigger more prefetch below it.
func TestDeepDirectoriesAreCachedOnAccessOnly(t *testing.T) {
	ix, sc := newPrefetchIndexer(t, 3, 0)
	ctx := context.Background()
	_, err := ix.Query(ctx, QueryRequest{Key: key1, Path: "/", Consistency: ConsistencyLive})
	must(t, err)
	waitIdle(t, ix)
	deep := "/d0/d0/d0/d0"
	pg, err := ix.Query(ctx, QueryRequest{Key: key1, Path: deep, Consistency: ConsistencyIndexOnly})
	must(t, err)
	if pg.Status != StatusIndexMiss {
		t.Fatalf("not visited yet: %+v", pg.Status)
	}
	_, err = ix.Query(ctx, QueryRequest{Key: key1, Path: deep})
	must(t, err)
	waitIdle(t, ix)
	if !cached(ix, deep) {
		t.Fatal("visited directory must be cached")
	}
	if cached(ix, path.Join(deep, "d0")) || sc.count(path.Join(deep, "d0")) != 0 {
		t.Fatal("no prefetch below the depth limit")
	}
}

func TestPrefetchConfigurable(t *testing.T) {
	ix, sc := newPrefetchIndexer(t, 1, 0) // level 1 only
	_, err := ix.Query(context.Background(), QueryRequest{Key: key1, Path: "/", Consistency: ConsistencyLive})
	must(t, err)
	waitIdle(t, ix)
	if sc.total() != 1+2 || !cached(ix, "/d0") || cached(ix, "/d0/d0") {
		t.Fatalf("depth 1 caches level 1 only: %d scans", sc.total())
	}
	ix2, sc2 := newPrefetchIndexer(t, -1, 0) // negative: prefetch off
	_, err = ix2.Query(context.Background(), QueryRequest{Key: key1, Path: "/", Consistency: ConsistencyLive})
	must(t, err)
	waitIdle(t, ix2)
	if sc2.total() != 1 {
		t.Fatalf("off: %d scans", sc2.total())
	}
}

// A directory with very many subdirectories must not fan out into thousands of background scans.
func TestPrefetchIsCapped(t *testing.T) {
	ix, sc := newPrefetchIndexer(t, 3, 3)
	_, err := ix.Query(context.Background(), QueryRequest{Key: key1, Path: "/", Consistency: ConsistencyLive})
	must(t, err)
	waitIdle(t, ix)
	if got := sc.total(); got > 1+3 { // one access, one budget across all levels
		t.Fatalf("cap 3: %d scans", got)
	}
}

// Prefetching never re-scans what is already cached (a refresh of a directory re-prefetches only missing children).
func TestPrefetchSkipsCached(t *testing.T) {
	ix, sc := newPrefetchIndexer(t, 2, 0)
	ctx := context.Background()
	_, err := ix.Query(ctx, QueryRequest{Key: key1, Path: "/", Consistency: ConsistencyLive})
	must(t, err)
	waitIdle(t, ix)
	before := sc.count("/d0")
	must(t, ix.Refresh(ctx, key1, "/"))
	waitIdle(t, ix)
	if sc.count("/d0") != before {
		t.Fatalf("/d0 re-scanned on a root refresh: %d -> %d", before, sc.count("/d0"))
	}
}
