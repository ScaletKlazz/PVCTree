<h1 align="center">
  <img src="docs/brand/pvctree-mark.png" width="76" height="76" align="middle" alt="">
  pvcTree
</h1>

<p align="center">
  <strong>Kubernetes 持久卷的 Web 文件管理器</strong><br>
  查看哪些工作负载正在使用持久卷声明（PVC），在浏览器中浏览目录、上传和下载文件。
</p>

<p align="center">
  <a href="https://github.com/ScaletKlazz/PVCTree/actions/workflows/ci.yml?query=branch%3Amain"><img alt="查看主分支的持续集成记录" src="https://img.shields.io/badge/持续集成-运行记录-325B8D?logo=githubactions&amp;logoColor=white"></a>
  <a href="go.mod"><img alt="go.mod 指定的 Go 版本" src="https://img.shields.io/github/go-mod/go-version/ScaletKlazz/PVCTree?label=Go&amp;logo=go&amp;logoColor=white&amp;color=007D9C"></a>
  <a href="LICENSE"><img alt="Apache 2.0 许可证" src="https://img.shields.io/badge/许可证-Apache_2.0-2763AA"></a>
  <a href="docs/benchmark-report.md"><img alt="查看中文性能基准报告" src="https://img.shields.io/badge/性能基准-实测报告-217A57"></a>
</p>

<p align="center">
  <a href="README.md">English</a> · <strong>简体中文</strong><br>
  <a href="#快速体验">快速体验</a> · <a href="#架构设计">架构设计</a> ·
  <a href="docs/flows.zh-CN.md">功能流程</a> · <a href="#部署到-kubernetes">集群部署</a> ·
  <a href="examples/README.zh-CN.md">使用示例</a>
</p>

## 界面截图

下面的演示界面同时显示卷列表、目录树和工作负载的挂载路径，无需连接集群。

![存储卷、目录树与工作负载挂载信息](docs/images/pvc-browser.zh-CN.jpg)

<details>
<summary>查看包含 10 万条演示记录的大目录</summary>

![大目录的分页列表，首批已加载 200 项](docs/images/large-directory.jpg)

</details>

## 快速体验

安装 Bun，然后运行：

```bash
cd web
bun install --frozen-lockfile
bun run dev
```

打开 `http://localhost:5174`，用演示令牌 `demo` 登录。选择 `datasets-imagenet`，打开 `train/images` 即可浏览大目录。演示操作不会改动任何 Kubernetes 集群。

## 主要功能

- **浏览与搜索：** 按名称查找文件，通过游标对目录条目分页。卷离线时，仍可浏览已有索引的目录。
- **文件传输：** 上传文件和文件夹、下载文件，或在有权限的卷之间复制和移动文件。任务面板会显示上传和后台任务的进度。
- **查看挂载：** 查看哪些 Pod 正在使用卷。授权和卷策略允许时，网关会复用工作负载的挂载，或启动临时访问 Pod。
- **中英文切换：** 登录页和管理界面默认跟随浏览器，选取首个支持的语言，否则回退到英文。手动切换后，浏览器会记住你的选择，文件名和路径保持原样。

## 无 Kubernetes 本地运行

此方式启动真实的 Go 服务，需要 Go 1.27（见 [`go.mod`](go.mod)）和 Bun。以下是 Bash 命令，请在三个终端分别从仓库根目录运行：

```bash
# 终端 1：Agent
export PVCGW_LISTEN=127.0.0.1:8090
export PVCGW_LOCAL_CONFIG=deploy/local/local.json
export PVCGW_AGENT_TOKEN_SECRET=local-agent-secret-0123456789
go run ./cmd/agent --mode=local

# 终端 2：Gateway
export PVCGW_LISTEN=127.0.0.1:8080
export PVCGW_MODE=local
export PVCGW_LOCAL_CONFIG=deploy/local/local.json
export PVCGW_USERS_FILE=deploy/local/users.example.json
export PVCGW_AGENT_TOKEN_SECRET=local-agent-secret-0123456789
export PVCGW_CURSOR_SECRET=local-cursor-secret-0123456789
go run ./cmd/gateway

# 终端 3：Web 界面，连接真实网关
cd web
bun install --frozen-lockfile
VITE_MOCK=0 VITE_GATEWAY=http://127.0.0.1:8080 bun run dev
```

用 `demo` 登录。Agent 按[本地配置](deploy/local/local.json)创建 `tmp/vol-a` 和 `tmp/vol-b`。两个 Go 服务必须使用同一份本地配置和相同的 Agent 签名密钥。示例的令牌、授权和密钥仅供本机开发。

## 架构设计

[查看架构图](docs/diagrams/zh-CN/architecture.png) · [Mermaid 源文件](docs/diagrams/zh-CN/architecture.mmd)

- [网关](cmd/gateway)检查令牌授权以及 `pvc-gateway.io/allow-read`、`pvc-gateway.io/allow-write`、`pvc-gateway.io/allow-mount` 标签。[协调器](internal/coordinator)选择访问路由，按需管理临时访问 Pod。单纯浏览不会触发 `WaitForFirstConsumer` 类型的 PVC 绑定。
- [Agent](cmd/agent)从节点或单卷 Pod 中读写文件系统。本地模式使用相同的 API，直接连接固定配置的 Agent，不依赖 Kubernetes。
- [索引](internal/indexer)只缓存目录条目，不缓存文件内容；网关重启后重新建立。打开目录可触发后台预取，默认最多覆盖卷根目录下 3 级；将 `PVCGW_INDEX_PREFETCH_DEPTH` 设为负数可关闭预取。`index-only` 请求不会启动挂载。
- 默认分片 1 MiB（`PVCGW_CHUNK_SIZE`），全局并发传输上限 64（`PVCGW_MAX_TRANSFERS`），每卷上限 32（`PVCGW_MAX_TRANSFERS_PER_PVC`）。

## 功能流程与数据流

- [文件内容和目录元数据分别去哪儿](docs/flows.zh-CN.md#data-flow)
- [打开 PVC 并查看占用它的工作负载](docs/flows.zh-CN.md#access)
- [浏览、搜索与刷新目录](docs/flows.zh-CN.md#browse)
- [选择挂载与切换临时代理](docs/flows.zh-CN.md#mount)
- [上传文件与断点续传](docs/flows.zh-CN.md#upload)
- [下载文件与路由切换续读](docs/flows.zh-CN.md#download)
- [复制、移动与修改权限](docs/flows.zh-CN.md#jobs)

## 部署到 Kubernetes

### Helm（GHCR）

[pvcTree Chart](charts/pvctree/README.zh-CN.md)编排 Gateway、Node Agent 和 Web，支持镜像配置、引用已有认证 Secret，以及可选的 Ingress。按[安装与使用示例](examples/README.zh-CN.md)准备镜像和限定范围的凭据，再体验活跃卷和空闲卷。

```bash
helm upgrade --install pvctree oci://ghcr.io/scaletklazz/charts/pvctree \
  --version 0.1.0 -n pvc-gateway --create-namespace --wait --timeout 5m
```

安装前先准备认证 Secret。发布版 Chart 按 digest 固定引用配套的三个 GHCR 镜像。源码构建使用 `./charts/pvctree`，再选择本地或镜像仓库配置。[发布与包可见性](docs/publishing.zh-CN.md) · [本地 kind](examples/helm/kind.values.yaml) · [私有仓库](examples/helm/registry.values.yaml) · [Ingress](examples/helm/ingress.values.yaml) · [示例 PVC 与工作负载](examples/kubernetes/volumes.yaml) · [API 调用](examples/api/read-volume.sh)

### Kustomize

```bash
REGISTRY=registry.example.com/your-team
TAG=dev
docker build --target gateway -t "$REGISTRY/pvc-gateway-gateway:$TAG" .
docker build --target agent -t "$REGISTRY/pvc-gateway-agent:$TAG" .
docker build -t "$REGISTRY/pvc-gateway-web:$TAG" web/
```

将镜像发布到集群可拉取的仓库。在 [`deploy/base/manifest.yaml`](deploy/base/manifest.yaml) 中更新三处镜像引用和 `PVCGW_AGENT_IMAGE`，检查 `PVCGW_WATCH_NAMESPACES`、Node Agent 的宿主机挂载及权限。

启动工作负载前，在 `pvc-gateway` 命名空间中创建同名 Secret。基础清单不包含凭证。准备两个不同的随机签名密钥（各至少 16 字节），再根据[用户配置样例](deploy/base/users.example.json)准备 `users.json`：填入独立的访问令牌，只授权需要访问的 PVC。实际文件放在 Git 忽略的 `secrets/` 目录或仓库外，不要在集群使用本地演示令牌。

```bash
kubectl create namespace pvc-gateway --dry-run=client -o yaml | kubectl apply -f -
kubectl -n pvc-gateway create secret generic pvc-gateway \
  --from-file=agent-token-secret=secrets/agent-token-secret \
  --from-file=cursor-secret=secrets/cursor-secret \
  --from-file=users.json=secrets/users.json

kubectl apply -k deploy/base
kubectl -n pvc-gateway port-forward svc/pvc-gateway-web 8080:80
```

创建 Secret 的命令用于首次安装；已有 Secret 由你的部署流程维护。建议先在测试集群确认挂载路径和访问模式，再打开 `http://localhost:8080`，使用你配置的访问令牌。

## 性能基准

以下是 2026 年 12 月 9 日在 Windows 11、Intel Core i5-13500H、Go 1.27.0 上的本地实测。索引测试生成单目录 100 万条记录，构建耗时不含真实文件系统 I/O。

| 索引指标 | 结果 |
| --- | ---: |
| 构建 100 万条目索引 | 3 轮结果为 349–745 ms |
| 索引堆内存 | 约 71 MiB（74.8 B/条） |
| 游标续页，每页 200 条 | P50 7.31–11.66 µs；P99 12.57–22.93 µs |

分页耗时每 1,024 次调用先取平均，再计算分位数，并非单次调用的长尾时延。传输测试使用合成数据、回环 HTTP，不含 TLS 和磁盘 I/O，且只统计网关内存，不能用于预测真实集群吞吐量。

| 1 MiB 分片传输 | 吞吐量 | 累计分配量 | 堆内存峰值增量 |
| --- | ---: | ---: | ---: |
| 上传 1 GiB | 134 MiB/s | 42.08 MiB | 2.34 MiB |
| 下载 1 GiB | 121 MiB/s | 7.21 MiB | 1.25 MiB |
| 64 路并发下载，每路 100 MiB | 未记录 | 46.84 MiB | 9.60 MiB |

在仓库根目录运行以下命令可复测：

```bash
go test -run '^$' -bench Build1M -benchtime 3x -count 3 ./internal/indexer/
go test -run '^$' -bench Page1M -benchtime 51200x -count 3 ./internal/indexer/
PVCGW_BENCH=1 go test -count=1 -run 'TestB_TR' -v -timeout 20m ./internal/gateway/
```

[完整基准报告](docs/benchmark-report.md)列出每轮测量值、4 MiB 分片历史对照，以及 Go 和前端微基准。

## 测试

[测试报告](docs/unit-test-report.zh-CN.md)记录了 Go 297 项通过、4 项跳过，前端 150 项通过，Go 整体语句覆盖率 81.6%。这是本地结果，不是集群验收或远程 CI 结果。

```bash
go test ./...
(cd web && bun install --frozen-lockfile && bun run test && bun run build)
```

## 参与贡献

欢迎阅读[贡献指南](CONTRIBUTING.md)和[社区行为准则](CODE_OF_CONDUCT.md)。涉及安全的问题请按[安全报告说明](SECURITY.md)私下反馈。

[贡献者名单](CONTRIBUTORS.md) · [项目 Logo](docs/brand/README.md)

## 许可证

项目采用 [Apache License 2.0](LICENSE)。
