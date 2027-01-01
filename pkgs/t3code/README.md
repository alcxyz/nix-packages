# T3 Code

`t3code` packages upstream's own Linux release files: the standalone `t3`
server and the desktop app, linked to libraries from the store
([ADR-0005](../../docs/adr/0005-patched-t3code-source-builds.md)). Nothing is
compiled or patched here.

`source.json` pins the published upstream nightly: its version, the hash of
both files and the preview browser that release uses. The six-hourly T3 scan
moves it to the newest nightly and leaves an open update for the same release
alone. It would also undo a rollback, so disable the scan's workflow until a
fixed nightly is out. To do the same by hand from the repository root, or to pin
any release, older ones included, with `T3CODE_VERSION`:

```sh
python3 scripts/update-packages/update-t3code.py
T3CODE_VERIFY_ALWAYS=true GITHUB_BASE_REF=dev scripts/ci/verify-t3code-providers.sh
```

The hashes come from upstream: GitHub's digest of each release file, and the
browser pin in T3's source. The second command builds the package, runs
`t3 --version` and checks that the package refers to the packaged Claude Code
and Codex CLI. It does not start a server. The local package promoter does the
same for unattended updates. CI only evaluates (ADR-0003).

Building the desktop app also runs `safe-storage-check/` in its Electron, with a
throwaway keyring. The build fails if the app could not encrypt and decrypt with
a key from the desktop keyring, since it would then show none of its saved
server connections.

## Preview browser

T3 renders previews with a Chrome for Testing headless shell pinned in
`apps/server/src/preview/PreviewBrowser.ts`. It normally downloads that build on
first use, but the prebuilt binary cannot find its libraries on NixOS.
`preview-browser.nix` fetches the same archive and links its libraries from the
store. The updater copies the pin and fails if upstream changes its layout.

The package exposes it as `t3code.previewBrowser` and links it at
`libexec/t3code/preview-browser/<platform>/<version>`. T3 does not look there:
host modules link that version directory into each base directory's
`tools/chrome-headless-shell/<platform>/`, where T3 treats it as installed
([nix-config ADR-0092](https://git.alc.xyz/alcxyz/nix-config/src/branch/dev/docs/adr/0092-t3-preview-browser-from-nix.md)).

## Telemetry and updates

Official builds report usage by default and update themselves. The wrapper sets
`T3CODE_TELEMETRY_ENABLED=false` and `T3CODE_DISABLE_AUTO_UPDATE=1`, unless the
environment already says otherwise. T3 Connect's public client values are part
of the official build.
