#!/usr/bin/env bash
set -euo pipefail

: "${FORGEJO_TOKEN:?FORGEJO_TOKEN is required}"
: "${FORGEJO_URL:?FORGEJO_URL is required}"
: "${FORGEJO_OWNER:?FORGEJO_OWNER is required}"
: "${FORGEJO_REPO:?FORGEJO_REPO is required}"
: "${BASE_BRANCH:?BASE_BRANCH is required}"
: "${UPDATE_BRANCH:?UPDATE_BRANCH is required}"
: "${COMMIT_MESSAGE:?COMMIT_MESSAGE is required}"
: "${PR_TITLE:?PR_TITLE is required}"
: "${BODY_NAME:?BODY_NAME is required}"
: "${VERSION:?VERSION is required}"
: "${UPSTREAM_URL:?UPSTREAM_URL is required}"

if [ "$BASE_BRANCH" != "dev" ]; then
  echo "Refusing to open or refresh package update PR against ${BASE_BRANCH}; expected dev." >&2
  exit 1
fi

case "$UPDATE_BRANCH" in
  update/*)
    ;;
  *)
    echo "Refusing to open or refresh package update PR from ${UPDATE_BRANCH}; expected update/*." >&2
    exit 1
    ;;
esac

body=$(cat <<EOF
Automated update of **${BODY_NAME}** to \`${VERSION}\`.

Upstream release: ${UPSTREAM_URL}
EOF
)

if git diff --quiet; then
  echo "No worktree changes remain after updater; skipping PR."
  exit 0
fi

existing_update_pr="${EXISTING_UPDATE_PR:-false}"

git config user.name "forgejo-actions"
git config user.email "forgejo-actions@alc.xyz"

git fetch origin "$BASE_BRANCH"
base_commit="$(git rev-parse "origin/${BASE_BRANCH}")"
head_commit="$(git rev-parse HEAD)"
if [ "$head_commit" != "$base_commit" ]; then
  echo "Refusing to create ${UPDATE_BRANCH} from stale base." >&2
  echo "Expected HEAD to be origin/${BASE_BRANCH} (${base_commit}), got ${head_commit}." >&2
  echo "The update workflow must check out origin/${BASE_BRANCH} before running the updater." >&2
  exit 1
fi

git switch -C "$UPDATE_BRANCH"
git add -- pkgs flake.lock

git remote set-url origin "${FORGEJO_URL}/${FORGEJO_OWNER}/${FORGEJO_REPO}.git"
auth_header=$(printf '%s:%s' "$FORGEJO_OWNER" "$FORGEJO_TOKEN" | base64 -w0)
# Pass push authentication through the environment, never the repository's
# config, so a run outside a throwaway CI checkout leaves no credential behind.
# The empty entry first clears headers inherited from config, such as the job
# token that actions/checkout persists, so only this credential is sent.
auth_config_index=${GIT_CONFIG_COUNT:-0}
if [[ ! "$auth_config_index" =~ ^[0-9]+$ ]]; then
  echo "Invalid inherited Git configuration count" >&2
  exit 1
fi
auth_key="http.${FORGEJO_URL}/${FORGEJO_OWNER}/${FORGEJO_REPO}.git.extraheader"
export "GIT_CONFIG_KEY_${auth_config_index}=${auth_key}"
export "GIT_CONFIG_VALUE_${auth_config_index}="
export "GIT_CONFIG_KEY_$((auth_config_index + 1))=${auth_key}"
export "GIT_CONFIG_VALUE_$((auth_config_index + 1))=AUTHORIZATION: basic ${auth_header}"
export GIT_CONFIG_COUNT=$((auth_config_index + 2))
unset auth_header auth_key

lease_args=()
if remote_ref=$(git ls-remote --heads origin "$UPDATE_BRANCH" | awk '{print $1}'); then
  # A caller that has read the open update names the commit it read, so that
  # commits pushed since then are never overwritten.
  if [ -n "${EXISTING_UPDATE_HEAD:-}" ] && [ "$remote_ref" != "$EXISTING_UPDATE_HEAD" ]; then
    echo "${UPDATE_BRANCH} moved from ${EXISTING_UPDATE_HEAD} to ${remote_ref:-nothing} during this run; leaving it for the next one." >&2
    exit 1
  fi
  if [ -n "$remote_ref" ]; then
    lease_args=("--force-with-lease=refs/heads/${UPDATE_BRANCH}:${remote_ref}")
    if [ "$existing_update_pr" = "true" ] && git diff --cached --quiet "$remote_ref" -- pkgs flake.lock; then
      if git merge-base --is-ancestor "origin/${BASE_BRANCH}" "$remote_ref"; then
        echo "Existing update PR for ${UPDATE_BRANCH} already contains these package changes and is based on current ${BASE_BRANCH}; skipping refresh."
        exit 0
      fi

      echo "Existing update PR for ${UPDATE_BRANCH} already contains these package changes, but is not based on current ${BASE_BRANCH}; refreshing branch."
    fi
  fi
fi

git commit -m "$COMMIT_MESSAGE"
git push "${lease_args[@]}" origin "HEAD:refs/heads/${UPDATE_BRANCH}"

api_auth=$(mktemp)
payload=$(mktemp)
response=$(mktemp)
trap 'rm -f "$api_auth" "$payload" "$response"' EXIT

printf 'header = "Authorization: token %s"\n' "$FORGEJO_TOKEN" > "$api_auth"
printf 'header = "Accept: application/json"\n' >> "$api_auth"
printf 'header = "Content-Type: application/json"\n' >> "$api_auth"

export BASE_BRANCH UPDATE_BRANCH PR_TITLE body
python3 - <<'PY' > "$payload"
import json
import os

print(json.dumps({
    "base": os.environ["BASE_BRANCH"],
    "head": os.environ["UPDATE_BRANCH"],
    "title": os.environ["PR_TITLE"],
    "body": os.environ["body"],
}))
PY

pulls_url="${FORGEJO_URL}/api/v1/repos/${FORGEJO_OWNER}/${FORGEJO_REPO}/pulls"
status=$(curl -sS -o "$response" -w '%{http_code}' -K "$api_auth" \
  --data @"$payload" \
  "$pulls_url")

case "$status" in
  200|201)
    python3 - <<'PY' "$response"
import json
import sys

data = json.load(open(sys.argv[1]))
number = data.get("number", data.get("index"))
print(f"Opened Forgejo PR #{number}: {data['html_url']}")
PY
    ;;
  409|422)
    query_response=$(mktemp)
    patch_payload=$(mktemp)
    trap 'rm -f "$api_auth" "$payload" "$response" "$query_response" "$patch_payload"' EXIT

    curl -sS -K "$api_auth" \
      "${pulls_url}?state=open&base=${BASE_BRANCH}" \
      -o "$query_response"

    pr_number=$(UPDATE_BRANCH="$UPDATE_BRANCH" python3 - <<'PY' "$query_response"
import json
import os
import sys

target = os.environ["UPDATE_BRANCH"]
for pr in json.load(open(sys.argv[1])):
    head = pr.get("head") or {}
    # A fork can have a branch of the same name.
    if head.get("ref") == target and head["repo_id"] == pr["base"]["repo_id"]:
        print(pr.get("number", pr.get("index")))
        break
PY
)

    if [ -z "$pr_number" ]; then
      echo "A Forgejo PR may already exist, but it could not be found for ${UPDATE_BRANCH}." >&2
      cat "$response" >&2
      exit 1
    fi

    python3 - <<'PY' > "$patch_payload"
import json
import os

print(json.dumps({
    "title": os.environ["PR_TITLE"],
    "body": os.environ["body"],
}))
PY

    patch_status=$(curl -sS -o "$response" -w '%{http_code}' -K "$api_auth" \
      -X PATCH \
      --data @"$patch_payload" \
      "${pulls_url}/${pr_number}")

    case "$patch_status" in
      200|201)
        ;;
      *)
      echo "Failed to refresh Forgejo PR #${pr_number}; HTTP ${patch_status}" >&2
      cat "$response" >&2
      exit 1
        ;;
    esac

    echo "Refreshed Forgejo PR #${pr_number} for ${UPDATE_BRANCH}."
    ;;
  *)
    echo "Failed to create Forgejo PR; HTTP ${status}" >&2
    cat "$response" >&2
    exit 1
    ;;
esac
