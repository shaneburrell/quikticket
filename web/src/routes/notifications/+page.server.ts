import { error } from '@sveltejs/kit';
import { actionFail, apiGet, apiSend, csrfFrom } from '#lib/server/api';
import { hasPerm, whoami } from '#lib/server/auth';
import type { NotifInbox, NotifPrefs, WebhookEndpoint } from '#lib/types';

interface NotifPrefsStored extends NotifPrefs {
	muted_kinds?: string[];
}
import type { Actions, PageServerLoad } from './$types';

const EMPTY_INBOX: NotifInbox = { items: [], unread: 0 };

/** fetchInbox never throws: a degraded API shows an empty inbox plus an error banner. */
async function fetchInbox(
	request: Request,
	unread: boolean
): Promise<{ inbox: NotifInbox; error: string | null }> {
	try {
		const res = await apiGet<NotifInbox>(
			`/api/v1/notifications?limit=50${unread ? '&unread=true' : ''}`,
			{ cookie: request.headers.get('cookie') }
		);
		if (!res.ok) return { inbox: EMPTY_INBOX, error: res.error || 'Could not load notifications.' };
		return { inbox: { ...EMPTY_INBOX, ...res.data, items: res.data.items ?? [] }, error: null };
	} catch (err) {
		return { inbox: EMPTY_INBOX, error: err instanceof Error ? err.message : 'Could not load notifications.' };
	}
}

export const load: PageServerLoad = async ({ request, url, cookies }) => {
	const user = await whoami(request.headers.get('cookie'));
	if (!user) error(401, 'Please sign in.');
	const fwd = { cookie: request.headers.get('cookie') ?? undefined };
	const unread = url.searchParams.get('unread') === 'true';
	// Integrations are managed by whoever can steer the routing rulebook.
	const integrator = hasPerm(user, 'routing:manage');
	const [inboxResult, prefs, hooks] = await Promise.all([
		fetchInbox(request, unread),
		apiGet<NotifPrefsStored>('/api/v1/notifications/prefs', fwd),
		integrator ? apiGet<{ webhooks: WebhookEndpoint[] }>('/api/v1/webhooks', fwd) : null
	]);
	return {
		user,
		inbox: inboxResult.inbox,
		inboxError: inboxResult.error,
		unread,
		prefs: prefs.ok ? prefs.data : null,
		webhooks: hooks?.ok ? hooks.data.webhooks : [],
		integrator,
		csrf: csrfFrom(cookies, request)
	};
};

export const actions: Actions = {
	read: async ({ request, cookies }) => {
		const id = String((await request.formData()).get('id') ?? '');
		if (!id) return actionFail({ status: 400, message: 'No notification id supplied.' });
		try {
			await apiSend('POST', `/api/v1/notifications/${encodeURIComponent(id)}/read`, undefined, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
			return { ok: id };
		} catch (err) {
			return actionFail(err);
		}
	},
	read_all: async ({ request, cookies }) => {
		try {
			const marked = await apiSend<{ marked: number }>('POST', '/api/v1/notifications/read-all', undefined, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
			return { marked: marked.marked };
		} catch (err) {
			return actionFail(err);
		}
	},
	prefs: async ({ request, cookies }) => {
		const form = await request.formData();
		const quiet_start = String(form.get('quiet_start') ?? '');
		const quiet_end = String(form.get('quiet_end') ?? '');
		const quiet_tz = String(form.get('quiet_tz') ?? '').trim();
		const start = clock(quiet_start);
		const end = clock(quiet_end);
		const submitted = {
			prefs_form: true,
			quiet_start,
			quiet_end,
			quiet_tz,
			digest: String(form.get('digest') || 'instant'),
			in_app: form.get('in_app') !== null,
			email: form.get('email') !== null
		};
		if ((start || end || quiet_tz) && !(start && end)) {
			return actionFail(
				{ status: 400, message: 'Quiet hours need both a start and an end (HH:MM).' },
				submitted
			);
		}
		const quiet_hours: Record<string, string> = {};
		if (start && end) {
			quiet_hours.start = start;
			quiet_hours.end = end;
			if (quiet_tz) quiet_hours.tz = quiet_tz;
		}
		const muted_kinds = muteList(form);
		const body = {
			channels: {
				in_app: submitted.in_app,
				email: submitted.email
			},
			digest: submitted.digest,
			quiet_hours,
			muted_kinds
		};
		try {
			await apiSend('PUT', '/api/v1/notifications/prefs', body, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
			return { prefsSaved: true };
		} catch (err) {
			return actionFail(err, submitted);
		}
	},
	addhook: async ({ request, cookies }) => {
		const form = await request.formData();
		const name = String(form.get('hook_name') ?? '').trim();
		const submitted = {
			hook_form: 'add',
			hook_name: name,
			url: String(form.get('url') ?? '').trim(),
			platform: String(form.get('platform') ?? 'generic'),
			events: String(form.get('events') ?? '')
		};
		if (!name) return actionFail({ status: 400, message: 'Give the integration a name.' }, submitted);
		const events = submitted.events
			.split(',')
			.map((e) => e.trim())
			.filter(Boolean);
		const body = {
			name,
			url: submitted.url,
			platform: submitted.platform,
			events
		};
		try {
			await apiSend('PUT', `/api/v1/webhooks/${encodeURIComponent(name)}`, body, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
			return { ok: `Integration ${name} saved.` };
		} catch (err) {
			return actionFail(err, submitted);
		}
	},
	edithook: async ({ request, cookies }) => {
		const form = await request.formData();
		const name = String(form.get('hook_name') ?? '').trim();
		const submitted = {
			hook_form: 'edit',
			hook_name: name,
			url: String(form.get('url') ?? '').trim(),
			platform: String(form.get('platform') ?? 'generic'),
			events: String(form.get('events') ?? ''),
			is_active: form.get('is_active') !== null
		};
		if (!name) return actionFail({ status: 400, message: 'Give the integration a name.' }, submitted);
		const events = submitted.events
			.split(',')
			.map((e) => e.trim())
			.filter(Boolean);
		const body = {
			name,
			url: submitted.url,
			platform: submitted.platform,
			events,
			is_active: submitted.is_active
		};
		try {
			await apiSend('PUT', `/api/v1/webhooks/${encodeURIComponent(name)}`, body, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
			return { ok: `Integration ${name} saved.` };
		} catch (err) {
			return actionFail(err, submitted);
		}
	},
	delhook: async ({ request, cookies }) => {
		const form = await request.formData();
		const id = String(form.get('id') ?? '');
		try {
			await apiSend('DELETE', `/api/v1/webhooks/${encodeURIComponent(id)}`, undefined, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
			return { ok: 'Integration removed.' };
		} catch (err) {
			return actionFail(err, { id });
		}
	}
};

function muteList(form: FormData): string[] {
	const raw = [...form.getAll('muted_kinds'), form.get('muted_extra') ?? ''];
	const out: string[] = [];
	for (const part of raw) {
		for (const piece of String(part).split(',')) {
			const k = piece.trim();
			if (k && !out.includes(k)) out.push(k);
		}
	}
	return out;
}

function clock(raw: string): string {
	const v = raw.trim();
	const m = /^(\d{2}):(\d{2})/.exec(v);
	return m ? `${m[1]}:${m[2]}` : v;
}
