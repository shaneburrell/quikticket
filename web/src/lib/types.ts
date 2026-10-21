export interface VersionInfo {
	version: string;
	commit: string;
	date: string;
	go: string;
}

export interface Stats {
	postgres: string;
	tenants: number;
	users: number;
	memberships: number;
	seeded: boolean;
}

export interface Readyz {
	status: string;
	dependencies: Record<string, string>;
}

export interface Whoami {
	authenticated: boolean;
	user_id?: string;
	email?: string;
	name?: string;
	title?: string;
	phone?: string;
	locale?: string;
	timezone?: string;
	role?: string;
	tenant?: string;
	tenant_id?: string;
	via?: string;
	permissions?: string[];
	scopes?: string[];
	note?: string;
}

export interface TokenInfo {
	id: string;
	name: string;
	prefix: string;
	scopes: string[];
	user_id: string;
	last_used_at?: string;
	expires_at?: string;
	created_at: string;
}

export interface RoleInfo {
	name: string;
	description: string;
	builtin: boolean;
	effective_permissions: string[];
	custom_permissions: string[];
}

// --- Day 4: routing, queues, notifications -------------------------------------

export interface NotifItem {
	id: string;
	kind: string;
	title: string;
	body?: string;
	link?: string;
	entity_id?: string;
	read_at?: string;
	created_at: string;
}

export interface NotifInbox {
	items: NotifItem[];
	unread: number;
}

export interface WebhookEndpoint {
	id: string;
	name: string;
	url: string;
	events: string[];
	platform: string; // generic | slack | msteams
	is_active: boolean;
	last_error?: string;
	last_success_at?: string;
}

export interface NotifPrefs {
	channels: Record<string, boolean>;
	digest: string;
	quiet_hours?: Record<string, string>;
	updated_at?: string;
}

export interface QueueRow {
	id: string;
	name: string;
	description?: string;
	group_name?: string;
	is_active: boolean;
	restricted?: boolean;
	sort: number;
	open_count: number;
}

export interface MemberLoad {
	user_id: string;
	email: string;
	name: string;
	member_role: string;
	open_tickets: number;
}

export interface GroupRow {
	id: string;
	name: string;
	description?: string;
	strategy: string;
	is_active: boolean;
	member_count: number;
	lead_name?: string;
	open_tickets: number;
	members?: MemberLoad[];
}

export interface TicketRow {
	id: string;
	number: string;
	ticket_type: string;
	ticket_type_label?: string;
	status: string;
	status_category?: string;
	title: string;
	impact?: string;
	urgency?: string;
	priority: string;
	category?: string;
	subcategory?: string;
	tags?: string[];
	queue_name?: string;
	group_name?: string;
	requester_name?: string;
	assignee_name?: string;
	source?: string;
	requester_id?: string;
	merged_into_id?: string | null;
	merged_into_number?: string | null;
	version: number;
	created_at: string;
	updated_at?: string;
	due_at?: string | null;
	resolved_at?: string | null;
}

export interface TicketPage {
	items: TicketRow[];
	count?: number;
	next_cursor?: string | null;
	has_more?: boolean;
}

/** A server-backed list view (GET /api/v1/saved-views). Own views plus views shared by teammates. */
export interface SavedView {
	id: string;
	owner_id: string;
	name: string;
	domain: string;
	/** Query-string filters as a JSON object; MCP callers may store non-string values. */
	query_params: Record<string, unknown> | null;
	columns: string[] | null;
	view_mode: string;
	is_shared: boolean;
	created_at: string;
	updated_at: string;
}

/** One workflow state, merged across ticket types, as list filters and the board need it. */
export interface WorkflowStatus {
	name: string;
	label: string;
	category: string;
	is_final: boolean;
	sort: number;
}

/** A permitted move between two status names inside one ticket type. */
export interface WorkflowEdge {
	from: string;
	to: string;
	label: string;
	comment_required: boolean;
	required_fields: string[];
}

/** The slice of /api/v1/ticket-schema the ticket list uses. `edges` is keyed by ticket type name. */
export interface TicketListSchema {
	statuses: WorkflowStatus[];
	types: { name: string; label: string }[];
	edges: Record<string, WorkflowEdge[]>;
}

export interface TransitionView {
	to: string;
	label: string;
	permission?: string;
	allowed: boolean;
	comment_required?: boolean;
	required_fields?: string[];
	missing_fields?: string[];
	reasons?: string[];
}

export interface TicketComment {
	id: string;
	body: string;
	visibility: string;
	kind?: string;
	author_name?: string;
	created_at: string;
}

export interface TicketLink {
	id: string;
	kind: string;
	target_number: string;
	target_title: string;
	target_status?: string;
}

export interface TicketDetail {
	ticket: TicketRow & { description?: string; custom_fields?: Record<string, unknown> };
	transitions: TransitionView[];
	comments: TicketComment[];
	links: TicketLink[];
	attachments?: { id: string; file_name?: string; name?: string; size?: number }[];
}

export interface ActivityRow {
	id: string;
	action: string;
	actor_email?: string;
	via?: string;
	field?: string;
	old_value?: string;
	new_value?: string;
	created_at: string;
}

export interface TicketSLAState {
	timers: SLATimer[];
}

export interface TicketCIChip {
	id: string;
	name: string;
	ci_type?: string;
	status?: string;
}

// Mirrors ai.Hit in internal/ai/service.go — id is the ticket UUID (the
// /tickets/[ref] route accepts ids as well as numbers).
export interface AISimilarHit {
	id: string;
	title: string;
	/** status category of the hit ticket, when the server includes it */
	extra?: string;
	score?: number;
}

export interface AITriage {
	engine: string;
	ticket_type?: string;
	category?: string;
	priority?: string;
	ci?: string;
	confidence?: number;
	duplicates?: AISimilarHit[];
}

export interface KBSuggest {
	articles: { number: string; title: string; slug?: string; space?: string }[];
}

export interface SLATimer {
	kind: string;
	policy: string;
	ticket_number?: string;
	ticket_title?: string;
	state: string;
	target_minutes: number;
	remaining_minutes: number;
	elapsed_percent: number;
	due_at?: string;
	breached_at?: string;
	warned: boolean;
	late: boolean;
}

export interface CalendarException {
	day: string;
	name?: string;
	kind: string; // off (holiday) | work (opened rest day)
	hours?: Record<string, { start: string; end: string }[]>;
}

export interface SLACalendar {
	id: string;
	name: string;
	description?: string;
	timezone: string;
	hours: Record<string, { start: string; end: string }[]>;
	is_active: boolean;
	exceptions?: CalendarException[];
}

export interface SLAPolicy {
	id: string;
	name: string;
	description?: string;
	sort: number;
	is_active: boolean;
	conditions: unknown;
	calendar?: string;
	first_response_minutes?: number;
	first_fix_minutes?: number;
	resolution_minutes?: number;
	warn_percent: number;
	pause_statuses: string[];
	escalate_group?: string;
	escalate_priority?: string;
}

export interface SLAReport {
	since: string;
	attainment_percent: number;
	completed_on_time: number;
	completed_late: number;
	open_breached: number;
	running: number;
	at_risk: number;
	aging: Record<string, number>;
	top_reasons?: { policy: string; kind: string; count: number }[];
}

// --- CMDB ---------------------------------------------------------------------

export interface CIType {
	id: string;
	name: string;
	class: string;
	description?: string;
	attributes: Record<string, unknown>;
	is_active: boolean;
}

export interface CI {
	id: string;
	ci_type_id: string;
	ci_type: string;
	class: string;
	sys_id?: string;
	name: string;
	description?: string;
	status: string;
	use_status: string;
	criticality: string;
	attributes: Record<string, unknown>;
	location?: string;
	owner_name?: string;
	support_group?: string;
	source: string;
	last_seen_at?: string;
	created_at: string;
	updated_at: string;
}

export interface CIRelation {
	id: string;
	source_id: string;
	source_name: string;
	source_class: string;
	target_id: string;
	target_name: string;
	target_class: string;
	relation: string;
	notes?: string;
}

export interface ImpactRow extends CI {
	depth: number;
	parent_id?: string;
	hard: boolean;
	via: string;
	breaks: string;
}

export interface BusinessService {
	id: string;
	name: string;
	description?: string;
	ci_id: string;
	ci_name: string;
	criticality: string;
	owner_name?: string;
	sla_policy?: string;
	is_active: boolean;
}

export interface MaintenanceWindow {
	id: string;
	name: string;
	description?: string;
	kind: string;
	start_at: string;
	end_at: string;
	ci_ids: string[];
}

export interface Asset {
	id: string;
	asset_tag: string;
	name: string;
	class: string;
	status: string;
	serial_number?: string;
	model?: string;
	vendor?: string;
	ci_name?: string;
	assigned_name?: string;
	location?: string;
	cost_center?: string;
	purchase_date?: string;
	warranty_expiry?: string;
	cost: number;
	contract_number?: string;
}

// --- Change management ------------------------------------------------------

export interface ChangeRow {
	id: string;
	number: string;
	short_description: string;
	description?: string;
	kind: string;
	state: string;
	risk: string;
	impact: string;
	ci_name?: string;
	model_name?: string;
	release_name?: string;
	owner_name?: string;
	scheduled_start?: string;
	scheduled_end?: string;
	implementation_plan?: string;
	backout_plan?: string;
	tasks: { desc: string; done: boolean }[] | unknown;
	verify_notes?: string;
	review_notes?: string;
	conflict_report: { windows: ConflictWindow[]; changes: OverlappingChange[] } | unknown;
	submitted_at?: string;
	implemented_at?: string;
	closed_at?: string;
	created_at: string;
	updated_at: string;
}

export interface ApprovalStep {
	id: string;
	step_no: number;
	label: string;
	approver_kind: string;
	approver_ref: string;
	quorum: number;
	state: string;
	due_at?: string;
	escalated_at?: string;
	decision_note?: string;
	approvals: number;
	my_turn?: boolean;
}

export interface ApprovalRequest {
	id?: string;
	state: string;
	subject?: string;
	steps: ApprovalStep[];
}

export interface ConflictWindow {
	id: string;
	name: string;
	kind: string;
	start_at: string;
	end_at: string;
	shares_ci: string;
}

export interface OverlappingChange {
	number: string;
	short_description: string;
	state: string;
	scheduled_end?: string;
}

export interface MyApproval {
	step_id: string;
	request_id: string;
	subject: string;
	label: string;
	due_at?: string;
	escalated: boolean;
}

export interface AuditRow {
	id: string;
	action: string;
	actor?: string;
	detail: unknown;
	created_at: string;
}

// --- Day 8: request catalog, knowledge base -----------------------------------

export interface CatalogOrderItem {
	id: string;
	item_id?: string;
	item_name: string;
	quantity: number;
	form_data: unknown;
	tasks: { desc: string; done: boolean; ticket?: string; change?: string }[] | null;
	state: string;
}

export interface CatalogOrder {
	id: string;
	number: string;
	requester_id: string;
	requester_name?: string;
	state: string;
	reason: string;
	cost_cents: number;
	request_ticket_id?: string;
	request_ticket_number?: string;
	approved_at?: string;
	fulfilled_at?: string;
	created_at: string;
	items: CatalogOrderItem[];
}

export interface KBSpace {
	id: string;
	name: string;
	description: string;
	is_private: boolean;
	article_count: number;
}

export interface KBArticle {
	id: string;
	space_id: string;
	space_name?: string;
	number: string;
	slug: string;
	title: string;
	body: string;
	state: string;
	kind: string; // 'article' | 'known_error' — set by the problem domain
	version: number;
	author?: string;
	published_at?: string;
	review_due?: string;
	views: number;
	helpful_yes: number;
	helpful_no: number;
	ci_ids: string[];
	ticket_types: string[];
	updated_at: string;
}

export interface KBVersion {
	version: number;
	title: string;
	changed_by: string;
	change_note: string;
	created_at: string;
}

// Generated from internal/openapi/openapi.yaml (make openapi-gen).
// Hand-written views above stay the app's working types; these prove the
// contract matches what the pages consume and are the base for new screens.
import type { components } from './api/schema';
export type ApiTicket = components['schemas']['Ticket'];
export type ApiProblem = components['schemas']['Problem'];

export interface ScorecardRow {
	agent_id: string;
	agent_name: string;
	agent_email?: string;
	role: string;
	resolved_in_window: number;
	open_now: number;
	avg_first_response_minutes?: number;
	avg_resolution_minutes?: number;
	sla_breaches_in_window: number;
	csat_average: number;
	csat_count: number;
}

export interface ReportScorecards {
	window_days: number;
	from: string;
	to: string;
	agents: ScorecardRow[];
}

export interface ReportSummary {
	window_days: number;
	from: string;
	to: string;
	tickets: {
		created: number;
		resolved: number;
		avg_first_response_minutes: number;
		backlog: number;
	};
	backlog_by_priority: Record<string, number>;
	sla: { attained: number; breached: number; attainment_pct: number };
	changes: { closed: number; cancelled: number; success_pct: number };
	csat: { average: number; count: number; distribution: number[] };
}

export interface TicketRatingView {
	your: { score: number; comment: string } | null;
	average: number;
	count: number;
}

export interface FieldDef {
	key: string;
	label: string;
	kind: string;
	/** normalized in load: every option has a value and a display label */
	options?: { label: string; value: string }[];
	help_text?: string;
}

export interface ImportRow {
	line: number;
	key: string;
	status: string;
	detail?: string;
	/** Paste-able accept path. Present when a user import stored an invite. */
	invite_link?: string;
}

/** One bulk-import verdict (users or tickets), shared by REST, MCP and the web. */
export interface ImportReport {
	dry_run: boolean;
	total: number;
	would_do: number;
	did: number;
	skipped: number;
	failed: number;
	rows: ImportRow[];
	note?: string;
}

export interface OnboardingItem {
	key: string;
	label: string;
	done: boolean;
	optional: boolean;
	detail: string;
	route?: string;
}

/** Live "what is left to set up" checklist — counts, never a stored flag. */
export interface OnboardingStatus {
	tenant: string;
	items: OnboardingItem[];
	complete: boolean;
}

/** One tenant feature flag: registry default merged with the tenant's override. */
export interface FeatureFlag {
	key: string;
	description: string;
	default: boolean;
	enabled: boolean;
	overridden: boolean;
	gate_route?: string;
}

// ---- Wave 4 & 5 entities (mirror the Go JSON views) ----

/** A post-create / scheduled automation rule (internal/repo AutomationRule). */
export interface AutomationRule {
	id: string;
	name: string;
	description: string;
	/** ticket_updated | comment_added | status_changed | schedule_hourly */
	trigger: string;
	sort: number;
	is_active: boolean;
	stop_on_match: boolean;
	conditions: unknown;
	actions: unknown;
	created_at: string;
	updated_at: string;
}

/** One rule evaluation recorded against a ticket. */
export interface RuleExecutionView {
	id?: string;
	phase: string;
	rule_id?: string | null;
	rule_name: string;
	matched: boolean;
	reason?: string;
	applied?: unknown;
	created_at?: string;
}

/** Why a ticket landed where it did: its routing outcome plus the rule trace. */
export interface TicketExplanation {
	ticket_id: string;
	number: string;
	queue?: string;
	group?: string;
	assignee?: string;
	priority: string;
	executions?: RuleExecutionView[];
}

export interface RuleStepTrace {
	phase: string;
	rule_id?: string;
	rule_name: string;
	matched: boolean;
	reason: string;
	applied?: Record<string, unknown>;
	stop_on_match?: boolean;
}

/** Dry-run routing outcome for a hypothetical ticket. */
export interface SimulateRoutingResult {
	queue?: string;
	group?: string;
	assignee_id?: string;
	priority: string;
	category?: string;
	steps: RuleStepTrace[];
}

export interface ChangeFreezeWindow {
	id: string;
	name: string;
	reason?: string;
	starts_at: string;
	ends_at: string;
	scope_service_id?: string;
	scope_service?: string;
	/** warn | block */
	enforcement: 'warn' | 'block' | string;
	created_by?: string;
	created_at: string;
}

export interface MonitoringAlert {
	id: string;
	fingerprint: string;
	source: string;
	status: string;
	severity: string;
	title: string;
	description?: string;
	ci_id?: string;
	ci_name?: string;
	ticket_id?: string;
	ticket_number?: string;
	occurrences: number;
	payload?: Record<string, unknown>;
	first_seen_at: string;
	last_seen_at: string;
	resolved_at?: string | null;
}

export interface AssetCustodyEntry {
	id: string;
	asset_id: string;
	action: string;
	user_id?: string;
	user_name?: string;
	actor_id?: string;
	actor_name?: string;
	condition?: string;
	note?: string;
	created_at: string;
}

export interface Contract {
	id: string;
	number: string;
	title: string;
	vendor?: string;
	kind: string;
	start_date?: string | null;
	end_date?: string | null;
	value: number;
	auto_renew: boolean;
	owner_id?: string | null;
	notes?: string;
}

export interface License {
	id: string;
	name: string;
	publisher?: string;
	part_number?: string;
	kind: string;
	seats: number;
	used_seats: number;
	expiry_date?: string | null;
	cost: number;
	contract_id?: string;
	notes?: string;
}

/** Another agent viewing/typing on the same ticket. */
export interface PresencePeer {
	user_id: string;
	name: string;
	/** viewing | typing */
	state: 'viewing' | 'typing' | string;
	updated_at: string;
}
