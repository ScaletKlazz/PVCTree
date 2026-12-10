# 将镜像和 Helm Chart 发布到 GHCR

[English](publishing.md) · [Chart 文档](../charts/pvctree/README.zh-CN.md) · [使用示例](../examples/README.zh-CN.md)

[发布工作流](../.github/workflows/publish.yml)由推送 `v` 版本标签触发，使用仓库自带的 `GITHUB_TOKEN` 和 `packages: write` 权限；Actions 中无需另配个人令牌。

| 产物 | 0.1.0 版本的地址 |
| --- | --- |
| Gateway 镜像 | `ghcr.io/scaletklazz/pvctree-gateway:v0.1.0` |
| Agent 镜像 | `ghcr.io/scaletklazz/pvctree-agent:v0.1.0` |
| Web 镜像 | `ghcr.io/scaletklazz/pvctree-web:v0.1.0` |
| Helm Chart | `oci://ghcr.io/scaletklazz/charts/pvctree`，版本 `0.1.0` |

## 发布版本

1. 更新 [Chart.yaml](../charts/pvctree/Chart.yaml) 的 `version`。每次发布使用新的 SemVer，例如 `0.1.1` 或 `0.2.0-rc.1`。
2. 提交并推送源代码，确认标签指向准备发布的提交。
3. 推送匹配的版本标签。当前初始版本使用：

```bash
git tag v0.1.0
git push origin v0.1.0
```

标签版本必须与 Chart 版本一致。流水线先运行应用测试、前端构建与测试、Helm 3/4 检查，再构建并推送三个组件的 `linux/amd64`、`linux/arm64` 镜像。

三个镜像都推送成功后，[release-chart](../tools/release-chart/main.go)复制源 Chart，填入 GHCR 地址和本次镜像的精确 digest，并设置 `appVersion`。Helm 发布这份副本，再拉回验证。源码中的本地 `:dev` 默认值保留，打包的 `.tgz` 也会作为工作流附件保存。

## 首次发布的可见性

GHCR 新建的包默认是 private，即使源代码仓库已经公开。开源安装时，请在 GitHub 账号的 **Packages** 中分别打开这四个包，在 **Package settings → Change visibility** 中改为 **Public**。OCI 来源信息会将包关联到本仓库。

最后的 **Verify anonymous pulls** 任务使用未登录仓库的新 runner，检查三个镜像清单，并拉取、渲染 Chart。首次发布时，完成可见性设置后，重新运行这一项失败任务即可；后续版本沿用包的可见性。

如果组织限制创建或发布包，需要允许该仓库的 Actions 写入。先前通过其他方式创建的包，可能还需在 **Manage Actions access** 中授权本仓库。

## 安装发布版

先按[示例第 2 步](../examples/README.zh-CN.md#2-准备限定范围的认证信息)创建命名空间和认证 Secret，再安装：

```bash
helm upgrade --install pvctree oci://ghcr.io/scaletklazz/charts/pvctree \
  --version 0.1.0 --namespace pvc-gateway --create-namespace \
  --set 'gateway.watchNamespaces[0]=pvctree-example' --wait --timeout 5m
kubectl -n pvc-gateway port-forward svc/pvctree-web 8080:80
```

发布版 Chart 已按 digest 引用对应镜像。公开包无需仓库登录凭据，可以继续体验 [PVC 和界面示例](../examples/README.zh-CN.md#4-体验正在使用与空闲的卷)。

使用私有包时，Helm 需要通过可读 packages 的 GitHub personal access token（classic）登录。在 release 命名空间创建 Kubernetes `dockerconfigjson` Secret，再通过 `imagePullSecrets` 指定其名称；协调器会为其他命名空间内的临时 Agent 复制它。

## 手动发布

顺序与流水线相同：先推送三个镜像，记录各镜像推送后返回的清单 digest，再运行 `release-chart`、打包并推送。`tmp/digests/` 中需有 `gateway.digest`、`agent.digest`、`web.digest`：

```bash
go run ./tools/release-chart -repository ScaletKlazz/PVCTree -version 0.1.0
helm lint --strict tmp/release-chart
mkdir -p tmp/charts
helm package tmp/release-chart --destination tmp/charts
# GHCR_TOKEN 为具有 write:packages 权限的 personal access token（classic）。
printf '%s' "$GHCR_TOKEN" | helm registry login ghcr.io \
  --username ScaletKlazz --password-stdin
helm push tmp/charts/pvctree-0.1.0.tgz oci://ghcr.io/scaletklazz/charts
```

`helm push` 的目标是父路径，Helm 自动追加 Chart 名称和版本。凭据放在 Git 和 Chart values 之外。发布检查验证产物与公开访问，CSI 挂载及存储行为仍需在集群中验收。
