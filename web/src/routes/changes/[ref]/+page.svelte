<script lang="ts">
	import { enhance, type SubmitFunction } from '$app/forms';
	import { enhanceForm } from '#lib/enhance';
	import PageHeader from '#lib/components/PageHeader.svelte';
	import type { ActionData, PageData } from './$types';
	import type { ApprovalStep } from '#lib/types';
	import { fmtDateTime } from '#lib/time';

	interface Props {
		data: PageData;
		form?: ActionData;
	}

	let { data, form }: Props = $props();

	const c = $derived(data.change);
	let scheduleError = $state<string | null>(null);

	/**
	 * datetime-local is the wall time the user typed. Attach this browser's
	 * offset so the stored instant matches that clock, and leave a value we
	 * cannot place so the server rejects it instead of guessing.
	 */
	function localWallToOffset(value: string): string {
		const raw = value.trim();
		const m = /^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2})(?::(\d{2}))?$/.exec(raw);
		if (!m) return raw;
		const year = Number(m[1]);
		const month = Number(m[2]);
		const day = Number(m[3]);
		const hour = Number(m[4]);
		const minute = Number(m[5]);
		const second = Number(m[6] ?? '0');
		const local = new Date(year, month - 1, day, hour, minute, second);
		if (
			Number.isNaN(local.getTime()) ||
			local.getFullYear() !== year ||
			local.getMonth() !== month - 1 ||
			local.getDate() !== day ||
			local.getHours() !== hour ||
			local.getMinutes() !== minute ||
			local.getSeconds() !== second
		) {
			return raw;
		}
		const offMin = -local.getTimezoneOffset();
		const sign = offMin >= 0 ? '+' : '-';
		const abs = Math.abs(offMin);
		const hh = String(Math.floor(abs / 60)).padStart(2, '0');
		const mm = String(abs % 60).padStart(2, '0');
		const ss = String(second).padStart(2, '0');
		return `${m[1]}-${m[2]}-${m[3]}T${m[4]}:${m[5]}:${ss}${sign}${hh}:${mm}`;
	}

	function stampSchedule(formData: FormData): boolean {
		scheduleError = null;
		for (const key of ['scheduled_start', 'scheduled_end', 'prev_scheduled_start', 'prev_scheduled_end']) {
			const raw = formData.get(key);
			if (typeof raw === 'string' && raw) formData.set(key, localWallToOffset(raw));
		}
		const startRaw = String(formData.get('scheduled_start') ?? '').trim();
		const endRaw = String(formData.get('scheduled_end') ?? '').trim();
		if (startRaw && endRaw) {
			const startMs = Date.parse(startRaw);
			const endMs = Date.parse(endRaw);
			if (!Number.isNaN(startMs) && !Number.isNaN(endMs) && endMs <= startMs) {
				scheduleError = 'Scheduled end must be after scheduled start.';
				return false;
			}
		}
		return true;
	}

	/** enhanceForm preceded by the schedule stamp/validation; cancels the submit when invalid. */
	function stampedEnhance(opts: Parameters<typeof enhanceForm>[0] = {}): SubmitFunction {
		const base = enhanceForm(opts);
		return (input) => {
			if (!stampSchedule(input.formData)) {
				input.cancel();
				return;
			}
			return base(input);
		};
	}

	function toLocalInput(iso?: string): string {
		if (!iso) return '';
		const d = new Date(iso);
		if (Number.isNaN(d.getTime())) return '';
		const p = (n: number) => String(n).padStart(2, '0');
		return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())}T${p(d.getHours())}:${p(d.getMinutes())}`;
	}

	const user = $derived(data.user);
	const canWrite = $derived(
		!!c &&
			!['implement', 'verify', 'review', 'closed', 'cancelled'].includes(c.state) &&
			!!user?.permissions?.some((p) => p === '*' || p === 'change:create' || p === 'change:implement')
	);
	// implement|verify|review|closed|cancelled refuse every edit. Other states
	// can still freeze risk, impact, and plans while an approval is open —
	// the save sends only changed fields and shows the API error when it does.
	const canEdit = $derived(canWrite);
	const canApprove = $derived(
		!!user?.permissions?.some((p) => p === '*' || p === 'change:approve')
	);

	const windowStart = $derived(toLocalInput(c?.scheduled_start));
	const windowEnd = $derived(toLocalInput(c?.scheduled_end));
	// Local copies so typing is not overwritten by the server values on re-render.
	// They reset when the loaded change changes (after a successful save).
	// Seeded at declaration so SSR renders the saved values at once.
	// svelte-ignore state_referenced_locally
	let editRisk = $state(data.change?.risk || 'low');
	// svelte-ignore state_referenced_locally
	let editImpact = $state(data.change?.impact || 'medium');
	// svelte-ignore state_referenced_locally
	let editImpl = $state(data.change?.implementation_plan ?? '');
	// svelte-ignore state_referenced_locally
	let editBackout = $state(data.change?.backout_plan ?? '');
	// svelte-ignore state_referenced_locally
	let editStart = $state(toLocalInput(data.change?.scheduled_start));
	// svelte-ignore state_referenced_locally
	let editEnd = $state(toLocalInput(data.change?.scheduled_end));
	// Only re-seed when the change record itself was updated (not when an
	// unrelated invalidateAll, such as toggling a task, hands back the same row).
	// svelte-ignore state_referenced_locally
	let lastSyncedVersion = $state(`${data.change?.id}|${data.change?.updated_at}`);
	$effect(() => {
		const version = `${data.change?.id}|${data.change?.updated_at}`;
		if (!c || version === lastSyncedVersion) return;
		lastSyncedVersion = version;
		editRisk = c.risk || 'low';
		editImpact = c.impact || 'medium';
		editImpl = c.implementation_plan ?? '';
		editBackout = c.backout_plan ?? '';
		editStart = toLocalInput(c.scheduled_start);
		editEnd = toLocalInput(c.scheduled_end);
	});

	// which transitions the UI offers for the current state (the server is the
	// authority; these are just the buttons a human would press next)
	function nextStates(state: string): { to: string; label: string; style: string }[] {
		switch (state) {
			case 'draft':
				return [
					{ to: 'assess', label: 'Start assessment', style: 'btn-info' },
					{ to: 'cancelled', label: 'Cancel', style: 'btn-error btn-outline' }
				];
			case 'assess':
				return [
					{ to: 'schedule', label: 'Schedule', style: 'btn-info' },
					{ to: 'submit', label: 'Submit for approval', style: 'btn-primary' },
					{ to: 'cancelled', label: 'Cancel', style: 'btn-error btn-outline' }
				];
			case 'schedule':
				return [
					{ to: 'submit', label: 'Submit for approval', style: 'btn-primary' },
					{ to: 'cancelled', label: 'Cancel', style: 'btn-error btn-outline' }
				];
			case 'approve':
				return [
					{ to: 'implement', label: 'Begin implementation', style: 'btn-primary' },
					{ to: 'cancelled', label: 'Cancel', style: 'btn-error btn-outline' }
				];
			case 'implement':
				return [{ to: 'verify', label: 'Implementation done → verify', style: 'btn-info' }];
			case 'verify':
				return [{ to: 'review', label: 'Verified → review', style: 'btn-info' }];
			case 'review':
				return [{ to: 'closed', label: 'Close with review note', style: 'btn-success' }];
			default:
				return [];
		}
	}

	function stepBadge(s: string): string {
		switch (s) {
			case 'active':
				return 'badge-warning';
			case 'approved':
				return 'badge-success';
			case 'rejected':
				return 'badge-error';
			case 'skipped':
				return 'badge-ghost';
			default:
				return 'badge-ghost';
		}
	}

	function approverLabel(step: ApprovalStep): string {
		return step.approver_kind === 'user' ? 'named approver' : `role: ${step.approver_ref}`;
	}

	const windows = $derived(data.conflicts?.windows ?? []);
	const overlaps = $derived((data.conflicts?.changes ?? []) as { number: string; short_description: string }[]);
	const tasks = $derived(Array.isArray(c?.tasks) ? (c.tasks as { desc: string; done: boolean }[]) : []);
</script>

<svelte:head>
	<title>quikticket — {c?.number ?? data.ref}</title>
</svelte:head>

{#if !c}
	<div class="alert alert-error mt-4">
		{data.status === 403
			? 'Change management needs change:read — sign in as staff.'
			: `No change matching "${data.ref}".`}
	</div>
{:else}
	<PageHeader
		title={c.number}
		description={c.short_description}
		breadcrumbs={[{ label: 'Changes', href: '/changes' }, { label: c.number }]}
	>
		{#snippet actions()}
			<span class="badge badge-outline">{c.kind}</span>
			<span class="badge badge-outline">{c.state}</span>
			<span class="badge {c.risk === 'high' ? 'badge-error' : 'badge-ghost'} badge-sm">risk: {c.risk}</span>
			<span class="badge {c.impact === 'critical' ? 'badge-error' : 'badge-ghost'} badge-sm">
				impact: {c.impact}
			</span>
			{#if c.model_name}<span class="badge badge-info badge-sm">model: {c.model_name}</span>{/if}
			<div class="text-right text-sm opacity-70">
				{#if c.ci_name}
					CI: <a class="link link-primary" href="/cmdb/{encodeURIComponent(c.ci_name)}">{c.ci_name}</a><br />
				{/if}
				{#if c.release_name}Release: {c.release_name}<br />{/if}
				{#if c.scheduled_start}
					Window: {fmtDateTime(c.scheduled_start)} → {fmtDateTime(c.scheduled_end)}<br />
				{/if}
				Submitted: {fmtDateTime(c.submitted_at)}
			</div>
		{/snippet}
	</PageHeader>

	{#if scheduleError}
		<div class="alert alert-error mt-3 text-sm">{scheduleError}</div>
	{/if}
	{#if form?.error}
		<div class="alert alert-error mt-3 text-sm">{form.error}</div>
	{/if}
	{#if form?.ok}
		<div class="alert alert-success mt-3 text-sm">{form.ok}</div>
	{/if}

	<div class="mt-4 grid gap-4 lg:grid-cols-3">
		<div class="space-y-4 lg:col-span-2">
			{#if c.description}
				<div class="card border">
					<div class="card-body">
						<h2 class="card-title text-lg">Details</h2>
						<p class="whitespace-pre-wrap text-sm">{c.description}</p>
					</div>
				</div>
			{/if}

			<div class="card border">
				<div class="card-body">
					<h2 class="card-title text-lg">Plans</h2>
					<div class="grid gap-4 md:grid-cols-2">
						<div>
							<h3 class="font-semibold text-sm uppercase opacity-60">Implementation</h3>
							<p class="whitespace-pre-wrap text-sm">{c.implementation_plan || '—'}</p>
						</div>
						<div>
							<h3 class="font-semibold text-sm uppercase opacity-60">Backout</h3>
							<p class="whitespace-pre-wrap text-sm">{c.backout_plan || '—'}</p>
						</div>
					</div>
					{#if tasks.length > 0 || canWrite}
						<h3 class="mt-3 font-semibold text-sm uppercase opacity-60">Tasks</h3>
						{#if tasks.length > 0}
							<ul class="mt-1 space-y-1 text-sm">
								{#each tasks as t, i (i)}
									<li class="flex items-center gap-2">
										{#if canWrite}
											<form method="POST" action="?/toggleTask" use:enhance={enhanceForm({ reset: false })} class="inline-flex items-center gap-2">
												<input type="hidden" name="csrf" value={data.csrf ?? ''} />
												<input type="hidden" name="index" value={i} />
												<input
													type="checkbox"
													class="checkbox checkbox-sm"
													checked={t.done}
													aria-label="Toggle task {t.desc}"
													onchange={(e) => e.currentTarget.form?.requestSubmit()}
												/>
												<span class={t.done ? 'line-through opacity-50' : ''}>{t.desc}</span>
											</form>
										{:else}
											<input type="checkbox" class="checkbox checkbox-sm" checked={t.done} disabled />
											<span class={t.done ? 'line-through opacity-50' : ''}>{t.desc}</span>
										{/if}
									</li>
								{/each}
							</ul>
						{:else}
							<p class="mt-1 text-xs opacity-60">No implementation tasks yet.</p>
						{/if}
						{#if canWrite}
							<form class="mt-2 flex items-center gap-2" method="POST" action="?/addTask" use:enhance={enhanceForm()}>
								<input type="hidden" name="csrf" value={data.csrf ?? ''} />
								<input
									class="input input-xs input-bordered flex-1"
									name="desc"
									placeholder="Add checklist task…"
									required
								/>
								<button class="btn btn-xs btn-outline" type="submit">Add task</button>
							</form>
						{/if}
					{/if}
					{#if c.verify_notes}
						<h3 class="mt-3 font-semibold text-sm uppercase opacity-60">Verification</h3>
						<p class="text-sm">{c.verify_notes}</p>
					{/if}
					{#if c.review_notes}
						<h3 class="mt-3 font-semibold text-sm uppercase opacity-60">Post-implementation review</h3>
						<p class="text-sm">{c.review_notes}</p>
					{/if}
					{#if canEdit}
						<form
							class="mt-4 space-y-3 border-t border-base-300 pt-3"
							method="POST"
							action="?/update"
							use:enhance={stampedEnhance({ reset: false })}
						>
							<h3 class="font-semibold text-sm">Edit plan and window</h3>
							<input type="hidden" name="csrf" value={data.csrf ?? ''} />
							<input type="hidden" name="prev_risk" value={c.risk} />
							<input type="hidden" name="prev_impact" value={c.impact} />
							<input type="hidden" name="prev_implementation_plan" value={c.implementation_plan ?? ''} />
							<input type="hidden" name="prev_backout_plan" value={c.backout_plan ?? ''} />
							<input type="hidden" name="prev_scheduled_start" value={windowStart} />
							<input type="hidden" name="prev_scheduled_end" value={windowEnd} />
							<div class="flex flex-wrap gap-3">
								<label class="text-xs opacity-70">
									Risk
									<select class="select select-sm select-bordered mt-1 block" name="risk" bind:value={editRisk}>
										{#each ['low', 'moderate', 'high'] as r (r)}
											<option value={r}>{r}</option>
										{/each}
									</select>
								</label>
								<label class="text-xs opacity-70">
									Impact
									<select class="select select-sm select-bordered mt-1 block" name="impact" bind:value={editImpact}>
										{#each ['low', 'medium', 'high', 'critical'] as r (r)}
											<option value={r}>{r}</option>
										{/each}
									</select>
								</label>
							</div>
							<label class="block text-xs opacity-70">
								Implementation plan
								<textarea
									class="textarea textarea-bordered mt-1 w-full"
									name="implementation_plan"
									rows="3"
									bind:value={editImpl}></textarea>
							</label>
							<label class="block text-xs opacity-70">
								Backout plan
								<textarea
									class="textarea textarea-bordered mt-1 w-full"
									name="backout_plan"
									rows="3"
									bind:value={editBackout}></textarea>
							</label>
							<div class="grid gap-3 md:grid-cols-2">
								<label class="block text-xs opacity-70">
									Window start
									<input
										class="input input-sm input-bordered mt-1 w-full"
										type="datetime-local"
										name="scheduled_start"
										bind:value={editStart}
									/>
								</label>
								<label class="block text-xs opacity-70">
									Window end
									<input
										class="input input-sm input-bordered mt-1 w-full"
										type="datetime-local"
										name="scheduled_end"
										bind:value={editEnd}
									/>
								</label>
							</div>
							<button class="btn btn-sm btn-primary" type="submit">Save</button>
						</form>
					{/if}
				</div>
			</div>

			{#if windows.length > 0 || overlaps.length > 0}
				<div class="card border border-warning">
					<div class="card-body">
						<h2 class="card-title text-lg">⚠ Conflicts flagged at scheduling</h2>
						{#each windows as w (w.id)}
							<div class="text-sm">
								Maintenance window <span class="font-semibold">{w.name}</span>
								({w.kind}) {fmtDateTime(w.start_at)} → {fmtDateTime(w.end_at)} — collides via <code>{w.shares_ci}</code>
							</div>
						{/each}
						{#each overlaps as o (`${o.number}`)}
							<div class="text-sm">
								Overlaps change
								<a class="link link-primary" href="/changes/{o.number}">{o.number}</a>: {o.short_description}
							</div>
						{/each}
					</div>
				</div>
			{/if}

			<div class="card border">
				<div class="card-body">
					<h2 class="card-title text-lg">Audit</h2>
					<ul class="space-y-1 text-sm">
						{#each data.audit as a (a.id)}
							<li class="flex gap-2">
								<span class="font-mono opacity-50">{fmtDateTime(a.created_at)}</span>
								<span class="font-semibold">{a.action}</span>
								<span class="opacity-60">{a.actor ?? ''}</span>
							</li>
						{:else}
							<li class="opacity-60">No entries yet.</li>
						{/each}
					</ul>
				</div>
			</div>
		</div>

		<div class="space-y-4">
			<div class="card border">
				<div class="card-body">
					<h2 class="card-title text-lg">Lifecycle</h2>
					{#if nextStates(c.state).length === 0}
						<p class="text-sm opacity-60">This change is {c.state} — nothing more to do.</p>
					{/if}
					<div class="space-y-3">
						{#each nextStates(c.state) as ns (ns.to)}
							{#if ns.to === 'schedule'}
								<form
									class="card border bg-base-200 p-3"
									method="POST"
									action="?/transition"
									use:enhance={stampedEnhance()}
								>
									<input type="hidden" name="to" value="schedule" />
									<input type="hidden" name="csrf" value={data.csrf ?? ''} />
									<label class="block text-xs opacity-70">
										Start
										<input class="input input-sm input-bordered w-full" type="datetime-local" name="scheduled_start" required />
									</label>
									<label class="mt-2 block text-xs opacity-70">
										End
										<input class="input input-sm input-bordered w-full" type="datetime-local" name="scheduled_end" required />
									</label>
									<button class="btn btn-sm btn-info mt-2 w-full" type="submit">Schedule (scans conflicts)</button>
								</form>
							{:else}
								<form method="POST" action="?/transition" use:enhance={enhanceForm()}>
									<input type="hidden" name="to" value={ns.to} />
									<input type="hidden" name="csrf" value={data.csrf ?? ''} />
									{#if ns.to === 'review'}
										<textarea
											class="textarea textarea-bordered textarea-sm mb-2 w-full"
											name="notes"
											rows="2"
											aria-label="Verification notes"
											placeholder="Verification notes (what was checked, and the result)"
											value={c.verify_notes ?? ''}></textarea>
									{/if}
									{#if ns.to === 'closed'}
										<textarea
											class="textarea textarea-bordered textarea-sm mb-2 w-full"
											name="notes"
											rows="2"
											placeholder="Post-implementation review notes (required)"
											required></textarea>
									{/if}
									<button class="btn btn-sm {ns.style} w-full" type="submit">{ns.label}</button>
								</form>
							{/if}
						{/each}
					</div>
				</div>
			</div>

			<div class="card border">
				<div class="card-body">
					<h2 class="card-title text-lg">
						Approvals
						{#if data.approvals}
							<span class="badge badge-sm {data.approvals.state === 'approved'
									? 'badge-success'
									: data.approvals.state === 'rejected'
										? 'badge-error'
										: 'badge-warning'}">{data.approvals.state}</span>
						{/if}
					</h2>
					{#if !data.approvals}
						<p class="text-sm opacity-60">No approval request (draft, or a pre-approved standard change).</p>
					{:else if data.approvals.steps.length === 0}
						<p class="text-sm opacity-60">No steps recorded.</p>
					{:else}
						<ol class="steps steps-vertical w-full">
							{#each data.approvals.steps as s (s.id)}
								<li class="step my-1 w-full" data-step={s.state === 'approved' ? 'success' : ''}>
									<div class="flex w-full items-center justify-between gap-2 text-left">
										<div>
											<div class="text-sm">
												<span class="font-semibold">{s.step_no}. {s.label}</span>
												<span class="badge {stepBadge(s.state)} badge-sm">{s.state}</span>
												{#if s.escalated_at}<span class="badge badge-error badge-sm">escalated</span>{/if}
											</div>
											<div class="text opacity-60 text-xs">
												{approverLabel(s)}
												{#if s.due_at} · due {fmtDateTime(s.due_at)}{/if}
												{#if s.decision_note} · “{s.decision_note}”{/if}
											</div>
										</div>
									</div>
								</li>
							{/each}
						</ol>
						{#if data.approvals.state === 'pending' && (canApprove || data.approvals.steps.some((s) => s.state === 'active' && s.my_turn))}
							<form class="mt-2 space-y-2" method="POST" action="?/approve" use:enhance={enhanceForm()}>
								<input type="hidden" name="csrf" value={data.csrf ?? ''} />
								<textarea class="textarea textarea-bordered textarea-sm w-full" name="comment" rows="1" placeholder="Decision note (optional)"></textarea>
								<div class="flex gap-2">
									<button class="btn btn-sm btn-success flex-1" type="submit">Approve step</button>
								</div>
							</form>
							<form class="mt-2" method="POST" action="?/reject" use:enhance={enhanceForm()}>
								<input type="hidden" name="csrf" value={data.csrf ?? ''} />
								<textarea class="textarea textarea-bordered textarea-sm w-full" name="comment" rows="1" placeholder="Why are you rejecting?" required></textarea>
								<button class="btn btn-sm btn-error btn-outline mt-2 w-full" type="submit">Reject (vetoes the request)</button>
							</form>
						{:else if data.approvals.state === 'pending'}
							<p class="mt-2 text-xs opacity-60">Waiting on CAB / eligible approver</p>
						{/if}
					{/if}
				</div>
			</div>
		</div>
	</div>
{/if}
