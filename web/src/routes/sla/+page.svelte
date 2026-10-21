<script lang="ts">
	import { enhance, type SubmitFunction } from '$app/forms';
	import { invalidateAll } from '$app/navigation';
	import PageHeader from '#lib/components/PageHeader.svelte';
	import ConditionBuilder from '#lib/components/ConditionBuilder.svelte';
	import { enhanceForm } from '#lib/enhance';
	import { confirmAction, type ConfirmTone } from '#lib/confirm.svelte';
	import type { ActionData, PageData } from './$types';
	import type { SLACalendar, SLAPolicy, SLATimer } from '#lib/types';

	interface Props {
		data: PageData;
		form?: ActionData;
	}

	let { data, form }: Props = $props();
	const canConfigure = $derived(data.writer);

	// Live: re-run load every 30s so timers, stats and breaches are fresh, but
	// not while hidden or mid-submit (a reload would race the action's own update).
	let now = $state(Date.now());
	let refreshing = false;
	$effect(() => {
		const id = setInterval(async () => {
			now = Date.now();
			if (document.visibilityState !== 'visible' || refreshing || document.querySelector('form[aria-busy="true"]')) return;
			refreshing = true;
			try {
				await invalidateAll();
			} finally {
				refreshing = false;
			}
		}, 30_000);
		return () => clearInterval(id);
	});

	/** enhanceForm behind a confirmation dialog. */
	function confirmed(title: string, description: string, confirmLabel = 'Delete', tone: ConfirmTone = 'danger'): SubmitFunction {
		const submit = enhanceForm();
		return async (input) => {
			const res = await confirmAction({ title, description, confirmLabel, tone });
			if (!res.confirmed) {
				input.cancel();
				return;
			}
			return submit(input);
		};
	}

	const WEEKDAYS = ['mon', 'tue', 'wed', 'thu', 'fri', 'sat', 'sun'] as const;

	const reportTotal = $derived(
		(data.report?.completed_on_time ?? 0) + (data.report?.completed_late ?? 0)
	);
	const hasAttainment = $derived(!!data.report && reportTotal > 0);
	const attainmentPct = $derived(data.report?.attainment_percent ?? 0);

	function hoursSummary(cal: SLACalendar): string {
		const parts = WEEKDAYS.filter((d) => (cal.hours?.[d]?.length ?? 0) > 0).map((d) => {
			const spans = (cal.hours?.[d] ?? []).map((w) => `${w.start}–${w.end}`).join(', ');
			return `${d} ${spans}`;
		});
		return parts.length ? parts.join(' · ') : 'never — everything is 24x7 for this one';
	}

	function phase(kind: string): string {
		return kind === 'first_response' ? 'first response' : kind === 'first_fix' ? 'first fix' : 'resolution';
	}

	function mins(m: number): string {
		const total = Math.max(0, Math.round(m));
		if (total >= 60) {
			const h = Math.floor(total / 60);
			const rem = total % 60;
			return rem > 0 ? `${h}h ${rem}m` : `${h}h`;
		}
		return `${total}m`;
	}

	function due(t: SLATimer): string {
		if (t.state !== 'running' || !t.due_at) return '—';
		const d = new Date(t.due_at).getTime() - now;
		if (d < 0) return `${mins(Math.round(-d / 60000))} over`;
		return `${mins(Math.round(d / 60000))} left`;
	}

	function ticketRef(t: SLATimer & { ticket_ref?: string; ticket_id?: string }): string {
		return t.ticket_number || t.ticket_ref || t.ticket_id || '';
	}

	function tone(t: SLATimer): string {
		if (t.breached_at) return 'badge-error';
		if (t.state === 'paused') return 'badge-ghost';
		if (t.warned) return 'badge-warning';
		return 'badge-success';
	}

	// condition summaries are read-only flavor; the API stays the source of truth
	function condSummary(p: SLAPolicy): string {
		const cs = Array.isArray(p.conditions) ? (p.conditions as { field: string; op: string; value: unknown }[]) : [];
		if (cs.length === 0) return 'every ticket';
		return cs.map((c) => `${c.field} ${c.op} ${JSON.stringify(c.value)}`).join(' · ');
	}

	const PRIORITIES = ['critical', 'high', 'medium', 'low'];
</script>

<svelte:head>
	<title>quikticket — SLA</title>
</svelte:head>

<PageHeader
	title="SLA control room"
	description="Timers tick against calendars; the worker only watches clocks. Breaches escalate automatically."
>
	{#snippet actions()}
		{#if canConfigure && !data.denied}
			<form
				method="POST"
				action="?/recalc"
				use:enhance={confirmed(
					'Recompute every SLA timer?',
					'Open tickets are re-matched against the current policies and calendars. Completed timers are rebuilt from history.',
					'Recompute SLAs',
					'warning'
				)}
			>
				<button class="btn btn-sm btn-outline" type="submit">Recompute SLAs</button>
			</form>
		{/if}
	{/snippet}
</PageHeader>

{#if data.denied}
	<div class="alert alert-warning shadow-sm" role="alert">SLA is a staff capability — sign in with a staff account.</div>
{:else}
	{#if form?.error}
		<div class="alert alert-error text-sm mb-4" role="alert" aria-live="polite">{form.error}</div>
	{:else if form?.ok}
		<div class="alert alert-success text-sm mb-4" role="status" aria-live="polite">{form.ok}</div>
	{/if}

	<div class="stats stats-vertical lg:stats-horizontal shadow-sm bg-base-100 mb-6 w-full border border-base-200">
		<div class="stat">
			<div class="stat-title">Attainment (7d)</div>
			<div
				class="stat-value text-3xl"
				class:text-success={hasAttainment && attainmentPct >= 90}
				class:text-warning={hasAttainment && attainmentPct >= 75 && attainmentPct < 90}
				class:text-error={hasAttainment && attainmentPct < 75}
				class:text-base-content={!hasAttainment}
			>
				{hasAttainment ? `${attainmentPct.toFixed(0)}%` : '—'}
			</div>
			<div class="stat-desc">{data.report?.completed_on_time ?? 0} on time · {data.report?.completed_late ?? 0} late</div>
		</div>
		<div class="stat">
			<div class="stat-title">Running timers</div>
			<div class="stat-value text-3xl">{data.report?.running ?? 0}</div>
			<div class="stat-desc">{data.report?.at_risk ?? 0} past their warning point</div>
		</div>
		<div class="stat">
			<div class="stat-title">Breached &amp; open</div>
			<div class="stat-value text-3xl" class:text-error={(data.report?.open_breached ?? 0) > 0}>
				{data.report?.open_breached ?? 0}
			</div>
			<div class="stat-desc">
				overdue: {data.report?.aging?.overdue_lt_1h ?? 0} &lt;1h · {data.report?.aging?.overdue_1_24h ?? 0} 1–24h ·
				{data.report?.aging?.overdue_1d_plus ?? 0} 1d+
			</div>
		</div>
	</div>

	<div class="grid gap-6 xl:grid-cols-3">
		<div class="card bg-base-100 shadow-sm border border-base-200 xl:col-span-2">
			<div class="card-body p-4">
				<div class="flex items-center justify-between gap-2">
					<h2 class="card-title text-base">Live timers</h2>
					<span class="badge badge-xs badge-ghost">Auto-updates every 30s</span>
				</div>
				{#if data.timers.length === 0}
					<p class="text-sm opacity-60">Nothing ticking. Either every SLA is met or no policies match the workload.</p>
				{:else}
					<ul class="divide-y divide-base-200">
						{#each data.timers as t (t.kind + ticketRef(t))}
							{@const ref = ticketRef(t)}
							<li class="py-3 first:pt-1">
								<div class="flex items-start justify-between gap-3">
									<div class="min-w-0">
										<div class="flex flex-wrap items-baseline gap-x-2 gap-y-0.5">
											{#if ref}
												<a class="link link-primary font-mono text-sm" href="/tickets/{encodeURIComponent(ref)}">
													{ref}
												</a>
											{:else}
												<span class="font-mono text-sm">—</span>
											{/if}
											<span class="text-xs opacity-60">{phase(t.kind)} · {t.policy}</span>
										</div>
										{#if t.ticket_title}
											<p class="truncate text-xs opacity-70">
												{#if ref}
													<a class="link link-hover" href="/tickets/{encodeURIComponent(ref)}">{t.ticket_title}</a>
												{:else}
													{t.ticket_title}
												{/if}
											</p>
										{/if}
									</div>
									<span class="badge badge-sm shrink-0 {tone(t)}">
										{t.breached_at ? 'breached' : t.warned ? 'at risk' : t.state}
									</span>
								</div>
								<div class="mt-2 flex items-center gap-2">
									<progress
										class="progress h-2 min-w-0 flex-1"
										class:progress-error={t.breached_at}
										class:progress-warning={!t.breached_at && t.warned}
										class:progress-success={!t.breached_at && !t.warned}
										value={t.elapsed_percent}
										max="100"
										aria-label="{phase(t.kind)} elapsed"
									></progress>
									<span class="shrink-0 font-mono text-xs tabular-nums opacity-70">{due(t)}</span>
									{#if t.state === 'paused'}
										<span class="badge badge-xs badge-ghost">paused</span>
									{/if}
								</div>
							</li>
						{/each}
					</ul>
				{/if}
			</div>
		</div>

		<div class="space-y-6">
			<div class="card bg-base-100 shadow-sm border border-base-200">
				<div class="card-body p-4">
					<h2 class="card-title text-base">Breach reasons (7d)</h2>
					{#if !data.report?.top_reasons?.length}
						<p class="text-sm opacity-60">No breaches recorded this week. The calendar gods smile upon you.</p>
					{:else}
						<ul class="text-sm">
							{#each data.report.top_reasons as r (r.policy + r.kind)}
								<li class="flex items-start justify-between gap-2 border-t border-base-200 first:border-0 py-1.5">
									<span class="min-w-0">{r.policy} · {phase(r.kind)}</span>
									<span class="badge badge-sm badge-error badge-outline shrink-0">{r.count}</span>
								</li>
							{/each}
						</ul>
					{/if}
				</div>
			</div>
		</div>
	</div>

	<section aria-labelledby="sla-config-heading" class="mt-8 space-y-6">
		<div class="border-t border-base-300 pt-6">
			<h2 id="sla-config-heading" class="text-sm font-semibold uppercase tracking-wider opacity-70">
				Policies &amp; Business Calendars
			</h2>
			<p class="text-xs opacity-60 mt-0.5">
				Define SLA targets, escalation paths, and business working-hours calendars.
			</p>
		</div>

		<div class="card bg-base-100 shadow-sm border border-base-200">
			<div class="card-body p-4">
				<h3 class="card-title text-base">Policies (first match wins)</h3>
				{#if data.policies.length === 0}
					<p class="text-sm opacity-60">No policies yet — everything is politely unlimited.</p>
				{/if}
				{#if data.writer}
					<datalist id="sla-groups">
						{#each data.groups as name (name)}
							<option value={name}></option>
						{/each}
					</datalist>
					<details class="border rounded-lg">
						<summary class="p-3 cursor-pointer text-sm font-semibold">New policy</summary>
						<div class="border-t p-3">
							{@render policyForm(null)}
						</div>
					</details>
					<div class="mt-3 space-y-2">
						{#each data.policies as p (p.id)}
							<details class="border rounded-lg">
								<summary class="p-3 cursor-pointer text-sm">
									{@render policySummary(p)}
								</summary>
								<div class="border-t p-3 space-y-3">
									{@render policyForm(p)}
									<form
										method="POST"
										action="?/delpolicy"
										use:enhance={confirmed(`Delete SLA policy “${p.name}”?`, 'Running timers on this policy are removed. Past SLA events stay.')}
									>
										<input type="hidden" name="policy_id" value={p.id} />
										<button class="btn btn-sm btn-error btn-outline" type="submit">Delete {p.name}</button>
										<span class="text-xs opacity-60 ml-2">Running timers on this policy are removed. Past SLA events stay.</span>
									</form>
								</div>
							</details>
						{/each}
					</div>
				{:else if data.policies.length > 0}
					<ul class="text-sm space-y-3">
						{#each data.policies as p (p.id)}
							<li class="border-b border-base-200 pb-2 last:border-0">
								{@render policySummary(p)}
							</li>
						{/each}
					</ul>
				{/if}
			</div>
		</div>

		<div id="calendars" class="card bg-base-100 shadow-sm border border-base-200 scroll-mt-20">
			<div class="card-body p-4">
				<div class="flex flex-wrap items-center justify-between gap-2">
					<h3 class="card-title text-base">Working-hours calendars ({data.calendars.length})</h3>
					{#if data.writer}
						<details class="dropdown dropdown-end dropdown-top">
							<summary class="btn btn-sm btn-primary">New calendar</summary>
							<form
								class="dropdown-content z-10 card w-80 border bg-base-100 shadow-lg p-4 mb-2 space-y-2"
								method="POST"
								action="?/newcal"
								use:enhance={enhanceForm({ reset: true })}
							>
								<label class="form-control w-full">
									<span class="label-text">Name *</span>
									<input class="input input-sm input-bordered" name="name" required placeholder="24x7 on-call week" />
								</label>
								<label class="form-control w-full">
									<span class="label-text">Timezone</span>
									<input class="input input-sm input-bordered" name="timezone" placeholder="UTC" value="UTC" />
								</label>
								<p class="text-xs opacity-60">Starts as Mon–Fri 08:00–17:00; edit the hours below.</p>
								<button class="btn btn-sm btn-primary" type="submit">Create</button>
							</form>
						</details>
					{/if}
				</div>

				{#each data.calendars as cal (cal.id)}
					<details class="border rounded-lg">
						<summary class="flex flex-wrap items-center gap-2 p-3 cursor-pointer text-sm">
							<span class="font-semibold">{cal.name}</span>
							<span class="badge badge-outline badge-sm">{cal.timezone}</span>
							{#if !cal.is_active}<span class="badge badge-ghost badge-sm">inactive</span>{/if}
							{#if cal.exceptions?.length}<span class="badge badge-info badge-sm">{cal.exceptions.length} exception(s)</span>{/if}
							<span class="opacity-60 truncate">{hoursSummary(cal)}</span>
						</summary>
						<div class="border-t p-3 space-y-4 text-sm">
							{#if data.writer}
								<form
									class="space-y-3"
									method="POST"
									action="?/savecal"
									use:enhance={enhanceForm({ reset: false })}
								>
									<input type="hidden" name="cal_name" value={cal.name} />
									<div class="flex flex-wrap items-end gap-3">
										<label class="form-control w-40">
											<span class="label-text">Timezone</span>
											<input class="input input-sm input-bordered" name="cal_timezone" value={cal.timezone} />
										</label>
										<label class="form-control w-56">
											<span class="label-text">Description</span>
											<input class="input input-sm input-bordered" name="cal_description" value={cal.description ?? ''} />
										</label>
										<label class="flex items-center gap-2 pb-1">
											<input type="checkbox" name="cal_active" class="toggle toggle-sm" checked={cal.is_active} />
											<span>active</span>
										</label>
									</div>
									<div class="grid gap-2 sm:grid-cols-4 lg:grid-cols-7">
										{#each WEEKDAYS as d (d)}
											{@const extra = (cal.hours?.[d] ?? []).slice(1)}
											<label class="form-control">
												<span class="label-text uppercase text-xs">{d}</span>
												<input class="input input-xs input-bordered" type="time" name={`${d}_start`} value={cal.hours?.[d]?.[0]?.start ?? ''} />
												<input class="input input-xs input-bordered mt-1" type="time" name={`${d}_end`} value={cal.hours?.[d]?.[0]?.end ?? ''} />
												{#if extra.length}
													<span class="text-xs opacity-60">
														+ {extra.map((w) => `${w.start}–${w.end}`).join(', ')}
													</span>
												{/if}
											</label>
										{/each}
									</div>
									<p class="text-xs opacity-60">Blank pair clears the first window. A day with none left is closed; later windows on that day are kept. Exceptions are managed below.</p>
									<div class="flex gap-2">
										<button class="btn btn-sm btn-primary" type="submit">Save hours</button>
									</div>
								</form>

								<div class="border-t pt-3">
									<h4 class="font-semibold mb-1">Exceptions</h4>
									<ul class="divide-y">
										{#each cal.exceptions ?? [] as e (e.day)}
											<li class="flex items-center justify-between gap-2 py-1">
												<span>
													<span class="font-mono">{e.day}</span>
													<span class="badge badge-sm {e.kind === 'off' ? 'badge-warning' : 'badge-success'} ml-1">{e.kind}</span>
													{#if e.name}<span class="opacity-70">{e.name}</span>{/if}
												</span>
												<form method="POST" action="?/delexc"
													use:enhance={confirmed(`Remove the ${e.day} exception from “${cal.name}”?`, 'That day goes back to the calendar’s normal hours.', 'Remove')}>
													<input type="hidden" name="cal_name" value={cal.name} />
													<input type="hidden" name="day" value={e.day} />
													<button class="btn btn-xs btn-ghost" type="submit">remove</button>
												</form>
											</li>
										{:else}
											<li class="py-1 opacity-60">No day overrides.</li>
										{/each}
									</ul>
									<form
										class="mt-2 flex flex-wrap items-end gap-2"
										method="POST"
										action="?/addexc"
										use:enhance={enhanceForm({ reset: true })}
									>
										<input type="hidden" name="cal_name" value={cal.name} />
										<label class="form-control w-36">
											<span class="label-text">Day</span>
											<input class="input input-sm input-bordered" type="date" name="day" required />
										</label>
										<label class="form-control w-32">
											<span class="label-text">Kind</span>
											<select class="select select-sm select-bordered" name="kind">
												<option value="off">off (holiday)</option>
												<option value="work">work (open it)</option>
											</select>
										</label>
										<label class="form-control w-28">
											<span class="label-text">From</span>
											<input class="input input-sm input-bordered" type="time" name="ex_start" />
										</label>
										<label class="form-control w-28">
											<span class="label-text">To</span>
											<input class="input input-sm input-bordered" type="time" name="ex_end" />
										</label>
										<label class="form-control w-40">
											<span class="label-text">Name</span>
											<input class="input input-sm input-bordered" name="ex_name" placeholder="Christmas" />
										</label>
										<button class="btn btn-sm btn-primary" type="submit">Add exception</button>
									</form>
								</div>

								<div class="border-t pt-3 flex items-center gap-3">
									<form
										method="POST"
										action="?/delcal"
										use:enhance={confirmed(`Delete calendar “${cal.name}”?`, 'Policies that name it fall back to 24x7.')}
									>
										<input type="hidden" name="cal_id" value={cal.id} />
										<button class="btn btn-sm btn-error btn-outline" type="submit">Delete {cal.name}</button>
									</form>
									<span class="text-xs opacity-60">Policies naming this calendar fall back to 24x7.</span>
								</div>
							{:else}
								<p class="font-mono text-xs">{JSON.stringify(cal.hours)}</p>
								{#if cal.exceptions?.length}
									<p class="text-xs opacity-70 mt-1">
										{#each cal.exceptions as e (e.day)}{e.day} {e.kind}{#if e.name} ({e.name}){/if} · {/each}
									</p>
								{/if}
								<p class="text-xs opacity-50 mt-1">Editing needs the <code>sla:configure</code> permission.</p>
							{/if}
						</div>
					</details>
				{:else}
					<p class="text-sm opacity-60">No calendars — every policy with an empty calendar runs 24x7.</p>
				{/each}
			</div>
		</div>
	</section>
{/if}

{#snippet policySummary(p: SLAPolicy)}
	<div class="flex items-center gap-2 flex-wrap">
		<span class="font-semibold">{p.name}</span>
		{#if !p.is_active}<span class="badge badge-xs badge-ghost">inactive</span>{/if}
		{#if p.calendar}<span class="badge badge-xs badge-outline">{p.calendar}</span>{/if}
		{#if p.escalate_group}<span class="badge badge-xs badge-info">escalates → {p.escalate_group}</span>{/if}
	</div>
	<div class="text-xs opacity-70">{condSummary(p)}</div>
	<div class="text-xs mt-1 flex gap-2 flex-wrap">
		{#if p.first_response_minutes}<span class="badge badge-sm bg-base-200 text-base-content border-base-300">resp {mins(p.first_response_minutes)}</span>{/if}
		{#if p.first_fix_minutes}<span class="badge badge-sm bg-base-200 text-base-content border-base-300">fix {mins(p.first_fix_minutes)}</span>{/if}
		{#if p.resolution_minutes}<span class="badge badge-sm bg-base-200 text-base-content border-base-300">resolve {mins(p.resolution_minutes)}</span>{/if}
	</div>
{/snippet}

{#snippet policyForm(p: SLAPolicy | null)}
	<form
		class="space-y-3 text-sm"
		method="POST"
		action="?/savepolicy"
		use:enhance={enhanceForm({ reset: !p })}
	>
		{#if p}
			<input type="hidden" name="name" value={p.name} />
		{:else}
			<label class="form-control w-full">
				<span class="label-text">Name *</span>
				<input class="input input-sm input-bordered" name="name" required minlength="2" placeholder="critical-24x7" />
			</label>
		{/if}
		<div class="grid gap-2 sm:grid-cols-2">
			<label class="form-control">
				<span class="label-text">Description</span>
				<input class="input input-sm input-bordered" name="description" value={p?.description ?? ''} />
			</label>
			<label class="form-control">
				<span class="label-text">Sort (lower matches first)</span>
				<input class="input input-sm input-bordered" type="number" name="sort" value={p?.sort ?? 100} />
			</label>
			<label class="form-control">
				<span class="label-text">Calendar</span>
				<select class="select select-sm select-bordered" name="calendar">
					<option value="" selected={!p?.calendar}>24×7</option>
					{#each data.calendars as c (c.id)}
						<option value={c.name} selected={p?.calendar === c.name}>{c.name}</option>
					{/each}
					{#if p?.calendar && !data.calendars.some((c) => c.name === p.calendar)}
						<option value={p.calendar} selected>{p.calendar}</option>
					{/if}
				</select>
			</label>
			<label class="form-control">
				<span class="label-text">Warn percent</span>
				<input class="input input-sm input-bordered" type="number" name="warn_percent" min="1" max="99" required value={p?.warn_percent ?? 75} />
			</label>
			<label class="form-control">
				<span class="label-text">First response (minutes)</span>
				<input class="input input-sm input-bordered" type="number" min="1" name="first_response_minutes" value={p?.first_response_minutes ?? ''} />
			</label>
			<label class="form-control">
				<span class="label-text">First fix (minutes)</span>
				<input class="input input-sm input-bordered" type="number" min="1" name="first_fix_minutes" value={p?.first_fix_minutes ?? ''} />
			</label>
			<label class="form-control">
				<span class="label-text">Resolution (minutes)</span>
				<input class="input input-sm input-bordered" type="number" min="1" name="resolution_minutes" value={p?.resolution_minutes ?? ''} />
			</label>
			<label class="form-control">
				<span class="label-text">Escalate group</span>
				<input class="input input-sm input-bordered" name="escalate_group" list="sla-groups" value={p?.escalate_group ?? ''} placeholder="Service Desk" />
			</label>
			<label class="form-control">
				<span class="label-text">Escalate priority</span>
				<select class="select select-sm select-bordered" name="escalate_priority">
					<option value="" selected={!p?.escalate_priority}>—</option>
					{#each PRIORITIES as lvl (lvl)}
						<option value={lvl} selected={p?.escalate_priority === lvl}>{lvl}</option>
					{/each}
				</select>
			</label>
			<label class="flex items-center gap-2 pt-6">
				<input type="checkbox" name="is_active" class="toggle toggle-sm" checked={p ? p.is_active : true} />
				<span>active</span>
			</label>
		</div>
		<label class="form-control">
			<span class="label-text">Pause statuses</span>
			<input class="input input-sm input-bordered" name="pause_statuses" value={(p?.pause_statuses ?? []).join(', ')} placeholder="pending, on_hold" />
			<span class="text-xs opacity-60">Comma-separated status names. The pending category already pauses timers.</span>
		</label>
		<ConditionBuilder name="conditions" initial={p?.conditions ?? []} />
		<button class="btn btn-sm btn-primary" type="submit">{p ? 'Save policy' : 'Create policy'}</button>
	</form>
{/snippet}
