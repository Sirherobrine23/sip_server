#!/bin/sh
set -eu

: "${VOIP_ASTERISK_AMI_USER:?}"
: "${VOIP_ASTERISK_AMI_PASS:?}"

envsubst '${VOIP_ASTERISK_AMI_USER} ${VOIP_ASTERISK_AMI_PASS}' \
  < /etc/asterisk/manager.conf.in > /etc/asterisk/manager.conf
chmod 0600 /etc/asterisk/manager.conf

exec asterisk -f -U root -G root -vvv
