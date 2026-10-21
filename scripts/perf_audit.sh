#!/usr/bin/env bash
# Day 14 perf audit: pagination/EXPLAIN audit of the top queries.
#
#   bash scripts/perf_audit.sh seed      # top up the loadtest tenant with the
#                                        # bulk the k6 seed lacks (comments,
#                                        # changes, KB, timers, catalog, assets,
#                                        # ratings) — idempotent
#   bash scripts/perf_audit.sh explain   # EXPLAIN (ANALYZE, BUFFERS) battery
#                                        # over ~20 representative hot queries
#   bash scripts/perf_audit.sh all       # seed -> explain  (default)
#
# Why the loadtest tenant: Day-12's harness already keeps ~120k tickets and
# ~16k CIs there, so this audit runs against real row counts, not an empty
# demo DB where every plan would honestly be a seq scan. The queries below are
# representative materializations of the SQL internal/repo builds — same
# WHERE shapes, same ORDER, same LIMITs — so plans transfer; see docs/PERF.md
# for what each query stands for.
set -euo pipefail
cd "$(dirname "$0")/.."
LOAD_TENANT=loadtest

if docker ps >/dev/null 2>&1; then
  dock() { docker "$@"; }
else
  dock() { sg docker -c "docker $*"; }
fi
pg() {
  printf '%s' "$1" | dock compose exec -T db \
    psql -U quikticket -d quikticket -v ON_ERROR_STOP=1 -Atq -f -
}

seed() {
  echo "perf-audit: topping up ${LOAD_TENANT} volume (every step idempotent)..."

  pg "\\set ON_ERROR_STOP on
-- people first: requesters and assignees make the queue queries real
WITH mm AS (SELECT array_agg(m.user_id ORDER BY u.email) ids FROM memberships m
             JOIN tenants t ON t.id = m.tenant_id
             JOIN users u ON u.id = m.user_id WHERE t.slug='${LOAD_TENANT}')
UPDATE tickets SET
  requester_id = mm.ids[1 + abs(hashtext(tickets.id::text)) % array_length(mm.ids,1)],
  assignee_id  = CASE WHEN abs(hashtext(tickets.id::text || 'a')) % 10 < 4
                      THEN mm.ids[1 + abs(hashtext(tickets.id::text || 'a')) % array_length(mm.ids,1)]
                 END
FROM mm
WHERE tickets.tenant_id = (SELECT id FROM tenants WHERE slug='${LOAD_TENANT}')
  AND tickets.requester_id IS NULL;

-- routing groups, and some tickets routed
WITH g(name) AS (VALUES ('Service Desk'),('Network Team'),('Infra Team'))
INSERT INTO \"groups\" (tenant_id, name, description, strategy)
SELECT (SELECT id FROM tenants WHERE slug='${LOAD_TENANT}'), g.name, 'perf audit', 'round_robin'
FROM g WHERE NOT EXISTS (SELECT 1 FROM \"groups\" x
  WHERE x.tenant_id = (SELECT id FROM tenants WHERE slug='${LOAD_TENANT}'));
WITH gs AS (SELECT array_agg(id) ids FROM \"groups\"
             WHERE tenant_id = (SELECT id FROM tenants WHERE slug='${LOAD_TENANT}'))
UPDATE tickets SET group_id = gs.ids[1 + abs(hashtext(tickets.id::text || 'g')) % array_length(gs.ids,1)]
FROM gs WHERE tickets.tenant_id = (SELECT id FROM tenants WHERE slug='${LOAD_TENANT}')
  AND tickets.group_id IS NULL AND abs(hashtext(tickets.id::text || 'r')) % 5 = 0;

-- one comment per second ticket (the FTS trigger runs per row)
INSERT INTO ticket_comments (tenant_id, ticket_id, author_id, body, visibility)
SELECT t.tenant_id, t.id, t.requester_id,
       'Perf audit comment ' || g || ' on ' || t.number || ' ' ||
       (ARRAY['checked vpn','rebooted apac router','patched db','closed loop','escalated'])[1+g%5],
       CASE WHEN g%4 = 0 THEN 'internal' ELSE 'public' END
FROM (SELECT id, tenant_id, number, requester_id, row_number() OVER (ORDER BY id) g
      FROM tickets WHERE tenant_id = (SELECT id FROM tenants WHERE slug='${LOAD_TENANT}')
        AND requester_id IS NOT NULL) t
WHERE t.g % 2 = 0
  AND NOT EXISTS (SELECT 1 FROM ticket_comments c
                  WHERE c.tenant_id = (SELECT id FROM tenants WHERE slug='${LOAD_TENANT}'));

-- changes: a spread across the workflow
INSERT INTO changes (tenant_id, number, short_description, kind, state, risk, impact, owner_id, created_by,
                     scheduled_start, scheduled_end, created_at, updated_at)
SELECT lt, 'CH-'||lpad(g::text,5,'0'), 'Perf change '||g,
  (ARRAY['normal','standard','emergency'])[1+g%3],
  (ARRAY['draft','assess','schedule','approve','implement','verify','closed','cancelled'])[1+g%8],
  (ARRAY['low','moderate','high'])[1+g%3],
  (ARRAY['critical','high','medium','low'])[1+g%4],
  (SELECT u.id FROM users u JOIN memberships m ON m.user_id=u.id
    WHERE m.tenant_id=lt ORDER BY u.email LIMIT 1),
  (SELECT u.id FROM users u JOIN memberships m ON m.user_id=u.id
    WHERE m.tenant_id=lt ORDER BY u.email LIMIT 1),
  now()+interval '1 day', now()+interval '2 days',
  now() - random()*interval '35 days', now() - random()*interval '35 days'
FROM generate_series(1,3000) g, (SELECT id AS lt FROM tenants WHERE slug='${LOAD_TENANT}') x
WHERE NOT EXISTS (SELECT 1 FROM changes WHERE tenant_id=lt);

-- KB: spaces + published articles with real bodies
WITH lt AS (SELECT id FROM tenants WHERE slug='${LOAD_TENANT}')
INSERT INTO kb_spaces (tenant_id, name, description)
SELECT lt.id, 'Space '||s, 'perf audit' FROM generate_series(1,5) s, lt
WHERE NOT EXISTS (SELECT 1 FROM kb_spaces WHERE tenant_id=lt.id);
WITH lt AS (SELECT id FROM tenants WHERE slug='${LOAD_TENANT}'),
     sp AS (SELECT id, row_number() OVER (ORDER BY id) n FROM kb_spaces
            WHERE tenant_id=(SELECT id FROM tenants WHERE slug='${LOAD_TENANT}'))
INSERT INTO kb_articles (tenant_id, space_id, number, slug, title, body, state, published_at, created_at, updated_at)
SELECT lt.id, sp.id, 'KBA-'||lpad(g::text,5,'0'), 'perf-article-'||g,
  'Guide '||g||' '||(ARRAY['vpn troubleshooting','wifi dead zones','disk pressure','mail bounces','db latency','onboarding laptop'])[1+g%6],
  'Perf audit article body '||g||' walking through '||(ARRAY['vpn','wifi','disk','mail','db','laptop'])[1+g%6]||' steps for the service desk.',
  'published', now(), now() - random()*interval '30 days', now() - random()*interval '30 days'
FROM generate_series(1,2000) g
CROSS JOIN lt
JOIN sp ON sp.n = 1 + g%5
WHERE NOT EXISTS (SELECT 1 FROM kb_articles WHERE tenant_id=lt.id);

-- problems
INSERT INTO problem_records (tenant_id, number, title, status, created_at, updated_at)
SELECT lt, 'PRB-'||lpad(g::text,5,'0'),
  'Perf problem '||g||' '||(ARRAY['recurring vpn drop','wifi flap cluster','disk fill pattern','mail queue backlog','db lock contention'])[1+g%5],
  (ARRAY['new','investigate','fix','closed'])[1+g%4],
  now() - random()*interval '30 days', now() - random()*interval '30 days'
FROM generate_series(1,1000) g, (SELECT id AS lt FROM tenants WHERE slug='${LOAD_TENANT}') x
WHERE NOT EXISTS (SELECT 1 FROM problem_records WHERE tenant_id=lt);

-- SLA: one policy per flavor, running timers half overdue (worker tick shape)
WITH lt AS (SELECT id FROM tenants WHERE slug='${LOAD_TENANT}')
INSERT INTO sla_policies (tenant_id, name, first_response_mins, first_fix_mins, resolution_mins)
SELECT lt.id, n, m, m*4, m*8 FROM (VALUES ('p1 gold',15),('p2 silver',60),('p3 bronze',240)) v(n,m), lt
WHERE NOT EXISTS (SELECT 1 FROM sla_policies WHERE tenant_id=lt.id);
WITH lt AS (SELECT id FROM tenants WHERE slug='${LOAD_TENANT}'),
     pol AS (SELECT id, row_number() OVER (ORDER BY name) n FROM sla_policies
             WHERE tenant_id=(SELECT id FROM tenants WHERE slug='${LOAD_TENANT}')),
     tk AS (SELECT id, tenant_id, created_at FROM tickets
            WHERE tenant_id=(SELECT id FROM tenants WHERE slug='${LOAD_TENANT}')
              AND status IN ('new','in_progress')
            ORDER BY updated_at DESC LIMIT 4000)
INSERT INTO sla_timers (tenant_id, ticket_id, policy_id, kind, anchor_at, target_ms, remaining_ms, due_at, warn_at, state)
SELECT tk.tenant_id, tk.id, pol.id, 'first_response', tk.created_at, 3600000, 1800000,
  CASE WHEN abs(hashtext(tk.id::text)) % 2 = 0
       THEN now() - random()*interval '2 days' ELSE now() + random()*interval '3 days' END,
  now() - interval '1 hour', 'running'
FROM tk JOIN pol ON pol.n = 1 + abs(hashtext(tk.id::text||'p')) % 3
WHERE NOT EXISTS (SELECT 1 FROM sla_timers WHERE tenant_id=tk.tenant_id);

-- catalog: items, orders in flight, order lines
WITH lt AS (SELECT id FROM tenants WHERE slug='${LOAD_TENANT}')
INSERT INTO catalog_items (tenant_id, name, description, is_active)
SELECT lt.id, 'Perf item '||g, 'perf audit catalog', true FROM generate_series(1,20) g, lt
WHERE NOT EXISTS (SELECT 1 FROM catalog_items WHERE tenant_id=lt.id);
WITH lt AS (SELECT id FROM tenants WHERE slug='${LOAD_TENANT}'),
     it AS (SELECT id, name, row_number() OVER (ORDER BY name) n FROM catalog_items
            WHERE tenant_id=(SELECT id FROM tenants WHERE slug='${LOAD_TENANT}')),
     usr AS (SELECT array_agg(u.id ORDER BY u.email) ids FROM users u
             JOIN memberships m ON m.user_id=u.id
             JOIN tenants t ON t.id=m.tenant_id WHERE t.slug='${LOAD_TENANT}')
INSERT INTO catalog_orders (tenant_id, number, requester_id, state, created_at, updated_at)
SELECT lt.id, 'ORD-'||lpad(g::text,5,'0'), usr.ids[1+g % array_length(usr.ids,1)],
  (ARRAY['pending_approval','fulfillment','fulfilled','rejected','cancelled'])[1+g%5],
  now() - random()*interval '30 days', now() - random()*interval '30 days'
FROM generate_series(1,2000) g, lt, usr
WHERE NOT EXISTS (SELECT 1 FROM catalog_orders WHERE tenant_id=lt.id);
WITH lt AS (SELECT id FROM tenants WHERE slug='${LOAD_TENANT}'),
     ord AS (SELECT id, row_number() OVER (ORDER BY number) n FROM catalog_orders
             WHERE tenant_id=(SELECT id FROM tenants WHERE slug='${LOAD_TENANT}')),
     it AS (SELECT id, name, row_number() OVER (ORDER BY name) n FROM catalog_items
            WHERE tenant_id=(SELECT id FROM tenants WHERE slug='${LOAD_TENANT}'))
INSERT INTO catalog_order_items (tenant_id, order_id, item_name, quantity)
SELECT lt.id, ord.id, it.name, 1 + ord.n % 2 FROM ord
JOIN it ON it.n = 1 + ord.n % 20, lt
WHERE NOT EXISTS (SELECT 1 FROM catalog_order_items WHERE tenant_id=lt.id);

-- close the loop: resolved/closed tickets get response+resolution stamps
-- (scorecard aggregates live on these)
UPDATE tickets SET
  first_response_at = created_at + (random() * interval '6 hours'),
  resolved_at = created_at + (interval '1 hour' + random() * interval '4 days'),
  closed_at = CASE WHEN status = 'closed'
                   THEN created_at + interval '5 days' ELSE closed_at END
WHERE tenant_id = (SELECT id FROM tenants WHERE slug='${LOAD_TENANT}')
  AND resolved_at IS NULL AND status IN ('resolved','closed');

-- assets + ratings (ratings need assigned+resolved tickets)
INSERT INTO assets (tenant_id, asset_tag, name, status, created_at, updated_at)
SELECT lt, 'AST-'||lpad(g::text,6,'0'),
  'Asset '||g||' '||(ARRAY['laptop','monitor','printer','switch','server rack'])[1+g%5],
  (ARRAY['procured','deployed','in_maintenance','retired'])[1+g%4],
  now() - random()*interval '100 days', now()
FROM generate_series(1,5000) g, (SELECT id AS lt FROM tenants WHERE slug='${LOAD_TENANT}') x
WHERE NOT EXISTS (SELECT 1 FROM assets WHERE tenant_id=lt);
WITH lt AS (SELECT id FROM tenants WHERE slug='${LOAD_TENANT}'),
     tk AS (SELECT id, tenant_id, assignee_id FROM tickets
            WHERE tenant_id=(SELECT id FROM tenants WHERE slug='${LOAD_TENANT}')
              AND resolved_at IS NOT NULL AND assignee_id IS NOT NULL
            LIMIT 5000)
INSERT INTO ticket_ratings (tenant_id, ticket_id, rater_id, score, comment, created_at, updated_at)
SELECT tk.tenant_id, tk.id, tk.assignee_id, 1 + abs(hashtext(tk.id::text)) % 5,
  'perf audit rating', now() - random()*interval '20 days', now()
FROM tk WHERE NOT EXISTS (SELECT 1 FROM ticket_ratings WHERE tenant_id=tk.tenant_id);

ANALYZE tickets; ANALYZE ticket_comments; ANALYZE changes; ANALYZE kb_articles;
ANALYZE problem_records; ANALYZE sla_timers; ANALYZE catalog_orders; ANALYZE assets;
ANALYZE ticket_ratings; ANALYZE \"groups\";" 2>&1 | grep -v "^$" || true

  pg "SELECT 'tickets:   '||count(*) FROM tickets t JOIN tenants x ON x.id=t.tenant_id WHERE x.slug='${LOAD_TENANT}'
      UNION ALL SELECT 'comments:  '||count(*) FROM ticket_comments c JOIN tenants x ON x.id=c.tenant_id WHERE x.slug='${LOAD_TENANT}'
      UNION ALL SELECT 'changes:   '||count(*) FROM changes c JOIN tenants x ON x.id=c.tenant_id WHERE x.slug='${LOAD_TENANT}'
      UNION ALL SELECT 'kb:        '||count(*) FROM kb_articles k JOIN tenants x ON x.id=k.tenant_id WHERE x.slug='${LOAD_TENANT}'
      UNION ALL SELECT 'problems:  '||count(*) FROM problem_records p JOIN tenants x ON x.id=p.tenant_id WHERE x.slug='${LOAD_TENANT}'
      UNION ALL SELECT 'timers:    '||count(*) FROM sla_timers s JOIN tenants x ON x.id=s.tenant_id WHERE x.slug='${LOAD_TENANT}'
      UNION ALL SELECT 'orders:    '||count(*) FROM catalog_orders o JOIN tenants x ON x.id=o.tenant_id WHERE x.slug='${LOAD_TENANT}'
      UNION ALL SELECT 'assets:    '||count(*) FROM assets a JOIN tenants x ON x.id=a.tenant_id WHERE x.slug='${LOAD_TENANT}'
      UNION ALL SELECT 'ratings:   '||count(*) FROM ticket_ratings r JOIN tenants x ON x.id=r.tenant_id WHERE x.slug='${LOAD_TENANT}';"
}

explain() {
  echo "perf-audit: EXPLAIN (ANALYZE, BUFFERS) battery — every query labeled with the hot path it stands for"
  pg "\\set ON_ERROR_STOP on
SELECT id AS tid FROM tenants WHERE slug='${LOAD_TENANT}' \\gset
\\echo ### Q1 tickets: my open queue  requester, keyset order  - repo tickets.go Search
EXPLAIN (ANALYZE, BUFFERS) SELECT t.id FROM tickets t
  JOIN ticket_types ty ON ty.id = t.ticket_type_id
  JOIN ticket_statuses st ON st.ticket_type_id = t.ticket_type_id AND st.name = t.status
  LEFT JOIN users r ON r.id = t.requester_id
  WHERE t.tenant_id = :'tid'::uuid AND t.requester_id =
    (SELECT requester_id FROM tickets WHERE tenant_id = :'tid'::uuid AND requester_id IS NOT NULL
      GROUP BY requester_id ORDER BY count(*) DESC LIMIT 1)
    AND t.status NOT IN ('resolved','closed')
  ORDER BY t.updated_at DESC, t.id DESC LIMIT 26;
\\echo ### Q2 tickets: assigned to me  assignee + non-final
EXPLAIN (ANALYZE, BUFFERS) SELECT t.id FROM tickets t
  WHERE t.tenant_id = :'tid'::uuid AND t.assignee_id =
    (SELECT assignee_id FROM tickets WHERE tenant_id = :'tid'::uuid AND assignee_id IS NOT NULL
      GROUP BY assignee_id ORDER BY count(*) DESC LIMIT 1)
    AND t.status NOT IN ('resolved','closed')
  ORDER BY t.updated_at DESC, t.id DESC LIMIT 26;
\\echo ### Q3 tickets: group queue  routed work
EXPLAIN (ANALYZE, BUFFERS) SELECT t.id FROM tickets t
  WHERE t.tenant_id = :'tid'::uuid AND t.group_id =
    (SELECT id FROM \"groups\" WHERE tenant_id = :'tid'::uuid ORDER BY name LIMIT 1)
  ORDER BY t.updated_at DESC, t.id DESC LIMIT 26;
\\echo ### Q4 tickets: text search  title+comment vectors, LIMIT 26
EXPLAIN (ANALYZE, BUFFERS) SELECT t.id FROM tickets t
  WHERE t.tenant_id = :'tid'::uuid
    AND (t.search_vector || t.comment_vector) @@ websearch_to_tsquery('simple', 'vpn')
  ORDER BY t.updated_at DESC, t.id DESC LIMIT 26;
\\echo ### Q5 tickets: status+priority board filter
EXPLAIN (ANALYZE, BUFFERS) SELECT t.id FROM tickets t
  WHERE t.tenant_id = :'tid'::uuid AND t.status = 'new' AND t.priority = 'high'
  ORDER BY t.created_at DESC LIMIT 26;
\\echo ### Q6 tickets: keyset page 2  cursor tuple compare
EXPLAIN (ANALYZE, BUFFERS) SELECT t.id FROM tickets t
  WHERE t.tenant_id = :'tid'::uuid
    AND (t.updated_at, t.id) < (now() - interval '12 days', gen_random_uuid())
  ORDER BY t.updated_at DESC, t.id DESC LIMIT 26;
\\echo ### Q7 tickets: overview counts  GROUP BY status
EXPLAIN (ANALYZE, BUFFERS) SELECT t.status, count(*) FROM tickets t
  WHERE t.tenant_id = :'tid'::uuid GROUP BY t.status;
\\echo ### Q8 comments: thread for one ticket  ListComments cap
EXPLAIN (ANALYZE, BUFFERS) SELECT c.id FROM ticket_comments c
  WHERE c.ticket_id = (SELECT ticket_id FROM ticket_comments
                        WHERE tenant_id = :'tid'::uuid GROUP BY ticket_id ORDER BY count(*) DESC LIMIT 1)
    AND c.visibility = 'public'
  ORDER BY c.created_at, c.id LIMIT 51;
\\echo ### Q9 kb: published text search  ranked
EXPLAIN (ANALYZE, BUFFERS) SELECT k.id FROM kb_articles k
  WHERE k.tenant_id = :'tid'::uuid AND k.state = 'published'
    AND k.search_vector @@ websearch_to_tsquery('simple', 'vpn')
  ORDER BY ts_rank(k.search_vector, websearch_to_tsquery('simple', 'vpn')) DESC, k.updated_at DESC
  LIMIT 10 OFFSET 0;
\\echo ### Q10 kb: space listing paged
EXPLAIN (ANALYZE, BUFFERS) SELECT k.id FROM kb_articles k
  WHERE k.tenant_id = :'tid'::uuid AND k.state = 'published'
    AND k.space_id = (SELECT id FROM kb_spaces WHERE tenant_id = :'tid'::uuid ORDER BY name LIMIT 1)
  ORDER BY k.updated_at DESC LIMIT 20 OFFSET 20;
\\echo ### Q11 changes: state-filtered list, deep page
EXPLAIN (ANALYZE, BUFFERS) SELECT c.id FROM changes c
  WHERE c.tenant_id = :'tid'::uuid AND c.state IN ('draft','approve','implement')
  ORDER BY c.created_at DESC LIMIT 50 OFFSET 100;
\\echo ### Q12 problems: trigram text search
EXPLAIN (ANALYZE, BUFFERS) SELECT p.id FROM problem_records p
  WHERE p.tenant_id = :'tid'::uuid AND p.title ILIKE '%vpn%'
  ORDER BY p.updated_at DESC LIMIT 25;
\\echo ### Q13 cmdb CI search ILIKE name description sys_id - text casts so trigrams apply
EXPLAIN (ANALYZE, BUFFERS) SELECT c.id FROM configuration_items c
  WHERE c.tenant_id = :'tid'::uuid
    AND (c.name::text ILIKE '%'||'srv'||'%' OR c.description ILIKE '%'||'srv'||'%' OR COALESCE(c.sys_id::text,'') ILIKE '%'||'srv'||'%')
  ORDER BY lower(c.name) LIMIT 25 OFFSET 50;
\\echo ### Q14 cmdb: CI list by type, paged
EXPLAIN (ANALYZE, BUFFERS) SELECT c.id FROM configuration_items c
  WHERE c.tenant_id = :'tid'::uuid
    AND c.ci_type_id = (SELECT id FROM ci_types WHERE tenant_id = :'tid'::uuid ORDER BY name LIMIT 1)
  ORDER BY c.name LIMIT 25 OFFSET 25;
\\echo ### Q15 assets: search ILIKE  tag/name/serial , paged
EXPLAIN (ANALYZE, BUFFERS) SELECT a.id FROM assets a
  WHERE a.tenant_id = :'tid'::uuid
    AND (a.name ILIKE '%'||'lap'||'%' OR a.asset_tag::text ILIKE '%'||'lap'||'%' OR a.serial_number ILIKE '%'||'lap'||'%')
  ORDER BY lower(a.name) LIMIT 25 OFFSET 25;
\\echo ### Q16 sla: worker due-timer tick  cross-tenant partial index
EXPLAIN (ANALYZE, BUFFERS) SELECT s.id FROM sla_timers s
  WHERE s.state = 'running' AND s.breached_at IS NULL AND s.due_at <= clock_timestamp();
\\echo ### Q17 sla: timers on one ticket  ticket detail panel
EXPLAIN (ANALYZE, BUFFERS) SELECT s.id FROM sla_timers s
  WHERE s.tenant_id = :'tid'::uuid
    AND s.ticket_id = (SELECT ticket_id FROM sla_timers WHERE tenant_id = :'tid'::uuid LIMIT 1);
\\echo ### Q18 catalog: order search by state, paged
EXPLAIN (ANALYZE, BUFFERS) SELECT o.id FROM catalog_orders o
  WHERE o.tenant_id = :'tid'::uuid AND o.state = 'fulfillment'
  ORDER BY o.created_at DESC LIMIT 25 OFFSET 0;
\\echo ### Q19 reports: scorecard ticket aggregate  heaviest subselect
EXPLAIN (ANALYZE, BUFFERS)
  SELECT assignee_id, count(*) FILTER (WHERE resolved_at IS NOT NULL) resolved,
         avg(EXTRACT(EPOCH FROM (first_response_at - created_at)) / 60.0)
           FILTER (WHERE first_response_at IS NOT NULL) avg_first_resp
  FROM tickets WHERE tenant_id = :'tid'::uuid AND assignee_id IS NOT NULL
  GROUP BY assignee_id;
\\echo ### Q20 audit: newest-first trail  loadtest has no audit rows - shape check only
EXPLAIN (ANALYZE, BUFFERS) SELECT a.id FROM audit_log a
  WHERE a.tenant_id = :'tid'::uuid ORDER BY a.occurred_at DESC LIMIT 50;"
}

case "${1:-all}" in
  seed)    seed ;;
  explain) explain ;;
  all)     seed; echo; explain ;;
  *) echo "usage: $0 [seed|explain|all]" >&2; exit 2 ;;
esac
