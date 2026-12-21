## Envd

envd `0.2.10` is built from [e2b-dev/infra](https://github.com/e2b-dev/infra) tag `2025.33`
(commit `370fa866a5e61f1e23413e0805e6ec7875f47733`, `Version = "0.2.10"` in `packages/envd/main.go`).

### Build from source
`packages/envd` depends on `packages/shared` through a `replace ../shared` directive,
so the whole repository must be checked out (Go 1.24+).

```shell
git clone --depth 1 -b 2025.33 https://github.com/e2b-dev/infra
cd infra/packages/envd
# amd64
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -a -ldflags "-s -w -X=main.commitSHA=370fa86" -o bin/envd-amd64
# arm64
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -a -ldflags "-s -w -X=main.commitSHA=370fa86" -o bin/envd-arm64
```

### Running outside Firecracker
Start envd with `-isnotfc` when it runs in a plain container or gVisor. Without it, envd
polls Firecracker MMDS (`169.254.169.254`) and does not log to stdout. Templates get it
from Workerlet through `ENVD_EXTRA_ARGS`.

### Image
[Dockerfile](Dockerfile) builds the above for amd64/arm64 into a `scratch` image that
holds only `/envd`; templates take it with `COPY --from`. Build args: `ENVD_REF`,
`ENVD_COMMIT` (the build checks the clone matches it), `GIT_URL`, `GOPROXY`, `GO_IMAGE`.
