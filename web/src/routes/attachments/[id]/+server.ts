import { error } from '@sveltejs/kit';
import { apiBase } from '#lib/server/api';
import type { RequestHandler } from './$types';

/**
 * BFF download proxy: the browser asks the web origin for /attachments/{id}; this
 * forwards the session cookie to the API and streams the bytes back. Keeps downloads
 * same-origin (no cross-origin cookie / CORS concerns) under Compose. The API route
 * /api/v1/attachments/{id} stays reachable through the vite/ingress proxy as well.
 */
export const GET: RequestHandler = async ({ params, request, getClientAddress }) => {
	const cookie = request.headers.get('cookie');
	let clientIp = '';
	try {
		clientIp = getClientAddress();
	} catch {
		/* no adapter-provided address (tests): omit X-Forwarded-For */
	}
	let upstream: Response;
	try {
		upstream = await fetch(`${apiBase()}/api/v1/attachments/${encodeURIComponent(params.id)}`, {
			headers: {
				...(cookie ? { Cookie: cookie } : {}),
				...(clientIp ? { 'X-Forwarded-For': clientIp } : {}),
				Accept: '*/*'
			},
			redirect: 'manual'
		});
	} catch {
		error(502, 'Backend API is unavailable.');
	}

	if (!upstream.ok) {
		error(upstream.status >= 500 ? 502 : upstream.status, 'Attachment unavailable.');
	}

	const headers = new Headers();
	headers.set('Content-Type', upstream.headers.get('content-type') ?? 'application/octet-stream');
	// Always force a download so an uploaded HTML/SVG file can never render in our origin.
	headers.set('Content-Disposition', upstream.headers.get('content-disposition') ?? 'attachment');
	headers.set('X-Content-Type-Options', 'nosniff');
	headers.set('Cache-Control', 'private, no-store');
	const length = upstream.headers.get('content-length');
	if (length) headers.set('Content-Length', length);

	return new Response(upstream.body, { status: 200, headers });
};
