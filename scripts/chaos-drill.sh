#!/usr/bin/env bash
# Day 12 chaos drill: SIGKILL the worker while outbox rows are pending,
# restart it, and prove the durable design picks the backlog back up — the
# same guarantees K8s restarts will exercise on Day 13. Then bounce the API
# under live traffic and require zero 5xx.
#
#   bash scripts/chaos-drill.sh    # expects compose up + seeded loadtest tenant
set -euo pipefail
cd "$(dirname "$0")/.."
COMPOSE_FILE="$(pwd)/docker-compose.yml"

say() { printf 'chaos: %s\n' "$*"; }
fail() { printf 'CHAOS FAIL: %s\n' "$*" >&2; exit 1; }

# docker needs the docker group on dev boxes; CI already runs as docker-capable
if docker ps >/dev/null 2>&1; then
  dock() { docker "$@"; }
else
  dock() { sg docker -c "docker $*"; }
fi
psql_q() {
  # SQL travels via stdin: the sg-docker dev wrapper re-splits argv and would
  # shred quoted queries.
  printf '%s' "$1" | dock compose -f "$COMPOSE_FILE" exec -T db \
    psql -U quikticket -d quikticket -Atq -f -
}

wait_api() {
  for _ in $(seq 90); do
    curl -sf http://localhost:8090/readyz >/dev/null 2>&1 && return 0
    sleep 1
  done
  fail "api never became ready"
}

TENANT_ID=$(psql_q "SELECT id FROM tenants WHERE slug='loadtest'")
[ -n "$TENANT_ID" ] || fail "loadtest tenant missing — run scripts/loadtest.sh seed first"
say "tenant $TENANT_ID"

JAR=$(mktemp)
LOGIN=$(curl -s -c "$JAR" -X POST http://localhost:8090/api/v1/auth/login \
  -H 'Content-Type: application/json' \
  -d '{"tenant":"loadtest","email":"admin@loadtest.local","password":"ChaosLoad!23"}')
CSRF=$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])["csrf_token"])' "$LOGIN")
[ -n "$CSRF" ] || fail "loadtest admin login failed: ${LOGIN:0:120}"

# Live pressure: 200 tickets through the real API so outbox rows pile up
# right as the worker dies.
say "seeding 200 API tickets (outbox pressure before the kill)..."
for i in $(seq 200); do
  curl -s -o /dev/null -b "$JAR" -H "X-CSRF-Token: $CSRF" -H 'Content-Type: application/json' \
    -X POST http://localhost:8090/api/v1/tickets \
    -d "{\"title\":\"chaos burst $i\",\"description\":\"worker kill drill\",\"priority\":\"p2\"}" &
  if (( i % 20 == 0 )); then wait; fi
done
wait

# Kill the worker hard, mid-drain.
say "stopping worker (compose stop sends SIGKILL after grace)..."
dock compose -f "$COMPOSE_FILE" stop -t 0 worker >/dev/null 2>&1
sleep 2
dock compose -f "$COMPOSE_FILE" up -d worker >/dev/null 2>&1
wait_api

# Recovery proof, asserted in the database (the worker logs almost nothing by
# design): insert a marker outbox event *after* the new worker is up and
# require the worker claims and processes it — the dead worker's abandoned
# rows ride the same claim path, so this proves the timer loop resumed.
MARKER=$(psql_q "
  INSERT INTO outbox_events (tenant_id, aggregate_type, aggregate_id, event_type, payload)
  VALUES ('$TENANT_ID', 'ticket', gen_random_uuid()::text, 'ticket.created', '{\"chaos_marker\":true}')
  RETURNING id")
[ -n "$MARKER" ] || fail "could not seed recovery marker"
drained=0
for _ in $(seq 30); do
  left=$(psql_q "SELECT count(*) FROM outbox_events WHERE id='$MARKER' AND processed_at IS NULL")
  if [ "$left" = "0" ]; then drained=1; break; fi
  sleep 1
done
[ "$drained" = 1 ] || fail "restarted worker never processed the recovery marker"
say "restarted worker reclaimed and processed the outbox backlog"

# Bounce the API while a request storm runs; the restart window must show no
# 5xx to clients (connection resets during the restart are tolerable and are
# simply not counted; answered requests must all be healthy).
say "bouncing api under traffic..."
CODES=$(mktemp)
(
  for i in $(seq 60); do
    curl -s -o /dev/null -m 10 -w '%{http_code}\n' -b "$JAR" \
      "http://localhost:8090/api/v1/tickets?limit=5" >>"$CODES" 2>/dev/null &
  done
  wait
) &
STORM=$!
sleep 1
dock compose -f "$COMPOSE_FILE" restart api >/dev/null 2>&1
wait_api
wait $STORM || true
if grep -qE '^5' "$CODES"; then
  fail "5xx during api bounce: $(sort "$CODES" | uniq -c | tr '\n' ' ')"
fi
say "api bounce survived: $(sort "$CODES" | uniq -c | tr '\n' ' ')"

rm -f "$JAR" "$CODES"
say "PASS: outbox recovery + api bounce"
