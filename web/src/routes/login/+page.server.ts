import { fail, redirect } from '@sveltejs/kit';
import { actionFail } from '#lib/server/api';
import { login, logout } from '#lib/server/auth';
import type { Actions, PageServerLoad } from './$types';

export const load: PageServerLoad = async ({ parent, url }) => {
	const { user } = await parent();
	if (user) redirect(303, '/');
	return {
		passwordReset: process.env.QUIK_PASSWORD_RESET === 'true',
		// Operator gate. The code field stays collapsed until a sign-in actually
		// needs it (form.mfa), so people without an authenticator are not shown
		// a fourth required box.
		mfaEnabled: process.env.QUIK_MFA_ENABLED === 'true',
		// Carried through the form as a hidden field so it survives the POST.
		next: url.searchParams.get('next') ?? '',
		// Browser-reachable API origin for the SSO start link (runtime env, no rebuild).
		publicApiUrl: (process.env.PUBLIC_API_URL ?? '').replace(/\/+$/, '')
	};
};

// sameOriginPath keeps a post-login redirect on this host. A value that
// starts with "//" or a backslash is another site, and SvelteKit turns
// those into a 500 rather than a Location header.
function sameOriginPath(next: string | null, origin: string): string {
	if (!next || !next.startsWith('/') || next.startsWith('//') || next.includes('\\') || next.includes('\n') || next.includes('\r')) {
		return '/';
	}
	try {
		const dest = new URL(next, origin);
		if (dest.origin !== origin) return '/';
		return dest.pathname + dest.search + dest.hash;
	} catch {
		return '/';
	}
}

export const actions: Actions = {
	// Named action: Kit 3 forbids mixing a default action with named ones, and the
	// logout form on this page needs `?/logout` to stay addressable.
	login: async ({ request, cookies, url }) => {
		const form = await request.formData();
		const email = String(form.get('email') ?? '').trim();
		const password = String(form.get('password') ?? '');
		const tenant = String(form.get('tenant') ?? '').trim();
		const code = String(form.get('totp_code') ?? form.get('code') ?? '').trim();
		const next = String(form.get('next') || url.searchParams.get('next') || '');

		if (!email || !password) {
			return fail(400, { email, tenant, next, mfa: false, error: 'Email and password are required.' });
		}
		try {
			await login(cookies, { email, password, tenant: tenant || undefined, code: code || undefined });
		} catch (err) {
			const coded = err as Error & { code?: string };
			// auth.login() tags transport failures so they are not reported as bad credentials.
			if (coded.code === 'network') {
				return actionFail({ status: 503, message: 'The sign-in service is unavailable. Try again shortly.' }, {
					email,
					tenant,
					next,
					mfa: false
				});
			}
			const mfa = coded.code === 'mfa_required' || coded.code === 'mfa_invalid';
			return fail(401, {
				email,
				tenant,
				next,
				mfa,
				error: err instanceof Error ? err.message : 'Sign-in failed.'
			});
		}
		redirect(303, sameOriginPath(next, url.origin));
	},

	logout: async ({ cookies, request, url }) => {
		const form = await request.formData().catch(() => null);
		const next = sameOriginPath(String(form?.get('next') || url.searchParams.get('next') || ''), url.origin);
		await logout(
			cookies,
			request.headers.get('cookie') ?? undefined,
			cookies.get('qt_csrf') ?? undefined
		);
		redirect(303, next === '/' ? '/login' : `/login?next=${encodeURIComponent(next)}`);
	}
};
