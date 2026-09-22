# OpenSIPS' official APT repository currently publishes amd64 packages only.
# Build from the official release tarball instead so this image works natively
# on both linux/arm64 and linux/amd64 without QEMU.
FROM debian:trixie-slim AS build

ARG OPENSIPS_VERSION=3.6.9
ARG TARGETARCH
ENV DEBIAN_FRONTEND=noninteractive

RUN apt-get update \
    && apt-get install -y --no-install-recommends \
         build-essential \
         bison \
         ca-certificates \
         curl \
         flex \
         libpq-dev \
         libssl-dev \
         libncurses-dev \
         pkg-config \
    && rm -rf /var/lib/apt/lists/*

WORKDIR /build

# Use the upstream release tarball rather than the amd64-only OpenSIPS APT
# repository.  The checksum file is published next to each release tarball.
RUN set -eux; \
    curl -fL --retry 5 --retry-delay 2 \
      -o "opensips-${OPENSIPS_VERSION}.tar.gz" \
      "https://download.opensips.org/opensips-${OPENSIPS_VERSION}.tar.gz"; \
    curl -fL --retry 5 --retry-delay 2 \
      -o "opensips-${OPENSIPS_VERSION}.tar.gz.sha256" \
      "https://download.opensips.org/opensips-${OPENSIPS_VERSION}.tar.gz.sha256"; \
    sha256sum -c "opensips-${OPENSIPS_VERSION}.tar.gz.sha256"; \
    tar -xzf "opensips-${OPENSIPS_VERSION}.tar.gz"; \
    mv "opensips-${OPENSIPS_VERSION}" src

WORKDIR /build/src

# Keep the image small and deterministic: build only the core plus dynamic
# modules required by opensips.cfg.in.  proto_udp is intentionally absent from
# this list: in OpenSIPS 3.6 it is a built-in transport module compiled into
# the main opensips binary, even though the config still activates it with
# loadmodule "proto_udp.so".  auth/db_postgres/TLS are normally split
# into separate Debian packages, so building from source also avoids the lack
# of official arm64 DEBs.
RUN set -eux; \
    multiarch="$(gcc -print-multiarch)"; \
    modules='modules/signaling modules/sl modules/tm modules/rr modules/maxfwd modules/sipmsgops modules/tls_openssl modules/tls_mgm modules/proto_tls modules/db_postgres modules/auth modules/auth_db modules/usrloc modules/registrar modules/nathelper modules/rtpengine modules/pike modules/ratelimit'; \
    make -j"$(nproc)" \
      prefix=/usr \
      "LIBDIR=lib/${multiarch}" \
      ISSMP=yes \
      app; \
    make -j"$(nproc)" \
      prefix=/usr \
      "LIBDIR=lib/${multiarch}" \
      ISSMP=yes \
      modules="${modules}" \
      modules; \
    make \
      prefix=/usr \
      "LIBDIR=lib/${multiarch}" \
      ISSMP=yes \
      basedir=/out \
      skip-install-doc=yes \
      install-app; \
    make \
      prefix=/usr \
      "LIBDIR=lib/${multiarch}" \
      ISSMP=yes \
      basedir=/out \
      skip-install-doc=yes \
      modules="${modules}" \
      install-modules-files; \
    # install-app always builds/installs osipsconfig (ncurses UI).  It is only \
    # needed during installation, not in this production runtime image. \
    rm -f /out/usr/sbin/osipsconfig; \
    rm -rf /out/usr/share/opensips/menuconfig_templates; \
    test -x /out/usr/sbin/opensips; \
    for mod in signaling sl tm rr maxfwd sipmsgops tls_openssl tls_mgm proto_tls db_postgres auth auth_db usrloc registrar nathelper rtpengine pike ratelimit; do \
      test -f "/out/usr/lib/${multiarch}/opensips/modules/${mod}.so"; \
    done

FROM debian:trixie-slim

ENV DEBIAN_FRONTEND=noninteractive

RUN apt-get update \
    && apt-get install -y --no-install-recommends \
         ca-certificates \
         gettext-base \
         libpq5 \
         libssl3t64 \
    && rm -rf /var/lib/apt/lists/*

COPY --from=build /out/usr/ /usr/
COPY opensips.cfg.in /etc/opensips/opensips.cfg.in
COPY entrypoint.sh /usr/local/bin/voip-opensips-entrypoint

# install-app uses prefix=/usr, so its compiled default config path is
# /usr/etc/opensips. Point that path at our runtime-generated /etc config
# as a defensive fallback for diagnostics/tools which omit -f.
RUN set -eux; \
    rm -rf /usr/etc/opensips; \
    mkdir -p /usr/etc; \
    ln -s /etc/opensips /usr/etc/opensips; \
    chmod 0755 /usr/local/bin/voip-opensips-entrypoint; \
    multiarch="$(gcc_triplet=''; dpkg_arch="$(dpkg --print-architecture)"; case "$dpkg_arch" in arm64) echo aarch64-linux-gnu;; amd64) echo x86_64-linux-gnu;; *) gcc_triplet="$(find /usr/lib -maxdepth 1 -type d -name '*-linux-gnu' -printf '%f\n' | head -n1)"; test -n "$gcc_triplet"; echo "$gcc_triplet";; esac)"; \
    /usr/sbin/opensips -V; \
    test -d "/usr/lib/${multiarch}/opensips/modules"; \
    mkdir -p /usr/lib/opensips; \
    ln -sfn "/usr/lib/${multiarch}/opensips/modules" /usr/lib/opensips/modules; \
    test -f /usr/lib/opensips/modules/signaling.so; \
    test -f /usr/lib/opensips/modules/db_postgres.so; \
    ! ldd /usr/sbin/opensips | grep -q 'not found'; \
    for f in /usr/lib/${multiarch}/opensips/modules/*.so; do \
      if ldd "$f" 2>/dev/null | grep -q 'not found'; then \
        echo "Missing runtime dependency in $f" >&2; \
        ldd "$f" >&2; \
        exit 1; \
      fi; \
    done

ENTRYPOINT ["/usr/local/bin/voip-opensips-entrypoint"]
