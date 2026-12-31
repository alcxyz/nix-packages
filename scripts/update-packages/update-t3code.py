#!/usr/bin/env python3
"""Move the T3 Code pin to the newest published upstream nightly.

Every hash comes from upstream: GitHub records a digest for each release file,
and T3's source pins the preview browser it downloads."""
import base64
import datetime
import json
import os
from pathlib import Path
import re
import sys
import tempfile
import urllib.error
import urllib.parse
import urllib.request

REPOSITORY = "pingdotgg/t3code"
PIN_PATH = "pkgs/t3code/source.json"
UPDATE_BRANCH = "update/t3code"
PREVIEW_SOURCE = "apps/server/src/preview/PreviewBrowser.ts"
VERSION = r"(?:0|[1-9]\d*)\.(?:0|[1-9]\d*)\.(?:0|[1-9]\d*)"
NIGHTLY = VERSION + r"-nightly\.(\d{8})\.(\d+)"
FIELDS = {"version", "serverHash", "desktopHash", "previewBrowser"}


def validate_version(version, nightly=False):
    pattern = NIGHTLY if nightly else VERSION + r"(?:-nightly\.(\d{8})\.(\d+))?"
    match = re.fullmatch(pattern, version) if isinstance(version, str) else None
    if not match:
        raise ValueError("invalid T3 version")
    if match.groups() and match.group(1):
        datetime.datetime.strptime(match.group(1), "%Y%m%d")
    return version


def upstream_version_tuple(version):
    validate_version(version)
    base, *suffix = version.split("-nightly.")
    return tuple(int(part) for part in base.split(".")) + (
        (0, *map(int, suffix[0].split("."))) if suffix else (1, 0, 0)
    )


def sri(digest, label):
    """Turn a hexadecimal SHA-256 digest into the form Nix pins."""
    if not isinstance(digest, str) or not re.fullmatch(r"[0-9a-f]{64}", digest):
        raise ValueError(f"no SHA-256 digest for {label}")
    return "sha256-" + base64.b64encode(bytes.fromhex(digest)).decode()


def validate_hash(value, label):
    if not isinstance(value, str) or not re.fullmatch(r"sha256-[A-Za-z0-9+/]{43}=", value):
        raise ValueError(f"invalid {label}")
    if base64.b64encode(base64.b64decode(value[7:])).decode() != value[7:]:
        raise ValueError(f"invalid {label}")


def files(version):
    """The release files the package installs, by their field in the pin."""
    return {
        "serverHash": f"t3-{version}-linux-x64.tar.gz",
        "desktopHash": f"T3-Code-{version}-amd64.deb",
    }


def select_nightly(releases):
    """The newest published nightly whose Linux files are all uploaded."""
    candidates = []
    for release in releases:
        tag = release.get("tag_name", "")
        if release.get("draft") or not isinstance(tag, str) or not tag.startswith("v"):
            continue
        try:
            version = validate_version(tag[1:], nightly=True)
            published = datetime.datetime.fromisoformat(release["published_at"].replace("Z", "+00:00"))
            if published.tzinfo is None:
                raise ValueError("missing timezone")
            release_hashes(release)
        except (ValueError, TypeError, KeyError, AttributeError):
            continue
        candidates.append((published, version, release))
    if not candidates:
        raise ValueError("no published T3 nightly release with Linux files found")
    return max(candidates, key=lambda candidate: candidate[0])[2]


def release_hashes(release):
    version = validate_version(release["tag_name"][1:])
    digests = {asset["name"]: asset.get("digest") or "" for asset in release["assets"]}
    return {
        field: sri(digests.get(name, "").removeprefix("sha256:"), name)
        for field, name in files(version).items()
    }


def preview_browser(text):
    """The browser build T3 pins for 64-bit Linux in its own source."""
    versions = re.findall(r'^(?:export )?const VERSION = "(\d+(?:\.\d+){3})";$', text, re.MULTILINE)
    digests = re.findall(r'^\s*linux64: \{\s*bytes: [\d_]+,\s*sha256: "([0-9a-f]{64})",', text, re.MULTILINE)
    if len(versions) != 1 or len(digests) != 1:
        raise ValueError(f"T3 no longer pins one preview browser in {PREVIEW_SOURCE}")
    return {"version": versions[0], "hash": sri(digests[0], "preview browser")}


def validate_pin(pin):
    if not isinstance(pin, dict) or set(pin) != FIELDS:
        raise ValueError("unexpected T3 pin fields")
    validate_version(pin["version"])
    validate_hash(pin["serverHash"], "serverHash")
    validate_hash(pin["desktopHash"], "desktopHash")
    browser = pin["previewBrowser"]
    if not isinstance(browser, dict) or set(browser) != {"version", "hash"}:
        raise ValueError("unexpected preview browser fields")
    if not re.fullmatch(r"\d+(?:\.\d+){3}", str(browser["version"])):
        raise ValueError("invalid preview browser version")
    validate_hash(browser["hash"], "preview browser hash")
    return pin


def write_pin(path, pin):
    validate_pin(pin)
    path = Path(path)
    with tempfile.NamedTemporaryFile(mode="w", dir=path.parent, delete=False) as output:
        temporary = Path(output.name)
        json.dump(pin, output, indent=2)
        output.write("\n")
    try:
        temporary.chmod(0o644)
        temporary.replace(path)
    finally:
        temporary.unlink(missing_ok=True)


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        raise urllib.error.HTTPError(req.full_url, code, "T3 discovery refuses redirects", headers, fp)


def fetch(url, accept, authorization=None):
    headers = {"Accept": accept, "User-Agent": "t3code-package-updater"}
    if authorization:
        headers["Authorization"] = authorization
    request = urllib.request.Request(url, headers=headers)
    with urllib.request.build_opener(NoRedirect()).open(request, timeout=60) as response:
        return response.read()


def github(path, accept="application/vnd.github+json"):
    token = os.environ.get("GITHUB_TOKEN")
    return fetch(f"https://api.github.com/repos/{REPOSITORY}/{path}", accept, token and "Bearer " + token)


def forgejo(path):
    url, owner, name = (os.environ[key] for key in ("FORGEJO_URL", "FORGEJO_OWNER", "FORGEJO_REPO"))
    return json.loads(fetch(f"{url.rstrip('/')}/api/v1/repos/{owner}/{name}/{path}", "application/json",
                            "token " + os.environ["FORGEJO_TOKEN"]))


def pending_update(get=forgejo):
    """The version and head commit of the open update PR, or None without one."""
    page = 1
    while pulls := get(f"pulls?state=open&limit=50&page={page}"):
        for pull in pulls:
            head = pull["head"]
            # A fork's branch of the same name is not our update.
            ours = head["repo_id"] == pull["base"]["repo_id"]
            if ours and pull["base"]["ref"] == "dev" and head["ref"] == UPDATE_BRANCH:
                content = get(f"contents/{PIN_PATH}?ref={head['sha']}")["content"]
                return validate_version(json.loads(base64.b64decode(content))["version"]), head["sha"]
        page += 1
    return None


def discover(get=github):
    """The release to follow: the one T3CODE_VERSION names, or the newest nightly."""
    version = os.environ.get("T3CODE_VERSION")
    if version is not None:
        return json.loads(get("releases/tags/v" + validate_version(version)))
    # Newest first. One page holds weeks of nightlies, and GitHub refuses to
    # list past the first 1000 releases, which upstream has passed.
    return select_nightly(json.loads(get("releases?per_page=100")))


def build_pin(release, get=github):
    version = validate_version(release["tag_name"][1:])
    text = get(
        f"contents/{PREVIEW_SOURCE}?ref=" + urllib.parse.quote("v" + version, safe=""),
        "application/vnd.github.raw+json",
    ).decode()
    return validate_pin({"version": version, **release_hashes(release), "previewBrowser": preview_browser(text)})


def decide(installed, pending, version):
    """Whether upstream is ahead of both the installed version and the open
    update. Going back is refused, so an incomplete newer release cannot
    replace either with an older one."""
    for known in (installed, pending):
        if known is not None and upstream_version_tuple(version) < upstream_version_tuple(known):
            raise ValueError(f"upstream T3 version regression from {known} to {version}")
    return version not in (installed, pending)


def main():
    if sys.argv[1:]:
        raise ValueError("this command takes no arguments")
    installed = json.loads(Path(PIN_PATH).read_text())["version"]
    release = discover()
    version = release["tag_name"][1:]
    # Only the scan has the forge token. Somebody who names a version means it.
    named = "T3CODE_VERSION" in os.environ
    pending, head = (not named and os.environ.get("FORGEJO_TOKEN") and pending_update()) or (None, "")
    updated = named or decide(installed, pending, version)
    if updated:
        write_pin(PIN_PATH, build_pin(release))
    waiting = f"; {pending} waits in an open pull request" if pending else ""
    print((f"T3 Code {installed} -> {version}" if updated else "Nothing to update") + waiting)
    with open(os.environ.get("GITHUB_OUTPUT", os.devnull), "a") as output:
        print(f"updated={str(updated).lower()}", file=output)
        print(f"existing_update_pr={str(pending is not None).lower()}", file=output)
        print(f"existing_update_head={head}", file=output)
        if updated:
            print(f"version={version}", file=output)


if __name__ == "__main__":
    main()
