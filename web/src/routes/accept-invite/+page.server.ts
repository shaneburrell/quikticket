import { redirect } from '@sveltejs/kit';
import { actionFail } from '#lib/server/api';
import { AcceptInviteError, acceptInvite } from '#lib/server/auth';
import type { Actions, PageServerLoad } from './$types';

export const load: PageServerLoad = async ({ parent }) => {
	const { user } = await parent();
	// A signed-in person may be the invited account. Sending them home drops
	// the token before they can join, and their password must not be replaced.
	return { signedInEmail: user?.email ?? '' };
};

function inviteStatus(code: string): number {
	if (code === 'invite_wrong_user') return 403;
	if (code === 'invite_signin_required' || code === 'already_member') return 409;
	if (code === 'weak_password' || code === 'password_mismatch') return 400;
	if (code === 'invite_invalid') return 401;
	return 400;
}

export const actions: Actions = {
	// Sole action, so it is the default — no named-action mixing on this route.
	default: async ({ request, cookies, url }) => {
		const form = await request.formData();
		const token = String(form.get('token') ?? url.searchParams.get('token') ?? '');
		const password = String(form.get('password') ?? '');
		const confirm = String(form.get('confirm') ?? '');

		if (!token) {
			return actionFail(
				{ status: 400, body: { message: 'This link is missing its invite token.', code: '' } },
				{ accountExists: false, needsPassword: false, wrongUser: false }
			);
		}
		if ((password || confirm) && password !== confirm) {
			return actionFail(
				{ status: 400, body: { message: 'The two passwords do not match.', code: 'password_mismatch' } },
				{ accountExists: false, needsPassword: true, wrongUser: false }
			);
		}
		if (password && password.length < 10) {
			return actionFail(
				{ status: 400, body: { message: 'Password must be at least 10 characters.', code: 'weak_password' } },
				{ accountExists: false, needsPassword: true, wrongUser: false }
			);
		}
		let role = '';
		try {
			// Forward the browser cookie so an existing session is the account
			// that joins. The API ignores a new password in that case.
			role = await acceptInvite(cookies, { token, password }, request.headers.get('cookie'), request);
		} catch (err) {
			const code = err instanceof AcceptInviteError ? err.code : '';
			const message = err instanceof Error ? err.message : 'Could not accept the invite.';
			const requestId = err instanceof AcceptInviteError ? err.requestId : '';
			const accountExists =
				code === 'invite_signin_required' || code === 'invite_wrong_user' || code === 'already_member';
			return actionFail(
				{
					status: inviteStatus(code),
					body: { message, code, ...(requestId ? { requestId } : {}) }
				},
				{
					accountExists,
					needsPassword: code === 'weak_password' || code === 'password_mismatch',
					wrongUser: code === 'invite_wrong_user'
				}
			);
		}
		// A brand-new admin has an empty tenant in front of them; put them at
		// the checklist instead of an empty dashboard.
		redirect(303, role === 'admin' ? '/onboarding' : '/');
	}
};
