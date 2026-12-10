<h1 align="center">
  <img src="docs/brand/pvctree-mark.png" width="76" height="76" align="middle" alt="">
  pvcTree
</h1>

<p align="center">
  <strong>A web file manager for Kubernetes persistent volumes</strong><br>
  See which workloads mount a PersistentVolumeClaim (PVC), browse its directories, and transfer files.
</p>

<p align="center">
  <a href="https://github.com/ScaletKlazz/PVCTree/actions/workflows/ci.yml?query=branch%3Amain"><img alt="CI status on main" src="https://github.com/ScaletKlazz/PVCTree/actions/workflows/ci.yml/badge.svg?branch=main"></a>
  <a href="go.mod"><img alt="Go version from go.mod" src="https://img.shields.io/github/go-mod/go-version/ScaletKlazz/PVCTree?label=Go&amp;logo=go&amp;logoColor=white&amp;color=007D9C"></a>
  <a href="LICENSE"><img alt="Apache License 2.0" src="https://img.shields.io/badge/License-Apache_2.0-2763AA"></a>
  <a href="docs/benchmark-report.en.md"><img alt="Read the benchmark report" src="https://img.shields.io/badge/Benchmarks-Report-217A57"></a>
</p>

<p align="center">
  <strong>English</strong> · <a href="README.zh-CN.md">简体中文</a><br>
  <a href="#try-the-ui">Quick start</a> · <a href="#architecture">Architecture</a> ·
  <a href="docs/flows.md">Workflows</a> · <a href="#deploy-to-kubernetes">Deployment</a> ·
  <a href="examples/README.md">Examples</a>
</p>

## Screenshots

The bundled demo shows the volume list, directory tree and workload mounts without connecting to a cluster.

![PVC browser showing volumes, a directory tree, and workload mounts](docs/images/pvc-browser.jpg)

<details>
<summary>See a directory with 100,000 demo entries</summary>

![Large directory with 200 entries loaded on the first page](docs/images/large-directory.en.jpg)

</details>

## Try the UI

Install Bun, then run:

```bash
cd web
bun install --frozen-lockfile
bun run dev
```

Open `http://localhost:5174` and sign in with the demo token `demo`. Select `datasets-imagenet` and open `train/images` to see the large directory. Mock changes do not reach a Kubernetes cluster.

## Features

- **Browse and search.** Page through an in-memory directory index. Previously indexed directories may still be browsable when a volume is offline.
- **Transfer files.** Upload files and folders, download files, and copy or move entries between accessible volumes. The task panel shows upload and job progress.
- **Inspect mounts.** See which Pods use the volume. The gateway reuses a workload mount or creates a temporary access Pod when grants and PVC policy allow it.
- **Choose a language.** The UI, including sign-in, follows the first supported browser language and falls back to English. Switch between English and Simplified Chinese at any time; the browser remembers the choice. File names and paths stay unchanged.

## Run Locally Without Kubernetes

This runs the actual Go services. Use Go 1.27 (see [`go.mod`](go.mod)) and Bun. Run the following in three terminals from the repository root; the examples use Bash.

```bash
# Terminal 1: Agent
export PVCGW_LISTEN=127.0.0.1:8090
export PVCGW_LOCAL_CONFIG=deploy/local/local.json
export PVCGW_AGENT_TOKEN_SECRET=local-agent-secret-0123456789
go run ./cmd/agent --mode=local

# Terminal 2: Gateway
export PVCGW_LISTEN=127.0.0.1:8080
export PVCGW_MODE=local
export PVCGW_LOCAL_CONFIG=deploy/local/local.json
export PVCGW_USERS_FILE=deploy/local/users.example.json
export PVCGW_AGENT_TOKEN_SECRET=local-agent-secret-0123456789
export PVCGW_CURSOR_SECRET=local-cursor-secret-0123456789
go run ./cmd/gateway

# Terminal 3: Web UI, using the real gateway
cd web
bun install --frozen-lockfile
VITE_MOCK=0 VITE_GATEWAY=http://127.0.0.1:8080 bun run dev
```

Sign in with `demo`. The Agent creates `tmp/vol-a` and `tmp/vol-b` from the [local configuration](deploy/local/local.json). Both Go services must use the same Agent token secret and local config. The sample token, grants, and secrets are for local development only.

## Architecture

[View the architecture diagram](docs/diagrams/en/architecture.png) · [Mermaid source](docs/diagrams/en/architecture.mmd)

- The [gateway](cmd/gateway) checks token grants and the `pvc-gateway.io/allow-read`, `allow-write`, and `allow-mount` labels. The [coordinator](internal/coordinator) selects a route and manages temporary access Pods when needed. A PVC waiting for its first consumer is not bound just by browsing.
- The [Agent](cmd/agent) performs filesystem I/O on the node or in a per-PVC Pod. Local mode uses the same API and a statically configured Agent instead of Kubernetes.
- The [index](internal/indexer) caches directory entries, not file contents, and is rebuilt after a gateway restart. Opening a directory can prefetch subdirectories up to depth 3 from the volume root; a negative `PVCGW_INDEX_PREFETCH_DEPTH` disables prefetching. `index-only` requests do not start a mount.
- Transfer defaults: 1 MiB chunks (`PVCGW_CHUNK_SIZE`), 64 active transfers globally (`PVCGW_MAX_TRANSFERS`), and 32 per PVC (`PVCGW_MAX_TRANSFERS_PER_PVC`).

## Workflows and Data Flow

- [File contents and directory metadata](docs/flows.md#data-flow)
- [Open a PVC and inspect its consumers](docs/flows.md#access)
- [Browse, search and refresh a directory](docs/flows.md#browse)
- [Select a mount and hand off a temporary Agent](docs/flows.md#mount)
- [Upload and resume a file](docs/flows.md#upload)
- [Download across a route change](docs/flows.md#download)
- [Copy, move and change permissions](docs/flows.md#jobs)

## Deploy to Kubernetes

### Helm (GHCR)

The [pvcTree chart](charts/pvctree/README.md) packages the Gateway, Node Agent and Web with configurable images, an existing authentication Secret and optional Ingress. Follow the [installation and usage examples](examples/README.md) to build/load images, create scoped credentials and try active and idle PVCs.

```bash
helm upgrade --install pvctree oci://ghcr.io/scaletklazz/charts/pvctree \
  --version 0.1.0 -n pvc-gateway --create-namespace --wait --timeout 5m
```

Prepare the authentication Secret first. The published chart pins its three matching GHCR images by digest. For source builds, install `./charts/pvctree` with one of the local or registry presets. [Publishing and package visibility](docs/publishing.md) · [kind](examples/helm/kind.values.yaml) · [Private registry](examples/helm/registry.values.yaml) · [Ingress](examples/helm/ingress.values.yaml) · [PVC workloads](examples/kubernetes/volumes.yaml) · [API example](examples/api/read-volume.sh)

### Kustomize

```bash
REGISTRY=registry.example.com/your-team
TAG=dev
docker build --target gateway -t "$REGISTRY/pvc-gateway-gateway:$TAG" .
docker build --target agent -t "$REGISTRY/pvc-gateway-agent:$TAG" .
docker build -t "$REGISTRY/pvc-gateway-web:$TAG" web/
```

Publish the images to a registry your cluster can pull from. In [`deploy/base/manifest.yaml`](deploy/base/manifest.yaml), set the three image references and `PVCGW_AGENT_IMAGE`, and review `PVCGW_WATCH_NAMESPACES` and the Node Agent's host mount and privileges.

Provision a Secret named `pvc-gateway` in the `pvc-gateway` namespace before starting the workloads. The base does not contain credentials. Prepare two distinct random signing secrets (at least 16 bytes each) and a `users.json` based on the [user template](deploy/base/users.example.json). Fill in the empty token with a unique token and restrict the grants to the required PVCs. Keep the actual files in an ignored `secrets/` directory or outside the clone. Do not use the local demo token in a cluster.

```bash
kubectl create namespace pvc-gateway --dry-run=client -o yaml | kubectl apply -f -
kubectl -n pvc-gateway create secret generic pvc-gateway \
  --from-file=agent-token-secret=secrets/agent-token-secret \
  --from-file=cursor-secret=secrets/cursor-secret \
  --from-file=users.json=secrets/users.json

kubectl apply -k deploy/base
kubectl -n pvc-gateway port-forward svc/pvc-gateway-web 8080:80
```

The Secret command is for a first install; manage an existing Secret through your deployment process. Test the mount paths and access modes in a test cluster first. Open `http://localhost:8080` and use a token from your own configuration.

## Benchmarks

Local measurements from December 9, 2026, on Windows 11, Intel Core i5-13500H, and Go 1.27.0. The index benchmark generates one directory containing one million entries; build time excludes filesystem I/O.

| Index metric | Result |
| --- | ---: |
| Build index for 1,000,000 entries | 349–745 ms across three runs |
| Index heap | ~71 MiB (74.8 B per entry) |
| Cursor pagination, 200 entries per page | P50 7.31–11.66 µs; P99 12.57–22.93 µs |

Pagination percentiles were computed from averages of batches of 1,024 calls, not individual calls. The transfer benchmark uses synthetic data over loopback HTTP without TLS or disk I/O and measures gateway memory only. These figures are not real-cluster throughput estimates.

| Transfer with 1 MiB chunks | Throughput | Cumulative allocation | Peak heap increase |
| --- | ---: | ---: | ---: |
| Upload 1 GiB | 134 MiB/s | 42.08 MiB | 2.34 MiB |
| Download 1 GiB | 121 MiB/s | 7.21 MiB | 1.25 MiB |
| Download 64 × 100 MiB concurrently | Not reported | 46.84 MiB | 9.60 MiB |

Reproduce the benchmarks from the repository root:

```bash
go test -run '^$' -bench Build1M -benchtime 3x -count 3 ./internal/indexer/
go test -run '^$' -bench Page1M -benchtime 51200x -count 3 ./internal/indexer/
PVCGW_BENCH=1 go test -count=1 -run 'TestB_TR' -v -timeout 20m ./internal/gateway/
```

See the [benchmark report](docs/benchmark-report.en.md) for individual runs, the historical 4 MiB comparison, and the Go and web microbenchmarks.

## Testing

The [test report](docs/unit-test-report.md) records 297 Go tests passed with 4 skipped and 150 web tests passed, with Go statement coverage of 81.6%. These are local results, not cluster or remote CI results.

```bash
go test ./...
(cd web && bun install --frozen-lockfile && bun run test && bun run build)
```

## Contributing

Read the [contributing guide](CONTRIBUTING.md) and [code of conduct](CODE_OF_CONDUCT.md). For security issues, follow the [security policy](SECURITY.md) instead of opening a public issue.

[Contributors](CONTRIBUTORS.md) · [Project logo](docs/brand/README.md)

## License

Licensed under the [Apache License 2.0](LICENSE).
