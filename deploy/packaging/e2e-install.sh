#!/bin/sh
# install.sh against a repository served over https as download.hexcovery.com,
# run inside a container of e2e.sh as root.
#
#   e2e-install.sh <edge version>
#
# The container runs no systemd: systemctl is a stub that records its calls.
set -eu

EDGE=$1
CONF=/etc/hexcovery-agent

fail() { echo "e2e-install: $*" >&2; exit 1; }
check() { # check <description> <command...>
  desc=$1
  shift
  "$@" || fail "$desc"
  echo "  ok: $desc"
}
version_is() { /usr/bin/hexcovery-agent -version 2>&1 | grep -q "$1"; }
# refused <message> <env assignments...>: install.sh fails, saying so.
refused() {
  message=$1
  shift
  if env "$@" sh /install.sh > /tmp/out 2>&1; then
    cat /tmp/out
    fail "install.sh with $* did not fail"
  fi
  grep -q "$message" /tmp/out || { cat /tmp/out; fail "install.sh with $* failed, but not with: $message"; }
  echo "  ok: refused $* — $message"
}
run() { env "$@" sh /install.sh > /tmp/out 2>&1 || { cat /tmp/out; fail "install.sh with $* failed"; }; }

if command -v apt-get >/dev/null 2>&1; then
  family=deb
  apt-get update -qq
  DEBIAN_FRONTEND=noninteractive apt-get install -y -qq ca-certificates curl >/dev/null
  cp /ca.crt /usr/local/share/ca-certificates/e2e.crt
  update-ca-certificates >/dev/null
else
  family=rpm
  cp /ca.crt /etc/pki/ca-trust/source/anchors/e2e.crt
  update-ca-trust
fi
cat > /usr/local/bin/systemctl <<'EOF'
#!/bin/sh
echo "$*" >> /tmp/systemctl.log
EOF
chmod 0755 /usr/local/bin/systemctl

echo "-- $family: endpoints install.sh refuses"
refused "numeric port" HEXCOVERY_API_KEY=hx_e2e HEXCOVERY_SERVER_ENDPOINT=ingest.example
refused "numeric port" HEXCOVERY_API_KEY=hx_e2e HEXCOVERY_SERVER_ENDPOINT=ingest.example:
refused "has no host" HEXCOVERY_API_KEY=hx_e2e HEXCOVERY_SERVER_ENDPOINT=:4317
refused "goes in brackets" HEXCOVERY_API_KEY=hx_e2e HEXCOVERY_SERVER_ENDPOINT=2001:db8::1:4317
refused "not a valid \[IPv6\]:port" HEXCOVERY_API_KEY=hx_e2e "HEXCOVERY_SERVER_ENDPOINT=[2001:db8::zz]:4317"

if [ "$family" = deb ]; then
  # A third-party source that does not answer must not stop our install.
  echo 'deb https://download.hexcovery.com/nonexistent stable main' > /etc/apt/sources.list.d/broken.list
fi

echo "-- $family: first install, edge, an IPv6 endpoint"
run HEXCOVERY_API_KEY=hx_e2e "HEXCOVERY_SERVER_ENDPOINT=[2001:db8::1]:4317" VERSION=edge
check "edge build installed" version_is "$EDGE"
check "key written" grep -qx 'HEXCOVERY_API_KEY=hx_e2e' "$CONF/environment"
check "endpoint written" grep -qx 'HEXCOVERY_SERVER_ENDPOINT=\[2001:db8::1\]:4317' "$CONF/environment"
check "environment 0640 root:hexcovery-agent" [ "$(stat -c '%a %U:%G' "$CONF/environment")" = "640 root:hexcovery-agent" ]
check "service restarted" grep -qx 'restart hexcovery-agent.service' /tmp/systemctl.log
if [ "$family" = rpm ]; then
  # Imported now, not at dnf's next interactive run: dnf-automatic cannot answer.
  check "the key is in rpm's database, once" \
    [ "$(rpm -q gpg-pubkey --qf '%{SUMMARY}\n' | grep -c '<security@hexcovery\.com>')" = 1 ]
fi

echo "-- $family: back to stable without a version"
run HEXCOVERY_PROFILE=bare-metal
check "edge left for the latest release" version_is 1.0.1
check "says it went back" grep -q 'going back to release 1.0.1' /tmp/out
check "says the profile is not applied on a re-run" grep -q 'written on the first install only' /tmp/out
check "key kept" grep -qx 'HEXCOVERY_API_KEY=hx_e2e' "$CONF/environment"
check "profile not written" sh -c "! grep -q HEXCOVERY_PROFILE $CONF/environment"

echo "-- $family: an environment file without a key keeps what it holds"
printf '# operator note\nHTTPS_PROXY=http://proxy.invalid:3128\nHEXCOVERY_API_KEY=\n' > "$CONF/environment"
run HEXCOVERY_API_KEY=hx_two
check "existing lines kept" grep -qx 'HTTPS_PROXY=http://proxy.invalid:3128' "$CONF/environment"
check "key appended" grep -qx 'HEXCOVERY_API_KEY=hx_two' "$CONF/environment"
check "a single key" [ "$(grep -c '^HEXCOVERY_API_KEY=' "$CONF/environment")" = 1 ]
