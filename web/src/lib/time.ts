// Relative-time formatters shared across lists. Both are render-time, not
// derived from the server clock — accurate enough for "how stale is this",
// never for anything that must match a DB computation.

/** Compact age for dense tables: `now`, `12m`, `3h`, `5d`. Em-dash on empty. */
export function ago(iso?: string | null): string {
	if (!iso) return '—';
	const mins = Math.max(0, Math.round((Date.now() - new Date(iso).getTime()) / 60000));
	if (mins < 1) return 'now';
	if (mins < 60) return `${mins}m`;
	const hrs = Math.round(mins / 60);
	if (hrs < 48) return `${hrs}h`;
	return `${Math.round(hrs / 24)}d`;
}

/** Human age for the requester portal: `today`, `yesterday`, `5d ago`. */
export function daysAgo(iso?: string | null): string {
	if (!iso) return '';
	const days = Math.round((Date.now() - new Date(iso).getTime()) / 86400000);
	if (days <= 0) return 'today';
	if (days === 1) return 'yesterday';
	return `${days}d ago`;
}

/**
 * Absolute timestamp in the viewer's locale. Em-dash on empty, matching
 * `ago`. `style: 'short'` is the compact `Oct 20, 04:14 PM` form used where
 * the year is noise (ticket timeline, SLA due times).
 */
export function fmtDateTime(iso?: string | null, style: 'full' | 'short' = 'full'): string {
	if (!iso) return '—';
	const d = new Date(iso);
	if (style === 'short') {
		return d.toLocaleString(undefined, {
			month: 'short',
			day: 'numeric',
			hour: '2-digit',
			minute: '2-digit'
		});
	}
	return d.toLocaleString();
}
