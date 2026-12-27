#!/usr/bin/env bash
# Runs the canaries that need the real claude binary, weekly from scheduler job
# "claude-code notice-hold canary". Today there are two: whether Claude Code still
# holds a background task's notice behind a foreground watcher of its output
# file, and whether stop_task still frees the watcher (finished_task_waiters.go);
# and whether Claude Code still reports a subagent's prompt, text, tool calls and
# the request ids that price it (subagent_stream.go).
#
# A failure is carried as ONE standing noteboard todo tagged
# claude-code-canary, rewritten in place each failing week; a pass does not
# close it, because "Claude Code changed" needs a person to act on it either way.
#
# The todo goes to the standalone noteboard (NOTEBOARD_URL, default :8191), or,
# once llm-bridge-server has absorbed noteboard, to <LLM_BRIDGE_URL>/issues/items
# (a todo is an issue there) with LLM_BRIDGE_SERVICE_PRINCIPAL_TOKEN as a bearer
# header. The scheduler job sources a token file holding both.
set -uo pipefail

# The token is taken out of the environment before go test starts the real
# claude binary, which has no business holding it.
bridge_token="${LLM_BRIDGE_SERVICE_PRINCIPAL_TOKEN:-}"
unset LLM_BRIDGE_SERVICE_PRINCIPAL_TOKEN
headers="$(mktemp)"  # mode 600; curl reads the credential here, never from argv
trap 'rm -f "$headers"' EXIT
if [ -n "${LLM_BRIDGE_URL:-}" ]; then
  if [ -z "$bridge_token" ]; then
    echo "LLM_BRIDGE_URL is set, so LLM_BRIDGE_SERVICE_PRINCIPAL_TOKEN must be too" >&2; exit 1
  fi
  if [ -n "${NOTEBOARD_URL:-}" ]; then echo "set LLM_BRIDGE_URL or NOTEBOARD_URL, not both" >&2; exit 1; fi
  todo_items_url="${LLM_BRIDGE_URL%/}/issues/items"
  printf 'Authorization: Bearer %s\n' "$bridge_token" > "$headers"
else
  todo_items_url="${NOTEBOARD_URL:-http://localhost:8191}/api/items"
fi
unset bridge_token

export PATH="$HOME/.local/share/mise/shims:$PATH"
cd "$(dirname "$0")/.."

output="$(LLM_BRIDGE_CLAUDECODE_LIVE_CLAUDE_CANARY=1 go test -count=1 -timeout 8m -v \
  -run 'TestLiveClaudeCodeStill' . 2>&1)"
status=$?
echo "$output"
[ "$status" -eq 0 ] && exit 0

payload="$(OUTPUT="$output" python3 -c 'import json,os
out=os.environ["OUTPUT"]
body=("The weekly live canary in llm-bridge-claudecode failed.\n\n"
"- **CLAUDE CODE CHANGED**: Claude Code no longer holds a background task notice behind a file watcher. "
"Check it, then remove finishedTaskWaiterStopper (finished_task_waiters.go) and its canary.\n"
"- **STOPPER BROKEN**: stop_task no longer frees the watcher. Fix the stopper.\n"
"- **INCONCLUSIVE**: the model did not build the test scenario. Rerun scripts/live-claude-canary.sh.\n"
"- **TestLiveClaudeCodeStillReportsSubagentsWhole**: Claude Code reports subagents another way now, so their "
"sessions are missing their text, prompt or cost. Fix subagent_stream.go.\n\n"
"```\n"+out[-6000:]+"\n```\n")
print(json.dumps({"type":"todo","title":"Claude Code live canary failed (llm-bridge-claudecode)",
"tags":["claude-code-canary","llm-bridge-claudecode"],"priority":2,"body":body}))')"
existing_id="$(curl -sf -H @"$headers" "$todo_items_url?type=todo&status=open&tag=claude-code-canary&limit=5" | python3 -c 'import sys,json
items=json.load(sys.stdin); items=items if isinstance(items,list) else items.get("items",[])
print(items[0]["id"] if items else "")')"
if [ -n "$existing_id" ]; then
  curl -sfS -X PATCH "$todo_items_url/$existing_id" -H @"$headers" -H 'Content-Type: application/json' -d "$payload" >/dev/null \
    && echo "noteboard todo $existing_id rewritten" || echo "ERROR: could not rewrite noteboard todo $existing_id" >&2
else
  curl -sfS -X POST "$todo_items_url" -H @"$headers" -H 'Content-Type: application/json' -d "$payload" \
    | python3 -c 'import sys,json; print("noteboard todo", json.load(sys.stdin)["id"], "filed")' \
    || echo "ERROR: could not file the noteboard todo" >&2
fi
exit "$status"
