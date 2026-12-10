# 安装与使用示例

[English](README.md) · [Chart 配置](../charts/pvctree/README.zh-CN.md) · [项目首页](../README.zh-CN.md)

下面使用 Bash，从仓库根目录执行。需要 Helm、kubectl、Docker、OpenSSL、jq；kind 方案还需要 kind。先用 `kubectl config current-context` 确认目标集群。示例使用 Linux 文件系统卷和集群默认 StorageClass。

使用 [GHCR 发布版](../docs/publishing.zh-CN.md#安装发布版)时，先完成第 2 步的凭据准备，再安装 OCI Chart，最后继续第 4 步；下面的镜像构建和加载步骤用于源码安装。

## 1. 准备镜像

已有名为 `pvctree` 的本地 kind 集群时：

```bash
docker build --target gateway -t pvc-gateway-gateway:dev .
docker build --target agent -t pvc-gateway-agent:dev .
docker build -t pvc-gateway-web:dev web/
kind load docker-image --name pvctree \
  pvc-gateway-gateway:dev pvc-gateway-agent:dev pvc-gateway-web:dev
```

没有集群时可先执行 `kind create cluster --name pvctree`。远程集群则将三个镜像构建、推送到自己的仓库，再编辑 [registry.values.yaml](helm/registry.values.yaml)。使用你的仓库凭据，在 `pvc-gateway` 命名空间创建 `registry-pull` Secret。Chart 会为各组件引用它，协调器也会为其他命名空间内的临时代理复制它。

## 2. 准备限定范围的认证信息

[用户模板](users.example.json)仅授权访问 `pvctree-example` 命名空间中的 `active-data` 和 `idle-data`。生成独立签名密钥，把空令牌填入 Git 忽略的 `secrets/` 目录：

```bash
umask 077
mkdir -p secrets/pvctree
# 仅用于首次安装；已有安装不要覆盖这些文件。
openssl rand -hex 32 > secrets/pvctree/agent-token-secret
openssl rand -hex 32 > secrets/pvctree/cursor-secret
ACCESS_TOKEN="$(openssl rand -hex 32)"
jq --arg token "$ACCESS_TOKEN" '.users[0].token = $token' \
  examples/users.example.json > secrets/pvctree/users.json

kubectl create namespace pvc-gateway --dry-run=client -o yaml | kubectl apply -f -
kubectl -n pvc-gateway create secret generic pvc-gateway \
  --from-file=agent-token-secret=secrets/pvctree/agent-token-secret \
  --from-file=cursor-secret=secrets/pvctree/cursor-secret \
  --from-file=users.json=secrets/pvctree/users.json
```

保留令牌以便登录。本机可用 `jq -r '.users[0].token' secrets/pvctree/users.json` 查看。实际密钥与令牌不应放入 values 或版本控制。

## 3. 使用 Helm 安装

```bash
helm upgrade --install pvctree charts/pvctree -n pvc-gateway --create-namespace \
  -f examples/helm/kind.values.yaml --wait --timeout 5m
kubectl -n pvc-gateway port-forward svc/pvctree-web 8080:80
```

打开 `http://localhost:8080` 并使用你的令牌。镜像仓库安装改用 `registry.values.yaml`。启用 Ingress 时，再叠加 `-f examples/helm/ingress.values.yaml`，先填写域名、已安装的 Ingress class 和已有 TLS Secret。入口控制器需要允许分片上传（最大 16 MiB）、流式转发和长时间下载。Gateway 保持单实例。

## 4. 体验正在使用与空闲的卷

```bash
kubectl apply -f examples/kubernetes/volumes.yaml
kubectl -n pvctree-example rollout status deployment/example-writer --timeout=3m
kubectl -n pvctree-example wait --for=condition=complete job/seed-idle --timeout=3m
kubectl -n pvctree-example delete job seed-idle --wait=true
```

| 场景 | 操作与预期行为 |
| --- | --- |
| 工作负载正在使用卷 | 打开 `active-data`，查看 `example-writer`，再浏览 `example/hello.txt`。已上报的 CSI 工作负载挂载由 Node Agent 复用。 |
| 已绑定但没有工作负载 | 删除 `seed-idle` 后打开 `idle-data`；实时扫描可按需创建临时 Agent，具体就绪时间受存储放置和挂载、卸载影响。 |
| 本地 hostPath 存储 | kubelet 挂载报告无法识别所有 hostPath 卷；协调器可能改用与工作负载同节点的临时 Agent。 |
| 上传与复制 | 在 `idle-data` 创建目录，上传一个小文件，再通过界面选择冲突策略，把 `active-data/example/hello.txt` 复制过去。 |
| 只读策略 | 执行下面的标签命令；目录浏览和下载仍可使用，写操作会被拒绝。 |

```bash
kubectl -n pvctree-example label pvc idle-data pvc-gateway.io/allow-write=false --overwrite
# 恢复演示卷的写权限：
kubectl -n pvctree-example label pvc idle-data pvc-gateway.io/allow-write=true --overwrite
```

初始化 Job 会为 `WaitForFirstConsumer` 类型的 `idle-data` 完成首次绑定。单纯打开未绑定的 PVC 不会触发绑定。Pod 或 PVC 一直 Pending 时，请检查事件，并在清单中选择可用的文件系统 StorageClass。

## 5. 通过 API 查询

[read-volume 脚本](api/read-volume.sh)先查找 PVC UID，再读取使用方信息与一页目录。默认 `index-only` 只读缓存元数据；`prefer-index` 可以扫描，并在策略允许时启动临时挂载。

```bash
export PVCGW_TOKEN="$(jq -r '.users[0].token' secrets/pvctree/users.json)"
bash examples/api/read-volume.sh
PVCGW_PVC_NAME=idle-data PVCGW_CONSISTENCY=prefer-index bash examples/api/read-volume.sh
```

还可设置 `PVCGW_URL`（默认 `http://127.0.0.1:8080`）、`PVCGW_PVC_NAMESPACE`、`PVCGW_PVC_NAME`、`PVCGW_CONSISTENCY`。返回 `IndexMiss` 或 `WaitingForMount` 不代表卷中没有文件。请求路径见[功能流程图](../docs/flows.zh-CN.md)。

## 清理

```bash
kubectl -n pvctree-example delete deployment example-writer
helm uninstall pvctree -n pvc-gateway
```

这些命令保留示例 PVC、命名空间和认证 Secret。确定要丢弃全部示例卷数据后，可删除 `pvctree-example` 命名空间；底层 PV 是否保留取决于 StorageClass 的回收策略。
