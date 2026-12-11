# 单元与集成测试报告

[English](unit-test-report.md) · [性能基准报告](benchmark-report.md) · [项目说明](../README.zh-CN.md)

## 可靠性修复回归：2026 年 12 月 11 日

最终 `go test -p 1 -count=1 ./...` 全量运行通过 328 个顶层用例，包括 Helm 4.3.3 Chart 检查和发布工具；4 个 Windows 符号链接用例跳过。`go vet ./...` 以及 Agent、Gateway、协调器三个完整测试包的 `go test -race -p 1 -count=1` 检测也通过。前端 21 个文件、152 项测试通过，生产构建成功，仍有包体积提示。本轮基于 Windows、临时文件、模拟 Kubernetes 客户端和回环 HTTP，不是已部署集群的验收。

| 范围 | 回归证据 |
| --- | --- |
| 删除上下文 | [真实 Vue 处理函数测试](../web/src/deleteContext.test.js)：确认弹窗期间或队列执行期间切换 PVC，后续删除及失败重试仍指向原 PVC。 |
| 并发上传 | [网关测试](../internal/gateway/upload_concurrency_test.go)：同分片重叠重试、不同分片并行、提交互斥、活跃会话清理及结果不确定时的摘要绑定；[代理测试](../internal/agent/safety_test.go)：迟到的错误分片不能修改已经提交的文件。 |
| Fencing 与重启 | [各传输接口](../internal/agent/safety_test.go)均拒绝旧代次令牌；[协调器测试](../internal/coordinator/generation_test.go)覆盖节点代理、临时代理存活时的恢复，以及双端代次查询和恢复失败时拒绝发布。 |
| 释放与取消 | [并发 HTTP 测试](../internal/agent/safety_test.go)：扫描、复制、移动、拉取和权限修改，每类同时启动 4 个请求并确认全部取消；同代理跨卷复制、移动也登记源卷。 |
| 权限撤销 | [后台任务测试](../internal/gateway/job_access_test.go)：策略或用户授权变化、PV 重新绑定后不再处理后续文件；无进度的复制、权限修改和拉取也会取消，撤权失败的移动保留源文件，远端取消不会误报为任务成功。网关已观察到新策略后，无进度任务默认每秒检查一次。 |
| 跨代理传输时限 | [租约测试](../internal/agent/read_lease_test.go)覆盖文件、UID、接口限制，以及续期、过期、fencing、取消正在读取的请求；[网关测试](../internal/gateway/read_lease_test.go)在多 Range 拉取期间将可控时钟推进到 75 秒，并验证续期失败时取消。这是过期逻辑回归，不是大文件吞吐实测。 |
| 校验与状态查询 | [校验测试](../internal/agent/safety_test.go)确认目标读取错误被返回；[状态测试与基准](../internal/gateway/upload_concurrency_test.go)确认快照排序结果和独立会话锁。 |

跨代理移动单个文件时的 `skip` 行为按既定语义保留并固定为回归测试：保留已存在的目标，删除源文件。撤销权限会取消后续执行，不会回滚已经完成的修改。

并发检测命令为 `go test -race -p 1 ./internal/agent ./internal/gateway ./internal/coordinator`，[CI 工作流](../.github/workflows/ci.yml)已加入这一检查。Vue 用例执行真实 SFC 处理函数，但弹窗和网络经过模拟，不是浏览器渲染验收。

**升级边界：**代次查询和可续期的文件只读租约属于新增内部 Agent API，网关、节点代理和已经运行的每 PVC 临时代理需要同步升级，旧代理会拒绝访问。本轮未验证真实 CSI、Linux 专属挂载与安全路径或已部署环境的混合版本升级。下方 12 月 9 日的覆盖率属于历史数据，不是这轮修改后的覆盖率。

## 本地实测：2026 年 12 月 9 日

环境：Windows 11 专业版（`amd64`）、Go 1.27.0、Bun 1.3.14、Node.js 25.2.1、Vitest 1.6.1。测试基于本地工作树，不是已发布版本或 GitHub Actions 的运行结果。

| 测试集 | 通过 | 失败 | 跳过 | 语句覆盖率 |
| --- | ---: | ---: | ---: | ---: |
| Go 顶层用例 | 297 | 0 | 4 | 81.6% |
| 前端测试（20 个文件） | 150 | 0 | 0 | 未测量 |

Go 数量不含子用例，包括单元测试，以及使用临时目录、模拟 Kubernetes 客户端和回环 HTTP 的本地集成测试。本轮包含小规模传输回归用例；完整数据量的结果另见[性能基准报告](benchmark-report.md)。

## Go 分包结果

| 包 | 通过 | 跳过 | 语句覆盖率 | 已验证行为举例 |
| --- | ---: | ---: | ---: | --- |
| `cmd/agent` | 0 | 0 | 0.0% | 编译通过，当前包没有测试用例；Agent 逻辑在 `internal/agent` 中测试。 |
| `cmd/gateway` | 4 | 0 | 16.8% | [配置解析、Agent 配额默认值和策略撤销时的索引淘汰](../cmd/gateway/config_test.go)。 |
| `internal/agent` | 68 | 4 | 77.2% | [文件系统操作](../internal/agent/fs_test.go)、[分片上传及提交](../internal/agent/upload_test.go)、[本地传输](../internal/agent/xfer_test.go)。 |
| `internal/auth` | 6 | 0 | 92.9% | [令牌验证、拒绝过短的密钥、挂载上报权限隔离](../internal/auth/token_test.go)。 |
| `internal/coordinator` | 101 | 0 | 92.7% | [按需路由与 Agent 生命周期](../internal/coordinator/coordinator_test.go)、[RWO 放置与访问通道交接](../internal/coordinator/rwo_test.go)、[未绑定卷处理](../internal/coordinator/adopt_test.go)。 |
| `internal/gateway` | 79 | 0 | 86.2% | [HTTP 鉴权、分页、幂等](../internal/gateway/api_test.go)、[访问策略](../internal/gateway/policy_test.go)、[后台操作](../internal/gateway/jobs_test.go)。 |
| `internal/indexer` | 35 | 0 | 92.1% | [分页、无效及过期游标、预算上限、淘汰](../internal/indexer/indexer_test.go)、[预取深度与限制](../internal/indexer/prefetch_test.go)。 |
| `internal/mountinfo` | 4 | 0 | 100.0% | [挂载信息解析、转义、异常行和挂载类型分类](../internal/mountinfo/mountinfo_test.go)。 |

整体覆盖率 81.6% 来自 Windows 构建的 Go 覆盖率文件，统计执行过的语句，不是分支覆盖率，也不包含仅在 Linux 编译的源码。

## 前端覆盖内容

| 范围 | 已验证行为举例 |
| --- | --- |
| API 与浏览状态 | [请求处理](../web/src/api.test.js)、[游标过期及过时响应](../web/src/pager.test.js)、[连接状态](../web/src/connect.test.js)、[列表刷新](../web/src/refresh.test.js)。 |
| 上传与传输 | [分片校验与重试](../web/src/upload.test.js)、[文件夹上传规划](../web/src/folder.test.js)、[文件夹上传及进度](../web/src/folderUpload.test.js)、[传输目标选择约束](../web/src/transfer.test.js)。 |
| 用户操作 | [选择文件](../web/src/selection.test.js)、[权限输入校验](../web/src/perm.test.js)、[操作重试](../web/src/ops.test.js)、[任务进度汇总](../web/src/taskSummary.test.js)。 |
| 中英文界面 | [中英文状态显示](../web/src/status.test.js)。单元测试未覆盖浏览器语言菜单或偏好存储。 |

## 未覆盖与后续验证

- **Windows 本轮未执行**：当前环境创建符号链接失败，跳过 `TestSymlinks`、`TestTransferSkipsSpecialFilesAndKeepsSymlinks`、`TestTransferNeverLeavesTheVolume` 和 `TestChmodDoesNotFollowSymlinks`。仅限 Linux 的 `openat2`、`statx` 和挂载用例未编入本轮。建议在满足内核版本和挂载权限的 Linux 环境补测，普通运行器不一定能跑有权限要求的用例。
- **不等于集群验收**：未测试真实 CSI 挂载与分离、跨节点交接或真实 RWO/RWX 工作负载下的存储行为。这些需要在测试集群中单独验证。
- **浏览器流程未自动化**：语言切换、刷新后的选择记忆和布局已用模拟数据手动验证，不计入 150 条单元用例。建议补充覆盖首次进入、切换和刷新的浏览器用例。
- [CI 工作流](../.github/workflows/ci.yml)配置在 PR 和推送到 `main` 时运行 Go 测试及前端测试、构建。本报告不是远程 CI 结果，也不代表配置了必过的分支保护。本轮未运行竞态检测，未测量 JavaScript 行覆盖率。

## Helm Chart 检查：2026 年 12 月 10 日

[Chart 测试](../charts/tests/render_test.go)已分别在 Helm 3.22.2 和 4.3.3 下本地通过，覆盖默认配置与三组示例、自定义 release 连接、Secret 引用、镜像 digest、组件开关和无效配置。[Helm CI 矩阵](../.github/workflows/ci.yml)会独立运行这些检查，结果与原有应用测试分开记录。

三组渲染结果和[示例工作负载](../examples/kubernetes/volumes.yaml)共 41 个资源通过 Kubernetes 1.32 严格 schema 校验。Chart 打包成功，API 示例通过 `bash -n`。本轮验证了配置与清单结构，未在测试集群中执行安装、镜像拉取或 CSI 挂载。

## 本地复现

```bash
mkdir -p tmp
go test -cover -coverprofile=tmp/pvctree-unit-cover.out -count=1 ./...
go tool cover -func=tmp/pvctree-unit-cover.out

cd web
bun install --frozen-lockfile
bun run test --reporter=json --outputFile=../tmp/pvctree-web-unit.json
```

在 PowerShell 里，把 `mkdir -p tmp` 换成 `New-Item -ItemType Directory -Force tmp`，并将 `'-coverprofile=tmp/pvctree-unit-cover.out'` 和 `'-func=tmp/pvctree-unit-cover.out'` 整个参数加引号。普通测试不设置 `PVCGW_BENCH`；生成的结果文件放在 Git 已忽略的 `tmp/` 目录。
