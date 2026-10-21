#!/usr/bin/env bash
# Day 12 load harness: seed a dedicated tenant with bulk data, run a 500-VU
# k6 profile against the compose stack, then hand off to the chaos drill.
#
#   bash scripts/loadtest.sh seed      # bulk seed loadtest tenant (idempotent)
#   bash scripts/loadtest.sh k6        # 500 VU x 2m profile, thresholds enforced
#   bash scripts/loadtest.sh chaos     # worker kill + api bounce (chaos-drill.sh)
#   bash scripts/loadtest.sh all       # seed -> k6 -> chaos
set -euo pipefail
cd "$(dirname "$0")/.."
COMPOSE_FILE="$(pwd)/docker-compose.yml"
LOAD_TENANT=loadtest
LOAD_EMAIL=admin@loadtest.local
LOAD_PW='ChaosLoad!23'

say() { printf 'loadtest: %s\n' "$*"; }
fail() { printf 'LOADTEST FAIL: %s\n' "$*" >&2; exit 1; }

# docker needs the docker group on dev boxes; CI already runs as docker-capable
if docker ps >/dev/null 2>&1; then
  dock() { docker "$@"; }
else
  dock() { sg docker -c "docker $*"; }
fi
pg() {
  printf '%s' "$1" | dock compose -f "$COMPOSE_FILE" exec -T db \
    psql -U quikticket -d quikticket -v ON_ERROR_STOP=1 -Atq -f -
}
wait_api() {
  for _ in $(seq 90); do
    curl -sf http://localhost:8090/readyz >/dev/null 2>&1 && return 0
    sleep 1
  done
  fail "api never became ready"
}

seed() {
  say "hashing load admin password (argon2id, same params as the app)..."
  local hash
  hash=$(go run ./tools/pwhash "$LOAD_PW")
  [ -n "$hash" ] || fail "pwhash produced nothing"

  say "ensuring tenant, roles, admin user, workflow, ci types..."
  # The argon2 hash is full of $ characters: it travels inside the STDIN SQL
  # (never argv, which the sg-docker dev wrapper re-splits and re-expands).
  local SQL
  SQL=$(cat <<EOF
\\set ON_ERROR_STOP on
INSERT INTO tenants (slug,name,locale,timezone,ticket_prefix,settings)
VALUES ('$LOAD_TENANT','Load Test','en-US','UTC','LRT','{}'::jsonb)
ON CONFLICT (slug) DO NOTHING;

INSERT INTO roles (tenant_id,name,description,is_builtin,permissions)
SELECT t.id,r.name,r.description,r.is_builtin,r.permissions
FROM tenants t JOIN roles r ON r.tenant_id=(SELECT id FROM tenants WHERE slug='demo')
WHERE t.slug='$LOAD_TENANT'
  AND NOT EXISTS (SELECT 1 FROM roles x WHERE x.tenant_id=t.id AND x.name=r.name);

INSERT INTO users (email,password_hash,display_name,title,phone,locale,timezone,avatar_url,is_active,is_service_account)
VALUES ('$LOAD_EMAIL','$hash','Load Admin','','','en-US','UTC','',true,false)
ON CONFLICT (email) DO UPDATE SET password_hash=EXCLUDED.password_hash, is_active=true;

INSERT INTO memberships (tenant_id,user_id,role,is_active)
SELECT t.id,u.id,'admin',true
FROM tenants t JOIN users u ON u.email='$LOAD_EMAIL'
WHERE t.slug='$LOAD_TENANT'
  AND NOT EXISTS (SELECT 1 FROM memberships m WHERE m.tenant_id=t.id AND m.user_id=u.id AND m.role='admin');

INSERT INTO ticket_types (tenant_id,name,label,prefix,description,is_incident,default_priority,is_active,sort)
SELECT t.id,dt.name,dt.label,dt.prefix,dt.description,dt.is_incident,dt.default_priority,dt.is_active,dt.sort
FROM tenants t JOIN tenants d ON d.slug='demo' JOIN ticket_types dt ON dt.tenant_id=d.id
WHERE t.slug='$LOAD_TENANT' AND NOT EXISTS (SELECT 1 FROM ticket_types x WHERE x.tenant_id=t.id);

INSERT INTO ticket_statuses (tenant_id,ticket_type_id,name,label,category,is_default,is_final,sort)
SELECT t.id,nt.id,ds.name,ds.label,ds.category,ds.is_default,ds.is_final,ds.sort
FROM tenants t
JOIN tenants d ON d.slug='demo'
JOIN ticket_types dt ON dt.tenant_id=d.id
JOIN ticket_statuses ds ON ds.ticket_type_id=dt.id
JOIN ticket_types nt ON nt.tenant_id=t.id AND nt.name=dt.name
WHERE t.slug='$LOAD_TENANT'
  AND NOT EXISTS (SELECT 1 FROM ticket_statuses x WHERE x.tenant_id=t.id);

INSERT INTO ticket_transitions (tenant_id,ticket_type_id,from_status,to_status,label,permission,required_fields,conditions,comment_required,sort)
SELECT t.id,nt.id,ds.from_status,ds.to_status,ds.label,ds.permission,ds.required_fields,ds.conditions,ds.comment_required,ds.sort
FROM tenants t
JOIN tenants d ON d.slug='demo'
JOIN ticket_types dt ON dt.tenant_id=d.id
JOIN ticket_transitions ds ON ds.ticket_type_id=dt.id
JOIN ticket_types nt ON nt.tenant_id=t.id AND nt.name=dt.name
WHERE t.slug='$LOAD_TENANT'
  AND NOT EXISTS (SELECT 1 FROM ticket_transitions x WHERE x.tenant_id=t.id);

INSERT INTO ci_types (tenant_id,name,class,description,attributes,is_active)
SELECT t.id,dc.name,dc.class,dc.description,dc.attributes,dc.is_active
FROM tenants t JOIN tenants d ON d.slug='demo' JOIN ci_types dc ON dc.tenant_id=d.id
WHERE t.slug='$LOAD_TENANT' AND NOT EXISTS (SELECT 1 FROM ci_types x WHERE x.tenant_id=t.id);
EOF
)
  printf '%s' "$SQL" | dock compose -f "$COMPOSE_FILE" exec -T db \
    psql -U quikticket -d quikticket -v ON_ERROR_STOP=1 -q -f -

  local have
  have=$(pg "SELECT count(*) FROM tickets t JOIN tenants x ON x.id=t.tenant_id WHERE x.slug='$LOAD_TENANT'")
  if [ "${have:-0}" -ge 100000 ]; then
    say "tickets already seeded ($have) — skipping bulk insert"
  else
    say "inserting 100k tickets (FTS trigger runs per row, give it a minute)..."
    pg "
INSERT INTO tickets (tenant_id,ticket_type_id,number,status,title,description,priority,source,created_at,updated_at)
SELECT lt.tenant_id, lt.type_id, 'LRT'||lpad(g::text,7,'0'),
  (ARRAY['new','in_progress','pending','resolved','closed','closed','resolved','closed'])[1+floor(random()*8)::int],
  'Load ticket '||g||' '||(ARRAY['database outage','network flap','disk full','vpn dropped','db latency','mail bounce'])[1+floor(random()*6)::int],
  'Seeded load ticket '||g||' for the k6 search profile (load).',
  (ARRAY['critical','high','medium','medium','low'])[1+floor(random()*5)::int],
  'api', now() - random()*interval '35 days', now() - random()*interval '35 days'
FROM generate_series(1,100000) g,
  (SELECT t.id AS tenant_id,
          (SELECT id FROM ticket_types tt WHERE tt.tenant_id=t.id ORDER BY sort LIMIT 1) AS type_id
   FROM tenants t WHERE t.slug='$LOAD_TENANT') lt
ON CONFLICT DO NOTHING;"
  fi

  have=$(pg "SELECT count(*) FROM configuration_items c JOIN tenants x ON x.id=c.tenant_id WHERE x.slug='$LOAD_TENANT'")
  if [ "${have:-0}" -ge 9500 ]; then
    say "CIs already seeded ($have) — skipping"
  else
    say "inserting 10k configuration items..."
    pg "
INSERT INTO configuration_items (tenant_id,ci_type_id,name,description,status,use_status,criticality,attributes,location,source)
SELECT lt.tenant_id, lt.ids[1+floor(random()*array_length(lt.ids,1))::int],
  'db-'||(ARRAY['prod','stage','dev'])[1+floor(random()*3)::int]||'-'||lpad(g::text,4,'0'),
  'Seeded CI for the load drill ('||g||')', 'operational','live',
  (ARRAY['critical','high','medium'])[1+floor(random()*3)::int], '{}'::jsonb, 'dc1', 'manual'
FROM generate_series(1,10000) g,
  (SELECT t.id AS tenant_id, array_agg(c.id) AS ids
   FROM tenants t JOIN ci_types c ON c.tenant_id=t.id
   WHERE t.slug='$LOAD_TENANT' GROUP BY t.id) lt
ON CONFLICT DO NOTHING;"
  fi

  # 500 distinct load users: 500 VUs sharing ONE account would thrash the
  # per-user session cap (each login evicts another VU) and storm argon2.
  # One account per VU is also the honest multi-user model. Same hash for all
  # (argon2 is deliberately slow; generating 500 would burn a CI minute).
  say "ensuring 500 load users (role: agent)..."
  SQL=$(cat <<EOF
\\set ON_ERROR_STOP on
INSERT INTO users (email,password_hash,display_name,title,phone,locale,timezone,avatar_url,is_active,is_service_account)
SELECT 'load'||lpad(g::text,3,'0')||'@$LOAD_TENANT.local','$hash','Load User '||g,'','','en-US','UTC','',true,false
FROM generate_series(1,500) g
ON CONFLICT (email) DO UPDATE SET password_hash=EXCLUDED.password_hash, is_active=true;

INSERT INTO memberships (tenant_id,user_id,role,is_active)
SELECT t.id,u.id,'agent',true
FROM tenants t JOIN users u ON u.email LIKE 'load%@$LOAD_TENANT.local'
WHERE t.slug='$LOAD_TENANT'
  AND NOT EXISTS (SELECT 1 FROM memberships m WHERE m.tenant_id=t.id AND m.user_id=u.id);
EOF
)
  printf '%s' "$SQL" | dock compose -f "$COMPOSE_FILE" exec -T db \
    psql -U quikticket -d quikticket -v ON_ERROR_STOP=1 -q -f -

  pg "ANALYZE tickets; ANALYZE configuration_items;" >/dev/null
  say "seed done: tickets=$(pg "SELECT count(*) FROM tickets t JOIN tenants x ON x.id=t.tenant_id WHERE x.slug='$LOAD_TENANT'") cis=$(pg "SELECT count(*) FROM configuration_items c JOIN tenants x ON x.id=c.tenant_id WHERE x.slug='$LOAD_TENANT'") users=$(pg "SELECT count(*) FROM users WHERE email LIKE 'load%@$LOAD_TENANT.local'")"
}

k6_run() {
  command -v curl >/dev/null || fail "curl required"
  dock pull grafana/k6:2.3.0 >/dev/null
  # Rate limits (per-IP and per-principal token buckets) are load-tested in
  # their own right; a throughput profile from a single k6 host IP would
  # otherwise measure the limiter, not the API. Raise the buckets for the run,
  # restore the dev defaults after — both via compose env.
  say "raising API rate limits + DB pool for the load window..."
  QUIK_RATE_RPS=100000 QUIK_RATE_BURST=200000 QUIK_RATE_IP_RPS=100000 QUIK_RATE_IP_BURST=200000 \
    QUIK_DB_MAX_CONNS=40 \
    dock compose -f "$COMPOSE_FILE" up -d --no-build api worker >/dev/null
  wait_api
  # Drain the outbox before measuring: the worker catching up on a previous
  # run's fan-out backlog contends for the same CPU/DB and would poison the
  # baseline. Cap the wait so a stalled queue surfaces as a breach, not a hang.
  say "draining outbox before baseline (max 120s)..."
  local left=999999
  for _ in $(seq 120); do
    left=$(pg "SELECT count(*) FROM outbox_events WHERE processed_at IS NULL")
    [ "${left:-999999}" -lt 50 ] && break
    sleep 1
  done
  say "  outbox left: ${left:-?}"
  # Derive the compose network from the running api container so this works
  # no matter what the compose project is named.
  local net
  local cid
  cid=$(dock compose -f "$COMPOSE_FILE" ps -q api | head -1)
  # NB: no spaces inside the --format arg: the sg-docker dev wrapper re-splits
  # the command string. This template prints "map[<net>:{...}]" — first key wins.
  net=$(dock inspect "$cid" --format '{{.NetworkSettings.Networks}}' | sed 's/^map\[\([^:]*\):.*/\1/')
  [ -n "$net" ] || fail "cannot find compose network — is the stack up?"
  say "running k6 via host.docker.internal:8090 (network $net)..."
  # Two phases (threshold tiers built into the script):
  #   1. baseline: service-rate profile with tight p95 tripwires
  #   2. stress:   the 500-VU capacity probe — gate is correctness + no wedge
  # k6 exits nonzero on threshold breach; that IS the gate. Output at .drill/.
  mkdir -p .drill
  local k6_status=0
  _k6_phase() { # $1=name $2=vus $3=hold $4=think
    say "  phase $1: VUS=$2 HOLD=$3 THINK=$4"
    if dock run --rm --network "$net" --add-host host.docker.internal:host-gateway \
      -v "$PWD/load/testdata:/d:ro" \
      -e BASE=http://host.docker.internal:8090 -e TENANT="$LOAD_TENANT" \
      -e "PASSWORD=$LOAD_PW" -e VUS="$2" -e HOLD="$3" -e THINK="$4" \
      grafana/k6:2.3.0 run /d/loadtest_k6.js >".drill/k6-$1.out" 2>&1; then
      say "  phase $1: thresholds OK"
    else
      say "  phase $1: THRESHOLDS BREACHED"
      k6_status=1
    fi
    grep -E "checks_(succeeded|failed)" ".drill/k6-$1.out" | sed 's/^ */  /' | sed 's/^/loadtest: /'
  }
  _k6_phase baseline 25 60s 0.2
  _k6_phase stress 500 2m 0.2
  say "restoring dev rate limits..."
  dock compose -f "$COMPOSE_FILE" up -d --no-build api worker >/dev/null
  wait_api
  if [ "$k6_status" = 0 ]; then
    say "k6 thresholds satisfied (.drill/k6-baseline.out, .drill/k6-stress.out)"
  else
    fail "k6 thresholds breached (.drill/k6-baseline.out, .drill/k6-stress.out)"
  fi
}

chaos() { bash scripts/chaos-drill.sh; }

case "${1:-all}" in
  seed) seed ;;
  k6) k6_run ;;
  chaos) chaos ;;
  all) seed; k6_run; chaos ;;
  *) fail "usage: $0 [seed|k6|chaos|all]" ;;
esac
