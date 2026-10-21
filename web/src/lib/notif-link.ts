/**
 * Notification rows store an absolute URL (the worker prefixes Notify.BaseURL).
 * The bell and inbox only navigate same-app paths, so an absolute link has to
 * become a path or the click stays on the current page.
 */
export function notificationPath(link: unknown): string | null {
	if (typeof link !== 'string') return null;
	const trimmed = link.trim();
	if (!trimmed || trimmed.includes('\\') || /[\u0000-\u001f]/.test(trimmed)) return null;
	if (trimmed.startsWith('/') && !trimmed.startsWith('//')) return trimmed;
	try {
		const url = new URL(trimmed);
		if (url.protocol !== 'http:' && url.protocol !== 'https:') return null;
		const path = `${url.pathname}${url.search}${url.hash}`;
		return path.startsWith('/') ? path : null;
	} catch {
		return null;
	}
}
