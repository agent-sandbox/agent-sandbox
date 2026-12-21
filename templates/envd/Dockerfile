# syntax=docker/dockerfile:1
#
# envd, built from source. The result is a scratch image holding only /envd;
# templates copy it with `COPY --from=<this image> /envd /usr/bin/envd`, so envd
# is compiled once per version instead of once per template build.
#
# Cross-compiles on the build host (no emulation), e.g.
#   docker buildx build --platform linux/amd64,linux/arm64 -t ghcr.io/agent-sandbox/envd:0.2.10 --push .
#
# Where GitHub / the Go proxy / Docker Hub are slow, override e.g.
#   --build-arg GO_IMAGE=mirror.gcr.io/library/golang:1.24
#   --build-arg GOPROXY=https://goproxy.cn,direct
#   --build-arg GIT_URL=<mirror of https://github.com/e2b-dev/infra.git>
ARG GO_IMAGE=golang:1.24

FROM --platform=$BUILDPLATFORM ${GO_IMAGE} AS build
# e2b-dev/infra tag 2025.33 is envd 0.2.10.
ARG ENVD_REF=2025.33
ARG ENVD_COMMIT=370fa866a5e61f1e23413e0805e6ec7875f47733
ARG GIT_URL=https://github.com/e2b-dev/infra.git
ARG GOPROXY=https://proxy.golang.org,direct
ARG TARGETOS
ARG TARGETARCH
ENV GOPROXY=${GOPROXY} \
    GOTOOLCHAIN=local

# packages/envd needs packages/shared (replace ../shared), so take the whole repo.
RUN git clone --depth 1 --branch "${ENVD_REF}" "${GIT_URL}" /src \
    && test "$(git -C /src rev-parse HEAD)" = "${ENVD_COMMIT}"

WORKDIR /src/packages/envd
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags "-s -w -X=main.commitSHA=${ENVD_COMMIT}" -o /out/envd .

FROM scratch
COPY --from=build /out/envd /envd
