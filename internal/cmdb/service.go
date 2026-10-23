// Package cmdb is the service registry: configuration items with typed
// attributes, the relationship graph (and its blast-radius math), business
// services, maintenance windows, and the asset ledger.
//
// Direction convention matters: an edge `source relation target` reads forward
// ("web-01 runs_on db-host01"), and impact walks the graph backwards — when a
// CI dies, everything structurally resting on it breaks.
package cmdb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/config"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/tenant"
)

var (
	ErrInvalid  = errors.New("cmdb: invalid input")
	ErrNotFound = errors.New("cmdb: not found")
	ErrNoActor  = errors.New("cmdb: no actor in context")
	ErrCycle    = errors.New("cmdb: relationship would create a cycle")
)

var (
	classes     = []string{"application", "service", "hardware", "software", "network", "cloud", "database", "other"}
	relations   = []string{"depends_on", "runs_on", "hosted_by", "load_balanced_by", "connects_to"}
	ciStatuses  = []string{"operational", "in_maintenance", "in_testing", "defective", "retired"}
	criticals   = []string{"critical", "high", "medium", "low", "unknown"}
	assetStates = []string{"procured", "deployed", "in_maintenance", "retired"}
	// hardRelations are structural; cycles in this set are rejected.
	hardSet = map[string]bool{"depends_on": true, "runs_on": true, "hosted_by": true}
)

// Service owns all CMDB capabilities; REST and MCP call the same methods, which
// each check authz internally — the single-authorization-path rule.
type Service struct {
	cfg    *config.Config
	pool   *pgxpool.Pool
	logger *slog.Logger
}

// New builds the CMDB service.
func New(cfg *config.Config, pool *pgxpool.Pool, logger *slog.Logger) *Service {
	return &Service{cfg: cfg, pool: pool, logger: logger.With("component", "cmdb")}
}

func (s *Service) repo(ctx context.Context) *repo.CMDBRoutes {
	return repo.NewCMDB(db.QuerierFrom(ctx, s.pool))
}

// inTenant runs a write under the caller's tenant so RLS WITH CHECK sees
// app.tenant_id. A transaction already on ctx is joined.
func (s *Service) inTenant(ctx context.Context, fn func(context.Context) error) error {
	a, err := actorFrom(ctx)
	if err != nil {
		return err
	}
	return db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, _ db.Querier) error {
		return fn(ctx)
	})
}

func actorFrom(ctx context.Context) (tenant.Actor, error) {
	a, ok := tenant.FromContext(ctx)
	if !ok {
		return a, ErrNoActor
	}
	return a, nil
}

func oneOf(v string, set []string) bool {
	for _, x := range set {
		if x == v {
			return true
		}
	}
	return false
}

// --- CI types ------------------------------------------------------------------

// TypeInput is the write shape for a CI type.
type TypeInput struct {
	Class       string          `json:"class"`
	Description string          `json:"description,omitempty"`
	Attributes  json.RawMessage `json:"attributes,omitempty"`
	IsActive    *bool           `json:"is_active,omitempty"`
}

func (s *Service) ListTypes(ctx context.Context) ([]repo.CIType, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := authz.Require(ctx, authz.CMDBRead); err != nil {
		return nil, err
	}
	return s.repo(ctx).ListCITypes(ctx, a.TenantID)
}

func (s *Service) UpsertType(ctx context.Context, name string, in TypeInput) (string, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return "", err
	}
	if err := authz.Require(ctx, authz.CMDBWrite); err != nil {
		return "", err
	}
	name = strings.TrimSpace(name)
	if len(name) < 2 {
		return "", fmt.Errorf("cmdb: type name too short: %w", ErrInvalid)
	}
	if !oneOf(in.Class, classes) {
		return "", fmt.Errorf("cmdb: class must be one of %s: %w", strings.Join(classes, "|"), ErrInvalid)
	}
	if len(in.Attributes) > 0 {
		var m map[string]any
		if err := json.Unmarshal(in.Attributes, &m); err != nil {
			return "", fmt.Errorf("cmdb: attributes must be a JSON object: %w", ErrInvalid)
		}
	}
	active := true
	if in.IsActive != nil {
		active = *in.IsActive
	}
	var id string
	err = s.inTenant(ctx, func(ctx context.Context) error {
		var e error
		id, e = s.repo(ctx).UpsertCIType(ctx, a.TenantID, repo.CIType{
			Name: name, Class: in.Class, Description: in.Description,
			Attributes: in.Attributes, IsActive: active,
		})
		return e
	})
	return id, err
}

func (s *Service) DeleteType(ctx context.Context, id string) error {
	a, err := actorFrom(ctx)
	if err != nil {
		return err
	}
	if err := authz.Require(ctx, authz.CMDBWrite); err != nil {
		return err
	}
	if err := ensureIDShape(id, repo.ErrCITypeNotFound); err != nil {
		return err
	}
	err = s.inTenant(ctx, func(ctx context.Context) error {
		return s.repo(ctx).DeleteCIType(ctx, a.TenantID, id)
	})
	return notFound(err)
}

// --- configuration items ----------------------------------------------------------

// CIInput is the write shape for a CI. Nil fields stay untouched on update.
type CIInput struct {
	Type         string          `json:"type"`
	SysID        *string         `json:"sys_id,omitempty"`
	Description  *string         `json:"description,omitempty"`
	Status       *string         `json:"status,omitempty"`
	UseStatus    *string         `json:"use_status,omitempty"`
	Criticality  *string         `json:"criticality,omitempty"`
	Attributes   json.RawMessage `json:"attributes,omitempty"`
	Location     *string         `json:"location,omitempty"`
	OwnerID      *string         `json:"owner_id,omitempty"`
	SupportGroup *string         `json:"support_group,omitempty"`
}

// Filters is the search filter set shared by REST and MCP.
type Filters struct {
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

func (s *Service) Search(ctx context.Context, f Filters) ([]repo.CI, int, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, 0, err
	}
	if err := authz.Require(ctx, authz.CMDBRead); err != nil {
		return nil, 0, err
	}
	if err := parseUUIDRef(f.OwnerID, "owner_id"); err != nil {
		return nil, 0, err
	}
	return s.repo(ctx).SearchCIs(ctx, a.TenantID, repo.CISearch{
		Q: f.Q, Class: f.Class, Type: f.Type, Status: f.Status,
		Criticality: f.Criticality, OwnerID: f.OwnerID, Source: f.Source,
		Limit: f.Limit, Offset: f.Offset,
	})
}

func (s *Service) Get(ctx context.Context, ref string) (repo.CI, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return repo.CI{}, err
	}
	if err := authz.Require(ctx, authz.CMDBRead); err != nil {
		return repo.CI{}, err
	}
	ci, err := s.repo(ctx).GetCI(ctx, a.TenantID, ref)
	return ci, notFound(err)
}

func (s *Service) Create(ctx context.Context, name string, in CIInput) (string, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return "", err
	}
	if err := authz.Require(ctx, authz.CMDBWrite); err != nil {
		return "", err
	}
	name = strings.TrimSpace(name)
	if len(name) < 2 {
		return "", fmt.Errorf("cmdb: CI name too short: %w", ErrInvalid)
	}
	if in.Type == "" {
		return "", fmt.Errorf("cmdb: ci type is required: %w", ErrInvalid)
	}
	ct, err := s.repo(ctx).GetCITypeByName(ctx, a.TenantID, in.Type)
	if err != nil {
		if errors.Is(err, repo.ErrCITypeNotFound) {
			types, _ := s.repo(ctx).ListCITypes(ctx, a.TenantID)
			names := make([]string, 0, len(types))
			for _, t := range types {
				names = append(names, t.Name)
			}
			return "", fmt.Errorf("cmdb: unknown ci type %q (known: %s): %w", in.Type, strings.Join(names, ", "), ErrInvalid)
		}
		return "", err
	}
	if err := validateCIFields(in); err != nil {
		return "", err
	}
	ci := repo.CI{Name: name, SysID: deref(in.SysID), Status: orStr(in.Status, "operational"),
		UseStatus: orStr(in.UseStatus, "live"), Criticality: orStr(in.Criticality, "unknown"),
		Description: deref(in.Description), Attributes: in.Attributes,
		Location: deref(in.Location), OwnerID: uuidPtr(in.OwnerID), SupportGroup: deref(in.SupportGroup)}
	var id string
	err = s.inTenant(ctx, func(ctx context.Context) error {
		var e error
		id, e = s.repo(ctx).CreateCI(ctx, a.TenantID, ci, ct.ID)
		if errors.Is(e, repo.ErrCIExists) {
			return fmt.Errorf("cmdb: name or sys_id already used: %w", ErrInvalid)
		}
		return e
	})
	return id, err
}

// Update applies the non-nil input fields.
func (s *Service) Update(ctx context.Context, ref string, in CIInput) (repo.CI, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return repo.CI{}, err
	}
	if err := authz.Require(ctx, authz.CMDBWrite); err != nil {
		return repo.CI{}, err
	}
	if err := validateCIFields(in); err != nil {
		return repo.CI{}, err
	}
	cur, err := s.repo(ctx).GetCI(ctx, a.TenantID, ref)
	if err != nil {
		return repo.CI{}, notFound(err)
	}
	sets := map[string]any{}
	if in.Type != "" {
		ct, err := s.repo(ctx).GetCITypeByName(ctx, a.TenantID, in.Type)
		if err != nil {
			return repo.CI{}, fmt.Errorf("cmdb: unknown ci type %q: %w", in.Type, ErrInvalid)
		}
		sets["ci_type_id"] = ct.ID
	}
	if in.SysID != nil {
		sets["sys_id"] = nilIfEmpty(*in.SysID)
	}
	if in.Description != nil {
		sets["description"] = *in.Description
	}
	if in.Status != nil {
		sets["status"] = *in.Status
	}
	if in.UseStatus != nil {
		sets["use_status"] = *in.UseStatus
	}
	if in.Criticality != nil {
		sets["criticality"] = *in.Criticality
	}
	if len(in.Attributes) > 0 {
		sets["attributes"] = in.Attributes
	}
	if in.Location != nil {
		sets["location"] = *in.Location
	}
	if in.OwnerID != nil {
		sets["owner_id"] = nilIfEmpty(strings.TrimSpace(*in.OwnerID))
	}
	if in.SupportGroup != nil {
		sets["support_group"] = nilIfEmpty(*in.SupportGroup)
	}
	var upd repo.CI
	err = s.inTenant(ctx, func(ctx context.Context) error {
		var e error
		upd, e = s.repo(ctx).UpdateCI(ctx, a.TenantID, cur.ID, sets)
		if errors.Is(e, repo.ErrCIExists) {
			return fmt.Errorf("cmdb: name or sys_id already used: %w", ErrInvalid)
		}
		return e
	})
	return upd, notFound(err)
}

func (s *Service) Delete(ctx context.Context, ref string) error {
	a, err := actorFrom(ctx)
	if err != nil {
		return err
	}
	if err := authz.Require(ctx, authz.CMDBWrite); err != nil {
		return err
	}
	cur, err := s.repo(ctx).GetCI(ctx, a.TenantID, ref)
	if err != nil {
		return notFound(err)
	}
	err = s.inTenant(ctx, func(ctx context.Context) error {
		return s.repo(ctx).DeleteCI(ctx, a.TenantID, cur.ID)
	})
	return notFound(err)
}

// Merge folds one CI into another — the duplicate-merge tool.
func (s *Service) Merge(ctx context.Context, fromRef, intoRef string) error {
	a, err := actorFrom(ctx)
	if err != nil {
		return err
	}
	if err := authz.Require(ctx, authz.CMDBWrite); err != nil {
		return err
	}
	r := s.repo(ctx)
	from, err := r.GetCI(ctx, a.TenantID, fromRef)
	if err != nil {
		return notFound(err)
	}
	into, err := r.GetCI(ctx, a.TenantID, intoRef)
	if err != nil {
		return notFound(err)
	}
	if from.ID == into.ID {
		return fmt.Errorf("cmdb: cannot merge a CI into itself: %w", ErrInvalid)
	}
	return db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		rq := repo.NewCMDB(q)
		// Pin both rows before re-checking them, always in the same
		// (id-ascending) order so two opposite-direction merges serialize
		// into a loser instead of a deadlock. Measured unlocked: A→B || B→A
		// both returned success and physically deleted BOTH CIs — each
		// merge's target had become the other's tombstoned source.
		first, second := from.ID, into.ID
		if second < first {
			first, second = second, first
		}
		if err := rq.LockCI(ctx, a.TenantID, first); err != nil {
			return err
		}
		if err := rq.LockCI(ctx, a.TenantID, second); err != nil {
			return err
		}
		if _, err := rq.GetCI(ctx, a.TenantID, from.ID); err != nil {
			return notFound(err) // a racing merge already consumed it
		}
		if _, err := rq.GetCI(ctx, a.TenantID, into.ID); err != nil {
			return notFound(err)
		}
		if err := rq.MergeCI(ctx, a.TenantID, from.ID, into.ID); err != nil {
			if errors.Is(err, repo.ErrCICycle) {
				return fmt.Errorf("cmdb: merge would create a cycle: %w", ErrCycle)
			}
			return err
		}
		return nil
	})
}

func validateCIFields(in CIInput) error {
	if in.Status != nil && !oneOf(*in.Status, ciStatuses) {
		return fmt.Errorf("cmdb: status must be one of %s: %w", strings.Join(ciStatuses, "|"), ErrInvalid)
	}
	if in.UseStatus != nil && !oneOf(*in.UseStatus, []string{"live", "pre-production", "retired"}) {
		return fmt.Errorf("cmdb: use_status invalid: %w", ErrInvalid)
	}
	if in.Criticality != nil && !oneOf(*in.Criticality, criticals) {
		return fmt.Errorf("cmdb: criticality must be one of %s: %w", strings.Join(criticals, "|"), ErrInvalid)
	}
	if len(in.Attributes) > 0 && !json.Valid(in.Attributes) {
		return fmt.Errorf("cmdb: attributes must be valid JSON: %w", ErrInvalid)
	}
	if in.OwnerID != nil {
		if err := parseUUIDRef(*in.OwnerID, "owner_id"); err != nil {
			return err
		}
	}
	return nil
}

// --- relationships + impact -----------------------------------------------------------

// RelationshipInput names both ends by id, name, or sys_id.
type RelationshipInput struct {
	Source   string `json:"source"`
	Target   string `json:"target"`
	Relation string `json:"relation"`
	Notes    string `json:"notes,omitempty"`
}

func (s *Service) Relationships(ctx context.Context, ref string) ([]repo.CIRelation, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := authz.Require(ctx, authz.CMDBRead); err != nil {
		return nil, err
	}
	ci, err := s.repo(ctx).GetCI(ctx, a.TenantID, ref)
	if err != nil {
		return nil, notFound(err)
	}
	return s.repo(ctx).ListCIRelationships(ctx, a.TenantID, ci.ID)
}

func (s *Service) AddRelationship(ctx context.Context, in RelationshipInput) (string, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return "", err
	}
	if err := authz.Require(ctx, authz.CMDBWrite); err != nil {
		return "", err
	}
	if !oneOf(in.Relation, relations) {
		return "", fmt.Errorf("cmdb: relation must be one of %s: %w", strings.Join(relations, "|"), ErrInvalid)
	}
	var id string
	err = s.inTenant(ctx, func(ctx context.Context) error {
		r := s.repo(ctx)
		src, err := r.GetCI(ctx, a.TenantID, in.Source)
		if err != nil {
			return fmt.Errorf("cmdb: source %q: %w", in.Source, ErrNotFound)
		}
		tgt, err := r.GetCI(ctx, a.TenantID, in.Target)
		if err != nil {
			return fmt.Errorf("cmdb: target %q: %w", in.Target, ErrNotFound)
		}
		if src.ID == tgt.ID {
			return fmt.Errorf("cmdb: a CI cannot relate to itself: %w", ErrInvalid)
		}
		if hardSet[in.Relation] {
			loop, err := r.CISPathExists(ctx, a.TenantID, tgt.ID, src.ID)
			if err != nil {
				return err
			}
			if loop {
				return fmt.Errorf("cmdb: %s already (transitively) depends on %s: %w", tgt.Name, src.Name, ErrCycle)
			}
		}
		id, err = r.CreateRelationship(ctx, a.TenantID, src.ID, tgt.ID, in.Relation, in.Notes)
		return err
	})
	return id, err
}

func (s *Service) DeleteRelationship(ctx context.Context, id string) error {
	a, err := actorFrom(ctx)
	if err != nil {
		return err
	}
	if err := authz.Require(ctx, authz.CMDBWrite); err != nil {
		return err
	}
	if err := ensureIDShape(id, repo.ErrRelNotFound); err != nil {
		return err
	}
	err = s.inTenant(ctx, func(ctx context.Context) error {
		return s.repo(ctx).DeleteRelationship(ctx, a.TenantID, id)
	})
	return notFound(err)
}

// Impact answers "what breaks if this CI dies" (direction=impacts),
// "what does it need" (dependencies), or the full map (both).
func (s *Service) Impact(ctx context.Context, ref, direction string, depth int) ([]repo.ImpactRow, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := authz.Require(ctx, authz.CMDBRead); err != nil {
		return nil, err
	}
	switch direction {
	case "", repo.ImpactImpacts, repo.ImpactDependencies, repo.ImpactBoth:
	default:
		return nil, fmt.Errorf("cmdb: direction must be impacts|dependencies|both: %w", ErrInvalid)
	}
	ci, err := s.repo(ctx).GetCI(ctx, a.TenantID, ref)
	if err != nil {
		return nil, notFound(err)
	}
	rows, err := s.repo(ctx).Impact(ctx, a.TenantID, ci.ID, orStr2(direction, repo.ImpactImpacts), depth)
	if err != nil {
		return nil, err
	}
	rows = dedupeImpact(rows)
	for i := range rows {
		if rows[i].Hard {
			rows[i].Breaks = "breaks"
		} else {
			rows[i].Breaks = "degraded"
		}
	}
	return rows, nil
}

// dedupeImpact keeps one row per CI: diamond graphs reach a CI along several
// paths. The shortest distance wins, and at equal distance a hard ("breaks")
// path beats a soft one. First-seen order is kept.
func dedupeImpact(rows []repo.ImpactRow) []repo.ImpactRow {
	idx := make(map[string]int, len(rows))
	out := make([]repo.ImpactRow, 0, len(rows))
	for _, r := range rows {
		i, seen := idx[r.ID]
		if !seen {
			idx[r.ID] = len(out)
			out = append(out, r)
			continue
		}
		cur := out[i]
		if r.Depth < cur.Depth || (r.Depth == cur.Depth && r.Hard && !cur.Hard) {
			out[i] = r
		}
	}
	return out
}

// Graph returns the bounded full map for the web graph and the service_map tool.
func (s *Service) Graph(ctx context.Context) (map[string]any, error) {
	cis, rels, svcs, err := s.GraphParts(ctx)
	if err != nil {
		return nil, err
	}
	return map[string]any{"cis": cis, "relationships": rels, "services": svcs}, nil
}

// GraphParts is the same data typed, so the MCP boundary can build schema-safe
// views instead of embedding raw-JSON structs.
func (s *Service) GraphParts(ctx context.Context) ([]repo.CI, []repo.CIRelation, []repo.BusinessService, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	if err := authz.Require(ctx, authz.CMDBRead); err != nil {
		return nil, nil, nil, err
	}
	cis, rels, err := s.repo(ctx).GraphMap(ctx, a.TenantID)
	if err != nil {
		return nil, nil, nil, err
	}
	svcs, err := s.repo(ctx).ListBusinessServices(ctx, a.TenantID)
	if err != nil {
		return nil, nil, nil, err
	}
	return cis, rels, svcs, nil
}

// --- business services ------------------------------------------------------------------

// ServiceInput references its CI and SLA policy by name.
type ServiceInput struct {
	Description  string  `json:"description,omitempty"`
	CI           string  `json:"ci"`
	Criticality  string  `json:"criticality,omitempty"`
	OwnerID      *string `json:"owner_id,omitempty"`
	SLAPolicy    string  `json:"sla_policy,omitempty"`
	HealthStatus string  `json:"health_status,omitempty"`
	StatusNote   string  `json:"status_note,omitempty"`
	IsActive     *bool   `json:"is_active,omitempty"`
}

func (s *Service) ListServices(ctx context.Context) ([]repo.BusinessService, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := authz.Require(ctx, authz.CMDBRead); err != nil {
		return nil, err
	}
	return s.repo(ctx).ListBusinessServices(ctx, a.TenantID)
}

func (s *Service) UpsertService(ctx context.Context, name string, in ServiceInput) (string, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return "", err
	}
	if err := authz.Require(ctx, authz.CMDBWrite); err != nil {
		return "", err
	}
	name = strings.TrimSpace(name)
	if len(name) < 2 {
		return "", fmt.Errorf("cmdb: service name too short: %w", ErrInvalid)
	}
	if in.CI == "" {
		return "", fmt.Errorf("cmdb: service needs a ci: %w", ErrInvalid)
	}
	if in.Criticality != "" && !oneOf(in.Criticality, criticals) {
		return "", fmt.Errorf("cmdb: criticality invalid: %w", ErrInvalid)
	}
	health := strings.ToLower(strings.TrimSpace(orStr2(in.HealthStatus, "operational")))
	if !oneOf(health, []string{"operational", "degraded", "major_outage", "maintenance"}) {
		return "", fmt.Errorf("cmdb: health_status must be operational|degraded|major_outage|maintenance: %w", ErrInvalid)
	}
	if in.OwnerID != nil {
		if err := parseUUIDRef(*in.OwnerID, "owner_id"); err != nil {
			return "", err
		}
	}
	var id string
	err = s.inTenant(ctx, func(ctx context.Context) error {
		r := s.repo(ctx)
		ci, err := r.GetCI(ctx, a.TenantID, in.CI)
		if err != nil {
			return fmt.Errorf("cmdb: unknown ci %q: %w", in.CI, ErrInvalid)
		}
		var slaID *string
		if strings.TrimSpace(in.SLAPolicy) != "" {
			pol, err := repo.NewSLA(db.QuerierFrom(ctx, s.pool)).GetPolicyByName(ctx, a.TenantID, in.SLAPolicy)
			if err != nil {
				return fmt.Errorf("cmdb: unknown sla policy %q: %w", in.SLAPolicy, ErrInvalid)
			}
			slaID = &pol.ID
		}
		active := true
		if in.IsActive != nil {
			active = *in.IsActive
		}
		crit := orStr2(in.Criticality, "unknown")
		id, err = r.UpsertBusinessService(ctx, a.TenantID, repo.BusinessService{
			Name: name, Description: in.Description, CIID: ci.ID, Criticality: crit,
			OwnerID: uuidPtr(in.OwnerID), HealthStatus: health, StatusNote: strings.TrimSpace(in.StatusNote),
			IsActive: active,
		}, slaID)
		return err
	})
	return id, err
}

func (s *Service) DeleteService(ctx context.Context, id string) error {
	a, err := actorFrom(ctx)
	if err != nil {
		return err
	}
	if err := authz.Require(ctx, authz.CMDBWrite); err != nil {
		return err
	}
	if err := ensureIDShape(id, repo.ErrSvcNotFound); err != nil {
		return err
	}
	err = s.inTenant(ctx, func(ctx context.Context) error {
		return s.repo(ctx).DeleteBusinessService(ctx, a.TenantID, id)
	})
	return notFound(err)
}

// --- maintenance windows -------------------------------------------------------------------

// WindowInput carries ISO-8601 times and CI refs by name/id/sys_id.
type WindowInput struct {
	Description string    `json:"description,omitempty"`
	Kind        string    `json:"kind,omitempty"`
	StartAt     time.Time `json:"start_at"`
	EndAt       time.Time `json:"end_at"`
	CIs         []string  `json:"ci_ids,omitempty"`
}

func (s *Service) ListWindows(ctx context.Context) ([]repo.MaintenanceWindow, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := authz.Require(ctx, authz.CMDBRead); err != nil {
		return nil, err
	}
	return s.repo(ctx).ListMaintenanceWindows(ctx, a.TenantID)
}

func (s *Service) UpsertWindow(ctx context.Context, name string, in WindowInput) (string, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return "", err
	}
	if err := authz.Require(ctx, authz.CMDBWrite); err != nil {
		return "", err
	}
	name = strings.TrimSpace(name)
	if len(name) < 2 {
		return "", fmt.Errorf("cmdb: window name too short: %w", ErrInvalid)
	}
	if !in.EndAt.After(in.StartAt) {
		return "", fmt.Errorf("cmdb: window end must be after start: %w", ErrInvalid)
	}
	kind := orStr2(in.Kind, "planned")
	if kind != "planned" && kind != "emergency" {
		return "", fmt.Errorf("cmdb: window kind must be planned|emergency: %w", ErrInvalid)
	}
	var id string
	err = s.inTenant(ctx, func(ctx context.Context) error {
		r := s.repo(ctx)
		ids := []string{}
		for _, ref := range in.CIs {
			ci, err := r.GetCI(ctx, a.TenantID, ref)
			if err != nil {
				return fmt.Errorf("cmdb: unknown ci %q: %w", ref, ErrInvalid)
			}
			ids = append(ids, ci.ID)
		}
		var e error
		id, e = r.UpsertMaintenanceWindow(ctx, a.TenantID, repo.MaintenanceWindow{
			Name: name, Description: in.Description, Kind: kind,
			StartAt: in.StartAt, EndAt: in.EndAt, CIIDs: ids,
		})
		return e
	})
	return id, err
}

func (s *Service) DeleteWindow(ctx context.Context, id string) error {
	a, err := actorFrom(ctx)
	if err != nil {
		return err
	}
	if err := authz.Require(ctx, authz.CMDBWrite); err != nil {
		return err
	}
	if err := ensureIDShape(id, repo.ErrWindowNotFound); err != nil {
		return err
	}
	err = s.inTenant(ctx, func(ctx context.Context) error {
		return s.repo(ctx).DeleteMaintenanceWindow(ctx, a.TenantID, id)
	})
	return notFound(err)
}

// ActiveWindows answers "what maintenance shadows this CI right now?" —
// including windows scoped on anything the CI depends on.
func (s *Service) ActiveWindows(ctx context.Context, ref string) ([]repo.MaintenanceWindow, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := authz.Require(ctx, authz.CMDBRead); err != nil {
		return nil, err
	}
	ci, err := s.repo(ctx).GetCI(ctx, a.TenantID, ref)
	if err != nil {
		return nil, notFound(err)
	}
	return s.repo(ctx).ActiveWindowsForCI(ctx, a.TenantID, ci.ID)
}

// --- assets / contracts / licenses -------------------------------------------------------------

// AssetInput is the write shape for an asset (upsert by asset_tag).
type AssetInput struct {
	Name           string          `json:"name"`
	Class          string          `json:"class,omitempty"`
	SerialNumber   string          `json:"serial_number,omitempty"`
	Model          string          `json:"model,omitempty"`
	Vendor         string          `json:"vendor,omitempty"`
	Status         string          `json:"status,omitempty"`
	CI             string          `json:"ci,omitempty"`
	AssignedTo     string          `json:"assigned_to,omitempty"`
	Location       string          `json:"location,omitempty"`
	CostCenter     string          `json:"cost_center,omitempty"`
	PurchaseDate   *time.Time      `json:"purchase_date,omitempty"`
	WarrantyExpiry *time.Time      `json:"warranty_expiry,omitempty"`
	Cost           float64         `json:"cost,omitempty"`
	Depreciation   json.RawMessage `json:"depreciation,omitempty"`
	Contract       string          `json:"contract,omitempty"`
	Notes          string          `json:"notes,omitempty"`
}

func (s *Service) SearchAssets(ctx context.Context, q, status, class string, limit, offset int) ([]repo.Asset, int, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, 0, err
	}
	if err := authz.Require(ctx, authz.CMDBRead); err != nil {
		return nil, 0, err
	}
	return s.repo(ctx).SearchAssets(ctx, a.TenantID, q, status, class, limit, offset)
}

func (s *Service) UpsertAsset(ctx context.Context, tag string, in AssetInput) (string, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return "", err
	}
	if err := authz.Require(ctx, authz.CMDBWrite); err != nil {
		return "", err
	}
	tag = strings.TrimSpace(tag)
	if len(tag) < 2 || strings.TrimSpace(in.Name) == "" {
		return "", fmt.Errorf("cmdb: asset_tag and name required: %w", ErrInvalid)
	}
	if in.Status != "" && !oneOf(in.Status, assetStates) {
		return "", fmt.Errorf("cmdb: asset status must be one of %s: %w", strings.Join(assetStates, "|"), ErrInvalid)
	}
	class := orStr2(in.Class, "hardware")
	if !oneOf(class, []string{"hardware", "software", "network", "cloud", "furniture", "other"}) {
		return "", fmt.Errorf("cmdb: asset class invalid: %w", ErrInvalid)
	}
	var id string
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewCMDB(q)
		a2 := repo.Asset{
			AssetTag: tag, Name: in.Name, Class: class, SerialNumber: in.SerialNumber,
			Model: in.Model, Vendor: in.Vendor, Status: orStr2(in.Status, "procured"), Location: in.Location,
			CostCenter: in.CostCenter, PurchaseDate: in.PurchaseDate, WarrantyExpiry: in.WarrantyExpiry,
			Cost: in.Cost, Depreciation: in.Depreciation, Notes: in.Notes,
		}
		// Routine metadata edits omit custody fields; blank means "unchanged"
		// for an existing asset so an edit cannot silently wipe who holds it.
		existing, gerr := r.LockAsset(ctx, a.TenantID, tag)
		switch {
		case gerr == nil:
			if in.Status == "" {
				a2.Status = existing.Status
			}
			a2.AssignedTo, a2.CIID, a2.ContractID = existing.AssignedTo, existing.CIID, existing.ContractID
		case !errors.Is(gerr, repo.ErrAssetNotFound):
			return gerr
		}
		if strings.TrimSpace(in.AssignedTo) != "" {
			uid, uerr := r.ResolveTenantUser(ctx, a.TenantID, in.AssignedTo)
			if uerr != nil {
				return fmt.Errorf("cmdb: assigned_to user %q is not an active member of this tenant: %w", in.AssignedTo, ErrInvalid)
			}
			a2.AssignedTo = uid
		}
		if in.CI != "" {
			ci, err := r.GetCI(ctx, a.TenantID, in.CI)
			if err != nil {
				return fmt.Errorf("cmdb: unknown ci %q: %w", in.CI, ErrInvalid)
			}
			a2.CIID = ci.ID
		}
		if in.Contract != "" {
			contracts, err := r.ListContracts(ctx, a.TenantID)
			if err != nil {
				return err
			}
			found := false
			for _, c := range contracts {
				if strings.EqualFold(c.Number, in.Contract) {
					a2.ContractID = c.ID
					found = true
					break
				}
			}
			if !found {
				return fmt.Errorf("cmdb: unknown contract %q: %w", in.Contract, ErrInvalid)
			}
		}
		var uerr error
		id, uerr = r.UpsertAsset(ctx, a.TenantID, a2)
		if errors.Is(uerr, repo.ErrCIExists) {
			return fmt.Errorf("cmdb: dangling ci or contract reference: %w", ErrInvalid)
		}
		return uerr
	})
	return id, err
}

func (s *Service) DeleteAsset(ctx context.Context, id string) error {
	a, err := actorFrom(ctx)
	if err != nil {
		return err
	}
	if err := authz.Require(ctx, authz.CMDBWrite); err != nil {
		return err
	}
	if err := ensureIDShape(id, repo.ErrAssetNotFound); err != nil {
		return err
	}
	err = s.inTenant(ctx, func(ctx context.Context) error {
		return s.repo(ctx).DeleteAsset(ctx, a.TenantID, id)
	})
	return notFound(err)
}

// AssetCheckoutInput is the payload for checking out an asset to a user.
type AssetCheckoutInput struct {
	User      string `json:"user"`                // user id or email in tenant
	Condition string `json:"condition,omitempty"` // e.g. "good", "new"
	Note      string `json:"note,omitempty"`
}

// AssetCheckinInput is the payload for checking an asset back into inventory.
type AssetCheckinInput struct {
	Status    string `json:"status,omitempty"`    // procured|in_maintenance|retired (defaults to procured)
	Condition string `json:"condition,omitempty"` // e.g. "good", "damaged"
	Note      string `json:"note,omitempty"`
}

// CheckoutAsset assigns an asset to a validated tenant member, transitions status to deployed,
// and writes an immutable custody log entry.
func (s *Service) CheckoutAsset(ctx context.Context, idOrTag string, in AssetCheckoutInput) (repo.AssetCustodyEvent, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return repo.AssetCustodyEvent{}, err
	}
	if err := authz.Require(ctx, authz.CMDBWrite); err != nil {
		return repo.AssetCustodyEvent{}, err
	}
	if strings.TrimSpace(in.User) == "" {
		return repo.AssetCustodyEvent{}, fmt.Errorf("cmdb: checkout user is required: %w", ErrInvalid)
	}
	var ev repo.AssetCustodyEvent
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewCMDB(q)
		asset, gerr := r.LockAsset(ctx, a.TenantID, strings.TrimSpace(idOrTag))
		if gerr != nil {
			return gerr
		}
		switch {
		case asset.Status == "retired":
			return fmt.Errorf("cmdb: asset %s is retired and cannot be checked out: %w", asset.AssetTag, ErrInvalid)
		case asset.Status == "deployed" && asset.AssignedTo != "":
			return fmt.Errorf("cmdb: asset %s is already checked out; check it in first: %w", asset.AssetTag, ErrInvalid)
		}
		uid, uerr := r.ResolveTenantUser(ctx, a.TenantID, in.User)
		if uerr != nil {
			return fmt.Errorf("cmdb: checkout user %q is not an active member of this tenant: %w", in.User, ErrInvalid)
		}
		var cerr error
		ev, cerr = r.RecordAssetCustody(ctx, a.TenantID, asset.ID, "checkout", uid, a.UserID, "deployed",
			strings.TrimSpace(in.Condition), strings.TrimSpace(in.Note))
		return cerr
	})
	return ev, notFound(err)
}

// CheckinAsset clears assigned_to on an asset, sets status (default "procured"), and records
// the check-in custody event.
func (s *Service) CheckinAsset(ctx context.Context, idOrTag string, in AssetCheckinInput) (repo.AssetCustodyEvent, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return repo.AssetCustodyEvent{}, err
	}
	if err := authz.Require(ctx, authz.CMDBWrite); err != nil {
		return repo.AssetCustodyEvent{}, err
	}
	st := strings.ToLower(strings.TrimSpace(orStr2(in.Status, "procured")))
	if !oneOf(st, assetStates) || st == "deployed" {
		return repo.AssetCustodyEvent{}, fmt.Errorf("cmdb: checkin status must be procured|in_maintenance|retired: %w", ErrInvalid)
	}
	action := "checkin"
	if st == "in_maintenance" {
		action = "repair"
	} else if st == "retired" {
		action = "retire"
	}
	var ev repo.AssetCustodyEvent
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewCMDB(q)
		asset, gerr := r.LockAsset(ctx, a.TenantID, strings.TrimSpace(idOrTag))
		if gerr != nil {
			return gerr
		}
		if asset.Status != "deployed" {
			return fmt.Errorf("cmdb: asset %s is %s, not checked out: %w", asset.AssetTag, asset.Status, ErrInvalid)
		}
		var cerr error
		ev, cerr = r.RecordAssetReturn(ctx, a.TenantID, asset.ID, action, asset.AssignedTo, a.UserID, st,
			strings.TrimSpace(in.Condition), strings.TrimSpace(in.Note))
		return cerr
	})
	return ev, notFound(err)
}

// ListAssetCustody returns the custody ledger for an asset.
func (s *Service) ListAssetCustody(ctx context.Context, idOrTag string) ([]repo.AssetCustodyEvent, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := authz.Require(ctx, authz.CMDBRead); err != nil {
		return nil, err
	}
	r := s.repo(ctx)
	asset, err := r.GetAsset(ctx, a.TenantID, strings.TrimSpace(idOrTag))
	if err != nil {
		return nil, notFound(err)
	}
	return r.ListAssetCustody(ctx, a.TenantID, asset.ID)
}

func (s *Service) ListContracts(ctx context.Context) ([]repo.Contract, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := authz.Require(ctx, authz.CMDBRead); err != nil {
		return nil, err
	}
	return s.repo(ctx).ListContracts(ctx, a.TenantID)
}

// ContractInput is the JSON write shape; dates are YYYY-MM-DD strings.
type ContractInput struct {
	Title     string  `json:"title"`
	Vendor    string  `json:"vendor"`
	Kind      string  `json:"kind"`
	StartDate string  `json:"start_date,omitempty"`
	EndDate   string  `json:"end_date,omitempty"`
	Value     float64 `json:"value"`
	AutoRenew bool    `json:"auto_renew"`
	OwnerID   string  `json:"owner_id,omitempty"`
	Notes     string  `json:"notes,omitempty"`
}

// parseContractDate parses the wire date format; empty means NULL.
func parseContractDate(v string) (*time.Time, error) {
	if strings.TrimSpace(v) == "" {
		return nil, nil
	}
	t, err := time.Parse("2006-01-02", v)
	if err != nil {
		return nil, fmt.Errorf("cmdb: date %q must be YYYY-MM-DD: %w", v, ErrInvalid)
	}
	return &t, nil
}

func (s *Service) UpsertContract(ctx context.Context, number string, in ContractInput) (string, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return "", err
	}
	if err := authz.Require(ctx, authz.CMDBWrite); err != nil {
		return "", err
	}
	number = strings.TrimSpace(number)
	if len(number) < 2 || strings.TrimSpace(in.Title) == "" {
		return "", fmt.Errorf("cmdb: contract number and title required: %w", ErrInvalid)
	}
	start, err := parseContractDate(in.StartDate)
	if err != nil {
		return "", err
	}
	end, err := parseContractDate(in.EndDate)
	if err != nil {
		return "", err
	}
	if start != nil && end != nil && end.Before(*start) {
		return "", fmt.Errorf("cmdb: contract end before start: %w", ErrInvalid)
	}
	kind := orStr2(in.Kind, "support")
	if !oneOf(kind, []string{"support", "license", "lease", "service"}) {
		return "", fmt.Errorf("cmdb: contract kind must be support|license|lease|service: %w", ErrInvalid)
	}
	if err := parseUUIDRef(in.OwnerID, "owner_id"); err != nil {
		return "", err
	}
	var owner *string
	if strings.TrimSpace(in.OwnerID) != "" {
		owner = &in.OwnerID
	}
	var id string
	err = s.inTenant(ctx, func(ctx context.Context) error {
		var e error
		id, e = s.repo(ctx).UpsertContract(ctx, a.TenantID, repo.Contract{
			Number: number, Title: in.Title, Vendor: in.Vendor, Kind: kind,
			StartDate: start, EndDate: end, Value: in.Value, AutoRenew: in.AutoRenew,
			OwnerID: owner, Notes: in.Notes,
		})
		return e
	})
	return id, err
}

func (s *Service) DeleteContract(ctx context.Context, id string) error {
	a, err := actorFrom(ctx)
	if err != nil {
		return err
	}
	if err := authz.Require(ctx, authz.CMDBWrite); err != nil {
		return err
	}
	if err := ensureIDShape(id, repo.ErrContractNotFound); err != nil {
		return err
	}
	err = s.inTenant(ctx, func(ctx context.Context) error {
		return s.repo(ctx).DeleteContract(ctx, a.TenantID, id)
	})
	return notFound(err)
}

func (s *Service) ListLicenses(ctx context.Context) ([]repo.License, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := authz.Require(ctx, authz.CMDBRead); err != nil {
		return nil, err
	}
	return s.repo(ctx).ListLicenses(ctx, a.TenantID)
}

// LicenseInput is the JSON write shape for a license; expiry is YYYY-MM-DD.
type LicenseInput struct {
	Publisher  string  `json:"publisher,omitempty"`
	PartNumber string  `json:"part_number,omitempty"`
	Kind       string  `json:"kind,omitempty"`
	Seats      int     `json:"seats"`
	UsedSeats  int     `json:"used_seats"`
	ExpiryDate string  `json:"expiry_date,omitempty"`
	Cost       float64 `json:"cost"`
	Contract   string  `json:"contract,omitempty"`
	Notes      string  `json:"notes,omitempty"`
}

func (s *Service) UpsertLicense(ctx context.Context, name string, in LicenseInput) (string, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return "", err
	}
	if err := authz.Require(ctx, authz.CMDBWrite); err != nil {
		return "", err
	}
	name = strings.TrimSpace(name)
	if len(name) < 2 {
		return "", fmt.Errorf("cmdb: license name too short: %w", ErrInvalid)
	}
	kind := orStr2(in.Kind, "per_device")
	if !oneOf(kind, []string{"per_user", "per_device", "per_core", "site"}) {
		return "", fmt.Errorf("cmdb: license kind must be per_user|per_device|per_core|site: %w", ErrInvalid)
	}
	seats := in.Seats
	if seats <= 0 {
		seats = 1
	}
	if in.UsedSeats > seats {
		return "", fmt.Errorf("cmdb: used_seats exceeds seats: %w", ErrInvalid)
	}
	expiry, err := parseContractDate(in.ExpiryDate)
	if err != nil {
		return "", err
	}
	var contractID *string
	if strings.TrimSpace(in.Contract) != "" {
		contracts, err := s.repo(ctx).ListContracts(ctx, a.TenantID)
		if err != nil {
			return "", err
		}
		found := false
		for _, c := range contracts {
			if strings.EqualFold(c.Number, in.Contract) {
				contractID = &c.ID
				found = true
				break
			}
		}
		if !found {
			return "", fmt.Errorf("cmdb: unknown contract %q: %w", in.Contract, ErrInvalid)
		}
	}
	var id string
	err = s.inTenant(ctx, func(ctx context.Context) error {
		var e error
		id, e = s.repo(ctx).UpsertLicense(ctx, a.TenantID, repo.License{
			Name: name, Publisher: in.Publisher, PartNumber: in.PartNumber, Kind: kind,
			Seats: seats, UsedSeats: in.UsedSeats, ExpiryDate: expiry, Cost: in.Cost,
			ContractID: deref(contractID), Notes: in.Notes,
		})
		return e
	})
	return id, err
}

func (s *Service) DeleteLicense(ctx context.Context, id string) error {
	a, err := actorFrom(ctx)
	if err != nil {
		return err
	}
	if err := authz.Require(ctx, authz.CMDBWrite); err != nil {
		return err
	}
	if err := ensureIDShape(id, repo.ErrLicenseNotFound); err != nil {
		return err
	}
	err = s.inTenant(ctx, func(ctx context.Context) error {
		return s.repo(ctx).DeleteLicense(ctx, a.TenantID, id)
	})
	return notFound(err)
}

// --- discovery -----------------------------------------------------------------------------

// InventoryItem is one agent-reported row. Type may name a ci_type; class is
// the fallback bucket.
type InventoryItem struct {
	SysID        string          `json:"sys_id"`
	Name         string          `json:"name"`
	Type         string          `json:"type,omitempty"`
	Class        string          `json:"class,omitempty"`
	Status       string          `json:"status,omitempty"`
	Criticality  string          `json:"criticality,omitempty"`
	Description  string          `json:"description,omitempty"`
	Attributes   json.RawMessage `json:"attributes,omitempty"`
	Location     string          `json:"location,omitempty"`
	SupportGroup string          `json:"support_group,omitempty"`
}

// InventoryReport is the batch result plus per-row errors — a bad row never
// sinks the batch.
type InventoryReport struct {
	Created int                 `json:"created"`
	Updated int                 `json:"updated"`
	Errors  []InventoryRowError `json:"errors"`
}

// InventoryRowError names a rejected item and why.
type InventoryRowError struct {
	SysID string `json:"sys_id"`
	Error string `json:"error"`
}

// SubmitInventory upserts agent-reported CIs by sys_id. Needs cmdb:sync —
// a scope an ordinary helpdesk token will not carry.
func (s *Service) SubmitInventory(ctx context.Context, items []InventoryItem) (*InventoryReport, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := authz.Require(ctx, authz.CMDBSync); err != nil {
		return nil, err
	}
	if len(items) == 0 || len(items) > 500 {
		return nil, fmt.Errorf("cmdb: inventory batch must hold 1..500 items: %w", ErrInvalid)
	}
	r := s.repo(ctx)
	types, err := r.ListCITypes(ctx, a.TenantID)
	if err != nil {
		return nil, err
	}
	byName := map[string]repo.CIType{}
	byClass := map[string]repo.CIType{}
	for _, t := range types {
		byName[strings.ToLower(t.Name)] = t
		if _, ok := byClass[t.Class]; !ok {
			byClass[t.Class] = t
		}
	}
	rep := &InventoryReport{Errors: []InventoryRowError{}}
	for _, it := range items {
		sysID := strings.TrimSpace(it.SysID)
		if sysID == "" {
			rep.Errors = append(rep.Errors, InventoryRowError{SysID: it.SysID, Error: "sys_id is required"})
			continue
		}
		// Empty status, criticality, type, and name mean omitted. The upsert
		// keeps the stored values on conflict; inventing "operational" here
		// would resurrect a retired CI.
		status := strings.TrimSpace(it.Status)
		if status != "" && !oneOf(status, ciStatuses) {
			rep.Errors = append(rep.Errors, InventoryRowError{SysID: sysID, Error: "bad status"})
			continue
		}
		crit := strings.TrimSpace(it.Criticality)
		if crit != "" && !oneOf(crit, criticals) {
			rep.Errors = append(rep.Errors, InventoryRowError{SysID: sysID, Error: "bad criticality"})
			continue
		}
		explicitType := ""
		switch {
		case strings.TrimSpace(it.Type) != "":
			ct, ok := byName[strings.ToLower(strings.TrimSpace(it.Type))]
			if !ok {
				rep.Errors = append(rep.Errors, InventoryRowError{SysID: sysID, Error: "unknown ci type " + it.Type})
				continue
			}
			explicitType = ct.ID
		case strings.TrimSpace(it.Class) != "":
			ct, ok := byClass[strings.TrimSpace(it.Class)]
			if !ok {
				rep.Errors = append(rep.Errors, InventoryRowError{SysID: sysID, Error: "no ci type for class " + it.Class})
				continue
			}
			explicitType = ct.ID
		}
		fallbackType := ""
		if explicitType == "" {
			if ct := byName["server"]; ct.ID != "" {
				fallbackType = ct.ID
			} else if ct := byClass["hardware"]; ct.ID != "" {
				fallbackType = ct.ID
			}
		}
		ci := repo.CI{SysID: sysID, Name: strings.TrimSpace(it.Name), Description: it.Description,
			Status: status, UseStatus: "live", Criticality: crit, Attributes: it.Attributes,
			Location: it.Location, SupportGroup: it.SupportGroup}
		var inserted bool
		err := s.inTenant(ctx, func(ctx context.Context) error {
			var e error
			_, inserted, e = s.repo(ctx).UpsertCIDiscovery(ctx, a.TenantID, ci, explicitType, fallbackType)
			return e
		})
		if err != nil {
			msg := err.Error()
			if errors.Is(err, repo.ErrCIExists) {
				msg = "name already used by another sys_id"
			}
			rep.Errors = append(rep.Errors, InventoryRowError{SysID: it.SysID, Error: msg})
			continue
		}
		if inserted {
			rep.Created++
		} else {
			rep.Updated++
		}
	}
	return rep, nil
}

// Reconciliation lists discovered CIs that agents have not re-reported lately.
func (s *Service) Reconciliation(ctx context.Context, staleHours int) ([]repo.CI, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := authz.Require(ctx, authz.CMDBSync); err != nil {
		return nil, err
	}
	if staleHours <= 0 {
		staleHours = 48
	}
	return s.repo(ctx).StaleDiscovered(ctx, a.TenantID, time.Duration(staleHours)*time.Hour)
}

// --- ticket links -----------------------------------------------------------------------------

func (s *Service) TicketCIs(ctx context.Context, ticketRef string) ([]repo.CI, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := authz.Require(ctx, authz.TicketsRead); err != nil {
		return nil, err
	}
	tkt, err := repo.NewTickets(db.QuerierFrom(ctx, s.pool)).GetTicket(ctx, a.TenantID, ticketRef, "")
	if err != nil {
		return nil, notFound(err)
	}
	return s.repo(ctx).ListTicketCIs(ctx, a.TenantID, tkt.ID)
}

// LinkTicket binds a ticket to a CI (cmdb:write keeps this a staff action).
func (s *Service) LinkTicket(ctx context.Context, ticketRef, ciRef string) error {
	a, err := actorFrom(ctx)
	if err != nil {
		return err
	}
	if err := authz.Require(ctx, authz.CMDBWrite); err != nil {
		return err
	}
	tkt, err := repo.NewTickets(db.QuerierFrom(ctx, s.pool)).GetTicket(ctx, a.TenantID, ticketRef, "")
	if err != nil {
		return notFound(err)
	}
	ci, err := s.repo(ctx).GetCI(ctx, a.TenantID, ciRef)
	if err != nil {
		return notFound(err)
	}
	return s.inTenant(ctx, func(ctx context.Context) error {
		return s.repo(ctx).LinkTicketCI(ctx, a.TenantID, tkt.ID, ci.ID)
	})
}

func (s *Service) UnlinkTicket(ctx context.Context, ticketRef, ciRef string) error {
	a, err := actorFrom(ctx)
	if err != nil {
		return err
	}
	if err := authz.Require(ctx, authz.CMDBWrite); err != nil {
		return err
	}
	tkt, err := repo.NewTickets(db.QuerierFrom(ctx, s.pool)).GetTicket(ctx, a.TenantID, ticketRef, "")
	if err != nil {
		return notFound(err)
	}
	ci, err := s.repo(ctx).GetCI(ctx, a.TenantID, ciRef)
	if err != nil {
		return notFound(err)
	}
	return s.inTenant(ctx, func(ctx context.Context) error {
		return s.repo(ctx).UnlinkTicketCI(ctx, a.TenantID, tkt.ID, ci.ID)
	})
}

// CITickets shows the incident history hanging off a CI.
func (s *Service) CITickets(ctx context.Context, ciRef string) ([]struct {
	ID, Number, Title, Status, Priority string
}, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := authz.Require(ctx, authz.CMDBRead); err != nil {
		return nil, err
	}
	ci, err := s.repo(ctx).GetCI(ctx, a.TenantID, ciRef)
	if err != nil {
		return nil, notFound(err)
	}
	return s.repo(ctx).ListTicketsForCI(ctx, a.TenantID, ci.ID)
}

// --- helpers ------------------------------------------------------------------------------------

// ensureIDShape answers "no such row" for refs that cannot possibly match
// one: a junk (non-UUID) id met `$2::uuid` in SQL and surfaced the driver's
// 22P02 cast failure as a 500 — measured on DELETE service/window/type.
// Call after authz so existence never leaks to unauthorized actors.
func ensureIDShape(id string, sentinel error) error {
	if _, err := uuid.Parse(id); err != nil {
		return notFound(sentinel)
	}
	return nil
}

func notFound(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, repo.ErrCINotFound), errors.Is(err, repo.ErrCITypeNotFound),
		errors.Is(err, repo.ErrRelNotFound), errors.Is(err, repo.ErrSvcNotFound),
		errors.Is(err, repo.ErrAssetNotFound), errors.Is(err, repo.ErrContractNotFound),
		errors.Is(err, repo.ErrLicenseNotFound), errors.Is(err, repo.ErrWindowNotFound):
		return fmt.Errorf("%v: %w", err, ErrNotFound)
	default:
		return err
	}
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func orStr(s *string, def string) string {
	if s == nil || *s == "" {
		return def
	}
	return *s
}

func orStr2(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// uuidPtr drops a nil or blank id so an omitted owner is SQL NULL, not ”.
func uuidPtr(p *string) *string {
	if p == nil || strings.TrimSpace(*p) == "" {
		return nil
	}
	return p
}

// parseUUIDRef rejects a non-uuid before it reaches a ::uuid cast (22P02 / 500).
// Blank is omitted, not invalid.
func parseUUIDRef(id, field string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil
	}
	if _, err := uuid.Parse(id); err != nil {
		return fmt.Errorf("cmdb: %s must be a uuid: %w", field, ErrInvalid)
	}
	return nil
}
