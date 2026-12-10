# Unit and Integration Test Report

[简体中文](unit-test-report.zh-CN.md) · [Benchmark report](benchmark-report.en.md) · [README](../README.md)

## Local Run: December 9, 2026

Environment: Windows 11 Pro (`amd64`), Go 1.27.0, Bun 1.3.14, Node.js 25.2.1, and Vitest 1.6.1. This run used the local source tree, not a published release or a GitHub Actions run.

| Suite | Passed | Failed | Skipped | Statement coverage |
| --- | ---: | ---: | ---: | ---: |
| Go top-level tests | 297 | 0 | 4 | 81.6% |
| Web tests (20 files) | 150 | 0 | 0 | Not measured |

The Go count excludes subtests. It includes unit tests and local integration tests that use temporary directories, fake Kubernetes clients, and loopback HTTP. The run includes the reduced-size transfer regression cases; the full-size cases are reported separately in the [benchmark report](benchmark-report.en.md).

## Go Results by Package

| Package | Passed | Skipped | Statement coverage | Examples of verified behavior |
| --- | ---: | ---: | ---: | --- |
| `cmd/agent` | 0 | 0 | 0.0% | Compiles; no package-local tests. Agent behavior is exercised by `internal/agent`. |
| `cmd/gateway` | 4 | 0 | 16.8% | [Configuration parsing, agent quota defaults, and index eviction on policy revocation](../cmd/gateway/config_test.go). |
| `internal/agent` | 68 | 4 | 77.2% | [Filesystem operations](../internal/agent/fs_test.go), [upload parts and commit](../internal/agent/upload_test.go), and [local transfers](../internal/agent/xfer_test.go). |
| `internal/auth` | 6 | 0 | 92.9% | [Token validation, rejection of short secrets, and separation of mount-report permissions](../internal/auth/token_test.go). |
| `internal/coordinator` | 101 | 0 | 92.7% | [On-demand routes and agent lifecycle](../internal/coordinator/coordinator_test.go), [RWO placement and route handoff](../internal/coordinator/rwo_test.go), and [unbound-volume behavior](../internal/coordinator/adopt_test.go). |
| `internal/gateway` | 79 | 0 | 86.2% | [HTTP authorization, pagination, and idempotency](../internal/gateway/api_test.go), [access policy](../internal/gateway/policy_test.go), and [background operations](../internal/gateway/jobs_test.go). |
| `internal/indexer` | 35 | 0 | 92.1% | [Paging, cursor rejection and expiry, budget limits, and eviction](../internal/indexer/indexer_test.go); [prefetch depth and limits](../internal/indexer/prefetch_test.go). |
| `internal/mountinfo` | 4 | 0 | 100.0% | [Parsing, escapes, malformed rows, and mount classification](../internal/mountinfo/mountinfo_test.go). |

The aggregate 81.6% is calculated from the Windows Go coverage profile. It measures executed statements, not branch coverage, and does not include Linux-only source files.

## Web Coverage

| Area | Examples of verified behavior |
| --- | --- |
| API and browse state | [Request handling](../web/src/api.test.js), [cursor expiry and stale responses](../web/src/pager.test.js), [connection state](../web/src/connect.test.js), and [refresh reconciliation](../web/src/refresh.test.js). |
| Uploads and transfers | [Chunk validation and retry](../web/src/upload.test.js), [folder planning](../web/src/folder.test.js), [folder upload and progress](../web/src/folderUpload.test.js), and [transfer destination rules](../web/src/transfer.test.js). |
| User actions | [Selection](../web/src/selection.test.js), [permission input validation](../web/src/perm.test.js), [operation retry](../web/src/ops.test.js), and [task progress summaries](../web/src/taskSummary.test.js). |
| Localization | [Status display checks in Chinese and English](../web/src/status.test.js). These unit tests do not exercise the browser's language menu or storage. |

## Gaps and Follow-Ups

- **Not run on Windows:** `TestSymlinks`, `TestTransferSkipsSpecialFilesAndKeepsSymlinks`, `TestTransferNeverLeavesTheVolume`, and `TestChmodDoesNotFollowSymlinks` skipped when creating symlinks failed. Linux-only `openat2`, `statx` and mount tests were not compiled in this run. Run the Linux suite on a host with the required kernel and mount permissions; not every runner can exercise the privileged cases.
- **Not a cluster acceptance test:** Real CSI attach/detach, cross-node handoff, and storage behavior under live RWO and RWX workloads were not exercised. A follow-up cluster test should cover those paths separately.
- **Not automated browser coverage:** Language selection, persistence, and layout were checked manually with mock data when preparing the UI; they are not counted in the 150 unit tests. A browser test covering first visit, switch, and reload would catch persistence regressions.
- The [CI workflow](../.github/workflows/ci.yml) is configured to run Go tests and web tests/build for pull requests and pushes to `main`. This report does not establish a remote CI result or branch-protection enforcement. Race detection and JavaScript line coverage were not part of this run.

## Helm Chart Checks: December 10, 2026

The [chart tests](../charts/tests/render_test.go) passed locally with Helm 3.22.2 and 4.3.3. They check the default and three example presets, custom release wiring, Secret references, image digests, optional components and invalid values. The [Helm CI matrix](../.github/workflows/ci.yml) runs these checks separately from the original application suites.

Strict Kubernetes 1.32 schema validation passed for 41 rendered resources across the three presets and the [sample workloads](../examples/kubernetes/volumes.yaml). The chart packaged successfully, and the API example passed `bash -n`. This verifies configuration and manifest structure; no test cluster installation, image pull or CSI mount was performed in this check.

## Reproduce Locally

```bash
mkdir -p tmp
go test -cover -coverprofile=tmp/pvctree-unit-cover.out -count=1 ./...
go tool cover -func=tmp/pvctree-unit-cover.out

cd web
bun install --frozen-lockfile
bun run test --reporter=json --outputFile=../tmp/pvctree-web-unit.json
```

In PowerShell, use `New-Item -ItemType Directory -Force tmp` instead of `mkdir -p tmp` and quote the full `'-coverprofile=tmp/pvctree-unit-cover.out'` and `'-func=tmp/pvctree-unit-cover.out'` arguments. Leave `PVCGW_BENCH` unset for the regular test suite. Both report artifacts go into the Git-ignored `tmp/` directory.
