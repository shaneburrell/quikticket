package repo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/shaneburrell/quikticket/internal/db"
)

// Typed misses for the cmdb domain.
var (
	ErrCINotFound       = errors.New("cmdb: configuration item not found")
	ErrCITypeNotFound   = errors.New("cmdb: ci type not found")
	ErrRelNotFound      = errors.New("cmdb: relationship not found")
	ErrSvcNotFound      = errors.New("cmdb: business service not found")
	ErrAssetNotFound    = errors.New("cmdb: asset not found")
	ErrContractNotFound = errors.New("cmdb: contract not found")
	ErrLicenseNotFound  = errors.New("cmdb: license not found")
	ErrWindowNotFound   = errors.New("cmdb: maintenance window not found")
	ErrCIExists         = errors.New("cmdb: name or sys_id already in use")
	// ErrCICycle is a hard-relationship loop a merge would commit. The
	// service maps it to its own cycle sentinel and rolls the tx back,
	// so the source CI is not deleted.
	ErrCICycle = errors.New("cmdb: relationship would create a cycle")
)

// CMDBRoutes is the SQL half of the cmdb domain.
type CMDBRoutes struct {
	Q db.Querier
}

// NewCMDB wraps a pool or tx.
func NewCMDB(q db.Querier) *CMDBRoutes { return &CMDBRoutes{Q: q} }

// --- ci types ------------------------------------------------------------------

type CIType struct {
	ID          string          `json:"id"`
	Name        string          `json:"name"`
	Class       string          `json:"class"`
	Description string          `json:"description,omitempty"`
	Attributes  json.RawMessage `json:"attributes"`
	IsActive    bool            `json:"is_active"`
}

func (r *CMDBRoutes) ListCITypes(ctx context.Context, tenantID string) ([]CIType, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT id, name, class, description, attributes, is_active
		FROM ci_types WHERE tenant_id = $1 ORDER BY class, lower(name) LIMIT 200`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CIType
	for rows.Next() {
		var t CIType
		if err := rows.Scan(&t.ID, &t.Name, &t.Class, &t.Description, &t.Attributes, &t.IsActive); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (r *CMDBRoutes) GetCITypeByName(ctx context.Context, tenantID, name string) (CIType, error) {
	var t CIType
	err := r.Q.QueryRow(ctx, `
		SELECT id, name, class, description, attributes, is_active
		FROM ci_types WHERE tenant_id = $1 AND name = $2`, tenantID, name).
		Scan(&t.ID, &t.Name, &t.Class, &t.Description, &t.Attributes, &t.IsActive)
	if db.IsNotFound(err) {
		return t, ErrCITypeNotFound
	}
	return t, err
}

func (r *CMDBRoutes) UpsertCIType(ctx context.Context, tenantID string, t CIType) (string, error) {
	if len(t.Attributes) == 0 {
		t.Attributes = json.RawMessage(`{}`)
	}
	var id string
	err := r.Q.QueryRow(ctx, `
		INSERT INTO ci_types (tenant_id, name, class, description, attributes, is_active)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (tenant_id, name) DO UPDATE SET
			class = EXCLUDED.class, description = EXCLUDED.description,
			attributes = EXCLUDED.attributes, is_active = EXCLUDED.is_active
		RETURNING id`,
		tenantID, t.Name, t.Class, t.Description, t.Attributes, t.IsActive).Scan(&id)
	return id, err
}

func (r *CMDBRoutes) DeleteCIType(ctx context.Context, tenantID, id string) error {
	tag, err := r.Q.Exec(ctx, `DELETE FROM ci_types WHERE tenant_id = $1 AND id = $2::uuid`, tenantID, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrCITypeNotFound
	}
	return nil
}

// --- configuration items ----------------------------------------------------------

// CI is a configuration item with its joined display columns.
type CI struct {
	ID           string          `json:"id"`
	CITypeID     string          `json:"ci_type_id"`
	TypeName     string          `json:"ci_type"`
	Class        string          `json:"class"`
	SysID        string          `json:"sys_id,omitempty"`
	Name         string          `json:"name"`
	Description  string          `json:"description,omitempty"`
	Status       string          `json:"status"`
	UseStatus    string          `json:"use_status"`
	Criticality  string          `json:"criticality"`
	Attributes   json.RawMessage `json:"attributes"`
	Location     string          `json:"location,omitempty"`
	OwnerID      *string         `json:"owner_id,omitempty"`
	OwnerName    string          `json:"owner_name,omitempty"`
	SupportGroup string          `json:"support_group,omitempty"`
	Source       string          `json:"source"`
	LastSeenAt   *time.Time      `json:"last_seen_at,omitempty"`
	CreatedAt    time.Time       `json:"created_at"`
	UpdatedAt    time.Time       `json:"updated_at"`
}

const ciCols = `c.id, c.ci_type_id, t.name, t.class, COALESCE(c.sys_id, ''), c.name,
	c.description, c.status, c.use_status, c.criticality, c.attributes, c.location,
	c.owner_id, COALESCE(u.display_name, ''), COALESCE(c.support_group, ''),
	c.source, c.last_seen_at, c.created_at, c.updated_at`

const ciFrom = ` FROM configuration_items c
	JOIN ci_types t ON t.id = c.ci_type_id
	LEFT JOIN users u ON u.id = c.owner_id`

func scanCI(scan func(dest ...any) error) (CI, error) {
	var c CI
	err := scan(&c.ID, &c.CITypeID, &c.TypeName, &c.Class, &c.SysID, &c.Name,
		&c.Description, &c.Status, &c.UseStatus, &c.Criticality, &c.Attributes,
		&c.Location, &c.OwnerID, &c.OwnerName, &c.SupportGroup,
		&c.Source, &c.LastSeenAt, &c.CreatedAt, &c.UpdatedAt)
	return c, err
}

// GetCI looks a CI up by id, name, or sys_id — the three ways humans and agents
// refer to boxes.
// LockCI pins one CI row (inside a transaction). Take the two locks of a
// merge in ascending id order so opposite-direction merges serialize
// instead of deadlocking.
func (r *CMDBRoutes) LockCI(ctx context.Context, tenantID, id string) error {
	_, err := r.Q.Exec(ctx, `SELECT 1 FROM configuration_items
		WHERE tenant_id = $1 AND id = $2::uuid FOR UPDATE`, tenantID, id)
	return err
}

func (r *CMDBRoutes) GetCI(ctx context.Context, tenantID, ref string) (CI, error) {
	row := r.Q.QueryRow(ctx, `SELECT `+ciCols+ciFrom+`
		WHERE c.tenant_id = $1 AND (c.id::text = $2 OR c.name = $2::citext OR c.sys_id = $2::citext)`,
		tenantID, ref)
	c, err := scanCI(row.Scan)
	if db.IsNotFound(err) {
		return c, ErrCINotFound
	}
	return c, err
}

// CISearchC filter set for search + listing.
type CISearch struct {
	Q           string
	Class       string
	Type        string
	Status      string
	Criticality string
	OwnerID     string
	Source      string
	Limit       int
	Offset      int
}

func (r *CMDBRoutes) SearchCIs(ctx context.Context, tenantID string, f CISearch) ([]CI, int, error) {
	where := []string{"c.tenant_id = $1"}
	args := []any{tenantID}
	n := 1
	add := func(expr string, arg any) {
		n++
		args = append(args, arg)
		where = append(where, cmdbReplaceN(expr, n))
	}
	if f.Q != "" {
		// ::text casts are semantically free here (ILIKE is case-insensitive
		// either way) but load-bearing for the planner: gin_trgm_ops has no
		// operator family for citext, so uncast ILIKE on these columns falls
		// back to a full sequential scan — proven by scripts/perf_audit.sh
		// Q13 (121 ms at 16.5k CIs, O(N) growth). Index expressions in
		// migration 0020 must match these shapes exactly.
		add(`(c.name::text ILIKE '%'||$N||'%' OR c.description ILIKE '%'||$N||'%' OR COALESCE(c.sys_id::text,'') ILIKE '%'||$N||'%')`, f.Q)
	}
	if f.Class != "" {
		add("t.class = $N", f.Class)
	}
	if f.Type != "" {
		add("t.name = $N::citext", f.Type)
	}
	if f.Status != "" {
		add("c.status = $N", f.Status)
	}
	if f.Criticality != "" {
		add("c.criticality = $N", f.Criticality)
	}
	if f.OwnerID != "" {
		add("c.owner_id = $N::uuid", f.OwnerID)
	}
	if f.Source != "" {
		add("c.source = $N", f.Source)
	}
	cond := ""
	for _, w := range where {
		if cond != "" {
			cond += " AND "
		}
		cond += w
	}
	limit, offset := clampPage(f.Limit, f.Offset, 50, 200)
	var total int
	if err := r.Q.QueryRow(ctx, `SELECT count(*) `+ciFrom+` WHERE `+cond, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	args = append(args, limit, offset)
	rows, err := r.Q.Query(ctx, `SELECT `+ciCols+ciFrom+` WHERE `+cond+
		` ORDER BY lower(c.name) LIMIT $`+cmdbItoa(n+1)+` OFFSET $`+cmdbItoa(n+2), args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []CI
	for rows.Next() {
		c, err := scanCI(rows.Scan)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, c)
	}
	return out, total, rows.Err()
}

func (r *CMDBRoutes) CreateCI(ctx context.Context, tenantID string, c CI, typeID string) (string, error) {
	if len(c.Attributes) == 0 {
		c.Attributes = json.RawMessage(`{}`)
	}
	var id string
	err := r.Q.QueryRow(ctx, `
		INSERT INTO configuration_items (tenant_id, ci_type_id, sys_id, name, description,
			status, use_status, criticality, attributes, location, owner_id, support_group, source)
		VALUES ($1,$2,NULLIF($3,''),$4,$5,$6,$7,$8,$9,$10,$11,NULLIF($12,''),$13)
		RETURNING id`,
		tenantID, typeID, c.SysID, c.Name, c.Description, c.Status, c.UseStatus,
		c.Criticality, c.Attributes, c.Location, c.OwnerID, c.SupportGroup, cmdbOrDefault(c.Source, "manual")).Scan(&id)
	if db.IsUnique(err) {
		return "", ErrCIExists
	}
	return id, err
}

// UpdateCI applies non-nil fields; caller builds the patch from its input type.
func (r *CMDBRoutes) UpdateCI(ctx context.Context, tenantID, id string, sets map[string]any) (CI, error) {
	if len(sets) == 0 {
		return r.GetCI(ctx, tenantID, id)
	}
	args := []any{tenantID, id}
	n := 2
	var frags []string
	for col, val := range sets {
		n++
		frags = append(frags, col+" = $"+cmdbItoa(n))
		args = append(args, val)
	}
	q := `UPDATE configuration_items SET ` + cmdbJoin(frags, ", ") + `
		WHERE tenant_id = $1 AND id = $2::uuid`
	_, err := r.Q.Exec(ctx, q, args...)
	if err != nil {
		if db.IsUnique(err) {
			return CI{}, ErrCIExists
		}
		return CI{}, err
	}
	return r.GetCI(ctx, tenantID, id)
}

func (r *CMDBRoutes) DeleteCI(ctx context.Context, tenantID, id string) error {
	tag, err := r.Q.Exec(ctx, `DELETE FROM configuration_items WHERE tenant_id = $1 AND id = $2::uuid`, tenantID, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrCINotFound
	}
	return nil
}

// UpsertCIDiscovery reconciles one agent-reported CI by sys_id. The bool
// reports insert-vs-update (the xmax trick) so the batch endpoint can count.
//
// Empty typeID, name, status, and criticality mean the payload omitted them.
// Inserts still fill the column defaults (fallback type, operational, unknown);
// updates keep the stored lifecycle values. Source is stamped discovery either
// way — that bookkeeping must not be what overwrites status or criticality.
// fallbackTypeID is used only when inserting a row that named no type.
func (r *CMDBRoutes) UpsertCIDiscovery(ctx context.Context, tenantID string, c CI, typeID, fallbackTypeID string) (string, bool, error) {
	if len(c.Attributes) == 0 {
		c.Attributes = json.RawMessage(`{}`)
	}
	var id string
	var inserted bool
	err := r.Q.QueryRow(ctx, `
		INSERT INTO configuration_items (tenant_id, ci_type_id, sys_id, name, description,
			status, use_status, criticality, attributes, location, support_group, source, last_seen_at)
		VALUES ($1,
			COALESCE($2::uuid,
				(SELECT ci_type_id FROM configuration_items WHERE tenant_id = $1 AND sys_id = $3::citext),
				$12::uuid),
			$3::citext,
			COALESCE(NULLIF($4::text, '')::citext,
				(SELECT name FROM configuration_items WHERE tenant_id = $1 AND sys_id = $3::citext)),
			$5,
			CASE WHEN $6::text = '' THEN 'operational' ELSE $6::text END,
			$7,
			CASE WHEN $8::text = '' THEN 'unknown' ELSE $8::text END,
			$9, $10, $11, 'discovery', clock_timestamp())
		ON CONFLICT (tenant_id, sys_id) DO UPDATE SET
			ci_type_id = CASE WHEN $2::uuid IS NULL THEN configuration_items.ci_type_id ELSE $2::uuid END,
			name = CASE WHEN $4::text = '' THEN configuration_items.name ELSE $4::citext END,
			description = CASE WHEN EXCLUDED.description = '' THEN configuration_items.description ELSE EXCLUDED.description END,
			status = CASE WHEN $6::text = '' THEN configuration_items.status ELSE $6::text END,
			criticality = CASE WHEN $8::text = '' THEN configuration_items.criticality ELSE $8::text END,
			attributes = configuration_items.attributes || EXCLUDED.attributes,
			location = CASE WHEN EXCLUDED.location = '' THEN configuration_items.location ELSE EXCLUDED.location END,
			support_group = COALESCE(EXCLUDED.support_group, configuration_items.support_group),
			source = 'discovery',
			last_seen_at = clock_timestamp()
		RETURNING id, (xmax = 0) AS inserted`,
		tenantID, cmdbUUIDArg(typeID), c.SysID, c.Name, c.Description, c.Status, c.UseStatus,
		c.Criticality, c.Attributes, c.Location, cmdbAnyIfSet(c.SupportGroup), cmdbUUIDArg(fallbackTypeID)).Scan(&id, &inserted)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23502" {
			field := pgErr.ColumnName
			switch field {
			case "ci_type_id":
				field = "type"
			case "":
				field = "name or type"
			}
			return "", false, fmt.Errorf("cmdb: %s is required to create a discovered CI", field)
		}
		if db.IsUnique(err) {
			// name collision with a *different* sys_id: report, never overwrite blindly.
			return "", false, ErrCIExists
		}
		return "", false, err
	}
	return id, inserted, nil
}

// StaleDiscovered lists CIs discovery has not re-reported within the window —
// the reconciliation report's "probably gone" section.
func (r *CMDBRoutes) StaleDiscovered(ctx context.Context, tenantID string, olderThan time.Duration) ([]CI, error) {
	rows, err := r.Q.Query(ctx, `SELECT `+ciCols+ciFrom+`
		WHERE c.tenant_id = $1 AND c.source = 'discovery'
		  AND (c.last_seen_at IS NULL OR c.last_seen_at < clock_timestamp() - $2::interval)
		ORDER BY c.last_seen_at NULLS FIRST`, tenantID, olderThan.String())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CI
	for rows.Next() {
		c, err := scanCI(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// MergeCI folds the source into the target: relationships, links, services,
// assets, change scope, and maintenance windows re-point at the survivor.
// The service wraps this in a transaction. A cycle error is returned before
// the source is deleted so the rollback keeps both CIs.
func (r *CMDBRoutes) MergeCI(ctx context.Context, tenantID, sourceID, targetID string) error {
	// Drop edges whose remapped ends are equal. Filtering the pre-image
	// (`source_id = target AND target_id = target`) keeps dup→survivor,
	// which rewrites to survivor→survivor and fails CHECK (source_id <> target_id).
	rows, err := r.Q.Query(ctx, `
		INSERT INTO ci_relationships (tenant_id, source_id, target_id, relation, notes)
		SELECT tenant_id, src, tgt, relation, 'merged'
		FROM (
			SELECT tenant_id, relation,
			       CASE WHEN source_id = $2::uuid THEN $3::uuid ELSE source_id END AS src,
			       CASE WHEN target_id = $2::uuid THEN $3::uuid ELSE target_id END AS tgt
			FROM ci_relationships
			WHERE tenant_id = $1 AND (source_id = $2::uuid OR target_id = $2::uuid)
		) remapped
		WHERE src <> tgt
		ON CONFLICT (source_id, target_id, relation) DO NOTHING
		RETURNING source_id::text, target_id::text, relation`,
		tenantID, sourceID, targetID)
	if err != nil {
		return err
	}
	var hard [][2]string
	for rows.Next() {
		var src, tgt, rel string
		if err := rows.Scan(&src, &tgt, &rel); err != nil {
			rows.Close()
			return err
		}
		if cmdbHardRelation(rel) {
			hard = append(hard, [2]string{src, tgt})
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	// Same guard AddRelationship uses: a new hard edge source→target cycles
	// when target can already reach source. Checked before the source delete.
	for _, e := range hard {
		loop, err := r.CISPathExists(ctx, tenantID, e[1], e[0])
		if err != nil {
			return err
		}
		if loop {
			return ErrCICycle
		}
	}
	if _, err := r.Q.Exec(ctx, `
		INSERT INTO ticket_ci_links (tenant_id, ticket_id, ci_id)
		SELECT tenant_id, ticket_id, $3::uuid FROM ticket_ci_links
		WHERE tenant_id = $1 AND ci_id = $2::uuid
		ON CONFLICT (ticket_id, ci_id) DO NOTHING`, tenantID, sourceID, targetID); err != nil {
		return err
	}
	if _, err := r.Q.Exec(ctx, `UPDATE business_services SET ci_id = $3::uuid WHERE tenant_id = $1 AND ci_id = $2::uuid`,
		tenantID, sourceID, targetID); err != nil {
		return err
	}
	if _, err := r.Q.Exec(ctx, `UPDATE assets SET ci_id = $3::uuid WHERE tenant_id = $1 AND ci_id = $2::uuid`,
		tenantID, sourceID, targetID); err != nil {
		return err
	}
	// Change scope and freeze windows have no surviving FK: change_ci_links
	// cascades, changes.ci_id nulls, and maintenance_windows.ci_ids keeps the
	// dead id. Re-point them before the source disappears.
	if _, err := r.Q.Exec(ctx, `UPDATE changes SET ci_id = $3::uuid WHERE tenant_id = $1 AND ci_id = $2::uuid`,
		tenantID, sourceID, targetID); err != nil {
		return err
	}
	if _, err := r.Q.Exec(ctx, `
		INSERT INTO change_ci_links (tenant_id, change_id, ci_id)
		SELECT tenant_id, change_id, $3::uuid FROM change_ci_links
		WHERE tenant_id = $1 AND ci_id = $2::uuid
		ON CONFLICT (change_id, ci_id) DO NOTHING`, tenantID, sourceID, targetID); err != nil {
		return err
	}
	if _, err := r.Q.Exec(ctx, `
		UPDATE maintenance_windows
		SET ci_ids = array_replace(ci_ids, $2::uuid, $3::uuid)
		WHERE tenant_id = $1 AND $2::uuid = ANY (ci_ids)`,
		tenantID, sourceID, targetID); err != nil {
		return err
	}
	if _, err := r.Q.Exec(ctx, `DELETE FROM ticket_ci_links WHERE tenant_id = $1 AND ci_id = $2::uuid`,
		tenantID, sourceID); err != nil {
		return err
	}
	if _, err := r.Q.Exec(ctx, `DELETE FROM change_ci_links WHERE tenant_id = $1 AND ci_id = $2::uuid`,
		tenantID, sourceID); err != nil {
		return err
	}
	_, err = r.Q.Exec(ctx, `DELETE FROM configuration_items WHERE tenant_id = $1 AND id = $2::uuid`,
		tenantID, sourceID)
	return err
}

// --- relationships + impact -------------------------------------------------------

// ImpactRow is one node in a blast-radius or dependency walk.
type ImpactRow struct {
	CI
	Depth       int    `json:"depth"`
	ParentID    string `json:"parent_id,omitempty"`
	Hard        bool   `json:"hard"`
	ViaRelation string `json:"via"`
	Breaks      string `json:"breaks"` // "breaks" | "degraded"
}

// ImpactDir selects walk direction semantics.
const (
	ImpactImpacts      = "impacts"      // what breaks when this CI dies
	ImpactDependencies = "dependencies" // what this CI needs to live
	ImpactBoth         = "both"
)

// hardRelations are structural: the consumer truly stops when the provider stops.
const hardRelations = `('depends_on','runs_on','hosted_by')`

// Impact walks the relationship graph from a CI. direction=impacts walks edges
// backwards (who consumes this), dependencies walks forwards (what it consumes),
// both does the full map. connects_to counts as degraded, never broken.
func (r *CMDBRoutes) Impact(ctx context.Context, tenantID, ciID, direction string, maxDepth int) ([]ImpactRow, error) {
	if maxDepth <= 0 || maxDepth > 12 {
		maxDepth = 6
	}
	var sql string
	switch direction {
	case ImpactDependencies:
		sql = depsSQL
	case ImpactBoth:
		sql = bothSQL
	default:
		sql = impactsSQL
	}
	rows, err := r.Q.Query(ctx, sql, tenantID, ciID, maxDepth)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ImpactRow
	for rows.Next() {
		ir, err := scanImpactRow(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, ir)
	}
	return out, rows.Err()
}

// The three recursive walks share the column shape: impact columns first, then
// the CI columns. A cycle guard (path array) sits in every arm.
const walkCols = `w.depth, w.parent_id::text, w.hard, w.via::text`

const impactsSQL = `WITH RECURSIVE walk AS (
		SELECT $2::uuid AS ci_id, NULL::uuid AS parent_id, 0 AS depth, true AS hard, ''::text AS via, ARRAY[$2::uuid] AS path
		UNION ALL
		SELECT r.source_id, w.ci_id, w.depth + 1,
		       w.hard AND r.relation IN ` + hardRelations + `,
		       r.relation::text, w.path || r.source_id
		FROM walk w
		JOIN ci_relationships r ON r.tenant_id = $1 AND r.target_id = w.ci_id
		WHERE w.hard AND w.depth < $3 AND NOT r.source_id = ANY(w.path)
	)
	SELECT ` + walkCols + `, ` + ciCols + `
	FROM walk w
	JOIN configuration_items c ON c.id = w.ci_id
	JOIN ci_types t ON t.id = c.ci_type_id
	LEFT JOIN users u ON u.id = c.owner_id
	WHERE w.ci_id <> $2::uuid
	ORDER BY w.depth, lower(c.name) LIMIT 200`

const depsSQL = `WITH RECURSIVE walk AS (
		SELECT $2::uuid AS ci_id, NULL::uuid AS parent_id, 0 AS depth, true AS hard, ''::text AS via, ARRAY[$2::uuid] AS path
		UNION ALL
		SELECT r.target_id, w.ci_id, w.depth + 1,
		       w.hard AND r.relation IN ` + hardRelations + `,
		       r.relation::text, w.path || r.target_id
		FROM walk w
		JOIN ci_relationships r ON r.tenant_id = $1 AND r.source_id = w.ci_id
		WHERE w.depth < $3 AND NOT r.target_id = ANY(w.path)
	)
	SELECT ` + walkCols + `, ` + ciCols + `
	FROM walk w
	JOIN configuration_items c ON c.id = w.ci_id
	JOIN ci_types t ON t.id = c.ci_type_id
	LEFT JOIN users u ON u.id = c.owner_id
	WHERE w.ci_id <> $2::uuid
	ORDER BY w.depth, lower(c.name) LIMIT 200`

// Postgres permits exactly one scan of the recursive table per recursive term,
// so the two directions are unioned inside a LATERAL, not as sibling arms.
const bothSQL = `WITH RECURSIVE walk AS (
		SELECT $2::uuid AS ci_id, NULL::uuid AS parent_id, 0 AS depth, true AS hard, ''::text AS via, ARRAY[$2::uuid] AS path
		UNION ALL
		SELECT x.ci_id, w.ci_id, w.depth + 1,
		       w.hard AND x.hardrel, x.relation, w.path || x.ci_id
		FROM walk w
		JOIN LATERAL (
			SELECT r.source_id AS ci_id, r.relation::text,
			       r.relation IN ` + hardRelations + ` AS hardrel
			FROM ci_relationships r
			WHERE r.tenant_id = $1 AND r.target_id = w.ci_id
			UNION ALL
			SELECT r2.target_id, r2.relation::text,
			       r2.relation IN ` + hardRelations + ` AS hardrel
			FROM ci_relationships r2
			WHERE r2.tenant_id = $1 AND r2.source_id = w.ci_id
		) x ON TRUE
		WHERE w.depth < $3 AND NOT x.ci_id = ANY(w.path)
	)
	SELECT ` + walkCols + `, ` + ciCols + `
	FROM walk w
	JOIN configuration_items c ON c.id = w.ci_id
	JOIN ci_types t ON t.id = c.ci_type_id
	LEFT JOIN users u ON u.id = c.owner_id
	WHERE w.ci_id <> $2::uuid
	ORDER BY w.depth, lower(c.name) LIMIT 200`

// ImpactRow scan: walk columns first (depth, parent, hard, via), then CI columns.
func scanImpactRow(scan func(dest ...any) error) (ImpactRow, error) {
	var ir ImpactRow
	err := scan(&ir.Depth, &ir.ParentID, &ir.Hard, &ir.ViaRelation,
		&ir.CI.ID, &ir.CI.CITypeID, &ir.CI.TypeName, &ir.CI.Class, &ir.CI.SysID,
		&ir.CI.Name, &ir.CI.Description, &ir.CI.Status, &ir.CI.UseStatus, &ir.CI.Criticality,
		&ir.CI.Attributes, &ir.CI.Location, &ir.CI.OwnerID, &ir.CI.OwnerName, &ir.CI.SupportGroup,
		&ir.CI.Source, &ir.CI.LastSeenAt, &ir.CI.CreatedAt, &ir.CI.UpdatedAt)
	return ir, err
}

// CISPathExists reports whether a path exists from `from` to `to` over hard
// relations — the cycle guard for structural edges (A depends_on B, B depends_on A).
func (r *CMDBRoutes) CISPathExists(ctx context.Context, tenantID, from, to string) (bool, error) {
	var found bool
	err := r.Q.QueryRow(ctx, `
		WITH RECURSIVE reach AS (
			SELECT $3::uuid AS ci_id, ARRAY[$3::uuid] AS path
			UNION ALL
			SELECT r.target_id, p.path || r.target_id
			FROM reach p
			JOIN ci_relationships r ON r.tenant_id = $1 AND r.source_id = p.ci_id
			WHERE r.relation IN `+hardRelations+` AND NOT r.target_id = ANY(p.path)
			  AND cardinality(p.path) < 12
		)
		SELECT EXISTS(SELECT 1 FROM reach WHERE ci_id = $2::uuid)`,
		tenantID, to, from).Scan(&found)
	return found, err
}

type CIRelation struct {
	ID          string `json:"id"`
	SourceID    string `json:"source_id"`
	SourceName  string `json:"source_name"`
	TargetID    string `json:"target_id"`
	TargetName  string `json:"target_name"`
	SourceClass string `json:"source_class"`
	TargetClass string `json:"target_class"`
	Relation    string `json:"relation"`
	Notes       string `json:"notes,omitempty"`
}

func (r *CMDBRoutes) ListCIRelationships(ctx context.Context, tenantID, ciID string) ([]CIRelation, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT rel.id, rel.source_id, s.name, rel.target_id, t.name, sc.class, tc.class, rel.relation, rel.notes
		FROM ci_relationships rel
		JOIN configuration_items s ON s.id = rel.source_id
		JOIN configuration_items t ON t.id = rel.target_id
		JOIN ci_types sc ON sc.id = s.ci_type_id
		JOIN ci_types tc ON tc.id = t.ci_type_id
		WHERE rel.tenant_id = $1 AND (rel.source_id = $2::uuid OR rel.target_id = $2::uuid)
		ORDER BY rel.relation, lower(s.name)`, tenantID, ciID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CIRelation
	for rows.Next() {
		var rel CIRelation
		if err := rows.Scan(&rel.ID, &rel.SourceID, &rel.SourceName, &rel.TargetID, &rel.TargetName,
			&rel.SourceClass, &rel.TargetClass, &rel.Relation, &rel.Notes); err != nil {
			return nil, err
		}
		out = append(out, rel)
	}
	return out, rows.Err()
}

func (r *CMDBRoutes) CreateRelationship(ctx context.Context, tenantID, sourceID, targetID, relation, notes string) (string, error) {
	var id string
	err := r.Q.QueryRow(ctx, `
		INSERT INTO ci_relationships (tenant_id, source_id, target_id, relation, notes)
		VALUES ($1, $2::uuid, $3::uuid, $4, $5)
		ON CONFLICT (source_id, target_id, relation) DO NOTHING
		RETURNING id`, tenantID, sourceID, targetID, relation, notes).Scan(&id)
	if db.IsNotFound(err) {
		return "", nil // already related that way: idempotent success, and the statement did not abort the transaction
	}
	return id, err
}

func (r *CMDBRoutes) DeleteRelationship(ctx context.Context, tenantID, id string) error {
	tag, err := r.Q.Exec(ctx, `DELETE FROM ci_relationships WHERE tenant_id = $1 AND id = $2::uuid`, tenantID, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrRelNotFound
	}
	return nil
}

// GraphMap returns the whole (bounded) map for the web graph + service_map tool.
func (r *CMDBRoutes) GraphMap(ctx context.Context, tenantID string) ([]CI, []CIRelation, error) {
	cis, _, err := r.SearchCIs(ctx, tenantID, CISearch{Limit: 200})
	if err != nil {
		return nil, nil, err
	}
	rels, err := r.allRelationships(ctx, tenantID)
	if err != nil {
		return nil, nil, err
	}
	return cis, rels, nil
}

func (r *CMDBRoutes) allRelationships(ctx context.Context, tenantID string) ([]CIRelation, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT rel.id, rel.source_id, s.name, rel.target_id, t.name, sc.class, tc.class, rel.relation, rel.notes
		FROM ci_relationships rel
		JOIN configuration_items s ON s.id = rel.source_id
		JOIN configuration_items t ON t.id = rel.target_id
		JOIN ci_types sc ON sc.id = s.ci_type_id
		JOIN ci_types tc ON tc.id = t.ci_type_id
		WHERE rel.tenant_id = $1
		ORDER BY rel.relation LIMIT 600`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CIRelation
	for rows.Next() {
		var rel CIRelation
		if err := rows.Scan(&rel.ID, &rel.SourceID, &rel.SourceName, &rel.TargetID, &rel.TargetName,
			&rel.SourceClass, &rel.TargetClass, &rel.Relation, &rel.Notes); err != nil {
			return nil, err
		}
		out = append(out, rel)
	}
	return out, rows.Err()
}

// --- business services --------------------------------------------------------------

type BusinessService struct {
	ID           string  `json:"id"`
	Name         string  `json:"name"`
	Description  string  `json:"description,omitempty"`
	CIID         string  `json:"ci_id"`
	CIName       string  `json:"ci_name"`
	Criticality  string  `json:"criticality"`
	OwnerID      *string `json:"owner_id,omitempty"`
	OwnerName    string  `json:"owner_name,omitempty"`
	SLAPolicy    string  `json:"sla_policy,omitempty"`
	HealthStatus string  `json:"health_status"`
	StatusNote   string  `json:"status_note,omitempty"`
	IsActive     bool    `json:"is_active"`
}

func (r *CMDBRoutes) ListBusinessServices(ctx context.Context, tenantID string) ([]BusinessService, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT b.id, b.name, b.description, b.ci_id, c.name, b.criticality, b.owner_id,
		       COALESCE(u.display_name, ''), COALESCE(p.name, ''), b.health_status, b.status_note, b.is_active
		FROM business_services b
		JOIN configuration_items c ON c.id = b.ci_id
		LEFT JOIN users u ON u.id = b.owner_id
		LEFT JOIN sla_policies p ON p.id = b.sla_policy_id
		WHERE b.tenant_id = $1 ORDER BY lower(b.name) LIMIT 200`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []BusinessService
	for rows.Next() {
		var b BusinessService
		if err := rows.Scan(&b.ID, &b.Name, &b.Description, &b.CIID, &b.CIName, &b.Criticality,
			&b.OwnerID, &b.OwnerName, &b.SLAPolicy, &b.HealthStatus, &b.StatusNote, &b.IsActive); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

func (r *CMDBRoutes) UpsertBusinessService(ctx context.Context, tenantID string, b BusinessService, slaID *string) (string, error) {
	health := b.HealthStatus
	if health == "" {
		health = "operational"
	}
	var id string
	err := r.Q.QueryRow(ctx, `
		INSERT INTO business_services (tenant_id, name, description, ci_id, criticality, owner_id, sla_policy_id, health_status, status_note, is_active)
		VALUES ($1, $2, $3, $4::uuid, $5, $6, $7, $8, $9, $10)
		ON CONFLICT (tenant_id, name) DO UPDATE SET
			description = EXCLUDED.description, ci_id = EXCLUDED.ci_id,
			criticality = EXCLUDED.criticality, owner_id = EXCLUDED.owner_id,
			sla_policy_id = EXCLUDED.sla_policy_id, health_status = EXCLUDED.health_status,
			status_note = EXCLUDED.status_note, is_active = EXCLUDED.is_active
		RETURNING id`,
		tenantID, b.Name, b.Description, b.CIID, b.Criticality, b.OwnerID, slaID, health, b.StatusNote, b.IsActive).Scan(&id)
	if db.IsNotFound(err) {
		return "", ErrCINotFound // referenced CI (or sla) missing
	}
	return id, err
}

// DeleteBusinessService removes a service and, in the same statement, the
// freeze windows scoped to it: the FK is ON DELETE SET NULL, and a NULL scope
// means "global", so a leftover window would freeze every change in the tenant.
func (r *CMDBRoutes) DeleteBusinessService(ctx context.Context, tenantID, id string) error {
	tag, err := r.Q.Exec(ctx, `
		WITH scoped AS (
			DELETE FROM change_freeze_windows WHERE tenant_id = $1 AND scope_service_id = $2::uuid
		)
		DELETE FROM business_services WHERE tenant_id = $1 AND id = $2::uuid`, tenantID, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrSvcNotFound
	}
	return nil
}

// --- maintenance windows ---------------------------------------------------------------

type MaintenanceWindow struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Description string    `json:"description,omitempty"`
	Kind        string    `json:"kind"`
	StartAt     time.Time `json:"start_at"`
	EndAt       time.Time `json:"end_at"`
	CIIDs       []string  `json:"ci_ids"`
}

func (r *CMDBRoutes) ListMaintenanceWindows(ctx context.Context, tenantID string) ([]MaintenanceWindow, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT id, name, description, kind, start_at, end_at, ci_ids
		FROM maintenance_windows WHERE tenant_id = $1 ORDER BY start_at LIMIT 200`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MaintenanceWindow
	for rows.Next() {
		var w MaintenanceWindow
		if err := rows.Scan(&w.ID, &w.Name, &w.Description, &w.Kind, &w.StartAt, &w.EndAt, &w.CIIDs); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

func (r *CMDBRoutes) UpsertMaintenanceWindow(ctx context.Context, tenantID string, w MaintenanceWindow) (string, error) {
	if w.CIIDs == nil {
		w.CIIDs = []string{}
	}
	var id string
	err := r.Q.QueryRow(ctx, `
		INSERT INTO maintenance_windows (tenant_id, name, description, kind, start_at, end_at, ci_ids)
		VALUES ($1, $2, $3, $4, $5, $6, $7::uuid[])
		ON CONFLICT (tenant_id, name) DO UPDATE SET
			description = EXCLUDED.description, kind = EXCLUDED.kind,
			start_at = EXCLUDED.start_at, end_at = EXCLUDED.end_at, ci_ids = EXCLUDED.ci_ids
		RETURNING id`,
		tenantID, w.Name, w.Description, w.Kind, w.StartAt, w.EndAt, w.CIIDs).Scan(&id)
	return id, err
}

func (r *CMDBRoutes) DeleteMaintenanceWindow(ctx context.Context, tenantID, id string) error {
	tag, err := r.Q.Exec(ctx, `DELETE FROM maintenance_windows WHERE tenant_id = $1 AND id = $2::uuid`, tenantID, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrWindowNotFound
	}
	return nil
}

// ActiveWindowsForCI answers "is this CI (or anything it depends on) under
// maintenance right now?" — Day 7's conflict detector reuses this shape.
func (r *CMDBRoutes) ActiveWindowsForCI(ctx context.Context, tenantID, ciID string) ([]MaintenanceWindow, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT w.id, w.name, w.description, w.kind, w.start_at, w.end_at, w.ci_ids
		FROM maintenance_windows w
		WHERE w.tenant_id = $1
		  AND w.start_at <= clock_timestamp() AND w.end_at >= clock_timestamp()
		  AND EXISTS (
			SELECT 1 FROM unnest(w.ci_ids) AS scoped(ci_id)
			WHERE scoped.ci_id = $2::uuid
			   OR scoped.ci_id IN (SELECT target_id FROM ci_relationships
			                       WHERE tenant_id = $1 AND source_id = $2::uuid))
		ORDER BY w.start_at`, tenantID, ciID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MaintenanceWindow
	for rows.Next() {
		var w MaintenanceWindow
		if err := rows.Scan(&w.ID, &w.Name, &w.Description, &w.Kind, &w.StartAt, &w.EndAt, &w.CIIDs); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// --- assets, contracts, licenses ---------------------------------------------------------

type Asset struct {
	ID             string          `json:"id"`
	AssetTag       string          `json:"asset_tag"`
	Name           string          `json:"name"`
	Class          string          `json:"class"`
	SerialNumber   string          `json:"serial_number,omitempty"`
	Model          string          `json:"model,omitempty"`
	Vendor         string          `json:"vendor,omitempty"`
	Status         string          `json:"status"`
	CIID           string          `json:"ci_id,omitempty"`
	CIName         string          `json:"ci_name,omitempty"`
	AssignedTo     string          `json:"assigned_to,omitempty"`
	AssignedName   string          `json:"assigned_name,omitempty"`
	Location       string          `json:"location,omitempty"`
	CostCenter     string          `json:"cost_center,omitempty"`
	PurchaseDate   *time.Time      `json:"purchase_date,omitempty"`
	WarrantyExpiry *time.Time      `json:"warranty_expiry,omitempty"`
	Cost           float64         `json:"cost"`
	Depreciation   json.RawMessage `json:"depreciation"`
	ContractID     string          `json:"contract_id,omitempty"`
	ContractNumber string          `json:"contract_number,omitempty"`
	Notes          string          `json:"notes,omitempty"`
}

const assetCols = `a.id, a.asset_tag, a.name, a.class, a.serial_number, a.model, a.vendor,
	a.status, COALESCE(a.ci_id::text, ''), COALESCE(c.name, ''), COALESCE(a.assigned_to::text, ''),
	COALESCE(u.display_name, ''), a.location, a.cost_center, a.purchase_date, a.warranty_expiry,
	a.cost, a.depreciation, COALESCE(a.contract_id::text, ''), COALESCE(k.number, ''), a.notes`

func (r *CMDBRoutes) SearchAssets(ctx context.Context, tenantID, q, status, class string, limit, offset int) ([]Asset, int, error) {
	limit, offset = clampPage(limit, offset, 50, 200)
	where := []string{"a.tenant_id = $1"}
	args := []any{tenantID}
	n := 1
	add := func(expr, arg string) {
		n++
		args = append(args, arg)
		where = append(where, cmdbReplaceN(expr, n))
	}
	if q != "" {
		add(`(a.name ILIKE '%'||$N||'%' OR a.asset_tag::text ILIKE '%'||$N||'%' OR a.serial_number ILIKE '%'||$N||'%')`, q)
	}
	if status != "" {
		add("a.status = $N", status)
	}
	if class != "" {
		add("a.class = $N", class)
	}
	cond := ""
	for _, w := range where {
		if cond != "" {
			cond += " AND "
		}
		cond += w
	}
	base := ` FROM assets a
		LEFT JOIN configuration_items c ON c.id = a.ci_id
		LEFT JOIN users u ON u.id = a.assigned_to
		LEFT JOIN contracts k ON k.id = a.contract_id`
	var total int
	if err := r.Q.QueryRow(ctx, `SELECT count(*) `+base+` WHERE `+cond, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	args = append(args, limit, offset)
	rows, err := r.Q.Query(ctx, `SELECT `+assetCols+base+` WHERE `+cond+
		` ORDER BY lower(a.name) LIMIT $`+cmdbItoa(n+1)+` OFFSET $`+cmdbItoa(n+2), args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []Asset
	for rows.Next() {
		var a Asset
		if err := rows.Scan(&a.ID, &a.AssetTag, &a.Name, &a.Class, &a.SerialNumber, &a.Model,
			&a.Vendor, &a.Status, &a.CIID, &a.CIName, &a.AssignedTo, &a.AssignedName,
			&a.Location, &a.CostCenter, &a.PurchaseDate, &a.WarrantyExpiry, &a.Cost,
			&a.Depreciation, &a.ContractID, &a.ContractNumber, &a.Notes); err != nil {
			return nil, 0, err
		}
		out = append(out, a)
	}
	return out, total, rows.Err()
}

func (r *CMDBRoutes) UpsertAsset(ctx context.Context, tenantID string, a Asset) (string, error) {
	if len(a.Depreciation) == 0 {
		a.Depreciation = json.RawMessage(`{}`)
	}
	var ci, contract, assigned any
	if a.CIID != "" {
		ci = a.CIID
	}
	if a.ContractID != "" {
		contract = a.ContractID
	}
	if a.AssignedTo != "" {
		assigned = a.AssignedTo
	}
	var id string
	err := r.Q.QueryRow(ctx, `
		INSERT INTO assets (tenant_id, asset_tag, name, class, serial_number, model, vendor,
			status, ci_id, assigned_to, location, cost_center, purchase_date, warranty_expiry,
			cost, depreciation, contract_id, notes)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9::uuid,$10::uuid,$11,$12,$13,$14,$15,$16,$17::uuid,$18)
		ON CONFLICT (tenant_id, asset_tag) DO UPDATE SET
			name = EXCLUDED.name, class = EXCLUDED.class, serial_number = EXCLUDED.serial_number,
			model = EXCLUDED.model, vendor = EXCLUDED.vendor, status = EXCLUDED.status,
			ci_id = EXCLUDED.ci_id, assigned_to = EXCLUDED.assigned_to, location = EXCLUDED.location,
			cost_center = EXCLUDED.cost_center, purchase_date = EXCLUDED.purchase_date,
			warranty_expiry = EXCLUDED.warranty_expiry, cost = EXCLUDED.cost,
			depreciation = EXCLUDED.depreciation, contract_id = EXCLUDED.contract_id,
			notes = EXCLUDED.notes
		RETURNING id`,
		tenantID, a.AssetTag, a.Name, a.Class, a.SerialNumber, a.Model, a.Vendor,
		a.Status, ci, assigned, a.Location, a.CostCenter, a.PurchaseDate, a.WarrantyExpiry,
		a.Cost, a.Depreciation, contract, a.Notes).Scan(&id)
	if db.IsNotFound(err) {
		return "", ErrCIExists // dangling ci/contract reference
	}
	return id, err
}

func (r *CMDBRoutes) DeleteAsset(ctx context.Context, tenantID, id string) error {
	tag, err := r.Q.Exec(ctx, `DELETE FROM assets WHERE tenant_id = $1 AND id = $2::uuid`, tenantID, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrAssetNotFound
	}
	return nil
}

// GetAsset resolves an asset by id or asset_tag.
func (r *CMDBRoutes) GetAsset(ctx context.Context, tenantID, idOrTag string) (Asset, error) {
	base := ` FROM assets a
		LEFT JOIN configuration_items c ON c.id = a.ci_id
		LEFT JOIN users u ON u.id = a.assigned_to
		LEFT JOIN contracts k ON k.id = a.contract_id`
	var a Asset
	err := r.Q.QueryRow(ctx, `SELECT `+assetCols+base+`
		WHERE a.tenant_id = $1 AND (a.id::text = $2 OR a.asset_tag = $2::citext)`, tenantID, idOrTag).
		Scan(&a.ID, &a.AssetTag, &a.Name, &a.Class, &a.SerialNumber, &a.Model,
			&a.Vendor, &a.Status, &a.CIID, &a.CIName, &a.AssignedTo, &a.AssignedName,
			&a.Location, &a.CostCenter, &a.PurchaseDate, &a.WarrantyExpiry, &a.Cost,
			&a.Depreciation, &a.ContractID, &a.ContractNumber, &a.Notes)
	if db.IsNotFound(err) {
		return a, ErrAssetNotFound
	}
	return a, err
}

// LockAsset row-locks an asset (by id or asset_tag) for the rest of the tx and
// returns its current state; ErrAssetNotFound when absent.
func (r *CMDBRoutes) LockAsset(ctx context.Context, tenantID, idOrTag string) (Asset, error) {
	var id string
	err := r.Q.QueryRow(ctx, `SELECT id::text FROM assets
		WHERE tenant_id = $1 AND (id::text = $2 OR asset_tag = $2::citext) FOR UPDATE`, tenantID, idOrTag).Scan(&id)
	if db.IsNotFound(err) {
		return Asset{}, ErrAssetNotFound
	}
	if err != nil {
		return Asset{}, err
	}
	return r.GetAsset(ctx, tenantID, id)
}

// ResolveTenantUser resolves a user id or email that is an active member of the tenant.
func (r *CMDBRoutes) ResolveTenantUser(ctx context.Context, tenantID, ref string) (string, error) {
	var id string
	err := r.Q.QueryRow(ctx, `
		SELECT u.id::text FROM users u
		JOIN memberships m ON m.user_id = u.id
		WHERE m.tenant_id = $1::uuid AND u.is_active = true
		  AND (u.id::text = $2 OR lower(u.email) = lower($2))
		LIMIT 1`, tenantID, strings.TrimSpace(ref)).Scan(&id)
	return id, err
}

// AssetCustodyEvent records one hardware check-out / check-in / repair / retire event.
type AssetCustodyEvent struct {
	ID        string    `json:"id"`
	AssetID   string    `json:"asset_id"`
	Action    string    `json:"action"`
	UserID    string    `json:"user_id,omitempty"`
	UserName  string    `json:"user_name,omitempty"`
	ActorID   string    `json:"actor_id,omitempty"`
	ActorName string    `json:"actor_name,omitempty"`
	Condition string    `json:"condition,omitempty"`
	Note      string    `json:"note,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// RecordAssetCustody writes a custody ledger entry and updates the asset's assigned_to and status.
func (r *CMDBRoutes) RecordAssetCustody(ctx context.Context, tenantID, assetID, action, userID, actorID, status, condition, note string) (AssetCustodyEvent, error) {
	return r.recordCustody(ctx, tenantID, assetID, action, userID, userID, actorID, status, condition, note)
}

// RecordAssetReturn clears assigned_to, sets status, and logs the custody
// event against prevUserID (who handed the asset back).
func (r *CMDBRoutes) RecordAssetReturn(ctx context.Context, tenantID, assetID, action, prevUserID, actorID, status, condition, note string) (AssetCustodyEvent, error) {
	return r.recordCustody(ctx, tenantID, assetID, action, "", prevUserID, actorID, status, condition, note)
}

func (r *CMDBRoutes) recordCustody(ctx context.Context, tenantID, assetID, action, assignTo, userID, actorID, status, condition, note string) (AssetCustodyEvent, error) {
	if _, err := r.Q.Exec(ctx, `
		UPDATE assets
		SET assigned_to = NULLIF($3,'')::uuid,
		    status      = $4
		WHERE tenant_id = $1::uuid AND id = $2::uuid`,
		tenantID, assetID, assignTo, status); err != nil {
		return AssetCustodyEvent{}, err
	}
	var ev AssetCustodyEvent
	err := r.Q.QueryRow(ctx, `
		INSERT INTO asset_custody_log (tenant_id, asset_id, action, user_id, actor_id, condition, note)
		VALUES ($1::uuid, $2::uuid, $3, NULLIF($4,'')::uuid, NULLIF($5,'')::uuid, $6, $7)
		RETURNING id::text, asset_id::text, action, COALESCE(user_id::text,''), COALESCE(actor_id::text,''), condition, note, created_at`,
		tenantID, assetID, action, userID, actorID, condition, note).
		Scan(&ev.ID, &ev.AssetID, &ev.Action, &ev.UserID, &ev.ActorID, &ev.Condition, &ev.Note, &ev.CreatedAt)
	return ev, err
}

// ListAssetCustody lists custody events for an asset, newest first.
func (r *CMDBRoutes) ListAssetCustody(ctx context.Context, tenantID, assetID string) ([]AssetCustodyEvent, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT l.id::text, l.asset_id::text, l.action, COALESCE(l.user_id::text,''), COALESCE(u.display_name,''),
		       COALESCE(l.actor_id::text,''), COALESCE(au.display_name,''), l.condition, l.note, l.created_at
		FROM asset_custody_log l
		LEFT JOIN users u ON u.id = l.user_id
		LEFT JOIN users au ON au.id = l.actor_id
		WHERE l.tenant_id = $1::uuid AND l.asset_id = $2::uuid
		ORDER BY l.created_at DESC, l.id DESC LIMIT 200`, tenantID, assetID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AssetCustodyEvent{}
	for rows.Next() {
		var ev AssetCustodyEvent
		if err := rows.Scan(&ev.ID, &ev.AssetID, &ev.Action, &ev.UserID, &ev.UserName,
			&ev.ActorID, &ev.ActorName, &ev.Condition, &ev.Note, &ev.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

type Contract struct {
	ID        string     `json:"id"`
	Number    string     `json:"number"`
	Title     string     `json:"title"`
	Vendor    string     `json:"vendor,omitempty"`
	Kind      string     `json:"kind"`
	StartDate *time.Time `json:"start_date,omitempty"`
	EndDate   *time.Time `json:"end_date,omitempty"`
	Value     float64    `json:"value"`
	AutoRenew bool       `json:"auto_renew"`
	OwnerID   *string    `json:"owner_id,omitempty"`
	Notes     string     `json:"notes,omitempty"`
}

func (r *CMDBRoutes) ListContracts(ctx context.Context, tenantID string) ([]Contract, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT id, number, title, vendor, kind, start_date, end_date, value, auto_renew, owner_id, notes
		FROM contracts WHERE tenant_id = $1 ORDER BY lower(vendor), lower(number) LIMIT 200`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Contract
	for rows.Next() {
		var c Contract
		if err := rows.Scan(&c.ID, &c.Number, &c.Title, &c.Vendor, &c.Kind, &c.StartDate,
			&c.EndDate, &c.Value, &c.AutoRenew, &c.OwnerID, &c.Notes); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (r *CMDBRoutes) UpsertContract(ctx context.Context, tenantID string, c Contract) (string, error) {
	var id string
	err := r.Q.QueryRow(ctx, `
		INSERT INTO contracts (tenant_id, number, title, vendor, kind, start_date, end_date, value, auto_renew, owner_id, notes)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)
		ON CONFLICT (tenant_id, number) DO UPDATE SET
			title = EXCLUDED.title, vendor = EXCLUDED.vendor, kind = EXCLUDED.kind,
			start_date = EXCLUDED.start_date, end_date = EXCLUDED.end_date,
			value = EXCLUDED.value, auto_renew = EXCLUDED.auto_renew,
			owner_id = EXCLUDED.owner_id, notes = EXCLUDED.notes
		RETURNING id`,
		tenantID, c.Number, c.Title, c.Vendor, c.Kind, c.StartDate, c.EndDate,
		c.Value, c.AutoRenew, c.OwnerID, c.Notes).Scan(&id)
	return id, err
}

func (r *CMDBRoutes) DeleteContract(ctx context.Context, tenantID, id string) error {
	tag, err := r.Q.Exec(ctx, `DELETE FROM contracts WHERE tenant_id = $1 AND id = $2::uuid`, tenantID, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrContractNotFound
	}
	return nil
}

type License struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Publisher  string     `json:"publisher,omitempty"`
	PartNumber string     `json:"part_number,omitempty"`
	Kind       string     `json:"kind"`
	Seats      int        `json:"seats"`
	UsedSeats  int        `json:"used_seats"`
	ExpiryDate *time.Time `json:"expiry_date,omitempty"`
	Cost       float64    `json:"cost"`
	ContractID string     `json:"contract_id,omitempty"`
	Notes      string     `json:"notes,omitempty"`
}

func (r *CMDBRoutes) ListLicenses(ctx context.Context, tenantID string) ([]License, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT id, name, publisher, part_number, kind, seats, used_seats, expiry_date, cost,
		       COALESCE(contract_id::text, ''), notes
		FROM licenses WHERE tenant_id = $1 ORDER BY lower(name) LIMIT 200`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []License
	for rows.Next() {
		var l License
		if err := rows.Scan(&l.ID, &l.Name, &l.Publisher, &l.PartNumber, &l.Kind, &l.Seats,
			&l.UsedSeats, &l.ExpiryDate, &l.Cost, &l.ContractID, &l.Notes); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

func (r *CMDBRoutes) UpsertLicense(ctx context.Context, tenantID string, l License) (string, error) {
	var contract any
	if l.ContractID != "" {
		contract = l.ContractID
	}
	var id string
	err := r.Q.QueryRow(ctx, `
		INSERT INTO licenses (tenant_id, name, publisher, part_number, kind, seats, used_seats, expiry_date, cost, contract_id, notes)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10::uuid,$11)
		ON CONFLICT (tenant_id, name) DO UPDATE SET
			publisher = EXCLUDED.publisher, part_number = EXCLUDED.part_number,
			kind = EXCLUDED.kind, seats = EXCLUDED.seats, used_seats = EXCLUDED.used_seats,
			expiry_date = EXCLUDED.expiry_date, cost = EXCLUDED.cost,
			contract_id = EXCLUDED.contract_id, notes = EXCLUDED.notes
		RETURNING id`,
		tenantID, l.Name, l.Publisher, l.PartNumber, l.Kind, l.Seats, l.UsedSeats,
		l.ExpiryDate, l.Cost, contract, l.Notes).Scan(&id)
	if db.IsNotFound(err) {
		return "", ErrContractNotFound
	}
	return id, err
}

func (r *CMDBRoutes) DeleteLicense(ctx context.Context, tenantID, id string) error {
	tag, err := r.Q.Exec(ctx, `DELETE FROM licenses WHERE tenant_id = $1 AND id = $2::uuid`, tenantID, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrLicenseNotFound
	}
	return nil
}

// --- ticket ↔ ci --------------------------------------------------------------------------

func (r *CMDBRoutes) ListTicketCIs(ctx context.Context, tenantID, ticketID string) ([]CI, error) {
	rows, err := r.Q.Query(ctx, `SELECT `+ciCols+ciFrom+`
		JOIN ticket_ci_links l ON l.ci_id = c.id
		WHERE l.tenant_id = $1 AND l.ticket_id = $2::uuid
		ORDER BY lower(c.name)`, tenantID, ticketID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CI
	for rows.Next() {
		c, err := scanCI(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (r *CMDBRoutes) LinkTicketCI(ctx context.Context, tenantID, ticketID, ciID string) error {
	_, err := r.Q.Exec(ctx, `
		INSERT INTO ticket_ci_links (tenant_id, ticket_id, ci_id)
		VALUES ($1, $2::uuid, $3::uuid)
		ON CONFLICT DO NOTHING`, tenantID, ticketID, ciID)
	return err
}

func (r *CMDBRoutes) UnlinkTicketCI(ctx context.Context, tenantID, ticketID, ciID string) error {
	_, err := r.Q.Exec(ctx, `
		DELETE FROM ticket_ci_links WHERE tenant_id = $1 AND ticket_id = $2::uuid AND ci_id = $3::uuid`,
		tenantID, ticketID, ciID)
	return err
}

// ListTicketsForCI backs the CI detail "related tickets" panel.
func (r *CMDBRoutes) ListTicketsForCI(ctx context.Context, tenantID, ciID string) ([]struct {
	ID, Number, Title, Status, Priority string
}, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT t.id, t.number, t.title, t.status, t.priority
		FROM tickets t JOIN ticket_ci_links l ON l.ticket_id = t.id
		WHERE l.tenant_id = $1 AND l.ci_id = $2::uuid
		ORDER BY t.created_at DESC LIMIT 25`, tenantID, ciID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []struct {
		ID, Number, Title, Status, Priority string
	}
	for rows.Next() {
		var v struct {
			ID, Number, Title, Status, Priority string
		}
		if err := rows.Scan(&v.ID, &v.Number, &v.Title, &v.Status, &v.Priority); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// --- tiny local helpers (kept private to the repo package) ------------------------------

func cmdbReplaceN(expr string, n int) string { return replaceN(expr, cmdbItoa(n)) }

func replaceN(expr, num string) string {
	out := make([]byte, 0, len(expr))
	for i := 0; i < len(expr); i++ {
		if expr[i] == 'N' && (i == 0 || expr[i-1] == '$') {
			out = append(out, num...)
			continue
		}
		out = append(out, expr[i])
	}
	return string(out)
}

func cmdbItoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [12]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

func cmdbJoin(parts []string, sep string) string {
	out := ""
	for i, p := range parts {
		if i > 0 {
			out += sep
		}
		out += p
	}
	return out
}

func cmdbOrDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func cmdbAnyIfSet(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// cmdbUUIDArg encodes an omitted id as SQL NULL. An empty string cast with
// ::uuid is a 22P02, not an omitted value.
func cmdbUUIDArg(id string) any {
	if id == "" {
		return nil
	}
	return id
}

func cmdbHardRelation(rel string) bool {
	switch rel {
	case "depends_on", "runs_on", "hosted_by":
		return true
	default:
		return false
	}
}
