import { actionFail, apiGet, apiSend, csrfFrom } from '#lib/server/api';
import type { ApprovalRequest, AuditRow, ChangeRow, ConflictWindow, OverlappingChange } from '#lib/types';
import type { Actions, PageServerLoad } from './$types';

/** RFC3339 with Z or ±HH:MM. Zoneless datetime-local is not an instant. */
function instantWithOffset(v: string): string | null {
	const s = v.trim();
	if (!/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}(?::\d{2}(?:\.\d+)?)?(?:[Zz]|[+-]\d{2}:\d{2})$/.test(s)) {
		return null;
	}
	return s;
}

/** Validation failure: a 400 so the form is not treated as saved and keeps its input. */
const invalid = (message: string, values: Record<string, unknown> = {}) =>
	actionFail({ status: 400, body: { message } }, values);

export const load: PageServerLoad = async ({ request, params, cookies }) => {
	const cookie = request.headers.get('cookie');
	const ref = encodeURIComponent(params.ref);
	const fwd = { cookie };
	const [chg, approvals, audit] = await Promise.all([
		apiGet<ChangeRow>(`/api/v1/changes/${ref}`, fwd),
		apiGet<ApprovalRequest>(`/api/v1/changes/${ref}/approvals`, fwd).catch(() => null),
		apiGet<{ audit: AuditRow[] }>(`/api/v1/changes/${ref}/audit`, fwd)
	]);
	const c = chg.ok ? chg.data : null;
	let conflicts = { windows: [] as ConflictWindow[], changes: [] as OverlappingChange[] };
	if (c && typeof c.conflict_report === 'object' && c.conflict_report) {
		conflicts = c.conflict_report as typeof conflicts;
	}
	return {
		ref: params.ref,
		change: c,
		status: chg.ok ? 200 : chg.status,
		approvals: approvals?.ok ? approvals.data : null,
		audit: audit.ok ? audit.data.audit ?? [] : [],
		conflicts,
		csrf: csrfFrom(cookies, request)
	};
};

export const actions: Actions = {
	transition: async ({ request, params, cookies }) => {
		const f = await request.formData();
		const to = String(f.get('to') ?? '');
		const notes = String(f.get('notes') ?? '');
		const startRaw = String(f.get('scheduled_start') ?? '').trim();
		const endRaw = String(f.get('scheduled_end') ?? '').trim();
		const values = { to, notes, scheduled_start: startRaw, scheduled_end: endRaw };
		const cookie = request.headers.get('cookie');
		const csrf = csrfFrom(cookies, request);
		const ref = encodeURIComponent(params.ref);
		if (to === 'submit') {
			try {
				const c = await apiSend<ChangeRow>('POST', `/api/v1/changes/${ref}/submit`, {}, { cookie, csrf });
				return { ok: `${c.number} → ${c.state}` };
			} catch (err) {
				return actionFail(err, values);
			}
		}
		const body: Record<string, unknown> = { to };
		if (notes) body.notes = notes;
		if (startRaw || endRaw) {
			const start = instantWithOffset(startRaw);
			const end = instantWithOffset(endRaw);
			if (!start || !end) {
				return invalid('Schedule times must include a timezone offset.', values);
			}
			body.scheduled_start = start;
			body.scheduled_end = end;
		}
		try {
			const c = await apiSend<ChangeRow>('POST', `/api/v1/changes/${ref}/transition`, body, {
				cookie,
				csrf
			});
			return { ok: `${c.number} → ${c.state}` };
		} catch (err) {
			return actionFail(err, values);
		}
	},
	approve: async ({ request, params, cookies }) => {
		const f = await request.formData();
		const values = { comment: String(f.get('comment') ?? '') };
		try {
			const res = await apiSend<{ outcome: string }>(
				'POST',
				`/api/v1/changes/${encodeURIComponent(params.ref)}/approve`,
				{ comment: values.comment },
				{ cookie: request.headers.get('cookie'), csrf: csrfFrom(cookies, request) }
			);
			return { ok: `decision recorded: ${res.outcome}` };
		} catch (err) {
			return actionFail(err, values);
		}
	},
	update: async ({ request, params, cookies }) => {
		const f = await request.formData();
		// UpdateInput accepts these keys. Anything else (kind, state, short
		// description, tasks, notes, release, ci scope) is left alone.
		const body: Record<string, string> = {};
		const pairs: [string, string][] = [
			['risk', 'risk'],
			['impact', 'impact'],
			['implementation_plan', 'implementation_plan'],
			['backout_plan', 'backout_plan']
		];
		const values: Record<string, unknown> = {};
		for (const [field, key] of pairs) {
			const next = String(f.get(field) ?? '');
			const prev = String(f.get(`prev_${field}`) ?? '');
			values[field] = next;
			if (next !== prev) body[key] = next;
		}
		const startRaw = String(f.get('scheduled_start') ?? '').trim();
		const endRaw = String(f.get('scheduled_end') ?? '').trim();
		const prevStart = String(f.get('prev_scheduled_start') ?? '').trim();
		const prevEnd = String(f.get('prev_scheduled_end') ?? '').trim();
		values.scheduled_start = startRaw;
		values.scheduled_end = endRaw;
		if (startRaw !== prevStart || endRaw !== prevEnd) {
			if (startRaw) {
				const start = instantWithOffset(startRaw);
				if (!start) return invalid('Schedule times must include a timezone offset.', values);
				body.scheduled_start = start;
			}
			if (endRaw) {
				const end = instantWithOffset(endRaw);
				if (!end) return invalid('Schedule times must include a timezone offset.', values);
				body.scheduled_end = end;
			}
			if (!startRaw && !endRaw) {
				return invalid(
					'Clearing the window is not supported. Set a start or end, or leave both unchanged.',
					values
				);
			}
		}
		if (!Object.keys(body).length) return invalid('Nothing to change.', values);
		try {
			const c = await apiSend<ChangeRow>(
				'PATCH',
				`/api/v1/changes/${encodeURIComponent(params.ref)}`,
				body,
				{ cookie: request.headers.get('cookie'), csrf: csrfFrom(cookies, request) }
			);
			return { ok: `Saved ${c.number}` };
		} catch (err) {
			return actionFail(err, values);
		}
	},
	toggleTask: async ({ request, params, cookies }) => {
		const f = await request.formData();
		const values = { index: String(f.get('index') ?? '') };
		const idx = Number(f.get('index'));
		if (!Number.isInteger(idx) || idx < 0) return invalid('Invalid task index.', values);
		const cookie = request.headers.get('cookie');
		const ref = encodeURIComponent(params.ref);
		const cur = await apiGet<ChangeRow>(`/api/v1/changes/${ref}`, { cookie });
		if (!cur.ok) {
			return actionFail(
				{ status: cur.status >= 400 ? cur.status : 502, body: { message: 'Could not read current change tasks.' } },
				values
			);
		}
		const list = Array.isArray(cur.data.tasks)
			? (cur.data.tasks as { desc: string; done: boolean }[]).map((t) => ({ ...t }))
			: [];
		if (idx >= list.length) return invalid('Task not found.', values);
		list[idx].done = !list[idx].done;
		try {
			await apiSend<ChangeRow>(
				'PATCH',
				`/api/v1/changes/${ref}`,
				{ tasks: list },
				{ cookie, csrf: csrfFrom(cookies, request) }
			);
			return { ok: `Updated task #${idx + 1}` };
		} catch (err) {
			return actionFail(err, values);
		}
	},
	addTask: async ({ request, params, cookies }) => {
		const f = await request.formData();
		const desc = String(f.get('desc') ?? '').trim();
		const values = { desc };
		if (!desc) return invalid('Task description is required.', values);
		const cookie = request.headers.get('cookie');
		const ref = encodeURIComponent(params.ref);
		const cur = await apiGet<ChangeRow>(`/api/v1/changes/${ref}`, { cookie });
		if (!cur.ok) {
			return actionFail(
				{ status: cur.status >= 400 ? cur.status : 502, body: { message: 'Could not read current change tasks.' } },
				values
			);
		}
		const list = Array.isArray(cur.data.tasks)
			? (cur.data.tasks as { desc: string; done: boolean }[]).map((t) => ({ ...t }))
			: [];
		list.push({ desc, done: false });
		try {
			await apiSend<ChangeRow>(
				'PATCH',
				`/api/v1/changes/${ref}`,
				{ tasks: list },
				{ cookie, csrf: csrfFrom(cookies, request) }
			);
			return { ok: 'Added task to checklist' };
		} catch (err) {
			return actionFail(err, values);
		}
	},
	reject: async ({ request, params, cookies }) => {
		const f = await request.formData();
		const values = { comment: String(f.get('comment') ?? '') };
		try {
			const res = await apiSend<{ outcome: string }>(
				'POST',
				`/api/v1/changes/${encodeURIComponent(params.ref)}/reject`,
				{ comment: values.comment },
				{ cookie: request.headers.get('cookie'), csrf: csrfFrom(cookies, request) }
			);
			return { ok: `decision recorded: ${res.outcome}` };
		} catch (err) {
			return actionFail(err, values);
		}
	}
};
