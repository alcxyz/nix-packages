#!/usr/bin/env bash
# scripts/update-packages/update-nixpkgs.sh
# Locks nixpkgs at the revision nix-config's hosts run, so that packages are
# tested here on what they are built with there (nix-config ADR-0104).
# Sets GITHUB_OUTPUT: updated, version, upstream_url.
set -euo pipefail

HOSTS_LOCK_URL=${HOSTS_LOCK_URL:-https://git.alc.xyz/alcxyz/nix-config/raw/branch/dev/flake.lock}

# locked_nixpkgs: print the revision of the root nixpkgs input in a flake.lock.
locked_nixpkgs() {
  python3 -c '
import json, re, sys
nodes = json.load(sys.stdin)["nodes"]
rev = nodes[nodes["root"]["inputs"]["nixpkgs"]]["locked"]["rev"]
if not re.fullmatch("[0-9a-f]{40}", rev):
    sys.exit("unexpected revision")
print(rev)'
}

current=$(locked_nixpkgs < flake.lock)
wanted=$(curl -fsSL "$HOSTS_LOCK_URL" | locked_nixpkgs)
echo "Current: $current"
echo "Hosts:   $wanted"

if [[ "$current" == "$wanted" ]]; then
  echo "Already up to date - nothing to do."
  echo "updated=false" >> "$GITHUB_OUTPUT"
  exit 0
fi

nix flake lock --override-input nixpkgs "github:NixOS/nixpkgs/$wanted"
if [[ "$(locked_nixpkgs < flake.lock)" != "$wanted" ]]; then
  echo "The lock did not take the hosts' revision." >&2
  exit 1
fi

{
  echo "updated=true"
  echo "version=${wanted:0:12}"
  echo "upstream_url=https://github.com/NixOS/nixpkgs/commit/$wanted"
} >> "$GITHUB_OUTPUT"
