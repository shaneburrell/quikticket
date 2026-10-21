<script lang="ts">
	import { enhance } from '$app/forms';
	import PageHeader from '#lib/components/PageHeader.svelte';
	import Markdown from '#lib/components/Markdown.svelte';
	import { enhanceForm } from '#lib/enhance';
	import type { ActionData, PageData } from './$types';
	import { fmtDateTime } from '#lib/time';

	interface Props {
		data: PageData;
		form?: ActionData;
	}

	let { data, form }: Props = $props();

	const d = $derived(data.incident);

	function kindBadge(k: string): string {
		return k === 'public' ? 'badge-info' : k === 'stakeholder' ? 'badge-primary' : 'badge-ghost';
	}

</script>

<svelte:head>
	<title>quikticket — {d?.ticket_number ?? 'Incident'}</title>
</svelte:head>

{#if !d}
	<div class="alert alert-warning mt-4" role="alert">
		{data.status === 403
			? 'Incident management needs problem:read — sign in as staff.'
			: 'No major incident declaration for ' + data.ref + '.'}
	</div>
{:else}
	<PageHeader
		title={d.ticket_number}
		description={d.ticket_title}
		breadcrumbs={[
			{ label: 'Major incidents', href: '/incidents' },
			{ label: d.ticket_number }
		]}
	>
		{#snippet actions()}
			<span class="badge badge-error">MAJOR</span>
			<span class="badge badge-outline">{d.severity}</span>
			<div class="text-right text-xs opacity-70">
				declared {fmtDateTime(d.declared_at)}{#if d.declared_by_name} by {d.declared_by_name}{/if}
				{#if d.resolved_at}
					<br />resolved {fmtDateTime(d.resolved_at)}
				{:else}
					<br /><span class="badge badge-error badge-sm">ongoing</span>
				{/if}
			</div>
		{/snippet}
	</PageHeader>

	{#if form?.error}
		<div class="alert alert-error mt-3 text-sm" role="alert" aria-live="polite">{form.error}</div>
	{/if}
	{#if form?.ok}
		<div class="alert alert-success mt-3 text-sm" role="status" aria-live="polite">{form.ok}</div>
	{/if}

	<div class="mt-4 grid gap-4 lg:grid-cols-3">
		<div class="card border bg-base-100 shadow-sm lg:col-span-2">
			<div class="card-body">
				<h2 class="card-title text-lg">Comms log</h2>
				{#if d.impact_statement}
					<div class="rounded border-l-4 border-error bg-base-200 p-2 text-sm">
						<strong>Impact:</strong>
						<Markdown source={d.impact_statement} class="inline" />
					</div>
				{/if}
				<ol class="mt-2 divide-y">
					{#each d.comms ?? [] as c (c.id)}
						<li class="flex items-start justify-between gap-2 py-2.5 text-sm">
							<div class="min-w-0 flex-1">
								<span class="badge {kindBadge(c.kind)} badge-sm mr-2 align-middle">{c.kind}</span>
								<div class="mt-1 inline-block align-middle">
									<Markdown source={c.body} />
								</div>
							</div>
							<div class="whitespace-nowrap text-xs opacity-60">
								{#if c.author_name}{c.author_name} · {/if}{fmtDateTime(c.posted_at)}
							</div>
						</li>
					{:else}
						<li class="py-2 text-sm opacity-60">Nothing posted yet — first update within 15 minutes is the norm.</li>
					{/each}
				</ol>
				{#if !d.resolved_at}
					<form
						class="mt-2 flex flex-wrap items-end gap-2"
						method="POST"
						action="?/comms"
						use:enhance={enhanceForm({ reset: true })}
					>
						<input type="hidden" name="csrf" value={data.csrf ?? ''} />
						<label class="form-control">
							<span class="label-text">Audience</span>
							<select class="select select-sm select-bordered" name="kind">
								<option value="stakeholder" selected>stakeholder</option>
								<option value="internal">internal</option>
								<option value="public">public</option>
							</select>
						</label>
						<label class="form-control w-full sm:flex-1">
							<span class="label-text">Update</span>
							<input
								class="input input-sm input-bordered"
								name="body"
								required
								placeholder="Failover completed, mail flowing again."
								value={form && 'body' in form && typeof form.body === 'string' ? form.body : ''}
							/>
						</label>
						<button class="btn btn-sm btn-primary" type="submit">Post</button>
					</form>
				{/if}
			</div>
		</div>

		<div class="space-y-4">
			{#if !d.resolved_at}
				<div class="card border bg-base-100 shadow-sm">
					<div class="card-body">
						<h2 class="card-title text-lg">Resolve</h2>
						<p class="text-sm opacity-60">Service restored? Close out the declaration; the PIR stays open until written.</p>
						<form method="POST" action="?/resolve" use:enhance={enhanceForm()}>
							<input type="hidden" name="csrf" value={data.csrf ?? ''} />
							<button class="btn btn-sm btn-success" type="submit">Mark resolved</button>
						</form>
					</div>
				</div>
			{/if}

			<div class="card border bg-base-100 shadow-sm">
				<div class="card-body">
					<h2 class="card-title text-lg">
						Post-incident review
						<span class="badge badge-sm {d.pir_status === 'complete' ? 'badge-success' : 'badge-warning'}">
							{d.pir_status}
						</span>
					</h2>
					{#if d.pir_status === 'complete'}
						<div class="text-sm">
							<Markdown source={d.pir_notes} />
						</div>
						<p class="mt-1 text-xs opacity-60">
							Completed {fmtDateTime(d.pir_completed_at)}. The commander should file follow-up work as tickets/changes.
						</p>
					{:else}
						<form
							class="space-y-2"
							method="POST"
							action="?/pir"
							use:enhance={enhanceForm({ reset: false })}
						>
							<input type="hidden" name="csrf" value={data.csrf ?? ''} />
							<textarea
								class="textarea textarea-bordered w-full"
								name="notes"
								rows="5"
								required
								placeholder="What happened, what went well, what to change — with follow-up owners."
								value={form && 'notes' in form && typeof form.notes === 'string' ? form.notes : ''}
							></textarea>
							<button class="btn btn-sm btn-primary" type="submit">Complete PIR</button>
						</form>
					{/if}
				</div>
			</div>

			<div class="card border bg-base-100 shadow-sm">
				<div class="card-body text-sm">
					<h2 class="card-title text-lg">Facts</h2>
					<div class="grid grid-cols-[auto_1fr] gap-x-3 gap-y-1">
						<span class="opacity-60">Incident</span>
						<span><a class="link link-primary font-mono" href="/tickets/{d.ticket_number}">{d.ticket_number}</a> ({d.ticket_status})</span>
						<span class="opacity-60">Commander</span><span>{d.commander_name || '—'}</span>
						<span class="opacity-60">Declared by</span><span>{d.declared_by_name || '—'}</span>
					</div>
				</div>
			</div>
		</div>
	</div>
{/if}
