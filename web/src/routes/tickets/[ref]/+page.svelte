<script lang="ts">
	import { deserialize, enhance, type SubmitFunction } from '$app/forms';
	import { invalidateAll } from '$app/navigation';
	import { untrack } from 'svelte';
	import type { ActionData, PageData } from './$types';
	import type { PresenceEntry } from './+page.server';
	import type { TicketComment, ActivityRow, SLATimer } from '#lib/types';
	import { priorityTone, ticketStatusTone } from '#lib/badges';
	import { enhanceForm } from '#lib/enhance';
	import PageHeader from '#lib/components/PageHeader.svelte';
	import Icon from '#lib/components/Icon.svelte';
	import Markdown from '#lib/components/Markdown.svelte';
	import MarkdownEditor from '#lib/components/MarkdownEditor.svelte';
	import CommentComposer from './CommentComposer.svelte';
	import TicketProperties from './TicketProperties.svelte';
	import { fmtDateTime } from '#lib/time';

	interface Props {
		data: PageData;
		form: ActionData;
	}
	let { data, form: actionForm }: Props = $props();

	/** actionFail types its extra values loosely, so name the fields this page reads back. */
	type FormResult = {
		conflict?: boolean;
		c_error?: string;
		t_error?: string;
		f_error?: string;
		f_warning?: string;
		s_error?: string;
		wd_error?: string;
		m_error?: string;
		cl_error?: string;
		tl_error?: string;
		l_error?: string;
		r_error?: string;
		a_error?: string;
		ci_error?: string;
		w_error?: string;
	};
	const form = $derived(actionForm as FormResult | null | undefined);

	const detail = $derived(data.detail);
	const t = $derived(detail?.ticket);
	const user = $derived(data.user);
	const staff = $derived(
		!!user?.permissions?.some((p) => p === '*' || p === 'tickets:transition')
	);
	const canComment = $derived(
		!!user?.permissions?.some((p) => p === '*' || p === 'tickets:update')
	);
	const canLinkCI = $derived(
		!!user?.permissions?.some((p) => p === '*' || p === 'cmdb:write')
	);
	const isRequester = $derived(!!t && !!user?.user_id && t.requester_id === user.user_id);
	const rateable = $derived(
		['resolved', 'closed', 'canceled', 'fulfilled'].includes(t?.status_category ?? '') ||
			['resolved', 'closed', 'canceled', 'fulfilled'].includes(t?.status ?? '')
	);
	const isIncident = $derived(!!t && (t.ticket_type === 'incident' || t.number.startsWith('INC-')));
	// The API only lets the requester withdraw while approval is pending.
	const canWithdraw = $derived(isRequester && t?.status === 'awaiting_approval');
	const crumbs = $derived(
		t
			? staff
				? [{ label: 'Tickets', href: '/tickets' }, { label: t.number }]
				: [{ label: 'Help Portal', href: '/portal' }, { label: t.number }]
			: []
	);

	function sizeLabel(n: number): string {
		if (!Number.isFinite(n) || n < 0) return '';
		if (n < 1024) return `${n} B`;
		if (n < 1024 * 1024) return `${Math.round(n / 102.4) / 10} KB`;
		return `${Math.round(n / (1024 * 102.4)) / 10} MB`;
	}
	const headline = $derived(
		t
			? `${t.requester_name ?? 'unknown'} · opened ${fmtDateTime(t.created_at, 'short')} · updated ${t.updated_at ? fmtDateTime(t.updated_at, 'short') : '—'}${t.assignee_name ? ` · assigned to ${t.assignee_name}` : ''}`
			: ''
	);

	// ---- stale-write detection: 409/412 from an action, or a live SSE nudge ----
	let stale = $state(false);
	// The banner carries the conflict message; inline errors stay quiet for it.
	const formConflict = $derived(!!form && 'conflict' in form && !!form.conflict);
	// Our own writes come back over SSE too; ignore echoes right after them.
	let lastLocalWrite = 0;
	$effect(() => {
		const onUpdated = (e: Event) => {
			const p = (e as CustomEvent<{ entity_type?: string; entity_ref?: string; entity_id?: string }>).detail;
			const cur = data.detail?.ticket;
			if (!cur || !p || (p.entity_type && p.entity_type !== 'ticket')) return;
			if (p.entity_ref !== cur.number && p.entity_ref !== cur.id && p.entity_id !== cur.id) return;
			if (Date.now() - lastLocalWrite < 5000) return;
			stale = true;
		};
		window.addEventListener('qt:entity-updated', onUpdated);
		return () => window.removeEventListener('qt:entity-updated', onUpdated);
	});
	let reloading = $state(false);
	async function reloadLatest() {
		reloading = true;
		try {
			await invalidateAll();
			stale = false;
		} finally {
			reloading = false;
		}
	}

	/** enhanceForm plus local-write marking (so SSE echoes are ignored) and the stale banner on a conflict. */
	function submit(opts: { onOk?: (data: Record<string, unknown> | undefined) => void; reset?: boolean; pending?: (p: boolean) => void } = {}): SubmitFunction {
		const inner = enhanceForm({
			reset: opts.reset ?? true,
			onSuccess: opts.onOk,
			onPending: (p) => {
				lastLocalWrite = Date.now();
				opts.pending?.(p);
			}
		});
		return async (input) => {
			const after = await inner(input);
			if (!after) return;
			return async (o) => {
				if (o.result.type === 'failure' && o.result.data?.conflict) stale = true;
				await after(o);
			};
		};
	}

	// ---- inline title / description editing ----
	let editing = $state(false);
	let draftTitle = $state('');
	let draftDescription = $state('');
	function startEdit() {
		if (!t) return;
		draftTitle = t.title;
		draftDescription = t.description ?? '';
		editing = true;
	}
	let withdrawOpen = $state(false);
	let mergeOpen = $state(false);
	const lastCommentId = $derived((detail?.comments ?? []).at(-1)?.id ?? '');
	const userName = $derived(user?.name || user?.email || 'Support');

	// ---- presence: SSR reports "viewing"; the page keeps it alive (entries expire after 45s) ----
	let livePresence = $state<PresenceEntry[] | null>(null);
	$effect(() => {
		void data.presence;
		untrack(() => (livePresence = null));
	});
	const peers = $derived((livePresence ?? data.presence ?? []).filter((p) => p.user_id !== user?.user_id));
	let lastTyping = 0;
	async function heartbeat(state: 'viewing' | 'typing') {
		if (document.visibilityState !== 'visible') return;
		const body = new FormData();
		body.set('state', state);
		try {
			const res = await fetch('?/presence', { method: 'POST', body, headers: { 'x-sveltekit-action': 'true' } });
			const result = deserialize(await res.text());
			if (result.type === 'success') {
				livePresence = ((result.data as { presence?: PresenceEntry[] } | undefined)?.presence ?? []);
			}
		} catch {
			/* presence is best-effort */
		}
	}
	function onTyping() {
		if (Date.now() - lastTyping < 15_000) return;
		lastTyping = Date.now();
		void heartbeat('typing');
	}
	$effect(() => {
		if (!staff || !t) return;
		const id = setInterval(() => void heartbeat('viewing'), 30_000);
		return () => clearInterval(id);
	});

	// ---- routing & automation trace ----
	// GET /tickets/{id}/explain returns one `executions` list; `phase` tells routing from automation.
	const traceRouting = $derived((data.explain?.executions ?? []).filter((e) => e.phase !== 'automation'));
	const traceAutomation = $derived((data.explain?.executions ?? []).filter((e) => e.phase === 'automation'));
	const slaPolicies = $derived([...new Set(data.sla.map((timer) => timer.policy).filter(Boolean))]);
	function appliedText(v: unknown): string {
		if (v == null) return '';
		if (typeof v === 'string' || typeof v === 'number' || typeof v === 'boolean') return String(v);
		try {
			return JSON.stringify(v);
		} catch {
			return '';
		}
	}

	// ---- watchers ----
	const me = $derived(data.participants.find((p) => p.user_id === user?.user_id));
	const watching = $derived(!!me);

	// ---- transitions ----
	let confirmTo = $state<string | null>(null);
	const confirmTr = $derived((detail?.transitions ?? []).find((tr) => tr.to === confirmTo) ?? null);
	const blockedReasons = $derived(
		(detail?.transitions ?? []).flatMap((tr) => {
			const fillable = (tr.missing_fields ?? []).filter((m) => m.startsWith('custom.'));
			const gaps = (tr.missing_fields ?? []).filter((m) => !m.startsWith('custom.'));
			const open = tr.allowed || (fillable.length > 0 && gaps.length === 0);
			if (open) return [];
			const why = (tr.reasons ?? []).join('; ') || (gaps.length ? `needs ${gaps.join(', ')}` : 'not available right now');
			return [{ to: tr.to, label: tr.label, why }];
		})
	);
	const slug = (s: string) => s.replace(/[^a-z0-9_-]/gi, '-');

	// ---- SLA: live countdown to the wall-clock due time ----
	let now = $state(Date.now());
	$effect(() => {
		const id = setInterval(() => (now = Date.now()), 30_000);
		return () => clearInterval(id);
	});
	function span(mins: number): string {
		const m = Math.max(0, Math.round(mins));
		if (m < 60) return `${m}m`;
		const h = Math.floor(m / 60);
		if (h < 48) return `${h}h ${String(m % 60).padStart(2, '0')}m`;
		return `${Math.floor(h / 24)}d ${h % 24}h`;
	}
	function slaView(timer: SLATimer): { label: string; tone: 'error' | 'warning' | 'primary' | 'success' | 'neutral'; pct: number } {
		const due = timer.due_at ? new Date(timer.due_at).getTime() : NaN;
		const breached = timer.state === 'breached' || !!timer.breached_at || (timer.state === 'running' && due < now);
		if (timer.state === 'completed') {
			return { label: timer.late ? 'met late' : 'met', tone: timer.late ? 'warning' : 'success', pct: 100 };
		}
		if (timer.state === 'cancelled') return { label: 'cancelled', tone: 'neutral', pct: 0 };
		if (breached) {
			const since = timer.breached_at ? new Date(timer.breached_at).getTime() : due;
			return { label: Number.isFinite(since) ? `breached ${span((now - since) / 60000)} ago` : 'breached', tone: 'error', pct: 100 };
		}
		if (timer.state === 'paused') return { label: `paused · ${span(timer.remaining_minutes)} left`, tone: 'neutral', pct: timer.elapsed_percent };
		const left = Number.isFinite(due) ? `breaches in ${span((due - now) / 60000)}` : `${span(timer.remaining_minutes)} left`;
		return { label: left, tone: timer.warned ? 'warning' : 'primary', pct: timer.elapsed_percent };
	}
	const progressTone = {
		error: 'progress-error',
		warning: 'progress-warning',
		primary: 'progress-primary',
		success: 'progress-success',
		neutral: ''
	} as const;

	// ---- AI summary (on demand) ----
	let summary = $state<{ text: string; engine: string } | null>(null);
	let summarizing = $state(false);

	// ---- timeline: comments and audit rows interleaved by time ----
	type TimelineItem =
		| { kind: 'comment'; at: string; who: string; body: string; internal: boolean }
		| { kind: 'activity'; at: string; who: string; action: string; field?: string; from?: string; to?: string };
	const comments = $derived<TimelineItem[]>(
		(data.detail?.comments ?? [])
			.filter((c: TicketComment) => c.visibility !== 'internal' || staff)
			.map((c: TicketComment) => ({
				kind: 'comment' as const,
				at: c.created_at,
				who: c.author_name || 'unknown',
				body: c.body,
				internal: c.visibility === 'internal'
			}))
	);
	const activities = $derived<TimelineItem[]>(
		data.activities.map((a: ActivityRow) => ({
			kind: 'activity' as const,
			at: a.created_at,
			who: a.actor_email ?? a.via ?? 'system',
			action: a.action,
			field: a.field || undefined,
			from: a.old_value || undefined,
			to: a.new_value || undefined
		}))
	);
	const timeline = $derived<TimelineItem[]>(
		data.detail ? [...comments, ...activities].sort((a, b) => (a.at < b.at ? -1 : 1)) : []
	);
	let tlFilter = $state<'all' | 'comments' | 'audit'>('all');
	let newestFirst = $state(false);
	const shown = $derived.by(() => {
		const list = tlFilter === 'comments' ? comments : tlFilter === 'audit' ? activities : timeline;
		const sorted = [...list].sort((a, b) => (a.at < b.at ? -1 : 1));
		return newestFirst ? sorted.reverse() : sorted;
	});
	function verb(item: Extract<TimelineItem, { kind: 'activity' }>): string {
		if (item.action === 'created') return 'created the ticket';
		return item.action.replaceAll('_', ' ');
	}
</script>

<svelte:head>
	<title>{t ? `${t.number} · ` : ''}Tickets · quikticket</title>
</svelte:head>

{#if !detail}
	<div class="alert alert-warning">
		Ticket not found{data.status === 403 ? ' (or visible only to staff)' : ''}.
		<a class="btn btn-sm btn-ghost" href={staff ? '/tickets' : '/portal'}>{staff ? 'Back to list' : 'Back to the portal'}</a>
	</div>
{:else if detail && t}
	<PageHeader title={t.title} description={headline} breadcrumbs={crumbs}>
		{#snippet badge()}
			<span class="badge badge-outline">{t.ticket_type_label ?? t.ticket_type}</span>
			<span class="badge {ticketStatusTone(t.status_category || t.status)}">{t.status.replaceAll('_', ' ')}</span>
			<span class="badge {priorityTone(t.priority)}">{t.priority}</span>
		{/snippet}
		{#snippet actions()}
			{#if staff && !editing}
				<button type="button" class="btn btn-sm btn-ghost gap-1" onclick={startEdit}>
					<Icon name="edit" class="size-4" /> Edit title / description
				</button>
			{/if}
			{#if staff && !t.merged_into_id}
				<button type="button" class="btn btn-sm btn-ghost gap-1" onclick={() => (mergeOpen = !mergeOpen)}>
					Merge duplicate
				</button>
			{/if}
			{#if staff && isIncident}
				<a class="btn btn-sm btn-outline btn-error gap-1" href="/incidents?declare={encodeURIComponent(t.number)}">
					<Icon name="flame" class="size-4" /> Declare major incident
				</a>
			{/if}
			{#if canWithdraw && !withdrawOpen}
				<button type="button" class="btn btn-sm btn-outline" onclick={() => (withdrawOpen = true)}>Withdraw request</button>
			{/if}
		{/snippet}
	</PageHeader>

	{#if stale}
		<div class="alert alert-warning mb-4" role="status">
			<Icon name="alert-triangle" class="size-5" />
			<span>This ticket was updated elsewhere. Reload to see the latest version — anything you typed stays put.</span>
			<button type="button" class="btn btn-sm" onclick={reloadLatest} disabled={reloading}>
				<Icon name="refresh" class="size-4" /> Reload latest
			</button>
		</div>
	{/if}

	{#if staff && peers.length > 0}
		<div class="mb-4 flex flex-wrap items-center gap-2 text-sm" role="status" aria-live="polite" data-testid="presence-peers">
			<Icon name="users" class="size-4 opacity-70" />
			{#each peers as p (p.user_id)}
				<span class="badge gap-1 {p.state === 'typing' ? 'badge-warning' : 'badge-info badge-outline'}"
					title={p.state === 'typing' ? `${p.name} is writing a reply` : `${p.name} has this ticket open`}>
					{#if p.state === 'typing'}<Icon name="edit" class="size-3" />{:else}<Icon name="eye" class="size-3" />{/if}
					{p.name || 'Another agent'} · {p.state === 'typing' ? 'replying' : 'viewing'}
				</span>
			{/each}
		</div>
	{/if}

	{#if t.merged_into_id || t.merged_into_number}
		<div class="alert alert-info mb-4">
			<span>This duplicate ticket was merged into <a class="link font-semibold" href="/tickets/{t.merged_into_number || t.merged_into_id}">{t.merged_into_number || t.merged_into_id}</a>.</span>
		</div>
	{/if}

	{#if staff && mergeOpen}
		<form method="POST" action="?/merge" use:enhance={submit({ onOk: () => (mergeOpen = false) })}
			class="card bg-base-100 shadow-sm p-4 mb-4 flex flex-col gap-2">
			<label class="text-sm font-medium" for="merge-into">Merge {t.number} into canonical ticket</label>
			{#if form?.m_error}<div class="alert alert-error alert-sm">{form.m_error}</div>{/if}
			<div class="grid gap-2 sm:grid-cols-2">
				<input id="merge-into" name="into" class="input input-sm input-bordered w-full" placeholder="Target ticket (e.g. INC-1001)" required />
				<input name="reason" class="input input-sm input-bordered w-full" placeholder="Reason (optional)" aria-label="Merge reason" />
			</div>
			<p class="text-xs text-muted">Watchers, attachments, and CIs move to the target ticket; this duplicate is closed and its SLA timers are canceled.</p>
			<div class="flex gap-2">
				<button class="btn btn-sm btn-primary">Confirm merge</button>
				<button type="button" class="btn btn-sm btn-ghost" onclick={() => (mergeOpen = false)}>Cancel</button>
			</div>
		</form>
	{/if}

	{#if canWithdraw && withdrawOpen}
		<form method="POST" action="?/withdraw" use:enhance={submit({ onOk: () => (withdrawOpen = false) })}
			class="card bg-base-100 shadow-sm p-4 mb-4 flex flex-col gap-2">
			<label class="text-sm font-medium" for="withdraw-reason">Why are you withdrawing this request?</label>
			{#if form?.wd_error}<div class="alert alert-error alert-sm">{form.wd_error}</div>{/if}
			<textarea id="withdraw-reason" name="reason" rows="2" class="textarea textarea-bordered w-full" required
				placeholder="e.g. no longer needed"></textarea>
			<div class="flex gap-2">
				<button class="btn btn-sm btn-error">Withdraw</button>
				<button type="button" class="btn btn-sm btn-ghost" onclick={() => (withdrawOpen = false)}>Keep it open</button>
			</div>
		</form>
	{/if}

	<div class="grid gap-4 lg:grid-cols-[minmax(0,1fr)_340px]">
		<div class="space-y-4 min-w-0">
			{#if editing && staff}
				<form method="POST" action="?/fields" use:enhance={submit({ onOk: () => (editing = false), reset: false })}
					class="card bg-base-100 shadow-sm p-5 flex flex-col gap-3">
					{#if form?.f_error && !formConflict}<div class="alert alert-error alert-sm">{form.f_error}</div>{/if}
					<input type="hidden" name="version" value={t.version} />
					<input type="hidden" name="orig_title" value={t.title} />
					<input type="hidden" name="orig_description" value={t.description ?? ''} />
					<label class="flex flex-col gap-1 text-sm">
						<span class="font-medium">Title</span>
						<input name="title" class="input input-bordered w-full" bind:value={draftTitle} required />
					</label>
					<MarkdownEditor name="description" label="Description" bind:value={draftDescription} rows={8} />
					<div class="flex gap-2">
						<button class="btn btn-sm btn-primary">Save</button>
						<button type="button" class="btn btn-sm btn-ghost" onclick={() => (editing = false)}>Cancel</button>
					</div>
				</form>
			{:else if t.description}
				<div class="card bg-base-100 shadow-sm p-5">
					<Markdown source={t.description} />
				</div>
			{:else if staff}
				<div class="card bg-base-100 shadow-sm p-5 text-sm text-muted">No description.</div>
			{/if}

			<div class="card bg-base-100 shadow-sm p-5">
				<div class="flex flex-wrap items-center gap-2 mb-3">
					<h2 class="font-semibold mr-auto">Activity</h2>
					<div class="join" role="group" aria-label="Filter activity">
						<button type="button" class="btn btn-xs join-item {tlFilter === 'all' ? 'btn-active' : ''}"
							aria-pressed={tlFilter === 'all'} onclick={() => (tlFilter = 'all')}>All ({timeline.length})</button>
						<button type="button" class="btn btn-xs join-item {tlFilter === 'comments' ? 'btn-active' : ''}"
							aria-pressed={tlFilter === 'comments'} onclick={() => (tlFilter = 'comments')}>Comments ({comments.length})</button>
						<button type="button" class="btn btn-xs join-item {tlFilter === 'audit' ? 'btn-active' : ''}"
							aria-pressed={tlFilter === 'audit'} onclick={() => (tlFilter = 'audit')}>Audit ({activities.length})</button>
					</div>
					<button type="button" class="btn btn-xs btn-ghost gap-1" onclick={() => (newestFirst = !newestFirst)}
						title="Change sort order">
						<Icon name="sort" class="size-3.5" />{newestFirst ? 'Newest first' : 'Oldest first'}
					</button>
				</div>
				<ul class="flex flex-col gap-2.5 max-h-[32rem] overflow-y-auto pr-2">
					{#each shown as item, i (`${item.kind}-${item.at}-${i}`)}
						<li>
							{#if item.kind === 'comment'}
								<div class="p-3 {item.internal ? 'surface-note' : 'surface-subtle'}">
									<div class="text-xs text-muted flex flex-wrap items-center gap-1.5 mb-1">
										<span class="font-medium text-base-content">{item.who}</span>
										<span>· {fmtDateTime(item.at, 'short')}</span>
										{#if item.internal}
											<span class="badge badge-warning badge-xs gap-1"><Icon name="lock" class="size-3" />internal</span>
										{/if}
									</div>
									<Markdown source={item.body} />
								</div>
							{:else}
								<div class="text-xs text-muted flex flex-wrap items-baseline gap-1 px-1">
									<span>{fmtDateTime(item.at, 'short')} · {item.who} {verb(item)}</span>
									{#if item.field}
										<span class="font-mono">{item.field}:</span>
										{#if item.from}<span class="line-through opacity-70">{item.from}</span><span aria-hidden="true">→</span>{/if}
										{#if item.to}<span class="font-medium text-base-content">{item.to}</span>{/if}
									{:else if item.to && item.action !== 'created'}
										<span class="font-medium text-base-content">{item.to}</span>
									{/if}
								</div>
							{/if}
						</li>
					{:else}
						<li class="text-sm text-muted">Nothing here yet.</li>
					{/each}
				</ul>

				{#if canComment}
					<CommentComposer
						ticket={t}
						{staff}
						kbSuggestions={data.kbSuggestions ?? []}
						macros={data.macros ?? []}
						triageCi={data.triage?.ci}
						{lastCommentId}
						{userName}
						error={form?.c_error}
						{submit}
						onTyping={staff ? onTyping : undefined}
					/>
				{/if}
			</div>
		</div>

		<div class="space-y-4">
			<!-- 1. workflow -->
			{#if staff || detail.transitions.some((tr) => tr.allowed)}
				<div class="card bg-base-100 shadow-sm p-4">
					<h3 class="font-semibold mb-2 text-sm">Move ticket</h3>
					{#if form?.t_error && !formConflict}<div class="alert alert-error alert-sm mb-2">{form.t_error}</div>{/if}
					<div class="flex flex-wrap gap-2">
						{#each detail.transitions as tr (tr.to)}
							{@const blocked = blockedReasons.find((b) => b.to === tr.to)}
							{#if !blocked}
								<button
									type="button"
									class="btn btn-sm {tr.to === 'resolved' || tr.to === 'closed' || tr.to === 'canceled' ? 'btn-outline' : 'btn-primary'}"
									aria-expanded={confirmTo === tr.to}
									onclick={() => (confirmTo = tr.to)}>{tr.label}</button
								>
							{:else}
								<button
									type="button"
									class="btn btn-sm btn-ghost border border-dashed border-base-300 opacity-60 cursor-not-allowed"
									aria-disabled="true"
									aria-describedby="why-{slug(tr.to)}"
									title={blocked.why}>{tr.label}</button
								>
							{/if}
						{:else}
							<p class="text-sm text-muted">No moves available from here.</p>
						{/each}
					</div>
					{#if blockedReasons.length > 0}
						<ul class="mt-2 space-y-0.5 text-xs text-muted">
							{#each blockedReasons as b (b.to)}
								<li id="why-{slug(b.to)}"><span class="font-medium">{b.label}:</span> {b.why}</li>
							{/each}
						</ul>
					{/if}
					{#if confirmTr}
						<form method="POST" action="?/transition" use:enhance={submit({ onOk: () => (confirmTo = null) })}
							class="mt-3 border-t border-base-300 pt-3">
							<input type="hidden" name="to" value={confirmTr.to} />
							<input type="hidden" name="expected_version" value={t.version} />
							{#if ['resolved', 'closed', 'canceled', 'fulfilled'].includes(confirmTr.to)}
								<input type="hidden" name="confirm" value="1" />
							{/if}
							<p class="text-sm mb-2">
								Move to <strong>{confirmTr.to.replaceAll('_', ' ')}</strong>?
							</p>
							{#each (confirmTr.missing_fields ?? []).filter((m) => m.startsWith('custom.')) as m (m)}
								{@const key = m.slice('custom.'.length)}
								{@const def = data.fieldDefs.find((f) => f.key === key)}
								<label class="block text-sm mb-2">
									<span class="opacity-70">{def?.label ?? key}</span>
									{#if def?.kind === 'select' && (def.options?.length ?? 0) > 0}
										<select name={`field_${key}`} class="select select-sm select-bordered w-full" required>
											<option value="">choose…</option>
											{#each def.options as o (o.value)}
												<option value={o.value}>{o.label}</option>
											{/each}
										</select>
									{:else}
										<input
											name={`field_${key}`}
											class="input input-sm input-bordered w-full"
											placeholder={def?.help_text ?? key}
											required
										/>
									{/if}
								</label>
							{/each}
							<input name="comment" class="input input-sm input-bordered w-full mb-2"
								aria-label="Transition note"
								placeholder={confirmTr.comment_required ? 'note (required for this move)' : 'note (optional)'}
								required={!!confirmTr.comment_required} />
							<div class="flex gap-2">
								<button class="btn btn-sm btn-primary">Confirm</button>
								<button class="btn btn-sm btn-ghost" type="button" onclick={() => (confirmTo = null)}>Cancel</button>
							</div>
						</form>
					{/if}
				</div>
			{/if}

			<!-- 2. properties & assignment -->
			<TicketProperties
				ticket={t}
				{staff}
				userId={user?.user_id ?? ''}
				assignables={data.assignables}
				fieldDefs={data.fieldDefs}
				triageCategory={data.triage?.category}
				error={form?.f_error && !formConflict && !editing ? form.f_error : undefined}
				warning={form?.f_warning}
				{submit}
			/>

			<!-- 2b. Checklist & Time Tracking -->
			{#if staff || (data.checklist ?? []).length > 0}
				<div class="card bg-base-100 shadow-sm p-4">
					<h3 class="font-semibold mb-2 text-sm flex items-center justify-between">
						<span>Checklist</span>
						{#if (data.checklist ?? []).length > 0}
							<span class="badge badge-xs badge-ghost">
								{(data.checklist ?? []).filter((c) => c.done_at).length}/{(data.checklist ?? []).length}
							</span>
						{/if}
					</h3>
					{#if form?.cl_error}<div class="alert alert-error alert-sm mb-2">{form.cl_error}</div>{/if}
					<ul class="space-y-1.5 text-sm">
						{#each data.checklist ?? [] as item (item.id)}
							<li class="flex items-center gap-2">
								<form method="POST" action="?/checklistToggle" use:enhance={submit({})}>
									<input type="hidden" name="item" value={item.id} />
									<input type="hidden" name="done" value={item.done_at ? '0' : '1'} />
									<button type="submit" class="checkbox checkbox-xs {item.done_at ? 'checkbox-primary' : ''}" aria-label="Toggle {item.title}">
										{#if item.done_at}✓{/if}
									</button>
								</form>
								<span class={item.done_at ? 'line-through opacity-60' : ''}>{item.title}</span>
								{#if item.required && !item.done_at}
									<span class="badge badge-warning badge-xs ml-auto">required</span>
								{/if}
							</li>
						{/each}
					</ul>
					{#if staff}
						<form method="POST" action="?/checklistAdd" use:enhance={submit({ reset: true })} class="mt-3 flex gap-1.5 items-center">
							<input name="title" class="input input-xs input-bordered flex-1" placeholder="Add checklist step…" aria-label="New checklist step" required />
							<label class="label cursor-pointer gap-1 text-xs">
								<input type="checkbox" name="required" class="checkbox checkbox-xs" />
								<span>Req</span>
							</label>
							<button class="btn btn-xs btn-ghost" type="submit">Add</button>
						</form>
					{/if}
				</div>
			{/if}

			{#if staff}
				<div class="card bg-base-100 shadow-sm p-4">
					<h3 class="font-semibold mb-2 text-sm flex items-center justify-between">
						<span>Work logs</span>
						<span class="badge badge-xs badge-ghost">
							{(data.timeEntries ?? []).reduce((acc, e) => acc + e.minutes, 0)}m total
						</span>
					</h3>
					{#if form?.tl_error}<div class="alert alert-error alert-sm mb-2">{form.tl_error}</div>{/if}
					{#if (data.timeEntries ?? []).length > 0}
						<ul class="space-y-1 text-xs mb-3 max-h-32 overflow-y-auto">
							{#each data.timeEntries ?? [] as entry (entry.id)}
								<li class="flex justify-between gap-2 border-b border-base-200 pb-1">
									<span><strong>{entry.minutes}m</strong> {entry.billable ? '(billable)' : ''} — {entry.note || 'work logged'}</span>
									<span class="opacity-60 shrink-0">{entry.user_name ?? ''}</span>
								</li>
							{/each}
						</ul>
					{/if}
					<form method="POST" action="?/logTime" use:enhance={submit({ reset: true })} class="flex flex-wrap gap-1.5 items-center">
						<input type="number" name="minutes" min="1" max="1440" class="input input-xs input-bordered w-20" placeholder="Mins" aria-label="Minutes worked" required />
						<input name="note" class="input input-xs input-bordered flex-1" placeholder="Work note…" aria-label="Work note" />
						<label class="label cursor-pointer gap-1 text-xs">
							<input type="checkbox" name="billable" class="checkbox checkbox-xs" />
							<span>Billable</span>
						</label>
						<button class="btn btn-xs btn-outline" type="submit">Log</button>
					</form>
				</div>
			{/if}

			<!-- 3. SLA -->
			{#if data.sla.length > 0}
				<div class="card bg-base-100 shadow-sm p-4">
					<h3 class="font-semibold mb-2 text-sm">SLA</h3>
					{#each data.sla as timer (timer.kind)}
						{@const v = slaView(timer)}
						<div class="mb-2">
							<div class="flex justify-between gap-2 text-xs">
								<span>{timer.kind.replaceAll('_', ' ')}</span>
								<span class={v.tone === 'error' ? 'text-error font-bold' : v.tone === 'warning' ? 'text-warning' : ''}>{v.label}</span>
							</div>
							<progress class="progress {progressTone[v.tone]} w-full h-2" value={Math.min(100, v.pct)} max="100"></progress>
							{#if timer.due_at && timer.state !== 'completed'}
								<div class="text-[11px] text-muted">due {fmtDateTime(timer.due_at, 'short')} · {timer.policy}</div>
							{/if}
						</div>
					{/each}
				</div>
			{/if}

			<!-- 3b. routing & automation trace -->
			{#if staff && data.explain}
				<details class="card bg-base-100 shadow-sm" data-testid="routing-trace">
					<summary class="cursor-pointer p-4 text-sm font-semibold flex items-center gap-2">
						<Icon name="sparkles" class="size-4" />
						<span class="mr-auto">Routing &amp; Automation Trace</span>
						<span class="badge badge-ghost badge-xs">{traceRouting.filter((e) => e.matched).length} rule{traceRouting.filter((e) => e.matched).length === 1 ? '' : 's'}</span>
						<span class="badge badge-ghost badge-xs">{traceAutomation.filter((e) => e.matched).length} run{traceAutomation.filter((e) => e.matched).length === 1 ? '' : 's'}</span>
					</summary>
					<div class="border-t border-base-300 p-4 pt-3 space-y-3 text-xs">
						<dl class="grid grid-cols-[auto_1fr] gap-x-3 gap-y-0.5">
							<dt class="text-muted">Queue</dt><dd>{data.explain.queue || '—'}</dd>
							<dt class="text-muted">Group</dt><dd>{data.explain.group || '—'}</dd>
							<dt class="text-muted">Assignee</dt><dd>{data.explain.assignee || '—'}</dd>
							<dt class="text-muted">Priority</dt><dd>{data.explain.priority || '—'}</dd>
							<dt class="text-muted">SLA policy</dt><dd>{slaPolicies.join(', ') || 'none matched'}</dd>
						</dl>
						{#each [{ label: 'Routing rules', rows: traceRouting }, { label: 'Automation runs', rows: traceAutomation }] as group (group.label)}
							<div>
								<h4 class="font-semibold uppercase opacity-70 mb-1">{group.label}</h4>
								<ul class="space-y-1.5">
									{#each group.rows as e (e.id)}
										<li class="surface-subtle p-2">
											<div class="flex flex-wrap items-center gap-1.5">
												<span class="badge badge-xs {e.matched ? 'badge-success' : 'badge-ghost'}">{e.matched ? 'matched' : 'skipped'}</span>
												<span class="font-medium">{e.rule_name || 'unnamed rule'}</span>
												<span class="ml-auto opacity-60">{fmtDateTime(e.created_at, 'short')}</span>
											</div>
											{#if e.reason}<p class="mt-0.5 opacity-70">{e.reason}</p>{/if}
											{#if e.applied && Object.keys(e.applied).length > 0}
												<div class="mt-1 flex flex-wrap gap-1">
													{#each Object.entries(e.applied) as [k, v] (k)}
														<span class="badge badge-outline badge-xs">{k}: {appliedText(v)}</span>
													{/each}
												</div>
											{/if}
										</li>
									{:else}
										<li class="opacity-60">None recorded.</li>
									{/each}
								</ul>
							</div>
						{/each}
					</div>
				</details>
			{/if}

			<!-- 4. AI assist -->
			{#if staff}
				<div class="card bg-base-100 shadow-sm p-4">
					<h3 class="font-semibold mb-2 text-sm flex items-center gap-1">
						<Icon name="sparkles" class="size-4" /> AI assist
						{#if data.triage}<span class="badge badge-ghost badge-xs">{data.triage.engine}</span>{/if}
					</h3>
					<form method="POST" action="?/summarize" class="mb-2"
						use:enhance={() => {
							summarizing = true;
							return async ({ result, update }) => {
								summarizing = false;
								if (result.type === 'success') {
									const d = result.data as { summary?: string; summary_engine?: string } | undefined;
									summary = { text: d?.summary ?? '', engine: d?.summary_engine ?? '' };
									return;
								}
								await update({ reset: false, invalidateAll: false });
							};
						}}>
						<button class="btn btn-sm btn-outline gap-1" disabled={summarizing}>
							{#if summarizing}<span class="loading loading-spinner loading-xs"></span>{/if}
							Summarize thread
						</button>
					</form>
					{#if form?.s_error}<div class="alert alert-error alert-sm mb-2">{form.s_error}</div>{/if}
					{#if summary}
						<div class="surface-subtle p-3 mb-2">
							<div class="text-xs text-muted mb-1 flex items-center justify-between">
								<span>Summary{summary.engine ? ` · ${summary.engine}` : ''}</span>
								<button type="button" class="btn btn-ghost btn-xs" aria-label="dismiss summary" onclick={() => (summary = null)}>
									<Icon name="x" class="size-3" />
								</button>
							</div>
							<Markdown source={summary.text || 'Nothing to summarize yet.'} />
						</div>
					{/if}
					{#if data.triage}
						<ul class="text-sm space-y-1">
							{#if data.triage.category}<li>category: <strong>{data.triage.category}</strong></li>{/if}
							{#if data.triage.ci}<li>likely CI: <a class="link" href="/cmdb/{encodeURIComponent(data.triage.ci)}">{data.triage.ci}</a></li>{/if}
							{#if data.triage.confidence}<li>confidence: {Math.round(data.triage.confidence * 100)}%</li>{/if}
						</ul>
					{/if}
					{#if data.similar.length > 0}
						<h4 class="text-xs font-semibold uppercase mt-3 opacity-70">Possible duplicates</h4>
						<ul class="text-sm">
							{#each data.similar as s (s.id)}
								<li>
									<a class="link" href="/tickets/{s.id}">{s.title.slice(0, 60)}</a>
									{#if s.extra}<span class="opacity-60">({s.extra})</span>{/if}
								</li>
							{/each}
						</ul>
					{/if}
					{#if data.kbSuggestions.length > 0}
						<h4 class="text-xs font-semibold uppercase mt-3 opacity-70">Resolve with…</h4>
						<ul class="text-sm space-y-1">
							{#each data.kbSuggestions as a (a.number)}
								<li><a class="link" href="/kb/{a.number}">{a.number}</a> — <a class="link link-hover" href="/kb/{a.number}">{a.title}</a></li>
							{/each}
						</ul>
					{/if}
				</div>
			{:else if data.kbSuggestions.length > 0}
				<div class="card bg-base-100 shadow-sm p-4">
					<h3 class="font-semibold mb-1 text-sm">Helpful articles</h3>
					<ul class="text-sm space-y-1">
						{#each data.kbSuggestions as a (a.number)}
							<li><a class="link link-hover" href="/kb/{a.number}">{a.title}</a></li>
						{/each}
					</ul>
				</div>
			{/if}

			<!-- 5. context -->
			{#if data.cis.length > 0 || canLinkCI}
				<div class="card bg-base-100 shadow-sm p-4">
					<h3 class="font-semibold mb-1 text-sm">Affected systems</h3>
					{#if form?.ci_error}<div class="alert alert-error alert-sm mb-2">{form.ci_error}</div>{/if}
					<ul class="mb-2 space-y-1 text-sm">
						{#each data.cis as ci (ci.id || ci.name)}
							<li class="flex items-center gap-1">
								<a class="link" href="/cmdb/{encodeURIComponent(ci.name)}">{ci.name}</a>
								{#if ci.ci_type}<span class="text-xs opacity-60">{ci.ci_type}</span>{/if}
								{#if canLinkCI}
									<form method="POST" action="?/unlinkci" use:enhance={submit()} class="ml-auto">
										<input type="hidden" name="ci" value={ci.name} />
										<button class="btn btn-ghost btn-xs" aria-label="unlink {ci.name}">Unlink</button>
									</form>
								{/if}
							</li>
						{:else}
							<li class="opacity-60">none linked</li>
						{/each}
					</ul>
					{#if canLinkCI}
						<form method="POST" action="?/linkci" use:enhance={submit()} class="flex gap-1">
							<input name="ci" class="input input-sm input-bordered min-w-0 flex-1" placeholder="CI name" aria-label="Configuration item to link" required />
							<button class="btn btn-sm btn-neutral">Link</button>
						</form>
					{/if}
				</div>
			{/if}

			<div class="card bg-base-100 shadow-sm p-4">
				<h3 class="font-semibold mb-1 text-sm">Links</h3>
				<ul class="text-sm space-y-1 mb-2">
					{#each detail.links as l (l.id)}
						<li class="flex items-center gap-1">
							<span class="badge badge-ghost badge-xs">{l.kind.replaceAll('_', ' ')}</span>
							<a class="link" href="/tickets/{l.target_number}">{l.target_number}</a>
							<span class="truncate opacity-70">{l.target_title}</span>
							{#if canComment}
								<form method="POST" action="?/unlink" use:enhance={submit()} class="ml-auto">
									<input type="hidden" name="link" value={l.id} />
									<button class="btn btn-ghost btn-xs" title="remove link" aria-label="remove link">
										<Icon name="x" class="size-3" />
									</button>
								</form>
							{/if}
						</li>
					{:else}
						<li class="opacity-60">none yet</li>
					{/each}
				</ul>
				{#if form?.l_error}<div class="alert alert-error alert-sm mb-2">{form.l_error}</div>{/if}
				{#if canComment}
					<form method="POST" action="?/link" use:enhance={submit()} class="flex gap-1">
						<input name="target" class="input input-sm input-bordered w-24" placeholder="INC-…" aria-label="ticket number to link" />
						<select name="kind" class="select select-sm select-bordered" aria-label="link kind">
							<option value="related_to">relates to</option>
							<option value="parent_of">parent of</option>
							<option value="child_of">child of</option>
							<option value="duplicate_of">duplicate of</option>
							<option value="caused_by">caused by</option>
						</select>
						<button class="btn btn-sm btn-neutral">Link</button>
					</form>
				{/if}
			</div>

			<div class="card bg-base-100 shadow-sm p-4">
				<h3 class="font-semibold mb-1 text-sm">Attachments</h3>
				{#if form?.a_error}<div class="alert alert-error alert-sm mb-2">{form.a_error}</div>{/if}
				<ul class="mb-2 space-y-1 text-sm">
					{#each data.attachments as a (a.id)}
						<li class="flex items-center gap-2">
							<a class="link truncate" href="/attachments/{encodeURIComponent(a.id)}">{a.file_name}</a>
							<span class="ml-auto shrink-0 text-xs opacity-60">{sizeLabel(a.size_bytes)}</span>
						</li>
					{:else}
						<li class="opacity-60">none yet</li>
					{/each}
				</ul>
				<form method="POST" action="?/upload" enctype="multipart/form-data" use:enhance={submit()} class="flex flex-col gap-2">
					<input type="file" name="file" class="file-input file-input-bordered file-input-sm w-full" required aria-label="file to attach" />
					<button class="btn btn-sm btn-neutral w-fit">Upload</button>
				</form>
			</div>

			<div class="card bg-base-100 shadow-sm p-4">
				<div class="flex items-center gap-2 mb-1">
					<h3 class="font-semibold text-sm mr-auto">Watchers</h3>
					{#if watching}<span class="badge badge-info badge-sm gap-1"><Icon name="eye" class="size-3" />Watching</span>{/if}
				</div>
				{#if form?.w_error}<div class="alert alert-error alert-sm mb-2">{form.w_error}</div>{/if}
				<ul class="text-sm space-y-1 mb-2">
					{#each data.participants as p (p.user_id)}
						<li class="flex items-center gap-2">
							<span class="truncate">{p.name || p.email}{p.user_id === user?.user_id ? ' (you)' : ''}</span>
							<span class="badge badge-ghost badge-xs ml-auto">{p.role}</span>
						</li>
					{:else}
						<li class="opacity-60">nobody yet</li>
					{/each}
				</ul>
				{#if me?.role === 'requester'}
					<p class="text-xs text-muted">You get updates as the requester.</p>
				{:else}
					<form method="POST" action="?/watch" use:enhance={submit()}>
						<input type="hidden" name="on" value={watching ? '0' : '1'} />
						<button class="btn btn-sm {watching ? 'btn-ghost' : 'btn-outline'} gap-1">
							<Icon name="eye" class="size-4" />{watching ? 'Stop watching' : 'Watch (email on updates)'}
						</button>
					</form>
				{/if}
			</div>

			{#if data.rating && (data.rating.count > 0 || (isRequester && rateable))}
				<div class="card bg-base-100 shadow-sm p-4">
					<h3 class="font-semibold mb-1 text-sm">
						Satisfaction
						{#if data.rating.count > 0}<span class="badge badge-ghost badge-xs">{data.rating.average.toFixed(1)} ★ · {data.rating.count}</span>{/if}
					</h3>
					{#if isRequester && rateable}
						{#if form?.r_error}<div class="alert alert-error alert-sm mb-2">{form.r_error}</div>{/if}
						{#if data.rating.your}
							<p class="text-sm">You rated this <strong>{data.rating.your.score} ★</strong> — rate again below.</p>
						{:else}
							<p class="text-sm opacity-70 mb-1">How did we do? Add an optional comment, then pick a star.</p>
						{/if}
						<form method="POST" action="?/rate" use:enhance={submit()} class="flex flex-col gap-2">
							<input name="comment" class="input input-sm input-bordered w-full" placeholder="optional comment"
								aria-label="rating comment"
								onkeydown={(e) => {
									if (e.key === 'Enter') e.preventDefault();
								}} />
							<div class="flex items-center gap-0.5">
								{#each [1, 2, 3, 4, 5] as s (s)}
									<button
										name="score"
										value={s}
										class="btn btn-ghost btn-sm px-1.5 text-lg {(data.rating.your?.score ?? 0) >= s ? 'text-warning' : 'opacity-50'}"
										aria-label="Rate {s} star{s === 1 ? '' : 's'}"
										title="Rate {s} star{s === 1 ? '' : 's'}">★</button
									>
								{/each}
							</div>
						</form>
					{:else if data.rating.count > 0}
						<p class="text-sm opacity-70">{data.rating.count} rating(s), average {data.rating.average.toFixed(1)} ★</p>
					{/if}
				</div>
			{/if}
		</div>
	</div>
{/if}
