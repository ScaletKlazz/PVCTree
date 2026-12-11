# Unit and Integration Test Report

[简体中文](unit-test-report.zh-CN.md) · [Benchmark report](benchmark-report.en.md) · [README](../README.md)

## Reliability Regressions: December 11, 2026

The final `go test -p 1 -count=1 ./...` run passes 328 top-level tests, including Helm 4.3.3 chart checks and the release tool; four Windows symlink cases are skipped. `go vet ./...` and the full Agent, Gateway and coordinator test packages under `go test -race -p 1 -count=1` also pass. The web suite passes 152 tests across 21 files; its production build succeeds with a bundle-size advisory. These checks use Windows, temporary files, fake Kubernetes clients and loopback HTTP, not a deployed cluster.

| Area | Regression evidence |
| --- | --- |
| Delete context | [Actual Vue handlers](../web/src/deleteContext.test.js) keep queued deletes and retries on the original PVC even when selection changes during confirmation or execution. |
| Concurrent uploads | [Gateway tests](../internal/gateway/upload_concurrency_test.go) cover overlapping retries, parallel independent parts, commit exclusion, active-session sweeping and digest retention after ambiguous failures; [Agent tests](../internal/agent/safety_test.go) verify a late bad retry cannot alter a committed file. |
| Fencing and restart | [Every transfer endpoint](../internal/agent/safety_test.go) rejects stale tokens; [coordinator tests](../internal/coordinator/generation_test.go) recover both surviving Node Agents and temporary Agents, probe both endpoints, and fail closed when recovery fails. |
| Release cancellation | [Concurrent HTTP tests](../internal/agent/safety_test.go) cancel all four requests for each of scan, copy, move, pull and chmod. Cross-volume copy/move also register the source volume. |
| Revoked authorization | [Job tests](../internal/gateway/job_access_test.go) reject subsequent files after policy/grant changes or PV rebinding, cancel silent copy/chmod/pull operations, preserve a move's source on revocation, and prevent remote cancellation from being reported as success. The default silent-operation check interval is one second after updated policy is visible to the gateway. |
| Cross-Agent lifetime | [Lease tests](../internal/agent/read_lease_test.go) cover file/UID/endpoint restrictions, renewal, expiry, fencing and active-read cancellation. [Gateway tests](../internal/gateway/read_lease_test.go) advance a controlled clock to 75 seconds during a multi-range pull and cancel on renewal failure. This is an expiry regression, not a measured large-file throughput run. |
| Verification and status | [Checksum tests](../internal/agent/safety_test.go) propagate target read errors. [Status tests and benchmark](../internal/gateway/upload_concurrency_test.go) check sorted snapshots and independent session locking. |

The existing cross-Agent file move + `skip` behavior is intentionally preserved and tested: keep the existing destination and delete the source. Permission revocation cancels remaining work; it does not roll back already completed changes.

Reproduce the concurrency check with `go test -race -p 1 ./internal/agent ./internal/gateway ./internal/coordinator`; the [CI workflow](../.github/workflows/ci.yml) now includes this gate. The Vue tests execute the production SFC handlers with mocked dialogs/network calls, not a browser render.

**Upgrade boundary:** generation discovery and renewable file-read leases are new internal Agent APIs. Gateway, Node Agent and already-running per-PVC Agent versions must be updated together. Older Agents fail closed. No real CSI, Linux-only mount/security path or deployed mixed-version upgrade was exercised in this local run. The December 9 coverage numbers below are historical, not a coverage measurement of these changes.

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
