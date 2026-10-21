<script lang="ts">
	import { enhance } from '$app/forms';
	import { enhanceForm } from '#lib/enhance';
	import Markdown from '#lib/components/Markdown.svelte';
	import MarkdownEditor from '#lib/components/MarkdownEditor.svelte';
	import PageHeader from '#lib/components/PageHeader.svelte';
	import type { ActionData, PageData } from './$types';
	import { fmtDateTime } from '#lib/time';
	import { kbStateTone } from '#lib/badges';

	interface Props {
		data: PageData;
		form: ActionData;
	}

	let { data, form }: Props = $props();

	const art = $derived(data.article);
	// Resolved server-side from the permission list (hasPerm); the API is the real gate.
	const writer = $derived(data.canWrite);
	const canPublish = $derived(data.canPublish);

	// Seeded from the loaded article so the editor is filled on first paint.
	// The effect below picks up a new version after save.
	// svelte-ignore state_referenced_locally
	let bodyText = $state(data.article?.body ?? '');
	// svelte-ignore state_referenced_locally
	let loadedKey = $state(data.article ? `${data.article.id}:${data.article.version}` : '');
	$effect(() => {
		const a = data.article;
		const key = a ? `${a.id}:${a.version}` : '';
		if (key !== loadedKey) {
			bodyText = a?.body ?? '';
			loadedKey = key;
		}
	});

</script>

<svelte:head>
	<title>{art ? art.title : data.ref} · quikticket</title>
</svelte:head>

{#if form?.error}
	<div class="alert alert-error mb-4 text-sm">{form.error}</div>
{:else if form?.outcome}
	<div class="alert alert-success mb-4 text-sm">{form.outcome}</div>
{/if}

{#if !art}
	<div class="alert alert-warning">
		{data.status === 404 ? `Article ${data.ref} is not published (or does not exist).` : `Could not load ${data.ref}.`}
		<a class="link" href="/kb">Back to the knowledge base</a>
	</div>
{:else}
	<PageHeader
		title={art.title}
		breadcrumbs={[{ label: 'Knowledge Base', href: '/kb' }, { label: art.number }]}
	>
		{#snippet actions()}
			<span class="badge badge-outline">{art.number}</span>
			{#if writer || art.state === 'published'}
				<span class={`badge ${kbStateTone(art.state)}`}>{art.state}</span>
			{/if}
			<span class="text-sm opacity-60">v{art.version} · {art.space_name} · {art.views} views</span>
		{/snippet}
	</PageHeader>

	<div class="grid gap-4 lg:grid-cols-[1fr_300px]">
		<article class="card bg-base-100 shadow-sm">
			<div class="card-body">
				<Markdown source={art.body || '_(empty)_'} />

				<div class="mt-4 flex flex-wrap items-center gap-2 border-t border-base-200 pt-4 text-sm">
					<span class="opacity-60">Was this helpful?</span>
					<form method="POST" action="?/vote" use:enhance={enhanceForm()}>
						<button class="btn btn-sm btn-outline" name="helpful" value="yes">👍 Yes ({art.helpful_yes})</button>
					</form>
					<form method="POST" action="?/vote" use:enhance={enhanceForm()}>
						<button class="btn btn-sm btn-outline" name="helpful" value="no">👎 No ({art.helpful_no})</button>
					</form>
				</div>

				{#if writer && art.state !== 'archived'}
					<div class="mt-4 border-t border-base-200 pt-4">
						<h2 class="mb-2 text-sm font-semibold">Edit article</h2>
						<p class="mb-2 text-xs opacity-60">Saving keeps this article {art.state}.</p>
						<form method="POST" action="?/update" class="space-y-2" use:enhance={enhanceForm({ reset: false })}>
							<input class="input input-sm input-bordered w-full" name="title" value={art.title} required />
							<MarkdownEditor name="body" bind:value={bodyText} rows={12} required />
							<input class="input input-sm input-bordered w-full" name="change_note" placeholder="What changed? (kept in history)" />
							<button class="btn btn-sm btn-primary">Save version</button>
						</form>
					</div>
				{/if}
			</div>
		</article>

		<aside class="space-y-4 lg:sticky lg:top-6 lg:self-start">
			{#if writer}
				<div class="card bg-base-100 shadow-sm">
					<div class="card-body gap-2">
						<h2 class="card-title text-base">Review workflow</h2>
						{#if art.state === 'draft'}
							<form method="POST" action="?/in_review" use:enhance={enhanceForm()}>
								<button class="btn btn-sm btn-primary w-full">Submit for review</button>
							</form>
						{:else if art.state === 'in_review' && canPublish}
							<form method="POST" action="?/approve" use:enhance={enhanceForm()}>
								<button class="btn btn-sm btn-success w-full">Approve</button>
							</form>
							<form method="POST" action="?/draft" use:enhance={enhanceForm()}>
								<button class="btn btn-sm btn-ghost w-full">Send back to draft</button>
							</form>
						{:else if art.state === 'approved' && canPublish}
							<form method="POST" action="?/publish" use:enhance={enhanceForm()}>
								<button class="btn btn-sm btn-success w-full">Publish</button>
							</form>
							<form method="POST" action="?/draft" use:enhance={enhanceForm()}>
								<button class="btn btn-sm btn-ghost w-full">Back to draft</button>
							</form>
						{:else if art.state === 'published'}
							{#if canPublish}
								<form method="POST" action="?/archive" use:enhance={enhanceForm()}>
									<button class="btn btn-sm btn-ghost w-full">Archive</button>
								</form>
								<form method="POST" action="?/draft" use:enhance={enhanceForm()}>
									<button class="btn btn-sm btn-ghost w-full">Rework (back to draft)</button>
								</form>
							{:else}
								<p class="text-xs opacity-60">Published {fmtDateTime(art.published_at)}.</p>
							{/if}
						{:else if art.state === 'archived' && canPublish}
							<form method="POST" action="?/draft" use:enhance={enhanceForm()}>
								<button class="btn btn-sm btn-ghost w-full">Restore to draft</button>
							</form>
						{/if}
						{#if art.state === 'in_review' && !canPublish}
							<p class="text-xs opacity-60">Waiting on a reviewer (kb:publish).</p>
						{/if}
					</div>
				</div>
			{/if}

			<div class="card bg-base-100 shadow-sm">
				<div class="card-body gap-2">
					<h2 class="card-title text-base">History</h2>
					<ul class="space-y-2 text-xs">
						{#each data.versions as v (v.version)}
							<li class="border-l-2 border-base-300 pl-2">
								<span class="font-semibold">v{v.version}</span> — {v.title}
								<div class="opacity-60">
									{v.changed_by || 'system'} · {fmtDateTime(v.created_at)}
									{#if v.change_note} · {v.change_note}{/if}
								</div>
							</li>
						{:else}
							<li class="opacity-60">No history yet.</li>
						{/each}
					</ul>
					{#if art.ticket_types.length}
						<p class="text-xs opacity-60">Ticket types: {art.ticket_types.join(', ')}</p>
					{/if}
					{#if art.review_due}
						<p class="text-xs text-warning">Review due {art.review_due}</p>
					{/if}
				</div>
			</div>
		</aside>
	</div>
{/if}
