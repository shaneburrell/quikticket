import { error } from '@sveltejs/kit';
import { apiBase } from '#lib/server/api';
import type { RequestEvent } from './$types';

// Whole-tenant data bundle (GDPR / exit portability), proxied so the browser
// never needs API credentials. Enforcement stays where it belongs: the
// session cookie rides along and the API's tenant:export check is the single
// gate — REST, MCP and this route lean on the same rule.
export async function GET(ev: RequestEvent) {
	const res = await fetch(`${apiBase()}/api/v1/export/tenant`, {
		headers: { cookie: ev.request.headers.get('cookie') ?? '' }
	});
	if (!res.ok || !res.body) error(res.status === 403 ? 403 : 502, 'the tenant export could not be fetched');
	return new Response(res.body, {
		headers: {
			'Content-Type': 'application/json; charset=utf-8',
			'Content-Disposition': 'attachment; filename="quikticket-tenant-export.json"'
		}
	});
}
