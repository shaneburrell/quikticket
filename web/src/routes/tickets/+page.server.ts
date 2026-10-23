import { redirect } from '@sveltejs/kit';
import { actionFail, apiGet, apiSend, csrfFrom, errMessage } from '#lib/server/api';
import { redirectAnonymous } from '#lib/server/auth';
import type {
	QueueRow,
	SavedView,
	TicketListSchema,
	TicketPage,
	TicketRow,
	WorkflowEdge,
	WorkflowStatus
} from '#lib/types';
import type { Actions, PageServerLoad } from './$types';

/** Validation failure: a 400 so the form is not treated as saved and keeps its input. */
const invalid = (message: string, values: Record<string, unknown> = {}) =>
	actionFail({ status: 400, body: { message } }, values);

type BulkItem = { id?: string; number?: string; ok?: boolean; error?: string };
type BulkReply = { failed?: number; succeeded?: number; items?: BulkItem[] };

/** id=INC-1,id=INC-2 from the list, so a rejection can name the ticket. */
function refLabels(raw: string): Map<string, string> {
	const labels = new Map<string, string>();
	for (const part of raw.split(',')) {
		const sep = part.indexOf('=');
		if (sep <= 0) continue;
		const id = part.slice(0, sep).trim();
		const number = part.slice(sep + 1).trim();
		if (id && number) labels.set(id, number);
	}
	return labels;
}

function bulkFailure(res: BulkReply, labels: Map<string, string>): string {
	const bad = (res.items ?? []).filter((item) => item.ok === false);
	const lines = bad.map((item) => {
		const who = item.number || labels.get(item.id ?? '') || item.id || 'ticket';
		return `${who}: ${item.error || 'rejected'}`;
	});
	const detail = lines.length ? lines.join('; ') : `${res.failed ?? 0} not updated.`;
	const ok = res.succeeded ?? 0;
	return ok > 0 ? `${detail} (${ok} updated)` : detail;
}

// The API's sort whitelist (internal/tickets/filter.go SortFields). It has no
// due_at, and an unknown key silently sorts by created_at, so it is not offered.
const SORTS = new Set(['updated_at', 'created_at', 'priority', 'number']);
// Cursors are base64url, so a comma-joined history stays unambiguous.
const CURSOR = /^[A-Za-z0-9_-]+$/;
const MAX_HISTORY = 50;

interface RawSchemaType {
	name: string;
	label?: string;
	is_active?: boolean;
	statuses?: { name: string; label?: string; category?: string; is_final?: boolean; sort?: number }[];
	transitions?: {
		from_status: string;
		to_status: string;
		label?: string;
		comment_required?: boolean;
		required_fields?: string[] | null;
	}[];
}

/**
 * Statuses merged across types (lowest sort orders), plus per-type edges. Types
 * may label one status differently (resolved reads "Fulfilled" for requests);
 * a merged list cannot pick one, so a contested label falls back to the name.
 */
function listSchema(types: RawSchemaType[]): TicketListSchema {
	const statuses = new Map<string, WorkflowStatus>();
	const edges: Record<string, WorkflowEdge[]> = {};
	for (const ty of types) {
		for (const s of ty.statuses ?? []) {
			const prev = statuses.get(s.name);
			const sort = s.sort ?? 0;
			const plain = s.name.replaceAll('_', ' ');
			const label = s.label || plain;
			if (!prev) {
				statuses.set(s.name, {
					name: s.name,
					label,
					category: s.category ?? 'open',
					is_final: s.is_final === true,
					sort
				});
				continue;
			}
			if (sort < prev.sort) prev.sort = sort;
			if (prev.label !== label) prev.label = plain;
		}
		edges[ty.name] = (ty.transitions ?? []).map((t) => ({
			from: t.from_status,
			to: t.to_status,
			label: t.label || t.to_status.replaceAll('_', ' '),
			comment_required: t.comment_required === true,
			required_fields: t.required_fields ?? []
		}));
	}
	return {
		statuses: [...statuses.values()].sort((a, b) => a.sort - b.sort || a.name.localeCompare(b.name)),
		types: types
			.filter((ty) => ty.is_active !== false)
			.map((ty) => ({ name: ty.name, label: ty.label || ty.name.replaceAll('_', ' ') })),
		edges
	};
}

/** Saved views keep the filters, never the page position or one-off UI state. */
function viewParams(search: string): { params: Record<string, string>; mode: string } {
	const raw = new URLSearchParams(search.startsWith('?') ? search.slice(1) : search);
	const params: Record<string, string> = {};
	let mode = 'list';
	for (const [k, v] of raw) {
		if (k === 'board') {
			if (v === '1') mode = 'board';
			continue;
		}
		if (k === 'cursor' || k === 'prev' || k === 'new' || !v) continue;
		params[k] = v;
	}
	return { params, mode };
}

export const load: PageServerLoad = async ({ request, url, parent }) => {
	const cookie = request.headers.get('cookie');
	const get = (k: string) => (url.searchParams.get(k) ?? '').trim();
	const q = get('q');
	const status = get('status');
	const priority = get('priority');
	const type = get('type');
	const queue = get('queue');
	const group = get('group');
	const tag = get('tag');
	const category = get('category');
	// `mine=1` is the "My work" tab (and bookmarked URLs); it means assignee=me.
	const rawAssignee = get('assignee');
	const assignee =
		get('mine') === '1' ? 'me' : rawAssignee === 'me' || rawAssignee === 'none' ? rawAssignee : '';
	const mine = assignee === 'me';
	const sort = SORTS.has(get('sort')) ? get('sort') : 'updated_at';
	const dir = get('dir') === 'asc' ? 'asc' : 'desc';
	const cursor = CURSOR.test(get('cursor')) ? get('cursor') : '';
	const prev = cursor
		? get('prev')
				.split(',')
				.filter((c) => CURSOR.test(c))
				.slice(-MAX_HISTORY)
		: [];
	const openOnly = get('view') !== 'all';

	const params = new URLSearchParams();
	if (q) params.set('q', q);
	if (status) params.set('status', status);
	if (priority) params.set('priority', priority);
	if (type) params.set('type', type);
	if (queue) params.set('queue', queue);
	if (group) params.set('group', group);
	if (tag) params.set('tag', tag);
	if (category) params.set('category', category);
	if (assignee) params.set('assignee', assignee);
	if (openOnly) params.set('open', 'true');
	params.set('sort', sort);
	params.set('dir', dir);
	params.set('limit', '25');
	if (cursor) params.set('cursor', cursor);

	const [res, schema, views, queues, layout] = await Promise.all([
		apiGet<TicketPage>(`/api/v1/tickets?${params}`, { cookie }),
		apiGet<{ types: RawSchemaType[] | null }>('/api/v1/ticket-schema', { cookie }),
		apiGet<{ views: SavedView[] | null }>('/api/v1/saved-views?domain=tickets', { cookie }),
		apiGet<{ queues: QueueRow[] | null }>('/api/v1/queues', { cookie }),
		parent()
	]);
	// 401 is signed-out, not a dead API. 5xx still falls through to `broken`.
	redirectAnonymous(layout.user, url, [res, schema, views, queues]);
	const queueRows = queues.ok ? (queues.data.queues ?? []).filter((r) => r.is_active) : [];
	return {
		rows: res.ok ? res.data.items ?? [] : [],
		total: res.ok ? res.data.count ?? 0 : 0,
		hasMore: res.ok ? res.data.has_more === true : false,
		nextCursor: res.ok ? res.data.next_cursor ?? '' : '',
		denied: res.status === 403,
		broken: !res.ok && res.status !== 403,
		brokenDetail: res.ok ? '' : res.detail,
		schema: schema.ok ? listSchema(schema.data.types ?? []) : null,
		savedViews: views.ok ? views.data.views ?? [] : [],
		queues: queueRows.map((r) => ({ id: r.id, name: r.name, group_name: r.group_name ?? '' })),
		groups: [...new Set(queueRows.map((r) => r.group_name ?? '').filter(Boolean))].sort(),
		mine,
		openOnly,
		q,
		status,
		priority,
		type,
		queue,
		group,
		tag,
		category,
		assignee,
		sort,
		dir,
		cursor,
		prev,
		newOpen: get('new') === '1'
	};
};

export const actions: Actions = {
	create: async ({ request, cookies }) => {
		const form = await request.formData();
		const values = {
			title: String(form.get('title') ?? '').trim(),
			type: String(form.get('type') ?? 'incident'),
			priority: String(form.get('priority') ?? ''),
			description: String(form.get('description') ?? '').trim(),
			category: String(form.get('category') ?? '').trim()
		};
		if (!values.title) return invalid('A title is required.', { createError: 'A title is required.', ...values });
		const body: Record<string, unknown> = { type: values.type, title: values.title };
		if (values.description) body.description = values.description;
		if (values.priority) body.priority = values.priority;
		if (values.category) body.category = values.category;
		let number: string;
		try {
			const t = await apiSend<TicketRow>('POST', '/api/v1/tickets', body, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
			number = t.number;
		} catch (err) {
			return actionFail(err, { createError: errMessage(err), ...values });
		}
		// redirect() throws — it must happen outside the try, or the catch
		// swallows the success and shows an error for a ticket that exists.
		redirect(303, `/tickets/${number}`);
	},

	bulk: async ({ request, cookies, url }) => {
		const form = await request.formData();
		const ids = String(form.get('ids') ?? '').split(',').filter(Boolean);
		if (!ids.length) return invalid('Select at least one ticket.', { bulkError: 'Select at least one ticket.' });
		const body: Record<string, unknown> = { ids };
		const op = String(form.get('op') ?? 'none');
		if (op === 'assign_me') {
			const me = String(form.get('my_id') ?? '').trim();
			if (!me) return invalid('Signed-in identity missing.', { bulkError: 'Signed-in identity missing.' });
			body.assignee_id = me;
		} else if (op === 'unassign') {
			body.unassign = true;
		}
		const priority = String(form.get('priority') ?? '');
		if (priority) body.priority = priority;
		const status = String(form.get('status') ?? '').trim();
		if (status) body.status = status;
		// The bulk API stores a comment only as the transition note, and only
		// when status is set. Send both together. A note with no status is
		// dropped server-side, so refuse it here instead of pretending it landed.
		const comment = String(form.get('comment') ?? '').trim();
		if (comment && !status) {
			const msg = 'A comment is saved only together with a status change.';
			return invalid(msg, { bulkError: msg });
		}
		if (status && comment) body.comment = comment;
		if (op !== 'assign_me' && op !== 'unassign' && !priority && !status) {
			const msg = 'Pick an assignment, priority or status to apply.';
			return invalid(msg, { bulkError: msg });
		}
		const labels = refLabels(String(form.get('refs') ?? ''));
		let result: BulkReply;
		try {
			result = await apiSend<BulkReply>('POST', '/api/v1/tickets/bulk', body, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
		} catch (err) {
			return actionFail(err, { bulkError: errMessage(err) });
		}
		if ((result.failed ?? 0) > 0) {
			const msg = bulkFailure(result, labels);
			return invalid(msg, { bulkError: msg });
		}
		redirect(303, `${url.pathname}?${url.searchParams}`);
	},

	/** One board move: a workflow transition by target status name. */
	move: async ({ request, cookies }) => {
		const form = await request.formData();
		const id = String(form.get('id') ?? '').trim();
		const to = String(form.get('to') ?? '').trim();
		const number = String(form.get('number') ?? '').trim() || id;
		if (!id || !to) {
			return invalid('Pick a ticket and a target status.', { moveError: 'Pick a ticket and a target status.' });
		}
		const body: Record<string, unknown> = { to };
		const comment = String(form.get('comment') ?? '').trim();
		if (comment) body.comment = comment;
		try {
			await apiSend('POST', `/api/v1/tickets/${encodeURIComponent(id)}/transition`, body, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
		} catch (err) {
			// The toast reads `error`, so it carries the ticket number too.
			const msg = `${number}: ${errMessage(err)}`;
			return actionFail(err, { error: msg, moveError: msg });
		}
		return { moved: number, movedTo: to };
	},

	saveView: async ({ request, cookies }) => {
		const form = await request.formData();
		const viewName = String(form.get('name') ?? '').trim();
		const viewShared = form.get('shared') === 'on';
		if (!viewName) return invalid('Give the view a name.', { viewError: 'Give the view a name.', viewName, viewShared });
		const { params, mode } = viewParams(String(form.get('search') ?? ''));
		try {
			await apiSend(
				'POST',
				'/api/v1/saved-views',
				{ name: viewName, domain: 'tickets', query_params: params, view_mode: mode, is_shared: viewShared },
				{ cookie: request.headers.get('cookie'), csrf: csrfFrom(cookies, request) }
			);
		} catch (err) {
			return actionFail(err, { viewError: errMessage(err), viewName, viewShared });
		}
		return { viewSaved: viewName };
	},

	deleteView: async ({ request, cookies }) => {
		const form = await request.formData();
		const id = String(form.get('id') ?? '').trim();
		if (!id) {
			const msg = 'Missing view id, so nothing was deleted.';
			return invalid(msg, { viewError: msg });
		}
		try {
			await apiSend('DELETE', `/api/v1/saved-views/${encodeURIComponent(id)}`, undefined, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
		} catch (err) {
			return actionFail(err, { viewError: errMessage(err) });
		}
		return { viewDeleted: String(form.get('name') ?? '') };
	}
};
