import { actionFail, apiGet, apiSend, csrfFrom } from '#lib/server/api';
import type { AuditRow, CatalogOrder, MyApproval } from '#lib/types';
import type { Actions, PageServerLoad } from './$types';

export const load: PageServerLoad = async ({ request, params, cookies }) => {
	const cookie = request.headers.get('cookie');
	const ref = encodeURIComponent(params.ref);
	const [order, audit, approvals] = await Promise.all([
		apiGet<CatalogOrder>(`/api/v1/catalog/orders/${ref}`, { cookie }),
		apiGet<{ audit: AuditRow[] }>(`/api/v1/catalog/orders/${ref}/audit`, { cookie }).catch(() => null),
		apiGet<{ approvals: MyApproval[] | null }>('/api/v1/approvals/pending', { cookie })
	]);
	const pending = approvals.ok ? approvals.data.approvals ?? [] : [];
	return {
		ref: params.ref,
		order: order.ok ? order.data : null,
		status: order.status,
		audit: audit?.ok ? audit.data.audit ?? [] : [],
		awaitingYou: pending.some((a) => orderRef(a.subject) === params.ref),
		csrf: csrfFrom(cookies, request)
	};
};

function orderRef(subject: string): string {
	const m = /^ORD-\d+/.exec(subject);
	return m ? m[0] : '';
}

export const actions: Actions = {
	approve: async ({ request, params, cookies }) => {
		const f = await request.formData();
		const values = { comment: String(f.get('comment') ?? '') };
		try {
			const res = await apiSend<{ outcome: string }>(
				'POST',
				`/api/v1/catalog/orders/${encodeURIComponent(params.ref)}/approve`,
				{ comment: values.comment },
				{ cookie: request.headers.get('cookie'), csrf: csrfFrom(cookies, request) }
			);
			return { outcome: `${params.ref}: ${res.outcome}` };
		} catch (err) {
			return actionFail(err, values);
		}
	},
	reject: async ({ request, params, cookies }) => {
		const f = await request.formData();
		const values = { comment: String(f.get('comment') ?? '') };
		try {
			const res = await apiSend<{ outcome: string }>(
				'POST',
				`/api/v1/catalog/orders/${encodeURIComponent(params.ref)}/reject`,
				{ comment: values.comment },
				{ cookie: request.headers.get('cookie'), csrf: csrfFrom(cookies, request) }
			);
			return { outcome: `${params.ref}: ${res.outcome}` };
		} catch (err) {
			return actionFail(err, values);
		}
	},
	cancel: async ({ request, params, cookies }) => {
		try {
			await apiSend('POST', `/api/v1/catalog/orders/${encodeURIComponent(params.ref)}/cancel`, {}, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
			return { outcome: `${params.ref}: cancelled` };
		} catch (err) {
			return actionFail(err);
		}
	}
};
