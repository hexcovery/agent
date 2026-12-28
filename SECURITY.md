# Security policy

## Reporting a vulnerability

Write to **security@hexcovery.com**, about this repository or any other part of Hexcovery, or use
**Report a vulnerability** in this repository's Security tab. Do not open a public issue for
a vulnerability.

Say which version you ran (`hexcovery-agent -version`), how it was installed (package, tarball,
Helm chart) and how to reproduce it. Please give us the time to release a fix before you disclose
it: we will tell you when it is out.

## Supported versions

The latest release. A fix ships as a new release; older versions are not patched.

## Checking what you download

### Packages

The `.deb` and `.rpm` packages and their repositories at `download.hexcovery.com` are signed by
this key, and `apt` and `dnf` check it for you:

```
Hexcovery Package Signing <security@hexcovery.com>
RSA 4096
Fingerprint: 2FBD 7272 2072 1982 EF3F  9BF2 A481 6F2C F499 8BC8
```

The public key is at `https://download.hexcovery.com/agent/gpg.key`, and in this repository
as `deploy/packaging/hexcovery-packages.asc`. The fingerprint is published here and on
<https://docs.hexcovery.com/data-collection/agent-packages/> and is deliberately not served
beside the key. A new key is announced in both places, beside the current one, before any
package is signed with it.

### Image, chart and tarballs

The container images, the Helm chart and the tarballs' `checksums.txt` are signed with Sigstore
(cosign, keyless): the signature certifies the workflow of this repository that built them, not a
key. With cosign 3 (for the chart, the first command with
`registry.hexcovery.com/hexcovery-agent/charts/agent:<version>`):

```bash
cosign verify registry.hexcovery.com/hexcovery-agent/agent:latest \
  --certificate-identity https://github.com/hexcovery/agent/.github/workflows/release.yml@refs/heads/main \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com

base=https://download.hexcovery.com/agent/latest
curl -fsSLO $base/checksums.txt -O $base/checksums.txt.sigstore.json \
  -O $base/hexcovery-agent_linux_amd64.tar.gz
cosign verify-blob checksums.txt --bundle checksums.txt.sigstore.json \
  --certificate-identity https://github.com/hexcovery/agent/.github/workflows/release.yml@refs/heads/main \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
sha256sum --check --ignore-missing checksums.txt
```

Of a development build (`edge`), the image is signed by `edge.yml` instead of `release.yml`, the
packages by the package key; its tarballs are not signed.
