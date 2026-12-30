FROM debian:bookworm-slim AS build
ARG ASTERISK_VERSION=22.11.0
RUN apt-get update && apt-get install -y --no-install-recommends \
      build-essential ca-certificates curl pkg-config libedit-dev libjansson-dev \
      libsqlite3-dev libssl-dev libxml2-dev uuid-dev libncurses-dev libnewt-dev \
      libcurl4-openssl-dev libspeexdsp-dev libsrtp2-dev

RUN curl -fsSLO "https://downloads.asterisk.org/pub/telephony/asterisk/releases/asterisk-${ASTERISK_VERSION}.tar.gz" \
    && tar -xzf "asterisk-${ASTERISK_VERSION}.tar.gz" \
    && cd "asterisk-${ASTERISK_VERSION}" \
    && ./configure --with-jansson-bundled=no \
    && make menuselect.makeopts \
    && menuselect/menuselect --disable BUILD_NATIVE menuselect.makeopts \
    && make -j"$(nproc)" \
    && mkdir -p /out \
    && make install DESTDIR=/out \
    && rm -rf /out/var/run

FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates libedit2 libjansson4 libsqlite3-0 libssl3 libxml2 libuuid1 \
      libncurses6 libnewt0.52 libcurl4 libspeexdsp1 libsrtp2-1 gettext-base \
    && rm -rf /var/lib/apt/lists/*
COPY --from=build /out/ /
COPY etc/ /etc/asterisk/
COPY entrypoint.sh /usr/local/bin/voip-asterisk-entrypoint
RUN mkdir -p /var/{lib,log,spool}/asterisk /run/asterisk \
    && chmod 0755 /usr/local/bin/voip-asterisk-entrypoint
ENTRYPOINT ["/usr/local/bin/voip-asterisk-entrypoint"]
