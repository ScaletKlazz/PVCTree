# pvcTree Helm chart

[简体中文](README.zh-CN.md) · [Examples](../../examples/README.md) · [Project](../../README.md)

The chart installs one Gateway Deployment, a Node Agent DaemonSet, the Web Deployment, Services, RBAC and a node-agent NetworkPolicy. It generates the Web proxy configuration using the actual release name. Ingress is optional.

## Before installation

- Use Helm 3 or 4 and a Linux Kubernetes cluster. The source checkout defaults to local `:dev` images. The OCI release package uses published GHCR image digests; see [publishing and installation](../../docs/publishing.md).
- Create the existing authentication Secret described below. The chart never generates or stores signing keys or user tokens in Helm values.
- The Node Agent needs the kubelet Pods directory and file-access capabilities. Adjust `nodeAgent.kubeletPodsPath` if the kubelet root differs. Its health probes do not access a PVC.
- Admission policy must allow the Node Agent's hostPath and capabilities in the release namespace, and root file-access agents in watched PVC namespaces.
- Install one coordinator for any given set of PVCs. `gateway.watchNamespaces` limits discovery; it does not narrow the ClusterRole. Separate releases must watch disjoint namespaces.

## Install from the repository root

Follow the [examples](../../examples/README.md) to build/load images and prepare files in `secrets/pvctree/`. Create the namespace and authentication Secret before installation:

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

Replace the registry names and create `registry-pull` for that preset, or use the [kind preset](../../examples/helm/kind.values.yaml) after loading local images. Open `http://localhost:8080` with a token from your `users.json`. `existingSecret` must contain `agent-token-secret`, `cursor-secret` and `users.json`; the signing keys must each contain at least 16 bytes. The Secret command is for the first installation.

## Configuration

See [values.yaml](values.yaml) for all defaults and [values.schema.json](values.schema.json) for accepted types and reserved settings.

| Value | Purpose |
| --- | --- |
| `fullnameOverride` | Optional resource prefix; otherwise derived from the release name. |
| `existingSecret` | Existing authentication Secret in the release namespace; defaults to `pvc-gateway`. |
| `images.gateway`, `images.agent`, `images.web` | `repository`, `tag`, `digest` and `pullPolicy`. A digest takes precedence over a tag. |
| `imagePullSecrets` | Names of existing `dockerconfigjson` Secrets in the release namespace. The coordinator copies them for temporary agents. |
| `gateway.watchNamespaces` | Namespace list; `[]` watches all namespaces. |
| `gateway.clusterID` | Cluster identity used by the directory index. |
| `gateway.config` | String-valued runtime tuning such as transfer limits and index budgets. |
| `gateway.resources` | Gateway CPU/memory; adjust index budgets and `GOMEMLIMIT` together with memory limits. |
| `nodeAgent.enabled` | Whether to reuse workload mounts through node agents. Temporary access agents are still available when disabled. |
| `nodeAgent.port`, `nodeAgent.syncInterval` | Shared route port and full-sync interval; wired into both sides. |
| `nodeAgent.kubeletPodsPath` | Host path; default `/var/lib/kubelet/pods`. |
| `nodeAgent.config` | Node supervisor timeouts and abandoned-upload cleanup. These settings do not configure temporary agents. |
| `networkPolicy.enabled` | Node-agent ingress restriction; requires CNI enforcement. |
| `web.enabled`, `web.replicas`, `web.service` | UI workload and service exposure; gateway remains one replica with `Recreate`. |
| `ingress.enabled`, `ingress.host`, `ingress.className`, `ingress.tls` | Ingress controller routing and existing TLS Secrets. Requires the Web component. |
| `rbac.create` | Create RBAC, or use permissions provisioned by an administrator. |
| `gateway.serviceAccount`, `nodeAgent.serviceAccount` | Set `create: false` and `name` to use an existing account. |

Each workload also accepts `resources`, `nodeSelector`, `tolerations`, `affinity` and `podAnnotations`. Runtime wiring and Secret references cannot be replaced through `config`.

## Verify and package

```bash
helm lint --strict charts/pvctree
helm template pvctree charts/pvctree -n pvc-gateway -f examples/helm/kind.values.yaml
go test -count=1 ./charts/tests
mkdir -p tmp/charts
helm package charts/pvctree --destination tmp/charts
```

The chart tests check rendered routing, shared secrets and ports, private registries, Ingress, optional components and rejected values. They need `helm` on `PATH` (or `HELM_BIN`) and run in the Helm CI job. They do not install workloads in a cluster.

## Upgrade and remove

Repeat `helm upgrade --install` with the same release, namespace, values and existing Secret. Use a distinct namespace/release from a Kustomize installation and stop its coordinator before migrating the same PVCs.

```bash
helm history pvctree -n pvc-gateway
helm rollback pvctree REVISION -n pvc-gateway --wait
helm uninstall pvctree -n pvc-gateway
```

Replace `REVISION` with a number from `helm history`. The chart does not own PVCs, the namespace or the authentication Secret. Completed file writes remain after an uninstall or rollback. In-memory index, upload sessions and job progress are lost on a Gateway restart. Manage credential rotation separately, including existing temporary agents that use derived keys.
