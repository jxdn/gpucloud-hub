VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
VERSION_PKG := github.com/jxdn/gpucloud-api/version
LDFLAGS := -s -w -X $(VERSION_PKG).Version=$(VERSION) -X $(VERSION_PKG).Commit=$(COMMIT)

.PHONY: lint test build clean

lint:
	golangci-lint run ./...

test:
	go test -race ./...

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o bin/ ./cmd/...

clean:
	rm -rf bin

# Images (T23). `make images` builds for linux/amd64 and linux/arm64 with docker
# buildx on a docker-container builder (BUILDER, created on first use with the
# pinned BUILDKIT_IMAGE). The result stays in the builder's cache unless
# IMAGE_OUTPUT says otherwise (pushing is a release step, not done here).
# `make image-load` builds for this machine's architecture only and loads the
# image into the local Docker daemon, ready for `kind load docker-image` (T24).
IMAGE_TAG      ?= dev
PLATFORMS      ?= linux/amd64,linux/arm64
IMAGE_OUTPUT   ?= type=cacheonly
BUILDER        ?= gpucloud-multiarch
BUILDKIT_IMAGE ?= moby/buildkit:v0.35.0@sha256:aa632b921ef07411d2cb77292cd34213d4f7b384001d6fceef1e1f25bf9752bb
IMAGE_BUILD_ARGS := --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT)
HUB_IMAGE      ?= gpucloud-hub:$(IMAGE_TAG)
PODTOOLS_IMAGE ?= gpucloud-podtools:$(IMAGE_TAG)

.PHONY: images image image-load image-podtools image-load-podtools buildx-builder

images: image

image: buildx-builder
	docker buildx build --builder $(BUILDER) --platform $(PLATFORMS) --output $(IMAGE_OUTPUT) \
		$(IMAGE_BUILD_ARGS) -t $(HUB_IMAGE) -f Dockerfile .

image-load:
	docker buildx build --load $(IMAGE_BUILD_ARGS) -t $(HUB_IMAGE) -f Dockerfile .

# The pod tools image (spec 13 §10.4): static dropbear and busybox.
image-podtools: buildx-builder
	docker buildx build --builder $(BUILDER) --platform $(PLATFORMS) --output $(IMAGE_OUTPUT) \
		--build-arg VERSION=$(VERSION) -t $(PODTOOLS_IMAGE) -f Dockerfile.podtools .

image-load-podtools:
	docker buildx build --load --build-arg VERSION=$(VERSION) -t $(PODTOOLS_IMAGE) -f Dockerfile.podtools .

buildx-builder:
	@docker buildx inspect $(BUILDER) >/dev/null 2>&1 || \
		docker buildx create --name $(BUILDER) --driver docker-container \
			--driver-opt image=$(BUILDKIT_IMAGE) --bootstrap
