package repo

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/shaneburrell/quikticket/internal/db"
)

// RetentionPolicy is how long each sweep keeps a row, and how many rows one
// statement deletes. A zero duration disables that table. Batch sizes below
// 1 fall back to 1000 so a caller cannot ask for LIMIT 0.
type RetentionPolicy struct {
	Batch                  int
	Outbox                 time.Duration
	Notifications          time.Duration
	NotificationDeliveries time.Duration
	WebhookDeliveries      time.Duration
	Sessions               time.Duration
	MCPToolCalls           time.Duration
	RuleExecutions         time.Duration
	AutomationRuns         time.Duration
	KBViews                time.Duration
	EmailIngestions        time.Duration
}

// Retention runs batched deletes for tables the worker is allowed to age out.
type Retention struct{ Q db.Querier }

// NewRetention builds the retention store.
func NewRetention(q db.Querier) *Retention { return &Retention{Q: q} }

// Sweep deletes aged rows from every configured table. Each statement
// commits on its own so a large backlog does not hold one transaction open.
// A cancelled context after at least one batch returns the rows already
// removed; the next sweep continues.
func (r *Retention) Sweep(ctx context.Context, p RetentionPolicy) error {
	batch := p.Batch
	if batch < 1 {
		batch = 1000
	}
	steps := []struct {
		name string
		ttl  time.Duration
		sql  string
	}{
		{
			name: "outbox_events",
			ttl:  p.Outbox,
			sql: `DELETE FROM outbox_events WHERE id IN (
				SELECT id FROM outbox_events
				WHERE processed_at IS NOT NULL
				  AND processed_at < clock_timestamp() - $1::interval
				ORDER BY processed_at, id
				LIMIT $2)`,
		},
		{
			name: "notifications",
			ttl:  p.Notifications,
			sql: `DELETE FROM notifications WHERE id IN (
				SELECT id FROM notifications
				WHERE created_at < clock_timestamp() - $1::interval
				ORDER BY created_at, id
				LIMIT $2)`,
		},
		{
			name: "notification_deliveries",
			ttl:  p.NotificationDeliveries,
			sql: `DELETE FROM notification_deliveries WHERE id IN (
				SELECT id FROM notification_deliveries
				WHERE status <> 'pending'
				  AND created_at < clock_timestamp() - $1::interval
				ORDER BY created_at, id
				LIMIT $2)`,
		},
		{
			name: "webhook_deliveries",
			ttl:  p.WebhookDeliveries,
			sql: `DELETE FROM webhook_deliveries WHERE id IN (
				SELECT id FROM webhook_deliveries
				WHERE status <> 'pending'
				  AND created_at < clock_timestamp() - $1::interval
				ORDER BY created_at, id
				LIMIT $2)`,
		},
		{
			name: "sessions",
			ttl:  p.Sessions,
			sql: `DELETE FROM sessions WHERE id IN (
				SELECT id FROM sessions
				WHERE expires_at < clock_timestamp() - $1::interval
				   OR (revoked_at IS NOT NULL AND revoked_at < clock_timestamp() - $1::interval)
				ORDER BY expires_at, id
				LIMIT $2)`,
		},
		{
			name: "mcp_tool_calls",
			ttl:  p.MCPToolCalls,
			sql: `DELETE FROM mcp_tool_calls WHERE id IN (
				SELECT id FROM mcp_tool_calls
				WHERE created_at < clock_timestamp() - $1::interval
				ORDER BY created_at, id
				LIMIT $2)`,
		},
		{
			name: "rule_executions",
			ttl:  p.RuleExecutions,
			sql: `DELETE FROM rule_executions WHERE id IN (
				SELECT id FROM rule_executions
				WHERE created_at < clock_timestamp() - $1::interval
				ORDER BY created_at, id
				LIMIT $2)`,
		},
		{
			name: "automation_runs",
			ttl:  p.AutomationRuns,
			sql: `DELETE FROM automation_runs WHERE id IN (
				SELECT id FROM automation_runs
				WHERE fired_at < clock_timestamp() - $1::interval
				ORDER BY fired_at, id
				LIMIT $2)`,
		},
		{
			name: "kb_views",
			ttl:  p.KBViews,
			sql: `DELETE FROM kb_views WHERE id IN (
				SELECT id FROM kb_views
				WHERE created_at < clock_timestamp() - $1::interval
				ORDER BY created_at, id
				LIMIT $2)`,
		},
		{
			name: "email_ingestions",
			ttl:  p.EmailIngestions,
			sql: `DELETE FROM email_ingestions WHERE id IN (
				SELECT id FROM email_ingestions
				WHERE created_at < clock_timestamp() - $1::interval
				ORDER BY created_at, id
				LIMIT $2)`,
		},
	}
	var errs []error
	for _, step := range steps {
		if step.ttl <= 0 {
			continue
		}
		if _, err := r.deleteBatches(ctx, step.sql, step.ttl, batch); err != nil {
			errs = append(errs, fmt.Errorf("retention %s: %w", step.name, err))
		}
	}
	return errors.Join(errs...)
}

func (r *Retention) deleteBatches(ctx context.Context, query string, ttl time.Duration, batch int) (int64, error) {
	interval := fmt.Sprintf("%d milliseconds", ttl.Milliseconds())
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			if total > 0 {
				return total, nil
			}
			return total, err
		}
		tag, err := r.Q.Exec(ctx, query, interval, batch)
		if err != nil {
			if total > 0 && ctx.Err() != nil {
				return total, nil
			}
			return total, err
		}
		n := tag.RowsAffected()
		total += n
		if n == 0 || n < int64(batch) {
			return total, nil
		}
	}
}
