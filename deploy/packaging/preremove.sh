#!/bin/sh
# preremove for the hexcovery-agent .deb and .rpm.
#   deb: $1 = remove, or upgrade / deconfigure / failed-upgrade
#   rpm: $1 = 0 on erase, >= 1 on upgrade
# Only a removal stops the service; an upgrade restarts it in postinstall.
set -e

UNIT=hexcovery-agent.service

case "$1" in
  remove)
    if [ -d /run/systemd/system ]; then
      deb-systemd-invoke stop "$UNIT" >/dev/null || true
    fi
    ;;
  0)
    systemctl --no-reload disable "$UNIT" >/dev/null 2>&1 || true
    if [ -d /run/systemd/system ]; then
      systemctl stop "$UNIT" >/dev/null 2>&1 || true
    fi
    ;;
esac
