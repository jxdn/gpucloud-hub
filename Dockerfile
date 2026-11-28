# Hub image (spec 09 T23, doc 11 §2.2 and §3): the hub binary plus restricted
# bash and kubectl for the web shell (spec 09 §10). The portal is not bundled:
# it ships as its own image behind the gateway (doc 11 §2.2).
#
# Every base image is pinned by tag and multi-arch index digest, and kubectl by
# version and per-architecture sha256 (gpucloud-platform ADR 0002).
#
# Build with `make image` (both architectures) or `make image-load` (this
# machine's architecture, loaded into the local Docker daemon).

# Go build and kubectl download run on the build machine's architecture and
# cross-compile/fetch for the target, so only the last stage is emulated.
FROM --platform=$BUILDPLATFORM golang:1.27.4-bookworm@sha256:4fa7c968ba93f1635670522dbb01a2c78150443e1385746924566079f36570ea AS build
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
ARG COMMIT=none
# Build from the published gpucloud-api version in go.mod, never a local
# workspace, and with exactly the image's Go (the go.mod toolchain).
ENV GOWORK=off GOTOOLCHAIN=local CGO_ENABLED=0
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN --mount=type=cache,target=/go/pkg/mod \
	--mount=type=cache,target=/root/.cache/go-build \
	GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath \
	-ldflags "-s -w -X github.com/jxdn/gpucloud-api/version.Version=${VERSION} -X github.com/jxdn/gpucloud-api/version.Commit=${COMMIT}" \
	-o /out/hub ./cmd/hub

FROM --platform=$BUILDPLATFORM golang:1.27.4-bookworm@sha256:4fa7c968ba93f1635670522dbb01a2c78150443e1385746924566079f36570ea AS kubectl
ARG TARGETARCH
# kubectl matches the client-go minor (v0.37) used by the agent.
ARG KUBECTL_VERSION=v1.37.2
ARG KUBECTL_SHA256_AMD64=c04487523e7aa7d1493f7808174c899db93d7a9cf57531420cd76b9bd415f8f4
ARG KUBECTL_SHA256_ARM64=fcc16f63186659d9722014b7e02d5fdd2d4e669cb8c0ab66365d7d3b8ba03509
RUN set -eu; \
	case "$TARGETARCH" in \
		amd64) sum="$KUBECTL_SHA256_AMD64" ;; \
		arm64) sum="$KUBECTL_SHA256_ARM64" ;; \
		*) echo "kubectl: no pinned sha256 for $TARGETARCH" >&2; exit 1 ;; \
	esac; \
	curl -fsSL --proto '=https' --tlsv1.2 -o /kubectl \
		"https://dl.k8s.io/release/${KUBECTL_VERSION}/bin/linux/${TARGETARCH}/kubectl"; \
	echo "${sum}  /kubectl" | sha256sum -c -; \
	chmod 0755 /kubectl

FROM debian:bookworm-20261104-slim@sha256:734a72b3d6142a71993b4bc580ca01d8ca687f77a2c422d96a961d3376b179bc
ARG VERSION=dev
ARG COMMIT=none
# bash is already in the base image (Essential). ca-certificates is pinned to
# the bookworm version; if Debian replaces it, bump the pin in ADR 0002.
RUN set -eu; \
	apt-get update; \
	apt-get install -y --no-install-recommends ca-certificates=20250419~deb12u2; \
	rm -rf /var/lib/apt/lists/*; \
	groupadd --gid 10001 hub; \
	useradd --uid 10001 --gid hub --home-dir /data --no-create-home \
		--shell /usr/sbin/nologin hub; \
	mkdir -p /data /opt/hub-shell/bin; \
	chown 10001:10001 /data
# HUB_SHELL_BIN_DIR holds only kubectl (spec 09 §10 step 4).
COPY --from=kubectl /kubectl /opt/hub-shell/bin/kubectl
COPY --from=build /out/hub /usr/local/bin/hub
LABEL org.opencontainers.image.title="gpucloud-hub" \
	org.opencontainers.image.description="NUS-IT GPU Cloud hub (control plane)" \
	org.opencontainers.image.source="https://github.com/jxdn/gpucloud-hub" \
	org.opencontainers.image.licenses="Apache-2.0" \
	org.opencontainers.image.version="${VERSION}" \
	org.opencontainers.image.revision="${COMMIT}"
# HUB_SHELL_BIN_DIR is the hub's default, set here so the image documents it.
# HUB_INTERNAL_URL (the web shell's kubeconfig) defaults to HUB_PUBLIC_URL and
# must be https; deployments set it when that URL isn't reachable from inside
# the container (the local dev stack: https://gateway:8443).
ENV HUB_LISTEN_ADDR=0.0.0.0:8080 \
	HUB_DATA_DIR=/data \
	HUB_SHELL_BIN_DIR=/opt/hub-shell/bin
USER 10001:10001
WORKDIR /data
VOLUME /data
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/hub"]
