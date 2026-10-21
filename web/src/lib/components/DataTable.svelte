<script lang="ts">
	import type { ComponentProps, Snippet } from 'svelte';
	import Icon from './Icon.svelte';

	interface Props {
		/** The <thead>/<tbody> markup. */
		children: Snippet;
		/** Optional toolbar above the table (filters, bulk actions). */
		toolbar?: Snippet;
		/** Show the empty state instead of the table. */
		empty?: boolean;
		emptyIcon?: ComponentProps<typeof Icon>['name'];
		emptyMessage?: string;
		/** Rendered under the message when filters are active. */
		clearHref?: string;
		onClear?: () => void;
		clearLabel?: string;
		/** Extra content in the empty state (e.g. a "New ticket" CTA). */
		emptyActions?: Snippet;
		density?: 'compact' | 'comfortable';
		/** Accessible name for the table. */
		label?: string;
		zebra?: boolean;
		class?: string;
	}

	let {
		children,
		toolbar,
		empty = false,
		emptyIcon = 'inbox',
		emptyMessage = 'Nothing to show yet.',
		clearHref,
		onClear,
		clearLabel = 'Clear filters',
		emptyActions,
		density = 'comfortable',
		label,
		zebra = false,
		class: cls = ''
	}: Props = $props();
</script>

<div class="border-base-300 bg-base-100 rounded-box border {cls}">
	{#if toolbar}
		<div class="border-base-300 flex flex-wrap items-center gap-2 border-b p-3">
			{@render toolbar()}
		</div>
	{/if}
	{#if empty}
		<div class="flex flex-col items-center gap-3 px-6 py-12 text-center">
			<span class="bg-base-200 text-muted grid size-12 place-items-center rounded-full">
				<Icon name={emptyIcon} class="size-6" />
			</span>
			<p class="text-muted text-sm">{emptyMessage}</p>
			<div class="flex flex-wrap items-center justify-center gap-2">
				{#if clearHref}
					<a class="btn btn-sm btn-outline" href={clearHref}>{clearLabel}</a>
				{:else if onClear}
					<button type="button" class="btn btn-sm btn-outline" onclick={onClear}>{clearLabel}</button>
				{/if}
				{#if emptyActions}
					{@render emptyActions()}
				{/if}
			</div>
		</div>
	{:else}
		<div class="overflow-x-auto">
			<table
				class="table {density === 'compact' ? 'table-sm' : ''} {zebra ? 'table-zebra' : ''}"
				aria-label={label}
			>
				{@render children()}
			</table>
		</div>
	{/if}
</div>
