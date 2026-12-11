# Benchmark Report

[简体中文](benchmark-report.md) · [Test report](unit-test-report.md) · [README](../README.md)

## Upload Status Snapshot: December 11, 2026

The [status benchmark](../internal/gateway/upload_concurrency_test.go) snapshots and sorts 65,536 confirmed part numbers, equivalent to a 64 GiB upload with 1 MiB parts. The session lock protects only the snapshot; sorting uses `slices.Sort` outside that lock and never holds the global upload registry lock. This replaces quadratic insertion sorting.

| Local run | Time per snapshot | Allocation |
| --- | ---: | ---: |
| 1 | 6.87 ms | About 512 KiB, 1 allocation |
| 2 | 6.75 ms | About 512 KiB, 1 allocation |
| 3 | 7.14 ms | About 512 KiB, 1 allocation |

Measured on Windows `amd64`, Go 1.27.0, Intel Core i5-13500H using `go test -run '^$' -bench '^BenchmarkUploadStatus65536Parts$' -benchmem -benchtime=500ms -count=3 ./internal/gateway`. This is an in-process snapshot/sort benchmark: it excludes JSON encoding, HTTP and file I/O, so it is not endpoint latency or upload throughput. The revised upload integrity path stages parts on disk before writing the shared file; that extra I/O has not been re-benchmarked here. Historical transfer throughput below predates that change.

## Local Retest: December 9, 2026

Environment: Windows 11 Pro (`amd64`), Intel Core i5-13500H (12 cores / 16 threads), 63.5 GiB of usable physical memory, and Go 1.27.0. Web benchmarks use Bun 1.3.14, Node.js 25.2.1, and Vitest 1.6.1. These are local measurements on the working tree, not cluster results.

### One-Million-Entry Index

The [index benchmarks](../internal/indexer/bench_test.go) generate one directory of 1,000,000 synthetic entries in batches of 512 and page through it 200 entries at a time. The build metric includes synthetic data generation and index construction and commit, but not disk directory reads.

| Metric | Run 1 | Run 2 | Run 3 |
| --- | ---: | ---: | ---: |
| Build time, `build-ms` | 370 ms | 349 ms | 745 ms |
| Measured heap, `heapB/entry` | 74.80 B/entry | 74.78 B/entry | 74.78 B/entry |
| Index budget, `estB/entry` | 65 B/entry | 65 B/entry | 65 B/entry |
| Cursor page P50 | 11.21 µs | 11.66 µs | 7.311 µs |
| Cursor page P99 | 21.08 µs | 22.93 µs | 12.57 µs |

Each build run uses three iterations. The table uses `build-ms`, the custom reading from the final iteration of each run, not the average `ns/op`. Each pagination run groups 51,200 calls into batches of 1,024 and calculates percentiles from the batch means. P99 does not describe the tail latency of individual calls. Timing varied across runs; this snapshot alone does not establish a regression against the historical results.

### Gateway Transfers: 1 MiB Chunks

The [transfer benchmarks](../internal/gateway/bench_test.go) run the gateway in a separate process and exclude the Agent and load generator from memory figures. The traffic is loopback HTTP with no TLS or real disk I/O. `HeapInuse` is the sampled peak increase over a post-GC baseline, not total process memory. The table records one full run.

| Scenario | Throughput | `TotalAlloc` increase | Peak `HeapInuse` increase |
| --- | ---: | ---: | ---: |
| Upload 1 GiB (1,024 parts) | 134 MiB/s | 42.08 MiB | 2.34 MiB |
| Download 1 GiB (1,024 Range subrequests) | 121 MiB/s | 7.21 MiB | 1.25 MiB |
| 64 concurrent downloads of 100 MiB each | Not measured | 46.84 MiB | 9.60 MiB |

Both full-size cases passed. The concurrent test sets explicit limits of 64 transfers globally and 8 per volume and checks for HTTP `429` when the test caps are exceeded. These are benchmark settings, not the gateway's current per-volume default. `TotalAlloc` is cumulative allocation, not retained heap.

### Web Hot Paths

The [Vitest benchmarks](../web/src/hot.bench.js) run in Node.js. They exclude browser rendering, live uploads, and network I/O. These means come from one run.

| Operation | Mean |
| --- | ---: |
| `sha256Hex` on 1 MiB | 3.7763 ms |
| `planParts` for a 100 GiB file | 10.7836 ms |
| `mergeByKey` for 1,000 PVCs | 3.2933 ms |
| `taskSummary` for 50 uploads | 12.0 µs |
| `SpeedMeter` sample and rate | 1.5 µs |
| `formatSpeed` | 0.7 µs |

### Reproduce

```bash
go test -run '^$' -bench '^BenchmarkBuild1M$' -benchtime 3x -count=3 ./internal/indexer
go test -run '^$' -bench '^BenchmarkPage1M$' -benchtime 51200x -count=3 ./internal/indexer
PVCGW_BENCH=1 go test -count=1 -run '^TestB_TR' -v -timeout 20m ./internal/gateway
(cd web && bun install --frozen-lockfile && bun run vitest bench --run src/hot.bench.js)
```

For PowerShell, set `$env:PVCGW_BENCH = '1'` before running the transfer `go test` command, then clear it. Keep the full workload disabled for regular unit tests and CI.

## Historical Results

### In-Memory Index (December 1, 2026)

Environment: Windows 11, Intel Core i5-13500H, about 64 GiB of memory, and Go 1.26.4. Workload: one directory with 1,000,000 synthetic entries.

| Metric | Historical result |
| --- | ---: |
| Index build time | 162–170 ms |
| Measured heap | 74.8 B/entry, about 71 MiB total |
| Index budget accounting | 65 B/entry |
| Cursor page P50, 200 entries | 5.9–6.0 µs |
| Cursor page P99, 200 entries | 8.4–10.0 µs |

Observed heap was higher than index budget accounting, so the latter should not be read as a runtime memory cap. These pagination percentiles also use batches of 1,024 calls.

### 4 MiB and 1 MiB Transfers (December 2 and 3, 2026)

Loopback measurements on the same historical environment. The current benchmark is fixed at 1 MiB; its reproduction command does not rerun the old 4 MiB configuration.

| Scenario | Chunk size | Throughput | `TotalAlloc` increase | Peak `HeapInuse` increase |
| --- | ---: | ---: | ---: | ---: |
| Upload 1 GiB | 4 MiB | 167 MiB/s | 10.98 MiB | 2.04 MiB |
| Download 1 GiB | 4 MiB | 187 MiB/s | 2.18 MiB | 1.02 MiB |
| 64 concurrent downloads of 100 MiB each | 4 MiB | Not measured | 19.54 MiB | 9.43 MiB |
| Upload 1 GiB | 1 MiB | 109 MiB/s | 42.76 MiB | 2.38 MiB |
| Download 1 GiB | 1 MiB | 161 MiB/s | 7.47 MiB | 1.29 MiB |
| 64 concurrent downloads of 100 MiB each | 1 MiB | Not measured | 50.93 MiB | 9.48 MiB |

In these runs, 1 MiB chunks increased request count and cumulative allocation and reduced throughput. Peak heap at the same concurrency stayed close. Smaller chunks also reduce the data retried after a part fails. The historical 1 GiB runs did not meet the early target of keeping both allocation and peak heap increases below 1 MiB; that target is not the current test gate.

### Hot-Path Microbenchmarks (December 7, 2026)

The Go results used a 10-core Linux machine (kernel 6.8.0-139, Go 1.25.0, `-benchtime 500ms`). The historical Web results used Vitest and Node.js on Windows. Avoid direct comparisons across different operating systems, runtimes, or workloads.

```bash
# Repeat selected Go hot paths
go test -run '^$' -bench 'BenchmarkHTTP|BenchmarkScan|BenchmarkResolveRelease' -benchmem -benchtime 500ms ./internal/...
```

#### Authentication and Tokens

| Benchmark | Time | Allocation | Frequency |
| --- | --- | --- | --- |
| `auth.BenchmarkSign` | 4.7 µs | 1,296 B / 14 allocs | Each gateway request to the Agent |
| `auth.BenchmarkVerify` | 5.7 µs | 1,088 B / 16 allocs | Each Agent request |
| `gateway.BenchmarkAgentToken` | 4.4 µs | 1,088 B / 14 allocs | Each gateway request to the Agent, including per-PVC key derivation |
| `gateway.BenchmarkAuthenticate` | 0.47 µs | 48 B / 1 alloc | Each API request |
| `gateway.BenchmarkGrantPerm` | 0.16 µs | 0 | Each API request |

#### Volume Coordinator

| Benchmark | Time | Allocation |
| --- | --- | --- |
| `BenchmarkResolveRelease` (`Resolve` + `Acquire` + `Release`) | 78 µs | 12.5 KiB / 85 allocs |
| `BenchmarkResolveParallel` | 50 µs | 12.6 KiB / 86 allocs |
| `BenchmarkPVC` | 94 ns | 0 |
| `BenchmarkPVCs/1000` | 1.5 ms | 592 KiB / 15 allocs |
| `BenchmarkParsePolicy` | 133 ns | 0 |

#### Gateway

| Benchmark | Time | Allocation |
| --- | --- | --- |
| `BenchmarkClassify` (5 errors) | 5.2 µs | 120 B / 10 allocs |
| `BenchmarkIdempotency` | 0.59 µs | 25 B / 1 alloc |
| `BenchmarkSlots` | 0.25 µs | 0 |
| `BenchmarkHTTP/files-index` (200 of 2,000 entries over HTTP) | 0.58 ms | 22 KiB / 310 allocs |
| `BenchmarkHTTP/stat` (HTTP and a loopback Agent) | 0.72 ms | 19 KiB / 239 allocs |
| `BenchmarkHTTP/pvcs` | 0.23 ms | 7 KiB / 79 allocs |

#### Index (10,000-Entry Directory)

| Benchmark | Time | Allocation |
| --- | --- | --- |
| `BenchmarkQueryFirstPage` (200 entries) | 12 µs | 11 KiB / 16 allocs |
| `BenchmarkQueryCursorPage` | 24 µs | 12 KiB / 33 allocs |
| `BenchmarkApplyChange` (create and delete) | 2.7 µs | 96 B / 6 allocs |
| `BenchmarkSearch/file-00009999` | 0.88 ms | 136 B / 4 allocs |
| `BenchmarkSearch/no-such-name` | 0.64 ms | 0 |
| `BenchmarkCmpEntry` | 14 ns | 0 |

#### Agent and Mount Discovery

| Benchmark | Time | Allocation |
| --- | --- | --- |
| `BenchmarkRelPath` (6, 55, and 65-byte inputs) | 0.39 / 0.79 / 0.95 µs | 56–336 B / 4 allocs |
| `BenchmarkStat` (`openat2` and `statx` checks) | 38 µs | 644 B / 18 allocs |
| `BenchmarkScan/10000` | 64 ms (6.4 µs/entry) | 4.8 MiB / 50,238 allocs |
| `BenchmarkNumbered` | 0.66 µs | 112 B / 4 allocs |
| `mountinfo.BenchmarkParse/2000` | 4.7 ms (77 MB/s) | 1.7 MiB / 6,015 allocs |

#### Web

| Benchmark | Mean | Frequency |
| --- | --- | --- |
| `sha256Hex 1 MiB` | 2.7 ms | Each upload part |
| `planParts 100 GiB` (102,400 parts) | 3.5 ms | Once per file |
| `mergeByKey 1000 PVCs` | 3.0 ms | Each 30-second refresh |
| `taskSummary 50 uploads` | 2.5 µs | Each progress event |
| `SpeedMeter sample+rate` | 1.3 µs | Each progress event |

### Limits

- In the historical Linux measurements, `Resolve + Acquire + Release` took 78 µs (85 allocations), and the Agent scanned 10,000 entries in about 64 ms. The name search cases used 10,000 entries; there is no measured million-entry search latency here.
- The million-entry index test excludes actual storage I/O. The transfer test excludes production networking, TLS, disks, and CSI and does not measure cross-node handoff latency or throughput.
- These runs do not measure server CPU utilization, kernel copy paths, or browser rendering time. Rerun on the target storage and network before drawing production conclusions.
