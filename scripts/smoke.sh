#!/usr/bin/env bash
# End-to-end smoke over HTTP: sign in, mint an API token, use it against the MCP
# endpoint, and confirm RBAC actually blocks a requester. Requires the compose stack.
set -euo pipefail

API="${API:-http://localhost:8090}"
WEB="${WEB:-http://localhost:3000}"
ADMIN_PW="${QUIK_BOOTSTRAP_ADMIN_PASSWORD:-ChangeMe!23}"
REQ_PW="${QUIK_BOOTSTRAP_REQUESTER_PASSWORD:-ChangeMe!23}"
AGENT_PW="${QUIK_BOOTSTRAP_AGENT_PASSWORD:-ChangeMe!23}"

pass=0
fail=0
ok() { echo "  ok   - $1"; pass=$((pass + 1)); }
bad() { echo "  FAIL - $1"; fail=$((fail + 1)); }
check() { # check <label> <expected> <actual>
  if [[ "$2" == "$3" ]]; then ok "$1"; else bad "$1 (expected $2, got $3)"; fi
}

mcp_call() { # mcp_call <token> <tool> [args-json] -> prints JSON result
  local token="$1" tool="$2" jar args='{}'
  [[ $# -ge 3 ]] && args="$3"
  jar="$(mktemp)"
  local init
  init=$(curl -sS -X POST "$API/mcp" -H 'Content-Type: application/json' \
      -H 'Accept: application/json, text/event-stream' \
      -H "Authorization: Bearer $token" -D "$jar" \
      -d '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2026-07-28","capabilities":{},"clientInfo":{"name":"smoke","version":"0"}}}')
  local sid
  sid=$(grep -i '^mcp-session-id:' "$jar" | awk '{print $2}' | tr -d '\r')
  curl -sS -X POST "$API/mcp" -H 'Content-Type: application/json' \
      -H 'Accept: application/json, text/event-stream' \
      -H "Authorization: Bearer $token" ${sid:+-H "Mcp-Session-Id: $sid"} \
      -d "{\"jsonrpc\":\"2.0\",\"id\":2,\"method\":\"tools/call\",\"params\":{\"name\":\"$tool\",\"arguments\":$args}}"
  rm -f "$jar"
}

mcp_raw() { # mcp_raw <token> <method> -> raw JSON-RPC response (for list/read methods)
  local token="$1" method="$2" jar
  jar="$(mktemp)"
  curl -sS -o /dev/null -X POST "$API/mcp" -H 'Content-Type: application/json' \
      -H 'Accept: application/json, text/event-stream' \
      -H "Authorization: Bearer $token" -D "$jar" \
      -d '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2026-07-28","capabilities":{},"clientInfo":{"name":"smoke","version":"0"}}}'
  local sid
  sid=$(grep -i '^mcp-session-id:' "$jar" | awk '{print $2}' | tr -d '\r')
  curl -sS -X POST "$API/mcp" -H 'Content-Type: application/json' \
      -H 'Accept: application/json, text/event-stream' \
      -H "Authorization: Bearer $token" ${sid:+-H "Mcp-Session-Id: $sid"} \
      -d "{\"jsonrpc\":\"2.0\",\"id\":2,\"method\":\"$method\",\"params\":{}}"
  rm -f "$jar"
}

echo "quikticket smoke: $API (web $WEB)"
echo
echo "ops endpoints"
for path in healthz readyz version metrics; do
  code=$(curl -s -o /dev/null -w '%{http_code}' "$API/$path")
  check "GET /$path" 200 "$code"
done
check "GET /api/v1/stats" 200 "$(curl -s -o /dev/null -w '%{http_code}' "$API/api/v1/stats")"
check "GET /web overview" 200 "$(curl -s -o /dev/null -w '%{http_code}' "$WEB/")"
check "GET /web login" 200 "$(curl -s -o /dev/null -w '%{http_code}' "$WEB/login")"

echo
echo "MCP refuses anonymous identity"
# Two legitimate shapes depending on QUIK_MCP_REQUIRE_TOKEN: dev mode allows
# the connection and whoami reports authenticated:false; hardened deployments
# reject the handshake outright with missing_token. Either way an anonymous
# caller must never resolve to an actor.
anon=$(mcp_call "" "whoami")
if grep -q '"authenticated":false' <<<"$anon"; then ok "anonymous whoami reports unauthenticated"
elif grep -q '"code":"missing_token"' <<<"$anon"; then ok "anonymous MCP connection rejected (token required)"
else bad "anonymous whoami: ${anon:0:160}"; fi

echo
echo "sign in as admin"
login=$(curl -sS -c /tmp/qt-admin.jar -X POST "$API/api/v1/auth/login" \
  -H 'Content-Type: application/json' \
  -d "{\"email\":\"admin@demo.local\",\"password\":\"$ADMIN_PW\",\"tenant\":\"demo\"}")
csrf=$(python3 -c 'import json,sys;print(json.loads(sys.argv[1]).get("csrf_token",""))' "$login")
[[ -n "$csrf" ]] && ok "admin login returned a csrf token" || bad "admin login: ${login:0:160}"
who=$(curl -sS -b /tmp/qt-admin.jar "$API/api/v1/whoami")
if grep -q '"role":"admin"' <<<"$who"; then ok "whoami shows the admin role"; else bad "whoami: ${who:0:160}"; fi

echo
echo "sign in through the SvelteKit form action"
# Kit 3 rejects mutating requests whose Origin is not "self"; a plain-HTTP Compose
# stack needs that origin baked into the web image (see web/vite.config.ts).
weblogin=$(curl -sS -c /tmp/qt-web.jar -o /dev/null -w '%{http_code}' -X POST "$WEB/login?/login" \
  -H 'Content-Type: application/x-www-form-urlencoded' -H "Origin: $WEB" -H 'Accept: text/html' \
  --data-urlencode "email=admin@demo.local" --data-urlencode "password=$ADMIN_PW" \
  --data-urlencode "tenant=demo")
check "POST /login?/login" 303 "$weblogin"
if grep -q qt_session /tmp/qt-web.jar; then ok "session cookie set by the web server"; else bad "no qt_session cookie"; fi
# Prove the session end-to-end through the web server's own SSR (it forwards
# the cookie to the API server-side). Replaying the jar directly against $API
# only works when web and api share a hostname — true on the laptop
# (both localhost), false on the compose network — so ask the web server.
webwho=$(curl -sS -b /tmp/qt-web.jar -o /dev/null -w '%{http_code}' "$WEB/admin")
if [[ "$webwho" == "200" ]]; then ok "web session is valid end-to-end (admin page renders)"; else bad "web session: admin page returned $webwho"; fi
tok_page=$(curl -s -b /tmp/qt-web.jar -o /tmp/qt-tokens.html -w '%{http_code}' "$WEB/admin/tokens")
check "GET /admin/tokens as admin" 200 "$tok_page"
if grep -q 'admin@demo.local' /tmp/qt-tokens.html; then ok "tokens page rendered the signed-in user"; else bad "tokens page did not render the user"; fi

echo
echo "bad password is rejected identically"
badpw=$(curl -s -o /dev/null -w '%{http_code}' -X POST "$API/api/v1/auth/login" \
  -H 'Content-Type: application/json' -d '{"email":"admin@demo.local","password":"nope","tenant":"demo"}')
check "wrong password" 401 "$badpw"

echo
echo "write without CSRF is refused"
nocsrf=$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-admin.jar -X POST "$API/api/v1/auth/logout" \
  -H 'Content-Type: application/json' -d '{}')
check "cookie POST without csrf" 403 "$nocsrf"

echo
echo "mint an MCP token"
tok_name="smoke-mcp-$(date +%s)"
tok=$(curl -sS -b /tmp/qt-admin.jar -X POST "$API/api/v1/tokens" \
  -H "X-CSRF-Token: $csrf" -H 'Content-Type: application/json' \
  -d "{\"name\":\"$tok_name\",\"scopes\":[\"tickets:read\",\"cmdb:read\"],\"expires_in\":\"720h\"}")
token=$(python3 -c 'import json,sys;print(json.loads(sys.argv[1]).get("token",""))' "$tok")
tok_id=$(python3 -c 'import json,sys;print(json.loads(sys.argv[1]).get("id",""))' "$tok")
[[ -n "$token" ]] && ok "token minted (${token:0:12}…)" || bad "mint: ${tok:0:160}"

echo
echo "drive MCP with that token"
mcp_who=$(mcp_call "$token" "whoami")
if grep -q '"role":"admin"' <<<"$mcp_who"; then ok "mcp whoami resolved the token identity"; else bad "mcp whoami: ${mcp_who:0:200}"; fi
perm=$(mcp_call "$token" "permissions_check" '{"permission":"tickets:read"}')
if grep -q '"allowed":true' <<<"$perm"; then ok "permissions_check grants a scoped permission"; else bad "permissions_check: ${perm:0:200}"; fi
denied=$(mcp_call "$token" "permissions_check" '{"permission":"token:manage"}')
if grep -q '"allowed":false' <<<"$denied"; then ok "permissions_check honours scope narrowing"; else bad "scope narrowing: ${denied:0:200}"; fi

echo
echo "requester signs in"
rlogin=$(curl -sS -c /tmp/qt-req.jar -X POST "$API/api/v1/auth/login" -H 'Content-Type: application/json' \
  -d "{\"email\":\"requester@demo.local\",\"password\":\"$REQ_PW\",\"tenant\":\"demo\"}")
rcsrf=$(python3 -c 'import json,sys;print(json.loads(sys.argv[1]).get("csrf_token",""))' "$rlogin")
rcsrf="${rcsrf:-none}"

echo
echo "tickets over REST"
schema=$(curl -sS -b /tmp/qt-admin.jar "$API/api/v1/ticket-schema")
if grep -q '"incident"' <<<"$schema" && grep -q 'resolution_code' <<<"$schema"; then
  ok "ticket schema lists types and custom fields"
else bad "schema: ${schema:0:160}"; fi
ts=$(date +%s)
tkt=$(curl -sS -b /tmp/qt-admin.jar -X POST "$API/api/v1/tickets" \
  -H "X-CSRF-Token: $csrf" -H 'Content-Type: application/json' \
  -d "{\"type\":\"incident\",\"title\":\"smoke incident $ts\",\"impact\":\"high\",\"urgency\":\"critical\",\"tags\":[\"smoke\"]}")
tid=$(python3 -c 'import json,sys;print(json.loads(sys.argv[1]).get("id",""))' "$tkt")
tnum=$(python3 -c 'import json,sys;print(json.loads(sys.argv[1]).get("number",""))' "$tkt")
if [[ "$tid" != "" && "$tnum" == INC-* ]]; then ok "created $tnum over REST"; else bad "create: ${tkt:0:200}"; fi
code=$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-admin.jar "$API/api/v1/tickets/$tid")
check "GET /tickets/{id}" 200 "$code"
code=$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-admin.jar "$API/api/v1/tickets?q=%22smoke%20incident%22")
check "full-text search finds it" 200 "$code"
code=$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-admin.jar -X POST "$API/api/v1/tickets/$tid/transition" \
  -H "X-CSRF-Token: $csrf" -H 'Content-Type: application/json' -d '{"to":"closed"}')
check "illegal transition rejected" 422 "$code"
code=$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-admin.jar -X POST "$API/api/v1/tickets/$tid/transition" \
  -H "X-CSRF-Token: $csrf" -H 'Content-Type: application/json' -d '{"to":"in_progress"}')
check "legal transition accepted" 200 "$code"
code=$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-admin.jar "$API/api/v1/tickets/$tid/transitions")
check "allowed moves listed" 200 "$code"
code=$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-admin.jar "$API/api/v1/tickets/queue")
check "my queue" 200 "$code"

echo
echo "tickets over MCP with the read-only token"
mcp_search=$(mcp_call "$token" "tickets_search" "{\"tag\":[\"smoke\"]}")
if grep -q "$tnum" <<<"$mcp_search"; then ok "MCP search sees the smoke ticket"; else bad "mcp search: ${mcp_search:0:200}"; fi
mcp_get=$(mcp_call "$token" "ticket_get" "{\"id\":\"$tnum\"}")
if grep -q '"status":"in_progress"' <<<"$mcp_get"; then ok "MCP get reflects the transition"; else bad "mcp get: ${mcp_get:0:200}"; fi
mcp_new=$(mcp_call "$token" "ticket_create" '{"type":"incident","title":"must be refused"}')
if grep -q '"isError":true' <<<"$mcp_new" && grep -q 'tickets:create' <<<"$mcp_new"; then
  ok "scoped token cannot create over MCP"
else bad "mcp create should be refused: ${mcp_new:0:200}"; fi

echo
echo "requester cannot see or move someone else's ticket"
rq_created=$(curl -sS -b /tmp/qt-req.jar -X POST "$API/api/v1/tickets" \
  -H "X-CSRF-Token: $rcsrf" -H 'Content-Type: application/json' \
  -d '{"type":"incident","title":"requester owns this one"}')
rq_id=$(python3 -c 'import json,sys;print(json.loads(sys.argv[1]).get("id",""))' "$rq_created")
[[ -n "$rq_id" ]] && ok "requester opened a ticket" || bad "requester create: ${rq_created:0:160}"
code=$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-req.jar "$API/api/v1/tickets/$tid")
check "foreign ticket reads as missing" 404 "$code"
code=$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-req.jar -X POST "$API/api/v1/tickets/$rq_id/transition" \
  -H "X-CSRF-Token: $rcsrf" -H 'Content-Type: application/json' -d '{"to":"in_progress"}')
check "requester cannot transition" 403 "$code"

echo
echo "day 4: routing, queues, notifications"
groups=$(curl -sS -b /tmp/qt-admin.jar "$API/api/v1/groups")
if grep -q 'Network Team' <<<"$groups" && grep -q 'Service Desk' <<<"$groups"; then
  ok "seeded groups present"
else bad "groups: ${groups:0:200}"; fi
rules=$(curl -sS -b /tmp/qt-admin.jar "$API/api/v1/routing-rules")
if grep -q 'network-to-specialists' <<<"$rules"; then ok "seeded routing rules present"; else bad "rules: ${rules:0:200}"; fi
code=$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-req.jar "$API/api/v1/routing-rules")
check "requester cannot read the rulebook" 403 "$code"

agent_login=$(curl -sS -c /tmp/qt-agent.jar -X POST "$API/api/v1/auth/login" \
  -H 'Content-Type: application/json' \
  -d "{\"email\":\"agent@demo.local\",\"password\":\"$AGENT_PW\",\"tenant\":\"demo\"}")
acsrf=$(python3 -c 'import json,sys;print(json.loads(sys.argv[1]).get("csrf_token",""))' "$agent_login")
[[ -n "$acsrf" ]] && ok "agent login" || bad "agent login: ${agent_login:0:160}"

# open stream first, then create work for it: proves the push path, not polling
curl -sS -N --max-time 8 -b /tmp/qt-agent.jar "$API/api/v1/events/stream" > /tmp/qt-sse.txt 2>/dev/null &
sse_pid=$!
sleep 1
net_tkt=$(curl -sS -b /tmp/qt-admin.jar -X POST "$API/api/v1/tickets" \
  -H "X-CSRF-Token: $csrf" -H 'Content-Type: application/json' \
  -d "{\"type\":\"incident\",\"title\":\"smoke routed $ts\",\"category\":\"network\",\"tags\":[\"smoke\"]}")
net_q=$(python3 -c 'import json,sys;print(json.loads(sys.argv[1]).get("queue_name",""))' "$net_tkt")
net_a=$(python3 -c 'import json,sys;print(json.loads(sys.argv[1]).get("assignee_id",""))' "$net_tkt")
check "rule routed to network-team queue" network-team "$net_q"
[[ -n "$net_a" ]] && ok "rule assigned an owner ($net_a)" || bad "routing left it unassigned: ${net_tkt:0:200}"
qpage=$(curl -sS -b /tmp/qt-admin.jar "$API/api/v1/tickets?queue=network-team")
if grep -q 'smoke routed' <<<"$qpage"; then ok "queue filter finds the routed ticket"; else bad "queue filter: ${qpage:0:200}"; fi

# worker (2s interval) fans the outbox into the agent's inbox; SSE must carry it
sleep 5
ainbox=$(curl -sS -b /tmp/qt-agent.jar "$API/api/v1/notifications")
if grep -q '"unread": *[1-9]' <<<"$ainbox"; then ok "assignee has unread notifications"; else bad "agent inbox: ${ainbox:0:200}"; fi
wait $sse_pid 2>/dev/null || true
if grep -q 'event: ready' /tmp/qt-sse.txt; then ok "SSE stream opened with a ready frame"; else bad "SSE ready: $(head -c 160 /tmp/qt-sse.txt)"; fi
if grep -q 'event: notification' /tmp/qt-sse.txt; then ok "SSE pushed the live notification"; else bad "SSE push: $(head -c 160 /tmp/qt-sse.txt)"; fi

putprefs=$(curl -sS -b /tmp/qt-agent.jar -X PUT "$API/api/v1/notifications/prefs" \
  -H "X-CSRF-Token: $acsrf" -H 'Content-Type: application/json' \
  -d '{"channels":{"in_app":true,"email":true},"digest":"daily"}')
if grep -q '"digest":"daily"' <<<"$putprefs"; then ok "prefs round-trip"; else bad "prefs: ${putprefs:0:160}"; fi

# MCP parity: same data through the tool surface with an admin-scope token
tok2=$(curl -sS -b /tmp/qt-admin.jar -X POST "$API/api/v1/tokens" \
  -H "X-CSRF-Token: $csrf" -H 'Content-Type: application/json' \
  -d "{\"name\":\"smoke-mcp-routing-$(date +%s)\"}")
tok2_val=$(python3 -c 'import json,sys;print(json.loads(sys.argv[1]).get("token",""))' "$tok2")
tok2_id=$(python3 -c 'import json,sys;print(json.loads(sys.argv[1]).get("id",""))' "$tok2")
mcp_q=$(mcp_call "$tok2_val" "queues_list")
if grep -q 'network-team' <<<"$mcp_q"; then ok "MCP queues_list sees the queues"; else bad "mcp queues: ${mcp_q:0:200}"; fi
mcp_inbox=$(mcp_call "$tok2_val" "queue_my_inbox")
if grep -q '"count":' <<<"$mcp_inbox"; then ok "MCP queue_my_inbox responds"; else bad "mcp inbox: ${mcp_inbox:0:200}"; fi
mcp_notif=$(mcp_call "$tok2_val" "notification_preferences_get")
if grep -q '"prefs"' <<<"$mcp_notif"; then ok "MCP notification_preferences_get"; else bad "mcp prefs: ${mcp_notif:0:200}"; fi
# ---------------------------------------------------------------------------
# Day 5: SLA engine — calendars, policies, timers, breach reporting, MCP parity
echo
echo "SLA engine"
sla_cal=$(curl -sS -b /tmp/qt-admin.jar -X PUT "$API/api/v1/sla/calendars/smoke-8x5" \
  -H "X-CSRF-Token: $csrf" -H 'Content-Type: application/json' \
  -d '{"timezone":"UTC","hours":{"mon":[{"start":"08:00","end":"17:00"}],"tue":[{"start":"08:00","end":"17:00"}],"wed":[{"start":"08:00","end":"17:00"}],"thu":[{"start":"08:00","end":"17:00"}],"fri":[{"start":"08:00","end":"17:00"}]},"exceptions":[{"day":"2026-12-25","name":"Christmas"}]}')
if grep -q '"id"' <<<"$sla_cal"; then ok "calendar created"; else bad "calendar: ${sla_cal:0:160}"; fi
sla_pol=$(curl -sS -b /tmp/qt-admin.jar -X PUT "$API/api/v1/sla/policies/smoke-crit" \
  -H "X-CSRF-Token: $csrf" -H 'Content-Type: application/json' \
  -d '{"sort":5,"conditions":[{"field":"priority","op":"eq","value":"critical"}],"calendar":"smoke-8x5","first_response_minutes":240,"resolution_minutes":1440}')
sla_pol_id=$(python3 -c 'import json,sys;print(json.loads(sys.argv[1]).get("id",""))' "$sla_pol")
if [[ -n "$sla_pol_id" ]]; then ok "policy created"; else bad "policy: ${sla_pol:0:160}"; fi
if grep -q 'smoke-crit' <<<"$(curl -sS -b /tmp/qt-admin.jar "$API/api/v1/sla/policies")"; then ok "policy listed"; else bad "policy list"; fi
if grep -q 'smoke-8x5' <<<"$(curl -sS -b /tmp/qt-admin.jar "$API/api/v1/sla/calendars")"; then ok "calendar listed"; else bad "calendar list"; fi
if grep -q '"running"' <<<"$(curl -sS -b /tmp/qt-admin.jar "$API/api/v1/sla/timers")"; then ok "seeded tickets carry live timers"; else bad "no running timers (seed SLA missing?)"; fi
sla_tkt=$(curl -sS -b /tmp/qt-admin.jar -X POST "$API/api/v1/tickets" \
  -H "X-CSRF-Token: $csrf" -H 'Content-Type: application/json' \
  -d '{"type":"incident","title":"smoke: sla probe","priority":"critical"}')
sla_num=$(python3 -c 'import json,sys;print(json.loads(sys.argv[1]).get("number",""))' "$sla_tkt")
sla_view=$(curl -sS -b /tmp/qt-admin.jar "$API/api/v1/tickets/$sla_num/sla")
if grep -q 'first_response' <<<"$sla_view" && grep -q 'smoke-crit' <<<"$sla_view"; then ok "ticket $sla_num matched smoke-crit"; else bad "ticket sla: ${sla_view:0:200}"; fi
if grep -q 'attainment_percent' <<<"$(curl -sS -b /tmp/qt-admin.jar "$API/api/v1/sla/report?days=7")"; then ok "sla report"; else bad "report"; fi
if grep -q '"recomputed"' <<<"$(curl -sS -b /tmp/qt-admin.jar -X POST "$API/api/v1/sla/recalc" -H "X-CSRF-Token: $csrf")"; then ok "sla recalc"; else bad "recalc"; fi
rc_sla=$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-req.jar "$API/api/v1/sla/policies")
check "requester GET /sla/policies" 403 "$rc_sla"
mcp_sla=$(mcp_call "$tok2_val" "sla_status" "{\"ticket\":\"$sla_num\"}")
if grep -q 'smoke-crit' <<<"$mcp_sla"; then ok "MCP sla_status parity"; else bad "mcp sla_status: ${mcp_sla:0:200}"; fi
mcp_srep=$(mcp_call "$tok2_val" "sla_report" '{"days":7}')
if grep -q 'attainment_percent' <<<"$mcp_srep"; then ok "MCP sla_report parity"; else bad "mcp sla_report: ${mcp_srep:0:200}"; fi
code=$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-admin.jar -X DELETE "$API/api/v1/sla/policies/$sla_pol_id" -H "X-CSRF-Token: $csrf")
check "DELETE /sla/policies/{id}" 204 "$code"
code=$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-admin.jar -X DELETE "$API/api/v1/sla/policies/$sla_pol_id" -H "X-CSRF-Token: $csrf")
check "second DELETE /sla/policies" 404 "$code"
echo
echo "cmdb: registry, blast radius, discovery (Day 6)"
if grep -q '"Server"' <<<"$(curl -sS -b /tmp/qt-admin.jar "$API/api/v1/cmdb/types")"; then ok "ci types seeded"; else bad "ci types"; fi
for ci_spec in '{"name":"smoke-portal","type":"Service","criticality":"critical"}' '{"name":"smoke-app","type":"Application"}' '{"name":"smoke-db","type":"Database","criticality":"critical"}'; do
  code=$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-admin.jar -X POST "$API/api/v1/cmdb/cis" -H "X-CSRF-Token: $csrf" -H 'Content-Type: application/json' -d "$ci_spec")
  [[ "$code" == 201 || "$code" == 400 ]] || bad "create $ci_spec -> $code"
done
ok "smoke CIs created (or already present)"
code=$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-admin.jar -X POST "$API/api/v1/cmdb/cis" -H "X-CSRF-Token: $csrf" -H 'Content-Type: application/json' -d '{"name":"smoke-db","type":"Database"}')
check "duplicate CI rejected" 400 "$code"
curl -sS -o /dev/null -b /tmp/qt-admin.jar -X POST "$API/api/v1/cmdb/relationships" -H "X-CSRF-Token: $csrf" -H 'Content-Type: application/json' \
  -d '{"source":"smoke-portal","relation":"depends_on","target":"smoke-app"}'
code=$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-admin.jar -X POST "$API/api/v1/cmdb/relationships" -H "X-CSRF-Token: $csrf" -H 'Content-Type: application/json' \
  -d '{"source":"smoke-app","relation":"depends_on","target":"smoke-db"}')
check "relationship added" 200 "$code"
code=$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-admin.jar -X POST "$API/api/v1/cmdb/relationships" -H "X-CSRF-Token: $csrf" -H 'Content-Type: application/json' \
  -d '{"source":"smoke-db","relation":"depends_on","target":"smoke-portal"}')
check "cycle rejected" 400 "$code"
impact=$(curl -sS -b /tmp/qt-admin.jar "$API/api/v1/cmdb/impact/smoke-db")
if grep -q 'smoke-app' <<<"$impact" && grep -q 'smoke-portal' <<<"$impact"; then ok "blast radius from smoke-db lists both consumers"; else bad "impact: ${impact:0:200}"; fi
if grep -q '"cis"' <<<"$(curl -sS -b /tmp/qt-admin.jar "$API/api/v1/cmdb/graph")"; then ok "cmdb graph"; else bad "graph"; fi
if grep -q 'smoke-window' <<<"$(curl -sS -b /tmp/qt-admin.jar -X PUT "$API/api/v1/cmdb/windows/smoke-window" -H "X-CSRF-Token: $csrf" -H 'Content-Type: application/json' \
  -d "{\"start_at\":\"2030-01-01T02:00:00Z\",\"end_at\":\"2030-01-01T04:00:00Z\",\"ci_ids\":[\"smoke-db\"]}" && curl -sS -b /tmp/qt-admin.jar "$API/api/v1/cmdb/windows")"; then ok "maintenance window"; else bad "window"; fi
curl -sS -o /dev/null -b /tmp/qt-admin.jar -X PUT "$API/api/v1/cmdb/contracts/CT-SMOKE" -H "X-CSRF-Token: $csrf" -H 'Content-Type: application/json' -d '{"title":"smoke support","vendor":"Acme"}'
if grep -q 'AST-SMOKE' <<<"$(curl -sS -b /tmp/qt-admin.jar -X PUT "$API/api/v1/cmdb/assets/AST-SMOKE" -H "X-CSRF-Token: $csrf" -H 'Content-Type: application/json' \
  -d '{"name":"smoke laptop","ci":"smoke-db","contract":"CT-SMOKE","status":"deployed"}' && curl -sS -b /tmp/qt-admin.jar "$API/api/v1/cmdb/assets?q=smoke")"; then ok "asset ledger"; else bad "assets"; fi
disc=$(curl -sS -b /tmp/qt-admin.jar -X POST "$API/api/v1/discovery/inventory" -H "X-CSRF-Token: $csrf" -H 'Content-Type: application/json' \
  -d '{"items":[{"sys_id":"smoke-agent-1","name":"smoke-discovered","type":"Server","attributes":{"agent":"smoke"}}]}')
if grep -q '"created":1' <<<"$disc"; then ok "discovery upsert"; else bad "discovery: ${disc:0:200}"; fi
rc_cmdb=$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-req.jar "$API/api/v1/cmdb/cis")
check "requester GET /cmdb/cis" 403 "$rc_cmdb"
code=$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-admin.jar -X POST "$API/api/v1/tickets/$sla_num/cis" -H "X-CSRF-Token: $csrf" -H 'Content-Type: application/json' -d '{"ci":"smoke-db"}')
check "link CI to ticket $sla_num" 204 "$code"
if grep -q 'smoke: sla probe' <<<"$(curl -sS -b /tmp/qt-admin.jar "$API/api/v1/cmdb/cis/smoke-db/tickets")"; then ok "CI incident history"; else bad "ci tickets"; fi
mcp_ci=$(mcp_call "$tok2_val" "cmdb_search" '{"q":"smoke-app"}')
if grep -q 'smoke-app' <<<"$mcp_ci"; then ok "MCP cmdb_search parity"; else bad "mcp cmdb_search: ${mcp_ci:0:200}"; fi
mcp_imp=$(mcp_call "$tok2_val" "ci_impact_analysis" '{"ci":"smoke-db"}')
if grep -q 'smoke-portal' <<<"$mcp_imp"; then ok "MCP ci_impact_analysis parity"; else bad "mcp impact: ${mcp_imp:0:200}"; fi
if curl -sS -b /tmp/qt-web.jar -o /dev/null -w '%{http_code}' "$WEB/cmdb" | grep -q 200; then ok "GET /web /cmdb"; else bad "web /cmdb"; fi
if curl -sS -b /tmp/qt-web.jar -o /dev/null -w '%{http_code}' "$WEB/changes" | grep -q 200; then ok "GET /web /changes"; else bad "web /changes"; fi
if curl -sS -b /tmp/qt-web.jar -o /dev/null -w '%{http_code}' "$WEB/changes/CHG-1001" | grep -q 200; then ok "GET /web /changes/CHG-1001"; else bad "web /changes detail"; fi
# tidy the smoke world so the run is repeatable
for name in smoke-portal smoke-app smoke-db smoke-discovered; do
  curl -sS -o /dev/null -b /tmp/qt-admin.jar -X DELETE "$API/api/v1/cmdb/cis/$name" -H "X-CSRF-Token: $csrf"
done
win_id=$(curl -sS -b /tmp/qt-admin.jar "$API/api/v1/cmdb/windows" | python3 -c 'import json,sys;print(next((w["id"] for w in json.load(sys.stdin).get("windows",[]) if w["name"]=="smoke-window"),""))' 2>/dev/null || true)
if [[ -n "$win_id" ]]; then curl -sS -o /dev/null -b /tmp/qt-admin.jar -X DELETE "$API/api/v1/cmdb/windows/$win_id" -H "X-CSRF-Token: $csrf"; fi
ast_id=$(curl -sS -b /tmp/qt-admin.jar "$API/api/v1/cmdb/assets?q=smoke" | python3 -c 'import json,sys;print(next((a["id"] for a in json.load(sys.stdin).get("assets",[]) if a["asset_tag"]=="AST-SMOKE"),""))' 2>/dev/null || true)
if [[ -n "$ast_id" ]]; then curl -sS -o /dev/null -b /tmp/qt-admin.jar -X DELETE "$API/api/v1/cmdb/assets/$ast_id" -H "X-CSRF-Token: $csrf"; fi
con_id=$(curl -sS -b /tmp/qt-admin.jar "$API/api/v1/cmdb/contracts" | python3 -c 'import json,sys;print(next((c["id"] for c in json.load(sys.stdin).get("contracts",[]) if c["number"]=="CT-SMOKE"),""))' 2>/dev/null || true)
if [[ -n "$con_id" ]]; then curl -sS -o /dev/null -b /tmp/qt-admin.jar -X DELETE "$API/api/v1/cmdb/contracts/$con_id" -H "X-CSRF-Token: $csrf"; fi

curl -sS -o /dev/null -b /tmp/qt-admin.jar -X DELETE "$API/api/v1/tokens/$tok2_id" -H "X-CSRF-Token: $csrf"
rm -f /tmp/qt-agent.jar /tmp/qt-sse.txt

echo
echo "changes: intake, CAB, conflicts (Day 7)"
mlogin=$(curl -sS -c /tmp/qt-mgr.jar -X POST "$API/api/v1/auth/login" -H 'Content-Type: application/json' \
  -d "{\"email\":\"manager@demo.local\",\"password\":\"$ADMIN_PW\",\"tenant\":\"demo\"}")
mcsrf=$(python3 -c 'import json,sys;print(json.loads(sys.argv[1]).get("csrf_token",""))' "$mlogin")
[[ -n "$mcsrf" ]] && ok "manager sign-in" || bad "manager login: ${mlogin:0:160}"

steps=$(curl -sS -b /tmp/qt-admin.jar "$API/api/v1/changes/CHG-1001/approvals" \
  | python3 -c 'import json,sys;print(len(json.load(sys.stdin).get("steps",[])))' 2>/dev/null || echo 0)
check "CHG-1001 (critical service) needs 2 approvals" 2 "$steps"
first=$(curl -sS -b /tmp/qt-admin.jar "$API/api/v1/changes/CHG-1001/approvals" \
  | python3 -c 'import json,sys;d=json.load(sys.stdin);print(d["steps"][0]["approver_kind"] if d.get("steps") else "")' 2>/dev/null || true)
check "step 1 is the named service owner" user "$first"
if grep -q 'Database host patching' <<<"$(curl -sS -b /tmp/qt-admin.jar "$API/api/v1/changes/CHG-1002")"; then
  ok "maintenance-window conflict flagged on CHG-1002"; else bad "CHG-1002 conflict report missing"; fi
check "live conflict re-scan" 200 "$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-admin.jar "$API/api/v1/changes/CHG-1002/conflicts")"
if grep -q '"state":"approve"' <<<"$(curl -sS -b /tmp/qt-admin.jar "$API/api/v1/changes/CHG-1004")"; then
  ok "standard change pre-approved through its model"; else bad "CHG-1004 not auto-approved"; fi
check "emergency change awaiting CAB" 200 "$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-admin.jar "$API/api/v1/changes/CHG-1003/approvals")"
check "requester GET /changes" 403 "$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-req.jar "$API/api/v1/changes")"

cts=$(date +%s)
chg=$(curl -sS -b /tmp/qt-admin.jar -X POST "$API/api/v1/changes" -H "X-CSRF-Token: $csrf" -H 'Content-Type: application/json' \
  -d "{\"short_description\":\"smoke change $cts\",\"risk\":\"high\",\"impact\":\"critical\",\"implementation_plan\":\"do it\",\"backout_plan\":\"undo it\"}")
cnum=$(python3 -c 'import json,sys;print(json.loads(sys.argv[1]).get("number",""))' "$chg")
[[ "$cnum" == CHG-* ]] && ok "drafted $cnum" || bad "change create: ${chg:0:200}"
check "implement before approval refused" 409 "$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-admin.jar -X POST "$API/api/v1/changes/$cnum/transition" \
  -H "X-CSRF-Token: $csrf" -H 'Content-Type: application/json' -d '{"to":"implement"}')"
check "submit for approval" 200 "$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-admin.jar -X POST "$API/api/v1/changes/$cnum/submit" -H "X-CSRF-Token: $csrf")"
check "non-candidate approve refused" 403 "$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-admin.jar -X POST "$API/api/v1/changes/$cnum/approve" \
  -H "X-CSRF-Token: $csrf" -H 'Content-Type: application/json' -d '{"comment":"wrong seat"}')"
if grep -q "$cnum" <<<"$(curl -sS -b /tmp/qt-mgr.jar "$API/api/v1/approvals/pending")"; then
  ok "manager inbox lists $cnum"; else bad "manager inbox misses $cnum"; fi
o1=$(curl -sS -b /tmp/qt-mgr.jar -X POST "$API/api/v1/changes/$cnum/approve" -H "X-CSRF-Token: $mcsrf" \
  -H 'Content-Type: application/json' -d '{"comment":"step one"}' | python3 -c 'import json,sys;print(json.load(sys.stdin).get("outcome",""))')
o2=$(curl -sS -b /tmp/qt-mgr.jar -X POST "$API/api/v1/changes/$cnum/approve" -H "X-CSRF-Token: $mcsrf" \
  -H 'Content-Type: application/json' -d '{"comment":"step two"}' | python3 -c 'import json,sys;print(json.load(sys.stdin).get("outcome",""))')
check "sequential: first approve stays pending" pending "$o1"
check "sequential: second approve completes" approved "$o2"
check "no decision after completion" 409 "$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-mgr.jar -X POST "$API/api/v1/changes/$cnum/approve" \
  -H "X-CSRF-Token: $mcsrf" -H 'Content-Type: application/json' -d '{}')"
check "implement after approval" 200 "$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-admin.jar -X POST "$API/api/v1/changes/$cnum/transition" \
  -H "X-CSRF-Token: $csrf" -H 'Content-Type: application/json' -d '{"to":"implement"}')"
check "audit trail present" 200 "$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-admin.jar "$API/api/v1/changes/$cnum/audit")"

echo
echo "changes over MCP (Day 7 parity)"
tok3=$(curl -sS -b /tmp/qt-admin.jar -X POST "$API/api/v1/tokens" -H "X-CSRF-Token: $csrf" -H 'Content-Type: application/json' \
  -d "{\"name\":\"smoke-change-$(date +%s)\",\"scopes\":[\"change:read\",\"change:create\"],\"expires_in\":\"1h\"}")
tok3_val=$(python3 -c 'import json,sys;print(json.loads(sys.argv[1]).get("token",""))' "$tok3")
tok3_id=$(python3 -c 'import json,sys;print(json.loads(sys.argv[1]).get("id",""))' "$tok3")
mcp_chg=$(mcp_call "$tok3_val" "change_search" '{"q":"smoke change"}')
if grep -q "$cnum" <<<"$mcp_chg"; then ok "MCP change_search finds $cnum"; else bad "mcp change search: ${mcp_chg:0:200}"; fi
# A fresh change created over MCP itself, so this check never depends on what
# an earlier smoke run left behind. High risk → CAB seats are managers; the
# admin behind tok3 is not a candidate, so its approve must be refused.
mcp_new=$(mcp_call "$tok3_val" "change_create" "{\"short_description\":\"smoke mcp gate $(date +%s)\",\"risk\":\"high\",\"implementation_plan\":\"do\",\"backout_plan\":\"undo\"}")
mcp_cnum=$(grep -o 'CHG-[0-9]*' <<<"$mcp_new" | head -1)
mcp_call "$tok3_val" "change_submit_for_approval" "{\"change\":\"$mcp_cnum\"}" >/dev/null
mcp_denied=$(mcp_call "$tok3_val" "change_approve" "{\"change\":\"$mcp_cnum\"}")
if grep -q '"isError":true' <<<"$mcp_denied" && grep -q 'may decide' <<<"$mcp_denied"; then
  ok "MCP approvals are candidate-gated ($mcp_cnum: admin is not the CAB seat)"; else bad "mcp approve should be refused on $mcp_cnum: ${mcp_denied:0:200}"; fi
curl -sS -o /dev/null -b /tmp/qt-admin.jar -X DELETE "$API/api/v1/tokens/$tok3_id" -H "X-CSRF-Token: $csrf"

echo
echo "catalog, KB, AI (Day 8)"
d8login=$(curl -sS -c /tmp/qt-d8.jar -X POST "$API/api/v1/auth/login" -H 'Content-Type: application/json' \
  -d "{\"email\":\"agent@demo.local\",\"password\":\"$AGENT_PW\",\"tenant\":\"demo\"}")
d8csrf=$(python3 -c 'import json,sys;print(json.loads(sys.argv[1]).get("csrf_token",""))' "$d8login")

cat_json=$(curl -sS -b /tmp/qt-req.jar "$API/api/v1/catalog")
if grep -q 'New Laptop' <<<"$cat_json"; then ok "requester browses the catalog"; else bad "catalog: ${cat_json:0:160}"; fi
code=$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-req.jar -X POST "$API/api/v1/catalog/orders" -H "X-CSRF-Token: $rcsrf" \
  -H 'Content-Type: application/json' -d '{"reason":"smoke","items":[{"item":"New Laptop","quantity":1,"form_data":{}}]}')
check "order missing a required field" 400 "$code"

d8ord=$(curl -sS -b /tmp/qt-req.jar -X POST "$API/api/v1/catalog/orders" -H "X-CSRF-Token: $rcsrf" -H 'Content-Type: application/json' \
  -d '{"reason":"smoke onboarding","items":[{"item":"New Laptop","quantity":1,"form_data":{"model":"ThinkPad T14","reason":"new hire"}}]}' \
  | python3 -c 'import json,sys;print(json.load(sys.stdin).get("number",""))')
state=$(curl -sS -b /tmp/qt-req.jar "$API/api/v1/catalog/orders/$d8ord" | python3 -c 'import json,sys;print(json.load(sys.stdin).get("state",""))')
check "new order waits for the manager" pending_approval "$state"
check "requester cannot approve an order" 403 "$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-req.jar -X POST "$API/api/v1/catalog/orders/$d8ord/approve" \
  -H "X-CSRF-Token: $rcsrf" -H 'Content-Type: application/json' -d '{}')"
if grep -q "$d8ord" <<<"$(curl -sS -b /tmp/qt-mgr.jar "$API/api/v1/approvals/pending")"; then
  ok "manager inbox lists $d8ord"; else bad "manager inbox misses $d8ord"; fi
curl -sS -o /dev/null -b /tmp/qt-mgr.jar -X POST "$API/api/v1/catalog/orders/$d8ord/approve" -H "X-CSRF-Token: $mcsrf" \
  -H 'Content-Type: application/json' -d '{"comment":"welcome aboard"}'
ord_view=$(curl -sS -b /tmp/qt-mgr.jar "$API/api/v1/catalog/orders/$d8ord")
if grep -q '"state":"fulfilled"' <<<"$ord_view" && grep -q '"request_ticket_number":"REQ' <<<"$ord_view"; then
  ok "approved order fulfills with a parent REQ ticket"
else bad "order after approval: ${ord_view:0:220}"; fi
if grep -q '"tasks"' <<<"$ord_view" && grep -q '"desc"' <<<"$ord_view"; then ok "order line carries the fulfilment task list"; else bad "order tasks missing"; fi
if grep -q "$d8ord" <<<"$(curl -sS -b /tmp/qt-req.jar "$API/api/v1/catalog/orders?mine=true")"; then ok "requester sees their own orders"; else bad "orders?mine=true"; fi

echo
echo "order decisions close the request ticket (hardening wave)"
ord_lc=$(curl -sS -b /tmp/qt-req.jar -X POST "$API/api/v1/catalog/orders" -H "X-CSRF-Token: $rcsrf" -H 'Content-Type: application/json' \
  -d '{"reason":"smoke reject lifecycle","items":[{"item":"New Laptop","quantity":1,"form_data":{"model":"ThinkPad T14","reason":"smoke reject lifecycle"}}]}' \
  | python3 -c 'import json,sys;d=json.load(sys.stdin);print(d.get("number",""),d.get("request_ticket_number",""))')
lc_num=${ord_lc% *}; lc_req=${ord_lc#* }
curl -sS -o /dev/null -b /tmp/qt-mgr.jar -X POST "$API/api/v1/catalog/orders/$lc_num/reject" -H "X-CSRF-Token: $mcsrf" \
  -H 'Content-Type: application/json' -d '{"comment":"smoke: no"}'
lc_status=$(curl -sS -b /tmp/qt-admin.jar "$API/api/v1/tickets/$lc_req" | python3 -c 'import json,sys;print(json.load(sys.stdin).get("ticket",{}).get("status",""))')
check "rejected order closes its request ticket" closed "$lc_status"
ord_wd=$(curl -sS -b /tmp/qt-req.jar -X POST "$API/api/v1/catalog/orders" -H "X-CSRF-Token: $rcsrf" -H 'Content-Type: application/json' \
  -d '{"reason":"smoke withdraw lifecycle","items":[{"item":"New Laptop","quantity":1,"form_data":{"model":"ThinkPad T14","reason":"smoke withdraw lifecycle"}}]}' \
  | python3 -c 'import json,sys;d=json.load(sys.stdin);print(d.get("number",""),d.get("request_ticket_number",""))')
wd_req=${ord_wd#* }
curl -sS -o /dev/null -b /tmp/qt-req.jar -X POST "$API/api/v1/tickets/$wd_req/withdraw" -H "X-CSRF-Token: $rcsrf" \
  -H 'Content-Type: application/json' -d '{"comment":"smoke: withdrawn by design"}'
wd_status=$(curl -sS -b /tmp/qt-admin.jar "$API/api/v1/tickets/$wd_req" | python3 -c 'import json,sys;print(json.load(sys.stdin).get("ticket",{}).get("status",""))')
check "requester withdraw closes the request ticket" closed "$wd_status"
wd_num=${ord_wd% *}
appr_code=$(curl -sS -o /dev/null -w '%{http_code}' -b /tmp/qt-mgr.jar -X POST "$API/api/v1/catalog/orders/$wd_num/approve" -H "X-CSRF-Token: $mcsrf" \
  -H 'Content-Type: application/json' -d '{"comment":"smoke: approve a withdrawn request"}')
check "approval refuses an order whose request was withdrawn" 409 "$appr_code"
curl -sS -o /dev/null -b /tmp/qt-mgr.jar -X POST "$API/api/v1/catalog/orders/$wd_num/reject" -H "X-CSRF-Token: $mcsrf" \
  -H 'Content-Type: application/json' -d '{"comment":"smoke: cleanup"}'
wd_ord_state=$(curl -sS -b /tmp/qt-admin.jar "$API/api/v1/catalog/orders/$wd_num" | python3 -c 'import json,sys;print(json.load(sys.stdin).get("state",""))')
check "reject stays the cleanup path after withdrawal" rejected "$wd_ord_state"

echo
echo "knowledge base workflow (Day 8)"
if grep -q 'KB-1001' <<<"$(curl -sS -b /tmp/qt-req.jar "$API/api/v1/kb/articles?q=cannot+login+password")"; then
  ok "KB search surfaces the password article (no LLM)"
else bad "kb search cannot login"; fi
curl -sS -o /dev/null -b /tmp/qt-admin.jar -X PUT "$API/api/v1/kb/spaces/smoke-space" -H "X-CSRF-Token: $csrf" -H 'Content-Type: application/json' -d '{}'
kbtitle="Smoke VPN guide $(date +%s)"
kbnum=$(curl -sS -b /tmp/qt-d8.jar -X POST "$API/api/v1/kb/articles" -H "X-CSRF-Token: $d8csrf" -H 'Content-Type: application/json' \
  -d "{\"space\":\"smoke-space\",\"title\":\"$kbtitle\",\"body\":\"restart the vpn client and renew the certificate when vpn keeps dropping\"}" \
  | python3 -c 'import json,sys;print(json.load(sys.stdin).get("number",""))')
check "agent submits for review" 200 "$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-d8.jar -X POST "$API/api/v1/kb/articles/$kbnum/transition" \
  -H "X-CSRF-Token: $d8csrf" -H 'Content-Type: application/json' -d '{"to":"in_review"}')"
check "agent cannot approve an article" 403 "$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-d8.jar -X POST "$API/api/v1/kb/articles/$kbnum/transition" \
  -H "X-CSRF-Token: $d8csrf" -H 'Content-Type: application/json' -d '{"to":"approved"}')"
check "no skipping states" 409 "$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-admin.jar -X POST "$API/api/v1/kb/articles/$kbnum/transition" \
  -H "X-CSRF-Token: $csrf" -H 'Content-Type: application/json' -d '{"to":"published"}')"
curl -sS -o /dev/null -b /tmp/qt-admin.jar -X POST "$API/api/v1/kb/articles/$kbnum/transition" -H "X-CSRF-Token: $csrf" -H 'Content-Type: application/json' -d '{"to":"approved"}'
curl -sS -o /dev/null -b /tmp/qt-admin.jar -X POST "$API/api/v1/kb/articles/$kbnum/transition" -H "X-CSRF-Token: $csrf" -H 'Content-Type: application/json' -d '{"to":"published"}'
check "publish makes it readable" 200 "$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-req.jar "$API/api/v1/kb/articles/$kbnum")"
check "requester votes helpful" 200 "$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-req.jar -X POST "$API/api/v1/kb/articles/$kbnum/vote" \
  -H "X-CSRF-Token: $rcsrf" -H 'Content-Type: application/json' -d '{"helpful":true}')"
if grep -q 'KB-1001' <<<"$(curl -sS -b /tmp/qt-d8.jar "$API/api/v1/kb/suggest?text=I+cannot+login+my+password+expired")"; then
  ok "kb_suggest answers with the right article (keyword path)"
else bad "kb_suggest: no KB-1001"; fi

echo
echo "AI assist without a provider (Day 8)"
if grep -q '"available":false' <<<"$(curl -sS -b /tmp/qt-d8.jar "$API/api/v1/ai/status")"; then ok "ai/status says no provider"; else bad "ai/status"; fi
ai_num=$(curl -sS -b /tmp/qt-d8.jar -X POST "$API/api/v1/tickets" -H "X-CSRF-Token: $d8csrf" -H 'Content-Type: application/json' \
  -d '{"type":"incident","title":"cannot login to email after password expiry","description":"I cannot login, the password expired and self service does not work"}' \
  | python3 -c 'import json,sys;print(json.load(sys.stdin).get("number",""))')
if grep -q '"engine":"keywords"' <<<"$(curl -sS -b /tmp/qt-d8.jar "$API/api/v1/ai/triage/$ai_num")"; then
  ok "triage runs on keyword engines"; else bad "ai/triage engine"; fi
check "similar tickets endpoint" 200 "$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-d8.jar "$API/api/v1/ai/similar/$ai_num")"
if grep -q '"engine":"extract"' <<<"$(curl -sS -b /tmp/qt-d8.jar "$API/api/v1/ai/summary/$ai_num")"; then ok "summarize falls back to extractive"; else bad "ai/summary"; fi
check "requester cannot triage a foreign ticket" 404 "$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-req.jar "$API/api/v1/ai/triage/$ai_num")"

echo
echo "catalog, KB and AI over MCP (Day 8 parity)"
tok4=$(curl -sS -b /tmp/qt-admin.jar -X POST "$API/api/v1/tokens" -H "X-CSRF-Token: $csrf" -H 'Content-Type: application/json' \
  -d "{\"name\":\"smoke-day8-$(date +%s)\",\"scopes\":[\"catalog:read\",\"catalog:manage\",\"kb:read\",\"tickets:read\",\"tickets:read_all\"],\"expires_in\":\"1h\"}")
tok4_val=$(python3 -c 'import json,sys;print(json.loads(sys.argv[1]).get("token",""))' "$tok4")
tok4_id=$(python3 -c 'import json,sys;print(json.loads(sys.argv[1]).get("id",""))' "$tok4")
if grep -q 'New Laptop' <<<"$(mcp_call "$tok4_val" "catalog_list" '{}')"; then ok "MCP catalog_list"; else bad "mcp catalog_list"; fi
if grep -q 'KB-1001' <<<"$(mcp_call "$tok4_val" "kb_search" '{"q":"cannot login"}')"; then ok "MCP kb_search"; else bad "mcp kb_search"; fi
if grep -q '"available":false' <<<"$(mcp_call "$tok4_val" "ai_status" '{}')"; then ok "MCP ai_status"; else bad "mcp ai_status"; fi
mcp_d8tri=$(mcp_call "$tok4_val" "ai_triage" "{\"ticket\":\"$ai_num\"}")
if grep -q '"engine":"keywords"' <<<"$mcp_d8tri"; then ok "MCP ai_triage"; else bad "mcp ai_triage: ${mcp_d8tri:0:220}"; fi
if grep -q "$d8ord" <<<"$(mcp_call "$tok4_val" "catalog_orders" '{}')"; then ok "MCP catalog_orders"; else bad "mcp catalog_orders"; fi
curl -sS -o /dev/null -b /tmp/qt-admin.jar -X DELETE "$API/api/v1/tokens/$tok4_id" -H "X-CSRF-Token: $csrf"
if curl -sS -b /tmp/qt-web.jar -o /dev/null -w '%{http_code}' "$WEB/catalog" | grep -q 200; then ok "GET /web /catalog"; else bad "web /catalog"; fi
if curl -sS -b /tmp/qt-web.jar -o /dev/null -w '%{http_code}' "$WEB/orders/$d8ord" | grep -q 200; then ok "GET /web /orders/$d8ord"; else bad "web order detail"; fi
if curl -sS -b /tmp/qt-web.jar -o /dev/null -w '%{http_code}' "$WEB/kb/KB-1001" | grep -q 200; then ok "GET /web /kb/KB-1001"; else bad "web kb detail"; fi
rm -f /tmp/qt-d8.jar

echo
echo "Day 9: contract, introspection, idempotency, ETag, MCP guards"
# Substitution, not curl|grep: grep -q exits on the first match and the
# resulting SIGPIPE (curl 141) fails the pipeline under `set -o pipefail` —
# a race that showed up once the spec grew past a buffer boundary.
spec=$(curl -sS "$API/api/v1/openapi.yaml")
if grep -q 'openapi: 3.1' <<<"$spec"; then ok "GET /api/v1/openapi.yaml"; else bad "openapi.yaml missing or wrong version"; fi
n_id=$(curl -sS -b /tmp/qt-admin.jar -H "X-CSRF-Token: $csrf" -H 'Content-Type: application/json' \
  -H "Idempotency-Key: smoke-d9-$RANDOM" -X POST "$API/api/v1/tickets" \
  -d '{"type":"incident","title":"smoke d9 hardening probe"}')
n1=$(python3 -c 'import json,sys;print(json.loads(sys.stdin.read()).get("number",""))' <<<"$n_id")
rkey="replay-d9-$RANDOM"
replay=$(curl -sS -b /tmp/qt-admin.jar -H "X-CSRF-Token: $csrf" -H 'Content-Type: application/json' \
  -H "Idempotency-Key: $rkey" -X POST "$API/api/v1/tickets" \
  -d '{"type":"incident","title":"smoke d9 replay"}')
n2=$(python3 -c 'import json,sys;print(json.loads(sys.stdin.read()).get("number",""))' <<<"$replay")
replay2=$(curl -sS -b /tmp/qt-admin.jar -H "X-CSRF-Token: $csrf" -H 'Content-Type: application/json' \
  -H "Idempotency-Key: $rkey" -X POST "$API/api/v1/tickets" \
  -d '{"type":"incident","title":"smoke d9 replay"}')
n3=$(python3 -c 'import json,sys;print(json.loads(sys.stdin.read()).get("number",""))' <<<"$replay2")
if [[ -n "$n2" && "$n2" == "$n3" ]]; then ok "idempotency replay returns the first ticket ($n2)"; else bad "idempotency: got $n2 then $n3"; fi
intro=$(curl -sS -X POST "$API/api/v1/oauth/introspect" -H "Authorization: Bearer $token" \
  -H 'Content-Type: application/json' -d "{\"token\":\"$token\"}")
if grep -q '"active":true' <<<"$intro"; then ok "introspect own token"; else bad "introspect: ${intro:0:160}"; fi
tok6=$(curl -sS -b /tmp/qt-admin.jar -H "X-CSRF-Token: $csrf" -H 'Content-Type: application/json' -X POST "$API/api/v1/tokens" \
  -d "{\"name\":\"smoke-d9-write-$(date +%s)\",\"scopes\":[\"tickets:read\",\"tickets:update\"],\"expires_in\":\"1h\"}")
tok6_val=$(python3 -c 'import json,sys;print(json.loads(sys.stdin.read()).get("token",""))' <<<"$tok6")
tok6_id=$(python3 -c 'import json,sys;print(json.loads(sys.stdin.read()).get("id",""))' <<<"$tok6")
if [[ -n "$n1" && -n "$tok6_val" ]]; then
  etag=$(curl -sS -o /dev/null -D - "$API/api/v1/tickets/$n1" -H "Authorization: Bearer $tok6_val" | grep -i '^etag:' | tr -d '\r' | cut -d' ' -f2)
  [[ -n "$etag" ]] && ok "ticket serves an ETag ($etag)" || bad "no ETag on ticket"
  code=$(curl -sS -o /dev/null -w '%{http_code}' -X PATCH "$API/api/v1/tickets/$n1" -H "Authorization: Bearer $tok6_val" \
    -H 'Content-Type: application/json' -H 'If-Match: W/"v999"' -d '{"title":"should not apply"}')
  check "stale If-Match rejected" 412 "$code"
  code=$(curl -sS -o /dev/null -w '%{http_code}' -X PATCH "$API/api/v1/tickets/$n1" -H "Authorization: Bearer $tok6_val" \
    -H 'Content-Type: application/json' -H "If-Match: $etag" -d '{"title":"smoke d9 etag ok"}')
  check "matching If-Match accepted" 200 "$code"
  curl -sS -o /dev/null -b /tmp/qt-admin.jar -X DELETE "$API/api/v1/tokens/$tok6_id" -H "X-CSRF-Token: $csrf"
fi
tok5=$(curl -sS -b /tmp/qt-admin.jar -H "X-CSRF-Token: $csrf" -X POST "$API/api/v1/tokens" \
  -H 'Content-Type: application/json' -d "{\"name\":\"smoke-d9-scoped-$(date +%s)\",\"scopes\":[\"tickets:read\"],\"expires_in\":\"1h\"}")
tok5_val=$(python3 -c 'import json,sys;print(json.loads(sys.stdin.read()).get("token",""))' <<<"$tok5")
tok5_id=$(python3 -c 'import json,sys;print(json.loads(sys.stdin.read()).get("id",""))' <<<"$tok5")
if [[ -z "$tok5_val" ]]; then bad "could not mint scoped token: ${tok5:0:160}"; else
tl=$(mcp_raw "$tok5_val" "tools/list")
if grep -q '"tickets_search"' <<<"$tl" && ! grep -q '"change_create"' <<<"$tl"; then ok "MCP tools/list mirrors scopes"; else bad "tools/list visibility wrong: ${tl:0:200}"; fi
fi
rl=$(mcp_raw "$token" "resources/list")
if grep -q 'qt://queues' <<<"$rl"; then ok "MCP resources listed"; else bad "resources/list: ${rl:0:160}"; fi
pl=$(mcp_raw "$token" "prompts/list")
# prompts ride tools of the surface — prove read-only probes work over HTTP
if grep -q 'triage_checklist' <<<"$pl"; then ok "MCP prompts listed"; else bad "prompts/list: ${pl:0:160}"; fi
curl -sS -o /dev/null -b /tmp/qt-admin.jar -X DELETE "$API/api/v1/tokens/$tok5_id" -H "X-CSRF-Token: $csrf"

echo
echo "revoke kills the token immediately"
curl -sS -o /dev/null -b /tmp/qt-admin.jar -X DELETE "$API/api/v1/tokens/$tok_id" -H "X-CSRF-Token: $csrf"
after=$(curl -s -o /dev/null -w '%{http_code}' "$API/api/v1/whoami" -H "Authorization: Bearer $token")
check "revoked token" 401 "$after"

echo
echo "requester cannot mint tokens"
rc=$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-req.jar -X POST "$API/api/v1/tokens" \
  -H "X-CSRF-Token: $rcsrf" -H 'Content-Type: application/json' -d '{"name":"should-fail"}')
check "requester POST /tokens" 403 "$rc"

echo
echo "day 10: CSAT, reports, console pages"
code=$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-mgr.jar -X POST "$API/api/v1/tickets/$rq_id/rating" \
  -H "X-CSRF-Token: $mcsrf" -H 'Content-Type: application/json' -d '{"score":1}')
check "non-requester cannot rate" 403 "$code"
code=$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-req.jar -X POST "$API/api/v1/tickets/$rq_id/rating" \
  -H "X-CSRF-Token: $rcsrf" -H 'Content-Type: application/json' -d '{"score":6}')
check "score 6 rejected" 400 "$code"
code=$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-req.jar -X POST "$API/api/v1/tickets/$rq_id/rating" \
  -H "X-CSRF-Token: $rcsrf" -H 'Content-Type: application/json' -d '{"score":5,"comment":"smoke CSAT"}')
check "requester rates own ticket" 201 "$code"
rcount=$(curl -sS -b /tmp/qt-req.jar "$API/api/v1/tickets/$rq_id/rating" | python3 -c 'import json,sys;print(json.load(sys.stdin).get("count",0))')
check "rating count reflects the score" 1 "$rcount"
# Attachment byte round-trip. The compose deploy once shipped uploads broken
# (root-owned storage dir in the image) and nothing on this path noticed.
head -c 4096 /dev/urandom > /tmp/qt-att.bin
att=$(curl -sS -b /tmp/qt-admin.jar -X POST "$API/api/v1/tickets/$rq_id/attachments" \
  -H "X-CSRF-Token: $csrf" -F "file=@/tmp/qt-att.bin")
att_id=$(python3 -c 'import json,sys;print(json.load(sys.stdin).get("id",""))' <<<"$att")
if [[ -n "$att_id" ]]; then ok "attachment uploaded (multipart)"; else bad "attachment upload: ${att:0:160}"; fi
check "attachment listed on ticket" 200 "$(curl -sS -o /dev/null -w '%{http_code}' -b /tmp/qt-admin.jar "$API/api/v1/tickets/$rq_id/attachments")"
curl -sS -b /tmp/qt-admin.jar -o /tmp/qt-att-back.bin "$API/api/v1/attachments/$att_id"
if cmp -s /tmp/qt-att.bin /tmp/qt-att-back.bin; then ok "attachment bytes round-trip identical"; else bad "attachment download corrupt"; fi
check "junk attachment id is 404 not 500" 404 "$(curl -sS -o /dev/null -w '%{http_code}' -b /tmp/qt-admin.jar "$API/api/v1/attachments/not-a-uuid")"
# Query-string junk must get a clean 400 or an honest clamp — never a 500.
# (Real bugs: tampered audit cursor, negative CMDB/change offsets, uuid-cast
# filter values — assignee and owner=, incl. owner=me which never worked.)
# Personalized responses must be cache-proof (no-store), while the live
# OpenAPI spec keeps its deliberate public ETag cache.
cc=$(curl -sS -b /tmp/qt-admin.jar -D - -o /dev/null "$API/api/v1/tickets?limit=1" | grep -ic "^cache-control: no-store")
[[ "$cc" == 1 ]] && ok "authenticated API response is no-store" || bad "API Cache-Control missing no-store"
occ=$(curl -sS -D - -o /dev/null "$API/api/v1/openapi.yaml" | grep -ic "^cache-control: public")
[[ "$occ" == 1 ]] && ok "openapi.yaml keeps its public max-age cache" || bad "openapi.yaml cache header regressed"
wcc=$(curl -sS -D - -o /dev/null "$WEB/tickets" | grep -ic "^cache-control: no-store")
[[ "$wcc" == 1 ]] && ok "web SSR page is no-store" || bad "web page Cache-Control missing no-store"

for probe in "/audit?cursor=zzz-not-a-cursor" "/cmdb/cis?offset=-3" "/tickets?assignee=not-a-uuid" "/changes?offset=-3" \
             "/changes?owner=not-a-uuid" "/cmdb/cis?owner=not-a-uuid" \
             "/tickets?q=%00" "/kb/articles?q=%c0%80" "/tickets/%00"; do
  code=$(curl -sS -o /dev/null -w '%{http_code}' -b /tmp/qt-admin.jar "$API/api/v1$probe")
  if [[ "$code" == 400 || "$code" == 200 ]]; then ok "junk paging probe $probe -> $code"; else bad "junk paging probe $probe -> $code (want 400/200)"; fi
done
# Content-type was client-supplied: the API origin must never answer as HTML,
# and audit CSV must not hand formulas to Excel (OWASP formula-injection guard).
printf '<script>alert(1)</script>' > /tmp/qt-xss.html
xss_id=$(curl -sS -b /tmp/qt-admin.jar -X POST "$API/api/v1/tickets/$rq_id/attachments" \
  -H "X-CSRF-Token: $csrf" -F "file=@/tmp/qt-xss.html;type=text/html" \
  | python3 -c 'import json,sys;print(json.load(sys.stdin).get("id",""))')
hdrs=$(curl -sS -o /dev/null -D - -b /tmp/qt-admin.jar "$API/api/v1/attachments/$xss_id" | tr -d '\r')
if grep -qi '^content-type: text/html' <<<"$hdrs"; then bad "attachment served back as text/html"; else ok "html attachment content-type downgraded"; fi
if grep -qi '^x-content-type-options: nosniff' <<<"$hdrs"; then ok "attachment download sets nosniff"; else bad "attachment download missing nosniff"; fi
# Audit cells carrying user text at cell start = token names (summaries). A
# formula-leading name must land in the CSV defanged (OWASP formula-injection).
# Audit cells carrying user text at cell start = token names (summaries). A
# formula-leading name must land in the CSV defanged (OWASP formula-injection).
# NB: no `grep -q` on this pipe — grep exits at the match, curl eats an EPIPE,
# and pipefail turns a successful check into a false failure (measured!).
stale=$(curl -sS -b /tmp/qt-admin.jar "$API/api/v1/tokens" \
  | python3 -c 'import json,sys
for t in json.load(sys.stdin).get("tokens", []):
    if t.get("name") == "=HYPERLINK(evil)": print(t["id"])')
[[ -n "$stale" ]] && curl -sS -o /dev/null -b /tmp/qt-admin.jar -X DELETE "$API/api/v1/tokens/$stale" -H "X-CSRF-Token: $csrf"
evil_tok=$(curl -sS -b /tmp/qt-admin.jar -X POST "$API/api/v1/tokens" -H "X-CSRF-Token: $csrf" \
  -H 'Content-Type: application/json' -d '{"name":"=HYPERLINK(evil)"}')
evil_id=$(python3 -c 'import json,sys;print(json.load(sys.stdin).get("id",""))' <<<"$evil_tok")
if curl -sS -b /tmp/qt-admin.jar "$API/api/v1/audit/export" | grep "'=HYPERLINK(evil)" >/dev/null; then
  ok "audit CSV neutralizes formula-leading cells"
else bad "audit CSV passes formula cells through raw"; fi
[[ -n "$evil_id" ]] && curl -sS -o /dev/null -b /tmp/qt-admin.jar -X DELETE "$API/api/v1/tokens/$evil_id" -H "X-CSRF-Token: $csrf"
code=$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-req.jar "$API/api/v1/reports/summary")
check "requester denied reports/summary" 403 "$code"
sum=$(curl -sS -b /tmp/qt-admin.jar "$API/api/v1/reports/summary?days=7")
if grep -q '"window_days":7' <<<"$sum" && grep -q '"csat"' <<<"$sum"; then ok "admin reports/summary aggregates"; else bad "summary: ${sum:0:160}"; fi
tok10=$(curl -sS -b /tmp/qt-admin.jar -H "X-CSRF-Token: $csrf" -X POST "$API/api/v1/tokens" \
  -H 'Content-Type: application/json' -d "{\"name\":\"smoke-d10-$(date +%s)\",\"expires_in\":\"1h\"}")
tok10_val=$(python3 -c 'import json,sys;print(json.loads(sys.stdin.read()).get("token",""))' <<<"$tok10")
tok10_id=$(python3 -c 'import json,sys;print(json.loads(sys.stdin.read()).get("id",""))' <<<"$tok10")
tl=$(mcp_raw "$tok10_val" "tools/list")
if grep -q '"ticket_rate"' <<<"$tl" && grep -q '"reports_summary"' <<<"$tl"; then ok "MCP lists CSAT + reports tools"; else bad "MCP new tools missing from tools/list"; fi
rated=$(mcp_call "$tok10_val" "ticket_rate" "{\"ticket\":\"$tnum\",\"score\":4}")
if grep -q '"score":4' <<<"$rated"; then ok "MCP ticket_rate stores the admin override"; else bad "ticket_rate: ${rated:0:160}"; fi
if grep -q '"audit_search"' <<<"$tl" && grep -q '"audit_verify"' <<<"$tl"; then ok "MCP lists audit tools"; else bad "audit tools missing from tools/list"; fi
curl -sS -o /dev/null -b /tmp/qt-admin.jar -X DELETE "$API/api/v1/tokens/$tok10_id" -H "X-CSRF-Token: $csrf"
# the console must be able to finish its own moves: create → start → claim →
# resolve (which needs assignee + resolution_code). One broken redirect or
# missing field input and this collapses.
cts=$(date +%s)
curl -sS -o /dev/null -b /tmp/qt-web.jar -X POST "$WEB/tickets?/create" \
  -H 'Content-Type: application/x-www-form-urlencoded' -H "Origin: $WEB" -H 'Accept: text/html' \
  --data-urlencode "type=incident" --data-urlencode "title=console resolve probe $cts" \
  --data-urlencode "description=created through the very form under test"
wpage=$(curl -sS -b /tmp/qt-web.jar "$WEB/tickets?q=%22console%20resolve%20probe%20$cts%22")
# Two-step on purpose: `curl | grep | head` is a SIGPIPE-under-pipefail race
# (head exits first, curl dies 141, the pipeline's status wins).
ctk_all=$(grep -o 'INC-[0-9]*' <<<"$wpage")
ctk=${ctk_all%%$'\n'*}
if [[ -n "$ctk" ]]; then ok "console create form opened $ctk"; else bad "console create produced no ticket"; fi
admin_uid=$(curl -sS -b /tmp/qt-admin.jar "$API/api/v1/whoami" | python3 -c 'import json,sys;print(json.load(sys.stdin).get("user_id",""))')
curl -sS -o /dev/null -b /tmp/qt-web.jar -X POST "$WEB/tickets/$ctk?/transition" \
  -H 'Content-Type: application/x-www-form-urlencoded' -H "Origin: $WEB" \
  --data-urlencode "to=in_progress" --data-urlencode "comment=probing"
# Claiming is its own intent on the ticket page (?/assign skips If-Match on
# purpose: one-click claim cannot go stale). It used to ride on ?/fields.
code=$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-web.jar -X POST "$WEB/tickets/$ctk?/assign" \
  -H 'Content-Type: application/x-www-form-urlencoded' -H "Origin: $WEB" \
  --data-urlencode "assign_me=1" --data-urlencode "my_id=$admin_uid")
check "console claim form accepts the agent" 200 "$code"
assigned=$(curl -sS -b /tmp/qt-admin.jar "$API/api/v1/tickets/$ctk" | python3 -c 'import json,sys;print(json.load(sys.stdin)["ticket"].get("assignee_id") or "")')
if [[ "$assigned" == "$admin_uid" ]]; then ok "console claim assigned the ticket"; else bad "console claim: assignee=$assigned want=$admin_uid"; fi
# resolve without the code must be refused by the workflow engine, and the
# console passes the engine's 422 through instead of dressing it up.
code=$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-web.jar -X POST "$WEB/tickets/$ctk?/transition" \
  -H 'Content-Type: application/x-www-form-urlencoded' -H "Origin: $WEB" \
  --data-urlencode "to=resolved" --data-urlencode "confirm=1" --data-urlencode "comment=should fail")
check "console resolve without code refused" 422 "$code"
# ...and accepted once the confirm panel supplies it
code=$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-web.jar -X POST "$WEB/tickets/$ctk?/transition" \
  -H 'Content-Type: application/x-www-form-urlencoded' -H "Origin: $WEB" \
  --data-urlencode "to=resolved" --data-urlencode "confirm=1" --data-urlencode "comment=probed" \
  --data-urlencode "field_resolution_code=fully_resolved")
check "console resolve with code accepted" 200 "$code"
cstate=$(curl -sS -b /tmp/qt-admin.jar "$API/api/v1/tickets/$ctk" | python3 -c 'import json,sys;print(json.load(sys.stdin)["ticket"]["status"])')
check "ticket ended resolved via the console" resolved "$cstate"
# ---- Day 11: tamper-evident governance trail ----------------------------
code=$(curl -s -o /dev/null -w '%{http_code}' "$API/api/v1/audit")
check "GET /audit without auth" 401 "$code"
code=$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-req.jar "$API/api/v1/audit")
check "requester denied audit trail" 403 "$code"
aud=$(curl -sS -b /tmp/qt-admin.jar "$API/api/v1/audit?entity=ticket&action=ticket.transition&limit=5")
if grep -q '"ticket.transition"' <<<"$aud" && grep -q '"row_hash"' <<<"$aud"; then ok "audit trail records console transitions"; else bad "audit: ${aud:0:160}"; fi
ver=$(curl -sS -b /tmp/qt-admin.jar -H "X-CSRF-Token: $csrf" -X POST "$API/api/v1/audit/verify" -H 'Content-Type: application/json' -d '{}')
if grep -q '"valid":true' <<<"$ver"; then ok "audit chain verifies intact"; else bad "verify: ${ver:0:200}"; fi
csv=$(curl -sS -b /tmp/qt-admin.jar "$API/api/v1/audit/export?entity=ticket")
if head -1 <<<"$csv" | grep -q 'seq,occurred_at'; then ok "audit CSV export streams"; else bad "csv export: ${csv:0:120}"; fi
code=$(curl -s -o /dev/null -w '%{header_json}' "$WEB/" | python3 -c 'import json,sys; h=json.load(sys.stdin); print(h.get("content-security-policy",[""])[0])')
if [[ "$code" == *"default-src 'self'"* && "$code" == *"script-src 'self'"* ]]; then ok "web CSP set (scripts strict)"; else bad "web CSP missing/weak: ${code:0:80}"; fi
code=$(curl -sI "$API/api/v1/healthz" | tr -d '\r' | awk -F': ' 'tolower($1)=="content-security-policy"{print $2}')
if [[ "$code" == *"default-src 'none'"* ]]; then ok "API CSP locked down"; else bad "API CSP: ${code:0:80}"; fi
check "GET /web admin audit tab" 200 "$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-web.jar "$WEB/admin?tab=audit")"
check "GET /web admin CSV export proxy" 200 "$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-web.jar "$WEB/admin/export")"
check "GET /web portal" 200 "$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-web.jar "$WEB/portal")"
check "GET /web admin (admin session)" 200 "$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-web.jar "$WEB/admin")"
adm_html=$(curl -sS -b /tmp/qt-web.jar "$WEB/admin")
if grep -q "tickets:read_all" <<<"$adm_html"; then ok "admin page renders the role matrix"; else bad "admin page missing matrix"; fi
check "GET /web reports" 200 "$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-web.jar "$WEB/reports")"
check "GET /web tickets board" 200 "$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-web.jar "$WEB/tickets?board=1")"

# ---- Day 14: problem management, RCA, major incidents -------------------
code=$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-req.jar "$API/api/v1/problems")
check "requester denied problems" 403 "$code"
plist=$(curl -sS -b /tmp/qt-admin.jar "$API/api/v1/problems")
if grep -q '"PROB-' <<<"$plist" && grep -q '"total"' <<<"$plist"; then ok "problem list carries seeded records"; else bad "problems: ${plist:0:160}"; fi
# the seeded known-error record — resolved from a filtered list (the list's
# first page can fill with records created by earlier smoke runs), never
# hardcoded, so re-runs and CI ordering cannot break the label.
knum=$(python3 -c 'import json,sys
ps=json.load(sys.stdin).get("problems",[])
print(ps[0]["number"] if ps else "")' <<<"$(curl -sS -b /tmp/qt-admin.jar "$API/api/v1/problems?status=known_error&limit=1")")
if [ -z "$knum" ]; then bad "no known_error problem in the demo world"; fi
prob=$(curl -sS -b /tmp/qt-admin.jar "$API/api/v1/problems/$knum")
if grep -q '"status":"known_error"' <<<"$prob" && grep -q '"known_error_article_id"' <<<"$prob"; then
  ok "seeded problem $knum reached known_error with a linked article"; else bad "$knum: ${prob:0:200}"; fi
if grep -q '"five_whys"' <<<"$prob" && grep -q 'ARP' <<<"$prob"; then ok "RCA trail (5 whys) stored"; else bad "$knum whys: ${prob:0:160}"; fi
vpen=$(python3 -c 'import json,sys;print(json.load(sys.stdin)["linked_tickets"][0]["number"])' <<<"$prob")
newp=$(curl -sS -b /tmp/qt-admin.jar -H "X-CSRF-Token: $csrf" -X POST "$API/api/v1/problems" \
  -H 'Content-Type: application/json' -d '{"title":"smoke problem","severity":"low"}')
pnum=$(python3 -c 'import json,sys;print(json.load(sys.stdin).get("number",""))' <<<"$newp")
if [ -n "$pnum" ]; then ok "create problem via REST ($pnum)"; else bad "problem create: ${newp:0:160}"; fi
code=$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-admin.jar -H "X-CSRF-Token: $csrf" \
  -X POST "$API/api/v1/problems/$pnum/transitions" -H 'Content-Type: application/json' -d '{"to":"closed"}')
check "closing without a cause is refused" 409 "$code"
curl -sS -o /dev/null -b /tmp/qt-admin.jar -H "X-CSRF-Token: $csrf" -X POST "$API/api/v1/problems/$pnum/whys" \
  -H 'Content-Type: application/json' -d '{"question":"why?","answer":"smoke"}'
fish=$(curl -sS -b /tmp/qt-admin.jar -H "X-CSRF-Token: $csrf" -X PUT "$API/api/v1/problems/$pnum/fishbone" \
  -H 'Content-Type: application/json' -d '{"categories":{"process":["no pattern review"]}}')
if grep -q '"process"' <<<"$fish"; then ok "fishbone set"; else bad "fishbone: ${fish:0:160}"; fi
curl -sS -o /dev/null -b /tmp/qt-admin.jar -H "X-CSRF-Token: $csrf" -X PATCH "$API/api/v1/problems/$pnum" \
  -H 'Content-Type: application/json' -d '{"cause":"smoke root cause"}'
code=$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-admin.jar -H "X-CSRF-Token: $csrf" \
  -X POST "$API/api/v1/problems/$pnum/transitions" -H 'Content-Type: application/json' -d '{"to":"closed"}')
check "closing with a documented cause works" 200 "$code"
if grep -q '"kind":"known_error"' <<<"$(curl -sS -b /tmp/qt-admin.jar "$API/api/v1/kb/articles?limit=50")"; then
  ok "KB surfaces the known-error kind"; else bad "kb known_error kind missing"; fi
inc=$(curl -sS -b /tmp/qt-admin.jar "$API/api/v1/incidents")
if grep -q '"ticket_number":"'"$vpen"'"' <<<"$inc" && grep -q '"pir_status"' <<<"$inc"; then
  ok "major incident declared on $vpen"; else bad "incidents: ${inc:0:160}"; fi
one=$(curl -sS -b /tmp/qt-admin.jar "$API/api/v1/incidents/$vpen")
if grep -q 'controller firmware' <<<"$one"; then ok "comms log carries the seeded update"; else bad "incident comms: ${one:0:200}"; fi
code=$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-admin.jar -H "X-CSRF-Token: $csrf" \
  -X POST "$API/api/v1/incidents" -H 'Content-Type: application/json' -d "{\"ticket\":\"$vpen\",\"severity\":\"high\"}")
check "double declaration refused" 409 "$code"
comm=$(curl -sS -b /tmp/qt-admin.jar -H "X-CSRF-Token: $csrf" -X POST "$API/api/v1/incidents/$vpen/comms" \
  -H 'Content-Type: application/json' -d '{"kind":"stakeholder","body":"smoke update"}')
if [ "$(python3 -c 'import json,sys;print(len(json.load(sys.stdin).get("comms",[])))' <<<"$comm")" -ge 2 ]; then
  ok "comms append to the log"; else bad "comms post: ${comm:0:160}"; fi
if grep -q '"pir_status":"pending"' <<<"$one"; then
  pir=$(curl -sS -b /tmp/qt-admin.jar -H "X-CSRF-Token: $csrf" -X POST "$API/api/v1/incidents/$vpen/pir" \
    -H 'Content-Type: application/json' -d '{"notes":"smoke review: pattern detection must be faster"}')
  if grep -q '"pir_status":"complete"' <<<"$pir"; then ok "PIR completes with notes"; else bad "PIR: ${pir:0:160}"; fi
else
  ok "PIR already complete (smoke re-run)"
fi
# SLA calendar admin surface (REST half).
calname="smoke-cal-$(date +%s)"
calc=$(curl -sS -b /tmp/qt-admin.jar -H "X-CSRF-Token: $csrf" -X PUT "$API/api/v1/sla/calendars/$calname" \
  -H 'Content-Type: application/json' \
  -d '{"timezone":"UTC","hours":{"mon":[{"start":"08:00","end":"17:00"}]},"exceptions":[{"day":"2026-12-25","name":"Christmas","kind":"off"}]}')
calid=$(python3 -c 'import json,sys;print(json.load(sys.stdin).get("id",""))' <<<"$calc")
if [ -n "$calid" ]; then ok "SLA calendar upsert ($calname)"; else bad "calendar upsert: ${calc:0:160}"; fi
if grep -q "\"$calname\"" <<<"$(curl -sS -b /tmp/qt-admin.jar "$API/api/v1/sla/calendars")"; then
  ok "calendar list carries $calname"; else bad "calendar list misses $calname"; fi
code=$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-admin.jar -H "X-CSRF-Token: $csrf" \
  -X PUT "$API/api/v1/sla/calendars/${calname}-bad" -H 'Content-Type: application/json' \
  -d '{"hours":{"mon":[{"start":"25:99","end":"26:00"}]}}')
check "impossible hours rejected" 400 "$code"
code=$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-admin.jar -H "X-CSRF-Token: $csrf" \
  -X DELETE "$API/api/v1/sla/calendars/$calid")
check "calendar delete" 204 "$code"
check "GET /web sla calendars panel" 200 "$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-web.jar "$WEB/sla")"
if grep -q 'Working-hours calendars' <<<"$(curl -sS -b /tmp/qt-web.jar "$WEB/sla")"; then
  ok "web sla page renders the calendars card"; else bad "web sla calendars card missing"; fi
# MCP parity: same-day tools with a scoped token, then revoked.
tokd14=$(curl -sS -b /tmp/qt-admin.jar -X POST "$API/api/v1/tokens" -H "X-CSRF-Token: $csrf" \
  -H 'Content-Type: application/json' -d "{\"name\":\"smoke-day14-$(date +%s)\",\"scopes\":[\"problem:read\",\"problem:write\",\"incident:declare\",\"sla:read\",\"sla:configure\",\"routing:read\",\"routing:manage\",\"tickets:read\",\"tickets:read_all\",\"tickets:create\",\"user:invite\",\"tenant:export\",\"kb:read\",\"catalog:read\",\"catalog:order\"],\"expires_in\":\"1h\"}")
tokd14_val=$(python3 -c 'import json,sys;print(json.loads(sys.argv[1]).get("token",""))' "$tokd14")
tokd14_id=$(python3 -c 'import json,sys;print(json.loads(sys.argv[1]).get("id",""))' "$tokd14")
if grep -q "$knum" <<<"$(mcp_call "$tokd14_val" "problem_search" '{"q":"roaming"}')"; then ok "MCP problem_search"; else bad "mcp problem_search"; fi
if grep -q '"five_whys"' <<<"$(mcp_call "$tokd14_val" "problem_get" "{\"ref\":\"$knum\"}")"; then ok "MCP problem_get"; else bad "mcp problem_get"; fi
mcp_mprob=$(mcp_call "$tokd14_val" "problem_create" '{"title":"mcp smoke problem"}')
mcp_mnum=$(python3 -c 'import json,sys
try:
    d=json.load(sys.stdin)
    c=d.get("result",d).get("content",[{}])[0].get("text","{}")
    print(json.loads(c).get("number",""))
except Exception:
    print("")' <<<"$mcp_mprob")
if [ -n "$mcp_mnum" ]; then ok "MCP problem_create ($mcp_mnum)"; else bad "mcp problem_create: ${mcp_mprob:0:200}"; fi
if grep -q '"pir_status"' <<<"$(mcp_call "$tokd14_val" "incident_get" "{\"ref\":\"$vpen\"}")"; then
  ok "MCP incident_get"; else bad "mcp incident_get"; fi
mcp_cal=$(mcp_call "$tokd14_val" "sla_calendar_upsert" '{"name":"mcp smoke cal","timezone":"UTC","hours":{"wed":[{"start":"09:00","end":"10:00"}]},"exceptions":[{"day":"2027-01-01","name":"New year","kind":"off"}]}')
mcp_calid=$(python3 -c 'import json,sys
try:
    d=json.load(sys.stdin)
    c=d.get("result",d).get("content",[{}])[0].get("text","{}")
    print(json.loads(c).get("id",""))
except Exception:
    print("")' <<<"$mcp_cal")
if [ -n "$mcp_calid" ]; then ok "MCP sla_calendar_upsert"; else bad "mcp calendar upsert: ${mcp_cal:0:200}"; fi
if grep -q '"ok":true' <<<"$(mcp_call "$tokd14_val" "sla_calendar_delete" "{\"id\":\"$mcp_calid\",\"confirm\":true}")"; then
  ok "MCP sla_calendar_delete"; else bad "mcp calendar delete"; fi
# agent scorecards (REST + MCP parity)
code=$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-req.jar "$API/api/v1/reports/scorecards")
check "requester denied scorecards" 403 "$code"
sc=$(curl -sS -b /tmp/qt-admin.jar "$API/api/v1/reports/scorecards?days=30")
if grep -q '"agents"' <<<"$sc" && grep -q '"agent_name"' <<<"$sc"; then
  ok "scorecards carry staff rows"; else bad "scorecards: ${sc:0:160}"; fi
code=$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-admin.jar "$API/api/v1/reports/scorecards?days=9999")
check "scorecard window bound enforced" 400 "$code"
if grep -q '"agents"' <<<"$(mcp_call "$tokd14_val" "reports_scorecards" '{"days":30}')"; then
  ok "MCP reports_scorecards"; else bad "mcp reports_scorecards"; fi
if grep -q 'Team scorecards' <<<"$(curl -sS -b /tmp/qt-web.jar "$WEB/reports")"; then
  ok "web reports page renders scorecards"; else bad "web scorecards table missing"; fi
# on-call scheduling (REST + MCP parity)
code=$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-req.jar "$API/api/v1/oncall/now")
check "requester denied oncall board" 403 "$code"
# The seed's demo shift expires three days after first boot, so the board
# check cannot lean on it. Contribute a shift that is live *now*, prove the
# board reflects it, then remove it again.
live_start=$(python3 -c 'import datetime;print((datetime.datetime.now(datetime.UTC)-datetime.timedelta(hours=1)).strftime("%Y-%m-%dT%H:%M:%SZ"))')
live_end=$(python3 -c 'import datetime;print((datetime.datetime.now(datetime.UTC)+datetime.timedelta(hours=1)).strftime("%Y-%m-%dT%H:%M:%SZ"))')
live_shift=$(curl -sS -b /tmp/qt-admin.jar -H "X-CSRF-Token: $csrf" -X POST "$API/api/v1/oncall/shifts" \
  -H 'Content-Type: application/json' \
  -d "{\"group\":\"Network Team\",\"user\":\"agent@demo.local\",\"starts_at\":\"$live_start\",\"ends_at\":\"$live_end\",\"note\":\"smoke live shift\"}")
live_id=$(python3 -c 'import json,sys;print(json.load(sys.stdin).get("id",""))' <<<"$live_shift")
oc=$(curl -sS -b /tmp/qt-admin.jar "$API/api/v1/oncall/now")
if grep -q '"source":"schedule"' <<<"$oc" && grep -q 'Network Team' <<<"$oc"; then
  ok "oncall board reflects a live shift"; else bad "oncall now: ${oc:0:200}"; fi
if [ "$(python3 -c 'import json,sys;print(len(json.load(sys.stdin).get("groups",[])))' <<<"$oc")" -ge 2 ]; then
  ok "board covers every group"; else bad "thin board: ${oc:0:160}"; fi
if [ -n "$live_id" ]; then
  code=$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-admin.jar -H "X-CSRF-Token: $csrf" -X DELETE "$API/api/v1/oncall/shifts/$live_id")
  check "smoke live shift deleted" 204 "$code"
else bad "smoke live shift not created: ${live_shift:0:160}"; fi
cal_start=$(python3 -c 'import datetime;print((datetime.datetime.now(datetime.UTC)+datetime.timedelta(days=5)).strftime("%Y-%m-%dT%H:%M:%SZ"))')
cal_end=$(python3 -c 'import datetime;print((datetime.datetime.now(datetime.UTC)+datetime.timedelta(days=6)).strftime("%Y-%m-%dT%H:%M:%SZ"))')
shift=$(curl -sS -b /tmp/qt-admin.jar -H "X-CSRF-Token: $csrf" -X POST "$API/api/v1/oncall/shifts" \
  -H 'Content-Type: application/json' \
  -d "{\"group\":\"Network Team\",\"user\":\"agent@demo.local\",\"starts_at\":\"$cal_start\",\"ends_at\":\"$cal_end\",\"note\":\"smoke rota\"}")
shiftid=$(python3 -c 'import json,sys;print(json.load(sys.stdin).get("id",""))' <<<"$shift")
if [ -n "$shiftid" ]; then ok "oncall shift created"; else bad "oncall create: ${shift:0:200}"; fi
code=$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-admin.jar -H "X-CSRF-Token: $csrf" -X POST "$API/api/v1/oncall/shifts" \
  -H 'Content-Type: application/json' \
  -d "{\"group\":\"Network Team\",\"user\":\"agent@demo.local\",\"starts_at\":\"$cal_end\",\"ends_at\":\"$cal_start\"}")
check "backwards shift rejected" 400 "$code"
code=$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-admin.jar -H "X-CSRF-Token: $csrf" -X DELETE "$API/api/v1/oncall/shifts/$shiftid")
check "oncall shift deleted" 204 "$code"
if grep -q '"count":2' <<<"$(mcp_call "$tokd14_val" "oncall_rota_expand" "{\"group\":\"Network Team\",\"weekday\":\"fri\",\"start\":\"09:00\",\"hours\":8,\"weeks\":2,\"users\":[\"agent@demo.local\"]}")"; then
  ok "MCP oncall_rota_expand"; else bad "mcp rota expand"; fi
if grep -q '"source"' <<<"$(mcp_call "$tokd14_val" "oncall_now" '{}')"; then
  ok "MCP oncall_now"; else bad "mcp oncall_now"; fi
if grep -q 'On-call' <<<"$(curl -sS -b /tmp/qt-web.jar "$WEB/oncall")"; then ok "web oncall page renders"; else bad "web oncall page"; fi
# chat platform webhooks (slack/teams stubs)
code=$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-admin.jar -H "X-CSRF-Token: $csrf" -X PUT "$API/api/v1/webhooks/smoke-pigeon" \
  -H 'Content-Type: application/json' -d '{"url":"http://127.0.0.1:9/x","platform":"carrier-pigeon"}')
check "invalid chat platform rejected" 400 "$code"
hook=$(curl -sS -b /tmp/qt-admin.jar -H "X-CSRF-Token: $csrf" -X PUT "$API/api/v1/webhooks/smoke-slack" \
  -H 'Content-Type: application/json' -d '{"url":"http://127.0.0.1:9/x","platform":"slack","events":["ticket.created"]}')
hid=$(python3 -c 'import json,sys;print(json.load(sys.stdin).get("id",""))' <<<"$hook")
if grep -q '"platform":"slack"' <<<"$hook"; then ok "slack platform round-trips"; else bad "platform echo: ${hook:0:160}"; fi
code=$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-admin.jar -H "X-CSRF-Token: $csrf" -X DELETE "$API/api/v1/webhooks/$hid")
check "chat endpoint deleted" 204 "$code"
code=$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-req.jar -X PUT "$API/api/v1/webhooks/smoke-nope" \
  -H "X-CSRF-Token: $rcsrf" -H 'Content-Type: application/json' -d '{"url":"http://127.0.0.1:9/x"}')
check "requester cannot manage webhooks" 403 "$code"
if grep -q 'Integrations' <<<"$(curl -sS -b /tmp/qt-web.jar "$WEB/notifications")"; then
  ok "web integrations card renders for manager-class"; else bad "web integrations card missing"; fi
# outbound notification mail: worker SMTP now lands in the bundled mailpit.
# (Inbound mail→IMAP is proven in internal/emailin/poll_imap_db_test.go —
# a live in-process IMAP server — because mailpit does not speak IMAP.)
if curl -m 2 -sf http://localhost:8025/api/v1/info >/dev/null 2>&1; then
  curl -sS -o /dev/null -b /tmp/qt-admin.jar -X POST "$API/api/v1/tickets/$rq_id/comments" \
    -H "X-CSRF-Token: $csrf" -H 'Content-Type: application/json' -d '{"body":"outbound mail smoke ping"}'
  mailseen=""
  for _ in 1 2 3 4 5 6 7 8 9 10; do
    sleep 2
    if curl -sS "http://localhost:8025/api/v1/messages?limit=100" | grep -q 'requester@demo.local'; then mailseen=yes; break; fi
  done
  if [ -n "$mailseen" ]; then ok "outbound notification email reaches mailpit"; else bad "no notification email landed in mailpit"; fi
else
  ok "mailpit unreachable — outbound mail check skipped (not compose)"
fi
# inbound ledger read surface: staff via REST + MCP, requester denied
ing=$(curl -sS -b /tmp/qt-admin.jar "$API/api/v1/email/ingestions?limit=5")
if grep -q '"ingestions"' <<<"$ing"; then ok "email ingestion ledger lists"; else bad "email/ingestions: ${ing:0:160}"; fi
code=$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-req.jar "$API/api/v1/email/ingestions")
check "requester cannot read ingestion ledger" 403 "$code"
if grep -q '"ingestions"' <<<"$(mcp_call "$tokd14_val" "email_ingestions" '{"limit":5}')"; then
  ok "MCP email_ingestions"; else bad "MCP email_ingestions"; fi
# bulk CSV import (onboarding seam): preview, commit, denial — REST and MCP
smemail="smoke-import-$(date +%s)@example.test"
dry=$(curl -sS -b /tmp/qt-admin.jar -H "X-CSRF-Token: $csrf" -H 'Content-Type: text/csv' \
  --data-binary "email,name,role
$smemail,Smoke Importee,agent" -X POST "$API/api/v1/imports/users?dry_run=1")
if grep -q 'would_invite' <<<"$dry"; then ok "users_import dry run previews rows"; else bad "users_import dry: ${dry:0:160}"; fi
real=$(curl -sS -b /tmp/qt-admin.jar -H "X-CSRF-Token: $csrf" -H 'Content-Type: text/csv' \
  --data-binary "email,name,role
$smemail,Smoke Importee,agent" -X POST "$API/api/v1/imports/users")
if grep -q '"status":"invited"' <<<"$real"; then ok "users_import creates the invitation"; else bad "users_import: ${real:0:160}"; fi
timp=$(curl -sS -b /tmp/qt-admin.jar -H "X-CSRF-Token: $csrf" -H 'Content-Type: text/csv' \
  --data-binary "title,type,priority
smoke csv-imported ticket $(date +%s),incident,low" -X POST "$API/api/v1/imports/tickets")
if grep -q '"status":"created"' <<<"$timp"; then ok "tickets_import creates tickets"; else bad "tickets_import: ${timp:0:160}"; fi
icode=$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-req.jar -H "X-CSRF-Token: $rcsrf" -H 'Content-Type: text/csv' \
  --data-binary "email,sneaky@example.test" -X POST "$API/api/v1/imports/users")
check "requester cannot bulk-import users" 403 "$icode"
if grep -q 'would_invite' <<<"$(mcp_call "$tokd14_val" "users_import" "{\"csv\":\"email\\nsmoke-mcp-$(date +%s)@example.test\\n\",\"dry_run\":true}")"; then
  ok "MCP users_import"; else bad "MCP users_import"; fi
if grep -q 'would_create' <<<"$(mcp_call "$tokd14_val" "tickets_import" "{\"csv\":\"title\\nsmoke mcp import $(date +%s)\\n\",\"dry_run\":true}")"; then
  ok "MCP tickets_import"; else bad "MCP tickets_import"; fi
if grep -q 'Bulk import' <<<"$(curl -sS -b /tmp/qt-web.jar "$WEB/admin?tab=import")"; then
  ok "web admin import tab renders"; else bad "web admin import tab missing"; fi
# whole-tenant data bundle (GDPR / exit portability): admin-only owner read
texp=$(curl -sS -b /tmp/qt-admin.jar "$API/api/v1/export/tenant")
if grep -q '"exported_at"' <<<"$texp" && grep -q '"tickets"' <<<"$texp" && grep -q '"sanitized"' <<<"$texp"; then
  ok "tenant export bundles the tenant"; else bad "tenant export: ${texp:0:160}"; fi
code=$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-req.jar "$API/api/v1/export/tenant")
check "requester cannot tenant-export" 403 "$code"
if grep -q '"counts"' <<<"$(mcp_call "$tokd14_val" "tenant_export" '{}')"; then
  ok "MCP tenant_export"; else bad "MCP tenant_export"; fi
code=$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-web.jar "$WEB/admin/export/tenant")
check "web tenant-export download proxies" 200 "$code"
# onboarding checklist: derived live, gated to the invite-capable, mirrored over MCP
onb=$(curl -sS -b /tmp/qt-admin.jar "$API/api/v1/onboarding/status")
if grep -q '"complete"' <<<"$onb" && grep -q '"people"' <<<"$onb"; then
  ok "onboarding status returns the checklist"; else bad "onboarding status: ${onb:0:160}"; fi
code=$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-req.jar "$API/api/v1/onboarding/status")
check "requester cannot read the onboarding checklist" 403 "$code"
if grep -q '"items"' <<<"$(mcp_call "$tokd14_val" "onboarding_status" '{}')"; then
  ok "MCP onboarding_status"; else bad "MCP onboarding_status"; fi
if grep -q 'Setup checklist' <<<"$(curl -sS -b /tmp/qt-web.jar "$WEB/onboarding")"; then
  ok "web onboarding wizard renders"; else bad "web onboarding wizard missing"; fi
# feature flags: registry from code, overrides in DB, enforced where the feature lives
feats=$(curl -sS -b /tmp/qt-admin.jar "$API/api/v1/features")
if grep -q '"key":"ai_suggestions"' <<<"$feats"; then ok "features list shows the registry"; else bad "features list: ${feats:0:160}"; fi
code=$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-req.jar "$API/api/v1/features")
check "requester can read flag state (UI hides what is off)" 200 "$code"
code=$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-req.jar -H "X-CSRF-Token: $rcsrf" -H 'Content-Type: application/json' -d '{"enabled":false}' -X PUT "$API/api/v1/features/ai_suggestions")
check "requester cannot flip a flag" 403 "$code"
code=$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-admin.jar -H "X-CSRF-Token: $csrf" -H 'Content-Type: application/json' -d '{"enabled":true}' -X PUT "$API/api/v1/features/made_up_flag")
check "unknown flag refused, not stored" 400 "$code"
curl -sS -b /tmp/qt-admin.jar -H "X-CSRF-Token: $csrf" -H 'Content-Type: application/json' \
  -d '{"enabled":false,"note":"smoke: gate proof"}' -X PUT "$API/api/v1/features/ai_suggestions" >/dev/null
# d8's session jar was cleared by the logout test above; the gate must refuse
# the feature's own owner, so re-authenticate rather than borrow admin's view.
curl -sS -c /tmp/qt-d8.jar -o /dev/null -X POST "$API/api/v1/auth/login" -H 'Content-Type: application/json' \
  -d "{\"email\":\"agent@demo.local\",\"password\":\"$AGENT_PW\",\"tenant\":\"demo\"}"
check "AI refuses at the service while the flag is off" 403 "$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-d8.jar "$API/api/v1/ai/triage/$ai_num")"
curl -sS -b /tmp/qt-admin.jar -H "X-CSRF-Token: $csrf" -H 'Content-Type: application/json' \
  -d '{"enabled":true,"note":"smoke: restored"}' -X PUT "$API/api/v1/features/ai_suggestions" >/dev/null
check "AI answers again once re-enabled" 200 "$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-d8.jar "$API/api/v1/ai/triage/$ai_num")"
if grep -q '"features"' <<<"$(mcp_call "$tokd14_val" "features_list" '{}')"; then
  ok "MCP features_list"; else bad "MCP features_list"; fi
if grep -q 'ai_suggestions' <<<"$(curl -sS -b /tmp/qt-web.jar "$WEB/admin?tab=flags")"; then
  ok "web admin flags tab renders"; else bad "web admin flags tab missing"; fi
curl -sS -o /dev/null -b /tmp/qt-admin.jar -X DELETE "$API/api/v1/tokens/$tokd14_id" -H "X-CSRF-Token: $csrf"
check "GET /web problems" 200 "$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-web.jar "$WEB/problems")"
ph=$(curl -sS -b /tmp/qt-web.jar "$WEB/problems/$knum")
if grep -q 'ARP' <<<"$ph" && grep -q 'Known error' <<<"$ph"; then ok "web problem page renders RCA trail"; else bad "web problem page misses RCA"; fi
check "GET /web incidents" 200 "$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-web.jar "$WEB/incidents")"

echo
echo "competitor gap & hardening waves (Wave 1-5)"
# Alerts webhook authz: requester is denied (403), staff can ingest & auto-resolve
check "requester denied alert webhook" 403 "$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-req.jar -H "X-CSRF-Token: $rcsrf" -H 'Content-Type: application/json' -d '{"fingerprint":"smoke-fp-req","title":"req alert"}' -X POST "$API/api/v1/alerts/webhook")"
fp="smoke-fp-$(date +%s)"
al_fire=$(curl -sS -b /tmp/qt-admin.jar -H "X-CSRF-Token: $csrf" -H 'Content-Type: application/json' \
  -d "{\"fingerprint\":\"$fp\",\"title\":\"Smoke CPU high\",\"severity\":\"high\",\"status\":\"firing\"}" -X POST "$API/api/v1/alerts/webhook")
if grep -q '"status":"firing"' <<<"$al_fire" && grep -q '"ticket_id":"' <<<"$al_fire"; then
  ok "alert webhook opens incident ticket on firing"; else bad "alert webhook firing: ${al_fire:0:180}"; fi
al_res=$(curl -sS -b /tmp/qt-admin.jar -H "X-CSRF-Token: $csrf" -H 'Content-Type: application/json' \
  -d "{\"fingerprint\":\"$fp\",\"status\":\"resolved\"}" -X POST "$API/api/v1/alerts/webhook")
if grep -q '"status":"resolved"' <<<"$al_res"; then
  ok "alert webhook auto-resolves on resolved"; else bad "alert webhook resolve: ${al_res:0:180}"; fi

# Routing simulator & ticket explainability
sim=$(curl -sS -b /tmp/qt-admin.jar -H "X-CSRF-Token: $csrf" -H 'Content-Type: application/json' \
  -d '{"title":"VPN is down","type":"incident","priority":"high","category":"network"}' -X POST "$API/api/v1/routing/simulate")
if grep -q '"steps"' <<<"$sim"; then ok "routing simulator returns trace steps"; else bad "routing simulate: ${sim:0:180}"; fi
expl=$(curl -sS -b /tmp/qt-admin.jar "$API/api/v1/tickets/$ai_num/explain")
# ExplainTicket serializes the trace as "executions" (the rule_executions table is storage, not the JSON key).
if grep -q '"executions"' <<<"$expl"; then ok "ticket explain returns execution trace"; else bad "ticket explain: ${expl:0:180}"; fi

# Idempotency payload fingerprint mismatch -> 422
idem_key="smoke-idem-$(date +%s)"
curl -sS -o /dev/null -b /tmp/qt-admin.jar -H "X-CSRF-Token: $csrf" -H "Idempotency-Key: $idem_key" \
  -H 'Content-Type: application/json' -d '{"name":"smoke-macro-1","body":"hello"}' -X POST "$API/api/v1/macros"
check "idempotency key reused with different body returns 422" 422 "$(curl -s -o /dev/null -w '%{http_code}' -b /tmp/qt-admin.jar -H "X-CSRF-Token: $csrf" -H "Idempotency-Key: $idem_key" \
  -H 'Content-Type: application/json' -d '{"name":"smoke-macro-2","body":"different"}' -X POST "$API/api/v1/macros")"

# Web UI surfaces for Wave 4-5
if grep -q 'Automations' <<<"$(curl -sS -b /tmp/qt-web.jar "$WEB/queues")"; then
  ok "web queues page renders automations & simulator"; else bad "web queues automations missing"; fi
if grep -q 'Change Freeze Windows' <<<"$(curl -sS -b /tmp/qt-web.jar "$WEB/changes")"; then
  ok "web changes page renders freeze windows"; else bad "web changes freeze windows missing"; fi
if grep -q 'Monitoring Alerts' <<<"$(curl -sS -b /tmp/qt-web.jar "$WEB/incidents")"; then
  ok "web incidents page renders monitoring alerts"; else bad "web incidents alerts missing"; fi

rm -f /tmp/qt-admin.jar /tmp/qt-req.jar /tmp/qt-mgr.jar /tmp/qt-web.jar /tmp/qt-tokens.html
echo
echo "smoke: $pass passed, $fail failed"
[[ $fail -eq 0 ]]
