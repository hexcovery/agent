# Builds the image from source: docker build -t hexcovery-agent .
# The published image is built from the same bases by Dockerfile.goreleaser.
#
# Base images carry their digest as well as their tag: a tag moves under us and
# the image changes with nothing in git to say so. Dependabot rewrites both
# (.github/dependabot.yml) — the pin is only safe because it does.
FROM golang:1.27-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS builder

WORKDIR /build

COPY go.mod go.sum ./
RUN go mod download

COPY . .

# VERSION is what `hexcovery-agent -version` and the host metrics report.
#
# -trimpath: without it the binary carries the absolute paths of the machine
# that built it, and two builds of the same commit never match.
ARG VERSION=dev
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath \
    -ldflags="-s -w -X main.Version=${VERSION}" \
    -o /hexcovery-agent \
    ./cmd/agent

# distroless/static:nonroot already ships CA certificates and zoneinfo.
FROM gcr.io/distroless/static:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5

COPY --from=builder /hexcovery-agent /usr/local/bin/hexcovery-agent

# An image is a binary redistribution like any other: our license and the
# attribution our dependencies require travel with it.
COPY LICENSE NOTICE THIRD_PARTY_NOTICES /usr/share/doc/hexcovery-agent/

# Numeric, not `nonroot`: Kubernetes' runAsNonRoot check cannot resolve a name
# against the image's passwd file, so a named user leaves the guarantee to
# whoever deploys it.
USER 65532:65532

ENTRYPOINT ["/usr/local/bin/hexcovery-agent"]
