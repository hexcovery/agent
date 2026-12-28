#!/bin/sh
# End-to-end test of the packages, the repositories and the installer, on real
# distributions.
#
#   deploy/packaging/e2e.sh        (make package-e2e; needs goreleaser, gpg and docker)
#
# 1. Builds three snapshots (two releases and an edge build) and publishes them
#    with publish-repo.sh, signed with a throwaway key, into a local directory.
# 2. Damages copies of that directory the ways a bucket can be damaged and
#    checks that the publisher refuses, or does not sign, what it did not sign.
# 3. Rotates to a new signing key, then revokes it.
# 4. In one container per supported distribution adds the repository the way
#    the docs say and walks install → upgrade → downgrade → remove → reinstall →
#    purge, then moves to the rotated repository the way a customer's host does
#    after a key rotation (e2e-client.sh).
# 5. Serves the repository over https as download.hexcovery.com and runs
#    install.sh against it (e2e-install.sh), then once more on a container
#    booted with systemd, where the service really starts and restarts.
set -eu

HERE=$(cd "$(dirname "$0")" && pwd)
AGENT=$(cd "$HERE/../.." && pwd)
DISTROS="debian:12 debian:13 ubuntu:22.04 ubuntu:24.04 rockylinux/rockylinux:8 rockylinux/rockylinux:9 amazonlinux:2023"
INSTALL_DISTROS="debian:13 rockylinux/rockylinux:9"
EDGE=1.0.1.edge.20261224101500.3f9c2a1b7d4e
PASSPHRASE=e2e-throwaway
NET=hexcovery-e2e-$$

# Clients run this many at a time: dnf's dependency solving saturates a CPU each.
JOBS=${E2E_JOBS:-3}

fail() { echo "e2e: $*" >&2; exit 1; }
case $JOBS in
  '' | *[!0-9]* | 0) fail "E2E_JOBS must be a whole number of clients to run at a time, 1 or more (got '$JOBS')" ;;
esac
# Each step says how long the previous one took, so the slow part is in the log.
STARTED=$(date +%s)
STEP_AT=
step() {
  now=$(date +%s)
  [ -z "$STEP_AT" ] || echo "    ($((now - STEP_AT))s)"
  STEP_AT=$now
  echo "==> $* [at $((now - STARTED))s]"
}

WORK=$(mktemp -d)
# mktemp makes it 0700; the clients mount it whole and apt reads file: sources as _apt.
chmod 0755 "$WORK"
cleanup() {
  docker rm -f "$NET-www" "$NET-systemd" >/dev/null 2>&1 || true
  docker network rm "$NET" >/dev/null 2>&1 || true
  rm -rf "$WORK"
}
trap cleanup EXIT

# --- keys -------------------------------------------------------------------
step "throwaway signing key: one primary that signs, like the real one"
KEYS="$WORK/keys"
mkdir -m 0700 "$KEYS"
kgpg() { gpg --homedir "$KEYS" --batch --quiet --pinentry-mode loopback --passphrase "$PASSPHRASE" "$@"; }
# new_key: generates a key, prints its fingerprint. The real user ID on
# throwaway material: install.sh finds the key rpm imported by it.
new_key() {
  kgpg --yes --quick-generate-key "Hexcovery Package Signing <security@hexcovery.com>" rsa4096 sign,cert never
  kgpg --with-colons --list-keys | awk -F: '$1 == "fpr" { last = $10 } END { print last }'
}
# export_keys <name> <signing fpr> <public fpr...>: what CI holds and what is committed.
export_keys() {
  name=$1 signer=$2
  shift 2
  kgpg --armor --export-secret-keys "$signer" > "$WORK/$name-secret.asc"
  kgpg --armor --export "$@" > "$WORK/$name-public.asc"
}
FPR1=$(new_key)
export_keys first "$FPR1" "$FPR1"
cp "$WORK/first-public.asc" "$WORK/gpg.key"

# --- builds -----------------------------------------------------------------
# build <version> <out dir> [extra --skip]: the release's own goreleaser run.
# Only 1.0.1 is built whole, as a release is; the other two need their packages
# alone, and only their version number differs.
build() {
  step "goreleaser snapshot $1"
  (cd "$AGENT" && env EDGE_PACKAGE_VERSION="$1" AGENT_REPORTED_VERSION="$1" \
     goreleaser release --snapshot --clean --skip="docker,sign,sbom${3:+,$3}" >"$WORK/goreleaser.log" 2>&1) \
    || { cat "$WORK/goreleaser.log"; fail "goreleaser snapshot $1 failed"; }
  mkdir -p "$2"
  cp "$AGENT"/dist/*.deb "$AGENT"/dist/*.rpm "$2/"
}
build 1.0.0 "$WORK/v1" archive
build "$EDGE" "$WORK/v3" archive
build 1.0.1 "$WORK/v2"

step "publisher image (debian:13 + apt-utils, createrepo-c, rpm, gpg, rsync, python3)"
docker build -q -t hexcovery-e2e-publisher - >/dev/null <<'EOF'
FROM debian:13
RUN apt-get update -qq && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq apt-utils createrepo-c rpm gpg rsync python3 >/dev/null
EOF
# The publisher is the one container writing into $WORK: it runs as the caller,
# or on Linux what it writes is root's, and this script can neither change nor
# remove it (Docker Desktop maps ownership, so a Mac never shows this).
AS_CALLER="--user=$(id -u):$(id -g)"
in_publisher() { docker run --rm "$AS_CALLER" -e HOME=/tmp -v "$HERE:/packaging:ro" -v "$WORK:/work" hexcovery-e2e-publisher "$@"; }

step "both architectures are packaged as such"
# shellcheck disable=SC2016 # expanded inside the publisher container, on purpose
in_publisher sh -c '
  [ "$(dpkg-deb -f /work/v2/hexcovery-agent_1.0.1_arm64.deb Architecture)" = arm64 ] &&
  [ "$(dpkg-deb -f /work/v2/hexcovery-agent_1.0.1_amd64.deb Architecture)" = amd64 ] &&
  [ "$(rpm --dbpath /tmp/rpmdb -qp --qf %{ARCH} /work/v2/hexcovery-agent-1.0.1-1.aarch64.rpm)" = aarch64 ] &&
  [ "$(rpm --dbpath /tmp/rpmdb -qp --qf %{ARCH} /work/v2/hexcovery-agent-1.0.1-1.x86_64.rpm)" = x86_64 ]' \
  || fail "a package does not carry the architecture its name says"

# publish <suite> <dist dir> [destination dir] [key name] [extra docker args...]
publish() {
  suite=$1 dist=$2 dest=${3:-www} key=${4:-first}
  if [ $# -ge 4 ]; then shift 4; else shift $#; fi
  step "publish-repo.sh $suite $(basename "$dist") → $dest"
  docker run --rm "$AS_CALLER" -e HOME=/tmp -v "$HERE:/packaging:ro" -v "$WORK:/work" \
    -e PKG_SIGNING_KEY="$(cat "$WORK/$key-secret.asc")" -e PKG_SIGNING_PASSPHRASE="$PASSPHRASE" \
    -e PKG_PUBLIC_KEY="/work/$key-public.asc" "$@" \
    hexcovery-e2e-publisher sh /packaging/publish-repo.sh "$suite" "/work/$(basename "$dist")" "/work/$dest"
}
# refused <reason> <publish args...>: the publish fails, and says why.
refused() {
  reason=$1
  shift
  if publish "$@" > "$WORK/refusal.log" 2>&1; then
    cat "$WORK/refusal.log"
    fail "publish $* was not refused ($reason expected)"
  fi
  grep -q "$reason" "$WORK/refusal.log" || { cat "$WORK/refusal.log"; fail "publish $* failed, but not with: $reason"; }
  echo "  ok: refused — $reason"
}
snapshot() { rm -rf "${WORK:?}/$2"; cp -R "$WORK/$1" "$WORK/$2"; }
packages() { echo "$WORK/$1/apt/dists/$2/main/binary-amd64/Packages"; }
# The primary repomd.xml names (createrepo keeps an older one beside it). gzip -dc,
# not zcat: macOS's zcat looks for .Z files, and an empty output would pass every
# "is not indexed" check.
rpm_primary() {
  repodata="$WORK/$1/rpm/$2/x86_64/repodata"
  primary=$(sed -n 's/.*href="repodata\/\([^"]*-primary\.xml\.gz\)".*/\1/p' "$repodata/repomd.xml")
  [ -n "$primary" ] || fail "$repodata/repomd.xml names no primary metadata"
  gzip -dc "$repodata/$primary"
}
# lists <dir> <suite> <version>: the suite's amd64 Packages names that version.
lists() { grep -q "^Version: $3\$" "$(packages "$1" "$2")"; }

# --- publishing ---------------------------------------------------------------
refused "if this is the suite's first publish, run it with PKG_RESET_SUITE=stable" stable "$WORK/v1"
publish stable "$WORK/v1" www first -e PKG_RESET_SUITE=stable
snapshot www after-v1
publish stable "$WORK/v2"
publish stable "$WORK/v2" || fail "re-running a stable publish of the same version failed"
printf '1.0.1\n' > "$WORK/www/version"
publish edge "$WORK/v1" www first -e PKG_RESET_SUITE=edge
publish edge "$WORK/v2"
mkdir -p "$WORK/www/apt/pool/edge/9.9.9" "$WORK/www/rpm/edge/x86_64/pool/9.9.9"
publish edge "$WORK/v3"

step "stable keeps every version, edge indexes the newest and keeps one before it"
for p in "$WORK"/www/apt/dists/stable/main/binary-*/Packages; do
  grep -q '^Version: 1.0.0$' "$p" || fail "$p lost 1.0.0"
  grep -q '^Version: 1.0.1$' "$p" || fail "$p does not list 1.0.1"
done
for p in "$WORK"/www/apt/dists/edge/main/binary-*/Packages; do
  grep -q "^Version: $EDGE$" "$p" || fail "$p does not list $EDGE"
  [ "$(grep -c '^Version: ' "$p")" = 1 ] || fail "$p lists more than the newest edge build"
done
for pool in apt/pool/edge rpm/edge/x86_64/pool; do
  [ "$(find "$WORK/www/$pool" -mindepth 1 -maxdepth 1 | sort | xargs -n1 basename | tr '\n' ' ')" = "1.0.1 $EDGE " ] \
    || fail "$pool keeps $(ls "$WORK/www/$pool"), not exactly 1.0.1 and $EDGE (9.9.9 and 1.0.0 must be gone)"
done
echo "  ok: edge prunes to two builds, planted directory included"

# --- what the bucket holds is never trusted -------------------------------------
step "the publisher never signs what it did not sign"
snapshot www t
for deb in "$WORK"/t/apt/pool/stable/1.0.0/*amd64.deb; do printf 'x' >> "$deb"; done
cp "$WORK"/v1/*amd64.deb "$WORK/t/apt/pool/stable/planted.deb"
before=$(grep -A20 'Filename: pool/stable/1.0.0/hexcovery-agent_1.0.0_amd64.deb' "$(packages www stable)" | sed -n 's/^SHA256: //p' | head -n 1)
publish stable "$WORK/v2" t > /dev/null
after=$(grep -A20 'Filename: pool/stable/1.0.0/hexcovery-agent_1.0.0_amd64.deb' "$(packages t stable)" | sed -n 's/^SHA256: //p' | head -n 1)
[ -n "$before" ] && [ "$before" = "$after" ] || fail "an altered .deb in the pool changed its signed hash ($before → $after)"
! grep -q planted "$(packages t stable)" || fail "a .deb no index listed was indexed"
echo "  ok: an altered pool .deb keeps its signed hash; an unlisted .deb is not indexed"

snapshot www t
cp "$WORK/www/rpm/edge/x86_64/pool/$EDGE"/*.rpm "$WORK/t/rpm/stable/x86_64/pool/1.0.0/"
cp "$WORK"/v1/*.x86_64.rpm "$WORK/t/rpm/stable/x86_64/planted.x86_64.rpm"
publish stable "$WORK/v2" t > /dev/null
rpm_primary t stable | grep -q 'ver="1.0.1"' || fail "the stable primary metadata does not list 1.0.1"
! rpm_primary t stable | grep -q 'edge' || fail "a signed edge RPM placed in the stable pool was indexed"
! rpm_primary t stable | grep -q planted || fail "an RPM outside the pool was indexed"
echo "  ok: a signed edge RPM in stable and an RPM outside the pool are not indexed"

snapshot www t
for f in "$WORK"/t/apt/dists/stable/main/binary-amd64/by-hash/SHA256/*; do echo "Tampered: yes" >> "$f"; done
refused "by-hash/SHA256/.*missing or altered" stable "$WORK/v2" t
snapshot www t
sed -i.bak 's/^Suite: stable$/Suite: tampered/' "$WORK/t/apt/dists/stable/InRelease"
refused "InRelease does not verify" stable "$WORK/v2" t
snapshot www t
printf 'x' >> "$WORK/t/rpm/stable/x86_64/pool/1.0.0/hexcovery-agent-1.0.0-1.x86_64.rpm"
refused "which the signed metadata lists, is missing or altered" stable "$WORK/v2" t
snapshot www t
for f in "$WORK"/t/rpm/stable/x86_64/repodata/*-primary.xml.gz; do printf 'x' >> "$f"; done
refused "does not hold the metadata repomd.xml signs" stable "$WORK/v2" t

step "one key signs both suites: edge served as stable is refused"
snapshot www t
rm -rf "$WORK/t/apt/dists/stable"
cp -R "$WORK/www/apt/dists/edge" "$WORK/t/apt/dists/stable"
refused "is signed, but for suite 'edge', not stable" stable "$WORK/v2" t
snapshot www t
rm -rf "$WORK/t/rpm/stable/x86_64"
cp -R "$WORK/www/rpm/edge/x86_64" "$WORK/t/rpm/stable/x86_64"
refused "is signed, but lists edge builds" stable "$WORK/v2" t

step "a suite whose index is gone is never re-signed from nothing"
snapshot www t
rm -rf "$WORK/t/apt/dists/stable"
refused "if this is the suite's first publish" stable "$WORK/v2" t
snapshot www t
rm -rf "$WORK/t/rpm/stable/x86_64/repodata"
refused "if this is the suite's first publish" stable "$WORK/v2" t

step "a run interrupted after the packages and before InRelease does not wedge the suite"
snapshot after-v1 t
mkdir -p "$WORK/t/apt/pool/stable/1.0.1"
cp "$WORK"/v2/*.deb "$WORK/t/apt/pool/stable/1.0.1/"
echo garbage > "$WORK/t/apt/dists/stable/main/binary-amd64/Packages"
cp "$WORK"/v2/*.x86_64.rpm "$WORK/t/rpm/stable/x86_64/pool/"
publish stable "$WORK/v2" t > /dev/null || fail "the re-run after an interrupted publish was refused"
if ! lists t stable 1.0.0 || ! lists t stable 1.0.1; then
  fail "the re-run after an interrupted publish does not list both versions"
fi
echo "  ok: the re-run publishes, both versions listed"

# --- key rotation and revocation --------------------------------------------------
step "rotating to a new key: both are committed, old RPMs are signed again beside the originals"
FPR2=$(new_key)
export_keys second "$FPR2" "$FPR1" "$FPR2"
refused "is not one of the keys in" stable "$WORK/v2" www second -e PKG_PUBLIC_KEY=/work/first-public.asc
snapshot www rotated
publish stable "$WORK/v2" rotated second > "$WORK/rotation.log" || { cat "$WORK/rotation.log"; fail "publishing with the new key failed"; }
grep -q "signed again with the current key" "$WORK/rotation.log" || fail "the RPMs signed by the old key were not signed again"
cmp -s "$WORK/rotated/gpg.key" "$WORK/second-public.asc" || fail "gpg.key is not the committed public key"
# What the previous index names is untouched, so a run interrupted before the
# new repomd.xml leaves a suite that still verifies.
for rpm_file in "$WORK"/www/rpm/stable/x86_64/pool/*/*.rpm; do
  cmp -s "$rpm_file" "$WORK/rotated/rpm/stable/x86_64/pool/${rpm_file#"$WORK"/www/rpm/stable/x86_64/pool/}" \
    || fail "re-signing rewrote $rpm_file, which the previous index names"
done
publish stable "$WORK/v2" rotated second > /dev/null || fail "a publish after the rotation was refused"
echo "  ok: published with the new key, the published RPMs untouched"

step "a revoked key's indexes are refused, then the suite is reset"
snapshot rotated revoked
# gpg writes a revocation certificate for every key it makes, its first line
# disarmed with a ':' so it cannot be imported by accident.
sed 's/^:-----BEGIN/-----BEGIN/' "$KEYS/openpgp-revocs.d/$FPR2.rev" > "$WORK/revoke.asc"
kgpg --import "$WORK/revoke.asc"
kgpg --with-colons --list-keys "$FPR2" | grep -q '^pub:r:' || fail "could not revoke the key in the test keyring"
FPR3=$(new_key)
export_keys third "$FPR3" "$FPR1" "$FPR2" "$FPR3"
refused "or its key is revoked" stable "$WORK/v2" revoked third
publish stable "$WORK/v2" revoked third -e PKG_RESET_SUITE=stable > /dev/null || fail "PKG_RESET_SUITE did not publish"
if ! lists revoked stable 1.0.1 || lists revoked stable 1.0.0; then
  fail "a reset suite should list the new build alone"
fi
echo "  ok: reset starts the suite from this build"

# --- clients ----------------------------------------------------------------------
# client <n> <distro>: one distribution, its output in its own log, the outcome
# and duration in client-<n>.result. Run in the background, so it never exits.
client() {
  t0=$(date +%s)
  # Read-only: clients run side by side on one repository.
  if docker run --rm -v "$HERE:/packaging:ro" -v "$WORK:/work:ro" -e DEBIAN_FRONTEND=noninteractive \
       -e PUBLISHED_FPR="$FPR1" "$2" \
       sh /packaging/e2e-client.sh /work/www /work/gpg.key /work/rotated /work/second-public.asc /work/third-public.asc \
       > "$WORK/client-$1.log" 2>&1; then
    outcome=ok
  else
    outcome=FAILED
  fi
  echo "$outcome $(($(date +%s) - t0))s $2" > "$WORK/client-$1.result"
}
step "clients, $JOBS at a time: $DISTROS"
n=0
for distro in $DISTROS; do
  n=$((n + 1))
  client "$n" "$distro" &
  [ $((n % JOBS)) != 0 ] || wait
done
wait
failed=
n=0
for distro in $DISTROS; do
  n=$((n + 1))
  if [ -f "$WORK/client-$n.result" ]; then
    echo "  $(cat "$WORK/client-$n.result")"
    grep -q '^ok ' "$WORK/client-$n.result" && continue
  else
    echo "  FAILED (no result) $distro"
  fi
  echo "--- $distro:"
  cat "$WORK/client-$n.log"
  failed="$failed $distro"
done
[ -z "$failed" ] || fail "client failed:$failed"

# --- install.sh over https ------------------------------------------------------------
step "download.hexcovery.com over https, with a throwaway CA"
openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj "/CN=e2e CA" \
  -keyout "$WORK/ca.key" -out "$WORK/ca.crt" 2>/dev/null
openssl req -newkey rsa:2048 -nodes -subj "/CN=download.hexcovery.com" \
  -keyout "$WORK/tls.key" -out "$WORK/tls.csr" 2>/dev/null
printf 'subjectAltName=DNS:download.hexcovery.com\n' > "$WORK/san.ext"
openssl x509 -req -in "$WORK/tls.csr" -CA "$WORK/ca.crt" -CAkey "$WORK/ca.key" -CAcreateserial \
  -days 1 -extfile "$WORK/san.ext" -out "$WORK/tls.crt" 2>/dev/null
# The paths the gateway redirects: /apt and /rpm as they are, /agent → the root.
cat > "$WORK/nginx.conf" <<'EOF'
server {
  listen 443 ssl;
  server_name download.hexcovery.com;
  ssl_certificate /certs/tls.crt;
  ssl_certificate_key /certs/tls.key;
  location /agent/ { alias /srv/www/; }
  location / { root /srv/www; }
}
EOF
mkdir -p "$WORK/certs"
cp "$WORK/tls.crt" "$WORK/tls.key" "$WORK/certs/"
docker network create "$NET" >/dev/null
docker run -d --name "$NET-www" --network "$NET" --network-alias download.hexcovery.com \
  -v "$WORK/www:/srv/www:ro" -v "$WORK/certs:/certs:ro" \
  -v "$WORK/nginx.conf:/etc/nginx/conf.d/default.conf:ro" nginx:alpine >/dev/null
for distro in $INSTALL_DISTROS; do
  step "install.sh: $distro"
  docker run --rm --network "$NET" -v "$HERE:/packaging:ro" -v "$AGENT/deploy/install.sh:/install.sh:ro" \
    -v "$WORK/ca.crt:/ca.crt:ro" "$distro" sh /packaging/e2e-install.sh "$EDGE" \
    || fail "install.sh on $distro failed"
done

step "install.sh on debian:13 booted with systemd: the service runs, upgrades restart it"
docker build -q -t hexcovery-e2e-systemd - >/dev/null <<'EOF'
FROM debian:13
RUN apt-get update -qq && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq systemd systemd-sysv ca-certificates curl procps >/dev/null
CMD ["/sbin/init"]
EOF
docker run -d --name "$NET-systemd" --network "$NET" --privileged --cgroupns=host \
  -v /sys/fs/cgroup:/sys/fs/cgroup:rw -v "$HERE:/packaging:ro" \
  -v "$AGENT/deploy/install.sh:/install.sh:ro" -v "$WORK/ca.crt:/ca.crt:ro" \
  hexcovery-e2e-systemd >/dev/null
# Watched from outside: a `docker exec` during the boot can land in the cgroup
# systemd is dividing, which then gives no unit its memory limit.
for _ in 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19 20; do
  booted=$(docker top "$NET-systemd" | grep systemd-journald || true)
  [ -z "$booted" ] || break
  sleep 1
done
[ -n "$booted" ] || fail "systemd did not start in the container"
docker exec "$NET-systemd" sh /packaging/e2e-systemd.sh "$EDGE" || fail "the systemd run failed"

step "all distributions passed in $(($(date +%s) - STARTED))s"
