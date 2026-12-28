#!/bin/sh
# Hexcovery Agent installer — Linux host / systemd, through the package repository.
#
#   HEXCOVERY_API_KEY=<key> sh -c "$(curl -fsSL https://get.hexcovery.com/agent)"
#
# A convenience over the documented repository commands: it adds the signed
# APT or RPM repository of download.hexcovery.com, installs (or upgrades) the
# hexcovery-agent package, writes the API key to the environment file on the
# first install, and starts the service. Upgrades after that are the package
# manager's: `apt upgrade` / `dnf upgrade`.
#
# The script elevates itself (sudo, or doas) rather than being run under one.
# `sudo VAR=value cmd` turns the value into an argument sudo parses, and sudo
# records every accepted command — environment included — in the authentication
# log and the journal, and this agent collects the journal by default: the key
# would arrive in the customer's own logs. A plain shell-variable prefix never leaves the process.
#
# Env:
#   HEXCOVERY_API_KEY          (required on first install) your ingest API key
#   HEXCOVERY_SERVER_ENDPOINT  (optional) ingest endpoint  [ingest.hexcovery.com:4317]
#   HEXCOVERY_PROFILE          (optional) collector profile [linux]
#   VERSION                    (optional) release e.g. 0.1.0, 'latest', or 'edge' for dev [latest]
#   HEXCOVERY_ENABLE_SMART     (optional) 1 = turn on the disk-health SMART collector
#                              and install the drop-in granting the device
#                              capabilities smartctl needs
set -eu

CONF_DIR="/etc/hexcovery-agent"
DEFAULT_ENDPOINT="ingest.hexcovery.com:4317"
DEFAULT_PROFILE="linux"
ENDPOINT="${HEXCOVERY_SERVER_ENDPOINT:-$DEFAULT_ENDPOINT}"
PROFILE="${HEXCOVERY_PROFILE:-$DEFAULT_PROFILE}"
DOWNLOAD="https://download.hexcovery.com"
TARBALL_DOCS="https://docs.hexcovery.com/data-collection/agent-linux/#tarball"

fail() { echo "hexcovery-agent install: $*" >&2; exit 1; }

# ELEVATE is set once by detect_elevation: empty when already root, otherwise
# the name of the tool that raises privilege.
#
# NOTHING carrying the API key may cross this function — see the header.
# `deploy/install_test.go` asserts that, because a later edit reaching for the
# convenient `as_root sh -c "... $HEXCOVERY_API_KEY ..."` would put it back in
# the log without looking wrong.
as_root() {
  if [ -z "$ELEVATE" ]; then
    "$@"
  else
    "$ELEVATE" "$@"
  fi
}

detect_elevation() {
  if [ "$(id -u)" = "0" ]; then
    ELEVATE=""
    return
  fi
  if command -v sudo >/dev/null 2>&1; then
    ELEVATE="sudo"
  elif command -v doas >/dev/null 2>&1; then
    ELEVATE="doas"
  else
    fail "not running as root and neither sudo nor doas is installed — re-run this as root"
  fi
  # Spend the password prompt here, once, before anything is downloaded, and
  # prove we may actually run commands: a sudoers rule that grants a command
  # list satisfies `sudo -v` and then fails on the first install(1).
  "$ELEVATE" true \
    || fail "$ELEVATE cannot run commands as root on this host — re-run this as root"
}

# The retired form put the key in sudo's argv, so by the time we run it is
# already in the authentication log and the only thing left worth doing is
# saying so. It has to be read from the parent's argv: sudo always forks and
# waits, so our parent is sudo, while SUDO_COMMAND holds the resolved command
# and its arguments only — never the VAR=value words sudo consumed.
warn_if_key_came_through_sudo() {
  [ -r "/proc/$PPID/cmdline" ] || return 0
  tr '\0' '\n' < "/proc/$PPID/cmdline" | grep -q '^HEXCOVERY_API_KEY=' || return 0
  echo "hexcovery-agent install: the API key was passed through sudo, which records it in the authentication log (/var/log/auth.log and the journal) — and this agent collects the journal. Rotate the key in the dashboard, and install with: HEXCOVERY_API_KEY=<key> sh -c \"\$(curl -fsSL https://get.hexcovery.com/agent)\"" >&2
}

# fetch <name> <destination>. https only: `-L` would otherwise follow a
# redirect to http, putting what we are about to trust as root on the wire in
# clear. A failure names the file, where it came from and the likely cause.
fetch() {
  curl -fsSL --proto '=https' --proto-redir '=https' "${DOWNLOAD}/$1" -o "$2" \
    || fail "download failed for $1 (${DOWNLOAD}/$1) — check that this host can reach download.hexcovery.com over https"
}

# smartctl lives in /usr/sbin, which is not on an unprivileged PATH on most
# distributions — looking only there would report it missing on the very hosts
# that have it.
have_smartctl() {
  command -v smartctl >/dev/null 2>&1 && return 0
  [ -x /usr/sbin/smartctl ] || [ -x /sbin/smartctl ]
}

# Opening /dev/tty is the only honest test: its permission bits are 0666
# whether or not this process has a controlling terminal, so checking those
# passes with no terminal and then fails at the read — under `set -e`, killing
# the script exactly where it should have printed the message explaining what
# to do. `true` and not `:`, because a failed redirection on a SPECIAL builtin
# exits the shell outright rather than returning non-zero.
have_tty() { true 2>/dev/null >/dev/tty; }

read_api_key() {
  # Ask on the terminal when the key was not passed in the environment: typed
  # this way it never lands in the shell history.
  if [ -z "${HEXCOVERY_API_KEY:-}" ] && have_tty; then
    printf 'Hexcovery API key (input hidden): ' >/dev/tty
    stty -echo </dev/tty 2>/dev/null || true
    read -r HEXCOVERY_API_KEY </dev/tty || true
    stty echo </dev/tty 2>/dev/null || true
    printf '\n' >/dev/tty
  fi
  [ -n "${HEXCOVERY_API_KEY:-}" ] || fail "set HEXCOVERY_API_KEY, or run this in a terminal to be prompted (first install)"
  # The key is written verbatim into the systemd EnvironmentFile, one
  # KEY=value per line, so a value carrying a newline would inject further
  # lines into it. Keys are hx_ + hex; the set below is deliberately wider.
  case "$HEXCOVERY_API_KEY" in
    *[!A-Za-z0-9._-]*) fail "HEXCOVERY_API_KEY contains characters that cannot be part of a key (expected letters, digits, dot, underscore or dash)" ;;
  esac
}

add_apt_repository() {
  cat > "$TMP/hexcovery.sources" <<EOF
Types: deb
URIs: ${DOWNLOAD}/apt
Suites: ${SUITE}
Components: main
Signed-By: /etc/apt/keyrings/hexcovery.asc
EOF
  as_root install -d -m 0755 /etc/apt/keyrings
  as_root install -m 0644 "$TMP/gpg.key" /etc/apt/keyrings/hexcovery.asc
  as_root install -m 0644 "$TMP/hexcovery.sources" /etc/apt/sources.list.d/hexcovery.sources
}

install_deb() {
  # Our source only: a broken third-party repository elsewhere on the host is
  # not ours to fail on.
  as_root apt-get update -q \
    -o Dir::Etc::sourcelist=sources.list.d/hexcovery.sources \
    -o Dir::Etc::sourceparts=- -o APT::Get::List-Cleanup=0 \
    || fail "apt-get update failed for ${DOWNLOAD}/apt — the output above says why"
  if [ -n "$PIN" ]; then
    as_root env DEBIAN_FRONTEND=noninteractive apt-get install -y -q --allow-downgrades "hexcovery-agent=$PIN"
  else
    as_root env DEBIAN_FRONTEND=noninteractive apt-get install -y -q hexcovery-agent
  fi
}

add_rpm_repository() {
  cat > "$TMP/hexcovery.repo" <<EOF
[hexcovery]
name=Hexcovery
baseurl=${DOWNLOAD}/rpm/${SUITE}/\$basearch
enabled=1
gpgcheck=1
repo_gpgcheck=1
gpgkey=file:///etc/pki/rpm-gpg/RPM-GPG-KEY-hexcovery
skip_if_unavailable=0
EOF
  as_root install -d -m 0755 /etc/pki/rpm-gpg
  as_root install -m 0644 "$TMP/gpg.key" /etc/pki/rpm-gpg/RPM-GPG-KEY-hexcovery
  as_root install -m 0644 "$TMP/hexcovery.repo" /etc/yum.repos.d/hexcovery.repo
  reimport_key
}

# rpm's trust in our keys mirrors the file just installed: a key retired or
# revoked since stops being trusted, and a new one is trusted now — left to
# dnf, the import would wait for an interactive run, and dnf-automatic never
# answers that question.
reimport_key() {
  for imported in $(rpm -q gpg-pubkey --qf '%{NAME}-%{VERSION}-%{RELEASE} %{SUMMARY}\n' 2>/dev/null \
                      | awk '/<security@hexcovery\.com>/ { print $1 }'); do
    as_root rpm -e "$imported"
  done
  as_root rpm --import /etc/pki/rpm-gpg/RPM-GPG-KEY-hexcovery
}

# --refresh: dnf otherwise answers from metadata cached for up to two days,
# which does not know the release just published.
install_rpm() {
  if [ -n "$PIN" ]; then
    as_root dnf -y --refresh install "hexcovery-agent-$PIN"
  else
    # `install` alone leaves an older installed version where it is.
    as_root dnf -y --refresh install hexcovery-agent
    as_root dnf -y upgrade hexcovery-agent
  fi
}

installed_version() {
  if [ "$FAMILY" = "deb" ]; then
    dpkg-query -W -f '${Version}' hexcovery-agent 2>/dev/null || true
  else
    rpm -q --qf '%{VERSION}' hexcovery-agent 2>/dev/null || true
  fi
}

main() {
  [ "$(uname -s)" = "Linux" ] || fail "only Linux is supported"
  command -v systemctl >/dev/null 2>&1 || fail "systemd (systemctl) is required"

  # The inputs end up in package specs and in the environment file: accept only
  # what they can legitimately be, so a typo fails here with a clear message.
  case "${VERSION:-}" in
    ""|edge) ;;
    latest) VERSION="" ;;
    *[!0-9.]*|.*|*.) fail "VERSION must be a release like 1.2.3, 'latest' or 'edge', got '${VERSION}'" ;;
  esac
  endpoint_port="${ENDPOINT##*:}"
  endpoint_host="${ENDPOINT%:*}"
  case "$endpoint_port" in
    ""|*[!0-9]*) fail "HEXCOVERY_SERVER_ENDPOINT must be host:port with a numeric port, got '${ENDPOINT}'" ;;
  esac
  case "$endpoint_host" in
    "") fail "HEXCOVERY_SERVER_ENDPOINT has no host: '${ENDPOINT}'" ;;
    \[*\]) case "$endpoint_host" in
             \[*[!0-9A-Fa-f:.]*\]) fail "HEXCOVERY_SERVER_ENDPOINT is not a valid [IPv6]:port: '${ENDPOINT}'" ;;
           esac ;;
    *[!A-Za-z0-9.-]*) fail "HEXCOVERY_SERVER_ENDPOINT contains characters that are not part of a host name: '${ENDPOINT}' (an IPv6 address goes in brackets: [2001:db8::1]:4317)" ;;
  esac
  case "$PROFILE" in
    linux|bare-metal|eks|gke|aks) ;;
    *) fail "HEXCOVERY_PROFILE must be one of linux, bare-metal, eks, gke, aks, got '${PROFILE}'" ;;
  esac
  case "${HEXCOVERY_ENABLE_SMART:-}" in
    ""|0|false) smart=0 ;;
    1|true) smart=1 ;;
    *) fail "HEXCOVERY_ENABLE_SMART must be 1 or 0, got '${HEXCOVERY_ENABLE_SMART}'" ;;
  esac

  if command -v apt-get >/dev/null 2>&1; then
    FAMILY=deb
  elif command -v dnf >/dev/null 2>&1; then
    FAMILY=rpm
  else
    fail "this distribution has neither apt nor dnf, so the package repository cannot be used — install from the tarball: ${TARBALL_DOCS}"
  fi

  SUITE=stable
  PIN="${VERSION:-}"
  if [ "$PIN" = "edge" ]; then
    SUITE=edge
    PIN=""
  fi

  detect_elevation
  warn_if_key_came_through_sudo

  # CONF_DIR is 0750 root:hexcovery-agent, so an unprivileged read inside it
  # answers "absent" for a file that is there — and this decides whether the
  # operator's key gets replaced. The package creates the environment file with
  # a comment only, so the question is whether it holds a key.
  if as_root grep -qs '^HEXCOVERY_API_KEY=.' "$CONF_DIR/environment"; then have_key=1; else have_key=0; fi

  TMP="$(mktemp -d)"
  # Terminal echo is turned off while the API key is typed; restore it here too,
  # or a script that dies at the prompt leaves the operator typing blind.
  # `2>/dev/null` FIRST: redirections are applied left to right, so with the
  # other order the shell reports a /dev/tty it could not open before stderr is
  # silenced — a "cannot open /dev/tty" printed after a successful unattended
  # install, which reads like a failure and is not one.
  trap 'stty echo 2>/dev/null </dev/tty || true; rm -rf "$TMP"' EXIT

  # Asked for before anything is installed, so a missing key changes nothing.
  [ "$have_key" = "1" ] || read_api_key

  fetch agent/gpg.key "$TMP/gpg.key"

  # An edge build sorts above the release it follows, so moving a host back to
  # stable without a version would keep it on edge. Name the latest release.
  case "$(installed_version)" in
    *.edge.*)
      if [ "$SUITE" = "stable" ] && [ -z "$PIN" ]; then
        fetch agent/version "$TMP/version"
        PIN=$(tr -d '[:space:]' < "$TMP/version")
        case "$PIN" in
          ""|*[!0-9.]*) fail "download.hexcovery.com/agent/version reads '${PIN}', not a release number" ;;
        esac
        echo "This host runs an edge build: going back to release ${PIN}."
      fi ;;
  esac

  echo "Installing hexcovery-agent from the ${SUITE} repository (${FAMILY})..."
  if [ "$FAMILY" = "deb" ]; then
    add_apt_repository
    install_deb
  else
    add_rpm_repository
    install_rpm
  fi

  if [ "$have_key" = "1" ]; then
    echo "Existing API key kept (edit $CONF_DIR/environment to change it)."
    if [ -n "${HEXCOVERY_SERVER_ENDPOINT:-}" ] || [ -n "${HEXCOVERY_PROFILE:-}" ]; then
      echo "hexcovery-agent install: HEXCOVERY_SERVER_ENDPOINT and HEXCOVERY_PROFILE are written on the first install only — this host is already configured; change them in $CONF_DIR/environment, then: systemctl restart hexcovery-agent" >&2
    fi
  else
    # Built here, unprivileged, under our own umask: the key then reaches /etc
    # through install(1), which states its mode and owner, instead of through a
    # root shell that would carry it in an argv. The endpoint and profile go
    # here too, only when they differ from config.yaml's: that file is the
    # operator's to edit, and the agent reads both from the environment.
    # Whatever the file already holds is kept, but for the variables written
    # here: an empty HEXCOVERY_API_KEY= line beside the new one would leave
    # which one systemd applies to the order of the lines.
    umask 077
    as_root cat "$CONF_DIR/environment" > "$TMP/environment.old" 2>/dev/null || : > "$TMP/environment.old"
    rewritten='^HEXCOVERY_API_KEY='
    [ "$ENDPOINT" = "$DEFAULT_ENDPOINT" ] || rewritten="${rewritten}|^HEXCOVERY_SERVER_ENDPOINT="
    [ "$PROFILE" = "$DEFAULT_PROFILE" ] || rewritten="${rewritten}|^HEXCOVERY_PROFILE="
    grep -Ev "$rewritten" "$TMP/environment.old" > "$TMP/environment" || true
    printf 'HEXCOVERY_API_KEY=%s\n' "$HEXCOVERY_API_KEY" >> "$TMP/environment"
    [ "$ENDPOINT" = "$DEFAULT_ENDPOINT" ] || printf 'HEXCOVERY_SERVER_ENDPOINT=%s\n' "$ENDPOINT" >> "$TMP/environment"
    [ "$PROFILE" = "$DEFAULT_PROFILE" ] || printf 'HEXCOVERY_PROFILE=%s\n' "$PROFILE" >> "$TMP/environment"
    as_root install -m 0640 -o root -g hexcovery-agent "$TMP/environment" "$CONF_DIR/environment"
  fi

  # HEXCOVERY_ENABLE_SMART: turn on the SMART collector and grant it the device
  # capabilities. CAP_DAC_READ_SEARCH opens the root-owned 0600 device node,
  # CAP_SYS_RAWIO issues the ATA passthrough, CAP_SYS_ADMIN the NVMe admin one —
  # all root-equivalent, which is why they arrive as a drop-in over an otherwise
  # untouched unit rather than in the unit itself. config.yaml is the
  # operator's file, never the package's, so no upgrade undoes this.
  if [ "$smart" = "1" ]; then
    have_smartctl \
      || echo "hexcovery-agent: SMART enabled but 'smartctl' not found — install smartmontools for disk health." >&2
    as_root sed -i '/^  smart:/,/enabled:/ s|enabled: false|enabled: true|' "$CONF_DIR/config.yaml"
    as_root install -d -m 0755 /etc/systemd/system/hexcovery-agent.service.d
    as_root install -m 0644 /usr/share/hexcovery-agent/hexcovery-agent-smart.conf /etc/systemd/system/hexcovery-agent.service.d/10-smart.conf
  fi

  as_root systemctl daemon-reload
  as_root systemctl enable hexcovery-agent.service
  as_root systemctl restart hexcovery-agent.service

  echo "hexcovery-agent installed and started. Logs: journalctl -u hexcovery-agent -f"
  if [ "$FAMILY" = "deb" ]; then
    echo "Upgrades come with the system's: apt upgrade."
  else
    echo "Upgrades come with the system's: dnf upgrade."
  fi
}

main "$@"
