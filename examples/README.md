# Installation and usage examples

[简体中文](README.zh-CN.md) · [Chart reference](../charts/pvctree/README.md) · [Project](../README.md)

Commands below are Bash, run from the repository root. You need Helm, kubectl, Docker, OpenSSL and jq; the kind option also needs kind. Confirm your intended cluster with `kubectl config current-context`. The manifests use Linux filesystem PVCs and the cluster's default StorageClass.

For a [published GHCR release](../docs/publishing.md#install-a-published-release), prepare the credentials in step 2, install the OCI chart, then continue with step 4. The build/load steps below are for source installations.

## 1. Make images available

For an existing local kind cluster named `pvctree`:

```bash
docker build --target gateway -t pvc-gateway-gateway:dev .
docker build --target agent -t pvc-gateway-agent:dev .
docker build -t pvc-gateway-web:dev web/
kind load docker-image --name pvctree \
  pvc-gateway-gateway:dev pvc-gateway-agent:dev pvc-gateway-web:dev
```

Create one first with `kind create cluster --name pvctree` if needed. For a remote cluster, build/push the three images under your registry names and edit [registry.values.yaml](helm/registry.values.yaml). Create its `registry-pull` Secret in `pvc-gateway` using your registry credentials; the chart references it for all images and the coordinator copies it to temporary agents' namespaces.

## 2. Prepare scoped authentication

The [user template](users.example.json) grants writes only to `active-data` and `idle-data` in `pvctree-example`. Generate independent signing keys and populate its empty token in the ignored `secrets/` directory:

```bash
umask 077
mkdir -p secrets/pvctree
# First installation only: do not overwrite the files of an existing installation.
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

Keep the token for sign-in. It can be read locally with `jq -r '.users[0].token' secrets/pvctree/users.json`. Actual keys and tokens belong outside values and version control.

## 3. Install with Helm

```bash
helm upgrade --install pvctree charts/pvctree -n pvc-gateway --create-namespace \
  -f examples/helm/kind.values.yaml --wait --timeout 5m
kubectl -n pvc-gateway port-forward svc/pvctree-web 8080:80
```

Open `http://localhost:8080` and use your token. Replace `kind.values.yaml` with `registry.values.yaml` for a registry installation. To add Ingress, also pass `-f examples/helm/ingress.values.yaml`: set its host, an installed Ingress class and an existing TLS Secret first. Configure your controller to allow upload parts (up to 16 MiB), stream requests and allow long downloads. The gateway stays one replica.

## 4. Explore an active and an idle volume

```bash
kubectl apply -f examples/kubernetes/volumes.yaml
kubectl -n pvctree-example rollout status deployment/example-writer --timeout=3m
kubectl -n pvctree-example wait --for=condition=complete job/seed-idle --timeout=3m
kubectl -n pvctree-example delete job seed-idle --wait=true
```

| Scenario | Steps and expected behavior |
| --- | --- |
| Workload is using the volume | Open `active-data`, inspect `example-writer`, then browse `example/hello.txt`. A reported CSI workload mount is reused by the Node Agent. |
| Bound volume without a workload | After deleting `seed-idle`, open `idle-data`. A live scan can create a temporary Agent, subject to storage placement and attach/detach readiness. |
| Local hostPath storage | A kubelet mount report cannot identify every hostPath volume. The coordinator may use a temporary Agent placed next to the workload instead. |
| Copy and upload | Create a folder in `idle-data`, upload a small file, then copy `active-data/example/hello.txt` there using the UI's conflict policy. |
| Read-only policy | Run the label command below. Browsing and downloading remain available; writes are refused. |

```bash
kubectl -n pvctree-example label pvc idle-data pvc-gateway.io/allow-write=false --overwrite
# Restore writes for the demo:
kubectl -n pvctree-example label pvc idle-data pvc-gateway.io/allow-write=true --overwrite
```

The seeding Job binds `idle-data` even with `WaitForFirstConsumer`. Merely opening an unbound PVC does not bind it. If Pods or PVCs remain Pending, inspect their events and select an available filesystem StorageClass in the manifest.

## 5. Query the API

The [read-volume script](api/read-volume.sh) resolves the PVC UID, lists its consumers and reads a directory page. Its default `index-only` mode uses cached metadata. `prefer-index` can scan and start a temporary mount when allowed.

```bash
export PVCGW_TOKEN="$(jq -r '.users[0].token' secrets/pvctree/users.json)"
bash examples/api/read-volume.sh
PVCGW_PVC_NAME=idle-data PVCGW_CONSISTENCY=prefer-index bash examples/api/read-volume.sh
```

Optional variables are `PVCGW_URL` (default `http://127.0.0.1:8080`), `PVCGW_PVC_NAMESPACE`, `PVCGW_PVC_NAME` and `PVCGW_CONSISTENCY`. An `IndexMiss` or `WaitingForMount` response is not an empty filesystem. See [workflow diagrams](../docs/flows.md) for the request paths.

## Cleanup

```bash
kubectl -n pvctree-example delete deployment example-writer
helm uninstall pvctree -n pvc-gateway
```

These commands retain the example PVCs, namespace and authentication Secret. To discard all example volume data deliberately, delete the `pvctree-example` namespace; the actual PV retention behavior depends on the StorageClass reclaim policy.
