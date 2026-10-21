<script lang="ts">
	import { enhance } from '$app/forms';
	import { enhanceForm } from '#lib/enhance';
	import { untrack } from 'svelte';
	import PageHeader from '#lib/components/PageHeader.svelte';
	import type { ActionData, PageData } from './$types';
	import { priorityBadgeClass, ticketStatusTone } from '#lib/badges';
	import { daysAgo } from '#lib/time';

	interface Props {
		data: PageData;
		form: ActionData;
	}
	let { data, form: actionForm }: Props = $props();

	/** actionFail types its extra values loosely, so name the fields this page reads back. */
	type FormResult = {
		error?: string;
		open_error?: string;
		decision_error?: string;
		r_error?: string;
		affected_error?: string;
		affected_incident?: string;
		outcome?: string;
		subject?: string;
		comment?: string;
		decision?: string;
		rated?: number;
		ticketId?: string;
	};
	const form = $derived(actionForm as FormResult | null | undefined);

	const user = $derived(data.user);

	// The request form is always reachable; a search just pre-fills it.
	let openRequest = $state(false);
	$effect(() => {
		if (form?.open_error) untrack(() => (openRequest = true));
	});
	function decisionComment(subject: string, decision: 'approve' | 'reject'): string {
		return form?.subject === subject && form?.decision === decision && typeof form.comment === 'string' ? form.comment : '';
	}

	// null means "show the current search query". A string means the requester
	// edited the title (or a solved article cleared it). Falling back to data.q
	// keeps the title filled on the same render as the search results.
	let titleOverride = $state<string | null>(null);
	let draftBody = $state('');
	let solved = $state(false);
	let syncedQ = $state<string | null>(null);
	const draftTitle = $derived(solved ? '' : (titleOverride ?? data.q));

	$effect(() => {
		const q = data.q;
		if (q === syncedQ) return;
		untrack(() => {
			syncedQ = q;
			titleOverride = null;
			draftBody = '';
			solved = false;
		});
	});

	const feedback = $derived(
		typeof form?.rated === 'number' ? { score: form.rated, ticketId: String(form.ticketId ?? '') } : null
	);

	function refOf(subject: string): { href: string; ref: string } | null {
		const m = /^(ORD|CHG|INC|PRB|RIT|REQ)-\d+/.exec(subject);
		if (!m) return null;
		const area = m[1] === 'ORD' ? 'orders' : m[1] === 'CHG' ? 'changes' : 'tickets';
		return { href: `/${area}/${m[0]}`, ref: m[0] };
	}
	function decidable(subject: string): string {
		const m = /^(ORD|CHG)-\d+/.exec(subject);
		return m ? m[0] : '';
	}
	function rateable(statusCategory?: string) {
		return statusCategory === 'resolved' || statusCategory === 'closed' || statusCategory === 'canceled';
	}
	function scored(t: { id: string; number: string }): number | null {
		if (!feedback) return null;
		if (feedback.ticketId === t.id || feedback.ticketId === t.number) return feedback.score;
		return null;
	}
	function markSolved() {
		solved = true;
		titleOverride = '';
		draftBody = '';
	}
	function blurb(body?: string): string {
		if (!body) return '';
		return body
			.replace(/```[\s\S]*?```/g, ' ')
			.replace(/\[([^\]]+)\]\([^)]*\)/g, '$1')
			.replace(/[#>*_`~]/g, '')
			.replace(/\s+/g, ' ')
			.trim();
	}
</script>

<svelte:head>
	<title>Help desk · quikticket</title>
</svelte:head>

{#if (data.portalStatus?.incidents?.length ?? 0) > 0 || (data.portalStatus?.services ?? []).some((s) => s.health_status !== 'operational')}
	<div class="alert alert-warning shadow-sm mb-6 flex-col items-stretch gap-3" data-testid="portal-status-banner">
		<div class="flex flex-wrap items-center justify-between gap-2">
			<div class="font-semibold text-sm">
				Active Service Advisory — check whether your issue is already being worked before opening a new request
			</div>
		</div>
		{#if form?.affected_error}
			<div class="alert alert-error alert-sm" role="alert">{form.affected_error}</div>
		{/if}
		{#if (data.portalStatus?.services ?? []).some((s) => s.health_status !== 'operational')}
			<div class="flex flex-wrap gap-2">
				{#each (data.portalStatus?.services ?? []).filter((s) => s.health_status !== 'operational') as svc (svc.id)}
					<div class="badge badge-outline gap-1.5 py-3 px-3">
						<span class="font-medium">{svc.name}</span>
						<span class="badge badge-xs {svc.health_status === 'major_outage' ? 'badge-error' : 'badge-warning'}">{svc.health_status}</span>
						{#if svc.status_note}
							<span class="opacity-75 text-xs">· {svc.status_note}</span>
						{/if}
					</div>
				{/each}
			</div>
		{/if}
		{#if (data.portalStatus?.incidents?.length ?? 0) > 0}
			<ul class="space-y-2">
				{#each data.portalStatus.incidents as inc (inc.ticket_id)}
					<li class="rounded-lg bg-base-100/80 p-3 flex flex-wrap items-center justify-between gap-3">
						<div>
							<div class="flex flex-wrap items-center gap-2">
								<span class="badge badge-error badge-xs uppercase">{inc.severity}</span>
								<span class="font-mono text-xs opacity-70">{inc.ticket_number}</span>
								<span class="font-medium text-sm">{inc.ticket_title}</span>
							</div>
							{#if inc.impact_statement}
								<p class="text-xs opacity-75 mt-1">{inc.impact_statement}</p>
							{/if}
						</div>
						<form method="POST" action="?/affected" use:enhance={enhanceForm()}>
							<input type="hidden" name="incident" value={inc.ticket_number} />
							{#if inc.viewer_affected || form?.affected_incident === inc.ticket_number}
								<span class="badge badge-success badge-sm">✓ Subscribed ({inc.affected_count} affected)</span>
							{:else}
								<button class="btn btn-xs btn-neutral" data-testid="incident-affected-btn">
									I'm affected too (+1 · {inc.affected_count})
								</button>
							{/if}
						</form>
					</li>
				{/each}
			</ul>
		{/if}
	</div>
{/if}

	<!-- plain card, not daisyUI .hero: hero stacks bare children in one grid cell,
	     which made the tagline float over the search button and eat its clicks -->
<div class="bg-base-100 rounded-box shadow-sm p-8 mb-6 text-center">
	<PageHeader
		title={`Hi ${user?.name ?? user?.email ?? 'there'} — how can we help?`}
		description="Most problems have a written answer already. Try that first."
	/>
	<form method="GET" class="mt-4 flex max-w-xl mx-auto gap-2">
		<input name="q" value={data.q} placeholder="describe your problem…" aria-label="Describe your problem" class="input input-bordered w-full" />
		<button class="btn btn-primary">Search</button>
	</form>
</div>

{#if data.q}
	<div class="grid gap-4 lg:grid-cols-2 mb-6">
		<div class="space-y-4">
			<div class="card bg-base-100 shadow-sm p-5">
				<h2 class="font-semibold mb-3">Knowledge base hits for “{data.q}”</h2>
				{#if solved}
					<div class="alert alert-success alert-sm mb-3">
						Glad that helped. The request form is cleared — no ticket needed.
					</div>
				{/if}
				{#if data.suggestions.length > 0}
					<ul class="space-y-3">
						{#each data.suggestions as a (a.number)}
							<li class="rounded-lg border border-base-200 p-3">
								<div class="flex flex-wrap items-center gap-2">
									<a class="link font-medium" href="/kb/{a.number}">{a.title}</a>
									<span class="badge badge-ghost badge-xs">{a.number}</span>
								</div>
								{#if blurb(a.body)}
									<p class="mt-1 line-clamp-2 text-sm opacity-70">{blurb(a.body)}</p>
								{/if}
								<div class="mt-2 flex flex-wrap gap-2">
									<a class="btn btn-ghost btn-xs" href="/kb/{a.number}">Read article →</a>
									<button type="button" class="btn btn-outline btn-xs" onclick={markSolved}>
										✓ This solved my issue
									</button>
								</div>
							</li>
						{/each}
					</ul>
				{:else}
					<p class="opacity-60 text-sm">Nothing found — opening a ticket is the right move.</p>
				{/if}
			</div>
			{#if data.catalogMatches.length > 0}
				<div class="card bg-base-100 shadow-sm p-5">
					<h2 class="font-semibold mb-3">Service Catalog</h2>
					<ul class="space-y-2">
						{#each data.catalogMatches as item (item.id)}
							<li class="flex flex-wrap items-center justify-between gap-2 text-sm">
								<span>
									<span class="font-medium">{item.name}</span>
									{#if item.category_name}
										<span class="badge badge-ghost badge-xs ml-1">{item.category_name}</span>
									{/if}
									{#if item.description}
										<span class="mt-0.5 block text-xs opacity-60">{item.description}</span>
									{/if}
								</span>
								<a class="btn btn-ghost btn-xs" href="/catalog">Order in Catalog →</a>
							</li>
						{/each}
					</ul>
				</div>
			{/if}
		</div>
		<div class="card bg-base-100 shadow-sm p-5">
			<h2 class="font-semibold mb-3">Need a person? Open a request</h2>
			{@render requestForm()}
		</div>
	</div>
{:else}
	<div class="card bg-base-100 shadow-sm p-5 mb-6" data-testid="portal-open-request">
		<div class="flex flex-wrap items-center justify-between gap-2">
			<h2 class="font-semibold">Still need help? Open a request</h2>
			<button type="button" class="btn btn-sm {openRequest ? 'btn-ghost' : 'btn-outline'}" aria-expanded={openRequest}
				aria-controls="portal-request-form" onclick={() => (openRequest = !openRequest)}>
				{openRequest ? 'Hide form' : 'Open a request'}
			</button>
		</div>
		{#if openRequest}
			<div id="portal-request-form" class="mt-3">{@render requestForm()}</div>
		{/if}
	</div>
{/if}

{#snippet requestForm()}
	{#if form?.open_error}<div class="alert alert-error alert-sm mb-2">{form.open_error}</div>{/if}
	<form method="POST" action="?/open" use:enhance={enhanceForm()}>
		<input
			name="title"
			class="input input-bordered w-full"
			required
			aria-label="Request title"
			placeholder="What do you need help with?"
			value={draftTitle}
			oninput={(e) => {
				solved = false;
				titleOverride = (e.target as HTMLInputElement).value;
			}}
		/>
		<textarea name="description" class="textarea textarea-bordered w-full mt-2" bind:value={draftBody}
			aria-label="Request details" placeholder="Add detail if you like (optional)"></textarea>
		<button class="btn btn-primary btn-sm mt-3">Create request</button>
		<a class="btn btn-ghost btn-sm mt-3" href="/catalog">…or browse the service catalog</a>
	</form>
{/snippet}

{#if data.approvals.length > 0}
	<div class="card bg-base-100 shadow-sm p-5 mb-6">
		<h2 class="font-semibold mb-2">Approval inbox <span class="badge badge-primary badge-sm">{data.approvals.length}</span></h2>
		{#if form?.outcome}
			<div class="alert alert-success alert-sm mb-2">{form.outcome}</div>
		{/if}
		{#if form?.decision_error}
			<div class="alert alert-error alert-sm mb-2">{form.decision_error}</div>
		{/if}
		<ul class="space-y-2">
			{#each data.approvals as ap (ap.step_id)}
				{@const linked = refOf(ap.subject)}
				{@const subject = decidable(ap.subject)}
				<li class="flex flex-wrap items-center gap-2 text-sm">
					{#if linked}
						<a class="link font-mono" href={linked.href}>{linked.ref}</a>
					{/if}
					<span class="flex-1 truncate">{ap.subject.replace(/^(\S+)\s*:\s*/, '')}</span>
					{#if ap.escalated}<span class="badge badge-warning badge-xs">escalated</span>{/if}
					<span class="opacity-60">due {new Date(ap.due_at).toLocaleDateString()}</span>
					{#if subject}
						<form class="flex items-center gap-1" method="POST" action="?/approve" use:enhance={enhanceForm()}>
							<input type="hidden" name="subject" value={subject} />
							<input
								class="input input-sm input-bordered w-36"
								name="comment"
								placeholder="note (optional)"
								aria-label="Approval note for {subject}"
								value={decisionComment(subject, 'approve')}
							/>
							<button class="btn btn-sm btn-success" type="submit">Approve</button>
						</form>
						<form class="flex items-center gap-1" method="POST" action="?/reject" use:enhance={enhanceForm()}>
							<input type="hidden" name="subject" value={subject} />
							<input
								class="input input-sm input-bordered w-44"
								name="comment"
								placeholder="Reason for rejection (optional)"
								aria-label="Reason for rejecting {subject}"
								value={decisionComment(subject, 'reject')}
							/>
							<button class="btn btn-sm btn-error btn-outline" type="submit">Reject</button>
						</form>
					{:else if linked}
						<a class="btn btn-ghost btn-xs" href={linked.href}>Open</a>
					{/if}
				</li>
			{/each}
		</ul>
	</div>
{/if}

<div class="card bg-base-100 shadow-sm p-5">
	<h2 class="font-semibold mb-3">My requests</h2>
	{#if feedback}
		<div class="alert alert-success alert-sm mb-2">Thanks for your feedback!</div>
	{/if}
	{#if form?.r_error}<div class="alert alert-warning alert-sm mb-2">{form.r_error}</div>{/if}
	{#if data.queueBroken}
		<div class="alert alert-error alert-sm">Requests are unreachable right now.</div>
	{:else if data.mine.length === 0}
		<p class="opacity-60 text-sm">Nothing opened yet. Search above to get started.</p>
	{:else}
		<div class="overflow-x-auto">
			<table class="table table-sm">
				<thead>
					<tr><th>Number</th><th>Title</th><th>Status</th><th>Priority</th><th>Updated</th><th>Rate us</th></tr>
				</thead>
				<tbody>
					{#each data.mine as t (t.id)}
						{@const stars = scored(t)}
						<tr class="hover">
							<td class="font-mono"><a class="link link-hover" href="/tickets/{t.number}">{t.number}</a></td>
							<td class="max-w-md truncate"><a class="link link-hover" href="/tickets/{t.number}">{t.title}</a></td>
							<td><span class="badge badge-outline badge-sm {ticketStatusTone(t.status_category)}">{t.status.replaceAll('_', ' ')}</span></td>
							<td><span class={priorityBadgeClass(t.priority)}>{t.priority}</span></td>
							<td class="opacity-70">{daysAgo(t.updated_at ?? t.created_at)}</td>
							<td>
								{#if rateable(t.status_category)}
									<form method="POST" action="?/rate" use:enhance={enhanceForm()} class="flex items-center gap-1">
										<input type="hidden" name="ticket" value={t.number} />
										<input type="hidden" name="id" value={t.id} />
										{#each [1, 2, 3, 4, 5] as s (s)}
											<button
												name="score"
												value={s}
												class="btn btn-xs {stars != null && s <= stars ? 'btn-warning' : 'btn-ghost'}"
												title="rate {s}/5"
												aria-label="Rate {s} out of 5 stars"
											>★</button>
										{/each}
									</form>
								{:else}
									<span class="opacity-40 text-xs">—</span>
								{/if}
							</td>
						</tr>
					{/each}
				</tbody>
			</table>
		</div>
	{/if}
</div>
