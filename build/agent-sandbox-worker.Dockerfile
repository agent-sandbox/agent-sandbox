# Worker image: Workerlet + gVisor. Template images are NOT built in: the
# Workerlet pulls and caches each template's image at run time
# (docs/03-workerlet.md §6.1), so templates can be any image.
# Input (committed, so the build does not depend on downloading it):
#   build/gvisor.tar.zstd   gVisor release tarball, pinned: release-20261123.0
#                           (https://storage.googleapis.com/gvisor/releases/release/20261123.0/x86_64/gvisor.tar.zstd,
#                           check gvisor.tar.zstd.sha512 next to it). NOT 20261123.1: its file bind
#                           mounts fail on kernel 5.4 (ENOSYS); see docs/07-compatibility.md §3.1
#
# Where Docker Hub is unreachable, override the base, e.g.
#   --build-arg BASE=mirror.gcr.io/library/debian:trixie-slim
#   --build-arg APT_MIRROR=mirrors.aliyun.com

ARG BASE=debian:trixie-slim

FROM ${BASE} AS gvisor
ARG APT_MIRROR=
RUN if [ -n "$APT_MIRROR" ]; then sed -i "s/deb.debian.org/$APT_MIRROR/g" /etc/apt/sources.list.d/debian.sources; fi; \
    apt-get update && apt-get install -y --no-install-recommends zstd && rm -rf /var/lib/apt/lists/*
COPY build/gvisor.tar.zstd /tmp/gvisor.tar.zstd
RUN set -eux; mkdir -p /opt/gvisor/dist; \
    tar --zstd -xf /tmp/gvisor.tar.zstd -C /opt/gvisor/dist; \
    RUNSC="$(find /opt/gvisor/dist -type f -name runsc)"; \
    test "$(echo "$RUNSC" | wc -l)" -eq 1; chmod 0755 "$RUNSC"; ln -s "$RUNSC" /opt/gvisor/runsc

FROM ${BASE}
ARG APT_MIRROR=
RUN if [ -n "$APT_MIRROR" ]; then sed -i "s/deb.debian.org/$APT_MIRROR/g" /etc/apt/sources.list.d/debian.sources; fi; \
    apt-get update && apt-get install -y --no-install-recommends \
        ca-certificates tini nftables \
        curl procps iproute2 iputils-ping dnsutils netcat-openbsd jq less tcpdump python3 \
    && rm -rf /var/lib/apt/lists/*
# runsc must stay next to its bundled helpers; expose it through a symlink.
COPY --from=gvisor /opt/gvisor/ /opt/gvisor/
RUN ln -s /opt/gvisor/runsc /usr/local/bin/runsc && runsc --version

COPY bin/workerlet /usr/local/bin/workerlet

ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/workerlet"]
