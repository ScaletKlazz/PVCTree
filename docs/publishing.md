# Publish images and the Helm chart to GHCR

[简体中文](publishing.zh-CN.md) · [Chart](../charts/pvctree/README.md) · [Examples](../examples/README.md)

The [publish workflow](../.github/workflows/publish.yml) runs when a `v` version tag is pushed. It uses the repository's `GITHUB_TOKEN` with `packages: write`; no personal token is needed in Actions.

| Artifact | Version 0.1.0 address |
| --- | --- |
| Gateway image | `ghcr.io/scaletklazz/pvctree-gateway:v0.1.0` |
| Agent image | `ghcr.io/scaletklazz/pvctree-agent:v0.1.0` |
| Web image | `ghcr.io/scaletklazz/pvctree-web:v0.1.0` |
| Helm chart | `oci://ghcr.io/scaletklazz/charts/pvctree`, version `0.1.0` |

## Release a version

1. Update `version` in [Chart.yaml](../charts/pvctree/Chart.yaml). Use a new SemVer for every release, such as `0.1.1` or `0.2.0-rc.1`.
2. Commit and push the source changes. The tag must point to the version you intend to publish.
3. Push a matching tag. For the initial chart version:

```bash
git tag v0.1.0
git push origin v0.1.0
```

The tag and chart versions must agree. The workflow first runs application tests, web build/tests and Helm 3/4 validation. It then builds and pushes `linux/amd64` and `linux/arm64` images for all three components.

After all image pushes succeed, [release-chart](../tools/release-chart/main.go) copies the source chart, fills the three GHCR repositories and exact image digests, and sets `appVersion`. Helm publishes this copy and pulls it back for verification. The source chart keeps its local `:dev` defaults. Packaged `.tgz` files are also available as workflow artifacts.

## First-publication visibility

GitHub creates new GHCR packages as private, even when their source repository is public. For an open-source installation, open each of the four packages under your GitHub account's **Packages**, then select **Package settings → Change visibility → Public**. OCI source metadata links the packages to this repository.

The final **Verify anonymous pulls** job uses a fresh runner without registry login to check all three image manifests and pull/render the chart. On a first release, complete the package visibility change and rerun that failed job. Later versions use the package's existing visibility.

If an organization restricts package creation or publishing, allow the repository's Actions to write its packages. Packages created earlier outside Actions may also need the repository added under **Manage Actions access**.

## Install a published release

Prepare the namespace and authentication Secret using [example step 2](../examples/README.md#2-prepare-scoped-authentication), then install:

```bash
helm upgrade --install pvctree oci://ghcr.io/scaletklazz/charts/pvctree \
  --version 0.1.0 --namespace pvc-gateway --create-namespace \
  --set 'gateway.watchNamespaces[0]=pvctree-example' --wait --timeout 5m
kubectl -n pvc-gateway port-forward svc/pvctree-web 8080:80
```

The release chart already references the published images by digest. Public packages need no registry credentials. Continue with the [PVC and UI examples](../examples/README.md#4-explore-an-active-and-an-idle-volume).

For private packages, authenticate Helm with a GitHub personal access token (classic) that can read packages. Create a `dockerconfigjson` Secret for Kubernetes in the release namespace and pass its name through `imagePullSecrets`. The coordinator copies it for temporary Agents in PVC namespaces.

## Publishing manually

Use the same sequence as the workflow: push the three images first, collect each pushed manifest digest, run `release-chart`, then package and push the prepared chart. For digest files named `gateway.digest`, `agent.digest` and `web.digest` under `tmp/digests/`:

```bash
go run ./tools/release-chart -repository ScaletKlazz/PVCTree -version 0.1.0
helm lint --strict tmp/release-chart
mkdir -p tmp/charts
helm package tmp/release-chart --destination tmp/charts
# GHCR_TOKEN is a personal access token (classic) with write:packages.
printf '%s' "$GHCR_TOKEN" | helm registry login ghcr.io \
  --username ScaletKlazz --password-stdin
helm push tmp/charts/pvctree-0.1.0.tgz oci://ghcr.io/scaletklazz/charts
```

`helm push` takes the parent registry path; Helm adds the chart name and version. Keep credentials outside Git and chart values. Publishing checks validate artifacts and public access; CSI mounting and storage behavior still require cluster acceptance testing.
