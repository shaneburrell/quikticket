import { actionFail, apiGet, apiSend, csrfFrom } from '#lib/server/api';
import { hasPerm, redirectAnonymous, whoami } from '#lib/server/auth';
import type { CalendarException, SLACalendar, SLAPolicy, SLAReport, SLATimer } from '#lib/types';
import type { Actions, PageServerLoad } from './$types';

const WEEKDAYS = ['mon', 'tue', 'wed', 'thu', 'fri', 'sat', 'sun'];

// GET /sla/policies returns calendar_name. PUT PolicyInput calls the same
// value calendar. The page speaks the write name so the form matches both.
type PolicyWire = SLAPolicy & { calendar_name?: string; pause_statuses?: string[] | null };

function policyView(p: PolicyWire): SLAPolicy {
	return {
		...p,
		calendar: (p.calendar_name ?? p.calendar ?? '').trim(),
		pause_statuses: p.pause_statuses ?? [],
		conditions: p.conditions ?? []
	};
}

export const load: PageServerLoad = async ({ request, url, parent }) => {
	const cookie = request.headers.get('cookie');
	const [policies, report, timers, calendars, groups, me, layout] = await Promise.all([
		apiGet<{ policies: PolicyWire[] }>('/api/v1/sla/policies', { cookie }),
		apiGet<SLAReport>('/api/v1/sla/report?days=7', { cookie }),
		apiGet<{ timers: SLATimer[] }>('/api/v1/sla/timers?limit=50', { cookie }),
		apiGet<{ calendars: SLACalendar[] }>('/api/v1/sla/calendars', { cookie }),
		apiGet<{ groups: { name: string }[] }>('/api/v1/groups', { cookie }),
		whoami(cookie),
		parent()
	]);
	redirectAnonymous(layout.user ?? me, url, [policies, report, timers, calendars, groups]);
	return {
		policies: policies.ok ? (policies.data.policies ?? []).map(policyView) : [],
		report: report.ok ? report.data : null,
		timers: timers.ok ? timers.data.timers : [],
		calendars: calendars.ok ? calendars.data.calendars : [],
		groups: groups.ok ? (groups.data.groups ?? []).map((g) => g.name).filter(Boolean) : [],
		// Calendars and policies are editable only with sla:configure — asked of
		// the API, not guessed from the role name (hasPerm understands the admin "*").
		writer: hasPerm(me, 'sla:configure'),
		denied: !policies.ok && policies.status === 403
	};
};

async function requireCalendar(
	request: Request,
	name: string
): Promise<{ cal: SLACalendar } | { error: string }> {
	const res = await apiGet<{ calendars: SLACalendar[] }>('/api/v1/sla/calendars', {
		cookie: request.headers.get('cookie')
	});
	if (!res.ok) return { error: 'Could not load calendars, so nothing was saved.' };
	const cal = (res.data.calendars ?? []).find((c) => c.name === name);
	if (!cal) return { error: `Calendar ${name} was not found, so nothing was saved.` };
	return { cal };
}

async function putCalendar(
	request: Request,
	cookies: { get(name: string): string | undefined },
	name: string,
	body: Record<string, unknown>
) {
	return apiSend('PUT', `/api/v1/sla/calendars/${encodeURIComponent(name)}`, body, {
		cookie: request.headers.get('cookie'),
		csrf: csrfFrom(cookies, request)
	});
}

/**
 * The form edits the first window of each day. Later windows already stored
 * on that day are copied back so a save does not collapse a split shift.
 */
function hoursFrom(
	f: FormData,
	prev: SLACalendar['hours'] | undefined
): Record<string, { start: string; end: string }[]> {
	const hours: Record<string, { start: string; end: string }[]> = {};
	for (const d of WEEKDAYS) {
		const start = String(f.get(`${d}_start`) ?? '').trim();
		const end = String(f.get(`${d}_end`) ?? '').trim();
		const windows = prev?.[d];
		const existing = Array.isArray(windows) ? windows : [];
		const rest = existing.slice(1);
		if (start && end) hours[d] = [{ start, end }, ...rest];
		else if (start || end) {
			if (existing.length) hours[d] = existing;
		} else if (rest.length) hours[d] = rest;
	}
	return hours;
}

/** weekday key (mon…sun) for a YYYY-MM-DD date, matching the SLA parser's keys. */
function weekdayKey(day: string): string {
	const dt = new Date(`${day}T12:00:00Z`);
	if (isNaN(dt.getTime())) return '';
	return dt.toLocaleDateString('en-US', { weekday: 'short', timeZone: 'UTC' }).toLowerCase();
}

export const actions: Actions = {
	recalc: async ({ request, cookies }) => {
		try {
			const res = await apiSend<{ recomputed?: number }>('POST', '/api/v1/sla/recalc', {}, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
			const n = res.recomputed ?? 0;
			return { ok: `Recomputed SLA timers on ${n} ticket${n === 1 ? '' : 's'}.` };
		} catch (err) {
			return actionFail(err);
		}
	},
	savecal: async ({ request, cookies }) => {
		const f = await request.formData();
		const name = String(f.get('cal_name') ?? '').trim();
		const cal_description = String(f.get('cal_description') ?? '');
		const cal_timezone = String(f.get('cal_timezone') ?? 'UTC');
		if (!name) return actionFail({ status: 400, message: 'Calendar name is required.' }, { cal_name: name, cal_description, cal_timezone });
		// A missed list load used to PUT exceptions: []. Refuse unless this row came back.
		const found = await requireCalendar(request, name);
		if ('error' in found) return actionFail({ status: 400, message: found.error }, { cal_name: name, cal_description, cal_timezone });
		const prev = found.cal;
		try {
			await putCalendar(request, cookies, name, {
				description: cal_description,
				timezone: cal_timezone,
				is_active: f.get('cal_active') === 'on',
				hours: hoursFrom(f, prev.hours),
				exceptions: prev.exceptions ?? []
			});
			return { ok: `Calendar ${name} saved.` };
		} catch (err) {
			return actionFail(err, { cal_name: name, cal_description, cal_timezone });
		}
	},
	addexc: async ({ request, cookies }) => {
		const f = await request.formData();
		const name = String(f.get('cal_name') ?? '').trim();
		const day = String(f.get('day') ?? f.get('date') ?? '').trim();
		const kind = String(f.get('kind') ?? 'off');
		const ex_name = String(f.get('ex_name') ?? f.get('reason') ?? '');
		const ex_start = String(f.get('ex_start') ?? '').trim();
		const ex_end = String(f.get('ex_end') ?? '').trim();
		const submitted = { cal_name: name, day, date: day, kind, ex_name, reason: ex_name, ex_start, ex_end };
		if (!/^\d{4}-\d{2}-\d{2}$/.test(day)) return actionFail({ status: 400, message: 'Exception day must be YYYY-MM-DD.' }, submitted);
		const found = await requireCalendar(request, name);
		if ('error' in found) return actionFail({ status: 400, message: found.error }, submitted);
		const prev = found.cal;
		const exc: CalendarException = { day, name: ex_name, kind };
		if (kind === 'work') {
			if (!ex_start || !ex_end) return actionFail({ status: 400, message: 'A work day needs its opening and closing time.' }, submitted);
			// The engine reads exception hours under the weekday key of the date.
			exc.hours = { [weekdayKey(day)]: [{ start: ex_start, end: ex_end }] };
		}
		const exceptions = [...(prev.exceptions ?? []).filter((e) => e.day !== day), exc];
		try {
			await putCalendar(request, cookies, name, {
				description: prev.description ?? '',
				timezone: prev.timezone,
				is_active: prev.is_active,
				hours: prev.hours,
				exceptions
			});
			return { ok: `Exception ${day} set on ${name}.` };
		} catch (err) {
			return actionFail(err, submitted);
		}
	},
	delexc: async ({ request, cookies }) => {
		const f = await request.formData();
		const name = String(f.get('cal_name') ?? '').trim();
		const day = String(f.get('day') ?? '').trim();
		const found = await requireCalendar(request, name);
		if ('error' in found) return actionFail({ status: 400, message: found.error }, { cal_name: name, day });
		const prev = found.cal;
		try {
			await putCalendar(request, cookies, name, {
				description: prev.description ?? '',
				timezone: prev.timezone,
				is_active: prev.is_active,
				hours: prev.hours,
				exceptions: (prev.exceptions ?? []).filter((e) => e.day !== day)
			});
			return { ok: `Exception ${day} removed from ${name}.` };
		} catch (err) {
			return actionFail(err, { cal_name: name, day });
		}
	},
	newcal: async ({ request, cookies }) => {
		const f = await request.formData();
		const name = String(f.get('name') ?? '').trim();
		const description = String(f.get('description') ?? '');
		const timezone = String(f.get('timezone') ?? 'UTC');
		if (!name) return actionFail({ status: 400, message: 'Give the calendar a name.' }, { name, description, timezone });
		try {
			await putCalendar(request, cookies, name, {
				description,
				timezone,
				hours: { mon: [{ start: '08:00', end: '17:00' }], tue: [{ start: '08:00', end: '17:00' }], wed: [{ start: '08:00', end: '17:00' }], thu: [{ start: '08:00', end: '17:00' }], fri: [{ start: '08:00', end: '17:00' }] }
			});
			return { ok: `Calendar ${name} created — tweak its hours below.` };
		} catch (err) {
			return actionFail(err, { name, description, timezone });
		}
	},
	delcal: async ({ request, cookies }) => {
		const f = await request.formData();
		const id = String(f.get('cal_id') ?? '');
		try {
			await apiSend('DELETE', `/api/v1/sla/calendars/${encodeURIComponent(id)}`, {}, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
			return { ok: 'Calendar deleted — policies that named it now run 24x7.' };
		} catch (err) {
			return actionFail(err, { cal_id: id });
		}
	},
	savepolicy: async ({ request, cookies }) => {
		const f = await request.formData();
		const name = String(f.get('name') ?? '').trim();
		const description = String(f.get('description') ?? '');
		const sort = String(f.get('sort') ?? '');
		const calendar = String(f.get('calendar') ?? '');
		const warn_percent = String(f.get('warn_percent') ?? '');
		const first_response_minutes = String(f.get('first_response_minutes') ?? '');
		const first_fix_minutes = String(f.get('first_fix_minutes') ?? '');
		const resolution_minutes = String(f.get('resolution_minutes') ?? '');
		const escalate_group = String(f.get('escalate_group') ?? '');
		const escalate_priority = String(f.get('escalate_priority') ?? '');
		const pause_statuses = String(f.get('pause_statuses') ?? '');
		const conditions = String(f.get('conditions') ?? '');
		const submitted = {
			name,
			description,
			sort,
			calendar,
			warn_percent,
			first_response_minutes,
			first_fix_minutes,
			resolution_minutes,
			escalate_group,
			escalate_priority,
			pause_statuses,
			conditions
		};
		if (name.length < 2) return actionFail({ status: 400, message: 'Policy name must be at least 2 characters.' }, submitted);
		const built = policyBody(f);
		if ('error' in built) return actionFail({ status: 400, message: built.error }, submitted);
		try {
			await apiSend('PUT', `/api/v1/sla/policies/${encodeURIComponent(name)}`, built.body, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
			return { ok: `Policy ${name} saved.` };
		} catch (err) {
			return actionFail(err, submitted);
		}
	},
	delpolicy: async ({ request, cookies }) => {
		const f = await request.formData();
		const id = String(f.get('policy_id') ?? '').trim();
		if (!id) return actionFail({ status: 400, message: 'Missing policy id, so nothing was deleted.' }, { policy_id: id });
		try {
			await apiSend('DELETE', `/api/v1/sla/policies/${encodeURIComponent(id)}`, {}, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
			return { ok: 'Policy deleted. Its running timers are removed; past SLA events stay.' };
		} catch (err) {
			return actionFail(err, { policy_id: id });
		}
	}
};

const PRIORITIES = new Set(['critical', 'high', 'medium', 'low']);

function wholeNumber(raw: string, label: string): { n?: number; error?: string } {
	const s = raw.trim();
	if (!s) return {};
	const n = Number(s);
	if (!Number.isInteger(n)) return { error: `${label} must be a whole number.` };
	return { n };
}

/** Body matches sla.PolicyInput. Blank minute fields are omitted so they stay unset. */
function policyBody(f: FormData): { body: Record<string, unknown> } | { error: string } {
	const condRaw = String(f.get('conditions') ?? '').trim();
	let conditions: unknown = [];
	if (condRaw) {
		try {
			conditions = JSON.parse(condRaw);
		} catch {
			return { error: 'Conditions must be a JSON array.' };
		}
		if (!Array.isArray(conditions)) return { error: 'Conditions must be a JSON array of {field, op, value}.' };
	}
	const response = wholeNumber(String(f.get('first_response_minutes') ?? ''), 'First response');
	const fix = wholeNumber(String(f.get('first_fix_minutes') ?? ''), 'First fix');
	const resolution = wholeNumber(String(f.get('resolution_minutes') ?? ''), 'Resolution');
	const minuteError = response.error ?? fix.error ?? resolution.error;
	if (minuteError) return { error: minuteError };
	if (response.n == null && fix.n == null && resolution.n == null) {
		return { error: 'A policy needs at least one target: first response, first fix, or resolution.' };
	}
	for (const n of [response.n, fix.n, resolution.n]) {
		if (n != null && n <= 0) return { error: 'Targets must be at least 1 minute. Leave a phase blank to skip it.' };
	}
	const sort = wholeNumber(String(f.get('sort') ?? ''), 'Sort');
	if (sort.error) return { error: sort.error };
	const warn = wholeNumber(String(f.get('warn_percent') ?? ''), 'Warn percent');
	if (warn.error) return { error: warn.error };
	if (warn.n == null || warn.n < 1 || warn.n > 99) return { error: 'Warn percent must be a whole number from 1 to 99.' };
	const escalatePriority = String(f.get('escalate_priority') ?? '').trim();
	if (escalatePriority && !PRIORITIES.has(escalatePriority)) {
		return { error: 'Escalate priority must be critical, high, medium, or low.' };
	}
	const pause = String(f.get('pause_statuses') ?? '')
		.split(',')
		.map((s) => s.trim())
		.filter(Boolean);
	const body: Record<string, unknown> = {
		description: String(f.get('description') ?? ''),
		sort: sort.n ?? 0,
		is_active: f.get('is_active') === 'on',
		conditions,
		warn_percent: warn.n,
		pause_statuses: pause
	};
	if (response.n != null) body.first_response_minutes = response.n;
	if (fix.n != null) body.first_fix_minutes = fix.n;
	if (resolution.n != null) body.resolution_minutes = resolution.n;
	const calendar = String(f.get('calendar') ?? '').trim();
	if (calendar) body.calendar = calendar;
	const escalateGroup = String(f.get('escalate_group') ?? '').trim();
	if (escalateGroup) body.escalate_group = escalateGroup;
	if (escalatePriority) body.escalate_priority = escalatePriority;
	return { body };
}
