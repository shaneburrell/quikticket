<script lang="ts">
	import { enhance } from '$app/forms';
	import { goto } from '$app/navigation';
	import { page } from '$app/state';
	import PageHeader from '#lib/components/PageHeader.svelte';
	import { enhanceForm } from '#lib/enhance';
	import type { ActionData, PageData } from './$types';
	import type { IncidentRow } from './+page.server';
	import { fmtDateTime } from '#lib/time';
	import { incidentSeverityTone } from '#lib/badges';

	interface Props {
		data: PageData;
		form?: ActionData;
	}

	let { data, form }: Props = $props();

	// Optimistic: the clicked filter shows at once, then follows the URL-driven
	// load so back/forward navigation keeps the buttons honest.
	// svelte-ignore state_referenced_locally
	let selectedFilter = $state<string>(data.statusFilter);
	$effect(() => {
		selectedFilter = data.statusFilter;
	});
	const statusFilter = $derived(selectedFilter);

	const canWrite = $derived(
		!!data.user?.permissions?.some((p) => p === '*' || p === 'problem:*' || p === 'problem:write')
	);
	function alertTone(status: string): string {
		return status === 'firing' ? 'badge-error' : status === 'acknowledged' ? 'badge-warning' : 'badge-ghost';
	}

	function setFilter(next: string) {
		selectedFilter = next;
		const p = new URLSearchParams([...page.url.searchParams]);
		if (next === 'all') {
			p.delete('status');
			p.delete('pir');
		} else if (next === 'pir_pending') {
			p.set('status', 'pir_pending');
			p.delete('pir');
		} else {
			p.set('status', next);
			p.delete('pir');
		}
		const qs = p.toString();
		goto(qs ? `${page.url.pathname}?${qs}` : page.url.pathname, {
			replaceState: true
		});
	}

	const filteredIncidents = $derived.by(() => {
		const list: IncidentRow[] = data.incidents ?? [];
		if (statusFilter === 'active') {
			return list.filter((d) => !d.resolved_at);
		}
		if (statusFilter === 'resolved') {
			return list.filter((d) => !!d.resolved_at);
		}
		if (statusFilter === 'pir_pending') {
			return list.filter((d) => d.pir_status !== 'complete');
		}
		return list;
	});

	const prefillTicket = $derived(
		(form && 'ticket' in form && typeof form.ticket === 'string' ? form.ticket : '') ||
			data.declare ||
			''
	);
	const prefillImpact = $derived(
		form && 'impact_statement' in form && typeof form.impact_statement === 'string'
			? form.impact_statement
			: ''
	);
	const prefillSeverity = $derived(
		form && 'severity' in form && typeof form.severity === 'string'
			? form.severity
			: 'critical'
	);
</script>

<svelte:head>
	<title>quikticket — Major incidents</title>
</svelte:head>

<PageHeader
	title="Major incidents"
	description="High-impact service disruptions with dedicated command, stakeholder comms, and post-incident reviews."
>
	{#snippet actions()}
		<div class="join" role="group" aria-label="Filter incidents by status">
			<button
				type="button"
				class="btn btn-xs sm:btn-sm join-item {statusFilter === 'all' ? 'btn-primary' : 'btn-ghost border border-base-300'}"
				onclick={() => setFilter('all')}
			>
				All
			</button>
			<button
				type="button"
				class="btn btn-xs sm:btn-sm join-item {statusFilter === 'active' ? 'btn-primary' : 'btn-ghost border border-base-300'}"
				onclick={() => setFilter('active')}
			>
				Active / Open
			</button>
			<button
				type="button"
				class="btn btn-xs sm:btn-sm join-item {statusFilter === 'resolved' ? 'btn-primary' : 'btn-ghost border border-base-300'}"
				onclick={() => setFilter('resolved')}
			>
				Resolved
			</button>
			<button
				type="button"
				class="btn btn-xs sm:btn-sm join-item {statusFilter === 'pir_pending' ? 'btn-primary' : 'btn-ghost border border-base-300'}"
				onclick={() => setFilter('pir_pending')}
			>
				PIR Pending
			</button>
		</div>
	{/snippet}
</PageHeader>

{#if form?.error}
	<div class="alert alert-error mt-3 text-sm" role="alert" aria-live="polite">{form.error}</div>
{/if}
{#if form?.ok}
	<div class="alert alert-success mt-3 text-sm" role="status" aria-live="polite">{form.ok}</div>
{/if}

{#if data.denied}
	<div class="alert alert-warning mt-4" role="alert">Incident management needs <code>problem:read</code> — sign in as staff.</div>
{:else}
	<div class="mt-4 overflow-x-auto card bg-base-100 border border-base-200 shadow-sm">
		<table class="table table-sm">
			<thead>
				<tr>
					<th>Incident</th>
					<th>Severity</th>
					<th>Commander</th>
					<th>Declared</th>
					<th>Resolved</th>
					<th>PIR</th>
				</tr>
			</thead>
			<tbody>
				{#each filteredIncidents as d (d.id)}
					<tr class="hover">
						<td>
							<a class="link link-primary font-medium" href="/incidents/{d.ticket_id}">{d.ticket_number}</a>
							<div class="text opacity-60 text-xs">{d.ticket_title}</div>
						</td>
						<td><span class="badge {incidentSeverityTone(d.severity)} badge-sm">{d.severity}</span></td>
						<td class="text-xs">{d.commander_name || '—'}</td>
						<td class="text-xs">{fmtDateTime(d.declared_at)}</td>
						<td class="text-xs">
							{#if d.resolved_at}
								{fmtDateTime(d.resolved_at)}
							{:else}
								<span class="badge badge-xs badge-error badge-outline">active</span>
							{/if}
						</td>
						<td>
							<span class="badge badge-sm {d.pir_status === 'complete' ? 'badge-success' : 'badge-warning'}">
								{d.pir_status}
							</span>
						</td>
					</tr>
				{:else}
					<tr>
						<td colspan="6" class="opacity-60">No major incidents matching this filter.</td>
					</tr>
				{/each}
			</tbody>
		</table>
	</div>

	<section class="mt-6" aria-labelledby="alerts-heading">
		<h2 id="alerts-heading" class="text-lg font-bold">Monitoring Alerts</h2>
		<p class="text-xs opacity-60">
			Inbound alerts are deduplicated by fingerprint; repeats raise the fire count instead of opening new tickets.
		</p>
		<div class="mt-2 overflow-x-auto card bg-base-100 border border-base-200 shadow-sm">
			<table class="table table-sm">
				<thead>
					<tr>
						<th>Alert</th>
						<th>Severity</th>
						<th>Status</th>
						<th class="text-right">Fire count</th>
						<th>Incident</th>
						<th></th>
					</tr>
				</thead>
				<tbody>
					{#each data.alerts as al (al.id)}
						<tr class="hover">
							<td>
								<div class="font-medium">{al.title || al.fingerprint}</div>
								<div class="font-mono text-xs opacity-60">{al.fingerprint}</div>
								{#if al.ci_name}<div class="text-xs opacity-60">{al.ci_name}</div>{/if}
							</td>
							<td><span class="badge {incidentSeverityTone(al.severity)} badge-sm">{al.severity}</span></td>
							<td><span class="badge {alertTone(al.status)} badge-sm">{al.status}</span></td>
							<td class="text-right">{al.occurrences}</td>
							<td>
								{#if al.ticket_number}
									<a class="link link-primary" href="/tickets/{al.ticket_number}">{al.ticket_number}</a>
								{:else}
									—
								{/if}
							</td>
							<td class="text-right">
								{#if al.status === 'firing' && canWrite}
									<form method="POST" action="?/ackAlert" use:enhance={enhanceForm({ successMessage: 'Alert acknowledged' })}>
										<input type="hidden" name="csrf" value={data.csrf ?? ''} />
										<input type="hidden" name="id" value={al.id} />
										<button class="btn btn-xs btn-outline" type="submit">Acknowledge</button>
									</form>
								{/if}
							</td>
						</tr>
					{:else}
						<tr>
							<td colspan="6" class="opacity-60">No monitoring alerts received.</td>
						</tr>
					{/each}
				</tbody>
			</table>
		</div>
		{#if canWrite}
			<details class="card card-compact mt-2 border bg-base-100">
				<summary class="cursor-pointer p-3 text-sm font-semibold">Ingest an alert manually</summary>
				<form
					class="card-body pt-0"
					method="POST"
					action="?/ingestAlert"
					use:enhance={enhanceForm({ successMessage: 'Alert ingested' })}
				>
					<input type="hidden" name="csrf" value={data.csrf ?? ''} />
					<div class="grid gap-2 sm:grid-cols-4">
						<input class="input input-sm input-bordered" name="fingerprint" required aria-label="Alert fingerprint" placeholder="Fingerprint" />
						<input class="input input-sm input-bordered" name="title" aria-label="Alert title" placeholder="Title" />
						<select class="select select-sm select-bordered" name="severity" aria-label="Alert severity">
							<option value="critical">critical</option>
							<option value="high">high</option>
							<option value="medium" selected>medium</option>
							<option value="low">low</option>
						</select>
						<input class="input input-sm input-bordered" name="ci" aria-label="Alert CI" placeholder="CI name (optional)" />
					</div>
					<button class="btn btn-sm btn-outline w-fit" type="submit">Ingest</button>
				</form>
			</details>
		{/if}
	</section>

	<details class="card mt-4 border bg-base-100 shadow-sm" open={!!data.declare || !!form?.error}>
		<summary class="card-title cursor-pointer p-4 text-lg">Declare a major incident</summary>
		<form
			class="card-body pt-0"
			method="POST"
			action="?/declare"
			use:enhance={enhanceForm({ reset: false })}
		>
			<input type="hidden" name="csrf" value={data.csrf ?? ''} />
			<div class="grid gap-3 md:grid-cols-2">
				<label class="form-control w-full">
					<span class="label-text">Incident ticket (INC-…) *</span>
					<input
						class="input input-sm input-bordered"
						name="ticket"
						required
						placeholder="INC-1042"
						value={prefillTicket}
					/>
				</label>
				<label class="form-control w-full">
					<span class="label-text">Severity</span>
					<select class="select select-sm select-bordered" name="severity">
						<option value="critical" selected={prefillSeverity === 'critical'}>critical</option>
						<option value="high" selected={prefillSeverity === 'high'}>high</option>
						<option value="medium" selected={prefillSeverity === 'medium'}>medium</option>
						<option value="low" selected={prefillSeverity === 'low'}>low</option>
					</select>
				</label>
				<label class="form-control w-full md:col-span-2">
					<span class="label-text">Impact statement</span>
					<textarea
						class="textarea textarea-bordered"
						name="impact_statement"
						rows="2"
						placeholder="Email is down for ~400 users in EU."
						value={prefillImpact}
					></textarea>
				</label>
			</div>
			<p class="text opacity-60 text-xs">
				The ticket's requester, assignee and commander get notified. Declare on the incident ticket itself —
				one declaration per ticket, then keep the comms log current.
			</p>
			<button class="btn btn-sm btn-primary w-fit" type="submit">Declare</button>
		</form>
	</details>
{/if}
