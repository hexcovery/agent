#!/bin/sh
# Publish the .deb and .rpm files of a dist directory to the signed APT and RPM
# repositories served at download.hexcovery.com/apt and /rpm.
#
#   publish-repo.sh <stable|edge> <dist dir> <destination>
#
# destination: s3://<bucket> (aws CLI, endpoint from S3_ENDPOINT), or a local
# directory — what packaging/e2e.sh uses.
# Env: PKG_SIGNING_KEY (the armored secret signing key), PKG_SIGNING_PASSPHRASE,
#      PKG_PUBLIC_KEY (default: hexcovery-packages.asc beside this script; during a
#      key rotation it holds the old key and the new one),
#      PKG_RESET_SUITE=<suite> to start that suite from nothing: its first publish,
#      and after a key revocation.
# Needs: gpg, dpkg-deb, apt-ftparchive (apt-utils), createrepo_c, rpm + rpmsign,
# python3, and aws or rsync.
#
# The bucket is never trusted. What is already published is known only through
# the previous signed indexes, verified against the public key committed in git:
# a suite is the packages that index lists plus the new build, and anything else
# found in the bucket — a planted file, the debris of an interrupted run — is
# neither indexed nor signed. Pushes go packages first and signed roots
# (InRelease, repomd.xml) last. stable keeps every version; edge indexes only
# the newest build and keeps the one before it, for clients mid-download.
set -eu

HERE=$(cd "$(dirname "$0")" && pwd)
fail() { echo "publish-repo: $*" >&2; exit 1; }

[ $# -eq 3 ] || fail "usage: publish-repo.sh <stable|edge> <dist dir> <destination>"
SUITE=$1
DIST=$2
DEST=$3
case "$SUITE" in
  stable|edge) ;;
  *) fail "suite must be stable or edge, got '$SUITE'" ;;
esac
PUBLIC_KEY=${PKG_PUBLIC_KEY:-$HERE/hexcovery-packages.asc}
[ -f "$PUBLIC_KEY" ] || fail "no public key at $PUBLIC_KEY — the package-signing public key must be committed there"
[ -n "${PKG_SIGNING_KEY:-}" ] || fail "PKG_SIGNING_KEY is empty — the repositories cannot be published unsigned"
RESET=no
[ "${PKG_RESET_SUITE:-}" = "$SUITE" ] && RESET=yes

set -- "$DIST"/*.deb
[ -e "$1" ] || fail "no .deb in $DIST"
VERSION=$(dpkg-deb -f "$1" Version)

WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT
REPO="$WORK/repo"
mkdir -p "$REPO"

# One keyring: the committed public keys (the anchor every verification uses)
# and the signing key, which must be one of them.
export GNUPGHOME="$WORK/gnupg"
mkdir -m 0700 "$GNUPGHOME"
primary_fprs() { gpg --batch --with-colons --import-options show-only --import | awk -F: '$1 == "pub" || $1 == "sec" { want = 1; next } $1 == "fpr" && want { print $10; want = 0 }'; }
SIGNER_FPRS=$(printf '%s\n' "$PKG_SIGNING_KEY" | primary_fprs)
[ "$(printf '%s\n' "$SIGNER_FPRS" | grep -c .)" = 1 ] \
  || fail "PKG_SIGNING_KEY must hold exactly one secret key, it holds $(printf '%s\n' "$SIGNER_FPRS" | grep -c .)"
SIGN_FPR=$SIGNER_FPRS
primary_fprs < "$PUBLIC_KEY" | grep -qx "$SIGN_FPR" \
  || fail "PKG_SIGNING_KEY ($SIGN_FPR) is not one of the keys in $PUBLIC_KEY — commit its public key there first"
gpg --batch --quiet --import "$PUBLIC_KEY"
printf '%s\n' "$PKG_SIGNING_KEY" | gpg --batch --quiet --import
printf '%s' "${PKG_SIGNING_PASSPHRASE:-}" > "$WORK/passphrase"
# The key ID rpm prints is the signing key's; an RPM signed by any other key is
# signed again with it.
SIGN_KEYID=$(printf '%s' "$SIGN_FPR" | tail -c 16 | tr 'A-F' 'a-f')
rpm --dbpath "$WORK/rpmdb" --initdb
rpmkeys --dbpath "$WORK/rpmdb" --import "$PUBLIC_KEY"

sign() {
  gpg --batch --yes --quiet --pinentry-mode loopback --passphrase-file "$WORK/passphrase" \
    --local-user "$SIGN_FPR!" --digest-algo SHA512 "$@"
}
# verified <gpg verify/decrypt args...>: a good signature by a key that is not
# revoked. gpg exits 0 on a revoked key's signature, and a key is revoked
# because what it signed can no longer be trusted.
verified() {
  gpg --batch --status-fd 3 "$@" 3>"$WORK/gpg-status" 2>/dev/null || return 1
  grep -q '^\[GNUPG:\] VALIDSIG ' "$WORK/gpg-status" \
    && ! grep -Eq '^\[GNUPG:\] (REVKEYSIG|EXPKEYSIG|KEYREVOKED|KEYEXPIRED) ' "$WORK/gpg-status"
}
# A plain --checksig passes a package with no signature at all (its digests are
# fine): _pkgverify_level all makes the signature mandatory.
rpm_signed_by_anchor() {
  rpmkeys --dbpath "$WORK/rpmdb" --define '_pkgverify_level all' --checksig "$1" >/dev/null 2>&1
}
# rpm prints the signer's key ID in 8 or 16 hex digits depending on its version.
signed_by_signing_key() {
  signer=$(rpm --dbpath "$WORK/rpmdb" -qp --qf '%{RSAHEADER:pgpsig}' "$1" 2>/dev/null | sed -n 's/.*Key ID \([0-9a-fA-F]*\).*/\1/p' | tr 'A-F' 'a-f')
  [ -n "$signer" ] && case "$SIGN_KEYID" in *"$signer") return 0 ;; *) return 1 ;; esac
}
sign_rpm() {
  rpmsign --addsign \
    --define "_gpg_path $GNUPGHOME" \
    --define "_gpg_name $SIGN_FPR!" \
    --define "_gpg_sign_cmd_extra_args --pinentry-mode loopback --passphrase-file $WORK/passphrase" \
    "$1" >/dev/null
  if ! rpm_signed_by_anchor "$1" || ! signed_by_signing_key "$1"; then
    fail "$1 is not signed by the signing key after rpmsign"
  fi
}

refuse() {
  fail "$* — the published index does not match what we signed; find out what wrote to the bucket before publishing"
}

is_s3() { case "$DEST" in s3://*) return 0 ;; *) return 1 ;; esac; }

pull() {
  mkdir -p "$REPO/$1"
  if is_s3; then
    aws s3 sync "$DEST/$1/" "$REPO/$1/" --endpoint-url "$S3_ENDPOINT" --only-show-errors
  elif [ -d "$DEST/$1" ]; then
    rsync -a "$DEST/$1/" "$REPO/$1/"
  fi
}

# push <relative dir> [--exclude <name>]... [--delete]
push() {
  push_path=$1
  shift
  if is_s3; then
    aws s3 sync "$REPO/$push_path/" "$DEST/$push_path/" --endpoint-url "$S3_ENDPOINT" --only-show-errors "$@"
  else
    mkdir -p "$DEST/$push_path"
    rsync -a "$@" "$REPO/$push_path/" "$DEST/$push_path/"
  fi
}

push_file() {
  if is_s3; then
    aws s3 cp "$REPO/$1" "$DEST/$1" --endpoint-url "$S3_ENDPOINT" --only-show-errors
  else
    mkdir -p "$(dirname "$DEST/$1")"
    cp "$REPO/$1" "$DEST/$1"
  fi
}

# Edge keeps the build being published and the one the previous index named;
# every other version directory under the destination's pool goes, whatever
# put it there.
prune_edge_pool() { # prune_edge_pool <relative pool dir> <previous version or empty>
  [ "$SUITE" = "edge" ] || return 0
  if is_s3; then
    aws s3 ls "$DEST/$1/" --endpoint-url "$S3_ENDPOINT" | awk '$1 == "PRE" { sub("/$", "", $2); print $2 }'
  elif [ -d "$DEST/$1" ]; then
    find "$DEST/$1" -mindepth 1 -maxdepth 1 -exec basename {} \;
  fi | while read -r dir; do
    [ "$dir" = "$VERSION" ] || [ "$dir" = "$2" ] && continue
    if is_s3; then
      aws s3 rm "$DEST/$1/$dir/" --recursive --endpoint-url "$S3_ENDPOINT" --only-show-errors
    else
      rm -rf "${DEST:?}/$1/$dir"
    fi
  done
}

# Lines " <hash> <size> <path>" of one section of a Release file.
release_hashes() { # release_hashes <file> <section> → "<hash> <path>"
  awk -v section="$2:" '$0 == section { on = 1; next } /^[^ ]/ { on = 0 } on { print $1, $3 }' "$1"
}

publish_apt() {
  dists_rel="apt/dists/$SUITE"
  dists="$REPO/$dists_rel"
  pull "$dists_rel"
  : > "$WORK/apt-keep"
  for arch in amd64 arm64; do : > "$WORK/known-$arch"; done

  if [ "$RESET" = "yes" ]; then
    echo "publish-repo: PKG_RESET_SUITE=$SUITE — apt $SUITE starts from this build alone"
  elif [ ! -f "$dists/InRelease" ]; then
    # Read as "nothing published yet", a pull that came back empty would
    # re-sign the suite with this build alone and drop every earlier version.
    fail "no $dists_rel/InRelease at $DEST — if this is the suite's first publish, run it with PKG_RESET_SUITE=$SUITE; otherwise find out why the index is not there"
  else
    verified --output "$WORK/Release.old" --decrypt "$dists/InRelease" \
      || refuse "$dists_rel/InRelease does not verify against $PUBLIC_KEY, or its key is revoked (then: PKG_RESET_SUITE)"
    # One key signs both suites: an index swapped in from the other one would
    # verify, and be merged and signed again as this suite.
    grep -qx "Suite: $SUITE" "$WORK/Release.old" \
      || refuse "$dists_rel/InRelease is signed, but for suite '$(sed -n 's/^Suite: //p' "$WORK/Release.old")', not $SUITE"
    awk '/^ / { print $1 }' "$WORK/Release.old" > "$WORK/apt-keep"
    for arch in amd64 arm64; do
      sum=$(release_hashes "$WORK/Release.old" SHA256 | awk -v p="main/binary-$arch/Packages" '$2 == p { print $1 }')
      [ -n "$sum" ] || refuse "$dists_rel/InRelease names no main/binary-$arch/Packages"
      # Read through by-hash: the plain Packages may already be a newer run's,
      # while the file a signed InRelease names by hash never changes.
      known="$dists/main/binary-$arch/by-hash/SHA256/$sum"
      [ -f "$known" ] && [ "$(sha256sum "$known" | cut -d' ' -f1)" = "$sum" ] \
        || refuse "$dists_rel/main/binary-$arch/by-hash/SHA256/$sum, which InRelease names, is missing or altered"
      cp "$known" "$WORK/known-$arch"
    done
  fi

  pool="pool/$SUITE/$VERSION"
  if [ "$SUITE" = "stable" ] && grep -q "^Filename: $pool/" "$WORK"/known-*; then
    echo "publish-repo: $VERSION is already in apt stable (a re-run): keeping the published packages"
    for arch in amd64 arm64; do : > "$WORK/new-$arch"; done
  else
    rm -rf "${REPO:?}/apt/$pool"
    mkdir -p "$REPO/apt/$pool"
    cp "$DIST"/*.deb "$REPO/apt/$pool/"
    for arch in amd64 arm64; do
      (cd "$REPO/apt" && apt-ftparchive --arch "$arch" packages "$pool") > "$WORK/new-$arch"
    done
  fi

  for arch in amd64 arm64; do
    out="$dists/main/binary-$arch"
    mkdir -p "$out"
    if [ "$SUITE" = "stable" ]; then
      { cat "$WORK/known-$arch"; echo; cat "$WORK/new-$arch"; } > "$WORK/merged-$arch"
    else
      cp "$WORK/new-$arch" "$WORK/merged-$arch"
    fi
    # One blank line between stanzas, none leading.
    awk 'NF { print; blank = 0; next } !blank { print; blank = 1 }' blank=1 "$WORK/merged-$arch" > "$out/Packages"
    gzip -9 -n -k -f "$out/Packages"
  done

  # By-hash: a client holding the previous InRelease still finds the Packages
  # files it names, so republishing never produces a hash-sum mismatch.
  (cd "$dists" && apt-ftparchive \
    -o APT::FTPArchive::Release::Origin=Hexcovery \
    -o APT::FTPArchive::Release::Label=Hexcovery \
    -o APT::FTPArchive::Release::Suite="$SUITE" \
    -o APT::FTPArchive::Release::Codename="$SUITE" \
    -o APT::FTPArchive::Release::Architectures="amd64 arm64" \
    -o APT::FTPArchive::Release::Components=main \
    -o APT::FTPArchive::DoByHash=true \
    release . > "$WORK/Release")
  mv "$WORK/Release" "$dists/Release"
  sign --clearsign -o "$dists/InRelease" "$dists/Release"
  sign --detach-sign --armor -o "$dists/Release.gpg" "$dists/Release"

  # By-hash files of the new and the previous Release stay, the rest goes.
  awk '/^ / { print $1 }' "$dists/Release" >> "$WORK/apt-keep"
  find "$dists/main" -path '*/by-hash/*' -type f | while read -r f; do
    grep -qx "$(basename "$f")" "$WORK/apt-keep" || rm -f "$f"
  done

  previous=$(sed -n "s|^Filename: pool/$SUITE/\([^/]*\)/.*|\1|p" "$WORK"/known-* | sort -u | tail -n 1)
  [ -d "$REPO/apt/$pool" ] && push "apt/$pool"
  push "$dists_rel/main" --delete
  push_file "$dists_rel/Release"
  push_file "$dists_rel/Release.gpg"
  push_file "$dists_rel/InRelease"
  prune_edge_pool "apt/pool/edge" "$previous"
}

publish_rpm_arch() { # publish_rpm_arch <x86_64|aarch64>
  arch=$1
  rel="rpm/$SUITE/$arch"
  repo="$REPO/$rel"
  pull "$rel"
  : > "$WORK/rpm-known"

  if [ "$RESET" = "yes" ]; then
    echo "publish-repo: PKG_RESET_SUITE=$SUITE — rpm $SUITE/$arch starts from this build alone"
  elif [ ! -f "$repo/repodata/repomd.xml" ]; then
    fail "no $rel/repodata/repomd.xml at $DEST — if this is the suite's first publish, run it with PKG_RESET_SUITE=$SUITE; otherwise find out why the index is not there"
  else
    verified --verify "$repo/repodata/repomd.xml.asc" "$repo/repodata/repomd.xml" \
      || refuse "$rel/repodata/repomd.xml does not verify against $PUBLIC_KEY, or its key is revoked (then: PKG_RESET_SUITE)"
    python3 -I "$HERE/rpm-index.py" "$repo" > "$WORK/rpm-known" \
      || refuse "$rel/repodata does not hold the metadata repomd.xml signs"
    while read -r sum location; do
      [ -f "$repo/$location" ] && [ "$(sha256sum "$repo/$location" | cut -d' ' -f1)" = "$sum" ] \
        || refuse "$rel/$location, which the signed metadata lists, is missing or altered"
    done < "$WORK/rpm-known"
    # One key signs both suites: edge metadata swapped in over stable would
    # verify, and its builds be signed again as stable.
    if [ "$SUITE" = "stable" ] && grep -q '\.edge\.' "$WORK/rpm-known"; then
      refuse "$rel/repodata is signed, but lists edge builds"
    fi
  fi

  : > "$WORK/pkglist"
  if [ "$SUITE" = "stable" ]; then
    # Verified packages only. One signed by a retired key is signed again, as
    # a new file: the published one stays as the current index names it, so a
    # run interrupted before the new index goes up leaves nothing broken.
    while read -r sum location; do
      if ! signed_by_signing_key "$repo/$location"; then
        version_dir=$(printf '%s\n' "$location" | cut -d/ -f1-2)
        resigned="$version_dir/$SIGN_KEYID/$(basename "$location")"
        mkdir -p "$repo/$version_dir/$SIGN_KEYID"
        cp "$repo/$location" "$repo/$resigned"
        sign_rpm "$repo/$resigned"
        echo "publish-repo: $rel/$location signed again with the current key, as $resigned"
        location=$resigned
      fi
      echo "$location" >> "$WORK/pkglist"
    done < "$WORK/rpm-known"
  fi

  pool="pool/$VERSION"
  if [ "$SUITE" = "stable" ] && grep -q "^$pool/" "$WORK/pkglist"; then
    echo "publish-repo: $VERSION is already in rpm stable/$arch (a re-run): keeping the published packages"
  else
    rm -rf "${repo:?}/$pool"
    mkdir -p "$repo/$pool"
    found=0
    for rpm_file in "$DIST"/*."$arch".rpm; do
      [ -e "$rpm_file" ] || continue
      cp "$rpm_file" "$repo/$pool/"
      sign_rpm "$repo/$pool/$(basename "$rpm_file")"
      echo "$pool/$(basename "$rpm_file")" >> "$WORK/pkglist"
      found=1
    done
    [ "$found" = 1 ] || fail "no $arch .rpm in $DIST"
  fi

  # gz, not zstd: EL8's dnf cannot read zstd-compressed metadata. No --update:
  # nothing of the pulled metadata is reused, only the verified packages.
  createrepo_c --quiet --general-compress-type gz --retain-old-md 1 --pkglist "$WORK/pkglist" "$repo"
  sign --detach-sign --armor -o "$repo/repodata/repomd.xml.asc" "$repo/repodata/repomd.xml"

  previous=$(sed -n 's|^[^ ]* pool/\([^/]*\)/.*|\1|p' "$WORK/rpm-known" | sort -u | tail -n 1)
  # Sync: unchanged packages are not uploaded again, re-signed ones are.
  push "$rel/pool"
  push "$rel/repodata" --exclude repomd.xml --exclude repomd.xml.asc
  push_file "$rel/repodata/repomd.xml.asc"
  push_file "$rel/repodata/repomd.xml"
  push "$rel/repodata" --delete
  prune_edge_pool "$rel/pool" "$previous"
}

publish_apt
publish_rpm_arch x86_64
publish_rpm_arch aarch64

cp "$PUBLIC_KEY" "$REPO/gpg.key"
push_file gpg.key

echo "publish-repo: $SUITE $VERSION published to $DEST"
