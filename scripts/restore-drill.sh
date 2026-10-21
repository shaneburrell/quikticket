#!/usr/bin/env bash
# Restore drill (Day 11 acceptance: "the restore drill works with compose").
# A backup you never restored is a rumor. This script:
#
#   1. dumps the live compose database
#   2. restores it into a scratch database on the same Postgres
#   3. asserts goose version + row counts match the source
#   4. boots the real API against the restored copy and logs in over HTTP
#   5. drops the scratch database
#
# Only the scratch DB is ever touched; the live stack is read-only throughout.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."

COMPOSE="${COMPOSE:-docker compose}"
DRILL_DB="${DRILL_DB:-qt_restore_drill}"
DRILL_PORT="${DRILL_PORT:-8099}"
DEMO_PW="${QUIK_BOOTSTRAP_ADMIN_PASSWORD:-ChangeMe!23}"
BIN="${BIN:-bin/quikticket}"
SRC="${QUIK_DATABASE_URL:-postgres://quikticket:quikticket@localhost:5433/quikticket?sslmode=disable}"
# Rewrite the source DSN to point at the scratch database. (sed, not bash ${x/y}:
# the ? after the dbname is a glob wildcard inside bash patterns and it happily
# matched the user-info separator first — learned that the hard way.)
DRILL_URL=$(printf '%s' "$SRC" | sed "s|/quikticket?\(.*\)$|/$DRILL_DB?\1|")
[[ "$DRILL_URL" == "$SRC" ]] && { echo "cannot build drill URL from QUIK_DATABASE_URL"; exit 1; }
[[ "$DRILL_DB" == "quikticket" ]] && { echo "refusing: drill db must not be the live db"; exit 1; }

fail() { echo "DRILL FAILED: $1"; $COMPOSE exec -T db dropdb --if-exists -U quikticket "$DRILL_DB" || true; exit 1; }
info() { echo "  · $1"; }

[[ -x "$BIN" ]] || { echo "building $BIN"; go build -o "$BIN" ./cmd/quikticket; }

TMP="$(mktemp /tmp/qt-drill-XXXXXX.dump)"
trap 'rm -f "$TMP"; $COMPOSE exec -T db dropdb --if-exists -U quikticket "$DRILL_DB" 2>/dev/null || true' EXIT

echo "1. dumping live database"
$COMPOSE exec -T db pg_dump -U quikticket -d quikticket --no-owner -Fc > "$TMP"
info "$(du -h "$TMP" | cut -f1) dumped"

echo "2. restoring into $DRILL_DB"
$COMPOSE exec -T db dropdb --if-exists -U quikticket "$DRILL_DB"
$COMPOSE exec -T db createdb -U quikticket "$DRILL_DB"
$COMPOSE exec -T db pg_restore -U quikticket -d "$DRILL_DB" --no-owner < "$TMP"

echo "3. comparing source vs restore"
q() { $COMPOSE exec -T db psql -U quikticket -d "$1" -tA -c "$2"; }
SRC_GOOSE=$(q quikticket 'SELECT version_id FROM goose_db_version ORDER BY id DESC LIMIT 1')
DRILL_GOOSE=$(q "$DRILL_DB" 'SELECT version_id FROM goose_db_version ORDER BY id DESC LIMIT 1')
[[ "$SRC_GOOSE" == "$DRILL_GOOSE" ]] || fail "goose version differs ($SRC_GOOSE vs $DRILL_GOOSE)"
info "goose version $SRC_GOOSE matches"
for tbl in tickets users ticket_comments audit_log changes configuration_items; do
	s=$(q quikticket "SELECT count(*) FROM $tbl")
	d=$(q "$DRILL_DB" "SELECT count(*) FROM $tbl")
	[[ "$s" == "$d" ]] || fail "$tbl row count $s vs $d"
	info "$tbl: $s rows"
done

echo "4. booting the API against the restored copy (:$DRILL_PORT)"
QUIK_DATABASE_URL="$DRILL_URL" QUIK_HTTP_ADDR=":$DRILL_PORT" QUIK_AUTO_MIGRATE=false \
QUIK_ENV=dev QUIK_MCP_ENABLED=false "$BIN" serve > /tmp/opencode/drill-api.log 2>&1 &
API_PID=$!
trap 'kill $API_PID 2>/dev/null || true; rm -f "$TMP"; $COMPOSE exec -T db dropdb --if-exists -U quikticket "$DRILL_DB" 2>/dev/null || true' EXIT
for i in $(seq 1 30); do
	curl -fsS "http://localhost:$DRILL_PORT/healthz" >/dev/null 2>&1 && break
	sleep 0.5
	[[ $i == 30 ]] && { cat /tmp/opencode/drill-api.log | tail -5; fail "API against restore never went healthy"; }
done
info "healthz ok"
curl -fsS "http://localhost:$DRILL_PORT/readyz" >/dev/null || fail "readyz against restore failed"
info "readyz ok"
CODE=$(curl -s -o /dev/null -w '%{http_code}' -X POST "http://localhost:$DRILL_PORT/api/v1/auth/login" \
	-H 'Content-Type: application/json' \
	-d "{\"email\":\"admin@demo.local\",\"password\":\"$DEMO_PW\",\"tenant\":\"demo\"}")
[[ "$CODE" == "200" ]] || fail "login against restored copy returned $CODE"
info "demo admin login against the restored copy: 200"

echo "restore drill PASSED: backup → restore → counts match → API serves → login works"
