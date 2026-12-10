package agent

import (
	"bytes"
	"context"
	"fmt"
	"runtime"
	"testing"

	"pvc-gateway/internal/indexer"
)

// bytesPerRun is the average heap allocated by fn (after a warm-up, so pools are filled).
func bytesPerRun(n int, fn func(i int)) float64 {
	for i := range 20 {
		fn(-1 - i)
	}
	var a, b runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&a)
	for i := range n {
		fn(i)
	}
	runtime.ReadMemStats(&b)
	return float64(b.TotalAlloc-a.TotalAlloc) / float64(n)
}

// Writing a part and hashing an upload used io.Copy, which allocates a fresh 32 KiB buffer each time: 64 KiB of garbage per small
// file. Both now borrow the shared 64 KiB buffer pool.
func TestUploadPathsReuseCopyBuffers(t *testing.T) {
	dir := t.TempDir()
	v := Volume{UID: "u", Path: dir}
	part := bytes.Repeat([]byte("y"), 1<<20)
	perPart := bytesPerRun(30, func(int) {
		must(t, LocalFS{}.PutPart(v, "pool", 0, int64(len(part)), bytes.NewReader(part), ""))
	})
	small := bytes.Repeat([]byte("x"), 4096)
	sha := shaHex(string(small))
	perFile := bytesPerRun(30, func(i int) {
		_, err := LocalFS{}.PutFile(v, fmt.Sprintf("/f%d", i+100), int64(len(small)), bytes.NewReader(small), sha)
		must(t, err)
	})
	t.Logf("per 1 MiB part: %.0f B, per 4 KiB file: %.0f B", perPart, perFile)
	if raceEnabled {
		t.Skip("allocation thresholds are checked without -race (the race detector makes sync.Pool drop values)")
	}
	if perPart > 16<<10 {
		t.Fatalf("PutPart allocates %.0f B per part: the copy buffer is not pooled", perPart)
	}
	if perFile > 32<<10 {
		t.Fatalf("PutFile allocates %.0f B per file: copy/hash buffers are not pooled", perFile)
	}
}

// Scan reuses one batch slice: emit must not keep it after returning. Every consumer in the tree encodes or copies the batch; this
// test pins the contract by checking that a copied batch keeps its contents while later batches are produced.
func TestScanBatchesAreReusedButCopiesStayValid(t *testing.T) {
	v := newVol(t, "u")
	for i := range 1100 {
		put(t, v, fmt.Sprintf("d/f%04d", i), "")
	}
	var copies [][]indexer.Entry
	must(t, LocalFS{}.Scan(context.Background(), v, "/d", 500, func(es []indexer.Entry) error {
		copies = append(copies, append([]indexer.Entry(nil), es...))
		return nil
	}))
	seen := map[string]bool{}
	for _, b := range copies {
		for _, e := range b {
			if seen[e.Name] {
				t.Fatalf("duplicate %s: a batch was overwritten", e.Name)
			}
			seen[e.Name] = true
		}
	}
	if len(seen) != 1100 {
		t.Fatalf("%d entries", len(seen))
	}
	per := bytesPerRun(10, func(int) {
		must(t, LocalFS{}.Scan(context.Background(), v, "/d", 500, func([]indexer.Entry) error { return nil }))
	})
	t.Logf("per scan of 1100 entries: %.0f B", per)
}
