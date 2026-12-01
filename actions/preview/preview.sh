#!/usr/bin/env bash
# The preview action: publish the project's pin on push; per pull request, one sandbox and one comment of its URLs,
# replaced on every push and removed on close, with the sandbox id in the comment's marker.
set -euo pipefail

marker='<!-- sbx-preview id='
export SBX_CONFIG="$RUNNER_TEMP/sbx-config.toml"
printf '%s' "$SBX_CONFIG_TOML" >"$SBX_CONFIG"

flags=()
if [ -n "${SBX_SPEC:-}" ]; then flags+=(--spec "$SBX_SPEC"); fi
if [ -n "${SBX_PROVIDER:-}" ]; then flags+=(--provider "$SBX_PROVIDER"); fi

if [ "$GITHUB_EVENT_NAME" != pull_request ]; then
  sbx publish ${flags[@]+"${flags[@]}"}
  exit 0
fi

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

pin="pr-$number"
sbx publish ${flags[@]+"${flags[@]}"} --pin "$pin" || failed publish
out=$(sbx new ${flags[@]+"${flags[@]}"} --pin "$pin") || failed new
echo "$out"
new_id=$(jq -r '.id' <<<"$out")
rows=$(jq -r '.urls | to_entries[] | "| \(.key) | \(.value) |"' <<<"$out")
write_comment "$marker$new_id -->
### Sandbox

| Port | URL |
| :--- | :--- |
$rows

Sandbox \`$new_id\` is replaced on every push and removed when the pull request closes."
if [ -n "$old_id" ]; then
  sbx rm ${flags[@]+"${flags[@]}"} "$old_id"
fi
