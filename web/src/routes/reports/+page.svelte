<script lang="ts">
	import type { ChartConfiguration } from 'chart.js';
	import ChartBox from '#lib/components/ChartBox.svelte';
	import PageHeader from '#lib/components/PageHeader.svelte';
	import type { ScorecardRow } from '#lib/types';
	import type { PageData } from './$types';

	interface Props {
		data: PageData;
	}
	let { data }: Props = $props();

	const s = $derived(data.summary);

	function mins(v?: number): string {
		if (v === undefined || v === null) return '—';
		return v >= 60 ? `${(v / 60).toFixed(1)} h` : `${v.toFixed(0)} m`;
	}

	const PRIORITY_ORDER = ['critical', 'high', 'medium', 'low'];
	const PRIORITY_COLORS: Record<string, string> = {
		critical: '#ef4444',
		high: '#f59e0b',
		medium: '#38bdf8',
		low: '#94a3b8'
	};

	const backlogChart = $derived<ChartConfiguration | undefined>(
		s
			? {
					type: 'bar',
					data: {
						labels: PRIORITY_ORDER,
						datasets: [
							{
								label: 'open backlog',
								data: PRIORITY_ORDER.map((p) => s.backlog_by_priority[p] ?? 0),
								backgroundColor: PRIORITY_ORDER.map((p) => PRIORITY_COLORS[p]),
								borderRadius: 4
							}
						]
					},
					options: {
						maintainAspectRatio: false,
						plugins: { legend: { display: false } },
						scales: { y: { beginAtZero: true, ticks: { precision: 0 } } }
					}
				}
			: undefined
	);

	const csatChart = $derived<ChartConfiguration | undefined>(
		s
			? {
					type: 'bar',
					data: {
						labels: ['1 ★', '2 ★', '3 ★', '4 ★', '5 ★'],
						datasets: [
							{
								label: 'ratings',
								data: s.csat.distribution.length === 5 ? s.csat.distribution : [0, 0, 0, 0, 0],
								backgroundColor: ['#ef4444', '#f97316', '#facc15', '#a3e635', '#22c55e'],
								borderRadius: 4
							}
						]
					},
					options: {
						maintainAspectRatio: false,
						plugins: { legend: { display: false } },
						scales: { y: { beginAtZero: true, ticks: { precision: 0 } } }
					}
				}
			: undefined
	);

	type SortKey = 'agent' | 'resolved' | 'open_now' | 'first_resp' | 'median_ttr' | 'sla_breaches' | 'csat';
	let sortKey = $state<SortKey>('resolved');
	let sortDir = $state<'asc' | 'desc'>('desc');

	function toggleSort(key: SortKey) {
		if (sortKey === key) {
			sortDir = sortDir === 'asc' ? 'desc' : 'asc';
		} else {
			sortKey = key;
			sortDir = key === 'agent' ? 'asc' : 'desc';
		}
	}

	function sortIndicator(key: SortKey): string {
		if (sortKey !== key) return '';
		return sortDir === 'asc' ? ' ↑' : ' ↓';
	}

	const sortedAgents = $derived.by(() => {
		const list = [...(data.scorecards?.agents ?? [])];
		const dir = sortDir === 'asc' ? 1 : -1;
		list.sort((a: ScorecardRow, b: ScorecardRow) => {
			switch (sortKey) {
				case 'agent':
					return a.agent_name.localeCompare(b.agent_name) * dir;
				case 'resolved':
					return (a.resolved_in_window - b.resolved_in_window) * dir;
				case 'open_now':
					return (a.open_now - b.open_now) * dir;
				case 'first_resp':
					return ((a.avg_first_response_minutes ?? -1) - (b.avg_first_response_minutes ?? -1)) * dir;
				case 'median_ttr':
					return ((a.avg_resolution_minutes ?? -1) - (b.avg_resolution_minutes ?? -1)) * dir;
				case 'sla_breaches':
					return (a.sla_breaches_in_window - b.sla_breaches_in_window) * dir;
				case 'csat':
					return (a.csat_average - b.csat_average) * dir;
			}
		});
		return list;
	});

	/**
	 * Neutralise CSV formula injection: a text cell starting with = + - @ (or a
	 * tab/CR) is prefixed with ' so spreadsheets read it as text. Real numbers,
	 * including negative ones, are left alone.
	 */
	function csvCell(value: string | number): string {
		let text = String(value);
		if (typeof value !== 'number' && /^[=+\-@\t\r]/.test(text) && !/^-\d+(\.\d+)?$/.test(text)) {
			text = `'${text}`;
		}
		return `"${text.replaceAll('"', '""')}"`;
	}

	function exportCsv() {
		if (!s) return;
		const rows: (string | number)[][] = [
			['quikticket report', `last ${s.window_days} days`, s.from, s.to],
			[],
			['metric', 'value'],
			['tickets_created', s.tickets.created],
			['tickets_resolved', s.tickets.resolved],
			['avg_first_response_minutes', s.tickets.avg_first_response_minutes.toFixed(1)],
			['open_backlog', s.tickets.backlog],
			['sla_attained', s.sla.attained],
			['sla_breached', s.sla.breached],
			['sla_attainment_pct', s.sla.attainment_pct.toFixed(1)],
			['changes_closed', s.changes.closed],
			['changes_cancelled', s.changes.cancelled],
			['change_success_pct', s.changes.success_pct.toFixed(1)],
			['csat_average', s.csat.average.toFixed(2)],
			['csat_count', s.csat.count],
			[],
			['backlog by priority', 'count'],
			...PRIORITY_ORDER.map((p) => [p, s.backlog_by_priority[p] ?? 0] as (string | number)[]),
			[],
			['csat stars', 'count'],
			...[1, 2, 3, 4, 5].map((n, i) => [String(n), s.csat.distribution[i] ?? 0] as (string | number)[])
		];
		if (data.scorecards?.agents?.length) {
			rows.push(
				[],
				[
					'agent',
					'role',
					'resolved_in_window',
					'open_now',
					'avg_first_response_minutes',
					'avg_resolution_minutes',
					'sla_breaches_in_window',
					'csat_average',
					'csat_count'
				],
				...data.scorecards.agents.map((a) => [
					a.agent_name,
					a.role,
					a.resolved_in_window,
					a.open_now,
					a.avg_first_response_minutes != null ? a.avg_first_response_minutes.toFixed(1) : '',
					a.avg_resolution_minutes != null ? a.avg_resolution_minutes.toFixed(1) : '',
					a.sla_breaches_in_window,
					a.csat_count > 0 ? a.csat_average.toFixed(2) : '',
					a.csat_count
				])
			);
		}
		const csv = rows.map((r) => r.map(csvCell).join(',')).join('\n');
		const url = URL.createObjectURL(new Blob([csv], { type: 'text/csv' }));
		const a = document.createElement('a');
		a.href = url;
		a.download = `quikticket-report-${s.window_days}d.csv`;
		a.click();
		URL.revokeObjectURL(url);
	}

	const pct = (v: number) => `${v.toFixed(0)}%`;
</script>

<svelte:head>
	<title>Reports · quikticket</title>
</svelte:head>

<PageHeader
	title="Operations report"
	description={s ? `${s.from.slice(0, 10)} → ${s.to.slice(0, 10)} (${s.window_days}d window)` : ''}
>
	{#snippet actions()}
		<div role="tablist" class="tabs tabs-box tabs-sm">
			{#each [7, 30, 90] as d (d)}
				<a role="tab" class="tab {data.days === d ? 'tab-active' : ''}" href={`?days=${d}`}>{d}d</a>
			{/each}
		</div>
		<form class="flex items-center gap-1" method="GET">
			<input
				type="number"
				name="days"
				min="1"
				max="365"
				value={data.days}
				aria-label="Custom window days (1–365)"
				class="input input-sm input-bordered w-20 font-mono"
			/>
			<button class="btn btn-sm btn-ghost" type="submit">Apply</button>
		</form>
		<button class="btn btn-sm btn-neutral" type="button" onclick={exportCsv} disabled={!s}>
			⬇ Export CSV
		</button>
	{/snippet}
</PageHeader>

{#if !s}
	<div class="alert alert-error">The reporting service is unreachable.</div>
{:else}
	<div class="grid gap-3 sm:grid-cols-2 lg:grid-cols-4 mb-4">
		<div class="stat bg-base-100 rounded-box shadow-sm place-items-start p-4">
			<div class="stat-figure text-secondary">⏱</div>
			<div class="stat-value text-2xl">{pct(s.sla.attainment_pct)}</div>
			<div class="stat-desc">
				SLA attained ({s.sla.attained}/{s.sla.attained + s.sla.breached}) ·
				<a class="link link-primary" href="/sla">{s.sla.breached} breached</a>
			</div>
		</div>
		<div class="stat bg-base-100 rounded-box shadow-sm place-items-start p-4">
			<div class="stat-figure text-secondary">✅</div>
			<div class="stat-value text-2xl">{pct(s.changes.success_pct)}</div>
			<div class="stat-desc">changes succeeded ({s.changes.closed} closed / {s.changes.cancelled} cancelled)</div>
		</div>
		<div class="stat bg-base-100 rounded-box shadow-sm place-items-start p-4">
			<div class="stat-figure text-secondary">⭐</div>
			<div class="stat-value text-2xl">{s.csat.count > 0 ? s.csat.average.toFixed(1) : '—'}</div>
			<div class="stat-desc">CSAT avg ({s.csat.count} rating{s.csat.count === 1 ? '' : 's'})</div>
		</div>
		<div class="stat bg-base-100 rounded-box shadow-sm place-items-start p-4">
			<div class="stat-figure text-secondary">⚡</div>
			<div class="stat-value text-2xl">{s.tickets.avg_first_response_minutes > 0 ? s.tickets.avg_first_response_minutes.toFixed(0) : '—'}</div>
			<div class="stat-desc">avg first response (minutes)</div>
		</div>
	</div>

	<div class="grid gap-4 lg:grid-cols-2">
		<div class="card bg-base-100 shadow-sm p-4">
			<div class="mb-2 flex flex-wrap items-center justify-between gap-2">
				<h3 class="font-semibold text-sm">Backlog by priority ({s.tickets.backlog} open)</h3>
				<div class="flex flex-wrap gap-1.5 text-xs">
					{#each PRIORITY_ORDER as p (p)}
						<a
							class="badge badge-outline badge-sm hover:badge-primary"
							href="/tickets?priority={p}&open=true"
						>
							{p}: {s.backlog_by_priority[p] ?? 0}
						</a>
					{/each}
				</div>
			</div>
			{#if backlogChart}<ChartBox config={backlogChart} label="Backlog by priority chart" />{/if}
		</div>
		<div class="card bg-base-100 shadow-sm p-4">
			<h3 class="font-semibold text-sm mb-2">CSAT distribution (last {s.window_days} days)</h3>
			{#if csatChart}<ChartBox config={csatChart} label="CSAT distribution chart" />{/if}
		</div>
		<div class="card bg-base-100 shadow-sm p-4 text-sm">
			<h3 class="font-semibold mb-2">Volume, last {s.window_days} days</h3>
			<div class="grid grid-cols-2 gap-2">
				<span>created</span><span class="text-right font-mono">{s.tickets.created}</span>
				<span>resolved</span><span class="text-right font-mono">{s.tickets.resolved}</span>
				<span>sla breached</span>
				<span class="text-right font-mono">
					<a class="link link-primary" href="/sla">{s.sla.breached}</a>
				</span>
			</div>
			<p class="opacity-60 mt-3 text-xs">Export CSV pulls this whole summary; scheduled e-mail reports arrive with the Day-11 notification templates.</p>
		</div>
	</div>
{/if}

{#if data.scorecards}
	<div class="card bg-base-100 shadow-sm mt-4 p-4">
		<h3 class="font-semibold text-sm mb-2">
			Team scorecards — last {data.scorecards.window_days} days
		</h3>
		<div class="overflow-x-auto">
			<table class="table table-sm">
				<thead>
					<tr>
						<th>
							<button type="button" class="link link-hover font-semibold" onclick={() => toggleSort('agent')}>
								Agent{sortIndicator('agent')}
							</button>
						</th>
						<th class="text-right">
							<button type="button" class="link link-hover font-semibold" onclick={() => toggleSort('resolved')}>
								Resolved{sortIndicator('resolved')}
							</button>
						</th>
						<th class="text-right">
							<button type="button" class="link link-hover font-semibold" onclick={() => toggleSort('open_now')}>
								Open now{sortIndicator('open_now')}
							</button>
						</th>
						<th class="text-right">
							<button type="button" class="link link-hover font-semibold" onclick={() => toggleSort('first_resp')}>
								Avg first response{sortIndicator('first_resp')}
							</button>
						</th>
						<th class="text-right">
							<button type="button" class="link link-hover font-semibold" onclick={() => toggleSort('median_ttr')}>
								Median TTR{sortIndicator('median_ttr')}
							</button>
						</th>
						<th class="text-right">
							<button type="button" class="link link-hover font-semibold" onclick={() => toggleSort('sla_breaches')}>
								SLA breaches{sortIndicator('sla_breaches')}
							</button>
						</th>
						<th class="text-right">
							<button type="button" class="link link-hover font-semibold" onclick={() => toggleSort('csat')}>
								CSAT{sortIndicator('csat')}
							</button>
						</th>
					</tr>
				</thead>
				<tbody>
					{#each sortedAgents as a (a.agent_id)}
						<tr class="hover">
							<td>
								<a
									class="link link-primary font-medium"
									href="/tickets?q={encodeURIComponent(a.agent_email ?? a.agent_name)}"
								>
									{a.agent_name}
								</a>
								<span class="badge badge-outline badge-sm ml-1">{a.role}</span>
							</td>
							<td class="text-right font-mono">{a.resolved_in_window}</td>
							<td class="text-right font-mono" class:text-warning={a.open_now > 20}>{a.open_now}</td>
							<td class="text-right font-mono">{mins(a.avg_first_response_minutes)}</td>
							<td class="text-right font-mono">{mins(a.avg_resolution_minutes)}</td>
							<td class="text-right">
								<a
									href="/sla"
									class="badge badge-sm {a.sla_breaches_in_window > 0 ? 'badge-error' : 'badge-ghost'}"
								>
									{a.sla_breaches_in_window}
								</a>
							</td>
							<td class="text-right font-mono">
								{a.csat_count > 0 ? `${a.csat_average.toFixed(1)} (${a.csat_count})` : '—'}
							</td>
						</tr>
					{:else}
						<tr><td colspan="7" class="opacity-60">No staff can own work yet — invite agents first.</td></tr>
					{/each}
				</tbody>
			</table>
		</div>
		<p class="opacity-60 mt-2 text-xs">
			Blank averages mean no sample in the window, not a zero. Numbers follow the current assignee.
		</p>
	</div>
{/if}
