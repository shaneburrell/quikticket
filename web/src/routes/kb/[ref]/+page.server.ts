import { actionFail, apiGet, apiSend, csrfFrom } from '#lib/server/api';
import { hasPerm } from '#lib/server/auth';
import type { KBArticle, KBVersion } from '#lib/types';
import type { Actions, PageServerLoad } from './$types';

export const load: PageServerLoad = async ({ request, params, cookies, parent }) => {
	const { user } = await parent();
	const cookie = request.headers.get('cookie');
	const ref = encodeURIComponent(params.ref);
	const [article, versions] = await Promise.all([
		apiGet<KBArticle>(`/api/v1/kb/articles/${ref}`, { cookie }),
		apiGet<{ versions: KBVersion[] | null }>(`/api/v1/kb/articles/${ref}/versions`, { cookie }).catch(() => null)
	]);
	return {
		ref: params.ref,
		article: article.ok ? article.data : null,
		status: article.status,
		versions: versions?.ok ? versions.data.versions ?? [] : [],
		canWrite: hasPerm(user, 'kb:write'),
		canPublish: hasPerm(user, 'kb:publish'),
		csrf: csrfFrom(cookies, request)
	};
};

const goTo =
	(to: string): Actions[string] =>
	async ({ request, params, cookies }) => {
		try {
			const art = await apiSend<KBArticle>(
				'POST',
				`/api/v1/kb/articles/${encodeURIComponent(params.ref)}/transition`,
				{ to },
				{ cookie: request.headers.get('cookie'), csrf: csrfFrom(cookies, request) }
			);
			return { outcome: `${params.ref} → ${art.state}` };
		} catch (err) {
			return actionFail(err);
		}
	};

export const actions: Actions = {
	in_review: goTo('in_review'),
	approve: goTo('approved'),
	publish: goTo('published'),
	archive: goTo('archived'),
	draft: goTo('draft'),
	vote: async ({ request, params, cookies }) => {
		const f = await request.formData();
		const values = { helpful: String(f.get('helpful') ?? '') };
		try {
			await apiSend(
				'POST',
				`/api/v1/kb/articles/${encodeURIComponent(params.ref)}/vote`,
				{ helpful: values.helpful === 'yes' },
				{ cookie: request.headers.get('cookie'), csrf: csrfFrom(cookies, request) }
			);
			return { outcome: 'Thanks for the feedback.' };
		} catch (err) {
			return actionFail(err, values);
		}
	},
	update: async ({ request, params, cookies }) => {
		const f = await request.formData();
		const values = {
			title: String(f.get('title') ?? ''),
			body: String(f.get('body') ?? ''),
			change_note: String(f.get('change_note') ?? '')
		};
		try {
			const art = await apiSend<KBArticle>(
				'PATCH',
				`/api/v1/kb/articles/${encodeURIComponent(params.ref)}`,
				values,
				{ cookie: request.headers.get('cookie'), csrf: csrfFrom(cookies, request) }
			);
			return { outcome: `Saved version ${art.version}.` };
		} catch (err) {
			return actionFail(err, values);
		}
	}
};
