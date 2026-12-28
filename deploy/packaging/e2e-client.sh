#!/bin/sh
# One distribution's half of e2e.sh, run inside its container as root.
#
#   e2e-client.sh <repository root> <public key> [<rotated root> <rotated key> [<revoked key>]]
#
# Configures the repository as the docs do (a file: URI instead of
# https://download.hexcovery.com), then install 1.0.0 → upgrade to 1.0.1 →
# downgrade → remove → reinstall → purge, checking at each step what the
# package promises; with a rotated repository, that a host holding the old key
# recovers the way the docs say, and that once the rotated repository's key is
# revoked in gpg.key, the repository is refused.
set -eu

ROOT=$1
KEY=$2
ROTATED_ROOT=${3:-}
ROTATED_KEY=${4:-}
REVOKED_KEY=${5:-}
CONF=/etc/hexcovery-agent
WANTS=/etc/systemd/system/multi-user.target.wants/hexcovery-agent.service

fail() { echo "e2e-client: $*" >&2; exit 1; }
check() { # check <description> <command...>
  desc=$1
  shift
  "$@" || fail "$desc"
  echo "  ok: $desc"
}
mode_owner() { [ "$(stat -c '%a %U:%G' "$1")" = "$2" ]; }
version_is() { /usr/bin/hexcovery-agent -version 2>&1 | grep -q "$1"; }
has_marker() { grep -q '^# customer edit$' "$CONF/config.yaml"; }

if command -v apt-get >/dev/null 2>&1; then
  family=deb
  install -d -m 0755 /etc/apt/keyrings
  install -m 0644 "$KEY" /etc/apt/keyrings/hexcovery.asc
  write_source() {
    cat > /etc/apt/sources.list.d/hexcovery.sources <<EOF
Types: deb
URIs: file:$1/apt
Suites: stable
Components: main
Signed-By: /etc/apt/keyrings/hexcovery.asc
EOF
  }
  write_source "$ROOT"
  refresh() { apt-get update -qq; }
  install_pkg() { apt-get install -y -qq "$@" </dev/null >/dev/null; }
  upgrade_pkg() { apt-get install -y -qq --only-upgrade hexcovery-agent </dev/null >/dev/null; }
  downgrade_pkg() { apt-get install -y -qq --allow-downgrades "hexcovery-agent=$1" </dev/null >/dev/null; }
  pin() { echo "hexcovery-agent=$1"; }
  remove_pkg() { apt-get remove -y -qq hexcovery-agent </dev/null >/dev/null; }
  install_key() { install -m 0644 "$1" /etc/apt/keyrings/hexcovery.asc; }
  # Installed or not (deb purges above): the package comes from the repository again.
  fetch_again() { apt-get install -y -qq --reinstall hexcovery-agent </dev/null >/dev/null; }
else
  family=rpm
  install -d -m 0755 /etc/pki/rpm-gpg
  # Both steps of the docs' remedy after a rotation: the new file, and rpm's
  # database made to match it, as install.sh does.
  install_key() {
    install -m 0644 "$1" /etc/pki/rpm-gpg/RPM-GPG-KEY-hexcovery
    for imported in $(rpm -q gpg-pubkey --qf '%{NAME}-%{VERSION}-%{RELEASE} %{SUMMARY}\n' 2>/dev/null \
                        | awk '/<security@hexcovery\.com>/ { print $1 }'); do
      rpm -e "$imported"
    done
    rpm --import /etc/pki/rpm-gpg/RPM-GPG-KEY-hexcovery
  }
  install_key "$KEY"
  # The docs tell the operator to compare dnf's prompt with the published
  # fingerprint: ask dnf's own code what that prompt shows.
  dnf_python=$(command -v python3 || echo /usr/libexec/platform-python)
  check "dnf shows the published fingerprint" [ "$("$dnf_python" -c 'import sys, dnf.crypto; print(dnf.crypto.rawkey2infos(open(sys.argv[1], "rb"))[0].fingerprint)' "$KEY")" = "$PUBLISHED_FPR" ]
  fetch_again() { dnf -q -y --refresh reinstall hexcovery-agent >/dev/null; }
  write_source() {
    cat > /etc/yum.repos.d/hexcovery.repo <<EOF
[hexcovery]
name=Hexcovery
baseurl=file://$1/rpm/stable/\$basearch
enabled=1
gpgcheck=1
repo_gpgcheck=1
gpgkey=file:///etc/pki/rpm-gpg/RPM-GPG-KEY-hexcovery
skip_if_unavailable=0
EOF
  }
  write_source "$ROOT"
  # No --setopt: the documented repository file has to make a refused
  # repository an error on its own, Amazon Linux's skip_if_unavailable=True
  # default included.
  refresh() { dnf -q -y makecache --refresh --repo hexcovery; }
  install_pkg() { dnf -q -y install "$@" >/dev/null; }
  upgrade_pkg() { dnf -q -y upgrade hexcovery-agent >/dev/null; }
  downgrade_pkg() { dnf -q -y --refresh install "hexcovery-agent-$1" >/dev/null; }
  pin() { echo "hexcovery-agent-$1"; }
  remove_pkg() { dnf -q -y remove hexcovery-agent >/dev/null; }
fi

echo "-- $family: install 1.0.0"
refresh
install_pkg "$(pin 1.0.0)"
check "binary in /usr/bin reports 1.0.0" version_is 1.0.0
check "unit in /usr/lib/systemd/system" test -f /usr/lib/systemd/system/hexcovery-agent.service
check "SMART drop-in shipped, not active" test -f /usr/share/hexcovery-agent/hexcovery-agent-smart.conf
check "SMART drop-in not installed" test ! -e /etc/systemd/system/hexcovery-agent.service.d/10-smart.conf
check "service user exists" sh -c 'id hexcovery-agent >/dev/null'
check "config dir 0750 root:hexcovery-agent" mode_owner "$CONF" "750 root:hexcovery-agent"
check "config.yaml created 0640 root:hexcovery-agent" mode_owner "$CONF/config.yaml" "640 root:hexcovery-agent"
check "environment created 0640 root:hexcovery-agent" mode_owner "$CONF/environment" "640 root:hexcovery-agent"
check "config.yaml.default shipped" test -f "$CONF/config.yaml.default"
check "service enabled" test -L "$WANTS"
# shellcheck disable=SC2016 # expanded by the inner sh, on purpose
check "no setcap on the binary" sh -c '! command -v getcap >/dev/null || [ -z "$(getcap /usr/bin/hexcovery-agent)" ]'

echo "-- $family: upgrade to 1.0.1 with a customer-edited config, no prompt"
echo '# customer edit' >> "$CONF/config.yaml"
echo 'HEXCOVERY_API_KEY=hx_e2e' > "$CONF/environment"
upgrade_pkg
check "binary reports 1.0.1" version_is 1.0.1
check "config.yaml kept as edited" has_marker
check "environment kept" grep -q '^HEXCOVERY_API_KEY=hx_e2e$' "$CONF/environment"
check "service still enabled" test -L "$WANTS"

echo "-- $family: pinned downgrade, the way install.sh asks for one"
downgrade_pkg 1.0.0
check "binary reports 1.0.0 after the pinned downgrade" version_is 1.0.0
check "config.yaml kept across the downgrade" has_marker
upgrade_pkg
check "binary reports 1.0.1 again" version_is 1.0.1

echo "-- $family: remove"
remove_pkg
check "binary gone" test ! -e /usr/bin/hexcovery-agent
check "config.yaml survives removal" has_marker
check "environment survives removal" test -f "$CONF/environment"
check "service no longer enabled" test ! -e "$WANTS"

echo "-- $family: reinstall"
install_pkg hexcovery-agent
check "reinstall keeps config.yaml" has_marker
check "reinstall enables the service again" test -L "$WANTS"
check "reinstall leaves the unit unmasked" test ! -L /etc/systemd/system/hexcovery-agent.service

if [ "$family" = deb ]; then
  echo "-- deb: purge"
  apt-get purge -y -qq hexcovery-agent </dev/null >/dev/null
  check "config.yaml survives purge" has_marker
  check "environment survives purge" test -f "$CONF/environment"
  check "purge leaves no mask behind" test ! -e /etc/systemd/system/hexcovery-agent.service
fi

if [ -n "$ROTATED_ROOT" ]; then
  echo "-- $family: after a key rotation, the docs' remedy: download the key again"
  write_source "$ROTATED_ROOT"
  check "the old key refuses the rotated repository" sh -c '! refresh >/dev/null 2>&1'
  install_key "$ROTATED_KEY"
  refresh
  fetch_again
  check "the package installs again, re-signed, with the key downloaded again" version_is 1.0.1
  if [ -n "$REVOKED_KEY" ]; then
    # gpg.key after a revocation: the rotated repository is signed by the key
    # it now carries revoked. rpm ignores the revocation; apt and dnf must not.
    install_key "$REVOKED_KEY"
    check "a repository signed by a revoked key is refused" sh -c '! refresh >/dev/null 2>&1'
  fi
  write_source "$ROOT"
  install_key "$KEY"
fi

echo "-- $family: a tampered index is refused"
rm -rf /tmp/tampered
cp -R "$ROOT" /tmp/tampered
if [ "$family" = deb ]; then
  # Every index file, the by-hash copies included: apt fetches those.
  find /tmp/tampered/apt/dists/stable/main -type f -exec sh -c 'echo "Tampered: yes" >> "$1"' _ {} \;
  rm -rf /var/lib/apt/lists/*
  write_source /tmp/tampered
  check "apt-get update fails on a tampered Packages" sh -c '! apt-get update -qq >/dev/null 2>&1'
  cp -R "$ROOT" /tmp/tampered-release
  sed -i 's/^Suite: stable$/Suite: tampered/' /tmp/tampered-release/apt/dists/stable/InRelease
  rm -rf /var/lib/apt/lists/*
  write_source /tmp/tampered-release
  check "apt-get update fails on a tampered InRelease" sh -c '! apt-get update -qq >/dev/null 2>&1'
else
  for repomd in /tmp/tampered/rpm/stable/*/repodata/repomd.xml; do
    echo '<!-- tampered -->' >> "$repomd"
  done
  dnf -q clean all >/dev/null
  write_source /tmp/tampered
  check "dnf makecache fails on a tampered repomd.xml" sh -c '! refresh >/dev/null 2>&1'
fi

echo "-- $family: all checks passed"
