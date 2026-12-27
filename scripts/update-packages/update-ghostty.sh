#!/usr/bin/env bash
# .github/scripts/update-ghostty.sh
# Checks for a new Ghostty release and computes the Nix SRI hash for the
# macOS universal DMG, then patches pkgs/ghostty/default.nix.
# Sets GITHUB_OUTPUT: updated, version.
set -euo pipefail

PKG_FILE="pkgs/ghostty/default.nix"

# ── current version ────────────────────────────────────────────────────────────
current_version=$(sed -n 's/.*version = "\([^"]*\)".*/\1/p' "$PKG_FILE" | head -n1)
echo "Current: $current_version"

# ── latest release ─────────────────────────────────────────────────────────────
# Ghostty uses git tags only, no GitHub Releases. The repository also tags its
# library (vt-1.1.0) and moving builds (tip), so take the highest vX.Y.Z tag.
latest_tag=$(git ls-remote --refs --tags https://github.com/ghostty-org/ghostty.git 'v*' |
  sed -nE 's|.*refs/tags/(v[0-9]+\.[0-9]+\.[0-9]+)$|\1|p' | sort -V | tail -n1)
if [[ -z "$latest_tag" ]]; then
  echo "No Ghostty release tag found" >&2
  exit 1
fi
latest_version="${latest_tag#v}"
echo "Latest:  $latest_version"

if [[ "$current_version" == "$latest_version" ]]; then
  echo "Already up to date — nothing to do."
  echo "updated=false" >> "$GITHUB_OUTPUT"
  exit 0
fi

# ── download & hash ────────────────────────────────────────────────────────────
v="$latest_version"
url="https://release.files.ghostty.org/${v}/Ghostty.dmg"

echo "  fetching: $url"
tmp=$(mktemp)
curl -fsSL -o "$tmp" "$url"
hash_darwin=$(python3 - "$tmp" <<'PYEOF'
import base64
import hashlib
import sys

with open(sys.argv[1], "rb") as f:
    print("sha256-" + base64.b64encode(hashlib.sha256(f.read()).digest()).decode())
PYEOF
)
rm -f "$tmp"

echo "macOS universal hash: $hash_darwin"

# ── patch default.nix ─────────────────────────────────────────────────────────
NEW_VERSION="$v" \
HASH_DARWIN="$hash_darwin" \
python3 - <<'PYEOF'
import os, re, base64, binascii

path    = 'pkgs/ghostty/default.nix'
version = os.environ['NEW_VERSION']
h       = os.environ['HASH_DARWIN']

content = open(path).read()

hex_h = binascii.hexlify(base64.b64decode(h.removeprefix('sha256-'))).decode()

content = re.sub(r'(version = )"[^"]+"', rf'\g<1>"{version}"', content)

# Update hex comment
content = re.sub(
    r'(# Upstream \(hex\) SHA256:\s*\n\s*# )[0-9a-f]+',
    rf'\g<1>{hex_h}',
    content,
)

# Update hash value
content = re.sub(
    r'(url = "[^"]*Ghostty\.dmg";\s*\n(?:.*\n)*?\s*hash\s*=\s*)"[^"]+"',
    lambda m: m.group(1) + f'"{h}"',
    content,
)

open(path, 'w').write(content)
print(f"Patched {path} → {version}")
PYEOF

echo "updated=true"  >> "$GITHUB_OUTPUT"
echo "version=$v"    >> "$GITHUB_OUTPUT"
