import { error } from '@sveltejs/kit';
import { actionFail, apiGet, apiSend, csrfFrom, errMessage } from '#lib/server/api';
import { has, whoami } from '#lib/server/auth';
import type { RoleInfo, TokenInfo } from '#lib/types';
import type { Actions, PageServerLoad } from './$types';

export const load: PageServerLoad = async ({ request, cookies, depends }) => {
	const user = await whoami(request.headers.get('cookie'));
	if (!user) error(401, 'Please sign in.');
	if (!has(user, 'token:manage')) error(403, 'This page needs the token:manage permission.');

	depends('qt:tokens');
	const fwd = { cookie: request.headers.get('cookie') ?? undefined };
	const [tokens, roles] = await Promise.all([
		apiGet<{ tokens: TokenInfo[] }>('/api/v1/tokens', fwd),
		apiGet<{ roles: RoleInfo[] }>('/api/v1/auth/roles', fwd)
	]);

	return {
		user,
		tokens: tokens.ok ? tokens.data.tokens : [],
		roles: roles.ok ? roles.data.roles : [],
		loadError: tokens.ok ? null : tokens.error,
		publicApiBase: (process.env.PUBLIC_API_URL ?? '').replace(/\/$/, ''),
		csrf: csrfFrom(cookies, request)
	};
};

async function mintToken({ request, cookies }: { request: Request; cookies: { get: (k: string) => string | undefined } }) {
	const form = await request.formData();
	const name = String(form.get('name') ?? '').trim();
	const expiresIn = String(form.get('expires_in') ?? '').trim();
	const scopes = form
		.getAll('scopes')
		.map((s) => String(s))
		.filter((s) => s !== '');

	if (!name) {
		return actionFail(
			{ status: 400, message: 'Give the token a name so you can find it later.' },
			{ formError: 'Give the token a name so you can find it later.', name }
		);
	}

	const fwd = {
		cookie: request.headers.get('cookie') ?? undefined,
		csrf: csrfFrom(cookies, request) ?? undefined
	};
	try {
		const created = await apiSend<{ token: string; id: string; mcp_endpoint?: string }>(
			'POST',
			'/api/v1/tokens',
			{ name, scopes, ...(expiresIn ? { expires_in: expiresIn } : {}) },
			fwd
		);
		return { createdToken: created.token, createdName: name, mcpEndpoint: created.mcp_endpoint ?? '' };
	} catch (err) {
		return actionFail(err, { formError: errMessage(err), name });
	}
}

export const actions: Actions = {
	create: mintToken,
	mint: mintToken,

	revoke: async ({ request, cookies }) => {
		const form = await request.formData();
		const id = String(form.get('id') ?? '');
		if (!id) return actionFail({ status: 400, message: 'Missing token id.' }, { formError: 'Missing token id.' });
		try {
			await apiSend('DELETE', `/api/v1/tokens/${encodeURIComponent(id)}`, undefined, {
				cookie: request.headers.get('cookie') ?? undefined,
				csrf: csrfFrom(cookies, request) ?? undefined
			});
			return { revoked: id };
		} catch (err) {
			return actionFail(err, { formError: errMessage(err) });
		}
	}
};
