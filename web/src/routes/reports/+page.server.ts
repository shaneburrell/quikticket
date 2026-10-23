import { apiGet } from '#lib/server/api';
import { redirectAnonymous } from '#lib/server/auth';
import type { ReportScorecards, ReportSummary } from '#lib/types';
import type { PageServerLoad } from './$types';

export const load: PageServerLoad = async ({ request, url, parent }) => {
	const cookie = request.headers.get('cookie');
	const raw = url.searchParams.get('days') ?? '';
	const parsed = /^\d{1,3}$/.test(raw) ? Number(raw) : NaN;
	const days = Number.isInteger(parsed) && parsed >= 1 && parsed <= 365 ? String(parsed) : '30';
	const [res, cards, layout] = await Promise.all([
		apiGet<ReportSummary>(`/api/v1/reports/summary?days=${days}`, { cookie }),
		apiGet<ReportScorecards>(`/api/v1/reports/scorecards?days=${days}`, { cookie }),
		parent()
	]);
	redirectAnonymous(layout.user, url, [res, cards]);
	return {
		days: Number(days),
		summary: res.ok ? res.data : null,
		scorecards: cards.ok ? cards.data : null
	};
};
