// Single source of truth for primary navigation. The sidebar (+layout.svelte)
// and the command palette both render from here, so a route added once shows
// up in both places and role gating cannot drift between them.

/** Icon names accepted by components/Icon.svelte. */
export type NavIcon =
	| 'home'
	| 'ticket'
	| 'board'
	| 'clock'
	| 'git-pull'
	| 'bug'
	| 'flame'
	| 'phone'
	| 'lifebuoy'
	| 'shopping-bag'
	| 'package'
	| 'book'
	| 'chart'
	| 'server'
	| 'shield'
	| 'rocket';

export interface NavItem {
	href: string;
	label: string;
	icon: NavIcon;
	/** Roles that may see the item. An empty list hides it from everyone. */
	roles: string[];
	/** Two-key "g then <key>" jump, shown in the shortcut help. */
	shortcut?: string;
	/** Extra palette search terms. */
	keywords?: string[];
}

export interface NavGroup {
	label: string;
	items: NavItem[];
}

const ALL = ['admin', 'manager', 'agent', 'requester', 'readonly'];
const STAFF = ['admin', 'manager', 'agent', 'readonly'];

export const navGroups: NavGroup[] = [
	{
		label: 'Work',
		items: [
			{ href: '/', label: 'Overview', icon: 'home', roles: ALL, shortcut: 'h', keywords: ['home', 'dashboard'] },
			{ href: '/tickets', label: 'Tickets', icon: 'ticket', roles: STAFF, shortcut: 't', keywords: ['incidents', 'requests', 'issues'] },
			{ href: '/queues', label: 'Queues', icon: 'board', roles: STAFF, shortcut: 'q', keywords: ['triage', 'routing'] },
			{ href: '/sla', label: 'SLA', icon: 'clock', roles: STAFF, shortcut: 's', keywords: ['breach', 'response', 'resolution'] },
			{ href: '/changes', label: 'Changes', icon: 'git-pull', roles: STAFF, shortcut: 'c', keywords: ['cab', 'change requests'] },
			{ href: '/problems', label: 'Problems', icon: 'bug', roles: STAFF, shortcut: 'p', keywords: ['root cause', 'known error'] },
			{ href: '/incidents', label: 'Incidents', icon: 'flame', roles: STAFF, shortcut: 'i', keywords: ['major', 'outage'] },
			{ href: '/oncall', label: 'On-call', icon: 'phone', roles: STAFF, shortcut: 'o', keywords: ['rota', 'schedule', 'pager'] }
		]
	},
	{
		label: 'Service',
		items: [
			{ href: '/portal', label: 'Help', icon: 'lifebuoy', roles: ALL, keywords: ['portal', 'my requests', 'support'] },
			{ href: '/catalog', label: 'Catalog', icon: 'shopping-bag', roles: ALL, keywords: ['request something', 'service catalog'] },
			{ href: '/orders', label: 'Requests', icon: 'package', roles: ALL, keywords: ['orders', 'fulfilment'] },
			{ href: '/kb', label: 'Knowledge', icon: 'book', roles: ALL, shortcut: 'k', keywords: ['kb', 'articles', 'answers'] }
		]
	},
	{
		label: 'Platform',
		items: [
			{ href: '/reports', label: 'Reports', icon: 'chart', roles: STAFF, shortcut: 'r', keywords: ['analytics', 'dashboard'] },
			{ href: '/cmdb', label: 'CMDB', icon: 'server', roles: STAFF, shortcut: 'd', keywords: ['configuration items', 'assets'] },
			{ href: '/admin', label: 'Admin', icon: 'shield', roles: ['admin'], shortcut: 'a', keywords: ['settings', 'users', 'roles'] },
			{ href: '/onboarding', label: 'Onboarding', icon: 'rocket', roles: ['admin', 'manager'], keywords: ['setup', 'import'] }
		]
	}
];

/** Flat list of every nav item, in sidebar order. */
export const navItems: NavItem[] = navGroups.flatMap((g) => g.items);

/** Whether a role may see the item. */
export function isNavVisible(item: NavItem, role: string): boolean {
	return item.roles.includes(role);
}

const AUTH_ROUTES = ['/login', '/accept-invite', '/reset-password'];

/** Signed-out landing routes that render in the standalone auth shell. */
export function isAuthRoute(pathname: string): boolean {
	return AUTH_ROUTES.some((p) => pathname === p || pathname.startsWith(`${p}/`));
}

/** Prefix match so /tickets/INC-42 lights "Tickets"; "/" matches only "/". */
export function isNavActive(href: string, pathname: string): boolean {
	return href === '/' ? pathname === '/' : pathname === href || pathname.startsWith(`${href}/`);
}
