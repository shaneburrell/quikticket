import { actionFail, apiGet, apiSend, csrfFrom } from '#lib/server/api';
import { hasPerm, redirectAnonymous, whoami } from '#lib/server/auth';
import type { GroupRow, QueueRow, TicketPage } from '#lib/types';
import type { Actions, PageServerLoad } from './$types';

export interface RoutingGroup extends GroupRow {
	/** Rotation blob from GET /groups/workload. Round-tripped so a save does not wipe it. */
	on_call?: unknown;
}

export interface RuleActions {
	queue?: string;
	group?: string;
	assign?: string;
	priority?: string;
	category?: string;
	fields?: Record<string, unknown>;
}

export interface RoutingRuleView {
	id: string;
	name: string;
	description: string;
	sort: number;
	is_active: boolean;
	stop_on_match: boolean;
	conditions: unknown;
	actions: RuleActions;
}

export interface PersonOption {
	user_id: string;
	name: string;
	email: string;
}

/** The "then" half of an automation (routing.Actions). */
export interface AutomationActions extends RuleActions {
	status?: string;
	add_tags?: string[];
	comment?: string;
}

/** Post-create automation rule (GET /api/v1/automations). */
export interface AutomationView {
	id: string;
	name: string;
	description: string;
	trigger: string;
	sort: number;
	is_active: boolean;
	stop_on_match: boolean;
	conditions: unknown[];
	actions: AutomationActions;
	updated_at?: string;
}

/** One rule evaluated by POST /api/v1/routing/simulate. */
export interface SimulationStep {
	phase: string;
	rule_id?: string;
	rule_name: string;
	matched: boolean;
	reason: string;
	applied?: Record<string, unknown>;
	stop_on_match?: boolean;
}

export interface SimulationResult {
	queue?: string;
	group?: string;
	assignee_id?: string;
	priority: string;
	category?: string;
	steps: SimulationStep[] | null;
}

const AUTOMATION_TRIGGERS = new Set(['ticket_updated', 'comment_added', 'status_changed', 'schedule_hourly']);

function str(v: unknown): string {
	return typeof v === 'string' ? v : '';
}

function asActions(raw: unknown): RuleActions {
	if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return {};
	const a = raw as Record<string, unknown>;
	const fields = a.fields;
	return {
		queue: str(a.queue),
		group: str(a.group),
		assign: str(a.assign),
		priority: str(a.priority),
		category: str(a.category),
		fields:
			fields && typeof fields === 'object' && !Array.isArray(fields)
				? (fields as Record<string, unknown>)
				: undefined
	};
}

function addPerson(
	people: Map<string, PersonOption>,
	id: string,
	name: string,
	email: string
) {
	const user_id = id.trim();
	if (!user_id) return;
	const prev = people.get(user_id);
	people.set(user_id, {
		user_id,
		name: name.trim() || prev?.name || '',
		email: email.trim() || prev?.email || ''
	});
}

export const load: PageServerLoad = async ({ request, url, parent }) => {
	const cookie = request.headers.get('cookie');
	const queue = url.searchParams.get('queue') ?? '';
	const [queues, workload, tickets, rules, automations, me, layout] = await Promise.all([
		apiGet<{ queues: QueueRow[] }>('/api/v1/queues', { cookie }),
		apiGet<{ groups: RoutingGroup[] }>('/api/v1/groups/workload', { cookie }),
		apiGet<TicketPage>(
			`/api/v1/tickets?open=true&limit=50${queue ? `&queue=${encodeURIComponent(queue)}` : ''}`,
			{ cookie }
		),
		apiGet<{ rules: RoutingRuleView[] }>('/api/v1/routing-rules', { cookie }),
		apiGet<{ automations: AutomationView[] | null }>('/api/v1/automations', { cookie }),
		whoami(cookie),
		parent()
	]);
	redirectAnonymous(layout.user ?? me, url, [queues, workload, tickets, rules, automations]);
	// The list endpoints only need routing:read. Forms are routing:manage,
	// asked of whoami rather than guessed from the role name.
	const writer = hasPerm(me, 'routing:manage');
	const canAssign = hasPerm(me, 'tickets:update') || hasPerm(me, 'tickets:transition') || writer;
	const groups = (workload.ok ? workload.data.groups : []).map((g) => ({
		...g,
		on_call: g.on_call ?? {}
	}));
	const people = new Map<string, PersonOption>();
	for (const g of groups) {
		for (const m of g.members ?? []) addPerson(people, m.user_id, m.name, m.email);
	}
	if (me?.user_id) addPerson(people, me.user_id, me.name ?? '', me.email ?? '');
	const automationRows = (automations.ok ? automations.data.automations ?? [] : []).map((a) => ({
		id: a.id,
		name: a.name,
		description: a.description ?? '',
		trigger: a.trigger,
		sort: a.sort ?? 0,
		is_active: a.is_active,
		stop_on_match: a.stop_on_match,
		conditions: Array.isArray(a.conditions) ? a.conditions : [],
		actions: a.actions && typeof a.actions === 'object' && !Array.isArray(a.actions) ? a.actions : {},
		updated_at: a.updated_at
	}));
	const ruleRows = (rules.ok ? rules.data.rules ?? [] : []).map((r) => ({
		id: r.id,
		name: r.name,
		description: r.description ?? '',
		sort: r.sort ?? 0,
		is_active: r.is_active,
		stop_on_match: r.stop_on_match,
		conditions: r.conditions ?? [],
		actions: asActions(r.actions)
	}));
	return {
		queues: queues.ok ? queues.data.queues : [],
		groups,
		tickets: tickets.ok ? tickets.data.items : [],
		ticketsError: tickets.ok ? null : tickets.error,
		selected: queue,
		rules: ruleRows,
		automations: automationRows,
		people: [...people.values()].sort((a, b) => a.name.localeCompare(b.name)),
		writer,
		canAssign,
		meId: me?.user_id ?? '',
		meName: me?.name ?? me?.email ?? ''
	};
};

function onCallFrom(f: FormData): { on_call: unknown } | { error: string } {
	const raw = String(f.get('on_call') ?? '').trim();
	if (!raw) return { on_call: {} };
	let on_call: unknown;
	try {
		on_call = JSON.parse(raw);
	} catch {
		return { error: 'The on-call rotation could not be read, so nothing was saved.' };
	}
	if (on_call == null || typeof on_call !== 'object' || Array.isArray(on_call)) {
		return { error: 'The on-call rotation must be a JSON object, so nothing was saved.' };
	}
	return { on_call };
}

const STRATEGIES = new Set(['manual', 'round_robin', 'least_loaded', 'on_call']);

function groupPayload(
	f: FormData,
	members: { user_id: string; role: string }[] | undefined
): { name: string; body: Record<string, unknown> } | { error: string } {
	const name = String(f.get('name') ?? '').trim();
	if (name.length < 2) return { error: 'Group name must be at least 2 characters.' };
	const strategy = String(f.get('strategy') ?? 'round_robin').trim();
	if (!STRATEGIES.has(strategy)) return { error: 'Strategy must be manual, round_robin, least_loaded, or on_call.' };
	const oc = onCallFrom(f);
	if ('error' in oc) return oc;
	const body: Record<string, unknown> = {
		name,
		description: String(f.get('description') ?? ''),
		strategy,
		is_active: f.get('is_active') === 'on',
		on_call: oc.on_call
	};
	if (members) body.members = members;
	return { name, body };
}

function roster(f: FormData): { user_id: string; role: string }[] | { error: string } {
	const ids = f.getAll('member_id').map((v) => String(v).trim());
	const roles = f.getAll('member_role').map((v) => String(v));
	const removed = new Set(f.getAll('member_remove').map((v) => String(v).trim()));
	const byId = new Map<string, string>();
	for (let i = 0; i < ids.length; i++) {
		const id = ids[i];
		if (!id || removed.has(id)) continue;
		byId.set(id, roles[i] === 'lead' ? 'lead' : 'member');
	}
	const add = String(f.get('add_user_id') ?? '').trim();
	if (add) {
		if (add.includes('@')) return { error: 'Add a member by user id. An email address is not a user id.' };
		byId.set(add, String(f.get('add_role') ?? '') === 'lead' ? 'lead' : 'member');
	}
	return [...byId.entries()].map(([user_id, role]) => ({ user_id, role }));
}

async function putGroup(
	request: Request,
	cookies: { get(name: string): string | undefined },
	name: string,
	body: Record<string, unknown>
) {
	await apiSend('PUT', `/api/v1/groups/${encodeURIComponent(name)}`, body, {
		cookie: request.headers.get('cookie'),
		csrf: csrfFrom(cookies, request)
	});
}

function jsonArray(raw: string, label: string): { value: unknown[] } | { error: string } {
	const s = raw.trim();
	if (!s) return { value: [] };
	let value: unknown;
	try {
		value = JSON.parse(s);
	} catch {
		return { error: `${label} must be a JSON array.` };
	}
	if (!Array.isArray(value)) return { error: `${label} must be a JSON array.` };
	return { value };
}

function jsonObject(raw: string, label: string): { value?: Record<string, unknown> } | { error: string } {
	const s = raw.trim();
	if (!s) return {};
	let value: unknown;
	try {
		value = JSON.parse(s);
	} catch {
		return { error: `${label} must be a JSON object.` };
	}
	if (value == null || typeof value !== 'object' || Array.isArray(value)) {
		return { error: `${label} must be a JSON object.` };
	}
	return { value: value as Record<string, unknown> };
}

const ASSIGNS = new Set(['', 'group_strategy', 'round_robin', 'least_loaded', 'on_call', 'lead', 'keep']);
const PRIORITIES = new Set(['', 'critical', 'high', 'medium', 'low']);

function commaList(raw: string): string[] {
	return raw
		.split(',')
		.map((s) => s.trim())
		.filter(Boolean);
}

/** Validated body for POST /api/v1/automations (routing.AutomationInput). */
function automationBody(f: FormData): { body: Record<string, unknown> } | { error: string } {
	const name = String(f.get('name') ?? '').trim();
	if (name.length < 2) return { error: 'Automation name must be at least 2 characters.' };
	const trigger = String(f.get('trigger') ?? 'ticket_updated').trim();
	if (!AUTOMATION_TRIGGERS.has(trigger)) return { error: 'Trigger must be ticket_updated, comment_added, status_changed, or schedule_hourly.' };
	const sortRaw = String(f.get('sort') ?? '').trim();
	const sort = sortRaw ? Number(sortRaw) : 100;
	if (!Number.isInteger(sort)) return { error: 'Sort must be a whole number.' };
	const conditions = jsonArray(String(f.get('conditions') ?? ''), 'Conditions');
	if ('error' in conditions) return conditions;
	const assign = String(f.get('assign') ?? '').trim();
	if (!ASSIGNS.has(assign)) return { error: 'Unknown assign strategy.' };
	const priority = String(f.get('priority') ?? '').trim();
	if (!PRIORITIES.has(priority)) return { error: 'Priority must be critical, high, medium, or low.' };
	const actions: Record<string, unknown> = {};
	for (const key of ['queue', 'group', 'category', 'status', 'comment'] as const) {
		const v = String(f.get(key) ?? '').trim();
		if (v) actions[key] = v;
	}
	if (assign) actions.assign = assign;
	if (priority) actions.priority = priority;
	const tags = commaList(String(f.get('add_tags') ?? ''));
	if (tags.length) actions.add_tags = tags;
	if (!Object.keys(actions).length) return { error: 'Give the automation at least one action.' };
	return {
		body: {
			name,
			description: String(f.get('description') ?? ''),
			trigger,
			sort,
			is_active: f.get('is_active') === 'on',
			stop_on_match: f.get('stop_on_match') === 'on',
			conditions: conditions.value,
			actions
		}
	};
}

export const actions: Actions = {
	assignMe: async ({ request, cookies }) => {
		const f = await request.formData();
		const ticket = String(f.get('ticket') ?? '').trim();
		if (!ticket) return actionFail({ status: 400, message: 'Missing ticket reference.' });
		const cookie = request.headers.get('cookie');
		const me = await whoami(cookie);
		if (!me?.user_id) return actionFail({ status: 400, message: 'Sign in first to claim a ticket.' }, { ticket });
		try {
			await apiSend(
				'PATCH',
				`/api/v1/tickets/${encodeURIComponent(ticket)}`,
				{ assignee_id: me.user_id },
				{ cookie, csrf: csrfFrom(cookies, request) }
			);
			return { ok: `Assigned ${ticket} to you.` };
		} catch (err) {
			return actionFail(err, { ticket });
		}
	},
	savegroup: async ({ request, cookies }) => {
		const f = await request.formData();
		const name = String(f.get('name') ?? '').trim();
		const description = String(f.get('description') ?? '');
		const strategy = String(f.get('strategy') ?? 'round_robin').trim();
		const extra = String(f.get('add_user_id') ?? '').trim();
		let members: { user_id: string; role: string }[] | undefined;
		if (extra) {
			const listed = roster(f);
			if ('error' in listed) return actionFail({ status: 400, message: listed.error }, { name, description, strategy, add_user_id: extra });
			members = listed;
		}
		const built = groupPayload(f, members);
		if ('error' in built) return actionFail({ status: 400, message: built.error }, { name, description, strategy, add_user_id: extra });
		try {
			await putGroup(request, cookies, built.name, built.body);
			return { ok: `Group ${built.name} saved.` };
		} catch (err) {
			return actionFail(err, { name, description, strategy, add_user_id: extra });
		}
	},
	savemembers: async ({ request, cookies }) => {
		const f = await request.formData();
		const name = String(f.get('name') ?? '').trim();
		const add_user_id = String(f.get('add_user_id') ?? '').trim();
		const listed = roster(f);
		if ('error' in listed) return actionFail({ status: 400, message: listed.error }, { name, add_user_id });
		const built = groupPayload(f, listed);
		if ('error' in built) return actionFail({ status: 400, message: built.error }, { name, add_user_id });
		try {
			await putGroup(request, cookies, built.name, built.body);
			return { ok: `Members of ${built.name} saved.` };
		} catch (err) {
			return actionFail(err, { name, add_user_id });
		}
	},
	savequeue: async ({ request, cookies }) => {
		const f = await request.formData();
		const name = String(f.get('name') ?? '').trim();
		const description = String(f.get('description') ?? '');
		const group = String(f.get('group') ?? '').trim();
		const sortRaw = String(f.get('sort') ?? '').trim();
		if (name.length < 2) return actionFail({ status: 400, message: 'Queue name must be at least 2 characters.' }, { name, description, group, sort: sortRaw });
		let sort = 100;
		if (sortRaw) {
			sort = Number(sortRaw);
			if (!Number.isInteger(sort)) return actionFail({ status: 400, message: 'Sort must be a whole number.' }, { name, description, group, sort: sortRaw });
		}
		const body: Record<string, unknown> = {
			name,
			description,
			group,
			sort,
			is_active: f.get('is_active') === 'on',
			restricted: f.get('restricted') === 'on'
		};
		try {
			await apiSend('PUT', `/api/v1/queues/${encodeURIComponent(name)}`, body, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
			return { ok: `Queue ${name} saved.` };
		} catch (err) {
			return actionFail(err, { name, description, group, sort: sortRaw });
		}
	},
	delqueue: async ({ request, cookies }) => {
		const f = await request.formData();
		const id = String(f.get('queue_id') ?? '').trim();
		if (!id) return actionFail({ status: 400, message: 'Missing queue id, so nothing was deleted.' }, { queue_id: id });
		try {
			await apiSend('DELETE', `/api/v1/queues/${encodeURIComponent(id)}`, {}, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
			return { ok: 'Queue deleted. Tickets that were in it stay open, unqueued.' };
		} catch (err) {
			return actionFail(err, { queue_id: id });
		}
	},
	saverule: async ({ request, cookies }) => {
		const f = await request.formData();
		const name = String(f.get('name') ?? '').trim();
		const description = String(f.get('description') ?? '');
		const sortRaw = String(f.get('sort') ?? '').trim();
		const condRaw = String(f.get('conditions') ?? '');
		const fieldsRaw = String(f.get('fields') ?? '');
		const assign = String(f.get('assign') ?? '').trim();
		const priority = String(f.get('priority') ?? '').trim();
		const queue = String(f.get('queue') ?? '').trim();
		const group = String(f.get('group') ?? '').trim();
		const category = String(f.get('category') ?? '').trim();
		const submitted = {
			name,
			description,
			sort: sortRaw,
			conditions: condRaw,
			fields: fieldsRaw,
			assign,
			priority,
			queue,
			group,
			category
		};
		if (name.length < 2) return actionFail({ status: 400, message: 'Rule name must be at least 2 characters.' }, submitted);
		let sort = 100;
		if (sortRaw) {
			sort = Number(sortRaw);
			if (!Number.isInteger(sort)) return actionFail({ status: 400, message: 'Sort must be a whole number.' }, submitted);
		}
		const conditions = jsonArray(condRaw, 'Conditions');
		if ('error' in conditions) return actionFail({ status: 400, message: conditions.error }, submitted);
		const fields = jsonObject(fieldsRaw, 'Fields');
		if ('error' in fields) return actionFail({ status: 400, message: fields.error }, submitted);
		if (!ASSIGNS.has(assign)) return actionFail({ status: 400, message: 'Unknown assign strategy.' }, submitted);
		if (!PRIORITIES.has(priority)) return actionFail({ status: 400, message: 'Priority must be critical, high, medium, or low.' }, submitted);
		const actions: Record<string, unknown> = {};
		if (queue) actions.queue = queue;
		if (group) actions.group = group;
		if (assign) actions.assign = assign;
		if (priority) actions.priority = priority;
		if (category) actions.category = category;
		if (fields.value && Object.keys(fields.value).length) actions.fields = fields.value;
		const body: Record<string, unknown> = {
			name,
			description,
			sort,
			is_active: f.get('is_active') === 'on',
			stop_on_match: f.get('stop_on_match') === 'on',
			conditions: conditions.value,
			actions
		};
		try {
			await apiSend('PUT', `/api/v1/routing-rules/${encodeURIComponent(name)}`, body, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
			return { ok: `Rule ${name} saved.` };
		} catch (err) {
			return actionFail(err, submitted);
		}
	},
	delrule: async ({ request, cookies }) => {
		const f = await request.formData();
		const id = String(f.get('rule_id') ?? '').trim();
		if (!id) return actionFail({ status: 400, message: 'Missing rule id, so nothing was deleted.' }, { rule_id: id });
		try {
			await apiSend('DELETE', `/api/v1/routing-rules/${encodeURIComponent(id)}`, {}, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
			return { ok: 'Routing rule deleted. Tickets already routed stay where they are.' };
		} catch (err) {
			return actionFail(err, { rule_id: id });
		}
	},
	saveAutomation: async ({ request, cookies }) => {
		const f = await request.formData();
		const submitted = Object.fromEntries(
			['name', 'description', 'trigger', 'sort', 'conditions', 'queue', 'group', 'assign', 'priority', 'category', 'status', 'add_tags', 'comment'].map(
				(k) => [`auto_${k}`, String(f.get(k) ?? '')]
			)
		);
		const built = automationBody(f);
		if ('error' in built) return actionFail({ status: 400, message: built.error }, submitted);
		try {
			await apiSend('POST', '/api/v1/automations', built.body, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
			return { ok: `Automation ${String(built.body.name)} saved.` };
		} catch (err) {
			return actionFail(err, submitted);
		}
	},
	// Upsert is keyed by name, so a toggle re-sends the stored rule with is_active flipped.
	toggleAutomation: async ({ request, cookies }) => {
		const f = await request.formData();
		const id = String(f.get('automation_id') ?? '').trim();
		const cookie = request.headers.get('cookie');
		const list = await apiGet<{ automations: AutomationView[] | null }>('/api/v1/automations', { cookie });
		if (!list.ok) return actionFail({ status: list.status || 502, message: list.detail });
		const rule = (list.data.automations ?? []).find((a) => a.id === id);
		if (!rule) return actionFail({ status: 404, message: 'That automation no longer exists. Reload the page.' });
		try {
			await apiSend(
				'POST',
				'/api/v1/automations',
				{
					name: rule.name,
					description: rule.description ?? '',
					trigger: rule.trigger,
					sort: rule.sort,
					is_active: !rule.is_active,
					stop_on_match: rule.stop_on_match,
					conditions: rule.conditions ?? [],
					actions: rule.actions ?? {}
				},
				{ cookie, csrf: csrfFrom(cookies, request) }
			);
			return { ok: `Automation ${rule.name} ${rule.is_active ? 'paused' : 'enabled'}.` };
		} catch (err) {
			return actionFail(err);
		}
	},
	deleteAutomation: async ({ request, cookies }) => {
		const f = await request.formData();
		const id = String(f.get('automation_id') ?? '').trim();
		if (!id) return actionFail({ status: 400, message: 'Missing automation id, so nothing was deleted.' });
		try {
			await apiSend('DELETE', `/api/v1/automations/${encodeURIComponent(id)}`, {}, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
			return { ok: 'Automation deleted. Changes it already made to tickets stay.' };
		} catch (err) {
			return actionFail(err, { automation_id: id });
		}
	},
	simulateRouting: async ({ request, cookies }) => {
		const f = await request.formData();
		const sim = {
			sim_title: String(f.get('title') ?? '').trim(),
			sim_type: String(f.get('type') ?? '').trim(),
			sim_priority: String(f.get('priority') ?? '').trim(),
			sim_category: String(f.get('category') ?? '').trim(),
			sim_tags: String(f.get('tags') ?? '').trim()
		};
		if (!sim.sim_title) return actionFail({ status: 400, message: 'Give the sample ticket a title.' }, sim);
		if (!PRIORITIES.has(sim.sim_priority)) return actionFail({ status: 400, message: 'Priority must be critical, high, medium, or low.' }, sim);
		const body: Record<string, unknown> = { title: sim.sim_title };
		if (sim.sim_type) body.type = sim.sim_type;
		if (sim.sim_priority) body.priority = sim.sim_priority;
		if (sim.sim_category) body.category = sim.sim_category;
		const tags = commaList(sim.sim_tags);
		if (tags.length) body.tags = tags;
		try {
			const simulation = await apiSend<SimulationResult>('POST', '/api/v1/routing/simulate', body, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
			return { ...sim, simulation: { ...simulation, steps: simulation.steps ?? [] } };
		} catch (err) {
			return actionFail(err, sim);
		}
	}
};
