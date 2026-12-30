#!/usr/bin/env bash
set -euo pipefail

: "${VOIP_DB_USER:?}"
: "${VOIP_DB_PASS:?}"
: "${VOIP_DB_NAME:?}"
: "${VOIP_SIP_DOMAIN:?}"
: "${VOIP_ASTERISK_IP:?}"
export VOIP_API_IP="${VOIP_API_IP:-10.4.0.26}"

for f in /ssl/fullchain.pem /ssl/privkey.pem /ssl/chain.pem; do
    if [ ! -s "$f" ]; then
        echo "OpenSIPS: missing/empty TLS file: $f" >&2
        exit 1
    fi
done

cfg=/etc/opensips/opensips.cfg
modules_dir=/usr/lib/opensips/modules

for mod in signaling sl tm rr maxfwd sipmsgops tls_openssl tls_mgm proto_tls db_postgres auth auth_db usrloc registrar nathelper rtpengine pike ratelimit; do
    if [[ ! -r "${modules_dir}/${mod}.so" ]]; then
        echo "OpenSIPS: missing runtime module ${modules_dir}/${mod}.so" >&2
        ls -la "${modules_dir}" >&2 || true
        exit 1
    fi
done

envsubst '${VOIP_DB_USER} ${VOIP_DB_PASS} ${VOIP_DB_NAME} ${VOIP_SIP_DOMAIN} ${VOIP_ASTERISK_IP} ${VOIP_API_IP}' \
  < /etc/opensips/opensips.cfg.in > "$cfg"

# In OpenSIPS 3.6, -C enables the strict config check but does not take a
# filename argument.  The config path must be supplied separately with -f.
# Without -f, OpenSIPS falls back to the path compiled into the binary
# (/usr/etc/opensips/opensips.cfg for our prefix=/usr build).
opensips -C -f "$cfg"

exec opensips -F -f "$cfg"
