#!/bin/sh
# Emit THIRD_PARTY_NOTICES on stdout: every dependency compiled into the agent,
# with its license reproduced in full and its NOTICE appended where it has one.
#
# Why a file and not just our own LICENSE: BSD-3-Clause clause 2 and the MIT and
# ISC texts require the copyright notice to travel with a **binary**
# redistribution, and Apache-2.0 §4(d) asks for the contents of a dependency's
# NOTICE to be propagated. Those obligations attach to the tarball, the packages
# and the image we publish, whatever our own code is licensed under.
#
# The output must be byte-stable: `make notices-check` fails the build when the
# committed file no longer matches go.mod, so any nondeterminism here becomes a
# red build for no reason. go-licenses is pinned for the same reason.
set -eu

TEMPLATE=$(mktemp)
REPORT=$(mktemp)
trap 'rm -f "$TEMPLATE" "$REPORT"' EXIT
printf '{{range .}}{{.Name}}\t{{.Version}}\t{{.LicenseName}}\t{{.LicensePath}}\n{{end}}' > "$TEMPLATE"

# `go install` puts it in GOBIN, which is not always on PATH.
GO_LICENSES=$(command -v go-licenses || echo "$(go env GOBIN)/go-licenses")
[ -x "$GO_LICENSES" ] || GO_LICENSES="$(go env GOPATH)/bin/go-licenses"

printf 'THIRD-PARTY SOFTWARE NOTICES\n\n'
printf 'The hexcovery-agent binary contains the third-party software listed below.\n'
printf 'Each component appears with its license reproduced in full, and with the\n'
printf "contents of its NOTICE file where the project ships one.\n"
printf '\n'
printf 'Generated from go.mod by scripts/gen-notices.sh — do not edit by hand.\n\n'

# stderr is dropped because go-licenses narrates every package it cannot
# classify; that also hides it failing outright, so the report is written to a
# file and checked. Emitting an empty notices file is the dangerous outcome
# here: it claims we bundle nothing, and `make notices` would happily commit it.
if ! "$GO_LICENSES" report ./... --template "$TEMPLATE" 2>/dev/null > "$REPORT" || [ ! -s "$REPORT" ]; then
	echo "gen-notices: go-licenses produced no report — run 'make install-tools'" >&2
	exit 1
fi

# go-licenses reports modules only: the standard library and the runtime, which
# every Go binary contains, are Go's own.
printf '================================================================================\n'
printf 'Go standard library and runtime\nBSD-3-Clause\n'
printf '================================================================================\n\n'
cat "$(go env GOROOT)/LICENSE"
printf '\n'

# Our own modules carry no third-party obligation. A package with no license path
# is ours too: go-licenses cannot classify the module it runs in.
while IFS="$(printf '\t')" read -r name version license path; do
	[ -n "$path" ] || continue
	case "$name" in github.com/hexcovery/*) continue ;; esac

	printf '================================================================================\n'
	printf '%s %s\n%s\n' "$name" "$version" "$license"
	printf '================================================================================\n\n'
	cat "$path"
	printf '\n'

	dir=$(dirname "$path")
	for notice in NOTICE NOTICE.txt NOTICE.md; do
		if [ -f "$dir/$notice" ]; then
			printf -- '--- %s NOTICE ---\n\n' "$name"
			cat "$dir/$notice"
			printf '\n'
		fi
	done
done < "$REPORT"
