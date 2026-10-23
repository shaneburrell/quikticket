import type { Cookies } from '@sveltejs/kit';
import { redirect } from '@sveltejs/kit';
import { apiBase, apiGet, csrfFrom } from './api';
import type { Whoami } from '#lib/types';

const SESSION_COOKIE = 'qt_session';
const CSRF_COOKIE = 'qt_csrf';

export const cookieNames = { session: SESSION_COOKIE, csrf: CSRF_COOKIE };

/**
 * hasPerm checks a whoami permission list for one permission. Admin's role
 * grant is the "*" wildcard — a literal includes() misses it, which would
 * hide editor surfaces from exactly the user who can do everything.
 */
export function hasPerm(me: Pick<Whoami, 'permissions'> | null | undefined, perm: string): boolean {
	if (!me?.permissions) return false;
	const perms = me.permissions;
	if (perms.includes('*') || perms.includes(perm)) return true;
	const [mod] = perm.split(':');
	return perms.includes(`${mod}:*`);
}

/** whoami resolves the caller for SSR by forwarding the browser's cookies to the API. */
export async function whoami(cookie: string | null | undefined): Promise<Whoami | null> {
	if (!cookie) return null;
	const res = await apiGet<Whoami>(
		'/api/v1/whoami',
		{ cookie },
		// Never cache identity: a stale response would show the wrong user.
		{ cache: 'no-store' }
	);
	return res.ok && res.data.authenticated ? res.data : null;
}

/**
 * login signs in through the API and copies the API's Set-Cookie headers onto the
 * browser response. Server-side fetch does not apply cookies, so this step is required.
 */
export async function login(
	cookies: Cookies,
	input: { email: string; password: string; tenant?: string; code?: string }
): Promise<Whoami & { csrf_token?: string }> {
	let res: Response;
	try {
		res = await fetch(`${apiBase()}/api/v1/auth/login`, {
			method: 'POST',
			headers: { 'Content-Type': 'application/json', Accept: 'application/json' },
			body: JSON.stringify(input)
		});
	} catch (err) {
		const unreachable = new Error(
			`cannot reach the quikticket API: ${err instanceof Error ? err.message : String(err)}`
		) as Error & { code?: string };
		unreachable.code = 'network';
		throw unreachable;
	}

	const text = await res.text();
	let body: Record<string, unknown> = {};
	try {
		body = text ? JSON.parse(text) : {};
	} catch {
		/* leave empty */
	}

	if (!res.ok) {
		const detail = typeof body.detail === 'string' ? body.detail : 'Sign-in failed.';
		const code = typeof body.code === 'string' ? body.code : '';
		const requestId =
			(typeof body.request_id === 'string' && body.request_id) || res.headers.get('x-request-id') || '';
		throw authProblem(res.status, detail, code, requestId);
	}

	// The API sets HttpOnly session + readable CSRF cookies; mirror both.
	mirrorCookies(cookies, res);

	return body as unknown as Whoami & { csrf_token?: string };
}

// cookieSecure is true when the operator asked for it, or when they left it
// unset and the browser-facing API URL is https. Explicit "false" stays off
// for local HTTP. The default is unchanged; production without Secure only warns.
function cookieSecure(): boolean {
	const secure = cookieWouldBeSecure();
	if (!secure) warnInsecureSessionCookie();
	return secure;
}

function cookieWouldBeSecure(): boolean {
	const raw = process.env.QUIK_COOKIE_SECURE;
	if (raw === 'true') return true;
	if (raw === 'false') return false;
	return (process.env.PUBLIC_API_URL ?? '').startsWith('https://');
}

// The API treats QUIK_ENV=prod as production (config.Load). The chart also
// ships QUIK_ENV=production, and the web image sets NODE_ENV=production.
function productionRuntime(): boolean {
	if ((process.env.NODE_ENV ?? '').toLowerCase() === 'production') return true;
	const env = (process.env.QUIK_ENV ?? '').toLowerCase();
	return env === 'prod' || env === 'production';
}

let warnedInsecureCookie = false;

/**
 * warnInsecureSessionCookie logs once when this process would set the session
 * cookie without Secure in production and QUIK_COOKIE_SECURE is not exactly
 * "true". Local HTTP dev (development NODE_ENV, QUIK_ENV not prod) stays quiet
 * and still omits Secure.
 */
export function warnInsecureSessionCookie(): void {
	if (warnedInsecureCookie) return;
	if (!productionRuntime()) return;
	if (process.env.QUIK_COOKIE_SECURE === 'true') return;
	if (cookieWouldBeSecure()) return;
	warnedInsecureCookie = true;
	console.warn(
		'quikticket: session cookie will be set without the Secure attribute in production. Set QUIK_COOKIE_SECURE=true, or point PUBLIC_API_URL at an https origin.'
	);
}

/** mirrorCookies copies the API's session/CSRF Set-Cookie headers onto the browser. */
function mirrorCookies(cookies: Cookies, res: Response): void {
	const secure = cookieSecure();
	const apiCookies = typeof res.headers.getSetCookie === 'function' ? res.headers.getSetCookie() : [];
	for (const raw of apiCookies) {
		const [pair] = raw.split(';');
		const idx = pair.indexOf('=');
		if (idx < 0) continue;
		const name = pair.slice(0, idx).trim();
		const value = pair.slice(idx + 1).trim();
		if (name === SESSION_COOKIE) {
			cookies.set(SESSION_COOKIE, value, {
				path: '/',
				httpOnly: true,
				sameSite: 'lax',
				secure,
				maxAge: 60 * 60 * 24 * 14
			});
		} else if (name === CSRF_COOKIE) {
			cookies.set(CSRF_COOKIE, value, {
				path: '/',
				httpOnly: false,
				sameSite: 'lax',
				secure,
				maxAge: 60 * 60 * 12
			});
		}
	}
}

/** AcceptInviteError is the API problem from POST /auth/invite/accept. */
export class AcceptInviteError extends Error {
	readonly code: string;
	readonly requestId: string;
	constructor(code: string, detail: string, requestId = '') {
		super(detail);
		this.name = 'AcceptInviteError';
		this.code = code;
		this.requestId = requestId;
	}
}

/** authProblem is an Error actionFail can read: status, code, and request id. */
function authProblem(status: number, detail: string, code: string, requestId: string): Error {
	const err = new Error(detail) as Error & {
		status: number;
		code?: string;
		body: { message: string; code?: string; requestId?: string };
	};
	err.status = status >= 400 && status <= 599 ? status : 401;
	if (code) err.code = code;
	err.body = {
		message: detail,
		...(code ? { code } : {}),
		...(requestId ? { requestId } : {})
	};
	return err;
}

function hasSessionCookie(header: string): boolean {
	return header.split(';').some((part) => part.trim().startsWith(`${SESSION_COOKIE}=`));
}

/**
 * acceptInvite turns an invite token into a live session.
 * A new account sends the password they chose. An existing account sends the
 * browser Cookie header so the API can see that session and leave the current
 * password alone. Returns the accepted user's role.
 */
export async function acceptInvite(
	cookies: Cookies,
	input: { token: string; password: string },
	cookieHeader?: string | null,
	request?: Request
): Promise<string> {
	let res: Response;
	const headers: Record<string, string> = {
		'Content-Type': 'application/json',
		Accept: 'application/json'
	};
	if (cookieHeader) {
		headers.Cookie = cookieHeader;
		// A live session makes this an authenticated mutation. Forward the
		// double-submit token the same way other writes do.
		if (hasSessionCookie(cookieHeader)) {
			const csrf = csrfFrom(cookies, request);
			if (csrf) headers['X-CSRF-Token'] = csrf;
		}
	}
	try {
		res = await fetch(`${apiBase()}/api/v1/auth/invite/accept`, {
			method: 'POST',
			headers,
			body: JSON.stringify(input)
		});
	} catch (err) {
		throw new Error(`cannot reach the quikticket API: ${err instanceof Error ? err.message : String(err)}`);
	}
	if (!res.ok) {
		let detail = 'This invite is invalid or expired.';
		let code = '';
		let requestId = res.headers.get('x-request-id') ?? '';
		try {
			const body = (await res.json()) as { detail?: string; code?: string; request_id?: string };
			if (typeof body.detail === 'string' && body.detail) detail = body.detail;
			if (typeof body.code === 'string') code = body.code;
			if (typeof body.request_id === 'string' && body.request_id) requestId = body.request_id;
		} catch {
			/* keep default */
		}
		throw new AcceptInviteError(code, detail, requestId);
	}
	mirrorCookies(cookies, res);
	// Resolve who just arrived: the accept handler decides whether this
	// person lands on the empty workspace or straight into the wizard.
	const session = cookies.get(cookieNames.session);
	const me = await whoami(session ? `${cookieNames.session}=${session}` : null);
	return me?.role ?? '';
}

/** logout revokes the API session and clears both cookies. */
export async function logout(cookies: Cookies, cookie: string | undefined, csrf: string | undefined): Promise<void> {
	if (cookie) {
		try {
			await fetch(`${apiBase()}/api/v1/auth/logout`, {
				method: 'POST',
				headers: { Cookie: cookie, Accept: 'application/json', ...(csrf ? { 'X-CSRF-Token': csrf } : {}) },
				body: '{}'
			});
		} catch {
			/* clearing local cookies is enough to sign the browser out of the UI */
		}
	}
	const secure = cookieSecure();
	cookies.delete(SESSION_COOKIE, { path: '/', secure });
	cookies.delete(CSRF_COOKIE, { path: '/', secure });
}

export function requireUser(user: Whoami | null): Whoami {
	if (!user) redirect(303, '/login');
	return user;
}

/**
 * redirectAnonymous sends a signed-out list load to login and keeps the path
 * that was requested. whoami collapses a dead API and a missing session into
 * null, so a 5xx or a network failure (status 0) stays on the page for its
 * error state. Only HTTP 401 is the sign-in redirect. Pages that already
 * redirect on a missing user are not callers of this.
 */
export function redirectAnonymous(
	user: Whoami | null,
	url: URL,
	results: readonly ({ status: number } | null | undefined)[]
): void {
	if (user) return;
	const statuses = results.flatMap((result) => (result ? [result.status] : []));
	if (statuses.some((status) => status === 0 || status >= 500)) return;
	if (!statuses.includes(401)) return;
	const next = `${url.pathname}${url.search}`;
	redirect(303, `/login?next=${encodeURIComponent(next)}`);
}

/** has reports whether the signed-in user's permission list covers perm. */
export function has(user: Whoami | null, perm: string): boolean {
	if (!user) return false;
	const perms = user.permissions ?? [];
	if (perms.includes('*') || perms.includes(perm)) return true;
	const [mod] = perm.split(':');
	return perms.includes(`${mod}:*`);
}
