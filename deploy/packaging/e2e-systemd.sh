#!/bin/sh
# install.sh on a container booted with systemd, run by e2e.sh as root.
#
#   e2e-systemd.sh <edge version>
#
# What the other containers cannot show: the unit starts as the package left
# it, and install.sh restarts it when the version changes.
set -eu

EDGE=$1

fail() { echo "e2e-systemd: $*" >&2; exit 1; }
check() { # check <description> <command...>
  desc=$1
  shift
  "$@" || fail "$desc"
  echo "  ok: $desc"
}
active() {
  for _ in 1 2 3 4 5 6 7 8 9 10; do
    [ "$(systemctl is-active hexcovery-agent)" = active ] && return 0
    sleep 1
  done
  systemctl status hexcovery-agent --no-pager || true
  return 1
}
main_pid() { systemctl show -p MainPID --value hexcovery-agent; }
# Right after the start the main pid is still systemd's fork, "(ry-agent)", root
# while it applies the sandbox: only the exec'd binary says who the agent runs as.
runs_as() {
  for _ in 1 2 3 4 5 6 7 8 9 10; do
    pid=$(main_pid)
    if [ "$(readlink "/proc/$pid/exe" 2>/dev/null)" = /usr/bin/hexcovery-agent ]; then
      owner=$(stat -c %U "/proc/$pid")
      [ "$owner" = "$1" ] && return 0
      break
    fi
    owner="not yet the agent binary"
    sleep 1
  done
  echo "main pid $pid is owned by: $owner" >&2
  systemctl status hexcovery-agent --no-pager >&2 || true
  return 1
}
# logged <text>: a line reaches the journal a moment after the agent writes it.
logged() {
  for _ in 1 2 3 4 5 6 7 8 9 10; do
    journalctl -u hexcovery-agent --no-pager | grep -q "$1" && return 0
    sleep 1
  done
  journalctl -u hexcovery-agent --no-pager >&2
  return 1
}
run() { env "$@" sh /install.sh > /tmp/out 2>&1 || { cat /tmp/out; fail "install.sh with $* failed"; }; }

for _ in 1 2 3 4 5 6 7 8 9 10; do
  systemctl is-system-running 2>/dev/null | grep -Eq 'running|degraded' && break
  sleep 1
done
cp /ca.crt /usr/local/share/ca-certificates/e2e.crt
update-ca-certificates >/dev/null

# Loopback: nothing answers there, and the agent keeps retrying instead of
# exiting on a key a real server would reject.
run HEXCOVERY_API_KEY=hx_e2e HEXCOVERY_SERVER_ENDPOINT=127.0.0.1:4317 VERSION=edge
check "the service runs" active
check "it runs the edge build" sh -c "/usr/bin/hexcovery-agent -version 2>&1 | grep -q '$EDGE'"
check "it runs as hexcovery-agent" runs_as hexcovery-agent
check "it reads the unit's MemoryMax" logged "cgroup_bytes=536870912"
before=$(main_pid)

run
check "the service runs after going back to stable" active
check "the version changed" sh -c "/usr/bin/hexcovery-agent -version 2>&1 | grep -q 1.0.1"
check "the process was restarted" [ "$(main_pid)" != "$before" ]
