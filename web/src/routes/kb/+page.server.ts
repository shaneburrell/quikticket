import { redirect } from '@sveltejs/kit';
import { actionFail, apiGet, apiSend, csrfFrom } from '#lib/server/api';
import { hasPerm } from '#lib/server/auth';
import type { KBArticle, KBSpace } from '#lib/types';
import type { Actions, PageServerLoad } from './$types';

/** Validation failure: a 400 so the form is not treated as saved and keeps its input. */
const invalid = (message: string, values: Record<string, unknown> = {}) =>
	actionFail({ status: 400, body: { message } }, values);

export const load: PageServerLoad = async ({ request, url, cookies, parent }) => {
	const { user } = await parent();
	const cookie = request.headers.get('cookie');
	const q = url.searchParams.get('q') ?? '';
	const space = url.searchParams.get('space') ?? '';
	const semantic = url.searchParams.get('semantic') === 'true';
	const qs = `limit=60${q ? `&q=${encodeURIComponent(q)}` : ''}${space ? `&space=${encodeURIComponent(space)}` : ''}${semantic ? '&semantic=true' : ''}`;
	const [spaces, articles] = await Promise.all([
		apiGet<{ spaces: KBSpace[] | null }>('/api/v1/kb/spaces', { cookie }),
		apiGet<{ articles: KBArticle[] | null; total: number }>(`/api/v1/kb/articles?${qs}`, { cookie })
	]);
	return {
		q,
		space,
		semantic,
		spaces: spaces.ok ? spaces.data.spaces ?? [] : [],
		articles: articles.ok ? articles.data.articles ?? [] : [],
		total: articles.ok ? articles.data.total : 0,
		denied: !articles.ok && articles.status === 403,
		canWrite: hasPerm(user, 'kb:write'),
		canPublish: hasPerm(user, 'kb:publish'),
		csrf: csrfFrom(cookies, request)
	};
};

export const actions: Actions = {
	space: async ({ request, cookies }) => {
		const f = await request.formData();
		const name = String(f.get('name') ?? '').trim();
		const values = {
			name,
			description: String(f.get('description') ?? ''),
			private: f.get('private') === 'on'
		};
		if (!name) return invalid('Space needs a name.', values);
		try {
			await apiSend(
				'PUT',
				`/api/v1/kb/spaces/${encodeURIComponent(name)}`,
				{ description: values.description, is_private: values.private },
				{ cookie: request.headers.get('cookie'), csrf: csrfFrom(cookies, request) }
			);
			return { created_space: name };
		} catch (err) {
			return actionFail(err, values);
		}
	},
	create: async ({ request, cookies }) => {
		const f = await request.formData();
		const body = {
			space: String(f.get('space') ?? ''),
			title: String(f.get('title') ?? ''),
			body: String(f.get('body') ?? '')
		};
		if (!body.space || !body.title) return invalid('A space and a title are required.', body);
		let number: string;
		try {
			const art = await apiSend<KBArticle>('POST', '/api/v1/kb/articles', body, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
			number = art.number;
		} catch (err) {
			return actionFail(err, body);
		}
		// redirect() throws; it must stay outside the try or the catch turns
		// a successful create into an error page for an article that exists.
		redirect(303, `/kb/${number}`);
	},
	dead_links: async ({ request }) => {
		const res = await apiGet<{
			dead_links: { number: string; title: string; article_id: string; dead_ci_refs: number }[] | null;
		}>('/api/v1/kb/dead-links', { cookie: request.headers.get('cookie') });
		if (!res.ok) {
			return actionFail({ status: res.status, body: { message: deadLinkError(res.status, res.error) } });
		}
		return { dead_links: res.data.dead_links ?? [] };
	}
};

function deadLinkError(status: number, raw: string): string {
	try {
		const j = JSON.parse(raw) as { detail?: string };
		if (j.detail) return j.detail;
	} catch {
		/* problem bodies are JSON; anything else gets the status fallback */
	}
	if (status === 403) return 'Finding dead links needs kb:write.';
	return 'Could not load dead links.';
}
