# sandbox-base

Base sandbox template: Python 3.12 on Debian trixie (`python:3.12-slim-trixie`),
with [envd](../envd) listening on port `49983`. Images are built for `linux/amd64`
and `linux/arm64`.

## Build
envd comes from the envd image, so build that first (once per envd version):

```shell
cd templates
docker buildx build --platform linux/amd64,linux/arm64 -t ghcr.io/agent-sandbox/envd:0.2.10 --push envd
docker buildx build --platform linux/amd64,linux/arm64 \
  --build-arg ENVD_IMAGE=ghcr.io/agent-sandbox/envd:0.2.10 \
  -t ghcr.io/agent-sandbox/sandbox-base:1.0.0 --push sandbox-base
```

Build args: `ENVD_IMAGE`, `BASE` (base image), `APT_MIRROR` (replaces `deb.debian.org`).

## Runtime
`tini` is PID 1 and runs `entrypoint.sh`:

- No command: envd replaces the entrypoint and receives the stop signal directly.
- With a command: envd runs in the background; the command is the main process,
  receives `TERM`/`INT`/`HUP`, and its exit code is the container's.

envd needs `-isnotfc` (not inside Firecracker: no MMDS polling, logs to stdout). Workerlet
passes it through `ENVD_EXTRA_ARGS` (its `sandboxEnv`); with plain `docker run`, add
`-e ENVD_EXTRA_ARGS=-isnotfc`.

| Variable | Default | Meaning |
|---|---|---|
| `ENVD_BIN` | `/usr/bin/envd` | envd binary |
| `ENVD_PORT` | `49983` | envd port |
| `ENVD_LOG_FILE` | `-` | `-` for stdout, otherwise a file envd appends to |
| `ENVD_EXTRA_ARGS` | empty | Extra envd flags; Workerlet sets `-isnotfc` |

The working directory is `/workspace` (mode 777). User `user` (uid/gid 1000) exists
for processes envd starts as that user.

# CHANGELOG
## 1.0.0 - 2026-12-03
Initial release of the sandbox-base template.
