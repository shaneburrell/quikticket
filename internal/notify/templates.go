package notify

import (
	"bytes"
	"strings"
	"text/template"
)

// Data is what a notification template may render. Keeping one shape for every kind
// is what makes translation a matter of swapping the template map, not the code.
type Data struct {
	Tenant    string
	Number    string
	Title     string
	Type      string
	Status    string
	Detail    string // human sentence about what happened ("moved to Resolved")
	ActorName string
	Link      string
}

// kind templates, keyed by "kind" (the notifications.kind column). English today;
// the map is the seam for i18n later (kind+locale → template).
var templates = map[string]struct{ title, body string }{
	"ticket_created": {
		"{{.Number}} created: {{.Title}}",
		"{{if .ActorName}}{{.ActorName}} {{end}}opened {{.Number}} ({{.Type}}, {{.Status}}): {{.Title}}\n{{.Link}}",
	},
	"ticket_assigned": {
		"Assigned to you: {{.Number}} {{.Title}}",
		"{{if .ActorName}}{{.ActorName}} {{end}}put {{.Number}} on your queue ({{.Status}}, priority {{.Detail}}).\n{{.Link}}",
	},
	"ticket_commented": {
		"New comment on {{.Number}}: {{.Title}}",
		"{{if .ActorName}}{{.ActorName}} {{end}}commented on {{.Number}}: {{.Detail}}\n{{.Link}}",
	},
	"ticket_transitioned": {
		"{{.Number}} {{.Detail}}",
		"{{if .ActorName}}{{.ActorName}} {{end}}moved {{.Number}} ({{.Title}}) — {{.Detail}}.\n{{.Link}}",
	},
	"ticket_priority": {
		"Priority changed on {{.Number}}: {{.Title}}",
		"{{if .ActorName}}{{.ActorName}} {{end}}changed the priority of {{.Number}} to {{.Detail}}.\n{{.Link}}",
	},
	"ticket_watched": {
		"Activity on {{.Number}}: {{.Title}}",
		"{{if .ActorName}}{{.ActorName}} {{end}}{{.Detail}} {{.Number}} ({{.Status}}).\n{{.Link}}",
	},
	"sla_breached": {
		"SLA breached on {{.Number}}: {{.Title}}",
		"The {{.Detail}} target for {{.Number}} breached.{{if .ActorName}} See who owns it now.{{end}}\n{{.Link}}",
	},
	"sla_escalated": {
		"Escalated to your team: {{.Number}} {{.Title}}",
		"{{.Detail}} target breached on {{.Number}} and it landed with your team. Time to jump in.\n{{.Link}}",
	},
	"change_updated": {
		"Change {{.Number}}: {{.Title}}",
		"{{.Number}} ({{.Title}}) — {{.Detail}}\n{{.Link}}",
	},
	"problem_updated": {
		"Problem {{.Number}}: {{.Title}}",
		"{{.Number}} ({{.Title}}) — {{.Detail}}\n{{.Link}}",
	},
	"incident_declared": {
		"MAJOR INCIDENT {{.Number}}: {{.Title}}",
		"{{if .ActorName}}{{.ActorName}} {{end}}declared a major incident on {{.Number}} — {{.Detail}}.\n{{.Link}}",
	},
	"incident_update": {
		"Incident {{.Number}} update: {{.Title}}",
		"{{.Number}} — {{.Detail}}\n{{.Link}}",
	},
	"incident_resolved": {
		"Incident {{.Number}} resolved: {{.Title}}",
		"{{.Number}} — {{.Detail}}\n{{.Link}}",
	},
	"incident_pir_complete": {
		"PIR complete: {{.Number}} {{.Title}}",
		"Post-incident review for {{.Number}} is closed out — {{.Detail}}.\n{{.Link}}",
	},
	"approval_requested": {
		"Approval needed: {{.Number}} {{.Title}}",
		"A change is waiting for your decision: {{.Title}} — {{.Detail}}.\n{{.Link}}",
	},
	"approval_escalated": {
		"Escalated approval: {{.Number}} {{.Title}}",
		"An approval nobody decided in time landed on your desk: {{.Title}} — {{.Detail}}.\n{{.Link}}",
	},
	"order_requested": {
		"Order approval needed: {{.Number}}",
		"A catalog order awaits a manager: {{.Title}} — {{.Detail}}.\n{{.Link}}",
	},
	"order_approved": {
		"Order approved: {{.Number}}",
		"Your order {{.Number}} was approved. {{.Detail}}\n{{.Link}}",
	},
	"order_rejected": {
		"Order rejected: {{.Number}}",
		"Your order {{.Number}} was rejected. {{.Detail}}\n{{.Link}}",
	},
	"order_fulfilled": {
		"Order fulfilled: {{.Number}}",
		"Your order {{.Number}} is being fulfilled. {{.Detail}}\n{{.Link}}",
	},
	"sla_warned": {
		"SLA warning on {{.Number}}: {{.Title}}",
		"The {{.Detail}} target for {{.Number}} is close to breaching — act now to stay in SLA.\n{{.Link}}",
	},
}

// Render produces (title, body) for a kind; unknown kinds fall back to a generic
// line rather than dropping the notification — silence is the worst outcome.
func render(kind string, d Data) (string, string) {
	t, ok := templates[kind]
	if !ok {
		t = struct{ title, body string }{"{{.Number}} {{.Detail}}", "{{.Detail}} {{.Number}}\n{{.Link}}"}
	}
	return mustExec(t.title, d), mustExec(t.body, d)
}

func mustExec(text string, d Data) string {
	tpl, err := template.New("n").Parse(text)
	if err != nil {
		return strings.TrimSpace(text)
	}
	var sb bytes.Buffer
	if err := tpl.Execute(&sb, d); err != nil {
		return strings.TrimSpace(text)
	}
	return sb.String()
}
