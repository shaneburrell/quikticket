/**
 * Server-side API client. Browser traffic reaches the Go API through the `/api` proxy
 * configured in vite (dev) or the ingress (prod); SSR calls QUIK_API_URL directly and
 * forwards the caller's cookies so the API can resolve the session.
 */
import { error, fail, isHttpError } from '@sveltejs/kit';

export function apiBase(): string {
	return process.env.QUIK_API_URL ?? 'http://localhost:8090';
}

export type ApiResult<T> =
	| { ok: true; status: number; data: T; etag?: string; requestId?: string }
	| { ok: false; status: number; error: string; code: string; detail: string; requestId?: string };

export type Forward = {
	cookie?: string | null;
	csrf?: string | null;
	ifMatch?: string | null;
	/** Caller-supplied Idempotency-Key for POSTs; a random UUID is used when absent. */
	idempotencyKey?: string | null;
	/** Client address (event.getClientAddress()) forwarded as X-Forwarded-For for audit/rate limits. */
	forwardedFor?: string | null;
	headers?: Record<string, string>;
};

interface ApiProblem {
	status?: number;
	code?: string;
	detail?: string;
	requestId?: string;
}

function headers(forward: Forward, extra?: HeadersInit): Headers {
	const h = new Headers({ Accept: 'application/json', ...forward.headers });
	if (extra) {
		new Headers(extra).forEach((value, key) => h.set(key, value));
	}
	if (forward.cookie) h.set('Cookie', forward.cookie);
	if (forward.forwardedFor && !h.has('X-Forwarded-For')) h.set('X-Forwarded-For', forward.forwardedFor);
	return h;
}

function responseMeta(res: Response): { etag?: string; requestId?: string } {
	const etag = res.headers.get('etag');
	const requestId = res.headers.get('x-request-id');
	return {
		...(etag ? { etag } : {}),
		...(requestId ? { requestId } : {})
	};
}

function parseProblem(res: Response, text: string): ApiProblem | null {
	if (!text) return null;
	let value: unknown;
	try {
		value = JSON.parse(text);
	} catch {
		return null;
	}
	if (!value || typeof value !== 'object' || Array.isArray(value)) return null;

	const body = value as Record<string, unknown>;
	const contentType = res.headers.get('content-type')?.toLowerCase() ?? '';
	const hasProblemShape =
		typeof body.status === 'number' ||
		typeof body.code === 'string' ||
		typeof body.detail === 'string' ||
		typeof body.request_id === 'string';
	if (!contentType.includes('application/problem+json') && !hasProblemShape) return null;

	return {
		...(typeof body.status === 'number' && body.status >= 100 && body.status <= 599
			? { status: body.status }
			: {}),
		...(typeof body.code === 'string' && body.code ? { code: body.code } : {}),
		...(typeof body.detail === 'string' && body.detail ? { detail: body.detail } : {}),
		...(typeof body.request_id === 'string' && body.request_id ? { requestId: body.request_id } : {})
	};
}

function fallbackDetail(res: Response, text: string): string {
	return text.trim().slice(0, 500) || res.statusText || 'Request failed.';
}

/** GET a JSON resource, never throwing so a degraded backend still renders a page. */
export async function apiGet<T>(
	path: string,
	forward: Forward = {},
	init?: RequestInit
): Promise<ApiResult<T>> {
	const url = path.startsWith('http') ? path : `${apiBase()}${path}`;
	try {
		const res = await fetch(url, { ...init, headers: headers(forward, init?.headers) });
		const text = await res.text();
		if (!res.ok) {
			const problem = parseProblem(res, text);
			const detail = problem?.detail ?? fallbackDetail(res, text);
			const requestId = problem?.requestId ?? responseMeta(res).requestId;
			return {
				ok: false,
				status: problem?.status ?? res.status,
				error: detail,
				code: problem?.code ?? String(problem?.status ?? res.status),
				detail,
				...(requestId ? { requestId } : {})
			};
		}
		try {
			return { ok: true, status: res.status, data: JSON.parse(text) as T, ...responseMeta(res) };
		} catch {
			const detail = 'invalid JSON from API';
			return {
				ok: false,
				status: res.status,
				error: detail,
				code: 'bad_gateway',
				detail,
				...responseMeta(res)
			};
		}
	} catch (err) {
		const detail = err instanceof Error ? err.message : String(err);
		return { ok: false, status: 0, error: detail, code: 'network', detail };
	}
}

/**
 * POST/PATCH/DELETE with JSON body. Throws svelte `error()` on non-2xx so form actions
 * can surface a clean message, and always forwards Cookie + X-CSRF-Token.
 */
export async function apiSend<T>(
	method: 'POST' | 'PATCH' | 'PUT' | 'DELETE',
	path: string,
	body: unknown,
	forward: Forward = {}
): Promise<T> {
	const url = path.startsWith('http') ? path : `${apiBase()}${path}`;
	const h = headers(forward, { 'Content-Type': 'application/json' });
	if (forward.csrf) h.set('X-CSRF-Token', forward.csrf);
	if (forward.ifMatch) h.set('If-Match', forward.ifMatch);
	if (method === 'POST') h.set('Idempotency-Key', forward.idempotencyKey || crypto.randomUUID());

	let res: Response;
	try {
		res = await fetch(url, { method, headers: h, body: body === undefined ? undefined : JSON.stringify(body) });
	} catch {
		throw error(502, { message: 'Backend API is unavailable.', code: 'network' });
	}
	const text = await res.text();
	if (!res.ok) {
		const problem = parseProblem(res, text);
		const code = problem?.code ?? String(problem?.status ?? res.status);
		const requestId = problem?.requestId ?? responseMeta(res).requestId;
		throw error(res.status >= 500 ? 502 : res.status, {
			message: describe(code, text),
			code,
			requestId
		});
	}
	if (!text) return {} as T;
	try {
		return JSON.parse(text) as T;
	} catch {
		throw error(502, {
			message: 'The backend API returned an invalid response.',
			code: 'bad_gateway',
			requestId: responseMeta(res).requestId
		});
	}
}

/**
 * apiSendRaw posts a verbatim text body (CSV imports) instead of JSON, so
 * what the browser read from a file is byte-identical to what curl or MCP
 * would send the API.
 */
export async function apiSendRaw<T>(
	method: 'POST',
	path: string,
	body: string,
	forward: Forward = {}
): Promise<T> {
	const url = path.startsWith('http') ? path : `${apiBase()}${path}`;
	const h = headers(forward, { 'Content-Type': 'text/csv' });
	if (forward.csrf) h.set('X-CSRF-Token', forward.csrf);
	if (forward.ifMatch) h.set('If-Match', forward.ifMatch);
	h.set('Idempotency-Key', forward.idempotencyKey || crypto.randomUUID());

	let res: Response;
	try {
		res = await fetch(url, { method, headers: h, body });
	} catch {
		throw error(502, { message: 'Backend API is unavailable.', code: 'network' });
	}
	const text = await res.text();
	if (!res.ok) {
		const problem = parseProblem(res, text);
		const code = problem?.code ?? String(problem?.status ?? res.status);
		const requestId = problem?.requestId ?? responseMeta(res).requestId;
		throw error(res.status >= 500 ? 502 : res.status, {
			message: describe(code, text),
			code,
			requestId
		});
	}
	try {
		return JSON.parse(text) as T;
	} catch {
		throw error(502, {
			message: 'The backend API returned an invalid response.',
			code: 'bad_gateway',
			requestId: responseMeta(res).requestId
		});
	}
}

function describe(code: string, text: string): string {
	const messages: Record<string, string> = {
		invalid_credentials: 'That email and password combination is not recognised.',
		locked: 'Too many failed attempts. Try again in a few minutes.',
		csrf_missing: 'Your session needs a fresh page load. Reload and try again.',
		csrf_mismatch: 'Your session changed. Reload and try again.',
		permission_denied: 'Your role is not allowed to do that.',
		unauthenticated: 'Please sign in again.',
		invalid_session: 'Your session expired. Please sign in again.'
	};
	if (messages[code]) return messages[code];
	try {
		const j = JSON.parse(text);
		if (typeof j?.detail === 'string') return j.detail;
	} catch {
		/* ignore */
	}
	return 'Request failed.';
}

/** Read the double-submit CSRF token from Kit cookies, with a Request fallback. */
export function csrfFrom(
	cookies: { get(name: string): string | undefined },
	request?: Request
): string | null {
	const token = cookies.get('qt_csrf');
	if (token) return token;
	if (!request) return null;

	for (const part of (request.headers.get('cookie') ?? '').split(';')) {
		const index = part.indexOf('=');
		if (index < 0 || part.slice(0, index).trim() !== 'qt_csrf') continue;
		const value = part.slice(index + 1).trim();
		try {
			return decodeURIComponent(value) || null;
		} catch {
			return value || null;
		}
	}
	return null;
}

/** Return the useful message carried by a SvelteKit HttpError or ordinary Error. */
export function errMessage(err: unknown): string {
	if (isHttpError(err)) {
		const body = err.body;
		if (body && typeof body === 'object' && 'message' in body && typeof body.message === 'string') {
			return body.message;
		}
	}
	if (err && typeof err === 'object' && 'body' in err && err.body && typeof err.body === 'object') {
		const body = err.body as Record<string, unknown>;
		if (typeof body.message === 'string') return body.message;
	}
	if (err && typeof err === 'object' && 'message' in err && typeof err.message === 'string') {
		return err.message;
	}
	if (typeof err === 'string' && err) return err;
	return 'Request failed.';
}

/** Convert an API exception into a non-200 SvelteKit form action response. */
export function actionFail(err: unknown, values: Record<string, unknown> = {}) {
	const status =
		err && typeof err === 'object' && 'status' in err && typeof err.status === 'number' && err.status >= 400 && err.status <= 599
			? err.status
			: 500;
	const body =
		err && typeof err === 'object' && 'body' in err && err.body && typeof err.body === 'object'
			? (err.body as Record<string, unknown>)
			: {};
	const code = typeof body.code === 'string' ? body.code : undefined;
	const requestId = typeof body.requestId === 'string' ? body.requestId : undefined;
	return fail(status, { error: errMessage(err), code, requestId, ...values });
}
