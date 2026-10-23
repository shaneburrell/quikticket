import { fail, redirect } from '@sveltejs/kit';
import { actionFail, apiGet, apiSend, csrfFrom, errMessage } from '#lib/server/api';
import { redirectAnonymous } from '#lib/server/auth';
import type { Actions, PageServerLoad } from './$types';

interface AskHit {
	number: string;
	title: string;
	space?: string;
	body?: string;
}

interface CatalogLite {
	id: string;
	name: string;
	description?: string;
	category_name?: string;
}

// The search endpoint already scopes to a requester's own tickets (no
// tickets:read_all → own only), pages properly, and includes closed ones —
// exactly what "My requests" needs. The queue endpoint caps at 25 rows.
interface SearchEnvelope {
	items: TicketLite[];
}

interface TicketLite {
	id: string;
	number: string;
	title: string;
	status: string;
	status_category?: string;
	priority: string;
	updated_at?: string;
	created_at: string;
}

interface ApprovalsShape {
	approvals?: { step_id: string; subject: string; label: string; due_at: string; escalated: boolean }[];
}

interface PortalStatusView {
	services?: {
		id: string;
		name: string;
		tier: string;
		health_status: string;
		status_note: string;
		updated_at: string;
	}[];
	incidents?: {
		ticket_id: string;
		ticket_number: string;
		ticket_title: string;
		severity: string;
		impact_statement: string;
		affected_count: number;
		subscriber_count: number;
		viewer_affected: boolean;
		declared_at: string;
	}[];
}

export const load: PageServerLoad = async ({ request, url, parent }) => {
	const cookie = request.headers.get('cookie');
	const q = url.searchParams.get('q')?.trim() ?? '';

	const [search, hits, catalog, approvals, portalStatus, layout] = await Promise.all([
		apiGet<SearchEnvelope>('/api/v1/tickets?requester=me&sort=updated_at&dir=desc&limit=50', { cookie }),
		q ? apiGet<{ articles: AskHit[] }>(`/api/v1/kb/suggest?text=${encodeURIComponent(q)}&limit=4`, { cookie }) : Promise.resolve(null),
		apiGet<{ items?: CatalogLite[] }>('/api/v1/catalog', { cookie }),
		apiGet<ApprovalsShape>('/api/v1/approvals/pending', { cookie }),
		apiGet<PortalStatusView>('/api/v1/portal/status', { cookie }),
		parent()
	]);
	redirectAnonymous(layout.user, url, [search, hits, catalog, approvals, portalStatus]);
	const suggestions = hits?.ok ? hits.data.articles ?? [] : [];
	const catalogItems = catalog.ok ? catalog.data.items ?? [] : [];
	return {
		q,
		// `hits` stays for callers that already read the suggest list.
		hits: suggestions,
		suggestions,
		catalogMatches: matchCatalog(catalogItems, q),
		mine: search.ok ? search.data.items ?? [] : [],
		queueBroken: !search.ok,
		approvals: approvals.ok ? approvals.data.approvals ?? [] : [],
		portalStatus: {
			services: portalStatus.ok ? portalStatus.data.services ?? [] : [],
			incidents: portalStatus.ok ? portalStatus.data.incidents ?? [] : []
		}
	};
};

function matchCatalog(items: CatalogLite[], q: string): CatalogLite[] {
	const named = items.filter((it) => it.name);
	if (!q) return named.slice(0, 3);
	const needle = q.toLowerCase();
	return named.filter((it) => {
		const hay = `${it.name} ${it.description ?? ''} ${it.category_name ?? ''}`.toLowerCase();
		return hay.includes(needle);
	});
}

// Pending inbox rows are "ORD-12: reason" or "CHG-3: …". Orders and changes
// are the two subjects with a decide endpoint; anything else is linked only.
function decideTarget(raw: string): { ref: string; path: string } | null {
	const ord = /^ORD-\d+/.exec(raw);
	if (ord) return { ref: ord[0], path: `/api/v1/catalog/orders/${encodeURIComponent(ord[0])}` };
	const chg = /^CHG-\d+/.exec(raw);
	if (chg) return { ref: chg[0], path: `/api/v1/changes/${encodeURIComponent(chg[0])}` };
	return null;
}

const decide =
	(approve: boolean): Actions[string] =>
	async ({ request, cookies }) => {
		const f = await request.formData();
		const comment = String(f.get('comment') ?? '');
		const subject = String(f.get('subject') ?? f.get('order') ?? '');
		const target = decideTarget(subject);
		const decision = approve ? 'approve' : 'reject';
		// Each failure carries `error` (the enhanceForm toast) plus a per-section key
		// for the inline alert; the create form reads its own `open_error`.
		if (!target) {
			const msg = 'Open that record to record a decision.';
			return fail(400, { error: msg, decision_error: msg, comment, subject, decision });
		}
		try {
			const res = await apiSend<{ outcome: string }>(
				'POST',
				`${target.path}/${approve ? 'approve' : 'reject'}`,
				{ comment },
				{ cookie: request.headers.get('cookie'), csrf: csrfFrom(cookies, request) }
			);
			return { outcome: `${target.ref}: ${res.outcome}` };
		} catch (err) {
			return actionFail(err, { decision_error: errMessage(err), comment, subject, decision });
		}
	};

export const actions: Actions = {
	ask: async ({ request }) => {
		const form = await request.formData();
		const q = String(form.get('q') ?? '').trim();
		if (!q) return actionFail({ status: 400, message: 'Describe what you need.' });
		redirect(303, `/portal?q=${encodeURIComponent(q)}`);
	},

	open: async ({ request, cookies }) => {
		const form = await request.formData();
		const title = String(form.get('title') ?? '').trim();
		const description = String(form.get('description') ?? '').trim();
		if (!title) {
			const msg = 'A title is required.';
			return actionFail({ status: 400, message: msg }, { title, description, open_error: msg });
		}
		let number: string;
		try {
			const t = await apiSend<TicketLite>('POST', '/api/v1/tickets',
				{ type: 'service_request', title, ...(description ? { description } : {}) },
				{ cookie: request.headers.get('cookie'), csrf: csrfFrom(cookies, request) });
			number = t.number;
		} catch (err) {
			return actionFail(err, { title, description, open_error: errMessage(err) });
		}
		// outside the try — redirect() throws and this catch is for API errors only
		redirect(303, `/tickets/${number}`);
	},

	rate: async ({ request, cookies }) => {
		const form = await request.formData();
		const ref = String(form.get('ticket') ?? '');
		const id = String(form.get('id') ?? ref);
		const score = Number(form.get('score') ?? 0);
		if (!ref || score < 1 || score > 5) {
			const msg = 'Pick a rating from 1 to 5 stars.';
			return fail(400, { error: msg, r_error: msg });
		}
		try {
			await apiSend('POST', `/api/v1/tickets/${encodeURIComponent(ref)}/rating`, { score }, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
		} catch (err) {
			return actionFail(err, { r_error: errMessage(err) });
		}
		return { rated: score, ticketId: id };
	},

	// Same decide path as /orders: POST /catalog/orders/{ref}/approve|reject.
	approve: decide(true),
	reject: decide(false),

	affected: async ({ request, cookies }) => {
		const form = await request.formData();
		const ref = String(form.get('incident') ?? '').trim();
		if (!ref) {
			const msg = 'Incident reference required.';
			return fail(400, { error: msg, affected_error: msg });
		}
		try {
			await apiSend(
				'POST',
				`/api/v1/incidents/${encodeURIComponent(ref)}/affected`,
				{},
				{ cookie: request.headers.get('cookie'), csrf: csrfFrom(cookies, request) }
			);
			return { affected_incident: ref };
		} catch (err) {
			return actionFail(err, { affected_error: errMessage(err) });
		}
	}
};
