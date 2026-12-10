# pvcTree

[简体中文](README.zh-CN.md)

pvcTree is a web file manager for Kubernetes PersistentVolumeClaims (PVCs). It shows which workloads use a volume and lets you work with files through an existing mount or a temporary access Pod, when policy permits.

- Browse and search directory trees using an in-memory index and cursor pagination. Cached listings may be available when the volume is offline.
- Upload files and folders, download files, and move or copy entries between accessible volumes. The task panel tracks uploads and background operations.
- Inspect workload mounts and volume access status. Access depends on token grants, PVC policy labels, and the underlying mount.
- Use English or Simplified Chinese, including on the sign-in screen. The language menu switches immediately and remembers your choice in this browser. **Follow browser** uses the first supported browser preference, falling back to English. File names and paths stay unchanged.

## Screenshots

**PVC browser and workload mounts**

![PVC browser showing volumes, a directory tree, and workload mounts](docs/images/pvc-browser.jpg)

**A directory with 100,000 demo entries**

![Large directory with 200 entries loaded on the first page](docs/images/large-directory.en.jpg)

Both screenshots use the bundled mock API; no cluster is needed to try the same views.

## Try the UI

Install Bun, then run:

```bash
cd web
bun install --frozen-lockfile
bun run dev
```

Open `http://localhost:5174` and sign in with the demo token `demo`. Select `datasets-imagenet` and open `train/images` to see the large directory. Mock changes do not reach a Kubernetes cluster.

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

```mermaid
flowchart LR
    Web["Web UI"] --> API["Gateway API and token grants"]
    API --> Index["In-memory directory index"]
    API --> Router["Volume coordinator"]
    Router --> K8s["Kubernetes API"]
    Router -->|"Signed requests to existing mounts"| Node["Node Agent DaemonSet"]
    Router -->|"Signed requests to on-demand mounts"| Volume["Per-PVC Agent Pod"]
    Node -.->|"Mount discovery"| Router
    Node --> FS["PVC filesystem"]
    Volume --> FS
```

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

See [Contributors](CONTRIBUTORS.md) for project credits.

## License

Licensed under the [Apache License 2.0](LICENSE).
