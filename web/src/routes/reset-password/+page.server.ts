import { fail, isHttpError } from '@sveltejs/kit';
import { apiSend } from '#lib/server/api';
import type { Actions, PageServerLoad } from './$types';

export const load: PageServerLoad = async ({ url }) => {
	return {
		token: url.searchParams.get('token') ?? '',
		passwordReset: process.env.QUIK_PASSWORD_RESET === 'true'
	};
};

function messageOf(err: unknown): string {
	if (isHttpError(err)) {
		const body = err.body;
		if (body && typeof body === 'object' && 'message' in body && typeof body.message === 'string') {
			return body.message;
		}
	}
	return 'Request failed.';
}

function resetOff() {
	return fail(404, { error: 'Password reset is turned off for this deployment.' });
}

export const actions: Actions = {
	request: async ({ request }) => {
		if (process.env.QUIK_PASSWORD_RESET !== 'true') return resetOff();
		const email = String((await request.formData()).get('email') ?? '').trim();
		if (!email) return fail(400, { error: 'Email is required.' });
		try {
			await apiSend('POST', '/api/v1/auth/password/reset/request', { email });
		} catch (err) {
			return fail(400, { error: messageOf(err) });
		}
		return { ok: 'If that account exists, a reset link is on its way.' };
	},

	confirm: async ({ request }) => {
		if (process.env.QUIK_PASSWORD_RESET !== 'true') return resetOff();
		const form = await request.formData();
		const token = String(form.get('token') ?? '').trim();
		const password = String(form.get('password') ?? '');
		const confirm = String(form.get('confirm') ?? '');
		if (!token || !password) return fail(400, { error: 'Token and a new password are required.', token });
		if (password.length < 10) {
			return fail(400, { error: 'Password must be at least 10 characters.', token });
		}
		if (password !== confirm) {
			return fail(400, { error: 'The two passwords do not match.', token });
		}
		try {
			await apiSend('POST', '/api/v1/auth/password/reset/confirm', { token, password });
		} catch (err) {
			return fail(400, { error: messageOf(err), token });
		}
		return { ok: 'Password updated. You can sign in.', token };
	}
};
