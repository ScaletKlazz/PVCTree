package indexer

import (
	"context"
	"fmt"
	"runtime"
	"slices"
	"testing"
	"time"
)

// genScanner emits n synthetic file entries for any directory, in batches of 512.
type genScanner struct{ n int }

func (g genScanner) Scan(ctx context.Context, _ Key, _ string, emit func([]Entry) error) error {
	batch := make([]Entry, 0, 512)
	for i := range g.n {
		batch = append(batch, Entry{Name: fmt.Sprintf("file-%08d.bin", i), Type: TypeFile, Size: int64(i), ModTime: 1_700_000_000})
		if len(batch) == cap(batch) || i == g.n-1 {
			if err := emit(batch); err != nil {
				return err
			}
			batch = batch[:0]
		}
	}
	return nil
}

func heapInuse() uint64 {
	runtime.GC()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapInuse
}

func newBenchIndexer(n int) *Indexer {
	ix := New(Config{Epoch: "e", CursorSecret: []byte("s"), MaxBytes: 1 << 40, MaxBytesPerPVC: 1 << 40, MaxEntriesPerPVC: 1 << 40, SoftWatermark: 1}, genScanner{n})
	_ = ix.Register(key1)
	return ix
}

// B-IX-01: build one directory with 1,000,000 entries; report time and real heap per entry.
func BenchmarkBuild1M(b *testing.B) {
	const n = 1_000_000
	for b.Loop() {
		ix := newBenchIndexer(n)
		before := heapInuse()
		start := time.Now()
		if _, err := ix.Query(context.Background(), QueryRequest{Key: key1, Path: "/", Consistency: ConsistencyPreferIndex, Limit: 1}); err != nil {
			b.Fatal(err)
		}
		el := time.Since(start)
		after := heapInuse()
		b.ReportMetric(float64(el.Milliseconds()), "build-ms")
		b.ReportMetric(float64(after-before)/n, "heapB/entry")
		b.ReportMetric(float64(ix.Stats().UsedBytes)/n, "estB/entry")
		runtime.KeepAlive(ix)
	}
}

// B-IX-02: page through a 1,000,000-entry directory 200 at a time with cursors.
// Windows' clock ticks are too coarse to time one ~10µs call, so latency is sampled
// per group of 1024 consecutive pages (mean within group), then P50/P99 across groups.
func BenchmarkPage1M(b *testing.B) {
	const n, group = 1_000_000, 1024
	ix := newBenchIndexer(n)
	ctx := context.Background()
	if _, err := ix.Query(ctx, QueryRequest{Key: key1, Path: "/", Consistency: ConsistencyPreferIndex, Limit: 1}); err != nil {
		b.Fatal(err)
	}
	var lat []float64
	cur := ""
	i := 0
	t := time.Now()
	for b.Loop() {
		pg, err := ix.Query(ctx, QueryRequest{Key: key1, Path: "/", Cursor: cur, Limit: 200})
		if err != nil {
			b.Fatal(err)
		}
		cur = pg.NextCursor // wraps to the first page after the last one
		if i++; i%group == 0 {
			lat = append(lat, float64(time.Since(t).Nanoseconds())/group/1e3)
			t = time.Now()
		}
	}
	if len(lat) == 0 {
		return
	}
	slices.Sort(lat)
	q := func(p float64) float64 { return lat[int(p*float64(len(lat)-1))] }
	b.ReportMetric(q(0.50), "p50-us")
	b.ReportMetric(q(0.99), "p99-us")
}

// ---------- hot-path micro-benchmarks (not gated: they run in seconds) ----------

// A 10,000-entry directory: the typical size of a dataset shard directory.
func indexed(b *testing.B, n int) *Indexer {
	b.Helper()
	ix := newBenchIndexer(n)
	if _, err := ix.Query(context.Background(), QueryRequest{Key: key1, Path: "/", Consistency: ConsistencyPreferIndex, Limit: 1}); err != nil {
		b.Fatal(err)
	}
	return ix
}

// First page of a directory: what every file-list request does.
func BenchmarkQueryFirstPage(b *testing.B) {
	ix := indexed(b, 10_000)
	ctx := context.Background()
	b.ReportAllocs()
	for b.Loop() {
		if _, err := ix.Query(ctx, QueryRequest{Key: key1, Path: "/", Limit: 200}); err != nil {
			b.Fatal(err)
		}
	}
}

// A cursor page: signature check + binary search of the sort key.
func BenchmarkQueryCursorPage(b *testing.B) {
	ix := indexed(b, 10_000)
	ctx := context.Background()
	pg, err := ix.Query(ctx, QueryRequest{Key: key1, Path: "/", Limit: 200})
	if err != nil {
		b.Fatal(err)
	}
	cur := pg.NextCursor
	b.ReportAllocs()
	for b.Loop() {
		if _, err := ix.Query(ctx, QueryRequest{Key: key1, Path: "/", Cursor: cur, Limit: 200}); err != nil {
			b.Fatal(err)
		}
	}
}

// Incremental update after mkdir / upload / rename / delete: create then delete keeps the directory size stable.
func BenchmarkApplyChange(b *testing.B) {
	ix := indexed(b, 10_000)
	e := Entry{Name: "zz-new.bin", Type: TypeFile, Size: 1}
	b.ReportAllocs()
	for b.Loop() {
		if err := ix.ApplyChange(key1, Change{Type: ChangeCreated, Path: "/zz-new.bin", Entry: e}); err != nil {
			b.Fatal(err)
		}
		if err := ix.ApplyChange(key1, Change{Type: ChangeDeleted, Path: "/zz-new.bin"}); err != nil {
			b.Fatal(err)
		}
	}
}

// Name search across one indexed directory; a hit near the end forces a full pass.
func BenchmarkSearch(b *testing.B) {
	ix := indexed(b, 10_000)
	ctx := context.Background()
	for _, q := range []string{"file-00009999", "no-such-name"} {
		b.Run(q, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := ix.Search(ctx, SearchRequest{Key: key1, Path: "/", Query: q, Limit: 50}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkCmpEntry(b *testing.B) {
	x := Entry{Name: "file-00001234.bin", Type: TypeFile}
	y := Entry{Name: "file-00001235.bin", Type: TypeFile}
	for b.Loop() {
		_ = cmpEntry(x, y)
	}
}
