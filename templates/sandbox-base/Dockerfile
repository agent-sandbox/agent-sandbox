# syntax=docker/dockerfile:1
#
# sandbox-base: Python 3.12 on Debian trixie with envd (port 49983) as the
# in-sandbox agent. envd comes prebuilt from the envd image (../envd).
#
#   docker buildx build --platform linux/amd64,linux/arm64 \
#     --build-arg ENVD_IMAGE=ghcr.io/agent-sandbox/envd:0.2.10 -t ghcr.io/agent-sandbox/sandbox-base:1.0.0 --push .
#
# ENVD_IMAGE must be pullable by the builder (the default is the published
# envd image; after building ../envd locally, pass its tag instead).
#
# Where Docker Hub / Debian mirrors are unreachable, override e.g.
#   --build-arg BASE=mirror.gcr.io/library/python:3.12-slim-trixie
#   --build-arg APT_MIRROR=mirrors.aliyun.com
ARG ENVD_IMAGE=ghcr.io/agent-sandbox/envd:0.2.10
ARG BASE=python:3.12-slim-trixie

FROM ${ENVD_IMAGE} AS envd

FROM ${BASE}
ARG APT_MIRROR=
RUN if [ -n "$APT_MIRROR" ]; then sed -i "s/deb.debian.org/$APT_MIRROR/g" /etc/apt/sources.list.d/debian.sources; fi; \
    apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates curl tini \
    && rm -rf /var/lib/apt/lists/*

# envd runs as root and starts processes as "user" on request.
RUN groupadd -g 1000 user \
    && useradd -u 1000 -g 1000 -m -s /bin/bash user \
    && chmod 755 /home/user \
    && mkdir -p /workspace \
    && chmod 777 /workspace

COPY --from=envd /envd /usr/bin/envd
COPY --chmod=755 entrypoint.sh /usr/local/bin/entrypoint.sh

WORKDIR /workspace
EXPOSE 49983

ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/entrypoint.sh"]
CMD []
