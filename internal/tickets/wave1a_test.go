package tickets

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/repo"
)

func TestSavedViewsOwnershipAndUpsert(t *testing.T) {
	e := newEnv(t)
	agent := e.as("agent")
	requester := e.as("requester")

	view, err := e.svc.SaveView(agent, SaveViewInput{
		Name: "My queue", QueryParams: json.RawMessage(`{"status":["new"]}`),
		IsShared: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !view.Created || view.Domain != "tickets" || view.ViewMode != "list" || view.Columns == nil {
		t.Fatalf("created view: %+v", view)
	}

	view, err = e.svc.SaveView(agent, SaveViewInput{
		Name: "My queue", QueryParams: json.RawMessage(`{"priority":"high"}`),
		Columns: []string{"number", "title"}, ViewMode: "board", IsShared: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if view.Created || view.ViewMode != "board" || len(view.Columns) != 2 {
		t.Fatalf("updated view: %+v", view)
	}

	visible, err := e.svc.ListSavedViews(requester, "tickets")
	if err != nil {
		t.Fatal(err)
	}
	if len(visible) != 1 || visible[0].ID != view.ID {
		t.Fatalf("shared views: %+v", visible)
	}
	if err := e.svc.DeleteSavedView(requester, view.ID); !errors.As(err, new(authz.ErrDenied)) {
		t.Fatalf("requester deleted another owner's shared view: %v", err)
	}
	if err := e.svc.DeleteSavedView(agent, "My queue"); err != nil {
		t.Fatal(err)
	}
	visible, err = e.svc.ListSavedViews(agent, "tickets")
	if err != nil {
		t.Fatal(err)
	}
	if len(visible) != 0 {
		t.Fatalf("deleted view still visible: %+v", visible)
	}
}

func TestWorkflowRichRowsAndDeletes(t *testing.T) {
	e := newEnv(t)
	admin := e.as("admin")
	agent := e.as("agent")

	status, err := e.svc.AddStatus(admin, AddStatusInput{
		Type: "incident", Name: "Quality Review", Category: "open", IsFinal: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !status.IsFinal || status.IsDefault {
		t.Fatalf("status flags: %+v", status)
	}
	field, err := e.svc.AddField(admin, AddFieldInput{
		Type: "incident", Key: "review_result", Label: "Review result",
		Options: []string{"Pass", "Fail"}, RequiredOnCreate: true, ShowInList: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if field.Kind != "select" || len(field.Options) != 2 || !field.RequiredOnCreate || !field.ShowInList {
		t.Fatalf("field: %+v", field)
	}

	// The required select must gate create, and still accept its own options.
	if _, err := e.svc.Create(admin, CreateInput{Type: "incident", Title: "no review"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("create without required select: %v", err)
	}
	tkt := e.create(admin, CreateInput{
		Type: "incident", Title: "reviewed", Custom: map[string]any{"review_result": "pass"},
	})
	if got := customValue(t, tkt, "review_result"); got != "Pass" {
		t.Fatalf("stored select value: %v", got)
	}

	if _, err := e.svc.AddTransition(admin, AddTransitionInput{
		Type: "incident", From: "new", To: status.Name, Permission: "tickets:approve",
	}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unknown permission accepted: %v", err)
	}
	if _, err := e.svc.AddTransition(admin, AddTransitionInput{
		Type: "incident", From: "new", To: status.Name, RequiredFields: []string{"not_a_field"},
	}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unknown required field accepted: %v", err)
	}
	edge, err := e.svc.AddTransition(admin, AddTransitionInput{
		Type: "incident", From: "new", To: status.Name, Permission: authz.ChangeApprove,
		CommentRequired: true, RequiredFields: []string{"review_result", "custom.review_result"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if edge.Permission != authz.ChangeApprove || !edge.CommentRequired ||
		len(edge.RequiredFields) != 1 || edge.RequiredFields[0] != "custom.review_result" {
		t.Fatalf("transition: %+v", edge)
	}

	// The edge must be usable: permission, required field, and comment each gate it.
	views, err := e.svc.Transitions(agent, tkt.Number)
	if err != nil {
		t.Fatal(err)
	}
	var view *TransitionView
	for i := range views {
		if views[i].To == status.Name {
			view = &views[i]
		}
	}
	if view == nil || view.Allowed || len(view.Missing) != 0 {
		t.Fatalf("agent view of the edge: %+v", view)
	}
	if _, _, err := e.svc.Transition(agent, tkt.Number, TransitionInput{
		To: status.Name, Comment: "looks fine",
	}); !errors.As(err, new(authz.ErrDenied)) {
		t.Fatalf("agent without %s moved the ticket: %v", authz.ChangeApprove, err)
	}
	if _, err := e.svc.Update(admin, tkt.Number, UpdateInput{
		Custom: &map[string]any{"review_result": nil},
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.svc.Transition(admin, tkt.Number, TransitionInput{
		To: status.Name, Comment: "looks fine",
	}); !errors.Is(err, ErrTransition) {
		t.Fatalf("moved without the required field: %v", err)
	}
	if _, _, err := e.svc.Transition(admin, tkt.Number, TransitionInput{
		To: status.Name, Fields: map[string]any{"custom": map[string]any{"review_result": "Fail"}},
	}); !errors.Is(err, ErrTransition) {
		t.Fatalf("moved without the required comment: %v", err)
	}
	moved, _, err := e.svc.Transition(admin, tkt.Number, TransitionInput{
		To: status.Name, Comment: "QA failed",
		Fields: map[string]any{"custom": map[string]any{"review_result": "fail"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if moved.Status != status.Name || customValue(t, moved, "review_result") != "Fail" {
		t.Fatalf("moved ticket: status %s custom %s", moved.Status, moved.CustomFields)
	}

	// Move the ticket on so the status is free to delete.
	if _, err := e.svc.AddTransition(admin, AddTransitionInput{
		Type: "incident", From: status.Name, To: "resolved",
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.svc.Transition(admin, tkt.Number, TransitionInput{To: "resolved"}); err != nil {
		t.Fatal(err)
	}

	if err := e.svc.DeleteTransition(admin, "incident", "new", status.Name); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.DeleteField(admin, "incident", field.Key); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.DeleteStatus(admin, status.ID); err != nil {
		t.Fatal(err)
	}
}

func customValue(t *testing.T, tkt repo.Ticket, key string) any {
	t.Helper()
	custom := map[string]any{}
	if err := json.Unmarshal(tkt.CustomFields, &custom); err != nil {
		t.Fatalf("custom fields %s: %v", tkt.CustomFields, err)
	}
	return custom[key]
}
