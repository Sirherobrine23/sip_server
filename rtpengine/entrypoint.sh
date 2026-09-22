#!/usr/bin/env bash
set -euo pipefail

: "${VOIP_PUBLIC_IP:?Set VOIP_PUBLIC_IP to the public IPv4 of this server}"

# With network_mode=host the RTP process must bind a real host address.
# On clouds such as OCI/AWS the public IPv4 is commonly 1:1 NAT and is not
# configured directly on the guest.  In that case bind the source address of
# the default route and advertise VOIP_PUBLIC_IP in SDP.
external_bind_ip="${RTPENGINE_EXTERNAL_BIND_IP:-}"
if [[ -z "$external_bind_ip" ]]; then
    external_bind_ip="$(ip -4 route get 1.1.1.1 2>/dev/null | awk '{for (i=1;i<=NF;i++) if ($i=="src") {print $(i+1); exit}}')"
fi
if [[ -z "$external_bind_ip" ]]; then
    echo "RTPengine: unable to determine host external bind IPv4; set RTPENGINE_EXTERNAL_BIND_IP" >&2
    exit 1
fi

# This is the host-side address of the user-defined Docker bridge.  OpenSIPS
# and Asterisk can both reach it, while it is not Internet-facing.
internal_ip="${RTPENGINE_INTERNAL_IP:-10.4.0.1}"

# Compose creates sh23_services before containers, but wait briefly for the
# bridge address to become visible in the shared host network namespace.
for _ in $(seq 1 30); do
    if ip -4 addr show | grep -Eq "[[:space:]]inet ${internal_ip//./\.}/"; then
        break
    fi
    sleep 0.2
done
if ! ip -4 addr show | grep -Eq "[[:space:]]inet ${internal_ip//./\.}/"; then
    echo "RTPengine: Docker bridge gateway ${internal_ip} is not present on the host" >&2
    exit 1
fi

echo "RTPengine: external bind ${external_bind_ip}, advertised ${VOIP_PUBLIC_IP}; internal ${internal_ip}" >&2

exec rtpengine \
  --foreground \
  --log-stderr \
  --log-level=5 \
  --table=-1 \
  --interface="external/${external_bind_ip}!${VOIP_PUBLIC_IP}" \
  --interface="internal/${internal_ip}" \
  --listen-ng="${internal_ip}:22222" \
  --port-min=20000 \
  --port-max=29999 \
  --timeout=60 \
  --silent-timeout=3600 \
  --delete-delay=0
