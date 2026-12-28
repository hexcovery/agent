#!/bin/sh
# postremove for the hexcovery-agent .deb and .rpm.
#   deb: $1 = remove / purge / upgrade / ...
#   rpm: $1 = 0 on erase, >= 1 on upgrade
#
# The deb half is what dh_installsystemd generates: `remove` masks the unit so
# its leftover enablement stays inert, `purge` forgets it. Neither touches
# config.yaml, environment or the service user — they are the customer's, and a
# reinstall finds them in place.
set -e

UNIT=hexcovery-agent.service

if [ -d /run/systemd/system ]; then
  systemctl daemon-reload >/dev/null 2>&1 || true
fi

case "$1" in
  remove)
    deb-systemd-helper mask "$UNIT" >/dev/null || true
    ;;
  purge)
    deb-systemd-helper purge "$UNIT" >/dev/null || true
    deb-systemd-helper unmask "$UNIT" >/dev/null || true
    ;;
esac
