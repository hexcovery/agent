#!/bin/sh
# postinstall for the hexcovery-agent .deb and .rpm (one script, both formats).
#   deb: $1 = configure (or abort-*), $2 = the previously configured version
#   rpm: $1 = 1 on install, >= 2 on upgrade
#
# config.yaml and environment are the customer's: created here once, when
# absent, and never touched again by an upgrade, a removal or a purge.
set -e

UNIT=hexcovery-agent.service
CONF_DIR=/etc/hexcovery-agent

case "$1" in
  configure|abort-upgrade|abort-deconfigure|abort-remove) format=deb ;;
  1) format=rpm; action=install ;;
  [0-9]*) format=rpm; action=upgrade ;;
  *) exit 0 ;;
esac

getent group hexcovery-agent >/dev/null 2>&1 || groupadd --system hexcovery-agent
id hexcovery-agent >/dev/null 2>&1 \
  || useradd --system --gid hexcovery-agent --no-create-home --home-dir /nonexistent --shell /bin/false hexcovery-agent

chown root:hexcovery-agent "$CONF_DIR"
chmod 0750 "$CONF_DIR"
[ -e "$CONF_DIR/config.yaml" ] || install -m 0640 -o root -g hexcovery-agent "$CONF_DIR/config.yaml.default" "$CONF_DIR/config.yaml"
[ -e "$CONF_DIR/environment" ] || {
  printf '# HEXCOVERY_API_KEY=<your ingest key>   (then: systemctl restart hexcovery-agent)\n' > "$CONF_DIR/environment.new"
  install -m 0640 -o root -g hexcovery-agent "$CONF_DIR/environment.new" "$CONF_DIR/environment"
  rm -f "$CONF_DIR/environment.new"
}

systemd_running() { [ -d /run/systemd/system ]; }

if systemd_running; then
  systemctl daemon-reload >/dev/null 2>&1 || true
fi

# Enabled, not started: a fresh install has no API key yet, and a started agent
# would sit in a restart loop until it has one.
if [ "$format" = "deb" ]; then
  # What dh_installsystemd generates: was-enabled is true for a unit it has no
  # record of, so a new install is enabled, while an administrator's disable
  # survives upgrades and a reinstall after `apt remove` restores the old state.
  deb-systemd-helper unmask "$UNIT" >/dev/null || true
  if deb-systemd-helper --quiet was-enabled "$UNIT"; then
    deb-systemd-helper enable "$UNIT" >/dev/null || true
  else
    deb-systemd-helper update-state "$UNIT" >/dev/null || true
  fi
  if [ -n "${2:-}" ] && systemd_running; then
    deb-systemd-invoke try-restart "$UNIT" >/dev/null || true
  fi
else
  if [ "$action" = "install" ]; then
    systemctl enable "$UNIT" >/dev/null 2>&1 || true
  elif systemd_running; then
    systemctl try-restart "$UNIT" >/dev/null 2>&1 || true
  fi
fi
