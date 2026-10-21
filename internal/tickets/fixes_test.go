package tickets

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/tenant"
)

func TestQueueShowsUnassignedOnlyWithReadAll(t *testing.T) {
	requester := authz.GrantFor(tenant.Actor{Role: tenant.RoleRequester}, nil)
	if queueShowsUnassigned(requester) {
		t.Fatal("a tickets:read caller must not see the unassigned pile")
	}
	agent := authz.GrantFor(tenant.Actor{Role: tenant.RoleAgent}, nil)
	if !queueShowsUnassigned(agent) {
		t.Fatal("tickets:read_all should include the unassigned pile")
	}
	readonly := authz.GrantFor(tenant.Actor{Role: tenant.RoleReadonly}, nil)
	if !queueShowsUnassigned(readonly) {
		t.Fatal("readonly holds tickets:read_all and may browse unassigned")
	}
}

func TestRedactInternalTimelineBlanksNoteBody(t *testing.T) {
	secret := "do not show this workaround"
	acts := []repo.Activity{
		{Action: "commented", Field: "internal", NewValue: secret},
		{Action: "commented", Field: "public", NewValue: "we replied"},
		{Action: "updated", Field: "internal", NewValue: "not a comment"},
	}
	got := redactInternalTimeline(acts, false)
	if got[0].NewValue != "" {
		t.Fatalf("internal new_value = %q", got[0].NewValue)
	}
	if strings.Contains(got[0].NewValue, secret) {
		t.Fatal("internal note leaked")
	}
	if got[1].NewValue != "we replied" {
		t.Fatalf("public new_value = %q", got[1].NewValue)
	}
	if got[2].NewValue != "not a comment" {
		t.Fatalf("non-comment field internal was blanked: %q", got[2].NewValue)
	}
	if acts[0].NewValue != secret {
		t.Fatal("redaction mutated the stored row")
	}
	staff := redactInternalTimeline(acts, true)
	if staff[0].NewValue != secret {
		t.Fatalf("staff should see the note, got %q", staff[0].NewValue)
	}
}

func TestTerminalStatusCategory(t *testing.T) {
	for _, cat := range []string{"resolved", "closed", "canceled"} {
		if !terminalStatusCategory(cat) {
			t.Errorf("%s should be terminal", cat)
		}
	}
	for _, cat := range []string{"open", "pending", "", "awaiting_approval"} {
		if terminalStatusCategory(cat) {
			t.Errorf("%s is not a terminal category", cat)
		}
	}
}

func TestTransitionFieldsAssigneeAndCustom(t *testing.T) {
	p, err := transitionFields(map[string]any{
		"assignee_id": "",
		"custom":      map[string]any{"resolution_code": "fully_resolved"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !p.assigneeSet || p.assignee != "" {
		t.Fatalf("empty assignee = %+v", p)
	}
	if _, ok := p.cols["assignee_id"]; ok {
		t.Fatal("assignee must not be written before the permission check")
	}
	if _, ok := p.cols["custom_fields"]; ok {
		t.Fatal("custom must not replace the custom_fields column")
	}
	if !p.hasCustom || p.custom["resolution_code"] != "fully_resolved" {
		t.Fatalf("custom patch = %+v", p.custom)
	}

	for _, v := range []any{12, float64(7), nil, true} {
		if _, err := transitionFields(map[string]any{"assignee_id": v}); !errors.Is(err, ErrInvalid) {
			t.Errorf("assignee %T (%v) should be invalid, got %v", v, v, err)
		}
	}
}

func TestMergeTicketCustomKeepsUntouchedKeys(t *testing.T) {
	fields := []repo.FieldDef{
		{Key: "site", Label: "Site", Kind: "text"},
		{Key: "resolution_code", Label: "Resolution code", Kind: "text"},
	}
	got, err := mergeTicketCustom(fields, json.RawMessage(`{"site":"emea"}`), map[string]any{
		"resolution_code": "fully_resolved",
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(got, &m); err != nil {
		t.Fatal(err)
	}
	if m["site"] != "emea" || m["resolution_code"] != "fully_resolved" {
		t.Fatalf("merged custom = %s", got)
	}
	// service_request resolve requires custom.resolution_code, which the field
	// catalog does not define. The edge may store it; a random key may not.
	onlySite := []repo.FieldDef{{Key: "site", Label: "Site", Kind: "text"}}
	kept, err := mergeTicketCustom(onlySite, json.RawMessage(`{"site":"emea"}`), map[string]any{
		"resolution_code": "fully_resolved",
	}, []string{"custom.resolution_code"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(kept), "fully_resolved") || !strings.Contains(string(kept), "emea") {
		t.Fatalf("required undefined key was dropped: %s", kept)
	}
	if _, err := mergeTicketCustom(fields, nil, map[string]any{"not_a_field": "x"}, nil); err == nil {
		t.Fatal("unknown custom key must be rejected when it is not required by the edge")
	}
}

func TestMyQueueHidesUnassignedFromOwnOnly(t *testing.T) {
	e := newEnv(t)
	agent := e.as("agent")
	req := e.as("requester")
	e.create(agent, CreateInput{Title: "sitting in the pile"})
	mine := e.create(req, CreateInput{Title: "my request"})

	q, err := e.svc.MyQueue(req, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(q.Unassigned) != 0 {
		t.Fatalf("own-only queue leaked unassigned tickets: %+v", q.Unassigned)
	}
	if len(q.Requested) != 1 || q.Requested[0].ID != mine.ID {
		t.Fatalf("requested bucket = %+v", q.Requested)
	}
}

func TestTimelineBlanksInternalCommentBody(t *testing.T) {
	e := newEnv(t)
	agent := e.as("agent")
	req := e.as("requester")
	tkt := e.create(req, CreateInput{Title: "needs a quiet note"})
	secret := "the workaround is not for the requester"
	if _, err := e.svc.AddComment(agent, tkt.ID, secret, "internal", "work_note"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.AddComment(agent, tkt.ID, "we replied", "public", "comment"); err != nil {
		t.Fatal(err)
	}

	acts, err := e.svc.Timeline(req, tkt.ID)
	if err != nil {
		t.Fatal(err)
	}
	var sawInternal, sawPublic bool
	for _, a := range acts {
		if strings.Contains(a.NewValue, secret) || strings.Contains(string(a.Payload), secret) {
			t.Fatalf("internal note leaked onto the timeline: %+v", a)
		}
		if a.Action == "commented" && a.Field == "internal" {
			sawInternal = true
			if a.NewValue != "" {
				t.Fatalf("internal new_value = %q", a.NewValue)
			}
		}
		if a.Action == "commented" && a.Field == "public" {
			sawPublic = true
			if a.NewValue != "we replied" {
				t.Fatalf("public new_value = %q", a.NewValue)
			}
		}
	}
	if !sawInternal || !sawPublic {
		t.Fatalf("timeline missing a comment row: internal=%v public=%v %+v", sawInternal, sawPublic, acts)
	}

	staff, err := e.svc.Timeline(agent, tkt.ID)
	if err != nil {
		t.Fatal(err)
	}
	var staffSaw bool
	for _, a := range staff {
		if a.Action == "commented" && a.Field == "internal" && a.NewValue == secret {
			staffSaw = true
		}
	}
	if !staffSaw {
		t.Fatalf("staff timeline dropped the internal note: %+v", staff)
	}

	comments, err := e.svc.Comments(req, tkt.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range comments {
		if c.Visibility == "internal" || strings.Contains(c.Body, secret) {
			t.Fatalf("comments still hide internal notes, got %+v", c)
		}
	}
}

func TestTransitionMergesCustomAndRejectsBadAssignee(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("agent")

	var outsider string
	if err := e.pool.QueryRow(context.Background(), `
		INSERT INTO users (email, display_name, password_hash)
		VALUES ($1, 'Outsider', 'x') RETURNING id`,
		"outsider-"+uuid.NewString()+"@example.test").Scan(&outsider); err != nil {
		t.Fatal(err)
	}

	guarded := e.create(ctx, CreateInput{Title: "assignee guards"})
	for _, id := range []any{outsider, "not-a-uuid", float64(7)} {
		_, _, err := e.svc.Transition(ctx, guarded.ID, TransitionInput{
			To:     "in_progress",
			Fields: map[string]any{"assignee_id": id},
		})
		if !errors.Is(err, ErrInvalid) {
			t.Fatalf("assignee %v: got %v", id, err)
		}
		if strings.Contains(strings.ToLower(err.Error()), "sqlstate") {
			t.Fatalf("assignee %v surfaced SQL: %v", id, err)
		}
	}
	got, err := e.svc.Get(ctx, guarded.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "new" || got.AssigneeID != nil {
		t.Fatalf("rejected assignee stuck: status=%s assignee=%v", got.Status, got.AssigneeID)
	}

	assigned := e.create(ctx, CreateInput{Title: "keep my assignee", AssigneeID: e.users["agent"]})
	narrow := authz.WithGrant(tenant.WithActor(context.Background(), tenant.Actor{
		UserID: e.users["agent"], TenantID: e.tenantID, Role: tenant.RoleAgent,
		Email: "agent@example.test", Via: "test",
	}), authz.Grant{Role: tenant.RoleAgent, Permissions: []string{
		authz.TicketsRead, authz.TicketsReadAll, authz.TicketsUpdate, authz.TicketsTransition,
	}})
	if _, _, err := e.svc.Transition(narrow, assigned.ID, TransitionInput{
		To:     "in_progress",
		Fields: map[string]any{"assignee_id": ""},
	}); !errors.Is(err, authz.ErrDenied{}) {
		t.Fatalf("clearing assignee without tickets:assign: %v", err)
	}
	still, err := e.svc.Get(ctx, assigned.ID)
	if err != nil {
		t.Fatal(err)
	}
	if still.AssigneeID == nil || *still.AssigneeID != e.users["agent"] || still.Status != "new" {
		t.Fatalf("denied clear changed the ticket: %+v", still)
	}

	cleared, _, err := e.svc.Transition(ctx, assigned.ID, TransitionInput{
		To:     "in_progress",
		Fields: map[string]any{"assignee_id": ""},
	})
	if err != nil {
		t.Fatalf("clear assignee: %v", err)
	}
	if cleared.AssigneeID != nil || cleared.Status != "in_progress" {
		t.Fatalf("clear = status %s assignee %v", cleared.Status, cleared.AssigneeID)
	}

	merged := e.create(ctx, CreateInput{
		Title:  "keep site through resolve",
		Custom: map[string]any{"site": "emea"},
	})
	if _, _, err := e.svc.Transition(ctx, merged.ID, TransitionInput{To: "in_progress"}); err != nil {
		t.Fatal(err)
	}
	out, _, err := e.svc.Transition(ctx, merged.ID, TransitionInput{
		To:      "resolved",
		Comment: "fixed",
		Fields: map[string]any{
			"assignee_id": e.users["agent"],
			"custom":      map[string]any{"resolution_code": "fully_resolved"},
		},
	})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	var custom map[string]any
	if err := json.Unmarshal(out.CustomFields, &custom); err != nil {
		t.Fatal(err)
	}
	if custom["site"] != "emea" || custom["resolution_code"] != "fully_resolved" {
		t.Fatalf("custom fields replaced instead of merged: %s", out.CustomFields)
	}
}

func TestCreateRejectsTerminalStatuses(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("agent")
	for _, st := range []string{"resolved", "closed"} {
		_, err := e.svc.Create(ctx, CreateInput{Type: "incident", Title: "born " + st, Status: st})
		if !errors.Is(err, ErrInvalid) {
			t.Fatalf("create %s: %v", st, err)
		}
	}

	var typeID string
	if err := e.pool.QueryRow(context.Background(),
		`SELECT id FROM ticket_types WHERE tenant_id = $1 AND name = 'incident'`, e.tenantID).Scan(&typeID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(context.Background(), `
		INSERT INTO ticket_statuses (tenant_id, ticket_type_id, name, label, category, is_default, is_final, sort)
		VALUES ($1, $2, 'withdrawn', 'Withdrawn', 'canceled', false, true, 90)`,
		e.tenantID, typeID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Create(ctx, CreateInput{Type: "incident", Title: "born canceled", Status: "withdrawn"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("create canceled: %v", err)
	}

	req, err := e.svc.Create(ctx, CreateInput{
		Type: "service_request", Title: "waiting on approval", Status: "awaiting_approval",
	})
	if err != nil {
		t.Fatalf("awaiting_approval: %v", err)
	}
	if req.Status != "awaiting_approval" {
		t.Fatalf("status = %s, want awaiting_approval", req.Status)
	}
	if req.ResolvedAt != nil || req.ClosedAt != nil {
		t.Fatal("non-terminal create stamped resolved_at or closed_at")
	}

	started, err := e.svc.Create(ctx, CreateInput{Type: "incident", Title: "already started", Status: "in_progress"})
	if err != nil {
		t.Fatalf("in_progress: %v", err)
	}
	if started.Status != "in_progress" {
		t.Fatalf("status = %s, want in_progress", started.Status)
	}
}

func TestListLinksInvertsParentChild(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("agent")

	parent := e.create(ctx, CreateInput{Title: "parent problem"})
	child := e.create(ctx, CreateInput{Title: "child symptom"})
	if err := e.svc.AddLink(ctx, parent.ID, child.ID, "parent_of"); err != nil {
		t.Fatal(err)
	}
	fromParent, err := e.svc.Links(ctx, parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(fromParent) != 1 || fromParent[0].Kind != "parent_of" || fromParent[0].TargetNumber != child.Number {
		t.Fatalf("from parent: %+v", fromParent)
	}
	fromChild, err := e.svc.Links(ctx, child.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(fromChild) != 1 || fromChild[0].Kind != "child_of" || fromChild[0].TargetNumber != parent.Number {
		t.Fatalf("from child: %+v", fromChild)
	}
	if err := e.svc.AddLink(ctx, child.ID, parent.ID, "child_of"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("child_of inverse of parent_of: %v", err)
	}
	if err := e.svc.AddLink(ctx, parent.ID, child.ID, "parent_of"); err != nil {
		t.Fatalf("re-adding the stored link must stay a no-op: %v", err)
	}

	kid := e.create(ctx, CreateInput{Title: "already a child"})
	elder := e.create(ctx, CreateInput{Title: "already a parent"})
	if err := e.svc.AddLink(ctx, kid.ID, elder.ID, "child_of"); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.AddLink(ctx, elder.ID, kid.ID, "parent_of"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("parent_of inverse of child_of: %v", err)
	}

	left := e.create(ctx, CreateInput{Title: "related left"})
	right := e.create(ctx, CreateInput{Title: "related right"})
	if err := e.svc.AddLink(ctx, left.ID, right.ID, "related_to"); err != nil {
		t.Fatal(err)
	}
	fromRight, err := e.svc.Links(ctx, right.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(fromRight) != 1 || fromRight[0].Kind != "related_to" || fromRight[0].TargetNumber != left.Number {
		t.Fatalf("related_to from the target: %+v", fromRight)
	}
	if err := e.svc.AddLink(ctx, right.ID, left.ID, "related_to"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("related_to inverse: %v", err)
	}

	original := e.create(ctx, CreateInput{Title: "original"})
	dup := e.create(ctx, CreateInput{Title: "duplicate"})
	if err := e.svc.AddLink(ctx, dup.ID, original.ID, "duplicate_of"); err != nil {
		t.Fatal(err)
	}
	fromOriginal, err := e.svc.Links(ctx, original.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(fromOriginal) != 1 || fromOriginal[0].Kind != "duplicate_of" || fromOriginal[0].TargetNumber != dup.Number {
		t.Fatalf("duplicate_of has no inverse name: %+v", fromOriginal)
	}

	effect := e.create(ctx, CreateInput{Title: "effect"})
	cause := e.create(ctx, CreateInput{Title: "cause"})
	if err := e.svc.AddLink(ctx, effect.ID, cause.ID, "caused_by"); err != nil {
		t.Fatal(err)
	}
	fromCause, err := e.svc.Links(ctx, cause.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(fromCause) != 1 || fromCause[0].Kind != "caused_by" || fromCause[0].TargetNumber != effect.Number {
		t.Fatalf("caused_by has no inverse name: %+v", fromCause)
	}
}

func TestRemoveLinkJunkIDIsNotFound(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("agent")
	for _, id := range []string{"not-a-uuid", uuid.NewString()} {
		err := e.svc.RemoveLink(ctx, id)
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("remove %q: %v", id, err)
		}
		if strings.Contains(strings.ToLower(err.Error()), "sqlstate") {
			t.Fatalf("remove %q surfaced SQL: %v", id, err)
		}
	}
}
