package repo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/shaneburrell/quikticket/internal/db"
)

// Catalog: request-catalog products, orders (with line items), and audit.
// Order approvals live in the generic approval engine under
// entity_type='catalog_order', so no approval SQL repeats here.

// ErrNotFound is returned by catalog lookups that miss (or miss the tenant).
var ErrCatalogNotFound = errors.New("catalog: not found")

type CatalogCategory struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Icon        string `json:"icon"`
	SortOrder   int    `json:"sort_order"`
}

type CatalogItem struct {
	ID           string          `json:"id"`
	CategoryID   string          `json:"category_id,omitempty"`
	CategoryName string          `json:"category_name,omitempty"`
	Name         string          `json:"name"`
	Description  string          `json:"description"`
	Icon         string          `json:"icon"`
	FormSchema   json.RawMessage `json:"form_schema"`
	PriceCents   int64           `json:"price_cents"`
	CostCenter   string          `json:"cost_center"`
	Entitlements json.RawMessage `json:"entitlements"`
	Fulfillment  json.RawMessage `json:"fulfillment"`
	Generates    string          `json:"generates"`
	GenConfig    json.RawMessage `json:"generate_config"`
	ApprovalReq  bool            `json:"approval_required"`
	IsActive     bool            `json:"is_active"`
	CreatedAt    time.Time       `json:"created_at"`
	UpdatedAt    time.Time       `json:"updated_at"`
}

type CatalogOrderItem struct {
	ID       string          `json:"id"`
	ItemID   string          `json:"item_id,omitempty"`
	ItemName string          `json:"item_name"`
	Quantity int             `json:"quantity"`
	FormData json.RawMessage `json:"form_data"`
	Tasks    json.RawMessage `json:"tasks"`
	State    string          `json:"state"`
}

type CatalogOrder struct {
	ID               string             `json:"id"`
	Number           string             `json:"number"`
	RequesterID      string             `json:"requester_id"`
	RequesterName    string             `json:"requester_name,omitempty"`
	State            string             `json:"state"`
	Reason           string             `json:"reason"`
	CostCents        int64              `json:"cost_cents"`
	RequestTicketID  string             `json:"request_ticket_id,omitempty"`
	RequestTicketNum string             `json:"request_ticket_number,omitempty"`
	ApprovedAt       *time.Time         `json:"approved_at,omitempty"`
	FulfilledAt      *time.Time         `json:"fulfilled_at,omitempty"`
	CreatedAt        time.Time          `json:"created_at"`
	Items            []CatalogOrderItem `json:"items"`
}

type CatalogAuditRow struct {
	ID        string          `json:"id"`
	Action    string          `json:"action"`
	Actor     string          `json:"actor,omitempty"`
	Detail    json.RawMessage `json:"detail"`
	CreatedAt time.Time       `json:"created_at"`
}

type CatalogRoutes struct{ Q db.Querier }

func NewCatalog(q db.Querier) *CatalogRoutes { return &CatalogRoutes{Q: q} }

// --- categories ---------------------------------------------------------------

func (r *CatalogRoutes) UpsertCategory(ctx context.Context, tenantID, name, desc, icon string, sort int) (string, error) {
	var id string
	err := r.Q.QueryRow(ctx, `
		INSERT INTO catalog_categories (tenant_id, name, description, icon, sort_order)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (tenant_id, name) DO UPDATE
		SET description = EXCLUDED.description, icon = EXCLUDED.icon, sort_order = EXCLUDED.sort_order
		RETURNING id::text`, tenantID, name, desc, icon, sort).Scan(&id)
	return id, err
}

func (r *CatalogRoutes) DeleteCategory(ctx context.Context, tenantID, id string) error {
	res, err := r.Q.Exec(ctx, `DELETE FROM catalog_categories WHERE tenant_id = $1 AND id = $2`, tenantID, id)
	if err != nil {
		return err
	}
	if res.RowsAffected() == 0 {
		return ErrCatalogNotFound
	}
	return nil
}

// --- items ---------------------------------------------------------------------

const itemCols = `i.id::text, COALESCE(i.category_id::text, ''), COALESCE(c.name, ''), i.name, i.description, i.icon,
	i.form_schema, i.price_cents, i.cost_center, i.entitlements, i.fulfillment,
	i.generates, i.generate_config, i.approval_required, i.is_active, i.created_at, i.updated_at`

func scanItem(row interface{ Scan(...any) error }) (CatalogItem, error) {
	var it CatalogItem
	var cid, cname *string
	err := row.Scan(&it.ID, &cid, &cname, &it.Name, &it.Description, &it.Icon,
		&it.FormSchema, &it.PriceCents, &it.CostCenter, &it.Entitlements, &it.Fulfillment,
		&it.Generates, &it.GenConfig, &it.ApprovalReq, &it.IsActive, &it.CreatedAt, &it.UpdatedAt)
	if cid != nil {
		it.CategoryID = *cid
	}
	if cname != nil {
		it.CategoryName = *cname
	}
	return it, err
}

func (r *CatalogRoutes) ListItems(ctx context.Context, tenantID string, activeOnly bool) ([]CatalogItem, error) {
	rows, err := r.Q.Query(ctx, `SELECT `+itemCols+`
		FROM catalog_items i LEFT JOIN catalog_categories c ON c.id = i.category_id
		WHERE i.tenant_id = $1 AND ($2 OR i.is_active)
		ORDER BY c.sort_order NULLS LAST, i.name LIMIT 200`, tenantID, !activeOnly)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CatalogItem
	for rows.Next() {
		it, err := scanItem(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

func (r *CatalogRoutes) GetItem(ctx context.Context, tenantID, ref string) (CatalogItem, error) {
	row := r.Q.QueryRow(ctx, `SELECT `+itemCols+`
		FROM catalog_items i LEFT JOIN catalog_categories c ON c.id = i.category_id
		WHERE i.tenant_id = $1 AND (i.id::text = $2 OR i.name = $2)`, tenantID, ref)
	it, err := scanItem(row)
	if db.IsNotFound(err) {
		return it, ErrCatalogNotFound
	}
	return it, err
}

func (r *CatalogRoutes) UpsertItem(ctx context.Context, tenantID string, in CatalogItem, categoryID string) (string, error) {
	var cat any
	if categoryID != "" {
		cat = categoryID
	}
	var id string
	err := r.Q.QueryRow(ctx, `
		INSERT INTO catalog_items (tenant_id, category_id, name, description, icon, form_schema,
		    price_cents, cost_center, entitlements, fulfillment, generates, generate_config,
		    approval_required, is_active)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
		ON CONFLICT (tenant_id, name) DO UPDATE SET
		    category_id = EXCLUDED.category_id, description = EXCLUDED.description,
		    icon = EXCLUDED.icon, form_schema = EXCLUDED.form_schema,
		    price_cents = EXCLUDED.price_cents, cost_center = EXCLUDED.cost_center,
		    entitlements = EXCLUDED.entitlements, fulfillment = EXCLUDED.fulfillment,
		    generates = EXCLUDED.generates, generate_config = EXCLUDED.generate_config,
		    approval_required = EXCLUDED.approval_required, is_active = EXCLUDED.is_active,
		    updated_at = clock_timestamp()
		RETURNING id::text`,
		tenantID, cat, in.Name, in.Description, in.Icon, defaultJSON(in.FormSchema, "{}"),
		in.PriceCents, in.CostCenter, defaultJSON(in.Entitlements, "[]"),
		defaultJSON(in.Fulfillment, "[]"), in.Generates, defaultJSON(in.GenConfig, "{}"),
		in.ApprovalReq, in.IsActive).Scan(&id)
	return id, err
}

func (r *CatalogRoutes) DeleteItem(ctx context.Context, tenantID, id string) error {
	res, err := r.Q.Exec(ctx, `DELETE FROM catalog_items WHERE tenant_id = $1 AND id = $2`, tenantID, id)
	if err != nil {
		return err
	}
	if res.RowsAffected() == 0 {
		return ErrCatalogNotFound
	}
	return nil
}

// --- orders ---------------------------------------------------------------------

func (r *CatalogRoutes) NextOrderNumber(ctx context.Context, tenantID string) (string, error) {
	var n int64
	err := r.Q.QueryRow(ctx, `
		INSERT INTO catalog_counters (tenant_id, last_number) VALUES ($1, 1001)
		ON CONFLICT (tenant_id) DO UPDATE SET last_number = catalog_counters.last_number + 1
		RETURNING last_number::bigint`, tenantID).Scan(&n)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("ORD-%d", n), nil
}

type OrderInput struct {
	Number       string
	RequesterID  string
	Reason       string
	CostCents    int64
	NeedApproval bool
	Items        []OrderItemInput
}

type OrderItemInput struct {
	ItemID   string // empty when the item was deleted after browse
	Name     string
	Quantity int
	FormData json.RawMessage
	Tasks    json.RawMessage // pre-stamped [{desc, done}]
}

func (r *CatalogRoutes) CreateOrder(ctx context.Context, tenantID string, in OrderInput) (string, error) {
	state := "fulfillment"
	if in.NeedApproval {
		state = "pending_approval"
	}
	var id string
	err := r.Q.QueryRow(ctx, `
		INSERT INTO catalog_orders (tenant_id, number, requester_id, state, reason, cost_cents)
		VALUES ($1, $2, $3, $4, $5, $6) RETURNING id::text`,
		tenantID, in.Number, in.RequesterID, state, in.Reason, in.CostCents).Scan(&id)
	if err != nil {
		return "", err
	}
	for _, li := range in.Items {
		var itemID any
		if li.ItemID != "" {
			itemID = li.ItemID
		}
		if _, err := r.Q.Exec(ctx, `
			INSERT INTO catalog_order_items (tenant_id, order_id, item_id, item_name, quantity, form_data, tasks)
			VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			tenantID, id, itemID, li.Name, li.Quantity, defaultJSON(li.FormData, "{}"),
			defaultJSON(li.Tasks, "[]")); err != nil {
			return "", err
		}
	}
	return id, nil
}

const orderCols = `o.id::text, o.number, o.requester_id::text, COALESCE(u.display_name, ''), o.state, o.reason,
	o.cost_cents, COALESCE(o.request_ticket_id::text, ''), COALESCE(t.number, ''),
	o.approved_at, o.fulfilled_at, o.created_at`

func scanOrder(row interface{ Scan(...any) error }) (CatalogOrder, error) {
	var o CatalogOrder
	var tkt, tnum *string
	err := row.Scan(&o.ID, &o.Number, &o.RequesterID, &o.RequesterName, &o.State, &o.Reason,
		&o.CostCents, &tkt, &tnum, &o.ApprovedAt, &o.FulfilledAt, &o.CreatedAt)
	if tkt != nil {
		o.RequestTicketID = *tkt
	}
	if tnum != nil {
		o.RequestTicketNum = *tnum
	}
	return o, err
}

// LockOrder pins the order row (inside a transaction) so concurrent
// decisions and cancellations serialize from the state guard onward.
// Without it a racing loser acted on the pre-decision state: measured, an
// approve||reject race fulfilled an order twice (six task tickets for three
// tasks) and a rejected order kept a live request ticket.
func (r *CatalogRoutes) LockOrder(ctx context.Context, tenantID, ref string) error {
	_, err := r.Q.Exec(ctx, `SELECT 1 FROM catalog_orders
		WHERE tenant_id = $1 AND (id::text = $2 OR number = $2) FOR UPDATE`, tenantID, ref)
	return err
}

func (r *CatalogRoutes) GetOrder(ctx context.Context, tenantID, ref string) (CatalogOrder, error) {
	row := r.Q.QueryRow(ctx, `SELECT `+orderCols+`
		FROM catalog_orders o
		JOIN users u ON u.id = o.requester_id
		LEFT JOIN tickets t ON t.id = o.request_ticket_id
		WHERE o.tenant_id = $1 AND (o.id::text = $2 OR o.number = $2)`, tenantID, ref)
	o, err := scanOrder(row)
	if db.IsNotFound(err) {
		return o, ErrCatalogNotFound
	}
	if err != nil {
		return o, err
	}
	o.Items, err = r.OrderItems(ctx, tenantID, o.ID)
	return o, err
}

func (r *CatalogRoutes) OrderItems(ctx context.Context, tenantID, orderID string) ([]CatalogOrderItem, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT id::text, COALESCE(item_id::text, ''), item_name, quantity, form_data, tasks, state
		FROM catalog_order_items WHERE tenant_id = $1 AND order_id = $2 ORDER BY created_at`,
		tenantID, orderID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CatalogOrderItem
	for rows.Next() {
		var li CatalogOrderItem
		var itemID *string
		if err := rows.Scan(&li.ID, &itemID, &li.ItemName, &li.Quantity, &li.FormData, &li.Tasks, &li.State); err != nil {
			return nil, err
		}
		if itemID != nil {
			li.ItemID = *itemID
		}
		out = append(out, li)
	}
	return out, rows.Err()
}

type OrderFilter struct {
	State     string
	Requester string // "me" resolved to an id by the service
	Limit     int
	Offset    int
}

func (r *CatalogRoutes) SearchOrders(ctx context.Context, tenantID string, f OrderFilter) ([]CatalogOrder, int, error) {
	var total int
	if err := r.Q.QueryRow(ctx, `
		SELECT count(*) FROM catalog_orders o
		WHERE o.tenant_id = $1 AND ($2 = '' OR o.state = $2)
		  AND ($3 = '' OR o.requester_id::text = $3)`,
		tenantID, f.State, f.Requester).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := r.Q.Query(ctx, `SELECT `+orderCols+`
		FROM catalog_orders o
		JOIN users u ON u.id = o.requester_id
		LEFT JOIN tickets t ON t.id = o.request_ticket_id
		WHERE o.tenant_id = $1 AND ($2 = '' OR o.state = $2)
		  AND ($3 = '' OR o.requester_id::text = $3)
		ORDER BY o.created_at DESC LIMIT $4 OFFSET $5`,
		tenantID, f.State, f.Requester, f.Limit, f.Offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []CatalogOrder
	for rows.Next() {
		o, err := scanOrder(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, o)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	for i := range out {
		items, ierr := r.OrderItems(ctx, tenantID, out[i].ID)
		if ierr != nil {
			return nil, 0, ierr
		}
		out[i].Items = items
	}
	return out, total, nil
}

func (r *CatalogRoutes) UpdateOrder(ctx context.Context, tenantID, id string, sets map[string]any) (CatalogOrder, error) {
	args := []any{tenantID, id}
	sql := `WITH upd AS (
		UPDATE catalog_orders SET updated_at = clock_timestamp()`
	i := 2
	for k, v := range sets {
		i++
		sql += fmt.Sprintf(", %s = $%d", k, i)
		args = append(args, v)
	}
	// UPDATE ... RETURNING cannot see the join aliases of orderCols, so the
	// mutation runs in a CTE and the joined view (requester name, parent
	// ticket number) is selected from it.
	sql += ` WHERE tenant_id = $1 AND id::text = $2
		RETURNING *)
		SELECT ` + orderCols + ` FROM upd o
		JOIN users u ON u.id = o.requester_id
		LEFT JOIN tickets t ON t.id = o.request_ticket_id`
	row := r.Q.QueryRow(ctx, sql, args...)
	o, err := scanOrder(row)
	if db.IsNotFound(err) {
		return o, ErrCatalogNotFound
	}
	if err != nil {
		return o, err
	}
	o.Items, err = r.OrderItems(ctx, tenantID, o.ID)
	return o, err
}

func (r *CatalogRoutes) SetOrderTicket(ctx context.Context, tenantID, orderID, ticketID string) error {
	_, err := r.Q.Exec(ctx, `UPDATE catalog_orders SET request_ticket_id = $3, updated_at = clock_timestamp()
		WHERE tenant_id = $1 AND id::text = $2`, tenantID, orderID, ticketID)
	return err
}

// StampItemTasks writes back the task list (with ticket ids as fulfillment
// creates child tickets) and flips the line state when all tasks are done.
func (r *CatalogRoutes) StampItemTasks(ctx context.Context, tenantID, itemRowID string, tasks json.RawMessage, state string) error {
	_, err := r.Q.Exec(ctx, `UPDATE catalog_order_items SET tasks = $3, state = $4
		WHERE tenant_id = $1 AND id::text = $2`, tenantID, itemRowID, defaultJSON(tasks, "[]"), state)
	return err
}

func (r *CatalogRoutes) AuditOrder(ctx context.Context, tenantID, orderID, actorID, action string, detail json.RawMessage) error {
	var actor any
	if actorID != "" {
		actor = actorID
	}
	_, err := r.Q.Exec(ctx, `
		INSERT INTO catalog_audit (tenant_id, order_id, actor_id, action, detail)
		VALUES ($1, $2, $3, $4, $5)`, tenantID, orderID, actor, action, defaultJSON(detail, "{}"))
	return err
}

func (r *CatalogRoutes) OrderAudit(ctx context.Context, tenantID, orderID string) ([]CatalogAuditRow, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT a.id::text, a.action, COALESCE(u.display_name, ''), a.detail, a.created_at
		FROM catalog_audit a LEFT JOIN users u ON u.id = a.actor_id
		WHERE a.tenant_id = $1 AND a.order_id::text = $2 ORDER BY a.created_at LIMIT 200`, tenantID, orderID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CatalogAuditRow
	for rows.Next() {
		var a CatalogAuditRow
		if err := rows.Scan(&a.ID, &a.Action, &a.Actor, &a.Detail, &a.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ManagerUsers lists user ids holding the manager role (approval recipients
// for order events).
func (r *CatalogRoutes) ManagerUsers(ctx context.Context, tenantID string) ([]string, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT m.user_id::text FROM memberships m WHERE m.tenant_id = $1 AND m.role = 'manager'`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// UserGroupNames lists the names of the groups userID belongs to (entitlement checks).
func (r *CatalogRoutes) UserGroupNames(ctx context.Context, tenantID, userID string) ([]string, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT g.name FROM groups g JOIN group_members gm ON gm.group_id = g.id
		WHERE gm.tenant_id = $1 AND gm.user_id::text = $2`, tenantID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// AppendOrderOutbox writes a catalog order event to the outbox in the caller's tx.
func (r *CatalogRoutes) AppendOrderOutbox(ctx context.Context, tenantID, orderID, event string, payload json.RawMessage) error {
	_, err := r.Q.Exec(ctx, `
		INSERT INTO outbox_events (tenant_id, aggregate_type, aggregate_id, event_type, payload, headers)
		VALUES ($1, 'catalog', $2, $3, $4, '{}'::jsonb)`, tenantID, orderID, event, []byte(payload))
	return err
}

func defaultJSON(raw json.RawMessage, fallback string) json.RawMessage {
	if len(raw) == 0 || string(raw) == "null" {
		return json.RawMessage(fallback)
	}
	return raw
}

// ListCategories returns the taxonomy in menu order.
func (r *CatalogRoutes) ListCategories(ctx context.Context, tenantID string) ([]CatalogCategory, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT id::text, name, description, icon, sort_order
		FROM catalog_categories WHERE tenant_id = $1 ORDER BY sort_order, name LIMIT 200`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CatalogCategory
	for rows.Next() {
		var c CatalogCategory
		if err := rows.Scan(&c.ID, &c.Name, &c.Description, &c.Icon, &c.SortOrder); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// GetCategoryByName resolves a category reference from item input.
func (r *CatalogRoutes) GetCategoryByName(ctx context.Context, tenantID, name string) (string, error) {
	var id string
	err := r.Q.QueryRow(ctx, `SELECT id::text FROM catalog_categories WHERE tenant_id = $1 AND name = $2`,
		tenantID, name).Scan(&id)
	if db.IsNotFound(err) {
		return "", ErrCatalogNotFound
	}
	return id, err
}
