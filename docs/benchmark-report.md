# 性能基准报告

[English](benchmark-report.en.md) · [测试报告](unit-test-report.zh-CN.md) · [项目说明](../README.zh-CN.md)

## 上传状态快照：2026 年 12 月 11 日

[状态查询基准](../internal/gateway/upload_concurrency_test.go)复制并排序 65,536 个已确认分片编号，相当于按 1 MiB 分片上传 64 GiB 文件。会话锁仅保护快照复制，`slices.Sort` 在锁外执行，整个过程不持有全局上传表锁，替换了原先平方复杂度的插入排序。

| 本地轮次 | 每次快照耗时 | 内存分配 |
| --- | ---: | ---: |
| 1 | 6.87 ms | 约 512 KiB，1 次分配 |
| 2 | 6.75 ms | 约 512 KiB，1 次分配 |
| 3 | 7.14 ms | 约 512 KiB，1 次分配 |

环境为 Windows `amd64`、Go 1.27.0、Intel Core i5-13500H，命令为 `go test -run '^$' -bench '^BenchmarkUploadStatus65536Parts$' -benchmem -benchtime=500ms -count=3 ./internal/gateway`。这里只测量进程内的快照与排序，不包含 JSON 编码、HTTP 或文件读写，不能当作接口总延迟或上传吞吐。新的上传完整性检查会先暂存分片，再写入共享文件，额外磁盘读写尚未重新测量；下方历史传输吞吐早于这项修改。

## 当前工作树复测：2026 年 12 月 9 日

环境：Windows 11 专业版（`amd64`）、Intel Core i5-13500H（12 核 / 16 线程）、63.5 GiB 可用物理内存、Go 1.27.0。前端使用 Bun 1.3.14、Node.js 25.2.1 和 Vitest 1.6.1。以下是同一台开发机上的实测，不是集群结果。

### 百万条目索引

[索引基准](../internal/indexer/bench_test.go)用合成扫描器生成一个目录的 1,000,000 条文件记录，每批 512 条；分页每页 200 条。构建耗时只包含合成数据生成、索引构建和提交，不包含磁盘读目录。

| 指标 | 第 1 次 | 第 2 次 | 第 3 次 |
| --- | ---: | ---: | ---: |
| 构建耗时 `build-ms` | 370 ms | 349 ms | 745 ms |
| 堆占用 `heapB/entry` | 74.80 B/条 | 74.78 B/条 | 74.78 B/条 |
| 预算记账 `estB/entry` | 65 B/条 | 65 B/条 | 65 B/条 |
| 游标续页 P50 | 11.21 µs | 11.66 µs | 7.311 µs |
| 游标续页 P99 | 21.08 µs | 22.93 µs | 12.57 µs |

构建基准每次命令重复 3 轮，每轮 3 次迭代。表里的 `build-ms` 是每轮最后一次迭代的自定义指标，不是 Go 输出的平均 `ns/op`。分页每轮 51,200 次调用，先按每 1,024 次取平均，再统计分位数；P99 不代表单次请求的长尾。构建和分页用时波动明显，不能仅凭本次快照与历史样本判断性能回归。

### 网关传输：1 MiB 分片

[传输基准](../internal/gateway/bench_test.go)把网关放在独立子进程中，Agent 和负载生成器不计入内存统计。测试走本机 HTTP 回环，无 TLS 和真实磁盘 I/O；`HeapInuse` 是相对 GC 后基线的采样峰值增量，不是进程总内存。以下为一次完整运行。

| 场景 | 吞吐量 | `TotalAlloc` 增量 | `HeapInuse` 峰值增量 |
| --- | ---: | ---: | ---: |
| 上传 1 GiB（1,024 个分片） | 134 MiB/s | 42.08 MiB | 2.34 MiB |
| 下载 1 GiB（1,024 个 Range 子请求） | 121 MiB/s | 7.21 MiB | 1.25 MiB |
| 64 路并发下载，每路 100 MiB | 未统计 | 46.84 MiB | 9.60 MiB |

两个完整传输用例都通过。并发用例显式设置全局 64 路、每卷 8 路，并在全部在途时验证超额请求返回 HTTP `429`。这是基准的配置，不是当前网关的每卷默认上限。`TotalAlloc` 是累计分配量，不是常驻堆占用。

### 前端热路径

[Vitest 基准](../web/src/hot.bench.js)在 Node.js 中执行，不含浏览器渲染、真实上传或网络。表中为一次运行的平均耗时。

| 操作 | 平均耗时 |
| --- | ---: |
| `sha256Hex` 处理 1 MiB | 3.7763 ms |
| `planParts` 规划 100 GiB 文件 | 10.7836 ms |
| `mergeByKey` 合并 1,000 个 PVC | 3.2933 ms |
| `taskSummary` 汇总 50 条上传任务 | 12.0 µs |
| `SpeedMeter` 采样和计算速率 | 1.5 µs |
| `formatSpeed` 格式化速率 | 0.7 µs |

### 复现命令

```bash
go test -run '^$' -bench '^BenchmarkBuild1M$' -benchtime 3x -count=3 ./internal/indexer
go test -run '^$' -bench '^BenchmarkPage1M$' -benchtime 51200x -count=3 ./internal/indexer
PVCGW_BENCH=1 go test -count=1 -run '^TestB_TR' -v -timeout 20m ./internal/gateway
(cd web && bun install --frozen-lockfile && bun run vitest bench --run src/hot.bench.js)
```

PowerShell 中在传输命令前单独运行 `$env:PVCGW_BENCH = '1'`，再执行 `go test`，完成后清除该变量。常规单元测试和 CI 不需要打开完整负载。

## 历史对照

### 内存索引（2026 年 12 月 1 日）

环境：Windows 11、Intel Core i5-13500H、约 64 GiB 内存、Go 1.26.4。负载为单目录 100 万条合成文件记录。

| 指标 | 历史结果 |
| --- | ---: |
| 构建耗时 | 162–170 ms |
| 堆占用 | 74.8 B/条，合计约 71 MiB |
| 预算记账 | 65 B/条 |
| 游标续页 P50（每页 200 条） | 5.9–6.0 µs |
| 游标续页 P99（每页 200 条） | 8.4–10.0 µs |

实测堆占用高于预算记账，预算数值不能直接当作运行时内存上限。历史分页同样按每 1,024 次的平均值统计分位数。

### 4 MiB 和 1 MiB 传输（2026 年 12 月 2 日、3 日）

同一历史环境下的回环 HTTP 测量。当前基准固定 1 MiB，不能用复现命令直接重跑历史 4 MiB 配置。

| 场景 | 分片 | 吞吐量 | `TotalAlloc` 增量 | `HeapInuse` 峰值增量 |
| --- | ---: | ---: | ---: | ---: |
| 上传 1 GiB | 4 MiB | 167 MiB/s | 10.98 MiB | 2.04 MiB |
| 下载 1 GiB | 4 MiB | 187 MiB/s | 2.18 MiB | 1.02 MiB |
| 64 路并发下载，每路 100 MiB | 4 MiB | 未统计 | 19.54 MiB | 9.43 MiB |
| 上传 1 GiB | 1 MiB | 109 MiB/s | 42.76 MiB | 2.38 MiB |
| 下载 1 GiB | 1 MiB | 161 MiB/s | 7.47 MiB | 1.29 MiB |
| 64 路并发下载，每路 100 MiB | 1 MiB | 未统计 | 50.93 MiB | 9.48 MiB |

此组测量中，1 MiB 分片增加了请求数和累计分配，吞吐较低；同样并发量下的堆峰值接近。更小的分片也缩小了单个分片失败后的重传量。历史 1 GiB 用例未达到早期的累计分配和堆峰值增量均低于 1 MiB 的目标；该目标不是当前测试门槛。

### 高频路径微基准（2026 年 12 月 7 日）

以下 Go 数据来自 10 核 Linux（内核 6.8.0-139、Go 1.25.0、`-benchtime 500ms`）。前端数据来自 Windows 上的 Vitest / Node.js。不同操作系统、依赖版本与负载形态的数值不宜直接比较。

```bash
# 复测几条代表性的 Go 热路径
go test -run '^$' -bench 'BenchmarkHTTP|BenchmarkScan|BenchmarkResolveRelease' -benchmem -benchtime 500ms ./internal/...
```

#### 鉴权与令牌

| 基准 | 耗时 | 分配 | 调用频率 |
|---|---|---|---|
| `auth.BenchmarkSign` | 4.7 µs | 1296 B / 14 次 | 网关每次调用 Agent（每个分片、每次扫描、每次 stat） |
| `auth.BenchmarkVerify` | 5.7 µs | 1088 B / 16 次 | Agent 每个请求 |
| `gateway.BenchmarkAgentToken`（含按 PVC 派生密钥） | 4.4 µs | 1088 B / 14 次 | 同 Sign |
| `gateway.BenchmarkAuthenticate` | 0.47 µs | 48 B / 1 次 | 每个 API 请求 |
| `gateway.BenchmarkGrantPerm` | 0.16 µs | 0 | 每个 API 请求 |

#### 卷访问协调器

| 基准 | 耗时 | 分配 |
|---|---|---|
| `BenchmarkResolveRelease`（Resolve + Acquire + Release） | 78 µs | 12.5 KiB / 85 次 |
| `BenchmarkResolveParallel` | 50 µs | 12.6 KiB / 86 次 |
| `BenchmarkPVC` | 94 ns | 0 |
| `BenchmarkPVCs/1000`（列表刷新） | 1.5 ms | 592 KiB / 15 次 |
| `BenchmarkParsePolicy` | 133 ns | 0 |

#### 网关内部

| 基准 | 耗时 | 分配 |
|---|---|---|
| `BenchmarkClassify`（5 种错误） | 5.2 µs（约 1 µs/个） | 120 B / 10 次 |
| `BenchmarkIdempotency` | 0.59 µs | 25 B / 1 次 |
| `BenchmarkSlots` | 0.25 µs | 0 |
| `BenchmarkHTTP/files-index`（经 HTTP，2000 项目录取首页 200 条） | 0.58 ms | 22 KiB / 310 次 |
| `BenchmarkHTTP/stat`（经 HTTP 和回环 Agent） | 0.72 ms | 19 KiB / 239 次 |
| `BenchmarkHTTP/pvcs` | 0.23 ms | 7 KiB / 79 次 |

#### 索引（一万项目录）

| 基准 | 耗时 | 分配 |
|---|---|---|
| `BenchmarkQueryFirstPage`（200 条） | 12 µs | 11 KiB / 16 次 |
| `BenchmarkQueryCursorPage`（验签 + 二分） | 24 µs | 12 KiB / 33 次 |
| `BenchmarkApplyChange`（一次新增 + 一次删除） | 2.7 µs | 96 B / 6 次 |
| `BenchmarkSearch/file-00009999` | 0.88 ms | 136 B / 4 次 |
| `BenchmarkSearch/no-such-name` | 0.64 ms | 0 |
| `BenchmarkCmpEntry` | 14 ns | 0 |

#### Agent 与挂载发现

| 基准 | 耗时 | 分配 |
|---|---|---|
| `BenchmarkRelPath`（6 / 55 / 65 字节路径） | 0.39 / 0.79 / 0.95 µs | 56–336 B / 4 次 |
| `BenchmarkStat`（openat2 + statx 校验） | 38 µs | 644 B / 18 次 |
| `BenchmarkScan/10000` | 64 ms（6.4 µs/项） | 4.8 MiB / 50238 次 |
| `BenchmarkNumbered` | 0.66 µs | 112 B / 4 次 |
| `mountinfo.BenchmarkParse/2000`（2000 行 mountinfo） | 4.7 ms，77 MB/s | 1.7 MiB / 6015 次 |

#### 前端

| 基准 | 平均 | 调用频率 |
|---|---|---|
| `sha256Hex 1 MiB` | 2.7 ms | 每个上传分片 |
| `planParts 100 GiB`（102400 片） | 3.5 ms | 每个文件一次 |
| `mergeByKey 1000 PVCs` | 3.0 ms | 每 30 秒 |
| `taskSummary 50 uploads` | 2.5 µs | 每个进度事件 |
| `SpeedMeter sample+rate` | 1.3 µs | 每个进度事件 |

### 结果边界

- 在历史 Linux 数据中，`Resolve + Acquire + Release` 为 78 µs（85 次分配），Agent 扫描 10,000 项约 64 ms。搜索用例只测了 10,000 项，不应把外推的百万项耗时写成实测。
- 百万条目索引基准不含真实存储 I/O。传输基准不含真实网络、TLS、磁盘或 CSI，也没有验证跨节点切换过程的吞吐及延迟。
- 未测量服务端 CPU、内核拷贝路径或浏览器渲染耗时。正式部署前仍需在目标存储与网络上复测。
