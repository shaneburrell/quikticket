import { redirect } from '@sveltejs/kit';
import { actionFail, apiGet, apiSend, csrfFrom } from '#lib/server/api';
import { redirectAnonymous } from '#lib/server/auth';
import type { Actions, PageServerLoad } from './$types';

export interface ProblemRow {
	id: string;
	number: string;
	title: string;
	status: string;
	severity: string;
	cause?: string;
	linked_tickets?: { number: string }[];
	updated_at: string;
}

export const load: PageServerLoad = async ({ request, url, cookies, parent }) => {
	const cookie = request.headers.get('cookie');
	const status = url.searchParams.get('status') ?? '';
	const q = url.searchParams.get('q') ?? '';
	const [res, layout] = await Promise.all([
		apiGet<{ problems: ProblemRow[]; total: number }>(
			`/api/v1/problems?limit=50${status ? `&status=${encodeURIComponent(status)}` : ''}${q ? `&q=${encodeURIComponent(q)}` : ''}`,
			{ cookie }
		),
		parent()
	]);
	redirectAnonymous(layout.user, url, [res]);
	return {
		status,
		q,
		problems: res.ok ? res.data.problems : [],
		total: res.ok ? res.data.total : 0,
		denied: !res.ok && res.status === 403,
		csrf: csrfFrom(cookies, request)
	};
};

export const actions: Actions = {
	create: async ({ request, cookies }) => {
		const f = await request.formData();
		const title = String(f.get('title') ?? '').trim();
		const severity = String(f.get('severity') ?? 'medium');
		const cause = String(f.get('cause') ?? '');
		if (!title) return actionFail({ status: 400, message: 'A title is required.' }, { title, severity, cause });
		let created: ProblemRow;
		try {
			created = await apiSend<ProblemRow>(
				'POST',
				'/api/v1/problems',
				{
					title,
					severity,
					cause
				},
				{ cookie: request.headers.get('cookie'), csrf: csrfFrom(cookies, request) }
			);
		} catch (err) {
			return actionFail(err, { title, severity, cause });
		}
		redirect(303, `/problems/${created.number}`);
	}
};
