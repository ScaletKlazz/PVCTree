# syntax=docker/dockerfile:1
# Builds both Go images from one source tree:
#   docker build --target gateway -t <registry>/pvc-gateway:gateway-<ver> .
#   docker build --target agent   -t <registry>/pvc-gateway:agent-<ver> .
# Set GO_IMAGE to use your own registry mirror.
# The runtime images are FROM scratch (the binaries are static, CGO_ENABLED=0), so no base image has to be pulled for them.
ARG GO_IMAGE=golang:1.27-alpine

FROM --platform=$BUILDPLATFORM ${GO_IMAGE} AS build
WORKDIR /src
ARG TARGETOS
ARG TARGETARCH
ARG GOPROXY=https://proxy.golang.org,direct
ENV CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH GOPROXY=$GOPROXY
COPY go.* ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    go build -trimpath -ldflags="-s -w" -o /out/gateway ./cmd/gateway && \
    go build -trimpath -ldflags="-s -w" -o /out/agent ./cmd/agent

# What a scratch image does without: there is no shell and nothing runs one (probes are httpGet, the only child process is the
# agent re-executing its own binary); no CA bundle (nothing dials TLS except the Kubernetes API, and in-cluster config uses the
# service account's ca.crt); no /etc/passwd (a numeric USER needs none); no /tmp (nothing writes temp files, both pods can run with
# readOnlyRootFilesystem); no zoneinfo (timestamps are UTC). /etc/resolv.conf and /etc/hosts are injected by the kubelet, and
# Go's resolver works without /etc/nsswitch.conf.
FROM scratch AS gateway
COPY --from=build /out/gateway /gateway
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/gateway"]

# The agent runs as root (it must read files owned by any UID on the PVC) with all capabilities dropped except the few granted in
# deploy/base/manifest.yaml. It re-execs itself (os.Executable) as the hang-isolated worker process, so the image needs only this binary.
FROM scratch AS agent
COPY --from=build /out/agent /agent
EXPOSE 8090
ENTRYPOINT ["/agent"]
