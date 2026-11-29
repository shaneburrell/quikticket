<script lang="ts">
	import type { PageData } from './$types';
	import PageHeader from '#lib/components/PageHeader.svelte';
	import { priorityBadgeClass, ticketStatusTone } from '#lib/badges';
	import { ago } from '#lib/time';

	interface Props {
		data: PageData;
	}

	let { data }: Props = $props();

	const modules = [
		{ href: '/tickets', name: 'Tickets', desc: 'workflow engine, guard DSL, bulk ops' },
		{ href: '/queues', name: 'Queues & routing', desc: 'assignment strategies' },
		{ href: '/sla', name: 'SLA', desc: 'business calendars, timers, breach alerts' },
		{ href: '/cmdb', name: 'CMDB & assets', desc: 'relationship graph, blast radius' },
		{ href: '/changes', name: 'Change & approvals', desc: 'ITIL states, conflict windows' },
		{ href: '/problems', name: 'Problems & incidents', desc: 'RCA, major-incident comms' },
		{ href: '/catalog', name: 'Service catalog', desc: 'forms, entitlements, fulfillment' },
		{ href: '/kb', name: 'Knowledge base', desc: 'versions, review, FTS + semantic' },
		{ href: '/oncall', name: 'On-call', desc: 'rotas, shifts, coverage' },
		{ href: '/reports', name: 'Reports & scorecards', desc: 'SLA report, agent scorecards' },
		{ href: '/admin', name: 'Admin', desc: 'roles, workflow editor, flags, audit' },
		{ href: '/onboarding', name: 'Onboarding', desc: 'live checklist, CSV import' }
	];

	// Complete literal classes: Tailwind scans source text, so no composing fragments.
	const priorities = [
		{ key: 'critical', label: 'Critical', bar: 'bg-error' },
		{ key: 'high', label: 'High', bar: 'bg-warning' },
		{ key: 'medium', label: 'Medium', bar: 'bg-info' },
		{ key: 'low', label: 'Low', bar: 'bg-neutral' }
	];

	const api = $derived(data.db !== null);
	const user = $derived(data.user ?? null);
	const isStaff = $derived(data.mode === 'staff');
	const isRequester = $derived(data.mode === 'requester');
	const isAdmin = $derived(user?.role === 'admin');
	// Diagnostics are for admins and the logged-out demo, not daily agent/requester work.
	const showDiagnostics = $derived(!user || isAdmin);

	const sla = $derived(data.summary?.sla ?? null);
	const backlog = $derived(data.summary?.backlog_by_priority ?? {});
	const backlogMax = $derived(Math.max(1, ...priorities.map((p) => backlog[p.key] ?? 0)));
	const backlogTotal = $derived(data.summary?.tickets.backlog ?? 0);

	const count = (s: { count: number; more: boolean }) => `${s.count}${s.more ? '+' : ''}`;

	// "CHG-12 …" approvals live under /changes, everything else is a catalog order.
	const approvalsHref = $derived(
		data.approvals.length > 0 && !data.approvals.some((a) => /^CHG-/.test(a.subject)) ? '/orders' : '/changes'
	);
	function approvalHref(subject: string): string {
		const m = /^(ORD|CHG)-\d+/.exec(subject);
		if (!m) return approvalsHref;
		return `/${m[1] === 'ORD' ? 'orders' : 'changes'}/${m[0]}`;
	}

	const onCallNames = $derived(
		data.onCall.map((g) => `${g.user_name}${g.group_name ? ` (${g.group_name})` : ''}`)
	);
	const onCallHeadline = $derived(
		data.onCall.length === 0
			? '—'
			: data.onCall.length === 1
				? (data.onCall[0].user_name ?? '—')
				: `${data.onCall[0].user_name} +${data.onCall.length - 1}`
	);
</script>

<svelte:head>
	<title>quikticket — {isStaff ? 'Workbench' : isRequester ? 'Home' : 'Overview'}</title>
</svelte:head>

<PageHeader
	title={isStaff
		? `Welcome back, ${user?.name ?? user?.email ?? 'there'}`
		: isRequester
			? `Hi ${user?.name ?? user?.email ?? 'there'} — how can we help?`
			: 'Platform overview'}
	description={isStaff
		? 'Your queue, triage, approvals and incidents at a glance.'
		: isRequester
			? 'Search for an answer, raise a request, or check on one you already have.'
			: 'AI-first ITSM. Same permissions for humans, REST and MCP.'}
>
	{#snippet actions()}
		{#if user}
			<span class={`badge ${api ? 'badge-success' : 'badge-error'} badge-lg`}>
				{api ? 'API reachable' : 'API unreachable'}
			</span>
			<span class="badge badge-primary badge-lg badge-outline">
				{user.role} · {user.tenant}
			</span>
		{:else}
			<a class="btn btn-primary btn-sm" href="/login">Sign in to continue</a>
		{/if}
	{/snippet}
</PageHeader>

{#if isStaff}
	<!-- KPI strip: every card is a door into the filtered list behind the number -->
	<div class="grid gap-3 sm:grid-cols-2 lg:grid-cols-3 xl:grid-cols-6" data-testid="kpi-strip">
		<a href="/tickets?mine=1" class="card bg-base-100 shadow-sm transition hover:bg-base-200">
			<div class="card-body gap-1 p-4">
				<h2 class="text-xs font-medium uppercase tracking-wide opacity-70">My Open Work</h2>
				<p class="text-3xl font-semibold">{count(data.myOpen)}</p>
				<p class="text-xs opacity-60">assigned to you</p>
			</div>
		</a>
		<a href="/tickets?assignee=none&open=true" class="card bg-base-100 shadow-sm transition hover:bg-base-200">
			<div class="card-body gap-1 p-4">
				<h2 class="text-xs font-medium uppercase tracking-wide opacity-70">Unassigned Triage</h2>
				<p class={`text-3xl font-semibold ${data.unassigned.count > 0 ? 'text-warning' : ''}`}>
					{count(data.unassigned)}
				</p>
				<p class="text-xs opacity-60">open, nobody owns</p>
			</div>
		</a>
		<a href="/sla" class="card bg-base-100 shadow-sm transition hover:bg-base-200">
			<div class="card-body gap-1 p-4">
				<h2 class="text-xs font-medium uppercase tracking-wide opacity-70">SLA Attainment (7d)</h2>
				<p
					class={`text-3xl font-semibold ${sla && sla.breached > 0 && sla.attainment_pct < 90 ? 'text-error' : ''}`}
				>
					{sla ? `${Math.round(sla.attainment_pct)}%` : '—'}
				</p>
				<p class="text-xs opacity-60">{sla ? `${sla.breached} breached` : 'report unavailable'}</p>
			</div>
		</a>
		<a href={approvalsHref} class="card bg-base-100 shadow-sm transition hover:bg-base-200">
			<div class="card-body gap-1 p-4">
				<h2 class="text-xs font-medium uppercase tracking-wide opacity-70">Pending Approvals</h2>
				<p class="text-3xl font-semibold">{data.approvals.length}</p>
				<p class="text-xs opacity-60">waiting on you</p>
			</div>
		</a>
		<a href="/incidents" class="card bg-base-100 shadow-sm transition hover:bg-base-200">
			<div class="card-body gap-1 p-4">
				<h2 class="text-xs font-medium uppercase tracking-wide opacity-70">Major Incidents</h2>
				<p class={`text-3xl font-semibold ${data.incidents.length > 0 ? 'text-error' : ''}`}>
					{data.incidents.length}
				</p>
				<p class="text-xs opacity-60">{data.incidents.length > 0 ? 'active now' : 'all clear'}</p>
			</div>
		</a>
		<a href="/oncall" class="card bg-base-100 shadow-sm transition hover:bg-base-200">
			<div class="card-body gap-1 p-4">
				<h2 class="text-xs font-medium uppercase tracking-wide opacity-70">On-Call Now</h2>
				<p class="truncate text-xl font-semibold leading-9" title={onCallNames.join(', ')}>
					{onCallHeadline}
				</p>
				<p class="truncate text-xs opacity-60">
					{data.onCall.length > 0 ? onCallNames[0] : 'nobody on rota'}
				</p>
			</div>
		</a>
	</div>

	<div class="mt-6 grid gap-4 lg:grid-cols-3">
		<div class="space-y-4 lg:col-span-2">
			<div class="card bg-base-100 shadow-sm">
				<div class="card-body">
					<div class="flex items-baseline justify-between">
						<h2 class="card-title">My Open Queue</h2>
						<a class="link link-primary text-sm" href="/tickets?mine=1">View all mine →</a>
					</div>
					<div class="overflow-x-auto">
						<table class="table table-sm">
							<thead>
								<tr>
									<th>Number</th>
									<th>Title</th>
									<th>Priority</th>
									<th>Status</th>
									<th class="text-right">Updated</th>
								</tr>
							</thead>
							<tbody>
								{#each data.myOpen.items as t (t.id)}
									<tr class="hover">
										<td class="font-mono"><a class="link link-primary" href="/tickets/{t.number}">{t.number}</a></td>
										<td class="max-w-xs truncate">{t.title}</td>
										<td><span class={priorityBadgeClass(t.priority)}>{t.priority}</span></td>
										<td><span class={`badge badge-sm ${ticketStatusTone(t.status_category)}`}>{t.status.replaceAll('_', ' ')}</span></td>
										<td class="text-right opacity-70">{ago(t.updated_at ?? t.created_at)}</td>
									</tr>
								{:else}
									<tr><td colspan="5" class="opacity-60">Nothing assigned to you. Pick something from triage.</td></tr>
								{/each}
							</tbody>
						</table>
					</div>
				</div>
			</div>

			<div class="card bg-base-100 shadow-sm">
				<div class="card-body">
					<div class="flex items-baseline justify-between">
						<h2 class="card-title">Unassigned Triage</h2>
						<a class="link link-primary text-sm" href="/tickets?assignee=none&open=true">View all tickets →</a>
					</div>
					<div class="overflow-x-auto">
						<table class="table table-sm">
							<thead>
								<tr>
									<th>Number</th>
									<th>Title</th>
									<th>Priority</th>
									<th>Status</th>
									<th class="text-right">Updated</th>
								</tr>
							</thead>
							<tbody>
								{#each data.unassigned.items as t (t.id)}
									<tr class="hover">
										<td class="font-mono"><a class="link link-primary" href="/tickets/{t.number}">{t.number}</a></td>
										<td class="max-w-xs truncate">{t.title}</td>
										<td><span class={priorityBadgeClass(t.priority)}>{t.priority}</span></td>
										<td><span class={`badge badge-sm ${ticketStatusTone(t.status_category)}`}>{t.status.replaceAll('_', ' ')}</span></td>
										<td class="text-right opacity-70">{ago(t.updated_at ?? t.created_at)}</td>
									</tr>
								{:else}
									<tr><td colspan="5" class="opacity-60">Triage is empty. Nice.</td></tr>
								{/each}
							</tbody>
						</table>
					</div>
				</div>
			</div>
		</div>

		<div class="space-y-4">
			{#if data.approvals.length > 0}
				<div class="card bg-base-100 shadow-sm">
					<div class="card-body">
						<div class="flex items-baseline justify-between">
							<h2 class="card-title">Pending Approvals</h2>
							<a class="link link-primary text-sm" href={approvalsHref}>Open →</a>
						</div>
						<ul class="divide-y divide-base-300 text-sm">
							{#each data.approvals.slice(0, 5) as a (a.step_id)}
								<li class="flex items-start justify-between gap-2 py-2">
									<a class="link link-hover min-w-0 flex-1 truncate" href={approvalHref(a.subject)}>{a.subject}</a>
									<span class="flex shrink-0 items-center gap-1">
										{#if a.escalated}<span class="badge badge-error badge-xs">escalated</span>{/if}
										<span class="badge badge-ghost badge-xs">{a.label}</span>
									</span>
								</li>
							{/each}
						</ul>
						{#if data.approvals.length > 5}
							<p class="text-xs opacity-60">+{data.approvals.length - 5} more</p>
						{/if}
					</div>
				</div>
			{/if}

			<div class="card bg-base-100 shadow-sm">
				<div class="card-body">
					<h2 class="card-title">7-Day Backlog by Priority</h2>
					{#if data.summary}
						<p class="-mt-1 text-xs opacity-60">{backlogTotal} open in total</p>
						<ul class="space-y-2 text-sm">
							{#each priorities as p (p.key)}
								<li>
									<div class="flex justify-between">
										<span>{p.label}</span>
										<span class="font-mono">{backlog[p.key] ?? 0}</span>
									</div>
									<div class="h-2 w-full overflow-hidden rounded-full bg-base-200">
										<div
											class={`h-full rounded-full ${p.bar}`}
											style:width="{((backlog[p.key] ?? 0) / backlogMax) * 100}%"
										></div>
									</div>
								</li>
							{/each}
						</ul>
						<p class="text-xs opacity-60">
							{data.summary.tickets.created} created · {data.summary.tickets.resolved} resolved in 7d
						</p>
					{:else}
						<p class="text-sm opacity-60">Reports are not available to your role.</p>
					{/if}
				</div>
			</div>

			<div class="card bg-base-100 shadow-sm">
				<div class="card-body">
					<h2 class="card-title">Quick links</h2>
					<div class="grid grid-cols-2 gap-2">
						<a class="btn btn-primary btn-sm" href="/tickets?new=1">New Ticket</a>
						<a class="btn btn-outline btn-sm" href="/changes">Open Change</a>
						<a class="btn btn-outline btn-sm" href="/kb">Write KB Article</a>
						<a class="btn btn-outline btn-sm" href="/catalog">Service Catalog</a>
					</div>
				</div>
			</div>
		</div>
	</div>
{:else if isRequester}
	<div class="card mb-6 bg-base-100 p-6 shadow-sm">
		<form method="GET" action="/portal" class="mx-auto flex w-full max-w-xl gap-2" role="search">
			<input
				name="q"
				placeholder="describe your problem…"
				aria-label="Search the knowledge base"
				class="input input-bordered w-full"
			/>
			<button class="btn btn-primary">Search</button>
		</form>
		<div class="mt-4 flex flex-wrap justify-center gap-2">
			<a class="btn btn-primary btn-sm" href="/portal">Get Help</a>
			<a class="btn btn-outline btn-sm" href="/catalog">Browse Catalog</a>
			<a class="btn btn-outline btn-sm" href="/orders">My Orders</a>
			<a class="btn btn-outline btn-sm" href="/kb">Knowledge Base</a>
		</div>
	</div>

	<div class="grid gap-4 lg:grid-cols-2">
		<div class="card bg-base-100 shadow-sm">
			<div class="card-body">
				<div class="flex items-baseline justify-between">
					<h2 class="card-title">My active tickets</h2>
					<a class="link link-primary text-sm" href="/portal">See all →</a>
				</div>
				<ul class="divide-y divide-base-300 text-sm">
					{#each data.myTickets.items as t (t.id)}
						<li class="flex items-center justify-between gap-2 py-2">
							<span class="min-w-0 flex-1 truncate">
								<a class="link link-primary font-mono" href="/tickets/{t.number}">{t.number}</a>
								<span class="ml-1">{t.title}</span>
							</span>
							<span class="flex shrink-0 items-center gap-2">
								<span class={`badge badge-sm ${ticketStatusTone(t.status_category)}`}>{t.status.replaceAll('_', ' ')}</span>
								<span class="text-xs opacity-60">{ago(t.updated_at ?? t.created_at)}</span>
							</span>
						</li>
					{:else}
						<li class="py-2 opacity-60">No open tickets. Need something? Use “Get Help”.</li>
					{/each}
				</ul>
			</div>
		</div>

		<div class="card bg-base-100 shadow-sm">
			<div class="card-body">
				<div class="flex items-baseline justify-between">
					<h2 class="card-title">My catalog orders</h2>
					<a class="link link-primary text-sm" href="/orders">See all →</a>
				</div>
				<ul class="divide-y divide-base-300 text-sm">
					{#each data.myOrders as o (o.id)}
						<li class="flex items-center justify-between gap-2 py-2">
							<span class="min-w-0 flex-1 truncate">
								<a class="link link-primary font-mono" href="/orders/{o.number}">{o.number}</a>
								<span class="ml-1 opacity-70">{o.items.map((i) => i.item_name).join(', ')}</span>
							</span>
							<span class="flex shrink-0 items-center gap-2">
								<span class="badge badge-ghost badge-sm">{o.state}</span>
								<span class="text-xs opacity-60">{ago(o.created_at)}</span>
							</span>
						</li>
					{:else}
						<li class="py-2 opacity-60">
							No orders yet. <a class="link link-primary" href="/catalog">Browse the catalog</a>.
						</li>
					{/each}
				</ul>
			</div>
		</div>

		<div class="card bg-base-100 shadow-sm lg:col-span-2">
			<div class="card-body">
				<div class="flex items-baseline justify-between">
					<h2 class="card-title">Top knowledge base articles</h2>
					<a class="link link-primary text-sm" href="/kb">Browse all →</a>
				</div>
				<div class="grid gap-2 sm:grid-cols-2">
					{#each data.articles as a (a.id)}
						<a href="/kb/{a.number}" class="flex flex-col gap-0.5 rounded-box border border-base-300 p-3 hover:bg-base-200">
							<span class="font-semibold">{a.title}</span>
							<span class="text-xs opacity-60">{a.number}{a.space_name ? ` · ${a.space_name}` : ''}</span>
						</a>
					{:else}
						<p class="text-sm opacity-60">No articles published yet.</p>
					{/each}
				</div>
			</div>
		</div>
	</div>
{:else}
	<!-- signed out: a plain map of the product plus the sign-in door -->
	<div class="card bg-base-100 shadow-sm">
		<div class="card-body">
			<h2 class="card-title">What's inside</h2>
			<p class="-mt-1 text-sm opacity-70">Every area works over REST and MCP with the same permissions.</p>
			<div class="mt-2 grid gap-2 sm:grid-cols-2 lg:grid-cols-3">
				{#each modules as m (m.href)}
					<a
						href={m.href}
						class="flex flex-col gap-0.5 rounded-box border border-base-300 p-3 hover:bg-base-200"
					>
						<span class="font-semibold">{m.name}</span>
						<span class="text-xs opacity-60">{m.desc}</span>
					</a>
				{/each}
			</div>
		</div>
	</div>
{/if}

{#if showDiagnostics}
	<details class="collapse collapse-arrow mt-8 bg-base-100 shadow-sm" open={!user}>
		<summary class="collapse-title font-semibold">Platform &amp; MCP Diagnostics</summary>
		<div class="collapse-content">
			<div class="grid gap-4 sm:grid-cols-2 lg:grid-cols-4">
				<div class="card bg-base-200">
					<div class="card-body">
						<h3 class="card-title text-sm opacity-70">Database</h3>
						<p class="text-2xl font-semibold">
							{data.db?.dependencies?.postgres === 'ok' ? 'ready' : 'not ready'}
						</p>
						<p class="text-xs opacity-60">readiness from GET /readyz</p>
					</div>
				</div>
				<div class="card bg-base-200">
					<div class="card-body">
						<h3 class="card-title text-sm opacity-70">Tenants</h3>
						<p class="text-2xl font-semibold">{data.stats?.tenants ?? '—'}</p>
						<p class="text-xs opacity-60">isolation is per tenant, enforced by RLS</p>
					</div>
				</div>
				<div class="card bg-base-200">
					<div class="card-body">
						<h3 class="card-title text-sm opacity-70">Users</h3>
						<p class="text-2xl font-semibold">{data.stats?.users ?? '—'}</p>
						<p class="text-xs opacity-60">{data.stats?.memberships ?? 0} memberships</p>
					</div>
				</div>
				<div class="card bg-base-200">
					<div class="card-body">
						<h3 class="card-title text-sm opacity-70">MCP endpoint</h3>
						<p class="text-2xl font-semibold">/mcp</p>
						<a class="link link-primary text-xs" href="/.well-known/oauth-protected-resource">
							resource metadata
						</a>
					</div>
				</div>
			</div>

			{#if !data.stats && data.statsError}
				<div class="alert alert-warning mt-4">
					<span>Could not read API stats: {data.statsError}</span>
				</div>
			{/if}

			<div class="mt-4 grid gap-4 lg:grid-cols-2">
				<div class="card bg-base-200">
					<div class="card-body">
						<h3 class="card-title">Endpoints</h3>
						<ul class="space-y-2 text-sm">
							<li><span class="font-mono">GET /healthz</span> — liveness</li>
							<li><span class="font-mono">GET /readyz</span> — dependency checks</li>
							<li><span class="font-mono">GET /version</span> — build info</li>
							<li><span class="font-mono">GET /metrics</span> — Prometheus</li>
							<li><span class="font-mono">POST /mcp</span> — Model Context Protocol</li>
							<li><span class="font-mono">GET /api/v1/stats</span> — boot state</li>
						</ul>
					</div>
				</div>
				<div class="card bg-base-200">
					<div class="card-body">
						<h3 class="card-title">Demo data</h3>
						<p class="text-sm opacity-70">
							{#if data.stats?.seeded}
								Demo tenant is seeded.
								{#if !user}
									<a class="link link-primary" href="/login">Sign in</a> with a demo identity.
								{/if}
							{:else}
								No demo data yet — start the API with <span class="font-mono">quikticket seed</span>.
							{/if}
						</p>
					</div>
				</div>
			</div>
		</div>
	</details>
{/if}
