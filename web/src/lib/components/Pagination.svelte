<script lang="ts">
	// Two modes, chosen by which props are given:
	//   cursor: prevCursor / nextCursor / hasMore (+ hrefFor / onNavigate)
	//   offset: total + limit + offset
	// Navigation is link-based (hrefFor) so it works without JS and keeps
	// filters in the URL; onNavigate is for callers that prefer a handler.

	type Target = { cursor?: string | null; offset?: number; dir?: 'prev' | 'next' };

	interface Props {
		prevCursor?: string | null;
		nextCursor?: string | null;
		hasMore?: boolean;
		total?: number;
		limit?: number;
		offset?: number;
		/** Cursor mode: a previous page exists even when its cursor is empty (the first page). */
		hasPrev?: boolean;
		/** Items on the current page (cursor mode count display). */
		count?: number;
		/** Replaces the computed count/range text. */
		summary?: string;
		/** Button labels; default to Previous / Next. */
		prevLabel?: string;
		nextLabel?: string;
		/** Build the URL for a cursor or an offset. `dir` says which button asked. */
		hrefFor?: (target: Target) => string;
		onNavigate?: (target: Target) => void;
		noun?: string;
		class?: string;
	}

	let {
		prevCursor = null,
		nextCursor = null,
		hasMore,
		total,
		limit,
		offset = 0,
		hasPrev,
		count,
		summary: summaryText,
		prevLabel = 'Previous',
		nextLabel = 'Next',
		hrefFor,
		onNavigate,
		noun = 'items',
		class: cls = ''
	}: Props = $props();

	const offsetMode = $derived(total !== undefined && limit !== undefined && limit > 0);

	const prevTarget = $derived(
		offsetMode
			? offset > 0
				? { offset: Math.max(0, offset - (limit ?? 0)), dir: 'prev' as const }
				: null
			: (hasPrev ?? !!prevCursor)
				? { cursor: prevCursor, dir: 'prev' as const }
				: null
	);
	const nextTarget = $derived(
		offsetMode
			? offset + (limit ?? 0) < (total ?? 0)
				? { offset: offset + (limit ?? 0), dir: 'next' as const }
				: null
			: (hasMore ?? !!nextCursor) && nextCursor
				? { cursor: nextCursor, dir: 'next' as const }
				: null
	);

	const summary = $derived.by(() => {
		if (summaryText !== undefined) return summaryText;
		if (offsetMode) {
			const t = total ?? 0;
			if (t === 0) return `No ${noun}`;
			const end = Math.min(offset + (limit ?? 0), t);
			return `${offset + 1}–${end} of ${t} ${noun}`;
		}
		return count !== undefined ? `${count} ${noun}` : '';
	});

	const hrefOf = (t: Target) => (hrefFor ? hrefFor(t) : undefined);
</script>

<nav class="flex items-center justify-between gap-3 py-3 text-sm {cls}" aria-label="Pagination">
	<p class="text-muted" aria-live="polite">{summary}</p>
	<div class="join">
		{#each [{ label: prevLabel, dir: 'prev', target: prevTarget }, { label: nextLabel, dir: 'next', target: nextTarget }] as btn (btn.dir)}
			{#if btn.target && (hrefFor || onNavigate)}
				{@const t = btn.target}
				{#if hrefFor}
					<a class="btn btn-sm join-item" href={hrefOf(t)} rel={btn.dir}>
						{btn.label}
					</a>
				{:else}
					<button type="button" class="btn btn-sm join-item" onclick={() => onNavigate?.(t)}>
						{btn.label}
					</button>
				{/if}
			{:else}
				<button type="button" class="btn btn-sm join-item" disabled aria-disabled="true">{btn.label}</button>
			{/if}
		{/each}
	</div>
</nav>
