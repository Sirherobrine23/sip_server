FROM debian:trixie-slim
RUN apt-get update && apt-get install -y --no-install-recommends rtpengine-daemon ca-certificates iproute2 \
    && rm -rf /var/lib/apt/lists/*
COPY entrypoint.sh /usr/local/bin/voip-rtpengine-entrypoint
RUN chmod 0755 /usr/local/bin/voip-rtpengine-entrypoint
ENTRYPOINT ["/usr/local/bin/voip-rtpengine-entrypoint"]
