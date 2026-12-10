#!/usr/bin/env bash
# The preview action: publish the project's pin on push; per pull request and spec, one sandbox and one comment of
# its URLs, replaced on every push and removed on close, with the spec's name and the sandbox id in the comment's marker.
set -euo pipefail

export SBX_CONFIG="$RUNNER_TEMP/sbx-config.toml"
printf "%s\n[build.agent]\narm64 = '%s'\namd64 = '%s'\n" "$SBX_CONFIG_TOML" \
  "$RUNNER_TEMP/sbx-agent/sbx-agent-linux-arm64" "$RUNNER_TEMP/sbx-agent/sbx-agent-linux-amd64" >"$SBX_CONFIG"

flags=()
if [ -n "${SBX_SPEC:-}" ]; then flags+=(--spec "$SBX_SPEC"); fi
if [ -n "${SBX_PROVIDER:-}" ]; then flags+=(--provider "$SBX_PROVIDER"); fi

if [ "$GITHUB_EVENT_NAME" != pull_request ]; then
  sbx publish ${flags[@]+"${flags[@]}"}
  exit 0
fi

name=$(python3 -c 'import sys, tomllib; print(tomllib.load(open(sys.argv[1], "rb"))["name"])' "${SBX_SPEC:-sbx.toml}")
marker="<!-- sbx-preview $name id="
action=$(jq -r '.action' "$GITHUB_EVENT_PATH")
number=$(jq -r '.pull_request.number' "$GITHUB_EVENT_PATH")
comments=$(gh api --paginate "repos/$GITHUB_REPOSITORY/issues/$number/comments")
found=$(jq -rs --arg m "$marker" '
  [.[][] | select(.user.type == "Bot" and (.body | startswith($m)))][0] // empty
  | "\(.id) \(.body | ltrimstr($m) | split(" -->")[0])"' <<<"$comments")
comment_id=${found%% *}
old_id=${found#* }

write_comment() {
  if [ -n "$comment_id" ]; then
    gh api --method PATCH "repos/$GITHUB_REPOSITORY/issues/comments/$comment_id" -f "body=$1" >/dev/null
  else
    gh api --method POST "repos/$GITHUB_REPOSITORY/issues/$number/comments" -f "body=$1" >/dev/null
  fi
}

if [ "$action" = closed ]; then
  if [ -z "$old_id" ]; then
    echo "No sandbox to remove for pull request $number."
    exit 0
  fi
  sbx rm ${flags[@]+"${flags[@]}"} "$old_id"
  write_comment "$marker -->
### Sandbox removed

The pull request closed, so sandbox \`$old_id\` was removed."
  exit 0
fi

failed() {
  write_comment "$marker$old_id -->
### Sandbox launch failed

\`sbx $1\` failed; the [run log]($GITHUB_SERVER_URL/$GITHUB_REPOSITORY/actions/runs/$GITHUB_RUN_ID) has the error."
  exit 1
}

pin="$name/pr-$number"
sbx publish ${flags[@]+"${flags[@]}"} --pin "$pin" || failed publish
out=$(sbx new ${flags[@]+"${flags[@]}"} --pin "$pin") || failed new
echo "$out"
new_id=$(jq -r '.id' <<<"$out")
rows=$(jq -r '.urls | to_entries[] | "| \(.key) | \(.value) |"' <<<"$out")
lapse=$(jq -r 'if .expires then " It stops at \(.expires), or later if the provider extends a sandbox in use, until the next push launches another." else "" end' <<<"$out")
write_comment "$marker$new_id -->
### Sandbox

| Port | URL |
| :--- | :--- |
$rows

Sandbox \`$new_id\` is replaced on every push and removed when the pull request closes.$lapse"
if [ -n "$old_id" ]; then
  sbx rm ${flags[@]+"${flags[@]}"} "$old_id"
fi
