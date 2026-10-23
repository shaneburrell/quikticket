// Day 11: security headers for the HTML origin. The CSP itself is Kit's job
// (vite.config.ts → kit.csp): it manages the per-request nonce for the inline
// script Kit renders and keeps dev usable for Vite's HMR. The remaining
// headers live here because Kit does not offer them.
import type { Handle } from '@sveltejs/kit/hooks';
import { warnInsecureSessionCookie } from '#lib/server/auth';

export const handle: Handle = async ({ event, resolve }) => {
	// Once per process: a production image serving HTTP without Secure.
	warnInsecureSessionCookie();
	const res = await resolve(event);
	// Every page rendered here is behind (or paired with) a session, so it is
	// personalized: heuristic caching could pin one user's HTML in a shared
	// cache. Static assets never reach this hook (adapter-node serves them
	// with their own immutable headers), so no-store costs nothing they need.
	res.headers.set('Cache-Control', 'no-store');
	res.headers.set('X-Content-Type-Options', 'nosniff');
	res.headers.set('X-Frame-Options', 'DENY');
	res.headers.set('Referrer-Policy', 'strict-origin-when-cross-origin');
	res.headers.set('Permissions-Policy', 'geolocation=(), microphone=(), camera=()');
	return res;
};
