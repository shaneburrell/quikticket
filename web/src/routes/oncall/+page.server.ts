import { actionFail, apiGet, apiSend, csrfFrom } from '#lib/server/api';
import { hasPerm, redirectAnonymous, whoami } from '#lib/server/auth';
import type { GroupRow } from '#lib/types';
import type { Actions, PageServerLoad } from './$types';

export interface OncallNow {
	group_id: string;
	group_key: string;
	group_name: string;
	user_id?: string;
	user_name?: string;
	source: string; // schedule | override | rotation | none
	ends_at?: string;
}

export interface OncallShift {
	id: string;
	group_id: string;
	user_id: string;
	user_name: string;
	starts_at: string;
	ends_at: string;
	kind: string;
	note?: string;
}

export interface OncallPerson {
	user_id: string;
	name: string;
	email: string;
}

/** datetime-local ("2026-10-13T08:00") → RFC3339 UTC; the form says UTC. */
function rfc(v: string): string {
	const s = v.trim();
	if (/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}$/.test(s)) return s + ':00Z';
	return s;
}

export const load: PageServerLoad = async ({ request, cookies, url, parent }) => {
	const cookie = request.headers.get('cookie');
	const fwd = { cookie };
	const now = new Date();
	const from = new Date(now.getTime() - 24 * 3600_000).toISOString();
	const to = new Date(now.getTime() + 14 * 24 * 3600_000).toISOString();
	const [nowRes, shifts, groups, workload, me, layout] = await Promise.all([
		apiGet<{ groups: OncallNow[] }>('/api/v1/oncall/now', fwd),
		apiGet<{ shifts: OncallShift[] }>(
			`/api/v1/oncall/shifts?from=${encodeURIComponent(from)}&to=${encodeURIComponent(to)}`,
			fwd
		),
		apiGet<{ groups: { id: string; name: string }[] }>('/api/v1/groups', fwd),
		apiGet<{ groups: GroupRow[] }>('/api/v1/groups/workload', fwd),
		whoami(cookie),
		parent()
	]);
	redirectAnonymous(layout.user ?? me, url, [nowRes, shifts, groups, workload]);

	const peopleByEmail = new Map<string, OncallPerson>();
	if (workload.ok) {
		for (const g of workload.data.groups ?? []) {
			for (const m of g.members ?? []) {
				const email = (m.email ?? '').trim();
				const key = email || m.user_id;
				if (!key) continue;
				peopleByEmail.set(key, {
					user_id: m.user_id,
					name: m.name ?? '',
					email
				});
			}
		}
	}
	if (me?.email || me?.user_id) {
		const key = (me.email ?? me.user_id ?? '').trim();
		if (key && !peopleByEmail.has(key)) {
			peopleByEmail.set(key, {
				user_id: me.user_id ?? '',
				name: me.name ?? '',
				email: me.email ?? ''
			});
		}
	}

	return {
		onNow: nowRes.ok ? (nowRes.data.groups ?? []) : [],
		shifts: shifts.ok ? (shifts.data.shifts ?? []) : [],
		groups: groups.ok ? (groups.data.groups ?? []) : [],
		people: [...peopleByEmail.values()].sort((a, b) => (a.email || a.name).localeCompare(b.email || b.name)),
		windowStart: now.toISOString(),
		windowEnd: to,
		denied: !nowRes.ok && nowRes.status === 403,
		writer: hasPerm(me, 'routing:manage'),
		csrf: csrfFrom(cookies, request)
	};
};

export const actions: Actions = {
	shift: async ({ request, cookies }) => {
		const f = await request.formData();
		const group = String(f.get('group') ?? f.get('group_id') ?? '');
		const user = String(f.get('user') ?? '');
		const startsRaw = String(f.get('starts_at') ?? '');
		const endsRaw = String(f.get('ends_at') ?? '');
		const kind = String(f.get('kind') ?? 'schedule');
		const note = String(f.get('note') ?? '');
		const submitted = { group, user, starts_at: startsRaw, ends_at: endsRaw, kind, note };
		if (!group || !user || !startsRaw || !endsRaw) {
			return actionFail({ status: 400, message: 'Group, user, start time, and end time are required.' }, submitted);
		}
		try {
			await apiSend(
				'POST',
				'/api/v1/oncall/shifts',
				{
					group,
					user,
					starts_at: rfc(startsRaw),
					ends_at: rfc(endsRaw),
					kind,
					note
				},
				{ cookie: request.headers.get('cookie'), csrf: csrfFrom(cookies, request) }
			);
			return { ok: 'Shift scheduled.' };
		} catch (err) {
			return actionFail(err, submitted);
		}
	},
	delshift: async ({ request, cookies }) => {
		const f = await request.formData();
		const id = String(f.get('id') ?? '');
		try {
			await apiSend(
				'DELETE',
				`/api/v1/oncall/shifts/${encodeURIComponent(id)}`,
				{},
				{ cookie: request.headers.get('cookie'), csrf: csrfFrom(cookies, request) }
			);
			return { ok: 'Shift removed.' };
		} catch (err) {
			return actionFail(err, { id });
		}
	},
	expand: async ({ request, cookies }) => {
		const f = await request.formData();
		const group = String(f.get('group') ?? '');
		const weekday = String(f.get('weekday') ?? 'mon');
		const start = String(f.get('start') ?? '09:00');
		const hours = Number(f.get('hours') ?? 24);
		const weeks = Number(f.get('weeks') ?? 4);
		const usersRaw = String(f.get('users') ?? '');
		const users = usersRaw
			.split(',')
			.map((u) => u.trim())
			.filter(Boolean);
		const submitted = { group, weekday, start, hours: String(hours), weeks: String(weeks), users: usersRaw };
		if (users.length === 0) {
			return actionFail({ status: 400, message: 'Enter at least one user to rotate.' }, submitted);
		}
		try {
			const res = await apiSend<{ count: number }>(
				'POST',
				'/api/v1/oncall/expand',
				{
					group,
					weekday,
					start,
					hours,
					weeks,
					users
				},
				{ cookie: request.headers.get('cookie'), csrf: csrfFrom(cookies, request) }
			);
			return { ok: `Rota expanded — ${res.count} shifts created.` };
		} catch (err) {
			return actionFail(err, submitted);
		}
	}
};
