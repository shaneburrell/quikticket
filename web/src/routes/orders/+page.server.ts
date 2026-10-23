import { actionFail, apiGet, apiSend, csrfFrom } from '#lib/server/api';
import { redirectAnonymous } from '#lib/server/auth';
import type { CatalogOrder, MyApproval } from '#lib/types';
import type { Actions, PageServerLoad } from './$types';

// "ORD-1001: reason" carries the ref inside the shared approval inbox.
function orderRef(subject: string): string {
	const m = /^ORD-\d+/.exec(subject);
	return m ? m[0] : '';
}

export const load: PageServerLoad = async ({ request, url, cookies, parent }) => {
	const cookie = request.headers.get('cookie');
	const state = url.searchParams.get('state') ?? '';
	const mine = url.searchParams.get('mine') === 'true';
	const qs = `limit=100${state ? `&state=${encodeURIComponent(state)}` : ''}${mine ? '&mine=true' : ''}`;
	const [orders, approvals, layout] = await Promise.all([
		apiGet<{ orders: CatalogOrder[]; total: number }>(`/api/v1/catalog/orders?${qs}`, { cookie }),
		apiGet<{ approvals: MyApproval[] }>('/api/v1/approvals/pending', { cookie }).catch(() => null),
		parent()
	]);
	redirectAnonymous(layout.user, url, [orders, approvals]);
	const orderApprovals = (approvals?.ok ? approvals.data.approvals ?? [] : []).filter((a) =>
		orderRef(a.subject)
	);
	return {
		state,
		mine,
		orders: orders.ok ? orders.data.orders ?? [] : [],
		total: orders.ok ? orders.data.total : 0,
		approvals: orderApprovals,
		denied: !orders.ok && orders.status === 403,
		csrf: csrfFrom(cookies, request)
	};
};

const decide =
	(approve: boolean): Actions[string] =>
	async ({ request, cookies }) => {
		const f = await request.formData();
		const ref = String(f.get('order') ?? '');
		const values = { order: ref, comment: String(f.get('comment') ?? '') };
		try {
			const res = await apiSend<{ outcome: string }>(
				'POST',
				`/api/v1/catalog/orders/${encodeURIComponent(ref)}/${approve ? 'approve' : 'reject'}`,
				{ comment: values.comment },
				{ cookie: request.headers.get('cookie'), csrf: csrfFrom(cookies, request) }
			);
			return { outcome: `${ref}: ${res.outcome}` };
		} catch (err) {
			return actionFail(err, values);
		}
	};

export const actions: Actions = {
	approve: decide(true),
	reject: decide(false)
};
