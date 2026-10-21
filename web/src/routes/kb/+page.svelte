<script lang="ts">
	import { enhance } from '$app/forms';
	import { enhanceForm } from '#lib/enhance';
	import type { ActionData, PageData } from './$types';
	import MarkdownEditor from '#lib/components/MarkdownEditor.svelte';
	import PageHeader from '#lib/components/PageHeader.svelte';
	import { kbStateTone } from '#lib/badges';

	interface Props {
		data: PageData;
		form: ActionData;
	}

	let { data, form }: Props = $props();

	// Resolved server-side from the permission list (hasPerm); the API is the real gate.
	const writer = $derived(data.canWrite);

	function preview(body?: string): string {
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
	<title>Knowledge · quikticket</title>
</svelte:head>

<PageHeader
	title="Knowledge base"
	description="Self-service answers — searchable, even without AI."
>
	{#snippet actions()}
		<form class="flex items-center gap-2" method="GET">
			<input class="input input-sm input-bordered" name="q" aria-label="search articles" placeholder="search articles…" value={data.q} />
			<select class="select select-sm select-bordered" name="space">
				<option value="">all spaces</option>
				{#each data.spaces as s (s.id)}
					<option value={s.name} selected={data.space === s.name}>{s.name}</option>
				{/each}
			</select>
			<label class="flex items-center gap-2 text-sm whitespace-nowrap">
				<input type="checkbox" name="semantic" value="true" class="checkbox checkbox-sm" checked={data.semantic} />
				Semantic AI search
			</label>
			<button class="btn btn-sm btn-primary" type="submit">Search</button>
		</form>
	{/snippet}
</PageHeader>

{#if form?.error}
	<div class="alert alert-error mb-4 text-sm">{form.error}</div>
{/if}
{#if form?.created_space}
	<div class="alert alert-success mb-4 text-sm">Space “{form.created_space}” saved.</div>
{/if}
{#if form?.dead_links}
	<div class="alert mb-4 text-sm">
		{#if form.dead_links.length === 0}
			<span>No published articles point at missing configuration items.</span>
		{:else}
			<ul class="list-disc pl-4">
				{#each form.dead_links as row (row.article_id)}
					<li>
						<a class="link link-primary" href="/kb/{row.number}">{row.number}</a>
						{row.title} — {row.dead_ci_refs} missing CI{row.dead_ci_refs === 1 ? '' : 's'}
					</li>
				{/each}
			</ul>
		{/if}
	</div>
{/if}

{#if data.denied}
	<div class="alert alert-warning">Please sign in to read the knowledge base.</div>
{:else}
	<div class="grid gap-6 lg:grid-cols-[1fr_300px]">
		<div class="space-y-3">
			{#each data.articles as a (a.id)}
				{@const blurb = preview(a.body)}
				<div class="card bg-base-100 shadow-sm">
					<div class="card-body py-4 gap-1">
						<div class="flex flex-wrap items-center justify-between gap-2">
							<a class="link link-primary font-semibold" href="/kb/{a.number}">{a.title}</a>
							<div class="flex items-center gap-2 text-xs">
								<span class="badge badge-outline badge-sm">{a.number}</span>
								{#if a.kind === 'known_error'}
									<span class="badge badge-warning badge-sm">known error</span>
								{/if}
								{#if writer && a.state !== 'published'}
									<span class={`badge badge-sm ${kbStateTone(a.state)}`}>{a.state}</span>
								{/if}
							</div>
						</div>
						{#if blurb}
							<p class="line-clamp-2 text-sm opacity-80">{blurb}</p>
						{/if}
						<div class="text-xs opacity-60">
							{a.space_name || '—'} · {a.views} views · {a.helpful_yes}/{a.helpful_yes + a.helpful_no} found helpful
						</div>
					</div>
				</div>
			{:else}
				<div class="alert">
					{data.q ? `Nothing matches “${data.q}”.` : 'No published articles yet.'}
				</div>
			{/each}
			{#if data.total > data.articles.length}
				<p class="text-xs opacity-60">{data.total} matches total, first {data.articles.length} shown.</p>
			{/if}
		</div>

		{#if writer}
			<aside class="space-y-4 lg:sticky lg:top-6 lg:self-start">
				<div class="card bg-base-100 shadow-sm">
					<div class="card-body gap-2">
						<h2 class="card-title text-base">New article</h2>
						<form method="POST" action="?/create" class="space-y-2" use:enhance={enhanceForm()}>
							<select name="space" class="select select-sm select-bordered w-full" required>
								{#each data.spaces as s (s.id)}
									<option value={s.name}>{s.name}</option>
								{:else}
									<option value="">no spaces yet</option>
								{/each}
							</select>
							<input name="title" class="input input-sm input-bordered w-full" aria-label="article title" placeholder="Title" required />
							<MarkdownEditor name="body" rows={8} placeholder="Markdown body…" required />
							<button class="btn btn-primary btn-sm w-full">Create draft</button>
						</form>
					</div>
				</div>
				<div class="card bg-base-100 shadow-sm">
					<div class="card-body gap-2">
						<h2 class="card-title text-base">New space</h2>
						<form method="POST" action="?/space" class="space-y-2" use:enhance={enhanceForm()}>
							<input name="name" class="input input-sm input-bordered w-full" aria-label="space name" placeholder="Name" required />
							<input name="description" class="input input-sm input-bordered w-full" aria-label="space description" placeholder="Description" />
							<label class="flex items-center gap-2 text-sm">
								<input type="checkbox" name="private" class="checkbox checkbox-sm" /> private (staff only)
							</label>
							<button class="btn btn-sm btn-outline w-full">Save space</button>
						</form>
					</div>
				</div>
				<div class="card bg-base-100 shadow-sm">
					<div class="card-body gap-2">
						<h2 class="card-title text-base">Dead links</h2>
						<p class="text-xs opacity-60">Published articles that still name a configuration item which no longer exists.</p>
						<form method="POST" action="?/dead_links" use:enhance={enhanceForm({ reset: false, idempotency: false })}>
							<button class="btn btn-sm btn-outline w-full">Find dead links</button>
						</form>
					</div>
				</div>
			</aside>
		{/if}
	</div>
{/if}
