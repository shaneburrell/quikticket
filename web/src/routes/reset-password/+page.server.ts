import { actionFail, apiSend } from '#lib/server/api';
import type { Actions, PageServerLoad } from './$types';

export const load: PageServerLoad = async ({ url }) => {
	return {
		token: url.searchParams.get('token') ?? '',
		passwordReset: process.env.QUIK_PASSWORD_RESET === 'true'
	};
};

function resetOff() {
	return actionFail({ status: 404, message: 'Password reset is turned off for this deployment.' });
}

export const actions: Actions = {
	request: async ({ request }) => {
		if (process.env.QUIK_PASSWORD_RESET !== 'true') return resetOff();
		const email = String((await request.formData()).get('email') ?? '').trim();
		if (!email) return actionFail({ status: 400, message: 'Email is required.' }, { email });
		try {
			await apiSend('POST', '/api/v1/auth/password/reset/request', { email });
		} catch (err) {
			return actionFail(err, { email });
		}
		return { ok: 'If that account exists, a reset link is on its way.', message: 'If that account exists, a reset link is on its way.', email };
	},

	confirm: async ({ request }) => {
		if (process.env.QUIK_PASSWORD_RESET !== 'true') return resetOff();
		const form = await request.formData();
		const token = String(form.get('token') ?? '').trim();
		const password = String(form.get('password') ?? '');
		const confirm = String(form.get('confirm') ?? '');
		if (!token || !password) {
			return actionFail({ status: 400, message: 'Token and a new password are required.' }, { token });
		}
		if (password.length < 10) {
			return actionFail({ status: 400, message: 'Password must be at least 10 characters.' }, { token });
		}
		if (password !== confirm) {
			return actionFail({ status: 400, message: 'The two passwords do not match.' }, { token });
		}
		try {
			await apiSend('POST', '/api/v1/auth/password/reset/confirm', { token, password });
		} catch (err) {
			return actionFail(err, { token });
		}
		return { ok: 'Password updated. You can sign in.', message: 'Password updated. You can sign in.', token };
	}
};
