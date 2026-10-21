import { actionFail, apiGet, apiSend, csrfFrom } from '#lib/server/api';
import type { CI, CIRelation, CIType, ImpactRow, MaintenanceWindow } from '#lib/types';
import type { Actions, PageServerLoad } from './$types';

/** Validation failure: a 400 so the form is not treated as saved and keeps its input. */
const invalid = (message: string, values: Record<string, unknown> = {}) =>
	actionFail({ status: 400, body: { message } }, values);

export const load: PageServerLoad = async ({ request, params, cookies }) => {
	const cookie = request.headers.get('cookie');
	const ref = encodeURIComponent(params.ref);
	const [ci, rels, impact, soft, windows, tickets, types, catalog] = await Promise.all([
		apiGet<CI>(`/api/v1/cmdb/cis/${ref}`, { cookie }),
		apiGet<{ relationships: CIRelation[] }>(`/api/v1/cmdb/cis/${ref}/relationships`, { cookie }),
		apiGet<{ impacts: ImpactRow[] }>(`/api/v1/cmdb/impact/${ref}?direction=impacts`, { cookie }),
		apiGet<{ impacts: ImpactRow[] }>(`/api/v1/cmdb/impact/${ref}?direction=dependencies`, { cookie }),
		apiGet<{ windows: MaintenanceWindow[] }>(`/api/v1/cmdb/cis/${ref}/windows`, { cookie }),
		apiGet<{ tickets: { id: string; number: string; title: string; status: string; priority: string }[] }>(
			`/api/v1/cmdb/cis/${ref}/tickets`,
			{ cookie }
		),
		apiGet<{ types: CIType[] | null }>('/api/v1/cmdb/types', { cookie }),
		apiGet<{ cis: CI[] | null }>('/api/v1/cmdb/cis?limit=200', { cookie })
	]);
	return {
		ref: params.ref,
		ci: ci.ok ? ci.data : null,
		status: ci.ok ? 200 : ci.status,
		rels: rels.ok ? rels.data.relationships ?? [] : [],
		impact: impact.ok ? impact.data.impacts ?? [] : [],
		dependencies: soft.ok ? soft.data.impacts ?? [] : [],
		windows: windows.ok ? windows.data.windows ?? [] : [],
		tickets: tickets.ok ? tickets.data.tickets ?? [] : [],
		types: types.ok ? types.data.types ?? [] : [],
		catalog: catalog.ok ? catalog.data.cis ?? [] : [],
		csrf: csrfFrom(cookies, request)
	};
};

export const actions: Actions = {
	update: async ({ request, params, cookies }) => {
		const f = await request.formData();
		const body: Record<string, unknown> = {
			type: String(f.get('type') ?? '').trim(),
			description: String(f.get('description') ?? ''),
			status: String(f.get('status') ?? '').trim(),
			use_status: String(f.get('use_status') ?? '').trim(),
			criticality: String(f.get('criticality') ?? '').trim(),
			location: String(f.get('location') ?? ''),
			support_group: String(f.get('support_group') ?? '')
		};
		const values: Record<string, unknown> = { ...body };
		if (!body.type || !body.status || !body.criticality || !body.use_status) {
			return invalid('Type, status, use, and criticality are required.', values);
		}
		const keys = f.getAll('attr_key').map((k) => String(k).trim());
		const vals = f.getAll('attr_val').map((v) => String(v));
		if (keys.length > 0 || f.has('attributes_present')) {
			const attrs: Record<string, unknown> = {};
			for (let i = 0; i < keys.length; i++) {
				const k = keys[i];
				if (!k) continue;
				attrs[k] = vals[i] ?? '';
			}
			body.attributes = attrs;
			values.attributes = attrs;
		}
		try {
			await apiSend('PATCH', `/api/v1/cmdb/cis/${encodeURIComponent(params.ref)}`, body, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
			return { outcome: 'Configuration item saved.' };
		} catch (err) {
			return actionFail(err, values);
		}
	},
	relate: async ({ request, params, cookies }) => {
		const f = await request.formData();
		const body = {
			source: params.ref,
			target: String(f.get('target') ?? '').trim(),
			relation: String(f.get('relation') ?? '').trim()
		};
		const values = { target: body.target, relation: body.relation };
		if (!body.target || !body.relation) return invalid('Pick a target and a relationship.', values);
		if (body.target === params.ref) return invalid('A CI cannot relate to itself.', values);
		try {
			await apiSend('POST', '/api/v1/cmdb/relationships', body, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
			return { outcome: `Linked ${body.relation} ${body.target}.` };
		} catch (err) {
			return actionFail(err, values);
		}
	},
	unlink: async ({ request, cookies }) => {
		const f = await request.formData();
		const id = String(f.get('id') ?? '').trim();
		const values = { id };
		if (!id) return invalid('Missing relationship.', values);
		try {
			await apiSend('DELETE', `/api/v1/cmdb/relationships/${encodeURIComponent(id)}`, undefined, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
			return { outcome: 'Relationship removed.' };
		} catch (err) {
			return actionFail(err, values);
		}
	}
};
