import { apiGet } from '#lib/server/api';
import { whoami } from '#lib/server/auth';
import type { NotifInbox, VersionInfo } from '#lib/types';
import type { LayoutServerLoad } from './$types';

export const load: LayoutServerLoad = async ({ request, cookies }) => {
	const cookie = request.headers.get('cookie');
	const user = await whoami(cookie);
	const [res, inbox] = await Promise.all([
		// Build info is for the signed-in menu. Anonymous HTML does not need it,
		// and Kit would serialize it into the page either way.
		user ? apiGet<VersionInfo>('/version') : Promise.resolve(null),
		// the bell's first paint: five rows and the badge, nothing more
		user ? apiGet<NotifInbox>('/api/v1/notifications?limit=5', { cookie }) : Promise.resolve(null)
	]);
	const apiPublic = (process.env.PUBLIC_API_URL ?? 'http://localhost:8090').replace(/\/$/, '');
	const avatarsOn = process.env.QUIK_AVATARS === 'true';
	// Browsers fetch avatars straight from the API origin. A stored path
	// (/avatars/x.png) is resolved against it; the shell falls back to initials
	// if the image 404s, so a missing file never breaks the navbar.
	const storedAvatar = (user as { avatar_url?: string } | null)?.avatar_url?.trim();
	const avatarPath = storedAvatar
		? /^https?:\/\//.test(storedAvatar)
			? storedAvatar
			: storedAvatar.startsWith('/api/v1/')
				? storedAvatar
				: `/api/v1${storedAvatar.startsWith('/') ? '' : '/'}${storedAvatar}`
		: null;
	const avatarUrl =
		!user || !avatarsOn || !avatarPath
			? null
			: /^https?:\/\//.test(avatarPath)
				? avatarPath
				: `${apiPublic}${avatarPath}`;
	return {
		version: user ? (res?.ok ? res.data : { version: 'unreachable', commit: '—', date: '—', go: '—' }) : null,
		// null when signed out: the version probe is skipped, so "unknown", not "down".
		apiOnline: user ? (res?.ok ?? false) : null,
		avatarUrl,
		user,
		inbox: inbox?.ok ? inbox.data : { items: [], unread: 0 },
		// Where a browser (not SSR) reaches the API — the SSE stream especially.
		// Runtime env (adapter-node), so compose can point it at the published
		// port without a rebuild.
		apiPublic,
		// The CSRF token lives in a readable cookie; the session cookie is HttpOnly and
		// never reaches page code.
		csrf: cookies.get('qt_csrf') ?? null,
		// Operator gates. Pages hide the control when the matching flag is off.
		flags: {
			passwordReset: process.env.QUIK_PASSWORD_RESET === 'true',
			oidc: process.env.QUIK_OIDC_ENABLED === 'true',
			mfa: process.env.QUIK_MFA_ENABLED === 'true',
			avatars: process.env.QUIK_AVATARS === 'true',
			notifyPush: process.env.QUIK_NOTIFY_PUSH === 'true',
			notifySms: process.env.QUIK_NOTIFY_SMS === 'true'
		}
	};
};
