import { actionFail, apiGet, apiSend, csrfFrom } from '#lib/server/api';
import type { Actions, PageServerLoad } from './$types';

export interface Why {
	question: string;
	answer: string;
}

export interface LinkedTicket {
	id: string;
	number: string;
	title: string;
	status: string;
}

export interface ProblemDetail {
	id: string;
	number: string;
	title: string;
	status: string;
	severity: string;
	detection_method: string;
	cause: string;
	workaround?: string;
	five_whys: Why[];
	fishbone: Record<string, string[]>;
	known_error_article_id?: string;
	change_ref?: string;
	owner_name?: string;
	created_by_name?: string;
	closed_at?: string;
	version: number;
	created_at: string;
	updated_at: string;
	linked_tickets?: LinkedTicket[];
}

export interface KBArticleLite {
	number: string;
	title: string;
	state: string;
	kind: string;
}

export const load: PageServerLoad = async ({ request, params, cookies }) => {
	const cookie = request.headers.get('cookie');
	const ref = encodeURIComponent(params.number);
	const fwd = { cookie };
	const prob = await apiGet<ProblemDetail>(`/api/v1/problems/${ref}`, fwd);
	const p = prob.ok ? prob.data : null;
	// The known-error reference is an article id — fetch the row so the page
	// can show its number/title and link to the KB page.
	let knownErr: KBArticleLite | null = null;
	if (p?.known_error_article_id) {
		const art = await apiGet<KBArticleLite>(`/api/v1/kb/articles/${p.known_error_article_id}`, fwd);
		if (art.ok) knownErr = art.data;
	}
	return {
		number: params.number,
		problem: p,
		knownErr,
		status: prob.ok ? 200 : prob.status,
		csrf: csrfFrom(cookies, request)
	};
};

export const actions: Actions = {
	update: async ({ request, params, cookies }) => {
		const f = await request.formData();
		const body: Record<string, unknown> = {};
		const submitted: Record<string, string> = {};
		for (const key of ['title', 'severity', 'detection_method', 'cause', 'change_ref']) {
			if (f.has(key)) {
				const val = String(f.get(key) ?? '');
				body[key] = val;
				submitted[key] = val;
			}
		}
		if (f.has('root_cause') && !f.has('cause')) {
			const val = String(f.get('root_cause') ?? '');
			body.cause = val;
			submitted.cause = val;
		}
		if (f.has('workaround')) {
			const val = String(f.get('workaround') ?? '').trim();
			submitted.workaround = val;
			if (val) {
				const existingCause = typeof body.cause === 'string' ? body.cause.trim() : '';
				if (!existingCause.includes(val)) {
					body.cause = existingCause ? `${existingCause}\n\n**Workaround:** ${val}` : `**Workaround:** ${val}`;
					submitted.cause = String(body.cause);
				}
			}
		}
		try {
			await apiSend('PATCH', `/api/v1/problems/${encodeURIComponent(params.number)}`, body, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
			return { ok: 'Problem updated.' };
		} catch (err) {
			return actionFail(err, submitted);
		}
	},
	transition: async ({ request, params, cookies }) => {
		const f = await request.formData();
		const to = String(f.get('to') ?? '');
		try {
			const p = await apiSend<ProblemDetail>(
				'POST',
				`/api/v1/problems/${encodeURIComponent(params.number)}/transitions`,
				{ to },
				{ cookie: request.headers.get('cookie'), csrf: csrfFrom(cookies, request) }
			);
			return { ok: `${p.number} → ${p.status}` };
		} catch (err) {
			return actionFail(err, { to });
		}
	},
	addwhy: async ({ request, params, cookies }) => {
		const f = await request.formData();
		const question = String(f.get('question') ?? '');
		const answer = String(f.get('answer') ?? '');
		try {
			await apiSend(
				'POST',
				`/api/v1/problems/${encodeURIComponent(params.number)}/whys`,
				{ question, answer },
				{ cookie: request.headers.get('cookie'), csrf: csrfFrom(cookies, request) }
			);
			return { ok: 'Why recorded.' };
		} catch (err) {
			return actionFail(err, { question, answer });
		}
	},
	addcause: async ({ request, params, cookies }) => {
		const f = await request.formData();
		const category = String(f.get('category') ?? '').trim();
		const cause = String(f.get('cause') ?? '').trim();
		if (!category || !cause) {
			return actionFail({ status: 400, message: 'A category and a cause are both required.' }, { category, fishbone_cause: cause });
		}
		const fwd = { cookie: request.headers.get('cookie') };
		try {
			// The fishbone endpoint replaces the whole map: read-modify-write
			// so adding one cause keeps the rest of the skeleton.
			const cur = await apiGet<ProblemDetail>(
				`/api/v1/problems/${encodeURIComponent(params.number)}`,
				fwd
			);
			if (!cur.ok) {
				return actionFail({ status: 400, message: cur.error ?? 'Could not load the problem.' }, { category, fishbone_cause: cause });
			}
			const fish = { ...(cur.data.fishbone ?? {}) } as Record<string, string[]>;
			const existing = fish[category] ?? [];
			if (existing.some((c) => c.trim().toLowerCase() === cause.toLowerCase())) {
				return actionFail(
					{ status: 400, message: `"${cause}" is already listed under ${category}.` },
					{ category, fishbone_cause: cause }
				);
			}
			fish[category] = [...existing, cause];
			await apiSend(
				'PUT',
				`/api/v1/problems/${encodeURIComponent(params.number)}/fishbone`,
				{ categories: fish },
				{ cookie: request.headers.get('cookie'), csrf: csrfFrom(cookies, request) }
			);
			return { ok: `Cause added under ${category}.` };
		} catch (err) {
			return actionFail(err, { category, fishbone_cause: cause });
		}
	},
	link: async ({ request, params, cookies }) => {
		const f = await request.formData();
		const ticket = String(f.get('ticket') ?? '');
		try {
			await apiSend(
				'POST',
				`/api/v1/problems/${encodeURIComponent(params.number)}/tickets`,
				{ ticket },
				{ cookie: request.headers.get('cookie'), csrf: csrfFrom(cookies, request) }
			);
			return { ok: 'Ticket linked.' };
		} catch (err) {
			return actionFail(err, { ticket });
		}
	},
	unlink: async ({ request, params, cookies }) => {
		const f = await request.formData();
		const ticket = String(f.get('ticket') ?? '');
		try {
			await apiSend(
				'DELETE',
				`/api/v1/problems/${encodeURIComponent(params.number)}/tickets/${encodeURIComponent(ticket)}`,
				{},
				{ cookie: request.headers.get('cookie'), csrf: csrfFrom(cookies, request) }
			);
			return { ok: `Unlinked ${ticket}.` };
		} catch (err) {
			return actionFail(err, { ticket });
		}
	},
	knownerror: async ({ request, params, cookies }) => {
		const f = await request.formData();
		const article = String(f.get('article') ?? '');
		try {
			await apiSend(
				'PUT',
				`/api/v1/problems/${encodeURIComponent(params.number)}/known-error`,
				{ article },
				{ cookie: request.headers.get('cookie'), csrf: csrfFrom(cookies, request) }
			);
			return { ok: 'Article promoted to known error and linked.' };
		} catch (err) {
			return actionFail(err, { article });
		}
	}
};
