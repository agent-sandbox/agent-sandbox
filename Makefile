# The default go env on dev machines may target linux/amd64 for images;
# tests and local tools must run on the host platform.
HOST_ENV := GOOS=$(shell go env GOHOSTOS) GOARCH=$(shell go env GOHOSTARCH)
LINUX_ENV := GOOS=linux GOARCH=amd64 CGO_ENABLED=0

REGISTRY ?= ghcr.io/agent-sandbox
VERSION  ?= latest
# Extra docker build flags, e.g. where Docker Hub is unreachable:
#   DOCKER_BUILD_ARGS="--build-arg BASE=mirror.gcr.io/library/debian:trixie-slim --build-arg APT_MIRROR=mirrors.aliyun.com"
DOCKER_BUILD_ARGS ?=
# npm registry for the web console build, e.g. https://registry.npmmirror.com
NPM_REGISTRY ?=

BINS := agent-sandbox workerlet

.PHONY: all build ui test vet fmt images push clean

all: fmt vet test build

build:
	@mkdir -p bin
	@for b in $(BINS); do echo "build $$b"; $(LINUX_ENV) go build -trimpath -ldflags "-X github.com/agent-sandbox/agent-sandbox/pkg/version.Version=$(VERSION)" -o bin/$$b ./cmd/$$b || exit 1; done

# Web console (ui/) -> ui/dist, copied into the ApiServer image and served at /ui/.
ui:
	cd ui && npm ci $(if $(NPM_REGISTRY),--registry=$(NPM_REGISTRY)) && npm run build
	chmod -R a+rX ui/dist   # the ApiServer runs as non-root

test:
	$(HOST_ENV) go test ./...

vet:
	$(HOST_ENV) go vet ./...

fmt:
	@test -z "$$(gofmt -l . | tee /dev/stderr)"

# ApiServer image (WorkerScaler built in) and Workerlet (Worker) image.
# The Worker image needs the gVisor tarball at build/gvisor.tar.zstd
# (pinned release and download URL: build/agent-sandbox-worker.Dockerfile).
images: build ui
	docker build --platform linux/amd64 $(DOCKER_BUILD_ARGS) -f build/agent-sandbox.Dockerfile -t $(REGISTRY)/agent-sandbox:$(VERSION) .
	docker build --platform linux/amd64 $(DOCKER_BUILD_ARGS) -f build/agent-sandbox-worker.Dockerfile -t $(REGISTRY)/agent-sandbox-worker:$(VERSION) .

push: images
	docker push $(REGISTRY)/agent-sandbox:$(VERSION)
	docker push $(REGISTRY)/agent-sandbox-worker:$(VERSION)

clean:
	rm -rf bin ui/dist
