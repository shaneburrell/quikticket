<script lang="ts">
	import { enhance } from '$app/forms';
	import { enhanceForm } from '#lib/enhance';
	import PageHeader from '#lib/components/PageHeader.svelte';
	import type { ActionData, PageData } from './$types';
	import type { CatalogOrder, MyApproval } from '#lib/types';
	import { fmtDateTime } from '#lib/time';

	interface Props {
		data: PageData;
		form: ActionData;
	}

	let { data, form }: Props = $props();

	const role = $derived(data.user?.role ?? '');
	const states = ['pending_approval', 'fulfillment', 'fulfilled', 'rejected', 'cancelled'];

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

	function ref(a: MyApproval): string {
		const m = /^ORD-\d+/.exec(a.subject);
		return m ? m[0] : a.subject;
	}
</script>

<svelte:head>
	<title>Requests · quikticket</title>
</svelte:head>

<PageHeader title="Requests" description="Catalog orders and their fulfilment state.">
	{#snippet actions()}
		<a class="btn btn-ghost btn-sm" href="/catalog">Browse catalog →</a>
		<form class="flex items-center gap-2" method="GET">
			<select name="state" class="select select-sm select-bordered" value={data.state}>
				<option value="">all states</option>
				{#each states as s}
					<option value={s}>{s}</option>
				{/each}
			</select>
			{#if role !== 'requester'}
				<label class="flex items-center gap-1 text-sm">
					<input type="checkbox" name="mine" value="true" class="checkbox checkbox-sm" checked={data.mine} />
					only mine
				</label>
			{/if}
			<button class="btn btn-sm btn-primary" type="submit">Filter</button>
		</form>
	{/snippet}
</PageHeader>

{#if form?.error}
	<div class="alert alert-error mb-4 text-sm">{form.error}</div>
{/if}
{#if form?.outcome}
	<div class="alert alert-success mb-4 text-sm">{form.outcome}</div>
{/if}

{#if data.approvals.length > 0}
	<div class="card mb-6 border border-warning/40">
		<div class="card-body">
			<h2 class="card-title text-lg">Awaiting your approval ({data.approvals.length})</h2>
			<ul class="divide-y">
				{#each data.approvals as a (a.step_id)}
					<li class="flex flex-wrap items-center justify-between gap-2 py-2">
						<div>
							<a class="link link-primary font-semibold" href="/orders/{ref(a)}">{ref(a)}</a>
							<span class="text-sm opacity-70">— {a.subject.replace(/^ORD-\d+:\s*/, '')}</span>
							<div class="text-xs opacity-60">
								step: {a.label}{#if a.escalated} · escalated{/if}
								{#if a.due_at} · due {fmtDateTime(a.due_at)}{/if}
							</div>
						</div>
						<div class="flex items-center gap-2">
							<form class="flex items-center gap-1" method="POST" action="?/approve" use:enhance={enhanceForm()}>
								<input type="hidden" name="order" value={ref(a)} />
								<input class="input input-sm input-bordered w-36" name="comment" placeholder="note (optional)" />
								<button class="btn btn-sm btn-success" type="submit">Approve</button>
							</form>
							<form class="flex items-center gap-1" method="POST" action="?/reject" use:enhance={enhanceForm()}>
								<input type="hidden" name="order" value={ref(a)} />
								<input class="input input-sm input-bordered w-40" name="comment" placeholder="Reason (optional)" />
								<button class="btn btn-sm btn-error btn-outline" type="submit">Reject</button>
							</form>
						</div>
					</li>
				{/each}
			</ul>
		</div>
	</div>
{/if}

{#if data.denied}
	<div class="alert alert-warning">Requests need <code>catalog:read</code> — sign in.</div>
{:else if data.orders.length === 0}
	<div class="alert">No orders yet. <a class="link" href="/catalog">Order something from the catalog</a>.</div>
{:else}
	<div class="overflow-x-auto border rounded-box bg-base-100">
		<table class="table table-sm">
			<thead>
				<tr>
					<th>Order</th>
					<th>Requester</th>
					<th>Items</th>
					<th>Reason</th>
					<th>State</th>
					<th>Requested</th>
				</tr>
			</thead>
			<tbody>
				{#each data.orders as o (o.id)}
					<tr class="hover">
						<td>
							<a class="link link-primary font-semibold" href="/orders/{o.number}">{o.number}</a>
							{#if o.request_ticket_number}
								<div class="text-xs opacity-60">parent {o.request_ticket_number}</div>
							{/if}
						</td>
						<td>{o.requester_name || '—'}</td>
						<td class="text-xs">
							{#each o.items as line (line.id)}
								<div>{line.item_name}{#if line.quantity > 1} ×{line.quantity}{/if}</div>
							{/each}
						</td>
						<td class="max-w-64 truncate text-xs">{o.reason || '—'}</td>
						<td><span class={`badge badge-sm ${stateClass(o.state)}`}>{o.state}</span></td>
						<td class="text-xs opacity-70">{fmtDateTime(o.created_at)}</td>
					</tr>
				{/each}
			</tbody>
		</table>
	</div>
	<p class="mt-2 text-xs opacity-60">{data.total} order(s) total.</p>
{/if}
