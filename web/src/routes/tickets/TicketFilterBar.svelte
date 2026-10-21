<script lang="ts">
	import type { WorkflowStatus } from '#lib/types';
	import Icon from '#lib/components/Icon.svelte';

	interface Filters {
		q: string;
		status: string;
		priority: string;
		type: string;
		queue: string;
		queues: { id: string; name: string }[];
		group: string;
		groups: string[];
		assignee: string;
		tag: string;
		category: string;
		sort: string;
		dir: string;
		openOnly: boolean;
	}

	interface Props {
		data: Filters;
		kanban: boolean;
		statuses: WorkflowStatus[];
		types: { name: string; label: string }[];
		priorities: readonly string[];
		filtersActive: boolean;
		clearFiltersHref: string;
		qs: (over: Record<string, string | null>) => string;
		onSaveView: () => void;
	}
	let { data, kanban, statuses, types, priorities, filtersActive, clearFiltersHref, qs, onSaveView }: Props = $props();

	function submitOnChange(e: Event & { currentTarget: HTMLSelectElement }) {
		e.currentTarget.form?.requestSubmit();
	}
</script>

<form class="mb-3 flex flex-wrap items-end gap-2" method="GET">
	{#if !data.openOnly}<input type="hidden" name="view" value="all" />{/if}
	{#if kanban}<input type="hidden" name="board" value="1" />{/if}
	{#if data.tag}<input type="hidden" name="tag" value={data.tag} />{/if}
	{#if data.category}<input type="hidden" name="category" value={data.category} />{/if}
	<input type="hidden" name="dir" value={data.dir} />
	<label class="input input-sm input-bordered w-64">
		<Icon name="search" class="size-4 opacity-60" />
		<input name="q" placeholder="full-text search" value={data.q} class="w-full bg-transparent outline-none" />
	</label>
	<select name="status" class="select select-sm select-bordered w-auto" value={data.status} onchange={submitOnChange} aria-label="status">
		<option value="">Any status</option>
		{#each statuses as s (s.name)}
			<option value={s.name}>{s.label}</option>
		{/each}
		{#if data.status && !statuses.some((s) => s.name === data.status)}
			<option value={data.status}>{data.status.replaceAll('_', ' ')}</option>
		{/if}
	</select>
	<select name="priority" class="select select-sm select-bordered w-auto" value={data.priority} onchange={submitOnChange} aria-label="priority">
		<option value="">Any priority</option>
		{#each priorities as p (p)}<option value={p}>{p}</option>{/each}
	</select>
	<select name="type" class="select select-sm select-bordered w-auto" value={data.type} onchange={submitOnChange} aria-label="type">
		<option value="">Any type</option>
		{#each types as ty (ty.name)}
			<option value={ty.name}>{ty.label}</option>
		{/each}
	</select>
	{#if data.queues.length || data.queue}
		<select name="queue" class="select select-sm select-bordered w-auto" value={data.queue} onchange={submitOnChange} aria-label="queue">
			<option value="">Any queue</option>
			{#each data.queues as qu (qu.id)}
				<option value={qu.name}>{qu.name}</option>
			{/each}
			{#if data.queue && !data.queues.some((qu) => qu.name === data.queue)}
				<option value={data.queue}>{data.queue}</option>
			{/if}
		</select>
	{/if}
	{#if data.groups.length || data.group}
		<select name="group" class="select select-sm select-bordered w-auto" value={data.group} onchange={submitOnChange} aria-label="group">
			<option value="">Any group</option>
			{#each data.groups as g (g)}
				<option value={g}>{g}</option>
			{/each}
			{#if data.group && !data.groups.includes(data.group)}
				<option value={data.group}>{data.group}</option>
			{/if}
		</select>
	{/if}
	<select name="assignee" class="select select-sm select-bordered w-auto" value={data.assignee} onchange={submitOnChange} aria-label="assignee">
		<option value="">All assignees</option>
		<option value="me">Assigned to me</option>
		<option value="none">Unassigned</option>
	</select>
	<select name="sort" class="select select-sm select-bordered w-auto" value={data.sort} onchange={submitOnChange} aria-label="sort by">
		<option value="updated_at">Sort: updated</option>
		<option value="created_at">Sort: created</option>
		<option value="priority">Sort: priority</option>
		<option value="number">Sort: number</option>
	</select>
	<a
		class="btn btn-sm btn-ghost btn-square"
		href={qs({ dir: data.dir === 'desc' ? 'asc' : 'desc' })}
		title={data.dir === 'desc' ? 'descending; switch to ascending' : 'ascending; switch to descending'}
		aria-label="toggle sort direction">{data.dir === 'desc' ? '↓' : '↑'}</a
	>
	<button class="btn btn-sm btn-neutral">Apply</button>
	<button class="btn btn-sm btn-ghost" type="button" onclick={onSaveView} title="save these filters as a named view">
		Save view
	</button>
	{#if filtersActive}
		<a class="btn btn-sm btn-ghost" href={clearFiltersHref}>
			<Icon name="x" class="size-4" />
			Clear filters
		</a>
	{/if}
</form>

{#if data.tag || data.category}
	<div class="mb-3 flex flex-wrap items-center gap-2 text-sm">
		<span class="text-xs uppercase opacity-50">filtered by:</span>
		{#if data.tag}
			<a class="badge badge-primary badge-outline gap-1" href={qs({ tag: null })} aria-label="Remove tag filter {data.tag}">
				#{data.tag}
				<Icon name="x" class="size-3" />
			</a>
		{/if}
		{#if data.category}
			<a
				class="badge badge-primary badge-outline gap-1"
				href={qs({ category: null })}
				aria-label="Remove category filter {data.category}"
			>
				category: {data.category}
				<Icon name="x" class="size-3" />
			</a>
		{/if}
	</div>
{/if}
