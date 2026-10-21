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

	const p = $derived(data.problem);

	const next: Record<string, string[]> = {
		new: ['assess', 'closed'],
		assess: ['investigate', 'new', 'closed'],
		investigate: ['fix', 'assess', 'closed'],
		fix: ['known_error', 'investigate', 'closed'],
		known_error: ['closed', 'fix'],
		closed: []
	};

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
			default:
				return 'badge-success';
		}
	}

	const fishboneCats = $derived(p ? Object.keys(p.fishbone ?? {}) : []);

	const savedTitle = $derived(
		form && 'title' in form && typeof form.title === 'string' ? form.title : p?.title ?? ''
	);
	const savedCause = $derived(
		form && 'cause' in form && typeof form.cause === 'string' ? form.cause : p?.cause ?? ''
	);
	const savedDetection = $derived(
		form && 'detection_method' in form && typeof form.detection_method === 'string'
			? form.detection_method
			: p?.detection_method ?? ''
	);
	const savedWorkaround = $derived(
		form && 'workaround' in form && typeof form.workaround === 'string'
			? form.workaround
			: p?.workaround ?? ''
	);
	const savedChangeRef = $derived(
		form && 'change_ref' in form && typeof form.change_ref === 'string'
			? form.change_ref
			: p?.change_ref ?? ''
	);
</script>

<svelte:head>
	<title>quikticket — {p?.number ?? 'Problem'}</title>
</svelte:head>

{#if !p}
	<div class="alert alert-warning mt-4" role="alert">
		{data.status === 403
			? 'Problem management needs problem:read — sign in as staff.'
			: `Problem ${data.number} was not found.`}
	</div>
{:else}
	<PageHeader
		title={p.number}
		description={p.title}
		breadcrumbs={[
			{ label: 'Problems', href: '/problems' },
			{ label: p.number }
		]}
	>
		{#snippet actions()}
			<span class="badge {statusBadge(p.status)}">{p.status}</span>
			<span class="badge badge-outline">{p.severity}</span>
		{/snippet}
	</PageHeader>

	{#if form?.error}
		<div class="alert alert-error mt-3 text-sm" role="alert" aria-live="polite">{form.error}</div>
	{/if}
	{#if form?.ok}
		<div class="alert alert-success mt-3 text-sm" role="status" aria-live="polite">{form.ok}</div>
	{/if}

	<div class="mt-4 grid gap-4 lg:grid-cols-3">
		<div class="space-y-4 lg:col-span-2">
			<!-- RCA evidence -->
			<div class="card border bg-base-100 shadow-sm">
				<div class="card-body">
					<h2 class="card-title text-lg">Root-cause analysis</h2>
					<div class="grid gap-3 sm:grid-cols-2">
						<div>
							<div class="label-text font-semibold">Detection</div>
							<div class="text-sm mt-0.5">
								{#if p.detection_method}
									<Markdown source={p.detection_method} />
								{:else}
									<span>—</span>
								{/if}
							</div>
						</div>
						<div>
							<div class="label-text font-semibold">Root cause &amp; workaround</div>
							{#if p.cause}
								<div class="text-sm mt-0.5">
									<Markdown source={p.cause} />
								</div>
							{:else}
								<p class="text-sm italic opacity-60 mt-0.5">unknown</p>
							{/if}
							{#if p.workaround}
								<div class="text-sm mt-2 border-t border-base-200 pt-1">
									<span class="text-xs font-semibold opacity-70">Workaround:</span>
									<Markdown source={p.workaround} />
								</div>
							{/if}
						</div>
					</div>

					<h3 class="mt-3 font-semibold">5 whys</h3>
					<ol class="list-decimal ml-5 text-sm">
						{#each p.five_whys as w, i (i)}
							<li class="py-1">
								{w.question}
								<div class="opacity-70">→ {w.answer}</div>
							</li>
						{:else}
							<li class="list-none opacity-60">No whys recorded yet.</li>
						{/each}
					</ol>
					<form
						class="mt-2 flex flex-wrap items-end gap-2"
						method="POST"
						action="?/addwhy"
						use:enhance={enhanceForm({ reset: true })}
					>
						<input type="hidden" name="csrf" value={data.csrf ?? ''} />
						<label class="form-control w-full sm:w-1/2">
							<span class="label-text">Why? (question {p.five_whys.length + 1})</span>
							<input
								class="input input-sm input-bordered"
								name="question"
								required
								value={form && 'question' in form && typeof form.question === 'string' ? form.question : ''}
							/>
						</label>
						<label class="form-control w-full sm:w-1/3">
							<span class="label-text">Because…</span>
							<input
								class="input input-sm input-bordered"
								name="answer"
								required
								value={form && 'answer' in form && typeof form.answer === 'string' ? form.answer : ''}
							/>
						</label>
						<button class="btn btn-sm btn-primary" type="submit">Add why</button>
					</form>

					<h3 class="mt-5 font-semibold">Fishbone</h3>
					{#if fishboneCats.length > 0}
						<div class="grid gap-2 sm:grid-cols-3">
							{#each fishboneCats as cat (cat)}
								<div class="rounded border p-2 text-sm">
									<div class="font-semibold">{cat}</div>
									<ul class="ml-4 list-disc">
										{#each p.fishbone[cat] as cause, i (i + ':' + cause)}
											<li>{cause}</li>
										{/each}
									</ul>
								</div>
							{/each}
						</div>
					{:else}
						<p class="text-sm opacity-60">No fishbone categories yet.</p>
					{/if}
					<form
						class="mt-2 flex flex-wrap items-end gap-2"
						method="POST"
						action="?/addcause"
						use:enhance={enhanceForm({ reset: true })}
					>
						<input type="hidden" name="csrf" value={data.csrf ?? ''} />
						<label class="form-control w-40">
							<span class="label-text">Category</span>
							<input
								class="input input-sm input-bordered"
								name="category"
								required
								placeholder="people"
								list="fishbone-cats"
								value={form && 'category' in form && typeof form.category === 'string' ? form.category : ''}
							/>
							<datalist id="fishbone-cats">
								{#each ['people', 'process', 'technology', 'environment', 'policy', 'metrics'] as c (c)}
									<option value={c}></option>
								{/each}
							</datalist>
						</label>
						<label class="form-control w-64">
							<span class="label-text">Cause</span>
							<input
								class="input input-sm input-bordered"
								name="cause"
								required
								value={form && 'fishbone_cause' in form && typeof form.fishbone_cause === 'string' ? form.fishbone_cause : ''}
							/>
						</label>
						<button class="btn btn-sm btn-primary" type="submit">Add cause</button>
					</form>
				</div>
			</div>

			<!-- Linked tickets -->
			<div class="card border bg-base-100 shadow-sm">
				<div class="card-body">
					<h2 class="card-title text-lg">Linked tickets ({p.linked_tickets?.length ?? 0})</h2>
					<ul class="divide-y text-sm">
						{#each p.linked_tickets ?? [] as t (t.id)}
							<li class="flex items-center justify-between gap-2 py-1">
								<span>
									<a class="link link-primary font-medium" href="/tickets/{t.number}">{t.number}</a>
									<span class="opacity-60">— {t.title}</span>
									<span class="badge badge-ghost badge-sm ml-1">{t.status}</span>
								</span>
								<form method="POST" action="?/unlink" use:enhance={enhanceForm()}>
									<input type="hidden" name="csrf" value={data.csrf ?? ''} />
									<input type="hidden" name="ticket" value={t.number} />
									<button class="btn btn-xs btn-ghost" type="submit">unlink</button>
								</form>
							</li>
						{:else}
							<li class="py-1 opacity-60">Nothing linked — incidents usually cluster onto one problem.</li>
						{/each}
					</ul>
					<form
						class="mt-2 flex items-end gap-2"
						method="POST"
						action="?/link"
						use:enhance={enhanceForm({ reset: true })}
					>
						<input type="hidden" name="csrf" value={data.csrf ?? ''} />
						<label class="form-control w-48">
							<span class="label-text">Ticket (INC-… or id)</span>
							<input
								class="input input-sm input-bordered"
								name="ticket"
								required
								value={form && 'ticket' in form && typeof form.ticket === 'string' ? form.ticket : ''}
							/>
						</label>
						<button class="btn btn-sm btn-primary" type="submit">Link</button>
					</form>
				</div>
			</div>
		</div>

		<div class="space-y-4">
			<!-- State machine -->
			<div class="card border bg-base-100 shadow-sm">
				<div class="card-body">
					<h2 class="card-title text-lg">Move state</h2>
					{#if next[p.status]?.length > 0}
						<div class="flex flex-wrap gap-2">
							{#each next[p.status] as to (to)}
								<form method="POST" action="?/transition" use:enhance={enhanceForm()}>
									<input type="hidden" name="csrf" value={data.csrf ?? ''} />
									<input type="hidden" name="to" value={to} />
									<button class="btn btn-sm {to === 'closed' ? 'btn-success' : 'btn-primary'}" type="submit">
										→ {to.replaceAll('_', ' ')}
									</button>
								</form>
							{/each}
						</div>
						<p class="mt-2 text-xs opacity-60">
							fix and closed need the cause documented; known_error needs the KB article below attached.
						</p>
					{:else}
						<p class="text-sm opacity-60">Closed — nothing left to move.</p>
					{/if}
				</div>
			</div>

			<!-- Known error -->
			<div class="card border bg-base-100 shadow-sm">
				<div class="card-body">
					<h2 class="card-title text-lg">Known error</h2>
					{#if data.knownErr}
						<p class="text-sm">
							<a class="link link-primary font-medium" href="/kb/{data.knownErr.number}">
								{data.knownErr.number}
							</a>
							— {data.knownErr.title}
							<span class="badge badge-warning badge-sm ml-1">{data.knownErr.kind}</span>
						</p>
					{:else}
						<p class="text-sm opacity-60">No article attached. Point this problem at a KB article — it gets promoted to <code>known_error</code> kind.</p>
						<form
							class="mt-2 flex items-end gap-2"
							method="POST"
							action="?/knownerror"
							use:enhance={enhanceForm({ reset: true })}
						>
							<input type="hidden" name="csrf" value={data.csrf ?? ''} />
							<label class="form-control w-36">
								<span class="label-text">Article (KB-… or id)</span>
								<input
									class="input input-sm input-bordered"
									name="article"
									required
									value={form && 'article' in form && typeof form.article === 'string' ? form.article : ''}
								/>
							</label>
							<button class="btn btn-sm btn-primary" type="submit">Attach</button>
						</form>
					{/if}
				</div>
			</div>

			<!-- Facts -->
			<div class="card border bg-base-100 shadow-sm">
				<div class="card-body text-sm">
					<h2 class="card-title text-lg">Details</h2>
					<div class="grid grid-cols-[auto_1fr] gap-x-3 gap-y-1">
						<span class="opacity-60">Owner</span><span>{p.owner_name || '—'}</span>
						<span class="opacity-60">Opened by</span><span>{p.created_by_name || '—'}</span>
						<span class="opacity-60">Opened</span><span>{fmtDateTime(p.created_at)}</span>
						<span class="opacity-60">Closed</span><span>{fmtDateTime(p.closed_at)}</span>
						<span class="opacity-60">Change ref</span><span>{p.change_ref || '—'}</span>
					</div>
					<details class="mt-3" open={!!(form && ('cause' in form || 'workaround' in form))}>
						<summary class="cursor-pointer text-xs opacity-70">Edit fields</summary>
						<form
							class="mt-2 space-y-2"
							method="POST"
							action="?/update"
							use:enhance={enhanceForm({ reset: false })}
						>
							<input type="hidden" name="csrf" value={data.csrf ?? ''} />
							<input class="input input-sm input-bordered w-full" name="title" value={savedTitle} />
							<textarea
								class="textarea textarea-bordered w-full"
								name="cause"
								rows="2"
								aria-label="Root cause"
								placeholder="root cause (Markdown supported)"
								value={savedCause}
							></textarea>
							<textarea
								class="textarea textarea-bordered w-full"
								name="workaround"
								rows="2"
								aria-label="Workaround"
								placeholder="workaround while the fix is pending (Markdown supported)"
								value={savedWorkaround}
							></textarea>
							<input
								class="input input-sm input-bordered w-full"
								name="detection_method"
								value={savedDetection}
								placeholder="how was it detected?"
							/>
							<input
								class="input input-sm input-bordered w-full"
								name="change_ref"
								value={savedChangeRef}
								placeholder="CHG-… that fixed it"
							/>
							<button class="btn btn-sm btn-primary" type="submit">Save</button>
						</form>
					</details>
				</div>
			</div>
		</div>
	</div>
{/if}
