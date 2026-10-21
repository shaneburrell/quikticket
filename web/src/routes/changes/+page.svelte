<script lang="ts">
	import { enhance, type SubmitFunction } from '$app/forms';
	import { enhanceForm } from '#lib/enhance';
	import PageHeader from '#lib/components/PageHeader.svelte';
	import type { ActionData, PageData } from './$types';
	import type { ChangeRow, MyApproval } from '#lib/types';
	import { fmtDateTime } from '#lib/time';

	interface Props {
		data: PageData;
		form?: ActionData;
	}

	let { data, form }: Props = $props();

	const states = ['draft', 'assess', 'schedule', 'approve', 'implement', 'verify', 'review', 'closed', 'cancelled'];
	const kinds = ['normal', 'standard', 'emergency'];
	const risks = ['low', 'moderate', 'high'];

	let viewMode = $state<'list' | 'calendar'>('list');
	let calendarHorizon = $state<14 | 30>(14);

	function stateBadge(s: string): string {
		switch (s) {
			case 'draft':
				return 'badge-ghost';
			case 'assess':
			case 'schedule':
				return 'badge-info';
			case 'approve':
				return 'badge-warning';
			case 'implement':
				return 'badge-primary';
			case 'verify':
			case 'review':
				return 'badge-info';
			case 'closed':
				return 'badge-success';
			default:
				return 'badge-error';
		}
	}

	function riskBadge(r: string): string {
		return r === 'high' ? 'badge-error' : r === 'moderate' ? 'badge-warning' : 'badge-ghost';
	}

	// "CHG-1001: subject" carries the ref the decision form needs
	function refOf(a: MyApproval): string {
		const m = /^(CHG-\d+)/.exec(a.subject);
		return m ? m[1] : '';
	}
	// catalog orders share the approval engine; they live under /orders
	function ordRefOf(a: MyApproval): string {
		const m = /^(ORD-\d+)/.exec(a.subject);
		return m ? m[1] : '';
	}

	const user = $derived(data.user);
	// PUT /change-models/{name} and PUT /releases/{name} both require change:approve.
	const canApprove = $derived(
		!!user?.permissions?.some((p) => p === '*' || p === 'change:approve')
	);

	let modelName = $state('');
	let modelDescription = $state('');
	let modelRisk = $state('low');
	let modelMins = $state('120');
	let modelImpl = $state('');
	let modelBackout = $state('');
	let modelApproval = $state(false);
	let modelActive = $state(true);

	let relName = $state('');
	let relDescription = $state('');
	let relDate = $state('');
	let relState = $state('planned');

	function editModel(m: (typeof data.models)[number]) {
		modelName = m.name;
		modelDescription = m.description ?? '';
		modelRisk = ['low', 'moderate', 'high'].includes(m.risk_cap) ? m.risk_cap : 'low';
		modelMins = String(m.max_duration_mins || 120);
		modelImpl = m.implementation_plan ?? '';
		modelBackout = m.backout_plan ?? '';
		modelApproval = !!m.requires_approval;
		modelActive = m.is_active !== false;
	}

	function editRelease(r: (typeof data.releases)[number]) {
		relName = r.name;
		relDescription = r.description ?? '';
		relDate = (r.planned_on ?? '').slice(0, 10);
		relState = r.state || 'planned';
	}

	// --- Change freeze windows ----------------------------------------------------
	const freezeNow = $derived(Date.now());
	const activeFreezes = $derived(
		data.freezes
			.filter((f) => new Date(f.ends_at).getTime() >= freezeNow)
			.slice()
			.sort((a, b) => new Date(a.starts_at).getTime() - new Date(b.starts_at).getTime())
	);
	function freezeLive(f: { starts_at: string; ends_at: string }): boolean {
		const t = Date.now();
		return new Date(f.starts_at).getTime() <= t && new Date(f.ends_at).getTime() >= t;
	}
	let browserOffset = $state('');
	$effect(() => {
		browserOffset = String(new Date().getTimezoneOffset());
	});
	/** Stamp the browser's UTC offset on submit so datetime-local is read in the user's clock. */
	function withBrowserOffset(opts: Parameters<typeof enhanceForm>[0] = {}): SubmitFunction {
		const base = enhanceForm(opts);
		return (input) => {
			input.formData.set('tz_offset', String(new Date().getTimezoneOffset()));
			return base(input);
		};
	}

	function dateLabel(iso?: string): string {
		return iso ? iso.slice(0, 10) : '—';
	}

	// --- Calendar timeline grouping & overlap detection ------------------------
	function intervalsOverlap(a: ChangeRow, b: ChangeRow): boolean {
		if (!a.scheduled_start || !b.scheduled_start || a.id === b.id) return false;
		const aStart = new Date(a.scheduled_start).getTime();
		const aEnd = a.scheduled_end ? new Date(a.scheduled_end).getTime() : aStart + 3600_000;
		const bStart = new Date(b.scheduled_start).getTime();
		const bEnd = b.scheduled_end ? new Date(b.scheduled_end).getTime() : bStart + 3600_000;
		return aStart < bEnd && bStart < aEnd;
	}

	// Start of today (local) through `calendarHorizon` days later: the window the toggle selects.
	const horizonRange = $derived.by(() => {
		const from = new Date();
		from.setHours(0, 0, 0, 0);
		const start = from.getTime();
		return { start, end: start + calendarHorizon * 86_400_000 };
	});

	const scheduledChanges = $derived(
		data.changes
			.filter((c) => {
				if (!c.scheduled_start) return false;
				const t = new Date(c.scheduled_start).getTime();
				return !Number.isNaN(t) && t >= horizonRange.start && t < horizonRange.end;
			})
			.slice()
			.sort(
				(a, b) =>
					new Date(a.scheduled_start ?? 0).getTime() - new Date(b.scheduled_start ?? 0).getTime()
			)
	);

	const unscheduledChanges = $derived(data.changes.filter((c) => !c.scheduled_start));
	const outsideHorizonCount = $derived(
		data.changes.filter((c) => !!c.scheduled_start).length - scheduledChanges.length
	);

	const overlappingIds = $derived.by(() => {
		const set = new Set<string>();
		for (let i = 0; i < scheduledChanges.length; i++) {
			for (let j = i + 1; j < scheduledChanges.length; j++) {
				if (intervalsOverlap(scheduledChanges[i], scheduledChanges[j])) {
					set.add(scheduledChanges[i].id);
					set.add(scheduledChanges[j].id);
				}
			}
		}
		return set;
	});

	const calendarDays = $derived.by(() => {
		const groups = new Map<string, ChangeRow[]>();
		for (const c of scheduledChanges) {
			const dayKey = (c.scheduled_start ?? '').slice(0, 10);
			if (!dayKey) continue;
			if (!groups.has(dayKey)) groups.set(dayKey, []);
			groups.get(dayKey)!.push(c);
		}
		// Build a continuous horizon starting from today so empty/upcoming days and all scheduled days show clearly
		const today = new Date();
		today.setHours(0, 0, 0, 0);
		const dayKeys = new Set<string>(groups.keys());
		for (let i = 0; i < calendarHorizon; i++) {
			const d = new Date(today.getTime() + i * 86_400_000);
			const key = d.toISOString().slice(0, 10);
			dayKeys.add(key);
		}
		return [...dayKeys]
			.sort()
			.map((date) => ({
				date,
				items: groups.get(date) ?? [],
				hasHighRisk: (groups.get(date) ?? []).some((c) => c.risk === 'high'),
				hasOverlap: (groups.get(date) ?? []).some((c) => overlappingIds.has(c.id))
			}));
	});
</script>

<svelte:head>
	<title>quikticket — Changes</title>
</svelte:head>

<PageHeader title="Changes">
	{#snippet actions()}
		<div role="tablist" class="tabs tabs-box tabs-sm" aria-label="Change view">
			<button
				type="button"
				role="tab"
				class="tab {viewMode === 'list' ? 'tab-active' : ''}"
				onclick={() => (viewMode = 'list')}
			>
				List
			</button>
			<button
				type="button"
				role="tab"
				class="tab {viewMode === 'calendar' ? 'tab-active' : ''}"
				onclick={() => (viewMode = 'calendar')}
			>
				Calendar
			</button>
		</div>
		<form class="flex flex-wrap items-center gap-2" method="GET">
			<input
				type="search"
				name="q"
				value={data.q ?? ''}
				aria-label="search changes"
				placeholder="Search number, description…"
				class="input input-sm input-bordered w-48"
			/>
			<select name="state" aria-label="filter by state" class="select select-sm select-bordered" value={data.state}>
				<option value="">all states</option>
				{#each states as s (s)}
					<option value={s}>{s}</option>
				{/each}
			</select>
			<select name="kind" aria-label="filter by kind" class="select select-sm select-bordered" value={data.kind ?? ''}>
				<option value="">all kinds</option>
				{#each kinds as k (k)}
					<option value={k}>{k}</option>
				{/each}
			</select>
			<select name="risk" aria-label="filter by risk" class="select select-sm select-bordered" value={data.risk ?? ''}>
				<option value="">all risks</option>
				{#each risks as r (r)}
					<option value={r}>{r}</option>
				{/each}
			</select>
			<button class="btn btn-sm btn-primary" type="submit">Filter</button>
			{#if data.state || data.kind || data.risk || data.q}
				<a class="btn btn-sm btn-ghost" href="/changes">Clear</a>
			{/if}
		</form>
	{/snippet}
</PageHeader>

{#if form?.error}
	<div class="alert alert-error mt-3 text-sm">{form.error}</div>
{/if}
{#if form?.created}
	<div class="alert alert-success mt-3 text-sm">Created <a class="link" href="/changes/{form.created}">{form.created}</a>.</div>
{/if}
{#if form?.outcome}
	<div class="alert alert-success mt-3 text-sm">{form.outcome}</div>
{/if}
{#if form?.saved}
	<div class="alert alert-success mt-3 text-sm">{form.saved}</div>
{/if}

{#if data.denied}
	<div class="alert alert-warning mt-4">Change management needs <code>change:read</code> — sign in as staff.</div>
{:else}
	<div class="card mt-4 border">
		<div class="card-body">
			<h2 class="card-title text-lg">My approvals ({data.approvals.length})</h2>
			{#if data.approvals.length === 0}
				<p class="text-sm opacity-60">Nothing waits on you right now.</p>
			{:else}
				<ul class="divide-y">
					{#each data.approvals as a (a.step_id)}
						<li class="flex flex-wrap items-center justify-between gap-2 py-2">
							<div>
								{#if refOf(a)}
									<a class="link link-primary font-semibold" href="/changes/{refOf(a)}">{refOf(a)}</a>
								{:else if ordRefOf(a)}
									<a class="link link-primary font-semibold" href="/orders/{ordRefOf(a)}">{ordRefOf(a)}</a>
								{:else}
									<span class="font-semibold">{a.subject}</span>
								{/if}
								<div class="text opacity-60 text-xs">
									step: {a.label}{#if a.escalated} · escalated{/if}
									{#if a.due_at} · due {fmtDateTime(a.due_at)}{/if}
								</div>
							</div>
							<div class="flex flex-wrap items-center gap-2">
								{#if ordRefOf(a)}
									<a class="btn btn-sm btn-success" href="/orders">Decide in Requests</a>
								{:else}
									<form class="flex items-center gap-1" method="POST" action="?/approve" use:enhance={enhanceForm()}>
										<input type="hidden" name="change" value={refOf(a)} />
										<input type="hidden" name="csrf" value={data.csrf ?? ''} />
										<input class="input input-sm input-bordered w-36" name="comment" placeholder="note (optional)" />
										<button class="btn btn-sm btn-success" type="submit">Approve</button>
									</form>
									<form class="flex items-center gap-1" method="POST" action="?/reject" use:enhance={enhanceForm()}>
										<input type="hidden" name="change" value={refOf(a)} />
										<input type="hidden" name="csrf" value={data.csrf ?? ''} />
										<input
											class="input input-sm input-bordered w-36"
											name="comment"
											placeholder="Reason…"
											required
										/>
										<button class="btn btn-sm btn-error btn-outline" type="submit">Reject</button>
									</form>
								{/if}
							</div>
						</li>
					{/each}
				</ul>
			{/if}
		</div>
	</div>


	<div class="card mt-4 border" id="freeze-windows">
		<div class="card-body">
			<h2 class="card-title text-lg">Change Freeze Windows ({activeFreezes.length})</h2>
			<p class="text-xs opacity-60">
				<span class="font-semibold">block</span> refuses scheduling inside the window;
				<span class="font-semibold">warn</span> only flags it.
			</p>
			<ul class="divide-y text-sm">
				{#each activeFreezes as fz (fz.id)}
					<li class="flex flex-wrap items-center justify-between gap-2 py-2">
						<div>
							<span class="font-semibold">{fz.name}</span>
							<span class="badge {fz.enforcement === 'block' ? 'badge-error' : 'badge-warning'} badge-sm">
								{fz.enforcement}
							</span>
							{#if freezeLive(fz)}<span class="badge badge-info badge-sm">in effect</span>{/if}
							{#if fz.scope_service}<span class="badge badge-outline badge-sm">{fz.scope_service}</span>{/if}
							<div class="text-xs opacity-70">
								{fmtDateTime(fz.starts_at)} → {fmtDateTime(fz.ends_at)}
							</div>
							{#if fz.reason}<div class="text-xs opacity-60">{fz.reason}</div>{/if}
						</div>
						{#if canApprove}
							<form method="POST" action="?/deleteFreeze" use:enhance={enhanceForm({ successMessage: 'Freeze window deleted' })}>
								<input type="hidden" name="csrf" value={data.csrf ?? ''} />
								<input type="hidden" name="id" value={fz.id} />
								<button class="btn btn-ghost btn-xs text-error" type="submit" aria-label="Delete freeze {fz.name}">
									Delete
								</button>
							</form>
						{/if}
					</li>
				{:else}
					<li class="py-2 opacity-60">No active or upcoming freeze windows.</li>
				{/each}
			</ul>
			{#if canApprove}
				<form
					class="mt-3 space-y-2 border-t border-base-300 pt-3"
					method="POST"
					action="?/createFreeze"
					use:enhance={withBrowserOffset()}
				>
					<input type="hidden" name="csrf" value={data.csrf ?? ''} />
					<input type="hidden" name="tz_offset" value={browserOffset} />
					<div class="grid gap-2 md:grid-cols-4">
						<label class="text-xs opacity-70">
							Name
							<input class="input input-sm input-bordered mt-1 w-full" name="name" required minlength="2" />
						</label>
						<label class="text-xs opacity-70">
							Starts
							<input class="input input-sm input-bordered mt-1 w-full" type="datetime-local" name="starts_at" required />
						</label>
						<label class="text-xs opacity-70">
							Ends
							<input class="input input-sm input-bordered mt-1 w-full" type="datetime-local" name="ends_at" required />
						</label>
						<label class="text-xs opacity-70">
							Enforcement
							<select class="select select-sm select-bordered mt-1 w-full" name="enforcement">
								<option value="block">block</option>
								<option value="warn">warn</option>
							</select>
						</label>
					</div>
					<div class="flex flex-wrap items-center gap-2">
						<input class="input input-sm input-bordered flex-1" name="reason" aria-label="Freeze reason" placeholder="Reason (e.g. quarter-end close)" />
						<input class="input input-sm input-bordered w-48" name="scope_service" aria-label="Scope business service" placeholder="Scope service (optional)" />
						<button class="btn btn-sm btn-primary" type="submit">Add freeze window</button>
					</div>
				</form>
			{/if}
		</div>
	</div>

	{#if viewMode === 'list'}
		<div class="mt-6 overflow-x-auto">
			<table class="table table-sm">
				<thead>
					<tr>
						<th>Change</th>
						<th>Kind</th>
						<th>State</th>
						<th>Risk</th>
						<th>CI</th>
						<th>Scheduled</th>
					</tr>
				</thead>
				<tbody>
					{#each data.changes as c (c.id)}
						<tr class="hover">
							<td>
								<a class="link link-primary font-medium" href="/changes/{c.number}">{c.number}</a>
								<div class="text opacity-60 text-xs">{c.short_description}</div>
							</td>
							<td>{c.kind}{#if c.model_name}<div class="text opacity-60 text-xs">{c.model_name}</div>{/if}</td>
							<td><span class="badge {stateBadge(c.state)} badge-sm">{c.state}</span></td>
							<td><span class="badge {riskBadge(c.risk)} badge-sm">{c.risk}</span></td>
							<td>{c.ci_name ?? '—'}</td>
							<td class="text-xs">
								{#if c.scheduled_start}
									{fmtDateTime(c.scheduled_start)}<br />→ {fmtDateTime(c.scheduled_end)}
								{:else}
									—
								{/if}
							</td>
						</tr>
					{:else}
						<tr>
							<td colspan="6" class="opacity-60">No changes yet.</td>
						</tr>
					{/each}
				</tbody>
			</table>
			<div class="text opacity-60 text-sm">{data.total} changes</div>
		</div>
	{:else}
		<div class="card mt-6 border">
			<div class="card-body">
				<div class="flex flex-wrap items-center justify-between gap-2">
					<div>
						<h2 class="card-title text-lg">Change schedule calendar</h2>
						<p class="text-xs opacity-60">
							{scheduledChanges.length} scheduled · {overlappingIds.size} in overlapping windows · {unscheduledChanges.length} unscheduled{#if outsideHorizonCount > 0}
								· {outsideHorizonCount} outside the next {calendarHorizon} days{/if}
						</p>
					</div>
					<div role="tablist" class="tabs tabs-box tabs-xs">
						<button
							type="button"
							role="tab"
							class="tab {calendarHorizon === 14 ? 'tab-active' : ''}"
							onclick={() => (calendarHorizon = 14)}
						>
							14-day
						</button>
						<button
							type="button"
							role="tab"
							class="tab {calendarHorizon === 30 ? 'tab-active' : ''}"
							onclick={() => (calendarHorizon = 30)}
						>
							30-day
						</button>
					</div>
				</div>

				<div class="mt-3 space-y-2">
					{#each calendarDays.filter((d) => d.items.length > 0) as day (day.date)}
						<div
							class="rounded-box border p-3 {day.hasOverlap
								? 'border-warning bg-warning/5'
								: day.hasHighRisk
									? 'border-error/60 bg-error/5'
									: 'border-base-300'}"
						>
							<div class="flex flex-wrap items-center justify-between gap-2">
								<span class="font-mono text-sm font-semibold">{day.date}</span>
								<div class="flex items-center gap-1">
									{#if day.hasOverlap}
										<span class="badge badge-warning badge-xs">overlapping window</span>
									{/if}
									{#if day.hasHighRisk}
										<span class="badge badge-error badge-xs">high-risk window</span>
									{/if}
									<span class="badge badge-ghost badge-xs">{day.items.length} change(s)</span>
								</div>
							</div>
							<ul class="mt-2 divide-y text-sm">
								{#each day.items as c (c.id)}
									<li class="flex flex-wrap items-center justify-between gap-2 py-1.5">
										<div>
											<a class="link link-primary font-semibold" href="/changes/{c.number}">{c.number}</a>
											<span class="ml-1">{c.short_description}</span>
											{#if c.ci_name}
												<span class="badge badge-outline badge-xs ml-1">{c.ci_name}</span>
											{/if}
										</div>
										<div class="flex flex-wrap items-center gap-1.5 text-xs">
											{#if overlappingIds.has(c.id)}
												<span class="badge badge-warning badge-xs">overlap</span>
											{/if}
											<span class="badge {stateBadge(c.state)} badge-xs">{c.state}</span>
											<span class="badge {riskBadge(c.risk)} badge-xs">risk: {c.risk}</span>
											<span class="font-mono opacity-70">
												{fmtDateTime(c.scheduled_start)} → {fmtDateTime(c.scheduled_end)}
											</span>
										</div>
									</li>
								{/each}
							</ul>
						</div>
					{:else}
						<p class="py-4 text-sm opacity-60">No scheduled changes in the next {calendarHorizon} days.</p>
					{/each}
				</div>

				{#if unscheduledChanges.length > 0}
					<div class="mt-4 border-t border-base-300 pt-3">
						<h3 class="text-xs font-semibold uppercase opacity-60">
							Unscheduled changes ({unscheduledChanges.length})
						</h3>
						<div class="mt-2 flex flex-wrap gap-2">
							{#each unscheduledChanges as u (u.id)}
								<a
									class="badge badge-outline gap-1 py-2 hover:badge-primary"
									href="/changes/{u.number}"
								>
									<span class="font-mono font-semibold">{u.number}</span>
									<span class="opacity-70">{u.state}</span>
								</a>
							{/each}
						</div>
					</div>
				{/if}
			</div>
		</div>
	{/if}

	<details class="card mt-4 border">
		<summary class="card-title cursor-pointer p-4 text-lg">Open a new change</summary>
		<form class="card-body pt-0" method="POST" action="?/create" use:enhance={enhanceForm()}>
			<input type="hidden" name="csrf" value={data.csrf ?? ''} />
			<div class="grid gap-3 md:grid-cols-2">
				<label class="form-control w-full">
					<span class="label-text">Short description *</span>
					<input class="input input-sm input-bordered" name="short_description" required />
				</label>
				<label class="form-control w-full">
					<span class="label-text">Primary CI (name)</span>
					<input
						class="input input-sm input-bordered"
						name="ci"
						list="change-ci-list"
						placeholder="postgres-primary"
					/>
					<datalist id="change-ci-list">
						{#each data.cis ?? [] as ci (ci.id)}
							<option value={ci.name}></option>
						{/each}
					</datalist>
				</label>
				<label class="form-control">
					<span class="label-text">Kind</span>
					<select class="select select-sm select-bordered" name="kind">
						<option value="normal">normal</option>
						<option value="standard">standard</option>
						<option value="emergency">emergency</option>
					</select>
				</label>
				<div class="flex gap-3">
					<label class="form-control w-full">
						<span class="label-text">Risk</span>
						<select class="select select-sm select-bordered" name="risk">
							<option value="low">low</option>
							<option value="moderate" selected>moderate</option>
							<option value="high">high</option>
						</select>
					</label>
					<label class="form-control w-full">
						<span class="label-text">Impact</span>
						<select class="select select-sm select-bordered" name="impact">
							<option value="low">low</option>
							<option value="medium" selected>medium</option>
							<option value="high">high</option>
							<option value="critical">critical</option>
						</select>
					</label>
				</div>
				<label class="form-control w-full">
					<span class="label-text">Change model</span>
					<select class="select select-sm select-bordered" name="model">
						<option value="">— none —</option>
						{#each data.models as m (m.id)}
							{#if m.is_active !== false}
								<option value={m.name}>{m.name} (cap: {m.risk_cap})</option>
							{/if}
						{/each}
					</select>
				</label>
				<label class="form-control w-full">
					<span class="label-text">Release</span>
					<select class="select select-sm select-bordered" name="release">
						<option value="">— none —</option>
						{#each data.releases as r (r.id)}
							<option value={r.name}>{r.name} ({r.state})</option>
						{/each}
					</select>
				</label>
				<label class="form-control w-full md:col-span-2">
					<span class="label-text">Implementation plan</span>
					<textarea class="textarea textarea-bordered" name="implementation_plan" rows="2"></textarea>
				</label>
				<label class="form-control w-full md:col-span-2">
					<span class="label-text">Backout plan</span>
					<textarea class="textarea textarea-bordered" name="backout_plan" rows="2"></textarea>
				</label>
			</div>
			<button class="btn btn-sm btn-primary w-fit" type="submit">Create draft</button>
		</form>
	</details>

	<div class="mt-4 grid gap-4 lg:grid-cols-2">
		<div class="card border">
			<div class="card-body">
				<h2 class="card-title text-lg">Change models</h2>
				<ul class="divide-y text-sm">
					{#each data.models as m (m.id)}
						<li class="flex items-center justify-between gap-2 py-2">
							<div>
								<span class="font-semibold">{m.name}</span>
								<span class="badge badge-ghost badge-sm">{m.risk_cap}</span>
								<span class="opacity-60">{m.max_duration_mins} min</span>
								{#if !m.is_active}<span class="badge badge-ghost badge-sm">inactive</span>{/if}
							</div>
							{#if canApprove}
								<button class="btn btn-ghost btn-xs" type="button" onclick={() => editModel(m)}>Edit</button>
							{/if}
						</li>
					{:else}
						<li class="py-2 opacity-60">No models yet.</li>
					{/each}
				</ul>
				{#if canApprove}
					<form class="mt-3 space-y-2 border-t border-base-300 pt-3" method="POST" action="?/upsertModel" use:enhance={enhanceForm({ reset: false })}>
						<input type="hidden" name="csrf" value={data.csrf ?? ''} />
						<p class="text-xs opacity-60">Saving replaces the model with this name. Task checklists are kept.</p>
						<label class="block text-xs opacity-70">
							Name
							<input class="input input-sm input-bordered mt-1 w-full" name="name" bind:value={modelName} required />
						</label>
						<label class="block text-xs opacity-70">
							Description
							<input class="input input-sm input-bordered mt-1 w-full" name="description" bind:value={modelDescription} />
						</label>
						<div class="flex gap-2">
							<label class="text-xs opacity-70">
								Risk cap
								<select class="select select-sm select-bordered mt-1 block" name="risk_cap" bind:value={modelRisk}>
									<option value="low">low</option>
									<option value="moderate">moderate</option>
								</select>
							</label>
							<label class="text-xs opacity-70">
								Max minutes
								<input class="input input-sm input-bordered mt-1 block w-24" name="max_duration_mins" bind:value={modelMins} inputmode="numeric" />
							</label>
						</div>
						<label class="block text-xs opacity-70">
							Implementation plan
							<textarea class="textarea textarea-bordered mt-1 w-full" name="implementation_plan" rows="2" bind:value={modelImpl}></textarea>
						</label>
						<label class="block text-xs opacity-70">
							Backout plan
							<textarea class="textarea textarea-bordered mt-1 w-full" name="backout_plan" rows="2" bind:value={modelBackout}></textarea>
						</label>
						<label class="flex items-center gap-2 text-sm">
							<input type="checkbox" class="checkbox checkbox-sm" name="requires_approval" value="1" bind:checked={modelApproval} />
							Requires approval
						</label>
						<label class="flex items-center gap-2 text-sm">
							<input type="checkbox" class="checkbox checkbox-sm" name="is_active" value="1" bind:checked={modelActive} />
							Active
						</label>
						<button class="btn btn-sm btn-primary" type="submit">Save model</button>
					</form>
				{/if}
			</div>
		</div>
		<div class="card border">
			<div class="card-body">
				<h2 class="card-title text-lg">Releases</h2>
				<ul class="divide-y text-sm">
					{#each data.releases as r (r.id)}
						<li class="flex items-center justify-between gap-2 py-2">
							<div>
								<span class="font-semibold">{r.name}</span>
								<span class="badge badge-ghost badge-sm">{r.state}</span>
								<span class="opacity-60">{dateLabel(r.planned_on)}</span>
								{#if r.change_count}<span class="opacity-60">· {r.change_count}</span>{/if}
							</div>
							{#if canApprove}
								<button class="btn btn-ghost btn-xs" type="button" onclick={() => editRelease(r)}>Edit</button>
							{/if}
						</li>
					{:else}
						<li class="py-2 opacity-60">No releases yet.</li>
					{/each}
				</ul>
				{#if canApprove}
					<form class="mt-3 space-y-2 border-t border-base-300 pt-3" method="POST" action="?/upsertRelease" use:enhance={enhanceForm({ reset: false })}>
						<input type="hidden" name="csrf" value={data.csrf ?? ''} />
						<p class="text-xs opacity-60">Saving replaces the release with this name. A blank date clears the plan date.</p>
						<label class="block text-xs opacity-70">
							Name
							<input class="input input-sm input-bordered mt-1 w-full" name="name" bind:value={relName} required />
						</label>
						<label class="block text-xs opacity-70">
							Description
							<input class="input input-sm input-bordered mt-1 w-full" name="description" bind:value={relDescription} />
						</label>
						<div class="flex flex-wrap gap-2">
							<label class="text-xs opacity-70">
								Planned date
								<input class="input input-sm input-bordered mt-1 block" type="date" name="planned_on" bind:value={relDate} />
							</label>
							<label class="text-xs opacity-70">
								State
								<select class="select select-sm select-bordered mt-1 block" name="state" bind:value={relState}>
									<option value="planned">planned</option>
									<option value="pending">pending</option>
									<option value="completed">completed</option>
									<option value="cancelled">cancelled</option>
								</select>
							</label>
						</div>
						<button class="btn btn-sm btn-primary" type="submit">Save release</button>
					</form>
				{/if}
			</div>
		</div>
	</div>
{/if}
