# ApiServer (WorkerScaler runs inside it). Binary comes from `make build`,
# the web console (ui/dist, served at /ui/) from `make ui`.
# Debian slim with the usual troubleshooting tools (curl, ps, ip/ss, dig, nc,
# jq), run as a non-root user.
#
# Where Docker Hub is unreachable, override the base, e.g.
#   --build-arg BASE=mirror.gcr.io/library/debian:trixie-slim
#   --build-arg APT_MIRROR=mirrors.aliyun.com
ARG BASE=debian:trixie-slim
FROM ${BASE}
ARG APT_MIRROR=
RUN if [ -n "$APT_MIRROR" ]; then sed -i "s/deb.debian.org/$APT_MIRROR/g" /etc/apt/sources.list.d/debian.sources; fi; \
    apt-get update && apt-get install -y --no-install-recommends \
        ca-certificates tini curl procps iproute2 iputils-ping dnsutils netcat-openbsd jq less \
    && rm -rf /var/lib/apt/lists/* \
    && useradd --uid 65532 --system --no-create-home --shell /usr/sbin/nologin nonroot
COPY bin/agent-sandbox /usr/local/bin/
# --ui-dir defaults to ui/dist, relative to the working directory /.
COPY ui/dist /ui/dist
WORKDIR /
USER 65532
ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/agent-sandbox"]
