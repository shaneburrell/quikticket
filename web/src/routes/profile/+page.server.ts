import { redirect } from '@sveltejs/kit';
import { actionFail, apiBase, apiGet, apiSend, csrfFrom } from '#lib/server/api';
import type { Whoami } from '#lib/types';
import type { Actions, PageServerLoad } from './$types';

interface SessionRow {
	id: string;
	tenant_id: string;
	user_agent: string;
	ip: string;
	expires_at: string;
	last_seen_at: string;
	created_at: string;
	current: boolean;
}

export const load: PageServerLoad = async ({ parent, request }) => {
	const layout = await parent();
	if (!layout.user) redirect(303, '/login?next=/profile');
	const sessions = await apiGet<{ sessions: SessionRow[] | null }>('/api/v1/me/sessions', {
		cookie: request.headers.get('cookie')
	});
	return {
		user: layout.user,
		flags: layout.flags,
		sessions: sessions.ok ? (sessions.data.sessions ?? []) : [],
		sessionsError: sessions.ok ? '' : sessions.error
	};
};

export const actions: Actions = {
	profile: async ({ request, cookies }) => {
		const form = await request.formData();
		const body = {
			display_name: String(form.get('display_name') ?? '').trim(),
			title: String(form.get('title') ?? '').trim(),
			phone: String(form.get('phone') ?? '').trim(),
			locale: String(form.get('locale') ?? '').trim(),
			timezone: String(form.get('timezone') ?? '').trim()
		};
		if (!body.display_name) return actionFail({ status: 400, message: 'Display name is required.' }, body);
		try {
			await apiSend<Whoami>('PATCH', '/api/v1/me/profile', body, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
		} catch (err) {
			return actionFail(err, body);
		}
		return { ok: 'Profile saved.', ...body };
	},

	password: async ({ request, cookies }) => {
		const form = await request.formData();
		const current_password = String(form.get('current_password') ?? '');
		const new_password = String(form.get('new_password') ?? '');
		const confirm = String(form.get('confirm_password') ?? '');
		if (!current_password || !new_password) {
			return actionFail({ status: 400, message: 'Current and new passwords are required.' });
		}
		if (new_password.length < 10) {
			return actionFail({ status: 400, message: 'New password must be at least 10 characters.' });
		}
		if (new_password !== confirm) {
			return actionFail({ status: 400, message: 'The two passwords do not match.' });
		}
		try {
			await apiSend('POST', '/api/v1/me/password', { current_password, new_password }, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
		} catch (err) {
			return actionFail(err);
		}
		return { ok: 'Password changed.' };
	},

	revoke: async ({ request, cookies }) => {
		const id = String((await request.formData()).get('id') ?? '').trim();
		if (!id) return actionFail({ status: 400, message: 'No session id supplied.' });
		try {
			await apiSend('DELETE', `/api/v1/me/sessions/${encodeURIComponent(id)}`, undefined, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
		} catch (err) {
			return actionFail(err);
		}
		return { ok: 'Session revoked.' };
	},

	mfa_enroll: async ({ request, cookies }) => {
		try {
			const res = await apiSend<{ secret: string; otpauth_url: string }>('POST', '/api/v1/me/mfa/enroll', {}, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
			return {
				enroll: true,
				ok: 'Scan this code in an authenticator app, then confirm the 6-digit code.',
				secret: res.secret,
				otpauth_url: res.otpauth_url,
				otpauth: res.otpauth_url
			};
		} catch (err) {
			return actionFail(err);
		}
	},

	mfa_confirm: async ({ request, cookies }) => {
		const form = await request.formData();
		const code = String(form.get('code') ?? '').trim();
		const secret = String(form.get('secret') ?? '');
		const otpauth_url = String(form.get('otpauth_url') ?? '');
		const stillEnrolling =
			secret && otpauth_url
				? { enroll: true as const, secret, otpauth_url, otpauth: otpauth_url }
				: {};
		if (!code) {
			return actionFail({ status: 400, message: 'Enter the code from your authenticator app.' }, stillEnrolling);
		}
		try {
			await apiSend('POST', '/api/v1/me/mfa/confirm', { code }, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
		} catch (err) {
			return actionFail(err, stillEnrolling);
		}
		return { ok: 'Authenticator enabled.', enrolled: true };
	},

	avatar: async ({ request, cookies }) => {
		const form = await request.formData();
		const file = form.get('file');
		if (!(file instanceof File) || file.size === 0) {
			return actionFail({ status: 400, message: 'Choose an image.' });
		}
		// Same cap as the API (maxAvatarBytes = 2<<20).
		if (file.size > 2 * 1024 * 1024) {
			return actionFail({ status: 400, message: 'Avatar must be a non-empty image under 2MB.' });
		}
		const body = new FormData();
		body.set('file', file, file.name);
		const headers: Record<string, string> = {};
		const cookie = request.headers.get('cookie');
		if (cookie) headers.Cookie = cookie;
		const csrf = csrfFrom(cookies, request);
		if (csrf) headers['X-CSRF-Token'] = csrf;
		let res: Response;
		try {
			res = await fetch(`${apiBase()}/api/v1/me/avatar`, { method: 'POST', headers, body });
		} catch (err) {
			return actionFail({
				status: 502,
				message: err instanceof Error ? err.message : 'Upload failed.'
			});
		}
		if (!res.ok) {
			const text = await res.text();
			let detail = 'Upload failed.';
			try {
				const parsed = JSON.parse(text) as { detail?: string };
				if (parsed.detail) detail = parsed.detail;
			} catch {
				/* keep the generic line */
			}
			return actionFail({ status: res.status >= 500 ? 502 : 400, message: detail });
		}
		return { ok: 'Avatar updated.', avatarRev: String(Date.now()) };
	}
};
