import { redirect } from '@sveltejs/kit';
import { actionFail, apiGet, apiSend, csrfFrom } from '#lib/server/api';
import { redirectAnonymous } from '#lib/server/auth';
import type { Actions, PageServerLoad } from './$types';

export interface IncidentRow {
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
	version: number;
}

export interface AlertRow {
	id: string;
	fingerprint: string;
	source: string;
	status: string;
	severity: string;
	title: string;
	ci_name?: string;
	ticket_id?: string;
	ticket_number?: string;
	/** Times this fingerprint has fired (deduplicated into one row). */
	occurrences: number;
	first_seen_at: string;
	last_seen_at: string;
}

export const load: PageServerLoad = async ({ request, url, cookies, parent }) => {
	const cookie = request.headers.get('cookie');
	const pir = url.searchParams.get('pir') ?? '';
	const status = url.searchParams.get('status') ?? '';
	const declare = (url.searchParams.get('declare') ?? '').trim();
	const [res, alerts, layout] = await Promise.all([
		apiGet<{ incidents: IncidentRow[]; total: number }>(
			`/api/v1/incidents${pir === 'open' ? '?pir=open' : ''}`,
			{ cookie }
		),
		apiGet<{ alerts: AlertRow[] | null }>('/api/v1/alerts', { cookie }),
		parent()
	]);
	redirectAnonymous(layout.user, url, [res, alerts]);
	return {
		pir,
		status,
		statusFilter: status || (pir === 'open' ? 'pir_pending' : 'all'),
		alerts: alerts.ok ? (alerts.data.alerts ?? []) : [],
		declare,
		incidents: res.ok ? res.data.incidents : [],
		denied: !res.ok && res.status === 403,
		csrf: csrfFrom(cookies, request)
	};
};

export const actions: Actions = {
	declare: async ({ request, cookies }) => {
		const f = await request.formData();
		const ticket = String(f.get('ticket') ?? '').trim();
		const severity = String(f.get('severity') ?? 'critical');
		const impact_statement = String(f.get('impact_statement') ?? '');
		if (!ticket) {
			return actionFail({ status: 400, message: 'Which incident ticket (INC-…)?' }, { ticket, severity, impact_statement });
		}
		let d: IncidentRow;
		try {
			d = await apiSend<IncidentRow>(
				'POST',
				'/api/v1/incidents',
				{
					ticket,
					severity,
					impact_statement
				},
				{ cookie: request.headers.get('cookie'), csrf: csrfFrom(cookies, request) }
			);
		} catch (err) {
			return actionFail(err, { ticket, severity, impact_statement });
		}
		redirect(303, `/incidents/${d.ticket_id}`);
	},
	ackAlert: async ({ request, cookies }) => {
		const f = await request.formData();
		const id = String(f.get('id') ?? '').trim();
		if (!id) return actionFail({ status: 400, message: 'Pick an alert to acknowledge.' });
		try {
			await apiSend('POST', `/api/v1/alerts/${encodeURIComponent(id)}/acknowledge`, {}, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
			return { ok: 'Alert acknowledged.' };
		} catch (err) {
			return actionFail(err, { id });
		}
	},
	ingestAlert: async ({ request, cookies }) => {
		const f = await request.formData();
		const fingerprint = String(f.get('fingerprint') ?? '').trim();
		const title = String(f.get('title') ?? '').trim();
		const severity = String(f.get('severity') ?? 'medium').trim() || 'medium';
		const source = String(f.get('source') ?? 'manual').trim() || 'manual';
		const ci = String(f.get('ci') ?? '').trim();
		const values = { fingerprint, title, severity, source, ci };
		if (!fingerprint) {
			return actionFail({ status: 400, message: 'A fingerprint is required to deduplicate alerts.' }, values);
		}
		const body: Record<string, string> = { fingerprint, severity, source, status: 'firing' };
		if (title) body.title = title;
		if (ci) body.ci = ci;
		try {
			await apiSend('POST', '/api/v1/alerts/ingest', body, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
			return { ok: `Alert ${fingerprint} ingested.` };
		} catch (err) {
			return actionFail(err, values);
		}
	}
};
