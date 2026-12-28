"""Check who can pull what, with a client that holds no credentials.

    assert-pullable.py public=<registry>/<repository>:<tag> private=<registry>/<repository>:<tag> ...

Exits 1 when a `public` reference cannot be pulled anonymously, when a
`private` one can, or when the registry's answer does not say.
"""

import json
import re
import sys
import urllib.error
import urllib.parse
import urllib.request

# The image is a multi-platform index, a Helm chart a plain manifest. Asking for
# index types only makes the registry refuse the chart, which reads like "it is
# private".
ACCEPT = ",".join((
    "application/vnd.oci.image.index.v1+json",
    "application/vnd.docker.distribution.manifest.list.v2+json",
    "application/vnd.oci.image.manifest.v1+json",
    "application/vnd.docker.distribution.manifest.v2+json",
))
# What a registry answers for something an anonymous client may not read; some
# say 404 so as not to confirm that it exists.
REFUSED = (401, 403, 404)


def read_manifest(registry, repository, tag, token=None):
    headers = {"Accept": ACCEPT}
    if token:
        headers["Authorization"] = f"Bearer {token}"
    request = urllib.request.Request(f"https://{registry}/v2/{repository}/manifests/{tag}", headers=headers)
    with urllib.request.urlopen(request, timeout=30) as response:
        response.read()


def anonymous_token(challenge, repository):
    # The realm is the registry's to name.
    fields = dict(re.findall(r'(\w+)="([^"]*)"', challenge))
    if not fields.get("realm", "").startswith("https://"):
        raise SystemExit(f"::error::the registry names no https token realm: {challenge!r}")
    query = urllib.parse.urlencode({
        "service": fields.get("service", "registry"),
        "scope": f"repository:{repository}:pull",
    })
    with urllib.request.urlopen(f"{fields['realm']}?{query}", timeout=30) as response:
        body = json.load(response)
    return body.get("token") or body.get("access_token")


def anonymously_pullable(registry, repository, tag):
    try:
        read_manifest(registry, repository, tag)
        return True
    except urllib.error.HTTPError as error:
        if error.code != 401:
            return refused(error)
        challenge = error.headers.get("WWW-Authenticate", "")
    try:
        read_manifest(registry, repository, tag, anonymous_token(challenge, repository))
        return True
    except urllib.error.HTTPError as error:
        return refused(error)


def refused(error):
    """False for a refusal. Anything else, a 500 say, proves nothing either way."""
    if error.code in REFUSED:
        return False
    raise SystemExit(f"::error::the registry answered HTTP {error.code}: cannot tell who can pull what")


def main(arguments):
    failed = False
    for argument in arguments:
        want, _, reference = argument.partition("=")
        registry, _, rest = reference.partition("/")
        repository, _, tag = rest.rpartition(":")
        if want not in ("public", "private") or not (registry and repository and tag):
            raise SystemExit(f"::error::expected public=<registry>/<repository>:<tag> or private=…, got {argument!r}")
        pullable = anonymously_pullable(registry, repository, tag)
        if pullable == (want == "public"):
            print(f"ok: {reference} is {want}")
            continue
        failed = True
        if pullable:
            print(f"::error::{reference} can be pulled by anybody — images that were not scanned are reachable")
        else:
            print(f"::error::{reference} cannot be pulled anonymously — nobody can install it")
    return 1 if failed else 0


if __name__ == "__main__":
    if len(sys.argv) < 2:
        raise SystemExit(__doc__)
    sys.exit(main(sys.argv[1:]))
