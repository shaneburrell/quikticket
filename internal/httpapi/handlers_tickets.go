package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/tickets"
)

// writeTicketError maps domain errors onto problem+json. Returning false means the
// caller should fall through to the generic internal error, because nothing here should
// invent an answer for an unexpected failure.
func writeTicketError(w http.ResponseWriter, r *http.Request, err error) bool {
	var denied authz.ErrDenied
	switch {
	case errors.As(err, &denied):
		writeProblem(w, r, http.StatusForbidden, "permission_denied", err.Error())
	case errors.Is(err, tickets.ErrNotFound):
		writeProblem(w, r, http.StatusNotFound, "ticket_not_found", "no such ticket in this tenant")
	case errors.Is(err, tickets.ErrSavedViewNotFound):
		writeProblem(w, r, http.StatusNotFound, "saved_view_not_found", "no such saved view in this tenant")
	case errors.Is(err, tickets.ErrWorkflowNotFound):
		writeProblem(w, r, http.StatusNotFound, "workflow_row_not_found", "no such workflow row in this tenant")
	case errors.Is(err, tickets.ErrInvalid):
		writeProblem(w, r, http.StatusBadRequest, "invalid_ticket", err.Error())
	case errors.Is(err, repo.ErrTypeNotFound):
		writeProblem(w, r, http.StatusBadRequest, "unknown_ticket_type", err.Error())
	case errors.Is(err, tickets.ErrTransition):
		writeProblem(w, r, http.StatusUnprocessableEntity, "transition_not_allowed", err.Error())
	case errors.Is(err, tickets.ErrVersionConflict):
		writeProblem(w, r, http.StatusConflict, "version_conflict", err.Error())
	case errors.Is(err, tickets.ErrCollisionDetected):
		writeProblem(w, r, http.StatusConflict, "collision_detected", err.Error())
	case errors.Is(err, tickets.ErrClosed):
		writeProblem(w, r, http.StatusConflict, "ticket_closed", err.Error())
	case errors.Is(err, tickets.ErrNoStorage):
		writeProblem(w, r, http.StatusServiceUnavailable, "storage_unavailable", "attachments are not configured on this server")
	default:
		return false
	}
	return true
}

// decodeJSON reads a bounded request body into out.
func decodeJSON(w http.ResponseWriter, r *http.Request, out any) bool {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 2<<20))
	if err != nil {
		if writeTooLarge(w, r, err) {
			return false
		}
		writeProblem(w, r, http.StatusBadRequest, "invalid_json", "body too large or unreadable")
		return false
	}
	// Postgres cannot store U+0000: a payload smuggling a NUL (raw 0x00 or
	// escaped \u0000) detonated in the repo layer as SQLSTATE 22021 → 500.
	// RFC 8259 already calls these malformed; reject them as invalid input.
	if bytes.IndexByte(body, 0) >= 0 || hasEscapedNUL(body) {
		writeProblem(w, r, http.StatusBadRequest, "invalid_json", "body must not contain NUL characters")
		return false
	}
	if err := json.Unmarshal(body, out); err != nil {
		writeProblem(w, r, http.StatusBadRequest, "invalid_json", "expected a JSON object: "+err.Error())
		return false
	}
	return true
}

// hasEscapedNUL reports whether b contains a JSON escape for U+0000 that is
// not itself escaped (\\u0000 in the raw body is literal text, not a NUL).
func hasEscapedNUL(b []byte) bool {
	t := bytes.ReplaceAll(b, []byte(`\\`), nil)
	for i := 0; i+6 <= len(t); i++ {
		if t[i] == '\\' && (t[i+1] == 'u' || t[i+1] == 'U') && string(t[i+2:i+6]) == "0000" {
			return true
		}
	}
	return false
}

// queryInt parses an optional integer query parameter. An absent value is 0.
// A present non-integer writes 400 invalid_filter and returns false.
func queryInt(w http.ResponseWriter, r *http.Request, name string) (int, bool) {
	raw := strings.TrimSpace(r.URL.Query().Get(name))
	if raw == "" {
		return 0, true
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		writeProblem(w, r, http.StatusBadRequest, "invalid_filter", name+" must be an integer")
		return 0, false
	}
	return n, true
}

// handleTicketSchema publishes types, workflow and fields: the contract an agent reads
// before acting, and what the web form renders.
func (s *Server) handleTicketSchema(w http.ResponseWriter, r *http.Request) {
	schema, err := s.Tickets.Schema(r.Context())
	if err != nil {
		if !writeTicketError(w, r, err) {
			s.serverError(w, r, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"types": schema})
}

func (s *Server) handleSavedViewsList(w http.ResponseWriter, r *http.Request) {
	views, err := s.Tickets.ListSavedViews(r.Context(), r.URL.Query().Get("domain"))
	if err != nil {
		if !writeTicketError(w, r, err) {
			s.serverError(w, r, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"views": views})
}

func (s *Server) handleSavedViewSave(w http.ResponseWriter, r *http.Request) {
	var in tickets.SaveViewInput
	if !decodeJSON(w, r, &in) {
		return
	}
	view, err := s.Tickets.SaveView(r.Context(), in)
	if err != nil {
		if !writeTicketError(w, r, err) {
			s.serverError(w, r, err)
		}
		return
	}
	status := http.StatusOK
	if view.Created {
		status = http.StatusCreated
	}
	writeJSON(w, status, view)
}

func (s *Server) handleSavedViewDelete(w http.ResponseWriter, r *http.Request) {
	if err := s.Tickets.DeleteSavedView(r.Context(), chi.URLParam(r, "id")); err != nil {
		if !writeTicketError(w, r, err) {
			s.serverError(w, r, err)
		}
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type createTicketRequest struct {
	Type        string         `json:"type"`
	Title       string         `json:"title"`
	Description string         `json:"description,omitempty"`
	Impact      string         `json:"impact,omitempty"`
	Urgency     string         `json:"urgency,omitempty"`
	Priority    string         `json:"priority,omitempty"`
	Category    string         `json:"category,omitempty"`
	Subcategory string         `json:"subcategory,omitempty"`
	Tags        []string       `json:"tags,omitempty"`
	Custom      map[string]any `json:"custom_fields,omitempty"`
	RequesterID string         `json:"requester_id,omitempty"`
	AssigneeID  string         `json:"assignee_id,omitempty"`
	Status      string         `json:"status,omitempty"`
	DueAt       string         `json:"due_at,omitempty"`
	Comment     string         `json:"comment,omitempty"`
	Watchers    []string       `json:"watchers,omitempty"`
	Source      string         `json:"source,omitempty"`
}

func (s *Server) handleCreateTicket(w http.ResponseWriter, r *http.Request) {
	var in createTicketRequest
	if !decodeJSON(w, r, &in) {
		return
	}
	input := tickets.CreateInput{
		Type: in.Type, Title: in.Title, Description: in.Description,
		Impact: in.Impact, Urgency: in.Urgency, Priority: in.Priority,
		Category: in.Category, Subcategory: in.Subcategory, Tags: in.Tags,
		Custom: in.Custom, RequesterID: in.RequesterID, AssigneeID: in.AssigneeID,
		Status: in.Status, Source: in.Source, Comment: in.Comment, Watchers: in.Watchers,
	}
	if in.DueAt != "" {
		t, err := tickets.ParseTime(in.DueAt)
		if err != nil {
			writeProblem(w, r, http.StatusBadRequest, "invalid_ticket", "due_at: "+err.Error())
			return
		}
		input.DueAt = &t
	}
	ticket, err := s.Tickets.Create(r.Context(), input)
	if err != nil {
		if !writeTicketError(w, r, err) {
			s.serverError(w, r, err)
		}
		return
	}
	writeJSON(w, http.StatusCreated, ticket)
}

func (s *Server) handleListTickets(w http.ResponseWriter, r *http.Request) {
	f, err := tickets.ParseFilter(tickets.FilterParams{
		Raw:      r.URL.Query(),
		ViewerID: s.actorID(r),
		OwnOnly:  s.ownOnlyTickets(r),
	})
	if err != nil {
		writeProblem(w, r, http.StatusBadRequest, "invalid_filter", err.Error())
		return
	}
	page, err := s.Tickets.Search(r.Context(), f)
	if err != nil {
		if !writeTicketError(w, r, err) {
			s.serverError(w, r, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func (s *Server) handleGetTicket(w http.ResponseWriter, r *http.Request) {
	ticket, err := s.Tickets.Get(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		if !writeTicketError(w, r, err) {
			s.serverError(w, r, err)
		}
		return
	}
	// Weak ETag over the row version (plus comment count, which does not bump
	// the version). It is a cache validator; the strong validation path for
	// conditional writes is If-Match with the version on PATCH.
	w.Header().Set("ETag", fmt.Sprintf(`W/"v%d"`, ticket.Version))
	// The sub-resources ride on the ticket resolved above: visibility was
	// enforced by that fetch, so each piece re-checks only the permission and
	// runs its own query — five round trips, not nine.
	transitions, err := s.Tickets.TransitionsFor(r.Context(), ticket)
	if err != nil {
		if !writeTicketError(w, r, err) {
			s.serverError(w, r, err)
		}
		return
	}
	links, err := s.Tickets.LinksFor(r.Context(), ticket)
	if err != nil {
		if !writeTicketError(w, r, err) {
			s.serverError(w, r, err)
		}
		return
	}
	comments, err := s.Tickets.CommentsFor(r.Context(), ticket)
	if err != nil {
		if !writeTicketError(w, r, err) {
			s.serverError(w, r, err)
		}
		return
	}
	attachments, err := s.Tickets.AttachmentsFor(r.Context(), ticket)
	if err != nil {
		if !writeTicketError(w, r, err) {
			s.serverError(w, r, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ticket":      ticket,
		"transitions": transitions,
		"links":       links,
		"comments":    comments,
		"attachments": attachments,
	})
}

type updateTicketRequest struct {
	Title           *string         `json:"title,omitempty"`
	Description     *string         `json:"description,omitempty"`
	Impact          *string         `json:"impact,omitempty"`
	Urgency         *string         `json:"urgency,omitempty"`
	Priority        *string         `json:"priority,omitempty"`
	Category        *string         `json:"category,omitempty"`
	Subcategory     *string         `json:"subcategory,omitempty"`
	Tags            *[]string       `json:"tags,omitempty"`
	Custom          *map[string]any `json:"custom_fields,omitempty"`
	AssigneeID      *string         `json:"assignee_id,omitempty"`
	Unassign        bool            `json:"unassign,omitempty"`
	RequesterID     *string         `json:"requester_id,omitempty"`
	DueAt           *string         `json:"due_at,omitempty"`
	ClearDueAt      bool            `json:"clear_due_at,omitempty"`
	ExpectedVersion *int            `json:"expected_version,omitempty"`
}

// ifMatchVersion parses the two accepted If-Match spellings: a bare version
// ("4") and the weak ETag this API hands out ('W/"v4"'). "*" (match anything)
// is reported as no precondition. malformed is true only when a value was sent
// but cannot be understood — silently ignoring a typo'd precondition would
// silently skip optimistic locking.
func ifMatchVersion(h string) (v int, ok, malformed bool) {
	h = strings.TrimSpace(h)
	if h == "" || h == "*" {
		return 0, false, false
	}
	h = strings.TrimPrefix(h, "W/")
	h = strings.Trim(h, `"`)
	h = strings.TrimPrefix(h, "v")
	n, err := strconv.Atoi(h)
	if err != nil {
		return 0, false, true
	}
	return n, true, false
}

func (s *Server) handleUpdateTicket(w http.ResponseWriter, r *http.Request) {
	var body updateTicketRequest
	if !decodeJSON(w, r, &body) {
		return
	}
	in := tickets.UpdateInput{
		Title: body.Title, Description: body.Description, Impact: body.Impact,
		Urgency: body.Urgency, Priority: body.Priority, Category: body.Category,
		Subcategory: body.Subcategory, Tags: body.Tags, Custom: body.Custom,
		AssigneeID: body.AssigneeID, Unassign: body.Unassign,
		RequesterID: body.RequesterID, ExpectedVersion: body.ExpectedVersion,
	}
	// If-Match is the HTTP-native way to say "I read version 4". A body field is
	// also accepted because MCP clients and scripts do not always speak
	// conditional requests. Both spellings work: the bare version (4) and the
	// weak ETag this endpoint hands out (W/"v4"), so a client can always feed
	// the ETag it received straight back.
	if v, ok, malformed := ifMatchVersion(r.Header.Get("If-Match")); malformed {
		writeProblem(w, r, http.StatusBadRequest, "invalid_precondition",
			`If-Match must be a version number or the ticket ETag, e.g. 4 or W/"v4"`)
		return
	} else if ok {
		in.ExpectedVersion = &v
		// A failed If-Match is a precondition failure (412), not a conflict
		// (409): the client's copy is provably stale, so there is nothing to
		// reconcile. Checked before the service call so the answer is the
		// precondition, not whatever other guard the update would have tripped.
		if fresh, err := s.Tickets.Get(r.Context(), chi.URLParam(r, "id")); err == nil && fresh.Version != v {
			writeProblem(w, r, http.StatusPreconditionFailed, "precondition_failed",
				fmt.Sprintf("ticket is at version %d, If-Match said %d", fresh.Version, v))
			return
		}
	}
	if body.ClearDueAt || (body.DueAt != nil && strings.TrimSpace(*body.DueAt) == "") {
		in.ClearDueAt = true
	} else if body.DueAt != nil {
		t, err := tickets.ParseTime(*body.DueAt)
		if err != nil {
			writeProblem(w, r, http.StatusBadRequest, "invalid_ticket", "due_at: "+err.Error())
			return
		}
		in.DueAt = &t
	}
	ticket, err := s.Tickets.Update(r.Context(), chi.URLParam(r, "id"), in)
	if err != nil {
		if !writeTicketError(w, r, err) {
			s.serverError(w, r, err)
		}
		return
	}
	// Same weak form GET /tickets/{id} hands out, so a client can feed it straight
	// back into If-Match.
	w.Header().Set("ETag", fmt.Sprintf(`W/"v%d"`, ticket.Version))
	writeJSON(w, http.StatusOK, ticket)
}

func (s *Server) handleDeleteTicket(w http.ResponseWriter, r *http.Request) {
	ticket, err := s.Tickets.Delete(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		if !writeTicketError(w, r, err) {
			s.serverError(w, r, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": ticket.Number})
}

func (s *Server) handleTicketTransitions(w http.ResponseWriter, r *http.Request) {
	out, err := s.Tickets.Transitions(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		if !writeTicketError(w, r, err) {
			s.serverError(w, r, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"transitions": out})
}

type transitionRequest struct {
	To              string         `json:"to"`
	Comment         string         `json:"comment,omitempty"`
	Visibility      string         `json:"visibility,omitempty"`
	Fields          map[string]any `json:"fields,omitempty"`
	ExpectedVersion *int           `json:"expected_version,omitempty"`
}

func (s *Server) handleTransition(w http.ResponseWriter, r *http.Request) {
	var body transitionRequest
	if !decodeJSON(w, r, &body) {
		return
	}
	in := tickets.TransitionInput{
		To: body.To, Comment: body.Comment, Visibility: body.Visibility,
		Fields: body.Fields, ExpectedVersion: body.ExpectedVersion,
	}
	// If-Match supplies the optimistic lock when the body omitted expected_version,
	// matching PATCH /tickets/{id}.
	if body.ExpectedVersion == nil {
		if v, ok, malformed := ifMatchVersion(r.Header.Get("If-Match")); malformed {
			writeProblem(w, r, http.StatusBadRequest, "invalid_precondition",
				`If-Match must be a version number or the ticket ETag, e.g. 4 or W/"v4"`)
			return
		} else if ok {
			in.ExpectedVersion = &v
		}
	}
	ticket, view, err := s.Tickets.Transition(r.Context(), chi.URLParam(r, "id"), in)
	if err != nil {
		if !writeTicketError(w, r, err) {
			s.serverError(w, r, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ticket": ticket, "transition": view})
}

// handleWithdraw closes the caller's own request that is still awaiting
// approval. Kept off RequirePerm on purpose: the service enforces tighter
// gates (the caller must be the ticket's requester).
func (s *Server) handleWithdraw(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Comment string `json:"comment"`
	}
	if r.ContentLength > 0 {
		if !decodeJSON(w, r, &body) {
			return
		}
	}
	ticket, err := s.Tickets.Withdraw(r.Context(), chi.URLParam(r, "id"), body.Comment)
	if err != nil {
		if !writeTicketError(w, r, err) {
			s.serverError(w, r, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, ticket)
}

type commentRequest struct {
	Body            string `json:"body"`
	Visibility      string `json:"visibility,omitempty"`
	Kind            string `json:"kind,omitempty"`
	ExpectedVersion *int   `json:"expected_version,omitempty"`
	LastCommentID   string `json:"last_comment_id,omitempty"`
}

func (s *Server) handleAddComment(w http.ResponseWriter, r *http.Request) {
	var body commentRequest
	if !decodeJSON(w, r, &body) {
		return
	}
	comment, err := s.Tickets.AddComment(r.Context(), chi.URLParam(r, "id"), body.Body, body.Visibility, body.Kind, tickets.CommentOptions{
		ExpectedVersion: body.ExpectedVersion,
		LastCommentID:   body.LastCommentID,
	})
	if err != nil {
		if !writeTicketError(w, r, err) {
			s.serverError(w, r, err)
		}
		return
	}
	writeJSON(w, http.StatusCreated, comment)
}

func (s *Server) handleMergeTicket(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Into   string `json:"into"`
		Reason string `json:"reason,omitempty"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	target, err := s.Tickets.Merge(r.Context(), chi.URLParam(r, "id"), body.Into, body.Reason)
	if err != nil {
		if !writeTicketError(w, r, err) {
			s.serverError(w, r, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ticket": target})
}

func (s *Server) handleReportPresence(w http.ResponseWriter, r *http.Request) {
	var body struct {
		State string `json:"state"`
	}
	if r.ContentLength > 0 {
		if !decodeJSON(w, r, &body) {
			return
		}
	}
	viewers, err := s.Tickets.ReportPresence(r.Context(), chi.URLParam(r, "id"), body.State)
	if err != nil {
		if !writeTicketError(w, r, err) {
			s.serverError(w, r, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"presence": viewers})
}

func (s *Server) handleListPresence(w http.ResponseWriter, r *http.Request) {
	viewers, err := s.Tickets.ListPresence(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		if !writeTicketError(w, r, err) {
			s.serverError(w, r, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"presence": viewers})
}

func (s *Server) handleListComments(w http.ResponseWriter, r *http.Request) {
	out, err := s.Tickets.Comments(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		if !writeTicketError(w, r, err) {
			s.serverError(w, r, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"comments": out})
}

func (s *Server) handleListActivities(w http.ResponseWriter, r *http.Request) {
	out, err := s.Tickets.Timeline(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		if !writeTicketError(w, r, err) {
			s.serverError(w, r, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"activities": out})
}

type linkRequest struct {
	Target string `json:"target"`
	Kind   string `json:"kind"`
}

func (s *Server) handleAddLink(w http.ResponseWriter, r *http.Request) {
	var body linkRequest
	if !decodeJSON(w, r, &body) {
		return
	}
	if err := s.Tickets.AddLink(r.Context(), chi.URLParam(r, "id"), body.Target, body.Kind); err != nil {
		if writeTicketError(w, r, err) {
			return
		}
		s.serverError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleListLinks(w http.ResponseWriter, r *http.Request) {
	out, err := s.Tickets.Links(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		if !writeTicketError(w, r, err) {
			s.serverError(w, r, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"links": out})
}

func (s *Server) handleRemoveLink(w http.ResponseWriter, r *http.Request) {
	if err := s.Tickets.RemoveLink(r.Context(), chi.URLParam(r, "link")); err != nil {
		if writeTicketError(w, r, err) {
			return
		}
		s.serverError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleWatch(w http.ResponseWriter, r *http.Request) {
	var err error
	if r.Method == http.MethodDelete {
		err = s.Tickets.Unwatch(r.Context(), chi.URLParam(r, "id"))
	} else {
		err = s.Tickets.Watch(r.Context(), chi.URLParam(r, "id"))
	}
	if err != nil {
		if !writeTicketError(w, r, err) {
			s.serverError(w, r, err)
		}
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleListParticipants(w http.ResponseWriter, r *http.Request) {
	out, err := s.Tickets.Participants(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		if !writeTicketError(w, r, err) {
			s.serverError(w, r, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"participants": out})
}

type bulkRequest struct {
	IDs        []string `json:"ids"`
	AssigneeID string   `json:"assignee_id,omitempty"`
	Unassign   bool     `json:"unassign,omitempty"`
	Priority   string   `json:"priority,omitempty"`
	Status     string   `json:"status,omitempty"`
	Comment    string   `json:"comment,omitempty"`
	AddTags    []string `json:"add_tags,omitempty"`
}

func (s *Server) handleBulkTickets(w http.ResponseWriter, r *http.Request) {
	var body bulkRequest
	if !decodeJSON(w, r, &body) {
		return
	}
	res, err := s.Tickets.Bulk(r.Context(), tickets.BulkInput{
		IDs: body.IDs, AssigneeID: body.AssigneeID, Unassign: body.Unassign,
		Priority: body.Priority, Status: body.Status, Comment: body.Comment, AddTags: body.AddTags,
	})
	if err != nil {
		if !writeTicketError(w, r, err) {
			s.serverError(w, r, err)
		}
		return
	}
	// 207-style truth: the request succeeded, individual rows may not have.
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleMyQueue(w http.ResponseWriter, r *http.Request) {
	limit, ok := queryInt(w, r, "limit")
	if !ok {
		return
	}
	queue, err := s.Tickets.MyQueue(r.Context(), limit)
	if err != nil {
		if !writeTicketError(w, r, err) {
			s.serverError(w, r, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, queue)
}

// handleUploadAttachment accepts either a multipart form (browsers) or a raw body with
// ?filename= (scripts and agents), because both are common and neither deserves a
// separate endpoint.
func (s *Server) handleUploadAttachment(w http.ResponseWriter, r *http.Request) {
	var (
		name, mime string
		body       io.Reader
	)
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
		if err := r.ParseMultipartForm(tickets.MaxAttachmentBytes); err != nil {
			if writeTooLarge(w, r, err) {
				return
			}
			writeProblem(w, r, http.StatusBadRequest, "invalid_upload", err.Error())
			return
		}
		file, hdr, err := r.FormFile("file")
		if err != nil {
			writeProblem(w, r, http.StatusBadRequest, "invalid_upload", `expected a form field named "file"`)
			return
		}
		defer file.Close()
		name, mime, body = hdr.Filename, hdr.Header.Get("Content-Type"), file
	} else {
		name = r.URL.Query().Get("filename")
		mime = r.Header.Get("Content-Type")
		body = r.Body
	}
	if name == "" {
		writeProblem(w, r, http.StatusBadRequest, "invalid_upload", "filename is required")
		return
	}
	att, err := s.Tickets.PutAttachment(r.Context(), chi.URLParam(r, "id"), name, mime, body)
	if err != nil {
		if writeTooLarge(w, r, err) {
			return
		}
		if !writeTicketError(w, r, err) {
			s.serverError(w, r, err)
		}
		return
	}
	writeJSON(w, http.StatusCreated, att)
}

func (s *Server) handleListAttachments(w http.ResponseWriter, r *http.Request) {
	out, err := s.Tickets.Attachments(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		if !writeTicketError(w, r, err) {
			s.serverError(w, r, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"attachments": out})
}

func (s *Server) handleDownloadAttachment(w http.ResponseWriter, r *http.Request) {
	att, rc, err := s.Tickets.OpenAttachment(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		if writeTicketError(w, r, err) {
			return
		}
		s.serverError(w, r, err)
		return
	}
	defer rc.Close()
	ct := att.ContentType
	// Content-type was client-supplied at upload time; never let the API origin
	// become an HTML/script host, even with the attachment disposition.
	switch strings.ToLower(ct) {
	case "text/html", "application/xhtml+xml", "text/xhtml":
		ct = "text/plain"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Length", strconv.FormatInt(att.SizeBytes, 10))
	w.Header().Set("Content-Disposition", `attachment; filename="`+att.FileName+`"`)
	w.Header().Set("Cache-Control", "private, max-age=60")
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, rc)
}

// actorID is the signed-in user, empty when anonymous.
func (s *Server) actorID(r *http.Request) string {
	if a, ok := authFrom(r.Context()); ok {
		return a.Actor.UserID
	}
	return ""
}

// ownerFilter compiles ?owner= for the changes/CMDB lists: "me" resolves to
// the viewer (the same convention as the ticket assignee/requester filters),
// a uuid passes through, and anything else is a bad filter — the column is
// uuid, and junk reaching the ::uuid cast used to surface as a 500.
func ownerFilter(raw, viewerID string) (string, error) {
	switch raw {
	case "":
		return "", nil
	case "me":
		return viewerID, nil
	default:
		if _, err := uuid.Parse(raw); err != nil {
			return "", fmt.Errorf(`invalid owner %q (want user id or "me")`, raw)
		}
		return raw, nil
	}
}

// ownOnlyTickets mirrors the service rule at the transport edge so the cursor and the
// result set agree; the service still enforces it regardless of what a caller sends.
func (s *Server) ownOnlyTickets(r *http.Request) bool {
	a, ok := authFrom(r.Context())
	if !ok {
		return true
	}
	return tickets.OwnOnlyFor(a.Actor, a.Grant)
}

func (s *Server) handleListMacros(w http.ResponseWriter, r *http.Request) {
	out, err := s.Tickets.ListMacros(r.Context())
	if err != nil {
		if !writeTicketError(w, r, err) {
			s.serverError(w, r, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"macros": out})
}

func (s *Server) handleUpsertMacro(w http.ResponseWriter, r *http.Request) {
	var body tickets.MacroInput
	if !decodeJSON(w, r, &body) {
		return
	}
	out, err := s.Tickets.UpsertMacro(r.Context(), body)
	if err != nil {
		if !writeTicketError(w, r, err) {
			s.serverError(w, r, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"macro": out})
}

func (s *Server) handleDeleteMacro(w http.ResponseWriter, r *http.Request) {
	if err := s.Tickets.DeleteMacro(r.Context(), chi.URLParam(r, "id")); err != nil {
		if !writeTicketError(w, r, err) {
			s.serverError(w, r, err)
		}
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleApplyMacro(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Macro  string `json:"macro"`
		DryRun bool   `json:"dry_run"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	out, err := s.Tickets.ApplyMacro(r.Context(), chi.URLParam(r, "id"), body.Macro, body.DryRun)
	if err != nil {
		if !writeTicketError(w, r, err) {
			s.serverError(w, r, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleListChecklist(w http.ResponseWriter, r *http.Request) {
	out, err := s.Tickets.ListChecklist(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		if !writeTicketError(w, r, err) {
			s.serverError(w, r, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": out})
}

func (s *Server) handleUpsertChecklist(w http.ResponseWriter, r *http.Request) {
	var body tickets.ChecklistInput
	if !decodeJSON(w, r, &body) {
		return
	}
	out, err := s.Tickets.UpsertChecklistItem(r.Context(), chi.URLParam(r, "id"), body)
	if err != nil {
		if !writeTicketError(w, r, err) {
			s.serverError(w, r, err)
		}
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

func (s *Server) handleToggleChecklist(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Done bool `json:"done"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	out, err := s.Tickets.ToggleChecklistItem(r.Context(), chi.URLParam(r, "id"), chi.URLParam(r, "item"), body.Done)
	if err != nil {
		if !writeTicketError(w, r, err) {
			s.serverError(w, r, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleDeleteChecklist(w http.ResponseWriter, r *http.Request) {
	if err := s.Tickets.DeleteChecklistItem(r.Context(), chi.URLParam(r, "id"), chi.URLParam(r, "item")); err != nil {
		if !writeTicketError(w, r, err) {
			s.serverError(w, r, err)
		}
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleListTimeEntries(w http.ResponseWriter, r *http.Request) {
	out, err := s.Tickets.ListTimeEntries(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		if !writeTicketError(w, r, err) {
			s.serverError(w, r, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": out})
}

func (s *Server) handleLogTime(w http.ResponseWriter, r *http.Request) {
	var body tickets.TimeLogInput
	if !decodeJSON(w, r, &body) {
		return
	}
	out, err := s.Tickets.LogTime(r.Context(), chi.URLParam(r, "id"), body)
	if err != nil {
		if !writeTicketError(w, r, err) {
			s.serverError(w, r, err)
		}
		return
	}
	writeJSON(w, http.StatusCreated, out)
}
