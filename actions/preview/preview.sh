#!/usr/bin/env bash
# The preview action: publish the project's pin on push; per pull request, one sandbox and one comment of its URLs,
# replaced on every push and removed on close, with the sandbox id in the comment's marker.
set -euo pipefail

marker='<!-- sbx-preview id='

if [ -z "${SBX_CONFIG_TOML:-}" ]; then
  echo "::error::The config input is empty; it must hold the sbx config file's contents." >&2
  exit 1
fi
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
sha=$(jq -r '.pull_request.head.sha' "$GITHUB_EVENT_PATH")
short=${sha:0:7}
case "$action" in
opened | synchronize | reopened | closed) ;;
*)
  echo "Pull request action $action needs no sandbox change."
  exit 0
  ;;
esac

comments=$(gh api --paginate "repos/$GITHUB_REPOSITORY/issues/$number/comments")
found=$(jq -rs --arg m "$marker" '
  [.[][] | select(.user.type == "Bot" and (.body | startswith($m)))][0] // empty
  | "\(.id) \(.body | ltrimstr($m) | split(" -->")[0])"' <<<"$comments")
comment_id=${found%% *}
old_id=${found#* }
if [ -n "$old_id" ] && ! [[ $old_id =~ ^[A-Za-z0-9][A-Za-z0-9._-]*$ ]]; then
  echo "::error::The preview comment's marker holds the id \"$old_id\", which is not a sandbox id." >&2
  exit 1
fi
run_url="$GITHUB_SERVER_URL/$GITHUB_REPOSITORY/actions/runs/$GITHUB_RUN_ID"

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
  if ! sbx rm ${flags[@]+"${flags[@]}"} "$old_id"; then
    write_comment "$marker$old_id -->
### Sandbox removal failed

\`sbx rm\` failed for sandbox \`$old_id\`; the [run log]($run_url) has the error. Remove it with \`sbx rm $old_id\`."
    echo "::error::sbx rm failed for sandbox $old_id." >&2
    exit 1
  fi
  write_comment "$marker -->
### Sandbox removed

The pull request closed, so sandbox \`$old_id\` was removed."
  exit 0
fi

failed() {
  local body="$marker$old_id -->
### Sandbox for $short failed

\`sbx $1\` failed; the [run log]($run_url) has the error."
  if [ -n "$old_id" ]; then body+=" The previous sandbox \`$old_id\` is still running."; fi
  write_comment "$body"
  echo "::error::sbx $1 failed for pull request $number." >&2
  exit 1
}

pin="pr-$number"
sbx publish ${flags[@]+"${flags[@]}"} --pin "$pin" || failed publish
out=$(sbx new ${flags[@]+"${flags[@]}"} --pin "$pin") || failed new
echo "$out"
new_id=$(jq -r '.id' <<<"$out")
rows=$(jq -r '.urls | to_entries[] | "| \(.key) | \(.value) |"' <<<"$out")
expires=$(jq -r 'if .expires then ", expires \(.expires)" else "" end' <<<"$out")

note=""
status=0
if [ -n "$old_id" ] && [ "$old_id" != "$new_id" ]; then
  if ! sbx rm ${flags[@]+"${flags[@]}"} "$old_id"; then
    note="

Removing the previous sandbox \`$old_id\` failed; remove it with \`sbx rm $old_id\`."
    echo "::error::sbx rm failed for the previous sandbox $old_id." >&2
    status=1
  fi
fi
write_comment "$marker$new_id -->
### Sandbox for $short

| Port | URL |
| :--- | :--- |
$rows

Sandbox \`$new_id\`$expires. It is replaced on every push and removed when the pull request closes.$note"
exit "$status"
