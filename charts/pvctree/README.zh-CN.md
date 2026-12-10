# pvcTree Helm Chart

[English](README.md) · [使用示例](../../examples/README.zh-CN.md) · [项目首页](../../README.zh-CN.md)

Chart 编排单实例 Gateway、Node Agent DaemonSet、Web、Service、RBAC 和节点代理的 NetworkPolicy。Web 反向代理按实际 release 名称生成，Ingress 可选开启。

## 安装准备

- 使用 Helm 3 或 4，以及 Linux Kubernetes 集群。源码目录默认引用本地 `:dev` 镜像，OCI 发布包使用已推送的 GHCR 镜像 digest，见[发布与安装说明](../../docs/publishing.zh-CN.md)。
- 预先创建下面说明的认证 Secret。签名密钥和访问令牌不放入 Helm values。
- Node Agent 需要访问 kubelet 的 Pods 目录，并具备指定的文件访问 capabilities。kubelet 根目录不同时请修改 `nodeAgent.kubeletPodsPath`。健康检查不会读取 PVC。
- 准入策略需允许 release 命名空间中的节点代理使用 hostPath 和指定 capabilities，并允许被监听的 PVC 命名空间运行 root 文件访问代理。
- 同一组 PVC 只由一个协调器管理。`gateway.watchNamespaces` 限制发现范围，但不会收窄 ClusterRole；多个 release 需要使用互不重叠的监听命名空间。

## 从仓库根目录安装

先按[使用示例](../../examples/README.zh-CN.md)构建和加载镜像，在 `secrets/pvctree/` 中准备凭据文件。安装前创建命名空间和认证 Secret：

```bash
kubectl create namespace pvc-gateway --dry-run=client -o yaml | kubectl apply -f -
kubectl -n pvc-gateway create secret generic pvc-gateway \
  --from-file=agent-token-secret=secrets/pvctree/agent-token-secret \
  --from-file=cursor-secret=secrets/pvctree/cursor-secret \
  --from-file=users.json=secrets/pvctree/users.json

helm upgrade --install pvctree ./charts/pvctree \
  --namespace pvc-gateway --create-namespace \
  -f examples/helm/registry.values.yaml --wait --timeout 5m
kubectl -n pvc-gateway port-forward svc/pvctree-web 8080:80
```

使用仓库示例时，请替换镜像地址并创建 `registry-pull`。使用本地 kind 时，先加载镜像，再换成 [kind 配置](../../examples/helm/kind.values.yaml)。打开 `http://localhost:8080`，使用你在 `users.json` 中设置的令牌。

`existingSecret` 包含 `agent-token-secret`、`cursor-secret`、`users.json` 三个键；两份签名密钥均需至少 16 字节。创建 Secret 的命令用于首次安装。

## 配置项

完整默认值见 [values.yaml](values.yaml)，类型和保留配置项见 [values.schema.json](values.schema.json)。

| 配置 | 用途 |
| --- | --- |
| `fullnameOverride` | 可选资源名前缀，默认根据 release 名称生成。 |
| `existingSecret` | release 命名空间内已有的认证 Secret，默认 `pvc-gateway`。 |
| `images.gateway`、`images.agent`、`images.web` | `repository`、`tag`、`digest`、`pullPolicy`；设置 digest 时优先使用 digest。 |
| `imagePullSecrets` | release 命名空间中已有的 `dockerconfigjson` Secret 名称；协调器会为临时代理复制它们。 |
| `gateway.watchNamespaces` | 监听命名空间列表，`[]` 表示全部命名空间。 |
| `gateway.clusterID` | 目录索引使用的集群标识。 |
| `gateway.config` | 字符串形式的运行参数，例如传输并发与索引预算。 |
| `gateway.resources` | 网关资源；修改内存限制时同步调整索引预算和 `GOMEMLIMIT`。 |
| `nodeAgent.enabled` | 是否部署节点代理以复用工作负载挂载；关闭后仍可按需创建临时访问代理。 |
| `nodeAgent.port`、`nodeAgent.syncInterval` | 两端共用的代理端口和全量同步周期。 |
| `nodeAgent.kubeletPodsPath` | 宿主机目录，默认 `/var/lib/kubelet/pods`。 |
| `nodeAgent.config` | 节点代理的超时和废弃上传清理设置，不作用于临时代理。 |
| `networkPolicy.enabled` | 限制节点代理的入站连接，需要 CNI 支持。 |
| `web.enabled`、`web.replicas`、`web.service` | Web 工作负载和服务暴露；网关始终使用单副本和 `Recreate`。 |
| `ingress.enabled`、`ingress.host`、`ingress.className`、`ingress.tls` | Ingress 路由与已有 TLS Secret，需要开启 Web。 |
| `rbac.create` | 创建 RBAC；关闭时由管理员预先提供权限。 |
| `gateway.serviceAccount`、`nodeAgent.serviceAccount` | 设置 `create: false` 和 `name` 来使用已有账号。 |

每个工作负载还支持 `resources`、`nodeSelector`、`tolerations`、`affinity`、`podAnnotations`。服务连接与 Secret 引用不能通过 `config` 覆盖。

## 检查与打包

```bash
helm lint --strict charts/pvctree
helm template pvctree charts/pvctree -n pvc-gateway -f examples/helm/kind.values.yaml
go test -count=1 ./charts/tests
mkdir -p tmp/charts
helm package charts/pvctree --destination tmp/charts
```

Chart 测试覆盖渲染后的服务连接、共享密钥引用、端口、私有仓库、Ingress、组件开关和无效配置。需要 `PATH` 中有 `helm`，也可指定 `HELM_BIN`；CI 中有独立的 Helm 检查任务。这些检查不会在集群中安装工作负载。

## 升级与卸载

沿用 release、命名空间、values 和已有 Secret，再次执行 `helm upgrade --install`。从 Kustomize 迁移时使用不同的安装命名空间和 release，在交接同一组 PVC 前先停止旧协调器。

```bash
helm history pvctree -n pvc-gateway
helm rollback pvctree REVISION -n pvc-gateway --wait
helm uninstall pvctree -n pvc-gateway
```

将 `REVISION` 替换成 `helm history` 中的版本号。Chart 不管理 PVC、命名空间和认证 Secret；卸载或回滚不会撤销已经完成的文件写入。Gateway 重启会丢失内存索引、上传会话和后台任务进度。轮换凭据需要单独协调，包括仍使用派生密钥的临时代理。
