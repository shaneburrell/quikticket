import { apiGet, type ApiResult } from '#lib/server/api';
import type {
	CatalogOrder,
	KBArticle,
	MyApproval,
	ReportSummary,
	Readyz,
	Stats,
	TicketPage,
	TicketRow
} from '#lib/types';
import type { PageServerLoad } from './$types';

/** One major incident, as `GET /api/v1/incidents` returns it (the fields the workbench reads). */
interface MajorIncident {
	id: string;
	ticket_id: string;
	ticket_number: string;
	ticket_title: string;
	severity: string;
	commander_name?: string;
	declared_at: string;
	resolved_at?: string;
}

/** One on-call group's current holder, as `GET /api/v1/oncall/now` returns it. */
interface OncallNow {
	group_id: string;
	group_key: string;
	group_name: string;
	user_id?: string;
	user_name?: string;
	source: string;
	ends_at?: string;
}

/** A ticket list reduced to what a workbench card needs. `more` means the page was capped. */
interface TicketSlice {
	items: TicketRow[];
	count: number;
	more: boolean;
}

const emptySlice: TicketSlice = { items: [], count: 0, more: false };

function slice(res: ApiResult<TicketPage>): TicketSlice {
	if (!res.ok) return emptySlice;
	const items = res.data.items ?? [];
	return { items, count: res.data.count ?? items.length, more: res.data.has_more === true };
}

export const load: PageServerLoad = async ({ parent, request }) => {
	const { user } = await parent();
	const cookie = request.headers.get('cookie');

	// Health and stats stay on every render: the diagnostics section, smoke tests
	// and the logged-out demo hint all read them.
	const [readyz, stats] = await Promise.all([
		apiGet<Readyz>('/readyz'),
		apiGet<Stats>('/api/v1/stats')
	]);
	const base = {
		db: readyz.ok ? readyz.data : null,
		stats: stats.ok ? stats.data : null,
		statsError: stats.ok ? null : stats.error
	};

	const requester = {
		myTickets: emptySlice,
		myOrders: [] as CatalogOrder[],
		articles: [] as KBArticle[]
	};
	const staff = {
		summary: null as ReportSummary | null,
		myOpen: emptySlice,
		unassigned: emptySlice,
		approvals: [] as MyApproval[],
		incidents: [] as MajorIncident[],
		onCall: [] as OncallNow[]
	};

	if (!user) return { ...base, mode: 'anonymous' as const, ...requester, ...staff };

	if (user.role === 'requester') {
		const [tickets, orders, articles] = await Promise.all([
			apiGet<TicketPage>('/api/v1/tickets?requester=me&open=true&limit=5', { cookie }),
			apiGet<{ orders: CatalogOrder[] | null }>('/api/v1/catalog/orders?mine=true&limit=5', { cookie }),
			apiGet<{ articles: KBArticle[] | null }>('/api/v1/kb/articles?limit=4', { cookie })
		]);
		return {
			...base,
			mode: 'requester' as const,
			...staff,
			myTickets: slice(tickets),
			myOrders: orders.ok ? orders.data.orders ?? [] : [],
			articles: articles.ok ? articles.data.articles ?? [] : []
		};
	}

	const [summary, mine, unassigned, approvals, incidents, onCall] = await Promise.all([
		apiGet<ReportSummary>('/api/v1/reports/summary?days=7', { cookie }),
		apiGet<TicketPage>('/api/v1/tickets?assignee=me&open=true&limit=6', { cookie }),
		apiGet<TicketPage>('/api/v1/tickets?assignee=none&open=true&limit=6', { cookie }),
		// The caller's own pending approval steps (changes and catalog orders).
		apiGet<{ approvals: MyApproval[] | null }>('/api/v1/approvals/pending', { cookie }),
		apiGet<{ incidents: MajorIncident[] | null }>('/api/v1/incidents', { cookie }),
		apiGet<{ groups: OncallNow[] | null }>('/api/v1/oncall/now', { cookie })
	]);
	return {
		...base,
		mode: 'staff' as const,
		...requester,
		summary: summary.ok ? summary.data : null,
		myOpen: slice(mine),
		unassigned: slice(unassigned),
		approvals: approvals.ok ? approvals.data.approvals ?? [] : [],
		// The list includes resolved incidents; the workbench only wants live ones.
		incidents: incidents.ok ? (incidents.data.incidents ?? []).filter((i) => !i.resolved_at) : [],
		onCall: onCall.ok ? (onCall.data.groups ?? []).filter((g) => g.user_name) : []
	};
};
