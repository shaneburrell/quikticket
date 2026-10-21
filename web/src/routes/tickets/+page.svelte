<script lang="ts">
	import { enhance, type SubmitFunction } from '$app/forms';
	import { goto, invalidateAll } from '$app/navigation';
	import { page } from '$app/state';
	import { tick, untrack } from 'svelte';
	import type { ActionData, PageData } from './$types';
	import type { SavedView, TicketRow, WorkflowStatus } from '#lib/types';
	import { ticketStatusTone, priorityTone } from '#lib/badges';
	import { ago } from '#lib/time';
	import { enhanceForm } from '#lib/enhance';
	import { toast } from '#lib/toasts.svelte';
	import { confirmAction } from '#lib/confirm.svelte';
	import PageHeader from '#lib/components/PageHeader.svelte';
	import Icon from '#lib/components/Icon.svelte';
	import Pagination from '#lib/components/Pagination.svelte';
	import TicketFilterBar from './TicketFilterBar.svelte';
	import TicketBoard from './TicketBoard.svelte';

	interface Props {
		data: PageData;
		form: ActionData;
	}
	let { data, form: actionForm }: Props = $props();

	/** actionFail types its extra values loosely, so name the fields this page reads back. */
	type FormResult = {
		createError?: string;
		type?: string;
		title?: string;
		priority?: string;
		category?: string;
		description?: string;
		viewError?: string;
		bulkError?: string;
	};
	const form = $derived(actionForm as FormResult | null | undefined);

	const user = $derived(data.user);
	const can = (perm: string) => !!user?.permissions?.some((p) => p === '*' || p === perm);
	const canWrite = $derived(can('tickets:create'));
	const canBulk = $derived(can('tickets:update'));
	const canMove = $derived(can('tickets:transition'));

	// Used only when /ticket-schema is unreachable. Bulk and board moves still
	// go through the transition engine, so an illegal move fails per ticket.
	const FALLBACK_STATUSES: WorkflowStatus[] = (
		[
			['new', 'open'],
			['in_progress', 'open'],
			['pending', 'pending'],
			['awaiting_approval', 'pending'],
			['resolved', 'resolved'],
			['closed', 'closed'],
			['canceled', 'canceled']
		] as const
	).map(([name, category], sort) => ({
		name,
		label: name.replaceAll('_', ' '),
		category,
		is_final: category === 'closed' || category === 'canceled',
		sort
	}));
	const FALLBACK_TYPES = [
		{ name: 'incident', label: 'Incident' },
		{ name: 'service_request', label: 'Service request' },
		{ name: 'problem', label: 'Problem' },
		{ name: 'change_request', label: 'Change request' }
	];
	const PRIORITIES = ['critical', 'high', 'medium', 'low'];

	const statuses = $derived(data.schema?.statuses?.length ? data.schema.statuses : FALLBACK_STATUSES);
	const types = $derived(data.schema?.types?.length ? data.schema.types : FALLBACK_TYPES);
	function statusLabel(name: string): string {
		return statuses.find((s) => s.name === name)?.label ?? name.replaceAll('_', ' ');
	}

	const kanban = $derived(page.url.searchParams.get('board') === '1');
	function qs(over: Record<string, string | null>): string {
		const p = new URLSearchParams([...page.url.searchParams]);
		for (const [k, v] of Object.entries(over)) {
			if (v === null || v === '') p.delete(k);
			else p.set(k, v);
		}
		p.delete('cursor');
		p.delete('prev');
		return `?${p}`;
	}

	// ---- filters ----
	// `mine=1` is the My work tab, not a filter: clearing filters keeps the tab.
	const FILTER_KEYS = ['q', 'status', 'priority', 'type', 'queue', 'group', 'assignee', 'tag', 'category'];
	const clearFiltersHref = $derived(qs(Object.fromEntries(FILTER_KEYS.map((k) => [k, null]))));
	const filtersActive = $derived(
		!!(
			data.q ||
			data.status ||
			data.priority ||
			data.type ||
			data.queue ||
			data.group ||
			page.url.searchParams.get('assignee') ||
			data.tag ||
			data.category
		)
	);
	// ---- sorting (the API sorts by created_at, updated_at, priority, number) ----
	function sortHref(field: string): string {
		const dir = data.sort === field ? (data.dir === 'desc' ? 'asc' : 'desc') : 'desc';
		return qs({ sort: field, dir });
	}
	function sortMark(field: string): string {
		if (data.sort !== field) return '⇅';
		return data.dir === 'desc' ? '▼' : '▲';
	}
	function ariaSort(field: string): 'ascending' | 'descending' | 'none' {
		if (data.sort !== field) return 'none';
		return data.dir === 'desc' ? 'descending' : 'ascending';
	}

	// ---- keyset pagination: `prev` is the stack of cursors before this page ----
	function pageHref(cursor: string, prev: string[]): string {
		const p = new URLSearchParams([...page.url.searchParams]);
		p.delete('cursor');
		p.delete('prev');
		if (cursor) p.set('cursor', cursor);
		if (cursor && prev.length) p.set('prev', prev.join(','));
		return `${page.url.pathname}?${p}`;
	}
	const olderHref = $derived(
		data.nextCursor ? pageHref(data.nextCursor, data.cursor ? [...data.prev, data.cursor] : []) : ''
	);
	const newerHref = $derived(
		data.cursor ? pageHref(data.prev.at(-1) ?? '', data.prev.slice(0, -1)) : ''
	);
	const pageNo = $derived(data.cursor ? data.prev.length + 2 : 1);
	const pagerLabels = $derived(
		data.sort === 'updated_at' || data.sort === 'created_at'
			? data.dir === 'desc'
				? ['← Newer', 'Older →']
				: ['← Older', 'Newer →']
			: ['← Previous', 'Next →']
	);

	// ---- SLA / due ----
	function span(ms: number): string {
		const mins = Math.max(1, Math.round(ms / 60000));
		if (mins < 60) return `${mins}m`;
		const hrs = Math.round(mins / 60);
		if (hrs < 48) return `${hrs}h`;
		return `${Math.round(hrs / 24)}d`;
	}
	function dueInfo(t: TicketRow): { label: string; tone: string } | null {
		if (!t.due_at) return null;
		const at = new Date(t.due_at).getTime();
		if (Number.isNaN(at)) return null;
		const ms = at - Date.now();
		const done = t.status_category === 'resolved' || t.status_category === 'closed' || t.status_category === 'canceled';
		if (done) return { label: ms < 0 ? `due ${span(-ms)} ago` : `due in ${span(ms)}`, tone: 'opacity-50' };
		if (ms < 0) return { label: `overdue ${span(-ms)}`, tone: 'text-error font-semibold' };
		if (ms < 4 * 3_600_000) return { label: `due in ${span(ms)}`, tone: 'text-warning font-medium' };
		return { label: `in ${span(ms)}`, tone: 'opacity-70' };
	}

	// ---- selection (bulk bar) ----
	let selected = $state<Set<string>>(new Set());
	const allSelected = $derived(data.rows.length > 0 && data.rows.every((t) => selected.has(t.id)));
	const selectedIds = $derived([...selected].join(','));
	const selectedRefs = $derived(
		data.rows
			.filter((t) => selected.has(t.id))
			.map((t) => `${t.id}=${t.number}`)
			.join(',')
	);
	function toggle(id: string) {
		const next = new Set(selected);
		if (next.has(id)) next.delete(id);
		else next.add(id);
		selected = next;
	}
	function toggleAll() {
		selected = allSelected ? new Set() : new Set(data.rows.map((t) => t.id));
	}

	// Default "assign to me" is the one-click triage path. Picking a priority or
	// status without touching the assignment switches it to "leave", so a
	// priority bump never silently reassigns somebody else's tickets.
	let bulkOp = $state<'assign_me' | 'unassign' | 'none'>('assign_me');
	let opTouched = $state(false);
	let bulkPriority = $state('');
	let bulkStatus = $state('');
	let bulkComment = $state('');
	function syncOp() {
		if (!opTouched) bulkOp = bulkPriority || bulkStatus ? 'none' : 'assign_me';
	}
	function resetBulk() {
		bulkOp = 'assign_me';
		opTouched = false;
		bulkPriority = '';
		bulkStatus = '';
		bulkComment = '';
	}
	function clearSelection() {
		selected = new Set();
		resetBulk();
	}
	const bulkPlan = $derived.by(() => {
		const parts: string[] = [];
		if (bulkOp === 'assign_me') parts.push('assign to me');
		else if (bulkOp === 'unassign') parts.push('unassign');
		if (bulkPriority) parts.push(`priority → ${bulkPriority}`);
		if (bulkStatus) parts.push(`status → ${statusLabel(bulkStatus)}${bulkComment.trim() ? ' with comment' : ''}`);
		return parts;
	});
	const commentOrphan = $derived(!!bulkComment.trim() && !bulkStatus);

	// ---- keyboard triage: j/k move, x select, o/Enter open, Esc clears ----
	let cursorIdx = $state(-1);

	// A new query is a new worklist: nothing selected, no cursor, no stale hint.
	const search = $derived(page.url.search);
	$effect(() => {
		void search;
		untrack(() => {
			clearSelection();
			cursorIdx = -1;
			freshActivity = false;
		});
	});
	// Same query, refreshed rows: drop selections that left the page (they would
	// ride along invisibly in the next bulk op) and forget a cursor whose index
	// now points at a different ticket.
	const rowIds = $derived(data.rows.map((t) => t.id).join(','));
	$effect(() => {
		const visible = new Set(rowIds ? rowIds.split(',') : []);
		untrack(() => {
			if ([...selected].some((id) => !visible.has(id))) {
				selected = new Set([...selected].filter((id) => visible.has(id)));
			}
			cursorIdx = -1;
		});
	});

	const NATIVE_ENTER = new Set(['A', 'BUTTON', 'SUMMARY', 'INPUT', 'TEXTAREA', 'SELECT']);
	function moveCursor(i: number) {
		cursorIdx = i;
		tick().then(() => document.querySelector(`[data-row-idx="${i}"]`)?.scrollIntoView({ block: 'nearest' }));
	}
	function onKey(e: KeyboardEvent) {
		if (saveOpen) {
			if (e.key === 'Escape') {
				e.preventDefault();
				saveOpen = false;
			}
			return;
		}
		if (e.defaultPrevented || e.metaKey || e.ctrlKey || e.altKey) return;
		const el = e.target as HTMLElement | null;
		const tag = el?.tagName;
		if (tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT' || el?.isContentEditable) return;
		if (el?.closest?.('dialog, [role="dialog"], .modal, [contenteditable="true"]')) return;
		if (document.querySelector('dialog[open], .modal-open')) return;
		if (e.key === 'Escape') {
			if (selected.size) clearSelection();
			return;
		}
		if (kanban) return;
		const n = data.rows.length;
		if (!n) return;
		if (cursorIdx >= n) cursorIdx = n - 1;
		if (e.key === 'j' || e.key === 'ArrowDown') {
			e.preventDefault();
			moveCursor(Math.min(cursorIdx + 1, n - 1));
		} else if (e.key === 'k' || e.key === 'ArrowUp') {
			e.preventDefault();
			moveCursor(Math.max(cursorIdx - 1, 0));
		} else if (e.key === 'x') {
			const t = data.rows[cursorIdx];
			if (!t || !canBulk) return;
			e.preventDefault();
			toggle(t.id);
		} else if (e.key === 'o' || e.key === 'Enter') {
			// Enter on a focused link, button or disclosure belongs to that control.
			const active = document.activeElement as HTMLElement | null;
			if (e.key === 'Enter' && active && NATIVE_ENTER.has(active.tagName)) return;
			const t = data.rows[cursorIdx];
			if (!t) return;
			e.preventDefault();
			goto(`/tickets/${t.number}`);
		}
	}

	// ---- live hint: SSE entity_updated frames, re-dispatched by NotificationBell ----
	let freshActivity = $state(false);
	let refreshing = $state(false);
	// Our own writes echo back as events; do not tell the user about those.
	let quietUntil = 0;
	function quiet() {
		quietUntil = Date.now() + 5000;
	}
	$effect(() => {
		const onEntity = (ev: Event) => {
			const d = (ev as CustomEvent<{ entity_type?: string; domain?: string } | null>).detail;
			if (d?.entity_type !== 'ticket' && d?.domain !== 'ticket') return;
			if (Date.now() < quietUntil) return;
			freshActivity = true;
		};
		window.addEventListener('qt:entity-updated', onEntity);
		return () => window.removeEventListener('qt:entity-updated', onEntity);
	});
	async function refresh() {
		refreshing = true;
		try {
			await invalidateAll();
			freshActivity = false;
		} finally {
			refreshing = false;
		}
	}

	// ---- new ticket ----
	let showNew = $state(page.url.searchParams.get('new') === '1');
	// The header's "New ticket" link lands on ?new=1 even when already on /tickets.
	// Reads data itself (not a derived boolean) so a repeat click re-opens a closed form.
	$effect(() => {
		if (data.newOpen) untrack(() => (showNew = true));
	});
	$effect(() => {
		if (form?.createError) untrack(() => (showNew = true));
	});
	function closeNew() {
		showNew = false;
		if (page.url.searchParams.has('new')) {
			const p = new URLSearchParams([...page.url.searchParams]);
			p.delete('new');
			goto(`${page.url.pathname}?${p}`);
		}
	}

	const bulkSubmit = enhanceForm({ reset: false });
	const bulkEnhance: SubmitFunction = async (input) => {
		quiet();
		const after = await bulkSubmit(input);
		if (!after) return;
		return async (opts) => {
			// Success arrives as a redirect, which enhanceForm's onSuccess never sees.
			if (opts.result.type === 'success' || opts.result.type === 'redirect') clearSelection();
			await after(opts);
			// A partial failure still changed some rows; show the truth.
			if (opts.result.type === 'failure') await invalidateAll();
		};
	};

	// ---- saved views: server-backed, plus read-only legacy browser views ----
	type LegacyView = { name: string; search: string };
	const LEGACY_STORE = 'qt.savedTicketViews';
	function safeSearch(search: unknown): string | null {
		if (typeof search !== 'string' || !search.startsWith('?')) return null;
		if (/[\u0000-\u001F\u007F]/.test(search)) return null;
		return search;
	}
	function loadLegacy(): LegacyView[] {
		try {
			const raw = JSON.parse(localStorage.getItem(LEGACY_STORE) ?? '[]') as { name?: unknown; search?: unknown }[];
			if (!Array.isArray(raw)) return [];
			const out: LegacyView[] = [];
			for (const row of raw) {
				const s = safeSearch(row?.search);
				if (typeof row?.name === 'string' && row.name && s) out.push({ name: row.name, search: s });
			}
			return out;
		} catch {
			return [];
		}
	}
	let legacy = $state<LegacyView[]>([]);
	$effect(() => {
		legacy = loadLegacy();
	});
	function forgetLegacy(name: string) {
		const next = loadLegacy().filter((f) => f.name !== name);
		localStorage.setItem(LEGACY_STORE, JSON.stringify(next));
		legacy = next;
	}

	const SKIP_IN_VIEW = new Set(['cursor', 'prev', 'new', 'board']);
	function viewSearch(v: SavedView): string {
		const p = new URLSearchParams();
		for (const [k, val] of Object.entries(v.query_params ?? {})) {
			if (SKIP_IN_VIEW.has(k) || val === null || val === undefined || val === '') continue;
			if (Array.isArray(val)) p.set(k, val.map(String).join(','));
			else if (typeof val !== 'object') p.set(k, String(val));
		}
		if (v.view_mode === 'board') p.set('board', '1');
		return `?${p}`;
	}
	function normSearch(s: string): string {
		return [...new URLSearchParams(s)]
			.filter(([k, v]) => v && k !== 'cursor' && k !== 'prev' && k !== 'new')
			.map(([k, v]) => `${k}=${v}`)
			.sort()
			.join('&');
	}
	const currentNorm = $derived(normSearch(page.url.search));
	// A bare `?/name` replaces the page query. Keep the filters by using Kit's
	// `&/name` form when the list URL already has a search string.
	function namedAction(name: string): string {
		const s = page.url.search;
		if (!s || s === '?') return `?/${name}`;
		return `${s}&/${name}`;
	}
	function canDeleteView(v: SavedView): boolean {
		return v.owner_id === user?.user_id || canBulk;
	}

	let saveOpen = $state(false);
	let saveSearch = $state('');
	let viewName = $state('');
	let viewShared = $state(false);
	let viewNameInput = $state<HTMLInputElement>();
	async function openSave() {
		saveSearch = page.url.search;
		viewName = data.savedViews.find((v) => normSearch(viewSearch(v)) === currentNorm)?.name ?? '';
		viewShared = false;
		saveOpen = true;
		await tick();
		viewNameInput?.focus();
	}
	const filterSummary = $derived.by(() => {
		const bits: string[] = [];
		if (data.q) bits.push(`“${data.q}”`);
		if (data.status) bits.push(`status ${statusLabel(data.status)}`);
		if (data.priority) bits.push(data.priority);
		if (data.type) bits.push(types.find((t) => t.name === data.type)?.label ?? data.type);
		if (data.queue) bits.push(`queue ${data.queue}`);
		if (data.group) bits.push(`group ${data.group}`);
		if (data.assignee === 'me') bits.push('assigned to me');
		if (data.assignee === 'none') bits.push('unassigned');
		if (data.tag) bits.push(`#${data.tag}`);
		if (data.category) bits.push(`category ${data.category}`);
		bits.push(data.openOnly ? 'open only' : 'all states');
		if (kanban) bits.push('board');
		return bits.join(' · ');
	});
	const saveEnhance = enhanceForm({
		reset: false,
		errorMessage: 'Could not save the view.',
		onSuccess: () => {
			toast.success(`Saved view “${viewName.trim()}”`);
			saveOpen = false;
		},
		// ?/saveView replaces the page query, which drops the filters the chip
		// compares against. Put that query back once the save has landed.
		afterUpdate: async () => {
			if (!saveSearch || page.url.search === saveSearch) return;
			await goto(`${page.url.pathname}${saveSearch}`, { replaceState: true });
		}
	});

	let doomed = $state({ id: '', name: '' });
	let deleteForm = $state<HTMLFormElement>();
	async function deleteView(v: SavedView) {
		const r = await confirmAction({
			title: `Delete view “${v.name}”?`,
			description: v.is_shared ? 'It is shared, so it disappears for the whole team.' : undefined,
			confirmLabel: 'Delete',
			tone: 'danger'
		});
		if (!r.confirmed) return;
		doomed = { id: v.id, name: v.name };
		await tick();
		deleteForm?.requestSubmit();
	}
	const deleteEnhance = enhanceForm({
		reset: false,
		errorMessage: 'Could not delete the view.',
		onSuccess: () => {
			toast.success(`Deleted view “${doomed.name}”`);
		}
	});
</script>

<svelte:window onkeydown={onKey} />

<svelte:head>
	<title>Tickets · quikticket</title>
</svelte:head>

{#snippet sortTh(label: string, field: string, cls: string)}
	<th class="whitespace-nowrap {cls}" aria-sort={ariaSort(field)}>
		<a class="inline-flex items-center gap-1 hover:underline" title="sort by {label.toLowerCase()}" href={sortHref(field)}
			>{label} <span class="opacity-60" aria-hidden="true">{sortMark(field)}</span></a
		>
	</th>
{/snippet}

{#snippet pager()}
	<Pagination
		class="mt-3"
		hasPrev={!!data.cursor}
		prevCursor={data.cursor ? (data.prev.at(-1) ?? '') : null}
		nextCursor={data.nextCursor}
		hasMore={data.hasMore}
		summary={`Page ${pageNo} · ${data.rows.length}${data.total ? ` of ${data.total}` : ''} shown`}
		prevLabel={pagerLabels[0]}
		nextLabel={pagerLabels[1]}
		hrefFor={(t) => (t.dir === 'prev' ? newerHref : olderHref)}
	/>
{/snippet}

<PageHeader title="Tickets" description="Open work, your queue, and everything in the tenant.">
	{#snippet tabs()}
		<div role="tablist" class="tabs tabs-box">
			<a
				role="tab"
				class="tab {!data.mine && data.openOnly ? 'tab-active' : ''}"
				href={qs({ mine: null, assignee: null, view: null })}>Open</a
			>
			<a role="tab" class="tab {data.mine ? 'tab-active' : ''}" href={qs({ mine: '1', assignee: null })}>My work</a>
			<a
				role="tab"
				class="tab {!data.openOnly && !data.mine ? 'tab-active' : ''}"
				href={qs({ view: 'all', mine: null, assignee: null })}>All</a
			>
		</div>
	{/snippet}
	{#snippet actions()}
		<a class="btn btn-sm btn-ghost {kanban ? '' : 'btn-active'}" href={qs({ board: null })} title="list view">
			<Icon name="list" class="size-4" />
			list
		</a>
		<a class="btn btn-sm btn-ghost {kanban ? 'btn-active' : ''}" href={qs({ board: '1' })} title="board view">
			<Icon name="board" class="size-4" />
			board
		</a>
		{#if canWrite}
			<button class="btn btn-primary btn-sm" onclick={() => (showNew = !showNew)}>
				New ticket
			</button>
		{/if}
	{/snippet}
</PageHeader>

{#if showNew}
	<form method="POST" action={namedAction('create')} use:enhance={enhanceForm()} class="card bg-base-100 shadow-sm mb-4 p-4">
		<h3 class="font-semibold mb-3">New ticket</h3>
		{#if form?.createError}<div class="alert alert-error alert-sm mb-3">{form.createError}</div>{/if}
		<div class="grid gap-3 md:grid-cols-4">
			<select name="type" class="select select-bordered" value={form?.type ?? 'incident'} aria-label="ticket type">
				{#each types as ty (ty.name)}
					<option value={ty.name}>{ty.label}</option>
				{/each}
			</select>
			<input
				name="title"
				class="input input-bordered md:col-span-2"
				placeholder="Short description"
				aria-label="Title"
				value={form?.title ?? ''}
				required
			/>
			<select name="priority" class="select select-bordered" value={form?.priority ?? ''} aria-label="priority">
				<option value="">Priority: auto</option>
				{#each PRIORITIES as p (p)}<option value={p}>{p}</option>{/each}
			</select>
		</div>
		<input
			name="category"
			class="input input-bordered mt-3 w-full md:w-1/2"
			placeholder="Category (optional, e.g. network)"
			aria-label="Category"
			value={form?.category ?? ''}
			autocomplete="off"
		/>
		<textarea
			name="description"
			class="textarea textarea-bordered mt-3 w-full"
			placeholder="What happened, what was expected (optional)"
			aria-label="Description"
			value={form?.description ?? ''}
		></textarea>
		<div class="mt-3 flex gap-2">
			<button class="btn btn-primary btn-sm" type="submit">Create</button>
			<button class="btn btn-ghost btn-sm" type="button" onclick={closeNew}>Cancel</button>
		</div>
	</form>
{/if}

<TicketFilterBar
	{data}
	{kanban}
	{statuses}
	{types}
	priorities={PRIORITIES}
	{filtersActive}
	{clearFiltersHref}
	{qs}
	onSaveView={openSave}
/>

{#if data.savedViews.length > 0 || legacy.length > 0}
	<div class="mb-3 flex flex-wrap items-center gap-2">
		<span class="text-xs uppercase opacity-50">views:</span>
		{#each data.savedViews as v (v.id)}
			{@const href = viewSearch(v)}
			{@const active = normSearch(href) === currentNorm}
			<span class="badge badge-sm gap-1 py-2 {active ? 'badge-primary' : 'badge-outline'}">
				<a {href} aria-current={active ? 'true' : undefined}>{v.name}</a>
				{#if v.is_shared}
					<span class="inline-flex opacity-60" title="shared with the team"><Icon name="users" class="size-3" /></span>
				{/if}
				{#if v.view_mode === 'board'}
					<span class="inline-flex opacity-60" title="opens as a board"><Icon name="board" class="size-3" /></span>
				{/if}
				{#if canDeleteView(v)}
					<button
						type="button"
						class="inline-flex opacity-50 hover:opacity-100"
						onclick={() => deleteView(v)}
						title="delete {v.name}"
						aria-label="Delete view {v.name}"
					>
						<Icon name="x" class="size-3" />
					</button>
				{/if}
			</span>
		{/each}
		{#each legacy as f (f.name)}
			<span class="badge badge-ghost badge-sm gap-1 py-2" title="saved in this browser only">
				<a href={f.search}>{f.name}</a>
				<button
					type="button"
					class="inline-flex opacity-50 hover:opacity-100"
					onclick={() => forgetLegacy(f.name)}
					title="forget {f.name}"
					aria-label="Forget {f.name}"
				>
					<Icon name="x" class="size-3" />
				</button>
			</span>
		{/each}
	</div>
{/if}

<form method="POST" action={namedAction('deleteView')} bind:this={deleteForm} use:enhance={deleteEnhance} class="hidden">
	<input type="hidden" name="id" value={doomed.id} />
	<input type="hidden" name="name" value={doomed.name} />
</form>

{#if saveOpen}
	<div class="modal modal-open" role="dialog" aria-modal="true" aria-labelledby="qt-save-view-title">
		<button class="modal-backdrop" onclick={() => (saveOpen = false)} aria-label="close">close</button>
		<form class="modal-box max-w-sm" method="POST" action={namedAction('saveView')} use:enhance={saveEnhance}>
			<h3 id="qt-save-view-title" class="text-lg font-semibold">Save this view</h3>
			<p class="mt-1 text-sm opacity-70">{filterSummary}</p>
			<input type="hidden" name="search" value={page.url.search} />
			<label class="mt-4 block">
				<span class="text-sm">Name</span>
				<input
					bind:this={viewNameInput}
					bind:value={viewName}
					name="name"
					class="input input-bordered mt-1 w-full"
					maxlength="120"
					placeholder="e.g. Network P1s"
					autocomplete="off"
					required
				/>
			</label>
			<label class="mt-3 flex items-center gap-2 text-sm">
				<input type="checkbox" name="shared" class="checkbox checkbox-sm" bind:checked={viewShared} />
				Share with team
			</label>
			<p class="mt-1 text-xs opacity-60">Saving an existing name of yours replaces it.</p>
			{#if form?.viewError}<div class="alert alert-error alert-sm mt-3 text-sm">{form.viewError}</div>{/if}
			<div class="modal-action">
				<button type="button" class="btn btn-ghost btn-sm" onclick={() => (saveOpen = false)}>Cancel</button>
				<button type="submit" class="btn btn-primary btn-sm" disabled={!viewName.trim()}>Save view</button>
			</div>
		</form>
	</div>
{/if}

{#if canBulk && selected.size > 0}
	<form
		method="POST"
		action={namedAction('bulk')}
		use:enhance={bulkEnhance}
		class="alert bg-base-100 shadow-md mb-3 flex flex-wrap items-center gap-2"
	>
		<span class="font-semibold">{selected.size} selected</span>
		<input type="hidden" name="ids" value={selectedIds} />
		<input type="hidden" name="refs" value={selectedRefs} />
		<input type="hidden" name="my_id" value={user?.user_id ?? ''} />
		<select
			name="op"
			class="select select-sm select-bordered w-auto"
			bind:value={bulkOp}
			onchange={() => (opTouched = true)}
			aria-label="assignment"
		>
			<option value="assign_me">assign to me</option>
			<option value="unassign">unassign</option>
			<option value="none">— leave assignment —</option>
		</select>
		<select name="priority" class="select select-sm select-bordered w-auto" bind:value={bulkPriority} onchange={syncOp} aria-label="set priority">
			<option value="">set priority…</option>
			{#each PRIORITIES as p (p)}<option value={p}>{p}</option>{/each}
		</select>
		<select name="status" class="select select-sm select-bordered w-auto" bind:value={bulkStatus} onchange={syncOp} aria-label="set status">
			<option value="">set status…</option>
			{#each statuses as s (s.name)}
				<option value={s.name}>{s.label}</option>
			{/each}
		</select>
		<input
			name="comment"
			class="input input-sm input-bordered w-56 {commentOrphan ? 'input-warning' : ''}"
			placeholder="comment with status"
			aria-label="Comment with status change"
			autocomplete="off"
			bind:value={bulkComment}
		/>
		<span class="badge badge-soft {bulkPlan.length ? 'badge-primary' : 'badge-ghost'}" aria-live="polite">
			Will: {bulkPlan.length ? bulkPlan.join(' · ') : 'nothing yet'}
		</span>
		<button class="btn btn-sm btn-primary" type="submit" disabled={!bulkPlan.length || commentOrphan}>Apply</button>
		<button type="button" class="btn btn-ghost btn-xs opacity-70" onclick={clearSelection}>
			Clear
			<Icon name="x" class="size-3" />
		</button>
		{#if commentOrphan}<span class="text-warning text-sm">A comment is saved only with a status change.</span>{/if}
		{#if form?.bulkError}<span class="text-error text-sm">{form.bulkError}</span>{/if}
	</form>
{/if}

{#if freshActivity}
	<div class="mb-3 flex justify-center" aria-live="polite">
		<button class="btn btn-xs btn-soft btn-info rounded-full" onclick={refresh} disabled={refreshing}>
			<Icon name="refresh" class="size-3 {refreshing ? 'animate-spin' : ''}" />
			New ticket activity available — Refresh
		</button>
	</div>
{/if}

{#if data.denied}
	<div class="alert alert-warning">Tickets are staff-only. Your requester portal is the
		<a class="link" href="/catalog">catalog</a>.</div>
{:else if data.broken}
	<div class="alert alert-error">
		Ticket search is unreachable right now.{data.brokenDetail ? ` (${data.brokenDetail})` : ''}
	</div>
{:else if data.rows.length === 0}
	<div class="card bg-base-100 shadow-sm p-8 text-center">
		<p class="opacity-70">{data.cursor ? 'No more tickets past this page.' : 'Nothing matches this view.'}</p>
		<div class="mt-3 flex justify-center gap-2">
			{#if data.cursor}<a class="btn btn-sm" href={newerHref}>{pagerLabels[0]}</a>{/if}
			{#if filtersActive}<a class="btn btn-sm btn-ghost" href={clearFiltersHref}>Clear filters</a>{/if}
			{#if data.openOnly}<a class="btn btn-sm btn-ghost" href={qs({ view: 'all' })}>Include closed</a>{/if}
		</div>
	</div>
{:else if kanban}
	<TicketBoard
		rows={data.rows}
		{statuses}
		edges={data.schema?.edges}
		{canMove}
		{statusLabel}
		{dueInfo}
		onWrite={quiet}
	/>
	{@render pager()}
{:else}
	<div class="overflow-x-auto rounded-box border border-base-300 bg-base-100 shadow-sm">
		<table class="table table-zebra table-sm">
			<thead>
				<tr>
					{#if canBulk}<th class="w-8"><input type="checkbox" class="checkbox checkbox-sm" checked={allSelected} onchange={toggleAll} aria-label="select all" /></th>{/if}
					{@render sortTh('Number', 'number', '')}
					<th>Title</th>
					<th>Status</th>
					{@render sortTh('Priority', 'priority', '')}
					<th class="whitespace-nowrap">Queue / group</th>
					<th class="whitespace-nowrap">SLA / due</th>
					<th>Assignee</th>
					<th>Requester</th>
					{@render sortTh('Updated', 'updated_at', 'text-right')}
				</tr>
			</thead>
			<tbody>
				{#each data.rows as t, i (t.id)}
					{@const due = dueInfo(t)}
					<tr class={i === cursorIdx ? 'bg-base-300' : 'hover'} data-row-idx={i}>
						{#if canBulk}
							<td><input type="checkbox" class="checkbox checkbox-sm" checked={selected.has(t.id)} onchange={() => toggle(t.id)} aria-label={`select ${t.number}`} /></td>
						{/if}
						<td class="font-mono whitespace-nowrap"><a class="link link-hover" href={`/tickets/${t.number}`}>{t.number}</a></td>
						<td class="max-w-md">
							<a class="link link-hover" href={`/tickets/${t.number}`}>{t.title}</a>
							{#if t.category || t.tags?.length}
								<div class="mt-0.5 flex flex-wrap gap-1">
									{#if t.category}
										<a class="badge badge-outline badge-xs" href={qs({ category: t.category })} title="filter by category"
											>{t.category}{t.subcategory ? ` / ${t.subcategory}` : ''}</a
										>
									{/if}
									{#each t.tags ?? [] as tag (tag)}
										<a class="badge badge-ghost badge-xs" href={qs({ tag })} title="filter by tag">#{tag}</a>
									{/each}
								</div>
							{/if}
						</td>
						<td><span class="badge badge-outline badge-sm whitespace-nowrap {ticketStatusTone(t.status_category)}"
								>{t.status.replaceAll('_', ' ')}</span></td>
						<td><span class="badge badge-sm {priorityTone(t.priority)}">{t.priority}</span></td>
						<td class="whitespace-nowrap">
							{t.queue_name || t.group_name || '—'}
							{#if t.queue_name && t.group_name}<div class="text-xs opacity-60">{t.group_name}</div>{/if}
						</td>
						<td class="whitespace-nowrap" title={t.due_at ?? undefined}>
							{#if due}<span class={due.tone}>{due.label}</span>{:else}<span class="opacity-40">—</span>{/if}
						</td>
						<td class={t.assignee_name ? '' : 'opacity-50 italic'}>{t.assignee_name ?? 'unassigned'}</td>
						<td>{t.requester_name ?? '—'}</td>
						<td class="text-right whitespace-nowrap opacity-70">{ago(t.updated_at ?? t.created_at)}</td>
					</tr>
				{/each}
			</tbody>
		</table>
	</div>
	{@render pager()}
{/if}
