"""List the packages an RPM repository's metadata indexes.

    python3 -I rpm-index.py <repository dir>

Prints "<sha256> <location>" for each package of the primary metadata that
repodata/repomd.xml names. Run it only once repomd.xml has been verified against
its signature: this checks that the primary metadata is the file repomd.xml
names, which is what makes the list as trustworthy as that signature.
"""

import gzip
import hashlib
import sys
import xml.etree.ElementTree as ET

REPO = "{http://linux.duke.edu/metadata/repo}"
COMMON = "{http://linux.duke.edu/metadata/common}"


def fail(message):
    sys.exit(f"rpm-index: {message}")


def primary_entry(repomd):
    for data in repomd.getroot().findall(REPO + "data"):
        if data.get("type") == "primary":
            return data
    fail("repomd.xml names no primary metadata")


def safe_location(href):
    if href.startswith("/") or ".." in href.split("/"):
        fail(f"location {href!r} points outside the repository")
    return href


def main(repo_dir):
    repomd = ET.parse(f"{repo_dir}/repodata/repomd.xml")
    entry = primary_entry(repomd)
    checksum = entry.find(REPO + "checksum")
    href = safe_location(entry.find(REPO + "location").get("href"))
    if checksum.get("type") != "sha256":
        fail(f"primary metadata checksum is {checksum.get('type')}, not sha256")
    with open(f"{repo_dir}/{href}", "rb") as f:
        raw = f.read()
    if hashlib.sha256(raw).hexdigest() != checksum.text.strip():
        fail(f"{href} is not the file repomd.xml names")
    primary = ET.fromstring(gzip.decompress(raw))
    for package in primary.findall(COMMON + "package"):
        sha = package.find(COMMON + "checksum")
        if sha.get("type") != "sha256":
            fail(f"package checksum is {sha.get('type')}, not sha256")
        location = safe_location(package.find(COMMON + "location").get("href"))
        print(sha.text.strip(), location)


if __name__ == "__main__":
    if len(sys.argv) != 2:
        fail("usage: rpm-index.py <repository dir>")
    main(sys.argv[1])
