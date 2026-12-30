#!/bin/sh
# Does this commit change the packaging since the last published edge build?
#
#   e2e-needed.sh <URL of the edge-commit marker>      prints e2e=true or e2e=false
#
# Edge may break by definition, so its publish runs the package e2e only when
# something the e2e tests changed. The comparison is with the last commit edge
# was published from, not with the previous push: GitHub drops queued runs, and
# a packaging change in a dropped run would otherwise never be tested. Anything
# unknown — no marker, a commit not in this clone — runs the e2e.
# Run from the repository root of a full clone (fetch-depth: 0).
set -eu

# What the e2e exercises. deploy/release_test.go checks that each path exists.
PACKAGING="deploy/packaging deploy/install.sh deploy/systemd .goreleaser.yaml config.example.yaml .github/workflows/edge.yml .github/workflows/release.yml .github/actions/packages-e2e .github/actions/tool"

needed() { echo "e2e-needed: $*" >&2; echo "e2e=true"; exit 0; }

marker=$(mktemp)
trap 'rm -f "$marker"' EXIT
curl -fsS --proto '=https' -o "$marker" "$1" 2>/dev/null || needed "no edge-commit marker at $1"
last=$(head -c 64 "$marker" | tr -cd '0-9a-f')
[ ${#last} = 40 ] || needed "the edge-commit marker does not hold a commit"
git cat-file -e "$last^{commit}" 2>/dev/null || needed "$last, the last published edge commit, is not in this clone"

# shellcheck disable=SC2086 # PACKAGING is a list of paths
if git diff --quiet "$last" HEAD -- $PACKAGING; then
  echo "e2e-needed: the packaging has not changed since $last — the e2e is skipped" >&2
  echo "e2e=false"
else
  needed "the packaging changed since $last"
fi
