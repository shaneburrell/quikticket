import { actionFail, apiGet, apiSend, csrfFrom } from '#lib/server/api';
import type { Actions, PageServerLoad } from './$types';

export interface Comm {
	id: string;
	kind: string;
	body: string;
	author_name?: string;
	posted_at: string;
}

export interface IncidentDetail {
	id: string;
	ticket_id: string;
	ticket_number: string;
	ticket_title: string;
	ticket_status: string;
	severity: string;
	impact_statement: string;
	commander_name?: string;
	declared_by_name?: string;
	declared_at: string;
	resolved_at?: string;
	pir_status: string;
	pir_notes: string;
	pir_completed_at?: string;
	version: number;
	comms?: Comm[];
}

export const load: PageServerLoad = async ({ request, params, cookies }) => {
	const cookie = request.headers.get('cookie');
	const res = await apiGet<IncidentDetail>(`/api/v1/incidents/${encodeURIComponent(params.ref)}`, {
		cookie
	});
	return {
		ref: params.ref,
		incident: res.ok ? res.data : null,
		status: res.ok ? 200 : res.status,
		csrf: csrfFrom(cookies, request)
	};
};

export const actions: Actions = {
	comms: async ({ request, params, cookies }) => {
		const f = await request.formData();
		const kind = String(f.get('kind') ?? 'stakeholder');
		const body = String(f.get('body') ?? '').trim();
		if (!body) return actionFail({ status: 400, message: 'Update message cannot be empty.' }, { kind, body });
		try {
			await apiSend(
				'POST',
				`/api/v1/incidents/${encodeURIComponent(params.ref)}/comms`,
				{ kind, body },
				{ cookie: request.headers.get('cookie'), csrf: csrfFrom(cookies, request) }
			);
			return { ok: 'Update posted — requester, assignee and commander notified.' };
		} catch (err) {
			return actionFail(err, { kind, body });
		}
	},
	resolve: async ({ request, params, cookies }) => {
		try {
			await apiSend('POST', `/api/v1/incidents/${encodeURIComponent(params.ref)}/resolve`, {}, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
			return { ok: 'Incident resolved — the PIR is now the open item.' };
		} catch (err) {
			return actionFail(err);
		}
	},
	pir: async ({ request, params, cookies }) => {
		const f = await request.formData();
		const notes = String(f.get('notes') ?? '');
		if (!notes.trim()) return actionFail({ status: 400, message: 'Post-incident review notes are required.' }, { notes });
		try {
			await apiSend(
				'POST',
				`/api/v1/incidents/${encodeURIComponent(params.ref)}/pir`,
				{ notes },
				{ cookie: request.headers.get('cookie'), csrf: csrfFrom(cookies, request) }
			);
			return { ok: 'Post-incident review recorded.' };
		} catch (err) {
			return actionFail(err, { notes });
		}
	}
};
