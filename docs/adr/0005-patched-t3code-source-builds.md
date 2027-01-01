# ADR-0005: T3 Code Packaging

**Status:** Accepted
**Date:** 2026-07-11
**Amended:** 2026-08-27
**Amended:** 2026-09-09
**Amended:** 2026-09-12
**Amended:** 2026-09-16
**Amended:** 2026-09-21
**Amended:** 2026-09-30
**Amended:** 2026-10-01
**Amended:** 2026-10-08
**Amended:** 2026-11-03 (the updater evaluates instead of building, per ADR-0003)
**Amended:** 2026-12-31 (upstream's own Linux builds replace the source build)
**Amended:** 2027-01-01 (the build checks the desktop app's keyring access, per #951)
**History:** [replaced text](archive/0005-patched-t3code-source-builds-history.md)
**Applies to:** `pkgs/t3code/`, `pkgs/codex-cli/`, package update automation

## Context

T3 Code was first built from source so that changes kept in a fork could be
packaged alongside upstream. The fork was retired in October 2026 and no
patches remain, but the source build stayed. It had to follow every change of
upstream's build: the package manager release, lockfile format, bundler
configuration, native helpers and public client values. From 18 November to 31
December 2026 every update failed on such changes, while upstream published
nightlies with ready-made Linux files throughout.

The desktop app and its bundled server need the same protocol version as the
servers they connect to, so all of them must come from one release.

## Decision

Package upstream's own Linux release files. `pkgs/t3code/` exposes `t3code` on
`x86_64-linux`, following published upstream nightlies:

- the `t3` command and server come from the standalone archive
  `t3-<version>-linux-x64.tar.gz`, and the desktop app from
  `T3-Code-<version>-amd64.deb` of the same release;
- `source.json` holds the version, the hash of both files and the preview
  browser that release pins. Every value comes from upstream: GitHub's digest
  of each release file, and T3's source for the browser. The updater needs no
  Nix and computes no dependency hashes;
- the package only links the files to libraries from the store, checks that
  the server starts and reports the pinned version, checks that the desktop
  app's Electron can encrypt and decrypt with a key from the desktop keyring,
  and adds the wrapper below. The build fails when a check does. It applies no
  patches. A change upstream does not offer belongs upstream or in host
  configuration, not in this recipe;
- the wrapper puts the packaged Claude Code, Codex CLI, `gh` and `git` first on
  `PATH`, names the packaged `cloudflared`, and turns off telemetry and the
  app's own updater, which official builds otherwise use.

On macOS, use the upstream developer-signed nightly app through the
`t3-code@nightly` Homebrew cask, declared by nix-darwin. This platform
exception follows nix-config ADR-0073. Do not export Darwin T3 packages.

Codex CLI follows npm's stable `latest` dist-tag. Prerelease channels create
substantial update churn and may move between release lines, so the updater
must reject a prerelease resolved from the default channel. `CODEX_NPM_TAG` may
explicitly select `alpha` or another dist-tag for a time-bounded compatibility
exception after the stable CLI has failed the relevant T3 Code runtime check.

Treat Electron Safe Storage files as application-identity-bound. If a change of
desktop build cannot decrypt them, retain backups and regenerate only the
encrypted connection metadata; do not replace the separate project database.

Launch the desktop app through XWayland until its native Wayland startup is
reliable, and from the active compositor rather than a background service. A
process without a mapped window is not a successful launch.

## Alternatives Considered

- **Keep building from source:** every upstream build change can stop updates,
  and compiling takes minutes per release and nixpkgs revision, for a result
  without any change of ours. Rejected.
- **Use nixpkgs' `t3code`:** it follows stable releases, weeks behind the
  nightlies that the Mac and mobile apps run.
- **Let T3 update itself with `t3 update`:** its service manages one user
  installation with a program folder in the home directory. It does not cover
  several servers per host, isolated accounts, or pinned providers, and leaves
  Nix unaware of what runs.
- **Track raw upstream `main`:** those commits are not published releases.
- **Always track prerelease Codex CLI:** rejected now that stable supports the
  required T3 models.

## Consequences

- An update is a version and three hashes, and packaging takes seconds after
  the download, on any host.
- Upstream must keep publishing both files. A nightly without them, or without
  digests, is skipped until it is complete.
- The files are trusted as published by upstream, as on macOS. Hashes prove
  that every host runs the same files, not how they were built.
- T3's runtime wrapper must explicitly receive the selected Codex and Claude
  derivations. Installing newer CLIs in the user profile is insufficient
  because the wrapper puts its own first.
- The six-hourly updater opens an update PR; the local package promoter builds
  it before hosts follow it (ADR-0003).
- Nightly selection applies to T3 Code only. It does not opt Codex into a
  prerelease channel.
