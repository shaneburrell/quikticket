import { actionFail, apiGet, apiSend, csrfFrom } from '#lib/server/api';
import { redirectAnonymous } from '#lib/server/auth';
import type { CI, ChangeRow, MyApproval } from '#lib/types';
import type { Actions, PageServerLoad } from './$types';

interface ChangeModelRow {
	id: string;
	name: string;
	description?: string;
	risk_cap: string;
	max_duration_mins: number;
	implementation_plan?: string;
	backout_plan?: string;
	tasks?: unknown;
	requires_approval: boolean;
	is_active: boolean;
}

interface ReleaseRow {
	id: string;
	name: string;
	description?: string;
	planned_on?: string;
	state: string;
	change_count?: number;
}

interface FreezeRow {
	id: string;
	name: string;
	reason?: string;
	starts_at: string;
	ends_at: string;
	scope_service?: string;
	enforcement: 'block' | 'warn' | string;
}

/**
 * Convert a datetime-local wall time to a UTC instant using the browser's
 * Date#getTimezoneOffset() (minutes, positive west of UTC), so the Node
 * server's timezone never decides when a freeze starts.
 */
function wallToIso(raw: string, tzOffset: number | null): string | null {
	const s = raw.trim();
	if (!s) return null;
	const m = /^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2})(?::(\d{2}))?$/.exec(s);
	if (m && tzOffset !== null) {
		const [y, mo, d, h, mi, sec] = [m[1], m[2], m[3], m[4], m[5], m[6] ?? '0'].map(Number);
		const date = new Date(Date.UTC(y, mo - 1, d, h, mi, sec) + tzOffset * 60_000);
		return Number.isNaN(date.getTime()) ? null : date.toISOString();
	}
	const date = new Date(s);
	return Number.isNaN(date.getTime()) ? null : date.toISOString();
}

/** Validation failure: a 400 so the form is not treated as saved and keeps its input. */
const invalid = (message: string, values: Record<string, unknown> = {}) =>
	actionFail({ status: 400, body: { message } }, values);

export const load: PageServerLoad = async ({ request, url, cookies, parent }) => {
	const cookie = request.headers.get('cookie');
	const state = url.searchParams.get('state') ?? '';
	const kind = url.searchParams.get('kind') ?? '';
	const risk = url.searchParams.get('risk') ?? '';
	const q = url.searchParams.get('q') ?? '';

	const qs = new URLSearchParams({ limit: '100' });
	if (state) qs.set('state', state);
	if (kind) qs.set('kind', kind);
	if (risk) qs.set('risk', risk);
	if (q) qs.set('q', q);

	const [changes, approvals, models, releases, cis, freezes, layout] = await Promise.all([
		apiGet<{ changes: ChangeRow[]; total: number }>(`/api/v1/changes?${qs.toString()}`, {
			cookie
		}),
		apiGet<{ approvals: MyApproval[] }>('/api/v1/approvals/pending', { cookie }),
		apiGet<{ models: ChangeModelRow[] | null }>('/api/v1/change-models', { cookie }),
		apiGet<{ releases: ReleaseRow[] | null }>('/api/v1/releases', { cookie }),
		apiGet<{ cis: CI[] | null }>('/api/v1/cmdb/cis?limit=100', { cookie }).catch(() => null),
		apiGet<{ freezes: FreezeRow[] | null }>('/api/v1/change-freezes', { cookie }),
		parent()
	]);
	redirectAnonymous(layout.user, url, [changes, approvals, models, releases, cis, freezes]);
	return {
		state,
		kind,
		risk,
		q,
		changes: changes.ok ? changes.data.changes : [],
		total: changes.ok ? changes.data.total : 0,
		approvals: approvals.ok ? approvals.data.approvals ?? [] : [],
		models: models.ok ? models.data.models ?? [] : [],
		releases: releases.ok ? releases.data.releases ?? [] : [],
		cis: cis && cis.ok ? cis.data.cis ?? [] : [],
		freezes: freezes.ok ? (freezes.data.freezes ?? []) : [],
		denied: !changes.ok && changes.status === 403,
		csrf: csrfFrom(cookies, request)
	};
};

export const actions: Actions = {
	create: async ({ request, cookies }) => {
		const f = await request.formData();
		const model = String(f.get('model') ?? '').trim();
		const release = String(f.get('release') ?? '').trim();
		const body: Record<string, string> = {
			short_description: String(f.get('short_description') ?? ''),
			kind: String(f.get('kind') ?? 'normal'),
			risk: String(f.get('risk') ?? 'moderate'),
			impact: String(f.get('impact') ?? 'medium'),
			ci: String(f.get('ci') ?? ''),
			implementation_plan: String(f.get('implementation_plan') ?? ''),
			backout_plan: String(f.get('backout_plan') ?? '')
		};
		const values = { ...body, model, release };
		if (model) body.model = model;
		if (release) body.release = release;
		if (!body.short_description) return invalid('A short description is required.', values);
		try {
			const created = await apiSend<ChangeRow>('POST', '/api/v1/changes', body, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
			return { created: created.number };
		} catch (err) {
			return actionFail(err, values);
		}
	},
	approve: async ({ request, cookies }) => {
		const f = await request.formData();
		const ref = String(f.get('change') ?? '');
		const values = { change: ref, comment: String(f.get('comment') ?? '') };
		try {
			const res = await apiSend<{ outcome: string }>(
				'POST',
				`/api/v1/changes/${encodeURIComponent(ref)}/approve`,
				{ comment: values.comment },
				{ cookie: request.headers.get('cookie'), csrf: csrfFrom(cookies, request) }
			);
			return { outcome: `${ref}: ${res.outcome}` };
		} catch (err) {
			return actionFail(err, values);
		}
	},
	upsertModel: async ({ request, cookies }) => {
		const f = await request.formData();
		const name = String(f.get('name') ?? '').trim();
		const risk = String(f.get('risk_cap') ?? 'low');
		const minsRaw = String(f.get('max_duration_mins') ?? '').trim();
		const values = {
			name,
			description: String(f.get('description') ?? ''),
			risk_cap: risk,
			max_duration_mins: minsRaw,
			implementation_plan: String(f.get('implementation_plan') ?? ''),
			backout_plan: String(f.get('backout_plan') ?? ''),
			requires_approval: f.get('requires_approval') === '1',
			is_active: f.get('is_active') === '1'
		};
		if (!name) return invalid('A model name is required.', values);
		if (name.includes('/')) return invalid('Model names cannot contain a slash.', values);
		if (!['low', 'moderate'].includes(risk)) {
			return invalid('Risk cap must be low or moderate.', values);
		}
		const body: Record<string, unknown> = {
			description: values.description,
			risk_cap: risk,
			implementation_plan: values.implementation_plan,
			backout_plan: values.backout_plan,
			requires_approval: values.requires_approval,
			is_active: values.is_active
		};
		if (minsRaw) {
			const mins = Number(minsRaw);
			if (!Number.isInteger(mins) || mins <= 0) {
				return invalid('Max duration must be a positive number of minutes.', values);
			}
			body.max_duration_mins = mins;
		}
		const cookie = request.headers.get('cookie');
		// Upsert replaces tasks with [] when the body omits them. Keep the
		// checklist already stored for this name.
		const listed = await apiGet<{ models: ChangeModelRow[] | null }>('/api/v1/change-models', { cookie });
		if (!listed.ok) {
			return actionFail(
				{ status: listed.status >= 400 ? listed.status : 502, body: { message: 'Could not read current models, so this save was not sent.' } },
				values
			);
		}
		const found = (listed.data.models ?? []).find((m) => m.name.toLowerCase() === name.toLowerCase());
		if (found && found.tasks != null) body.tasks = found.tasks;
		try {
			await apiSend(
				'PUT',
				`/api/v1/change-models/${encodeURIComponent(name)}`,
				body,
				{ cookie, csrf: csrfFrom(cookies, request) }
			);
			return { saved: `Saved model ${name}` };
		} catch (err) {
			return actionFail(err, values);
		}
	},
	upsertRelease: async ({ request, cookies }) => {
		const f = await request.formData();
		const name = String(f.get('name') ?? '').trim();
		const state = String(f.get('state') ?? 'planned');
		const planned = String(f.get('planned_on') ?? '').trim();
		const values = {
			name,
			description: String(f.get('description') ?? ''),
			state,
			planned_on: planned
		};
		if (!name) return invalid('A release name is required.', values);
		if (name.includes('/')) return invalid('Release names cannot contain a slash.', values);
		if (!['planned', 'pending', 'completed', 'cancelled'].includes(state)) {
			return invalid('Release state is not one the API accepts.', values);
		}
		if (planned && !/^\d{4}-\d{2}-\d{2}$/.test(planned)) {
			return invalid('Planned date must be YYYY-MM-DD.', values);
		}
		const body: Record<string, unknown> = {
			description: values.description,
			state
		};
		if (planned) body.planned_on = planned;
		try {
			await apiSend(
				'PUT',
				`/api/v1/releases/${encodeURIComponent(name)}`,
				body,
				{ cookie: request.headers.get('cookie'), csrf: csrfFrom(cookies, request) }
			);
			return { saved: `Saved release ${name}` };
		} catch (err) {
			return actionFail(err, values);
		}
	},
	reject: async ({ request, cookies }) => {
		const f = await request.formData();
		const ref = String(f.get('change') ?? '');
		const comment = String(f.get('comment') ?? '').trim();
		const values = { change: ref, comment };
		if (!comment) return invalid('A rejection reason is required.', values);
		try {
			const res = await apiSend<{ outcome: string }>(
				'POST',
				`/api/v1/changes/${encodeURIComponent(ref)}/reject`,
				{ comment },
				{ cookie: request.headers.get('cookie'), csrf: csrfFrom(cookies, request) }
			);
			return { outcome: `${ref}: ${res.outcome}` };
		} catch (err) {
			return actionFail(err, values);
		}
	},
	createFreeze: async ({ request, cookies }) => {
		const f = await request.formData();
		const name = String(f.get('name') ?? '').trim();
		const reason = String(f.get('reason') ?? '').trim();
		const enforcement = String(f.get('enforcement') ?? 'block').trim() || 'block';
		const startRaw = String(f.get('starts_at') ?? '');
		const endRaw = String(f.get('ends_at') ?? '');
		const scope = String(f.get('scope_service') ?? '').trim();
		const offRaw = String(f.get('tz_offset') ?? '').trim();
		const offNum = offRaw === '' ? NaN : Number(offRaw);
		const tz = Number.isFinite(offNum) && Math.abs(offNum) <= 14 * 60 ? offNum : null;
		const values = { name, reason, enforcement, starts_at: startRaw, ends_at: endRaw, scope_service: scope };
		if (name.length < 2) return invalid('A freeze name needs at least 2 characters.', values);
		if (!['block', 'warn'].includes(enforcement)) return invalid('Enforcement must be block or warn.', values);
		const startsAt = wallToIso(startRaw, tz);
		const endsAt = wallToIso(endRaw, tz);
		if (!startsAt || !endsAt) return invalid('Valid start and end times are required.', values);
		if (Date.parse(endsAt) <= Date.parse(startsAt)) return invalid('Freeze end must be after its start.', values);
		const body: Record<string, string> = { name, starts_at: startsAt, ends_at: endsAt, enforcement };
		if (reason) body.reason = reason;
		if (scope) body.scope_service = scope;
		try {
			await apiSend('POST', '/api/v1/change-freezes', body, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
			return { saved: `Saved freeze window ${name}` };
		} catch (err) {
			return actionFail(err, values);
		}
	},
	deleteFreeze: async ({ request, cookies }) => {
		const f = await request.formData();
		const id = String(f.get('id') ?? '').trim();
		if (!id) return invalid('Pick a freeze window to delete.');
		try {
			await apiSend('DELETE', `/api/v1/change-freezes/${encodeURIComponent(id)}`, undefined, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
			return { saved: 'Deleted freeze window' };
		} catch (err) {
			return actionFail(err, { id });
		}
	}
};
