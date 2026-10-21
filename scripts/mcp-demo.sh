#!/usr/bin/env bash
# mcp-demo.sh — drive quikticket's MCP endpoint with plain curl.
#
#   scripts/mcp-demo.sh <api-token> [api-url]
#
# Shows the whole loop an agent runs: initialize, list tools, act, read a
# resource, run a prompt. Useful for wiring debugging when a desktop client
# misbehaves.
set -euo pipefail

TOKEN="${1:?usage: mcp-demo.sh <api-token> [api-url]}"
API="${2:-http://localhost:8090}"
HDRS=(
  -H 'Content-Type: application/json'
  -H 'Accept: application/json, text/event-stream'
  -H "Authorization: Bearer $TOKEN"
)

# The server may answer JSON or SSE frames; collapse both to the payload line.
payload() { python3 -c '
import sys
body = sys.stdin.read()
lines = [l[6:] for l in body.splitlines() if l.startswith("data: ")]
print((lines or [body.strip()])[-1])
'; }

rpc() { # rpc <id> <method> <params-json> [session-id]
  local id="$1" method="$2" params="$3" sid="${4:-}"
  local -a sess=()
  [[ -n "$sid" ]] && sess=(-H "Mcp-Session-Id: $sid")
  curl -sS -X POST "$API/mcp" "${HDRS[@]}" "${sess[@]}" \
    -d "{\"jsonrpc\":\"2.0\",\"id\":$id,\"method\":\"$method\",\"params\":$params}"
}

note() { # note <method> <params-json> <session-id> — notifications carry no id
  local method="$1" params="$2" sid="$3"
  curl -sS -o /dev/null -X POST "$API/mcp" "${HDRS[@]}" -H "Mcp-Session-Id: $sid" \
    -d "{\"jsonrpc\":\"2.0\",\"method\":\"$method\",\"params\":${params:-\{\}}}"
}

echo "== initialize"
sid=$(curl -sS -D - -o /dev/null -X POST "$API/mcp" "${HDRS[@]}" \
  -d '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2026-07-28","capabilities":{},"clientInfo":{"name":"demo","version":"1"}}}' \
  | grep -i '^mcp-session-id:' | cut -d' ' -f2 | tr -d '\r')
echo "session: ${sid:-none}"
[[ -n "$sid" ]] && note notifications/initialized '{}' "$sid"

echo "== whoami"
rpc 3 tools/call '{"name":"whoami","arguments":{}}' "$sid" | payload | cut -c1-300

echo "== tools/list (names only)"
rpc 4 tools/list '{}' "$sid" | payload \
  | tr ',' '\n' | grep -o '"name":"[a-z_0-9]*"' | sort -u | head -70

echo "== create a ticket"
ticket=$(rpc 5 tools/call '{"name":"ticket_create","arguments":{"type":"incident","title":"printer on 3F smokes again","description":"toner seems to be on fire"}}' "$sid" | payload)
num=$(printf '%s' "$ticket" | grep -o 'INC-[0-9]*' | head -1)
echo "created: ${num:-<none>}"

echo "== read the qt://tickets resource"
rpc 6 resources/read "{\"uri\":\"qt://tickets/${num}\"}" "$sid" | payload | cut -c1-200

echo "== run the triage_checklist prompt"
rpc 7 prompts/get "{\"name\":\"triage_checklist\",\"arguments\":{\"ticket\":\"${num}\"}}" "$sid" \
  | payload | cut -c1-200

echo
echo "done — last step: point a real client at $API/mcp (see docs/MCP.md)"
