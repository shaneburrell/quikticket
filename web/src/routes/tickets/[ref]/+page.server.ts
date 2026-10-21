import { redirect } from '@sveltejs/kit';
import { actionFail, apiBase, apiGet, apiSend, csrfFrom, errMessage } from '#lib/server/api';
import { has } from '#lib/server/auth';
import type {
	ActivityRow,
	TicketRatingView,
	AISimilarHit,
	AITriage,
	FieldDef,
	KBSuggest,
	TicketCIChip,
	TicketDetail,
	TicketSLAState
} from '#lib/types';
import type { Actions, PageServerLoad } from './$types';

/** Validation failure: a 400 so the form is not treated as saved and keeps its input. */
const invalid = (message: string, values: Record<string, unknown> = {}) =>
	actionFail({ status: 400, body: { message } }, values);

/**
 * A stale write is 412 (If-Match) or 409 version_conflict. Other 409s
 * (ticket_closed) are ordinary refusals and keep their own message.
 */
function isStale(err: unknown): boolean {
	if (!err || typeof err !== 'object') return false;
	const status = 'status' in err ? (err as { status?: number }).status : undefined;
	const code = 'body' in err ? (err as { body?: { code?: string } }).body?.code : undefined;
	return status === 412 || code === 'version_conflict' || code === 'precondition_failed' || code === 'collision_detected';
}

const STALE_MESSAGE = 'Someone else changed this ticket while you were looking at it. Reload to see the latest version, then try again.';

/** A 409 that keeps the API's code and request id but speaks STALE_MESSAGE. */
function staleErr(err: unknown) {
	const body = err && typeof err === 'object' && 'body' in err && err.body && typeof err.body === 'object' ? err.body : {};
	return { status: 409, body: { ...body, message: STALE_MESSAGE } };
}

interface Participant {
	user_id: string;
	email: string;
	name: string;
	role: string;
}

interface Assignable {
	user_id: string;
	name: string;
	email: string;
	group: string;
}

/** One rule evaluation recorded against the ticket (GET /tickets/{id}/explain). */
interface RuleExecution {
	id: string;
	phase: string;
	rule_id?: string;
	rule_name: string;
	matched: boolean;
	reason?: string;
	applied?: Record<string, unknown> | null;
	created_at: string;
}

interface TicketExplain {
	queue?: string;
	group?: string;
	assignee?: string;
	priority?: string;
	executions: RuleExecution[] | null;
}

/** Someone with the ticket open; entries expire server-side after 45s. */
export interface PresenceEntry {
	user_id: string;
	name: string;
	state: string;
	updated_at: string;
}

type Forward = { cookie: string | null; csrf: string | null };

/** Report "viewing" and get back everyone else on the ticket; presence is best-effort. */
async function reportPresence(ticketId: string, forward: Forward, selfId: string | undefined): Promise<PresenceEntry[]> {
	try {
		const res = await apiSend<{ presence?: PresenceEntry[] | null }>(
			'POST',
			`/api/v1/tickets/${encodeURIComponent(ticketId)}/presence`,
			{ state: 'viewing' },
			forward
		);
		return (res.presence ?? []).filter((p) => p.user_id !== selfId);
	} catch {
		return [];
	}
}

export const load: PageServerLoad = async ({ request, params, parent, cookies }) => {
	const cookie = request.headers.get('cookie');
	const ref = params.ref;
	const [detail, layout] = await Promise.all([
		apiGet<TicketDetail>(`/api/v1/tickets/${encodeURIComponent(ref)}`, { cookie }),
		parent()
	]);
	const isStaff = has(layout.user, 'tickets:transition');
	if (!detail.ok) {
		if (detail.status === 404) redirect(303, isStaff ? '/tickets' : '/portal');
		return {
			detail: null,
			status: detail.status,
			activities: [],
			sla: [],
			cis: [],
			triage: null,
			similar: [],
			kbSuggestions: [],
			rating: null,
			fieldDefs: [],
			attachments: [],
			participants: [],
			assignables: [],
			macros: [],
			checklist: [],
			timeEntries: [],
			explain: null,
			presence: []
		};
	}
	const t = detail.data.ticket;
	const tid = encodeURIComponent(t.id);
	const suggestText = `${t.title} ${t.description ?? ''}`.slice(0, 240);
	const [activities, sla, cis, triage, similar, kbSuggest, rating, schema, attachments, participants, workload, macros, checklist, timeEntries, explain, presence] =
		await Promise.all([
			apiGet<{ activities: ActivityRow[] }>(`/api/v1/tickets/${t.id}/activities`, { cookie }),
			apiGet<TicketSLAState>(`/api/v1/tickets/${t.id}/sla`, { cookie }),
			apiGet<{ cis: TicketCIChip[] | null }>(`/api/v1/tickets/${t.id}/cis`, { cookie }),
			apiGet<AITriage>(`/api/v1/ai/triage/${t.id}`, { cookie }),
			apiGet<{ similar: AISimilarHit[] }>(`/api/v1/ai/similar/${t.id}?limit=4`, { cookie }),
			apiGet<KBSuggest>(`/api/v1/kb/suggest?text=${encodeURIComponent(suggestText)}&limit=3`, { cookie }),
			apiGet<TicketRatingView>(`/api/v1/tickets/${t.id}/rating`, { cookie }),
			apiGet<{ types: { name: string; fields: RawField[] }[] }>('/api/v1/ticket-schema', { cookie }),
			apiGet<{ attachments: AttachmentMeta[] | null }>(`/api/v1/tickets/${t.id}/attachments`, { cookie }),
			apiGet<{ participants: Participant[] | null }>(`/api/v1/tickets/${t.id}/participants`, { cookie }),
			// Group rosters double as the assignee picker; requesters never see it.
			isStaff
				? apiGet<{ groups: { name: string; members: Omit<Assignable, 'group'>[] | null }[] | null }>(
						'/api/v1/groups/workload',
						{ cookie }
					)
				: Promise.resolve(null),
			isStaff
				? apiGet<{ macros: { id: string; name: string; body_template: string; comment_visibility: string }[] | null }>(
						'/api/v1/macros',
						{ cookie }
					)
				: Promise.resolve(null),
			apiGet<{ items: { id: string; title: string; required: boolean; done_at?: string | null }[] | null }>(
				`/api/v1/tickets/${t.id}/checklist`,
				{ cookie }
			),
			isStaff
				? apiGet<{ entries: { id: string; user_name?: string; minutes: number; billable: boolean; work_date: string; note: string }[] | null }>(
						`/api/v1/tickets/${t.id}/time`,
						{ cookie }
					)
				: Promise.resolve(null),
			// Routing internals and who-else-is-here are agent tools, not requester views.
			isStaff ? apiGet<TicketExplain>(`/api/v1/tickets/${tid}/explain`, { cookie }) : Promise.resolve(null),
			isStaff
				? reportPresence(t.id, { cookie, csrf: csrfFrom(cookies, request) }, layout.user?.user_id)
				: Promise.resolve([] as PresenceEntry[])
		]);
	return {
		detail: detail.data,
		status: 200,
		activities: activities.ok ? activities.data.activities ?? [] : [],
		sla: sla.ok ? sla.data.timers ?? [] : [],
		cis: cis.ok ? cis.data.cis ?? [] : [],
		triage: triage.ok ? triage.data : null,
		similar: similar.ok ? similar.data.similar ?? [] : [],
		kbSuggestions: kbSuggest.ok ? kbSuggest.data.articles ?? [] : [],
		rating: rating.ok ? rating.data : null,
		// Field metadata for transitions that demand custom fields (resolve
		// usually wants a resolution code): the confirm panel renders inputs
		// straight from these definitions instead of dead-buttoning the move.
		fieldDefs: schema.ok ? normalizeFields(schema.data.types.find((ty) => ty.name === t.ticket_type)?.fields ?? []) : [],
		attachments: attachments.ok
			? attachments.data.attachments ?? []
			: fallbackAttachments(detail.data.attachments),
		participants: participants.ok ? participants.data.participants ?? [] : [],
		assignables: workload?.ok ? flattenMembers(workload.data.groups ?? []) : [],
		macros: macros?.ok ? macros.data.macros ?? [] : [],
		checklist: checklist.ok ? checklist.data.items ?? [] : [],
		timeEntries: timeEntries?.ok ? timeEntries.data.entries ?? [] : [],
		explain: explain?.ok ? { ...explain.data, executions: explain.data.executions ?? [] } : null,
		presence
	};
};

/** One entry per person, labelled with the first group they appear in. */
function flattenMembers(groups: { name: string; members: Omit<Assignable, 'group'>[] | null }[]): Assignable[] {
	const seen = new Map<string, Assignable>();
	for (const g of groups) {
		for (const m of g.members ?? []) {
			if (m.user_id && !seen.has(m.user_id)) seen.set(m.user_id, { ...m, group: g.name });
		}
	}
	return [...seen.values()].sort((a, b) => (a.name || a.email).localeCompare(b.name || b.email));
}

interface AttachmentMeta {
	id: string;
	file_name: string;
	content_type?: string;
	size_bytes: number;
	created_at?: string;
}

function fallbackAttachments(raw: TicketDetail['attachments']): AttachmentMeta[] {
	return (raw ?? []).flatMap((a) =>
		a.id ? [{ id: a.id, file_name: a.file_name || a.name || 'file', size_bytes: a.size ?? 0 }] : []
	);
}

async function problemText(res: Response): Promise<string> {
	const text = await res.text();
	try {
		const j = JSON.parse(text) as { detail?: string; message?: string };
		if (typeof j.detail === 'string' && j.detail) return j.detail;
		if (typeof j.message === 'string' && j.message) return j.message;
	} catch {
		/* not JSON */
	}
	return text.slice(0, 300) || res.statusText || 'Upload failed.';
}

interface RawField {
	key: string;
	label: string;
	kind: string;
	options?: (string | { label: string; value: string })[];
	help_text?: string;
}

/** select options arrive as plain strings or {label,value} pairs; flatten to one shape */
function normalizeFields(raw: RawField[]): FieldDef[] {
	return raw.map((f) => ({
		key: f.key,
		label: f.label,
		kind: f.kind,
		help_text: f.help_text,
		options: (f.options ?? []).map((o) => (typeof o === 'string' ? { label: o, value: o } : { label: o.label, value: o.value }))
	}));
}

/**
 * changedField returns the submitted value when it differs from the
 * `orig_<key>` snapshot the form rendered with, else null. Sending only real
 * edits matters: an echoed priority would pin it and stop impact/urgency
 * from recomputing it through the matrix.
 */
function changedField(form: FormData, key: string): string | null {
	if (!form.has(key)) return null;
	const val = String(form.get(key) ?? '').trim();
	if (!form.has(`orig_${key}`)) return val === '' ? null : val;
	return val === String(form.get(`orig_${key}`) ?? '').trim() ? null : val;
}

export const actions: Actions = {
	comment: async ({ request, cookies, params }) => {
		const form = await request.formData();
		const body = String(form.get('body') ?? '').trim();
		if (!body) return invalid('Write something first.', { c_error: 'Write something first.' });
		const internal = form.get('internal') === 'on' || form.get('visibility') === 'internal';
		const payload: Record<string, unknown> = { body, visibility: internal ? 'internal' : 'public' };
		const lastCommentId = String(form.get('last_comment_id') ?? '').trim();
		if (lastCommentId) payload.last_comment_id = lastCommentId;
		try {
			await apiSend('POST', `/api/v1/tickets/${encodeURIComponent(params.ref)}/comments`, payload, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
		} catch (err) {
			if (isStale(err)) return actionFail(staleErr(err), { conflict: true, c_error: STALE_MESSAGE });
			return actionFail(err, { c_error: errMessage(err) });
		}
	},

	merge: async ({ request, cookies, params }) => {
		const form = await request.formData();
		const into = String(form.get('into') ?? '').trim();
		const reason = String(form.get('reason') ?? '').trim();
		if (!into) return invalid('Enter the target ticket number to merge into.', { m_error: 'Enter the target ticket number to merge into.' });
		try {
			await apiSend('POST', `/api/v1/tickets/${encodeURIComponent(params.ref)}/merge`, { into, reason }, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
		} catch (err) {
			return actionFail(err, { m_error: errMessage(err) });
		}
	},

	transition: async ({ request, cookies, params }) => {
		const form = await request.formData();
		const to = String(form.get('to') ?? '');
		if (!to) return invalid('Unknown transition.', { t_error: 'Unknown transition.' });
		const body: Record<string, unknown> = { to };
		const comment = String(form.get('comment') ?? '').trim();
		if (comment) body.comment = comment;
		if (form.get('confirm')) body.confirm = true;
		const version = Number(form.get('expected_version') ?? '');
		if (Number.isInteger(version) && version > 0) body.expected_version = version;
		// field_resolution_code style entries ride along as fields.custom so a
		// resolve-with-code is one honest step instead of a hidden two-step.
		const custom: Record<string, string> = {};
		for (const [k, v] of form.entries()) {
			if (k.startsWith('field_')) {
				const val = String(v).trim();
				if (val) custom[k.slice('field_'.length)] = val;
			}
		}
		if (Object.keys(custom).length > 0) body.fields = { custom };
		try {
			await apiSend('POST', `/api/v1/tickets/${encodeURIComponent(params.ref)}/transition`, body, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
		} catch (err) {
			if (isStale(err)) return actionFail(staleErr(err), { conflict: true, t_error: STALE_MESSAGE });
			return actionFail(err, { t_error: errMessage(err) });
		}
	},

	// Edits (title/description/properties) carry If-Match so a stale form
	// cannot silently overwrite someone else's change.
	fields: async ({ request, cookies, params }) => {
		const form = await request.formData();
		const body: Record<string, unknown> = {};
		const title = changedField(form, 'title');
		if (title === '') return invalid('The title cannot be empty.', { f_error: 'The title cannot be empty.' });
		if (title !== null) body.title = title;
		if (form.has('description')) {
			const description = String(form.get('description') ?? '');
			if (description.trim() !== String(form.get('orig_description') ?? '').trim()) body.description = description;
		}
		for (const key of ['priority', 'impact', 'urgency']) {
			const v = changedField(form, key);
			if (v) body[key] = v;
		}
		const category = changedField(form, 'category');
		if (category !== null) body.category = category;
		const clearDue = form.get('clear_due_at') === '1';
		const due = String(form.get('due_at') ?? '').trim();
		if (clearDue) body.clear_due_at = true;
		else if (due) body.due_at = due;
		const assignee = changedField(form, 'assignee_id');
		if (assignee !== null) {
			if (assignee === '') body.unassign = true;
			else body.assignee_id = assignee;
		}
		const custom: Record<string, string> = {};
		for (const k of form.keys()) {
			if (!k.startsWith('cf_')) continue;
			const v = changedField(form, k);
			if (v !== null) custom[k.slice('cf_'.length)] = v;
		}
		if (Object.keys(custom).length > 0) body.custom_fields = custom;
		if (!Object.keys(body).length) return invalid('Nothing changed.', { f_error: 'Nothing changed.' });
		const version = String(form.get('version') ?? '').trim();
		let updated: { due_at?: string | null };
		try {
			updated = await apiSend<{ due_at?: string | null }>('PATCH', `/api/v1/tickets/${encodeURIComponent(params.ref)}`, body, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request),
				ifMatch: version || null
			});
		} catch (err) {
			if (isStale(err)) return actionFail(staleErr(err), { conflict: true, f_error: STALE_MESSAGE });
			return actionFail(err, { f_error: errMessage(err) });
		}
		// The rest of the patch did save, so this is a warning on a success, not a failure.
		if (clearDue && updated?.due_at) {
			return { saved: true, f_warning: 'Your other changes were saved, but the server kept the due date: this API version cannot remove one yet.' };
		}
		return { saved: true };
	},

	// One-click claim/release: an intent, not an edit of what the agent saw,
	// so it deliberately skips If-Match.
	assign: async ({ request, cookies, params }) => {
		const form = await request.formData();
		const body: Record<string, unknown> = {};
		if (form.get('assign_me')) body.assignee_id = String(form.get('my_id') ?? '');
		else if (form.get('unassign')) body.unassign = true;
		else return invalid('Nothing to change.', { f_error: 'Nothing to change.' });
		try {
			await apiSend('PATCH', `/api/v1/tickets/${encodeURIComponent(params.ref)}`, body, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
		} catch (err) {
			return actionFail(err, { f_error: errMessage(err) });
		}
	},

	summarize: async ({ request, params }) => {
		const res = await apiGet<{ summary?: string; engine?: string }>(
			`/api/v1/ai/summary/${encodeURIComponent(params.ref)}`,
			{ cookie: request.headers.get('cookie') }
		);
		if (!res.ok) {
			return actionFail(
				{ status: res.status >= 500 || res.status === 0 ? 502 : 400, body: { message: res.detail, code: res.code } },
				{ s_error: res.detail }
			);
		}
		return { summary: res.data.summary ?? '', summary_engine: res.data.engine ?? '' };
	},

	withdraw: async ({ request, cookies, params }) => {
		const form = await request.formData();
		const reason = String(form.get('reason') ?? '').trim();
		if (!reason) return invalid('Tell the approver why you are withdrawing it.', { wd_error: 'Tell the approver why you are withdrawing it.' });
		try {
			await apiSend('POST', `/api/v1/tickets/${encodeURIComponent(params.ref)}/withdraw`, { comment: reason }, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
		} catch (err) {
			return actionFail(err, { wd_error: errMessage(err) });
		}
	},

	link: async ({ request, cookies, params }) => {
		const form = await request.formData();
		const target = String(form.get('target') ?? '').trim();
		const kind = String(form.get('kind') ?? 'related_to');
		if (!target) return invalid('Which ticket number?', { l_error: 'Which ticket number?' });
		try {
			await apiSend('POST', `/api/v1/tickets/${encodeURIComponent(params.ref)}/links`, { target, kind }, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
		} catch (err) {
			return actionFail(err, { l_error: errMessage(err) });
		}
	},

	unlink: async ({ request, cookies }) => {
		const form = await request.formData();
		const id = String(form.get('link') ?? '');
		if (!id) return invalid('Unknown link.', { l_error: 'Unknown link.' });
		try {
			await apiSend('DELETE', `/api/v1/ticket-links/${encodeURIComponent(id)}`, null, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
		} catch (err) {
			return actionFail(err, { l_error: errMessage(err) });
		}
	},

	rate: async ({ request, cookies, params }) => {
		const form = await request.formData();
		const score = Number(form.get('score') ?? 0);
		const comment = String(form.get('comment') ?? '').trim();
		if (score < 1 || score > 5) return invalid('Pick 1..5 stars.', { r_error: 'Pick 1..5 stars.' });
		try {
			await apiSend('POST', `/api/v1/tickets/${encodeURIComponent(params.ref)}/rating`, { score, comment }, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
		} catch (err) {
			return actionFail(err, { r_error: errMessage(err) });
		}
	},

	upload: async ({ request, cookies, params }) => {
		const form = await request.formData();
		const picked = form.get('file');
		if (!picked || typeof picked === 'string' || picked.size === 0) {
			return invalid('Choose a file to upload.', { a_error: 'Choose a file to upload.' });
		}
		const filename = picked instanceof File && picked.name ? picked.name : 'attachment';
		const body = new FormData();
		body.append('file', picked, filename);
		const headers: Record<string, string> = { Accept: 'application/json' };
		const cookie = request.headers.get('cookie');
		if (cookie) headers.Cookie = cookie;
		const csrf = csrfFrom(cookies, request);
		if (csrf) headers['X-CSRF-Token'] = csrf;
		try {
			const res = await fetch(
				`${apiBase()}/api/v1/tickets/${encodeURIComponent(params.ref)}/attachments`,
				{ method: 'POST', headers, body }
			);
			if (!res.ok) {
				const msg = await problemText(res);
				return actionFail({ status: res.status >= 500 ? 502 : 400, body: { message: msg } }, { a_error: msg });
			}
		} catch (err) {
			const msg = err instanceof Error ? err.message : 'Upload failed.';
			return actionFail({ status: 400, body: { message: msg } }, { a_error: msg });
		}
	},

	// CI links live on the ticket, not under /cmdb:
	// POST /api/v1/tickets/{id}/cis  { "ci": "<name|id|sys_id>" }
	// DELETE /api/v1/tickets/{id}/cis/{ciref}
	linkci: async ({ request, cookies, params }) => {
		const form = await request.formData();
		const ci = String(form.get('ci') ?? '').trim();
		if (!ci) return invalid('Which configuration item?', { ci_error: 'Which configuration item?' });
		try {
			await apiSend('POST', `/api/v1/tickets/${encodeURIComponent(params.ref)}/cis`, { ci }, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
		} catch (err) {
			return actionFail(err, { ci_error: errMessage(err) });
		}
	},

	unlinkci: async ({ request, cookies, params }) => {
		const form = await request.formData();
		const ci = String(form.get('ci') ?? '').trim();
		if (!ci) return invalid('Unknown configuration item.', { ci_error: 'Unknown configuration item.' });
		try {
			await apiSend(
				'DELETE',
				`/api/v1/tickets/${encodeURIComponent(params.ref)}/cis/${encodeURIComponent(ci)}`,
				null,
				{ cookie: request.headers.get('cookie'), csrf: csrfFrom(cookies, request) }
			);
		} catch (err) {
			return actionFail(err, { ci_error: errMessage(err) });
		}
	},

	watch: async ({ request, cookies, params }) => {
		const form = await request.formData();
		const on = form.get('on') === '1';
		try {
			await apiSend(on ? 'POST' : 'DELETE', `/api/v1/tickets/${encodeURIComponent(params.ref)}/watch`, null, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
		} catch (err) {
			return actionFail(err, { w_error: errMessage(err) });
		}
	},

	applyMacro: async ({ request, cookies, params }) => {
		const form = await request.formData();
		const macro = String(form.get('macro') ?? '').trim();
		if (!macro) return invalid('Choose a macro to apply.');
		try {
			await apiSend('POST', `/api/v1/tickets/${encodeURIComponent(params.ref)}/macro`, { macro }, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
		} catch (err) {
			return actionFail(err, { c_error: errMessage(err) });
		}
	},

	checklistAdd: async ({ request, cookies, params }) => {
		const form = await request.formData();
		const title = String(form.get('title') ?? '').trim();
		const required = form.get('required') === 'on' || form.get('required') === '1';
		if (!title) return invalid('Checklist item title is required.');
		try {
			await apiSend('POST', `/api/v1/tickets/${encodeURIComponent(params.ref)}/checklist`, { title, required }, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
		} catch (err) {
			return actionFail(err, { cl_error: errMessage(err) });
		}
	},

	checklistToggle: async ({ request, cookies, params }) => {
		const form = await request.formData();
		const item = String(form.get('item') ?? '').trim();
		const done = form.get('done') === '1';
		if (!item) return invalid('Unknown checklist item.');
		try {
			await apiSend('PATCH', `/api/v1/tickets/${encodeURIComponent(params.ref)}/checklist/${encodeURIComponent(item)}`, { done }, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
		} catch (err) {
			return actionFail(err, { cl_error: errMessage(err) });
		}
	},

	// Heartbeat from the open page: keeps this agent listed for peers and
	// returns who else is here. Never a user-facing failure.
	presence: async ({ request, cookies, params }) => {
		const form = await request.formData();
		const state = form.get('state') === 'typing' ? 'typing' : 'viewing';
		try {
			const res = await apiSend<{ presence?: PresenceEntry[] | null }>(
				'POST',
				`/api/v1/tickets/${encodeURIComponent(params.ref)}/presence`,
				{ state },
				{ cookie: request.headers.get('cookie'), csrf: csrfFrom(cookies, request) }
			);
			return { presence: res.presence ?? [] };
		} catch {
			return { presence: [] as PresenceEntry[] };
		}
	},

	logTime: async ({ request, cookies, params }) => {
		const form = await request.formData();
		const minutes = Number(form.get('minutes') ?? 0);
		const billable = form.get('billable') === 'on' || form.get('billable') === '1';
		const note = String(form.get('note') ?? '').trim();
		if (!minutes || minutes <= 0) return invalid('Minutes must be greater than 0.');
		try {
			await apiSend('POST', `/api/v1/tickets/${encodeURIComponent(params.ref)}/time`, { minutes, billable, note }, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
		} catch (err) {
			return actionFail(err, { tl_error: errMessage(err) });
		}
	}
};
