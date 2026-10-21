<script lang="ts">
	import { enhance } from '$app/forms';
	import { page } from '$app/state';
	import { tick } from 'svelte';
	import type { TicketRow, WorkflowEdge, WorkflowStatus } from '#lib/types';
	import { ticketStatusTone, priorityTone } from '#lib/badges';
	import { enhanceForm } from '#lib/enhance';
	import { toast } from '#lib/toasts.svelte';
	import { confirmAction } from '#lib/confirm.svelte';

	interface Props {
		rows: TicketRow[];
		statuses: WorkflowStatus[];
		/** Per-type workflow edges, or undefined when the schema is unknown. */
		edges: Record<string, WorkflowEdge[]> | undefined;
		canMove: boolean;
		statusLabel: (name: string) => string;
		dueInfo: (t: TicketRow) => { label: string; tone: string } | null;
		/** Called as a move is submitted, so the page can ignore its SSE echo. */
		onWrite: () => void;
	}
	let { rows, statuses, edges, canMove, statusLabel, dueInfo, onWrite }: Props = $props();

	// ---- board: columns from the workflow, moves through the transition engine ----
	const BOARD_CATEGORIES = new Set(['open', 'pending', 'resolved']);
	const boardCols = $derived.by(() => {
		const present = new Set(rows.map((t) => t.status));
		const cols = statuses.filter((s) => BOARD_CATEGORIES.has(s.category) || present.has(s.name));
		for (const name of present) {
			if (!cols.some((c) => c.name === name)) {
				cols.push({ name, label: name.replaceAll('_', ' '), category: 'open', is_final: false, sort: 1e6 });
			}
		}
		return cols;
	});
	/** Legal targets from the ticket's current status, or null when the schema is unknown. */
	function movesFor(t: TicketRow): WorkflowEdge[] | null {
		const typeEdges = edges?.[t.ticket_type];
		return typeEdges ? typeEdges.filter((e) => e.from === t.status) : null;
	}
	function menuTargets(t: TicketRow): { to: string; label: string; comment: boolean }[] {
		const moves = movesFor(t);
		if (moves) return moves.map((e) => ({ to: e.to, label: e.label, comment: e.comment_required }));
		return boardCols.filter((c) => c.name !== t.status).map((c) => ({ to: c.name, label: c.label, comment: false }));
	}

	let dragId = $state<string | null>(null);
	let dropCol = $state<string | null>(null);
	const dragTicket = $derived(dragId ? (rows.find((t) => t.id === dragId) ?? null) : null);
	const dragTargets = $derived.by(() => {
		if (!dragTicket) return null;
		const moves = movesFor(dragTicket);
		return moves ? new Set(moves.map((e) => e.to)) : null;
	});
	function canDropOn(col: string): boolean {
		if (!dragTicket || dragTicket.status === col) return false;
		return dragTargets ? dragTargets.has(col) : true;
	}
	function startDrag(e: DragEvent, t: TicketRow) {
		dragId = t.id;
		if (e.dataTransfer) {
			e.dataTransfer.effectAllowed = 'move';
			e.dataTransfer.setData('text/plain', t.number);
		}
	}
	function endDrag() {
		dragId = null;
		dropCol = null;
	}

	let move = $state({ id: '', number: '', to: '', comment: '' });
	let movingId = $state<string | null>(null);
	let moveForm = $state<HTMLFormElement>();
	async function requestMove(t: TicketRow, to: string) {
		if (!canMove || t.status === to || movingId) return;
		const moves = movesFor(t);
		const edge = moves?.find((e) => e.to === to);
		if (moves && !edge) {
			toast.error(`${t.number}: the workflow has no ${statusLabel(t.status)} → ${statusLabel(to)} move.`);
			return;
		}
		if (edge?.required_fields.length) {
			toast.info(`${t.number}: “${edge.label}” needs ${edge.required_fields.join(', ')}. Finish it on the ticket page.`);
			return;
		}
		let comment = '';
		if (edge?.comment_required) {
			const r = await confirmAction({
				title: `${edge.label}: ${t.number}`,
				description: 'This move needs a comment.',
				confirmLabel: 'Move',
				requireReason: true,
				reasonLabel: 'Comment'
			});
			if (!r.confirmed) return;
			comment = r.reason ?? '';
		}
		move = { id: t.id, number: t.number, to, comment };
		movingId = t.id;
		await tick();
		moveForm?.requestSubmit();
	}
	const moveEnhance = enhanceForm({
		reset: false,
		errorMessage: 'The move was refused.',
		onPending: (p) => {
			if (p) onWrite();
			else movingId = null;
		},
		onSuccess: () => {
			toast.success(`${move.number} → ${statusLabel(move.to)}`);
		}
	});
	function closeMenu(e: Event) {
		(e.currentTarget as HTMLElement).closest('details')?.removeAttribute('open');
	}
</script>

<form
	method="POST"
	action={page.url.search && page.url.search !== '?' ? `${page.url.search}&/move` : '?/move'}
	bind:this={moveForm}
	use:enhance={moveEnhance}
	class="hidden"
>
	<input type="hidden" name="id" value={move.id} />
	<input type="hidden" name="number" value={move.number} />
	<input type="hidden" name="to" value={move.to} />
	<input type="hidden" name="comment" value={move.comment} />
</form>

{#if canMove}
	<p class="mb-2 text-xs opacity-60">Drag a card onto another column, or use its Move menu. Only legal workflow moves accept a drop.</p>
{/if}
<div class="flex items-start gap-3 overflow-x-auto pb-2">
	{#each boardCols as col (col.name)}
		{@const colRows = rows.filter((t) => t.status === col.name)}
		{@const target = canDropOn(col.name)}
		<!-- svelte-ignore a11y_no_static_element_interactions -->
		<div
			class="card w-72 shrink-0 bg-base-100 p-3 shadow-sm transition {dragTicket
				? target
					? 'ring-2 ring-primary/40'
					: 'opacity-50'
				: ''} {dropCol === col.name ? 'bg-primary/10' : ''}"
			ondragover={(e) => {
				if (!canDropOn(col.name)) return;
				e.preventDefault();
				dropCol = col.name;
				if (e.dataTransfer) e.dataTransfer.dropEffect = 'move';
			}}
			ondragleave={(e) => {
				if (dropCol === col.name && !e.currentTarget.contains(e.relatedTarget as Node | null)) dropCol = null;
			}}
			ondrop={(e) => {
				e.preventDefault();
				const t = dragTicket;
				const ok = canDropOn(col.name);
				endDrag();
				if (t && ok) requestMove(t, col.name);
			}}
		>
			<h3 class="mb-2 flex items-center gap-2 text-sm font-semibold uppercase opacity-70">
				<span class="badge badge-outline badge-xs {ticketStatusTone(col.category)}"></span>
				{col.label}
				<span class="badge badge-ghost badge-xs">{colRows.length}</span>
			</h3>
			<div class="min-h-12 space-y-2">
				{#each colRows as t (t.id)}
					{@const due = dueInfo(t)}
					<article
						class="rounded-box border border-base-300 bg-base-100 p-2 hover:bg-base-200 {movingId === t.id
							? 'opacity-50'
							: ''} {canMove ? 'cursor-grab' : ''} {dragId === t.id ? 'ring-2 ring-primary' : ''}"
						draggable={canMove && !movingId}
						ondragstart={(e) => startDrag(e, t)}
						ondragend={endDrag}
						aria-label="{t.number} {t.title}"
					>
						<div class="flex items-center justify-between gap-2 text-xs">
							<a class="font-mono link link-hover" href={`/tickets/${t.number}`} draggable="false">{t.number}</a>
							<span class="badge badge-sm {priorityTone(t.priority)}">{t.priority}</span>
						</div>
						<a class="mt-1 block text-sm line-clamp-2 hover:underline" href={`/tickets/${t.number}`} draggable="false"
							>{t.title}</a
						>
						<div class="mt-2 flex items-center justify-between gap-2 text-xs">
							<span class="truncate opacity-60">{t.assignee_name ?? 'unassigned'}</span>
							{#if due}<span class="whitespace-nowrap {due.tone}">{due.label}</span>{/if}
							{#if canMove}
								<details class="dropdown dropdown-end">
									<summary class="btn btn-ghost btn-xs" aria-label="Move {t.number}">Move</summary>
									<ul class="dropdown-content menu menu-sm z-10 w-52 rounded-box bg-base-100 p-1 shadow-lg">
										{#each menuTargets(t) as m (m.to)}
											<li>
												<button
													type="button"
													onclick={(e) => {
														closeMenu(e);
														requestMove(t, m.to);
													}}>{m.label}{m.comment ? ' (comment)' : ''}</button
												>
											</li>
										{:else}
											<li class="menu-disabled"><span>No moves from {statusLabel(t.status)}</span></li>
										{/each}
									</ul>
								</details>
							{/if}
						</div>
					</article>
				{:else}
					<p class="text-xs italic opacity-40">{target ? 'drop here' : 'empty'}</p>
				{/each}
			</div>
		</div>
	{/each}
</div>
