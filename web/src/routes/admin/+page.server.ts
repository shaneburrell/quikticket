import { error } from '@sveltejs/kit';
import { actionFail, apiGet, apiSend, apiSendRaw, csrfFrom, errMessage } from '#lib/server/api';
import type { FeatureFlag, ImportReport } from '#lib/types';
import type { PageServerLoad, Actions } from './$types';

interface RoleView {
	name: string;
	description: string;
	builtin: boolean;
	effective_permissions: string[];
	custom_permissions: string[];
}

interface StatusView {
	id: string;
	name: string;
	label: string;
	category: string;
	is_default: boolean;
	is_final: boolean;
}

interface TransitionView {
	id?: string;
	from_status: string;
	to_status: string;
	label: string;
	permission: string;
	comment_required: boolean;
	required_fields: string[];
}

interface FieldView {
	id?: string;
	key: string;
	label: string;
	kind: string;
	options: string[];
	help_text: string;
	required_on_create: boolean;
	show_in_list: boolean;
}

interface TicketTypeView {
	name: string;
	label: string;
	prefix: string;
	description: string;
	statuses: StatusView[];
	transitions: TransitionView[];
	fields: FieldView[];
}

interface CalendarView {
	id: string;
	name: string;
	description: string;
	timezone: string;
	hours: Record<string, { start: string; end: string }[]>;
	is_active: boolean;
}

interface AuditEntry {
	id?: string;
	seq: number;
	occurred_at: string;
	actor_id?: string;
	actor_name: string;
	action: string;
	entity: string;
	entity_id: string;
	summary: string;
	row_hash: string;
}

interface VerifyReport {
	valid: boolean;
	rows_checked: number;
	purged_rows: number;
	anchor: string;
	reason?: string;
	first_bad_seq?: number;
}

export const load: PageServerLoad = async ({ request, parent, url }) => {
	const { user } = await parent();
	if (!user || user.role !== 'admin') error(403, 'Admins only.');

	const cookie = request.headers.get('cookie');
	const auditActor = (url.searchParams.get('actor') ?? '').trim();
	const auditEntity = (url.searchParams.get('entity_type') ?? url.searchParams.get('entity') ?? '').trim();
	const auditAction = (url.searchParams.get('action') ?? '').trim();
	const auditCursor = (url.searchParams.get('cursor') ?? '').trim();

	const auditParams = new URLSearchParams({ limit: '100' });
	if (auditActor) auditParams.set('actor', auditActor);
	if (auditEntity) auditParams.set('entity', auditEntity);
	if (auditAction) auditParams.set('action', auditAction);
	if (auditCursor) auditParams.set('cursor', auditCursor);

	const [roles, schema, calendars, audit, flags] = await Promise.all([
		apiGet<{ roles: RoleView[] }>('/api/v1/auth/roles', { cookie }),
		apiGet<{ types: TicketTypeView[] }>('/api/v1/ticket-schema', { cookie }),
		apiGet<{ calendars: CalendarView[] }>('/api/v1/sla/calendars', { cookie }),
		apiGet<{ entries: AuditEntry[]; next_cursor?: string }>(`/api/v1/audit?${auditParams.toString()}`, { cookie }),
		apiGet<{ features: FeatureFlag[] }>('/api/v1/features', { cookie })
	]);
	return {
		publicApiBase: (process.env.PUBLIC_API_URL ?? '').replace(/\/$/, ''),
		roles: roles.ok ? roles.data.roles : [],
		types: schema.ok ? schema.data.types : [],
		calendars: calendars.ok ? calendars.data.calendars : [],
		audit: audit.ok ? audit.data.entries : [],
		auditNextCursor: audit.ok ? (audit.data.next_cursor ?? '') : '',
		auditFilters: {
			actor: auditActor,
			entity_type: auditEntity,
			action: auditAction,
			cursor: auditCursor
		},
		auditError: audit.ok ? null : audit.error,
		features: flags.ok ? flags.data.features : [],
		broken: !roles.ok || !schema.ok || !calendars.ok
	};
};

export const actions: Actions = {
	// Flip one tenant feature flag. The API owns the registry: an unknown key
	// is refused there, and this page just surfaces the reason.
	setFlag: async ({ request, cookies }) => {
		const form = await request.formData();
		const key = String(form.get('key') ?? '');
		const enabled = form.get('enabled') === 'true';
		const note = String(form.get('note') ?? '');
		if (!key) return actionFail({ status: 400, message: 'No flag selected.' }, { flag_error: 'No flag selected.' });
		try {
			await apiSend('PUT', `/api/v1/features/${encodeURIComponent(key)}`, { enabled, note }, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
			return { flag_note: `${key} is now ${enabled ? 'on' : 'off'}` };
		} catch (e) {
			return actionFail(e, { flag_error: errMessage(e) });
		}
	},

	// Recompute the whole hash chain on demand: on a big trail this is the
	// expensive one, so it is a button, not a page load.
	verify: async ({ request, cookies }) => {
		try {
			const report = await apiSend<VerifyReport>('POST', '/api/v1/audit/verify', {}, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
			return { report };
		} catch (e) {
			return actionFail(e, { verify_error: errMessage(e) });
		}
	},

	addStatus: async ({ request, cookies }) => {
		const form = await request.formData();
		const type = String(form.get('type') ?? '').trim();
		const rawName = String(form.get('key') ?? form.get('name') ?? '').trim();
		const rawLabel = String(form.get('label') ?? '').trim();
		const rawCategory = String(form.get('category') ?? '').trim();
		const category = rawCategory === 'in_progress' ? 'open' : rawCategory;
		const is_default = form.get('is_default') === 'on' || form.get('is_default') === 'true';
		const is_final = form.get('is_final') === 'on' || form.get('is_final') === 'true';
		const name = rawName || rawLabel;
		if (!type || !name || !category) return actionFail({ status: 400, message: 'Status needs a type, key/name, and category.' }, { workflow_error: 'Status needs a type, key/name, and category.' });
		try {
			await apiSend(
				'POST',
				'/api/v1/ticket-workflow/statuses',
				{ type, name, category, is_default, is_final },
				{
					cookie: request.headers.get('cookie'),
					csrf: csrfFrom(cookies, request)
				}
			);
			return { workflow_note: `Status “${rawLabel || name}” added to ${type}.` };
		} catch (e) {
			return actionFail(e, { workflow_error: errMessage(e) });
		}
	},

	deleteStatus: async ({ request, cookies }) => {
		const form = await request.formData();
		const key = String(form.get('key') ?? form.get('id') ?? '').trim();
		const label = String(form.get('label') ?? key).trim();
		if (!key) return actionFail({ status: 400, message: 'Missing status key.' }, { workflow_error: 'Missing status key.' });
		try {
			await apiSend('DELETE', `/api/v1/ticket-workflow/statuses/${encodeURIComponent(key)}`, undefined, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
			return { workflow_note: `Status “${label}” deleted.` };
		} catch (e) {
			return actionFail(e, { workflow_error: errMessage(e) });
		}
	},

	addField: async ({ request, cookies }) => {
		const form = await request.formData();
		const type = String(form.get('type') ?? '').trim();
		const key = String(form.get('key') ?? '').trim();
		const label = String(form.get('label') ?? '').trim();
		const kind = String(form.get('kind') ?? 'text').trim();
		const rawOptions = String(form.get('options') ?? '').trim();
		const required_on_create = form.get('required_on_create') === 'on' || form.get('required_on_create') === 'true';
		const show_in_list = form.get('show_in_list') === 'on' || form.get('show_in_list') === 'true';
		if (!type || !key || !label) return actionFail({ status: 400, message: 'Field needs a type, key, and label.' }, { workflow_error: 'Field needs a type, key, and label.' });
		const options =
			kind === 'select' || rawOptions
				? rawOptions
						.split(',')
						.map((s) => s.trim())
						.filter(Boolean)
				: [];
		if (kind === 'select' && options.length === 0) {
			return actionFail({ status: 400, message: 'Select fields need at least one option (comma-separated).' }, { workflow_error: 'Select fields need at least one option (comma-separated).' });
		}
		try {
			await apiSend(
				'POST',
				'/api/v1/ticket-workflow/fields',
				{ type, key, label, options, required_on_create, show_in_list },
				{
					cookie: request.headers.get('cookie'),
					csrf: csrfFrom(cookies, request)
				}
			);
			return { workflow_note: `Field “${label}” added to ${type}.` };
		} catch (e) {
			return actionFail(e, { workflow_error: errMessage(e) });
		}
	},

	deleteField: async ({ request, cookies }) => {
		const form = await request.formData();
		const type = String(form.get('type') ?? '').trim();
		const key = String(form.get('key') ?? '').trim();
		if (!type || !key) return actionFail({ status: 400, message: 'Missing ticket type or field key.' }, { workflow_error: 'Missing ticket type or field key.' });
		try {
			await apiSend(
				'DELETE',
				`/api/v1/ticket-workflow/fields/${encodeURIComponent(type)}/${encodeURIComponent(key)}`,
				undefined,
				{
					cookie: request.headers.get('cookie'),
					csrf: csrfFrom(cookies, request)
				}
			);
			return { workflow_note: `Field “${key}” deleted from ${type}.` };
		} catch (e) {
			return actionFail(e, { workflow_error: errMessage(e) });
		}
	},

	addTransition: async ({ request, cookies }) => {
		const form = await request.formData();
		const type = String(form.get('type') ?? '').trim();
		const from = String(form.get('from') ?? '').trim();
		const to = String(form.get('to') ?? '').trim();
		const permission = String(form.get('permission') ?? 'tickets:transition').trim();
		const comment_required = form.get('comment_required') === 'on' || form.get('comment_required') === 'true';
		const required_fields = form
			.getAll('required_fields')
			.map((v) => String(v).trim())
			.filter(Boolean);
		if (!type || !from || !to) return actionFail({ status: 400, message: 'Transition needs a type, from, and to.' }, { workflow_error: 'Transition needs a type, from, and to.' });
		if (from === to) return actionFail({ status: 400, message: 'Pick two different statuses.' }, { workflow_error: 'Pick two different statuses.' });
		try {
			await apiSend(
				'POST',
				'/api/v1/ticket-workflow/transitions',
				{ type, from, to, permission, comment_required, required_fields },
				{
					cookie: request.headers.get('cookie'),
					csrf: csrfFrom(cookies, request)
				}
			);
			return { workflow_note: `Transition ${from} → ${to} added on ${type}.` };
		} catch (e) {
			return actionFail(e, { workflow_error: errMessage(e) });
		}
	},

	deleteTransition: async ({ request, cookies }) => {
		const form = await request.formData();
		const type = String(form.get('type') ?? '').trim();
		const from = String(form.get('from') ?? '').trim();
		const to = String(form.get('to') ?? '').trim();
		if (!type || !from || !to) return actionFail({ status: 400, message: 'Missing transition parameters.' }, { workflow_error: 'Missing transition parameters.' });
		try {
			await apiSend(
				'DELETE',
				`/api/v1/ticket-workflow/transitions/${encodeURIComponent(type)}/${encodeURIComponent(from)}/${encodeURIComponent(to)}`,
				undefined,
				{
					cookie: request.headers.get('cookie'),
					csrf: csrfFrom(cookies, request)
				}
			);
			return { workflow_note: `Transition ${from} → ${to} deleted from ${type}.` };
		} catch (e) {
			return actionFail(e, { workflow_error: errMessage(e) });
		}
	},

	// Bulk CSV import. One action for both kinds because the CSV textarea and
	// the target belong together; `dry` arrives from the clicked button's
	// name/value pair, so preview and commit cannot drift into two code paths.
	bulkImport: async ({ request, cookies }) => {
		const form = await request.formData();
		const kind = String(form.get('kind') ?? 'users');
		const dry = form.get('dry') === '1';
		const csv = String(form.get('csv') ?? '');
		if (!csv.trim()) return actionFail({ status: 400, message: 'Paste CSV or choose a file first.' }, { import_error: 'Paste CSV or choose a file first.' });
		const path =
			(kind === 'tickets' ? '/api/v1/imports/tickets?dry_run=' : '/api/v1/imports/users?dry_run=') +
			(dry ? '1' : '0');
		try {
			const import_report = await apiSendRaw<ImportReport>('POST', path, csv, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
			return { import_report, import_csv: csv, import_kind: kind };
		} catch (e) {
			return actionFail(e, { import_error: errMessage(e), import_csv: csv, import_kind: kind });
		}
	}
};

// ImportReport lives in #lib/types — same shape REST and MCP return.
