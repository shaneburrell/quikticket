<script lang="ts">
	import { enhance } from '$app/forms';
	import PageHeader from '#lib/components/PageHeader.svelte';
	import { enhanceForm } from '#lib/enhance';
	import { ago } from '#lib/time';
	import type { ActionData, PageData } from './$types';

	interface Props {
		data: PageData;
		form?: ActionData;
	}

	let { data, form }: Props = $props();

	const statuses = ['new', 'assess', 'investigate', 'fix', 'known_error', 'closed'];

	function statusBadge(s: string): string {
		switch (s) {
			case 'new':
				return 'badge-ghost';
			case 'assess':
			case 'investigate':
				return 'badge-info';
			case 'fix':
				return 'badge-primary';
			case 'known_error':
				return 'badge-warning';
			case 'closed':
				return 'badge-success';
			default:
				return 'badge-error';
		}
	}

	function formatStatus(s: string): string {
		return s.replaceAll('_', ' ');
	}

	function sevBadge(s: string): string {
		return s === 'critical' ? 'badge-error' : s === 'high' ? 'badge-warning' : 'badge-ghost';
	}
</script>

<svelte:head>
	<title>quikticket — Problems</title>
</svelte:head>

<PageHeader
	title="Problems"
	description="Root-cause investigations, 5-whys evidence, fishbone diagrams, and known-error KB promotion."
>
	{#snippet actions()}
		<form class="flex items-center gap-2" method="GET">
			<input class="input input-sm input-bordered" name="q" placeholder="title or cause…" value={data.q} />
			<select
				name="status"
				class="select select-sm select-bordered"
				value={data.status}
				onchange={(e) => e.currentTarget.form?.requestSubmit()}
			>
				<option value="">all states</option>
				{#each statuses as s (s)}
					<option value={s}>{formatStatus(s)}</option>
				{/each}
			</select>
			<button class="btn btn-sm btn-primary" type="submit">Filter</button>
		</form>
	{/snippet}
</PageHeader>

{#if form?.error}
	<div class="alert alert-error mt-3 text-sm" role="alert" aria-live="polite">{form.error}</div>
{/if}

{#if data.denied}
	<div class="alert alert-warning mt-4" role="alert">Problem management needs <code>problem:read</code> — sign in as staff.</div>
{:else}
	<div class="mt-4 overflow-x-auto card bg-base-100 border border-base-200 shadow-sm">
		<table class="table table-sm">
			<thead>
				<tr>
					<th>Problem</th>
					<th>State</th>
					<th>Severity</th>
					<th>Cause</th>
					<th>Updated</th>
				</tr>
			</thead>
			<tbody>
				{#each data.problems as p (p.id)}
					<tr class="hover">
						<td>
							<a class="link link-primary font-medium" href="/problems/{p.number}">{p.number}</a>
							<div class="text opacity-60 text-xs">{p.title}</div>
						</td>
						<td><span class="badge {statusBadge(p.status)} badge-sm">{formatStatus(p.status)}</span></td>
						<td><span class="badge {sevBadge(p.severity)} badge-sm">{p.severity}</span></td>
						<td class="text-xs opacity-70">
							{p.cause || '—'}
							{#if p.linked_tickets?.length}
								<div class="text-xs opacity-60">{p.linked_tickets.length} linked ticket(s)</div>
							{/if}
						</td>
						<td class="text-xs opacity-60 whitespace-nowrap">{ago(p.updated_at)}</td>
					</tr>
				{:else}
					<tr>
						<td colspan="5" class="opacity-60">No problems recorded. Good — or nothing is being investigated.</td>
					</tr>
				{/each}
			</tbody>
		</table>
		<div class="px-4 py-2 text opacity-60 text-xs border-t border-base-200">{data.total} problems</div>
	</div>

	<details class="card mt-4 border bg-base-100 shadow-sm" open={!!form?.error}>
		<summary class="card-title cursor-pointer p-4 text-lg">Open a new problem</summary>
		<form
			class="card-body pt-0"
			method="POST"
			action="?/create"
			use:enhance={enhanceForm({ reset: false })}
		>
			<input type="hidden" name="csrf" value={data.csrf ?? ''} />
			<div class="grid gap-3 md:grid-cols-2">
				<label class="form-control w-full md:col-span-2">
					<span class="label-text">Title *</span>
					<input
						class="input input-sm input-bordered"
						name="title"
						required
						placeholder="Checkout service or VPN concentrator drops sessions"
						value={form && 'title' in form && typeof form.title === 'string' ? form.title : ''}
					/>
				</label>
				<label class="form-control w-full">
					<span class="label-text">Severity</span>
					<select class="select select-sm select-bordered" name="severity">
						<option value="critical">critical</option>
						<option value="high">high</option>
						<option value="medium" selected>medium</option>
						<option value="low">low</option>
					</select>
				</label>
				<label class="form-control w-full">
					<span class="label-text">Known cause (optional)</span>
					<input
						class="input input-sm input-bordered"
						name="cause"
						placeholder="leave blank while unknown"
						value={form && 'cause' in form && typeof form.cause === 'string' ? form.cause : ''}
					/>
				</label>
			</div>
			<p class="text opacity-60 text-xs">
				Root-cause evidence (5 whys, fishbone), linked tickets and the known-error article are added on the
				problem page. Closing a problem requires the cause to be documented.
			</p>
			<button class="btn btn-sm btn-primary w-fit" type="submit">Open problem</button>
		</form>
	</details>
{/if}
