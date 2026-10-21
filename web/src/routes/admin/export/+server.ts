import { error } from '@sveltejs/kit';
import { apiBase } from '#lib/server/api';
import type { RequestEvent } from './$types';

// CSV governance export, proxied so the browser never needs API creds of its
// own. No extra gating here on purpose: the session cookie rides along and
// the API's audit:read check is the single enforcement point (REST, MCP, and
// this route all lean on the same rule).
export async function GET(ev: RequestEvent) {
	const res = await fetch(`${apiBase()}/api/v1/audit/export`, {
		headers: { cookie: ev.request.headers.get('cookie') ?? '' }
	});
	if (!res.ok || !res.body) error(res.status === 403 ? 403 : 502, 'the audit export could not be fetched');
	return new Response(res.body, {
		headers: {
			'Content-Type': 'text/csv; charset=utf-8',
			'Content-Disposition': 'attachment; filename="audit-trail.csv"'
		}
	});
}
