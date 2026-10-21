<script lang="ts">
	import { enhance } from '$app/forms';
	import { enhanceForm } from '#lib/enhance';
	import PageHeader from '#lib/components/PageHeader.svelte';
	import type { ActionData, PageData } from './$types';
	import type { CatalogOrderItem } from '#lib/types';
	import { fmtDateTime } from '#lib/time';

	interface Props {
		data: PageData;
		form: ActionData;
	}

	let { data, form }: Props = $props();

	const order = $derived(data.order);
	const role = $derived(data.user?.role ?? '');
	const canDecide = $derived(role === 'admin' || role === 'manager' || data.awaitingYou);

	function stateClass(state: string): string {
		switch (state) {
			case 'fulfilled':
				return 'badge-success badge-soft';
			case 'pending_approval':
			case 'fulfillment':
				return 'badge-warning badge-soft';
			case 'rejected':
				return 'badge-error badge-soft';
			default:
				return 'badge-ghost';
		}
	}

	function tasks(line: CatalogOrderItem): NonNullable<CatalogOrderItem['tasks']> {
		return Array.isArray(line.tasks) ? line.tasks : [];
	}

	function prettyKey(k: string): string {
		const spaced = k.replaceAll('_', ' ');
		return spaced ? spaced.charAt(0).toUpperCase() + spaced.slice(1) : k;
	}

	function formEntries(raw: unknown): { key: string; label: string; value: string }[] {
		if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return [];
		return Object.entries(raw as Record<string, unknown>).map(([k, v]) => ({
			key: k,
			label: prettyKey(k),
			value: v == null ? '' : String(v)
		}));
	}

	function lifecycle(state: string): { label: string; tone: string }[] {
		const terminal =
			state === 'fulfilled'
				? 'Completed'
				: state === 'cancelled'
					? 'Cancelled'
					: state === 'rejected'
						? 'Rejected'
						: 'Completed / Cancelled';
		const labels = ['Submitted', 'Approval', 'Fulfillment', terminal];
		// Rejection stops on Approval. A cancellation lands on the last step.
		const reached =
			state === 'pending_approval' || state === 'rejected'
				? 1
				: state === 'fulfillment'
					? 2
					: state === 'fulfilled' || state === 'cancelled'
						? 3
						: 0;
		const errorAt = state === 'rejected' ? 1 : state === 'cancelled' ? 3 : -1;
		return labels.map((label, i) => ({
			label,
			tone: i === errorAt ? 'step-error' : i <= reached ? 'step-primary' : ''
		}));
	}

	function price(cents: number): string {
		return cents ? `$${(cents / 100).toFixed(2)}` : 'no charge';
	}
</script>

<svelte:head>
	<title>{data.ref} · quikticket</title>
</svelte:head>

{#if form?.error}
	<div class="alert alert-error mb-4 text-sm">{form.error}</div>
{:else if form?.outcome}
	<div class="alert alert-success mb-4 text-sm">{form.outcome}</div>
{/if}

{#if !order}
	<div class="alert alert-warning">
		{data.status === 404 ? `No order ${data.ref} (or it belongs to someone else).` : `Could not load ${data.ref}.`}
		<a class="link" href="/orders">Back to requests</a>
	</div>
{:else}
	<PageHeader
		title={order.number}
		breadcrumbs={[{ label: 'Orders', href: '/orders' }, { label: order.number }]}
	>
		{#snippet actions()}
			<span class={`badge ${stateClass(order.state)}`}>{order.state}</span>
			{#if order.state === 'pending_approval' && canDecide}
				<form class="flex items-center gap-1" method="POST" action="?/approve" use:enhance={enhanceForm()}>
					<input class="input input-sm input-bordered w-40" name="comment" placeholder="note (optional)" />
					<button class="btn btn-sm btn-success" type="submit">Approve</button>
				</form>
				<form class="flex items-center gap-1" method="POST" action="?/reject" use:enhance={enhanceForm()}>
					<input class="input input-sm input-bordered w-40" name="comment" placeholder="Reason (optional)" />
					<button class="btn btn-sm btn-error btn-outline" type="submit">Reject</button>
				</form>
			{:else if order.state === 'pending_approval'}
				<span class="text-sm opacity-70">Waiting for a manager's decision.</span>
			{/if}
			{#if order.state === 'pending_approval' || order.state === 'fulfillment'}
				<form method="POST" action="?/cancel" use:enhance={enhanceForm()}>
					<button class="btn btn-sm btn-ghost" type="submit">Cancel order</button>
				</form>
			{/if}
			<a class="btn btn-ghost btn-sm" href="/orders">All requests</a>
		{/snippet}
	</PageHeader>

	<ul class="steps mb-6 w-full text-xs sm:text-sm" aria-label="Order lifecycle">
		{#each lifecycle(order.state) as step, i (step.label + i)}
			<li class="step {step.tone}">{step.label}</li>
		{/each}
	</ul>

	<div class="grid gap-4 lg:grid-cols-[1fr_320px]">
		<div class="space-y-4">
			<div class="card bg-base-100 shadow-sm">
				<div class="card-body gap-3">
					<h2 class="card-title text-base">Order</h2>
					<dl class="grid grid-cols-[auto_1fr] gap-x-6 gap-y-1 text-sm">
						<dt class="opacity-60">Requester</dt>
						<dd>{order.requester_name || order.requester_id}</dd>
						<dt class="opacity-60">Reason</dt>
						<dd>{order.reason || '—'}</dd>
						<dt class="opacity-60">Estimated cost</dt>
						<dd>{price(order.cost_cents)}</dd>
						<dt class="opacity-60">Parent request</dt>
						<dd>
							{#if order.request_ticket_number}
								<a class="badge badge-outline badge-sm" href="/tickets/{order.request_ticket_number}">{order.request_ticket_number}</a>
							{:else}
								—
							{/if}
						</dd>
						<dt class="opacity-60">Requested</dt>
						<dd>{fmtDateTime(order.created_at)}</dd>
						<dt class="opacity-60">Approved</dt>
						<dd>{fmtDateTime(order.approved_at)}</dd>
						<dt class="opacity-60">Fulfilled</dt>
						<dd>{fmtDateTime(order.fulfilled_at)}</dd>
					</dl>
				</div>
			</div>

			{#each order.items as line (line.id)}
				<div class="card bg-base-100 shadow-sm">
					<div class="card-body gap-2">
						<div class="flex items-center justify-between">
							<h2 class="card-title text-base">
								{line.item_name}{#if line.quantity > 1} ×{line.quantity}{/if}
							</h2>
							<span class={`badge badge-sm ${stateClass(line.state)}`}>{line.state}</span>
						</div>
						{#if formEntries(line.form_data).length}
							<dl class="grid grid-cols-[auto_1fr] gap-x-4 text-xs">
								{#each formEntries(line.form_data) as entry (entry.key)}
									<dt class="opacity-60">{entry.label}</dt>
									<dd>{entry.value}</dd>
								{/each}
							</dl>
						{/if}
						{#if tasks(line).length}
							<ul class="mt-1 space-y-1 text-sm">
								{#each tasks(line) as t, i (i)}
									<li class="flex flex-wrap items-center gap-2">
										<span class={t.done ? '' : 'opacity-60'}>{t.done ? '☑' : '☐'}</span>
										<span class={t.done ? 'line-through opacity-60' : ''}>{t.desc}</span>
										{#if t.ticket}
											<a class="badge badge-outline badge-sm" href="/tickets/{t.ticket}">{t.ticket}</a>
										{/if}
										{#if t.change}
											<a class="badge badge-outline badge-sm" href="/changes/{t.change}">{t.change}</a>
										{/if}
									</li>
								{/each}
							</ul>
						{/if}
					</div>
				</div>
			{/each}
		</div>

		<aside>
			<div class="card bg-base-100 shadow-sm">
				<div class="card-body">
					<h2 class="card-title text-base">Audit</h2>
					{#if data.audit.length === 0}
						<p class="text-sm opacity-60">No entries.</p>
					{:else}
						<ul class="space-y-2 text-xs">
							{#each data.audit as row (row.id)}
								<li class="border-l-2 border-base-300 pl-2">
									<span class="font-semibold">{row.action}</span>
									{#if row.actor}<span class="opacity-60"> · {row.actor}</span>{/if}
									<div class="opacity-50">{fmtDateTime(row.created_at)}</div>
								</li>
							{/each}
						</ul>
					{/if}
				</div>
			</div>
		</aside>
	</div>
{/if}
