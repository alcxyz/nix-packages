#!/usr/bin/env python3
"""Offline checks for the T3 Code updater."""
import base64
import importlib.util
import json
import os
from pathlib import Path
import sys
import tempfile
import unittest
from unittest import mock

sys.dont_write_bytecode = True
spec = importlib.util.spec_from_file_location(
    "updater", Path(__file__).parents[1] / "update-packages/update-t3code.py"
)
updater = importlib.util.module_from_spec(spec)
spec.loader.exec_module(updater)

OLD = "0.1.18-nightly.20261230.7001"
NEW = "0.1.19-nightly.20261231.7058"
DIGEST = "ab" * 32
HASH = updater.sri(DIGEST, "test")
BROWSER = '''import * as X from "x";
export const VERSION = "159.0.8154.112";
const ARCHIVES = {
  linux64: {
    bytes: 131_970_436,
    sha256: "%s",
  },
  "linux-arm64": {
    bytes: 1,
    sha256: "%s",
  },
};
''' % (DIGEST, "cd" * 32)


def release(version, published="2026-12-31T03:00:00Z", **changes):
    assets = [{"name": name, "digest": "sha256:" + DIGEST} for name in updater.files(version).values()]
    return {"tag_name": "v" + version, "published_at": published, "draft": False, "assets": assets} | changes


def pin(version=OLD):
    return {"version": version, "serverHash": HASH, "desktopHash": HASH,
            "previewBrowser": {"version": "159.0.8154.112", "hash": HASH}}


class SelectionTests(unittest.TestCase):
    def test_newest_published_nightly_wins(self):
        older = release(OLD, "2026-12-30T03:00:00Z")
        newer = release(NEW)
        stable = release("0.1.19", "2026-12-31T09:00:00Z")
        draft = release("9.0.0-nightly.20261231.9999", "2026-12-31T09:00:00Z", draft=True)
        self.assertEqual(updater.select_nightly([stable, older, draft, newer])["tag_name"], "v" + NEW)
        with self.assertRaises(ValueError):
            updater.select_nightly([stable, draft])

    def test_release_without_all_files_is_skipped(self):
        complete = release(OLD, "2026-12-30T03:00:00Z")
        full = release(NEW)
        for assets in ([], full["assets"][:1], [asset | {"digest": None} for asset in full["assets"]]):
            with self.subTest(assets=assets):
                chosen = updater.select_nightly([full | {"assets": assets}, complete])
                self.assertEqual(chosen["tag_name"], "v" + OLD)

    def test_never_goes_back(self):
        self.assertTrue(updater.decide(OLD, None, NEW))
        self.assertFalse(updater.decide(NEW, None, NEW))
        self.assertFalse(updater.decide(OLD, NEW, NEW))
        for installed, pending in ((NEW, None), (OLD, NEW)):
            older = OLD if pending is None else "0.1.19-nightly.20261231.7000"
            with self.subTest(pending=pending), self.assertRaisesRegex(ValueError, "regression"):
                updater.decide(installed, pending, older)

    def test_pending_version_comes_from_the_open_update(self):
        content = base64.b64encode(json.dumps(pin(NEW)).encode()).decode()
        base = {"ref": "dev", "repo_id": 1}
        pull = {"base": base, "head": {"ref": updater.UPDATE_BRANCH, "repo_id": 1, "sha": "a" * 40}}
        other = {"base": base, "head": {"ref": "update/other", "repo_id": 1, "sha": "b" * 40}}
        fork = {"base": base, "head": {"ref": updater.UPDATE_BRANCH, "repo_id": 2, "sha": "c" * 40}}
        found = (NEW, "a" * 40)
        for pages, expected in (([[other] * 50, [fork, pull]], found), ([[other, fork]], None), ([], None)):
            def forgejo(path, pages=pages):
                if path.startswith("contents/"):
                    self.assertTrue(path.endswith("?ref=" + "a" * 40))
                    return {"content": content}
                number = int(path.rsplit("=", 1)[1])
                return pages[number - 1] if number <= len(pages) else []
            with self.subTest(expected=expected, pages=len(pages)):
                self.assertEqual(updater.pending_update(forgejo), expected)


class PinTests(unittest.TestCase):
    def test_preview_browser_follows_upstream(self):
        self.assertEqual(updater.preview_browser(BROWSER), {"version": "159.0.8154.112", "hash": HASH})
        for changed in (BROWSER.replace("VERSION", "RELEASE"), BROWSER.replace("linux64", "linux"),
                        BROWSER + BROWSER, ""):
            with self.subTest(changed=changed[:40]), self.assertRaises(ValueError):
                updater.preview_browser(changed)

    def test_invalid_pin_leaves_the_file_alone(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "source.json"
            updater.write_pin(path, pin())
            original = path.read_bytes()
            for changed in ({"version": "latest"}, {"serverHash": "sha256-"}, {"desktopHash": None},
                            {"previewBrowser": {"version": "159", "hash": HASH}}, {"extra": 1}):
                with self.subTest(changed=changed), self.assertRaises(ValueError):
                    updater.write_pin(path, pin() | changed)
                self.assertEqual(path.read_bytes(), original)

    def test_committed_pin_is_valid(self):
        updater.validate_pin(json.loads((Path(__file__).parents[2] / updater.PIN_PATH).read_text()))


class RunTests(unittest.TestCase):
    def run_updater(self, releases, browser=BROWSER, pending=None, **extra):
        """Run the command on a pin at OLD; return the pin, its output and the requests."""
        requests = []

        def github(path, accept=None):
            requests.append(path)
            if path.startswith("releases?"):
                return json.dumps(releases).encode()
            if path.startswith("releases/tags/"):
                return json.dumps(releases[0]).encode()
            if path.startswith("contents/"):
                return browser.encode()
            raise AssertionError(path)

        environment = {key: value for key, value in os.environ.items()
                       if key not in ("T3CODE_VERSION", "FORGEJO_TOKEN")}
        with tempfile.TemporaryDirectory() as directory:
            path, output = Path(directory) / "source.json", Path(directory) / "output"
            updater.write_pin(path, pin())
            with mock.patch.object(updater, "PIN_PATH", str(path)), \
                    mock.patch.object(updater.discover, "__defaults__", (github,)), \
                    mock.patch.object(updater.build_pin, "__defaults__", (github,)), \
                    mock.patch.object(updater, "pending_update", return_value=pending), \
                    mock.patch.object(sys, "argv", ["update-t3code.py"]), \
                    mock.patch.dict(os.environ, environment | extra | {"GITHUB_OUTPUT": str(output)}, clear=True), \
                    mock.patch("sys.stdout"):
                try:
                    updater.main()
                    error = None
                except ValueError as caught:
                    error = caught
            lines = output.read_text().splitlines() if output.exists() else None
            return json.loads(path.read_text()), lines, requests, error

    def test_update_writes_the_new_pin(self):
        found, lines, requests, error = self.run_updater([release(NEW)])
        self.assertIsNone(error)
        self.assertEqual(found, pin(NEW))
        self.assertEqual(lines, ["updated=true", "existing_update_pr=false", "existing_update_head=", "version=" + NEW])
        # GitHub refuses pages past the first 1000 releases.
        self.assertEqual(requests, ["releases?per_page=100",
                                    f"contents/{updater.PREVIEW_SOURCE}?ref=v{NEW}"])

    def test_current_version_changes_nothing(self):
        found, lines, requests, error = self.run_updater([release(OLD)])
        self.assertIsNone(error)
        self.assertEqual((found, lines), (pin(), ["updated=false", "existing_update_pr=false", "existing_update_head="]))
        self.assertEqual(len(requests), 1)

    def test_open_update_for_the_same_release_is_left_alone(self):
        found, lines, _, error = self.run_updater([release(NEW)], pending=(NEW, "a" * 40), FORGEJO_TOKEN="test")
        self.assertIsNone(error)
        self.assertEqual((found, lines), (pin(), ["updated=false", "existing_update_pr=true",
                                                  "existing_update_head=" + "a" * 40]))

    def test_named_version_may_go_back(self):
        older = "0.1.17-nightly.20261229.6900"
        # Even with a newer update open, and a token but no forge named.
        found, _, _, error = self.run_updater([release(older)], pending=(NEW, "a" * 40),
                                              T3CODE_VERSION=older, FORGEJO_TOKEN="test")
        self.assertIsNone(error)
        self.assertEqual(found, pin(older))

    def test_failures_keep_the_pin(self):
        for releases, browser in (([], BROWSER), ([release(NEW)], "")):
            with self.subTest(releases=len(releases)):
                found, lines, _, error = self.run_updater(releases, browser)
                self.assertIsInstance(error, ValueError)
                self.assertEqual((found, lines), (pin(), None))


if __name__ == "__main__":
    unittest.main()
