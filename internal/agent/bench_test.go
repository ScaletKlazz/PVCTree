package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"pvc-gateway/internal/indexer"
)

// relPath runs on every agent request (it also rejects ".." components, so only valid paths are measured); Scan is the directory listing behind every index miss and refresh.

func BenchmarkRelPath(b *testing.B) {
	for _, p := range []string{"/a.txt", "/datasets/imagenet/train/n01440764/n01440764_10026.JPEG", "/ckpt/llama-3-70b/global_step_12000/mp_rank_07/model_optim_rng.pt"} {
		b.Run(fmt.Sprintf("len%d", len(p)), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := relPath(p); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkScan(b *testing.B) {
	for _, n := range []int{100, 10_000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			dir := b.TempDir()
			for i := range n {
				if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("f-%06d.bin", i)), nil, 0o644); err != nil {
					b.Fatal(err)
				}
			}
			v := Volume{UID: "u", Path: dir}
			b.ReportAllocs()
			for b.Loop() {
				got := 0
				if err := (LocalFS{}).Scan(context.Background(), v, "/", 512, func(es []indexer.Entry) error { got += len(es); return nil }); err != nil {
					b.Fatal(err)
				}
				if got != n {
					b.Fatalf("got %d entries", got)
				}
			}
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/float64(n), "ns/entry")
		})
	}
}

// Stat is the guard before every download range and after every write.
func BenchmarkStat(b *testing.B) {
	dir := b.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "a", "b", "c"), 0o755); err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a", "b", "c", "f.bin"), []byte("x"), 0o644); err != nil {
		b.Fatal(err)
	}
	v := Volume{UID: "u", Path: dir}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := (LocalFS{}).Stat(v, "/a/b/c/f.bin"); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkNumbered(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		_ = numbered("dir/sub/dataset-shard-00017.tar.gz", 3)
	}
}

// One small-file upload (PutFile = PutPart + CompleteUpload): a folder of many small files does this per file.
func BenchmarkPutFile(b *testing.B) {
	dir := b.TempDir()
	v := Volume{UID: "u", Path: dir}
	data := bytes.Repeat([]byte("x"), 4096)
	sum := sha256.Sum256(data)
	sha := hex.EncodeToString(sum[:])
	i := 0
	b.ReportAllocs()
	for b.Loop() {
		i++
		if _, err := (LocalFS{}).PutFile(v, fmt.Sprintf("/f%07d", i), int64(len(data)), bytes.NewReader(data), sha); err != nil {
			b.Fatal(err)
		}
	}
}

// One 1 MiB part written into an upload temp file (the big-file path).
func BenchmarkPutPart1MiB(b *testing.B) {
	dir := b.TempDir()
	v := Volume{UID: "u", Path: dir}
	data := bytes.Repeat([]byte("y"), 1<<20)
	b.SetBytes(int64(len(data)))
	b.ReportAllocs()
	for b.Loop() {
		if err := (LocalFS{}).PutPart(v, "bench", 0, int64(len(data)), bytes.NewReader(data), ""); err != nil {
			b.Fatal(err)
		}
	}
}
