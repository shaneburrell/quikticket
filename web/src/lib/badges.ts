// Shared badge-tone maps. Single source of truth so a status never renders
// green on one page and blue on another. Values are complete literal class
// strings — Tailwind scans the source text, so partial composition would
// silently drop the utility.

export const TICKET_STATUS_TONE: Record<string, string> = {
	open: 'badge-info',
	pending: 'badge-warning',
	resolved: 'badge-success',
	closed: 'badge-neutral',
	canceled: 'badge-error'
};

export const PRIORITY_TONE: Record<string, string> = {
	critical: 'badge-error',
	high: 'badge-warning',
	medium: 'badge-info',
	low: 'badge-neutral'
};

/** Tone for a ticket's status *category* (open/pending/resolved/...). */
export function ticketStatusTone(category?: string | null): string {
	return TICKET_STATUS_TONE[category ?? 'open'] ?? 'badge-neutral';
}

/** Tone for a ticket priority; unknown values land neutral, never invisible. */
export function priorityTone(priority?: string | null): string {
	return PRIORITY_TONE[priority ?? ''] ?? 'badge-neutral';
}

/** Complete badge class for a priority cell. Size is included so callers
 * do not compose class fragments (Tailwind would miss those). */
export function priorityBadgeClass(priority?: string | null): string {
	return `badge badge-sm ${priorityTone(priority)}`;
}

export const INCIDENT_SEVERITY_TONE: Record<string, string> = {
	critical: 'badge-error',
	high: 'badge-warning'
};

export const CI_CRITICALITY_TONE: Record<string, string> = {
	critical: 'badge-error',
	high: 'badge-warning',
	medium: 'badge-info'
};

export const KB_STATE_TONE: Record<string, string> = {
	published: 'badge-success badge-soft',
	in_review: 'badge-warning badge-soft',
	approved: 'badge-warning badge-soft',
	archived: 'badge-ghost'
};

/** Tone for an incident severity. Below high renders ghost (not info like CI criticality). */
export function incidentSeverityTone(severity?: string | null): string {
	return INCIDENT_SEVERITY_TONE[severity ?? ''] ?? 'badge-ghost';
}

/** Tone for a CMDB criticality; unknown values land ghost. */
export function ciCriticalityTone(criticality?: string | null): string {
	return CI_CRITICALITY_TONE[criticality ?? ''] ?? 'badge-ghost';
}

/** Tone for a KB article state; unknown values (draft, …) land neutral+soft. */
export function kbStateTone(state?: string | null): string {
	return KB_STATE_TONE[state ?? ''] ?? 'badge-neutral badge-soft';
}
