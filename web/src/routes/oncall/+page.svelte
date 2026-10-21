<script lang="ts">
	import { enhance } from '$app/forms';
	import PageHeader from '#lib/components/PageHeader.svelte';
	import { enhanceForm } from '#lib/enhance';
	import type { ActionData, PageData } from './$types';
	import type { OncallShift } from './+page.server';

	interface Props {
		data: PageData;
		form?: ActionData;
	}

	let { data, form }: Props = $props();

	const groupNames = $derived(new Map(data.groups.map((g) => [g.id, g.name])));

	const browserTz = $derived(
		typeof Intl !== 'undefined'
			? Intl.DateTimeFormat().resolvedOptions().timeZone || 'Local'
			: 'Local'
	);

	function whenLocal(t: string): string {
		const d = new Date(t);
		if (isNaN(d.getTime())) return t;
		return d.toLocaleString(undefined, {
			month: 'short',
			day: 'numeric',
			hour: '2-digit',
			minute: '2-digit'
		});
	}

	function whenUtc(t: string): string {
		const d = new Date(t);
		if (isNaN(d.getTime())) return '';
		return (
			d.toLocaleString('en-US', {
				month: 'short',
				day: 'numeric',
				hour: '2-digit',
				minute: '2-digit',
				hour12: false,
				timeZone: 'UTC'
			}) + ' UTC'
		);
	}

	function sourceBadge(s: string): string {
		switch (s) {
			case 'override':
				return 'badge-warning';
			case 'schedule':
				return 'badge-success';
			case 'rotation':
				return 'badge-info';
			default:
				return 'badge-error';
		}
	}

	// 14-Day Coverage Timeline Strip calculations
	const windowStartMs = $derived(new Date(data.windowStart).getTime());
	const windowSpanMs = 14 * 24 * 3600_000;
	const windowEndMs = $derived(windowStartMs + windowSpanMs);

	const dayTicks = $derived.by(() => {
		const ticks: { label: string; pct: number }[] = [];
		const base = new Date(windowStartMs);
		base.setUTCHours(0, 0, 0, 0);
		for (let i = 0; i <= 14; i++) {
			const t = base.getTime() + i * 24 * 3600_000;
			if (t < windowStartMs) continue;
			if (t > windowEndMs) break;
			const pct = ((t - windowStartMs) / windowSpanMs) * 100;
			const label = new Date(t).toLocaleDateString('en-US', {
				month: 'short',
				day: 'numeric',
				timeZone: 'UTC'
			});
			ticks.push({ label, pct });
		}
		return ticks;
	});

	interface Segment {
		leftPct: number;
		widthPct: number;
		kind: 'schedule' | 'override' | 'gap';
		label: string;
	}

	function buildGroupTimeline(groupId: string, allShifts: OncallShift[]): {
		segments: Segment[];
		gapHours: number;
	} {
		const gShifts = (allShifts ?? [])
			.filter((s) => s.group_id === groupId)
			.map((s) => ({
				start: Math.max(windowStartMs, new Date(s.starts_at).getTime()),
				end: Math.min(windowEndMs, new Date(s.ends_at).getTime()),
				kind: (s.kind === 'override' ? 'override' : 'schedule') as 'override' | 'schedule',
				user: s.user_name,
				note: s.note
			}))
			.filter((s) => !isNaN(s.start) && !isNaN(s.end) && s.end > s.start)
			.sort((a, b) => a.start - b.start);

		const segments: Segment[] = [];
		for (const s of gShifts) {
			const leftPct = ((s.start - windowStartMs) / windowSpanMs) * 100;
			const widthPct = Math.max(0.8, ((s.end - s.start) / windowSpanMs) * 100);
			segments.push({
				leftPct,
				widthPct,
				kind: s.kind,
				label: `${s.user} (${s.kind})${s.note ? ` — ${s.note}` : ''}`
			});
		}

		// Compute uncovered gap intervals across [windowStartMs, windowEndMs]
		const merged: { start: number; end: number }[] = [];
		for (const s of gShifts) {
			if (merged.length === 0 || s.start > merged[merged.length - 1].end) {
				merged.push({ start: s.start, end: s.end });
			} else {
				merged[merged.length - 1].end = Math.max(merged[merged.length - 1].end, s.end);
			}
		}

		let cursor = windowStartMs;
		let gapMs = 0;
		for (const m of merged) {
			if (m.start > cursor) {
				const d = m.start - cursor;
				gapMs += d;
				segments.push({
					leftPct: ((cursor - windowStartMs) / windowSpanMs) * 100,
					widthPct: (d / windowSpanMs) * 100,
					kind: 'gap',
					label: `Uncovered gap (${Math.round(d / 3600_000)}h)`
				});
			}
			cursor = Math.max(cursor, m.end);
		}
		if (cursor < windowEndMs) {
			const d = windowEndMs - cursor;
			gapMs += d;
			segments.push({
				leftPct: ((cursor - windowStartMs) / windowSpanMs) * 100,
				widthPct: (d / windowSpanMs) * 100,
				kind: 'gap',
				label: `Uncovered gap (${Math.round(d / 3600_000)}h)`
			});
		}

		return {
			segments,
			gapHours: Math.round(gapMs / 3600_000)
		};
	}
</script>

<svelte:head>
	<title>quikticket — On-call</title>
</svelte:head>

<PageHeader
	title="On-call"
	description="Who holds the phone, and when. Scheduled shifts win over the v1 rotation; overrides win over everything. The routing engine's on_call assignment reads exactly this."
>
	{#snippet actions()}
		<span class="badge badge-sm badge-outline font-mono" title="Browser local timezone vs server UTC">
			Local: {browserTz} · Inputs in UTC
		</span>
	{/snippet}
</PageHeader>

{#if form?.error}
	<div class="alert alert-error text-sm mb-4" role="alert" aria-live="polite">{form.error}</div>
{:else if form?.ok}
	<div class="alert alert-success text-sm mb-4" role="status" aria-live="polite">{form.ok}</div>
{/if}

{#if data.denied}
	<div class="alert alert-warning mt-2" role="alert">On-call is a staff view — sign in with a staff account.</div>
{:else}
	<div class="grid gap-3 sm:grid-cols-2 lg:grid-cols-3 mt-2">
		{#each data.onNow as g (g.group_id)}
			<div class="card border border-base-200 bg-base-100 shadow-sm">
				<div class="card-body p-4 gap-1">
					<div class="flex items-center justify-between">
						<h2 class="font-semibold">{g.group_name}</h2>
						<span class="badge badge-sm {sourceBadge(g.source)}">{g.source}</span>
					</div>
					{#if g.user_name}
						<p class="text-lg font-medium">{g.user_name}</p>
						{#if g.ends_at}
							<p class="text-xs opacity-60">
								until {whenLocal(g.ends_at)}
								<span class="font-mono opacity-75">({whenUtc(g.ends_at)})</span>
							</p>
						{/if}
					{:else}
						<p class="text-lg italic opacity-50">nobody — assign a shift</p>
					{/if}
				</div>
			</div>
		{:else}
			<p class="opacity-60 text-sm">No groups yet.</p>
		{/each}
	</div>

	{#if data.groups.length > 0}
		<div class="card bg-base-100 shadow-sm border border-base-200 mt-6">
			<div class="card-body p-4 space-y-3">
				<div class="flex flex-wrap items-center justify-between gap-2">
					<div>
						<h2 class="card-title text-base">14-Day Coverage Timeline Strip</h2>
						<p class="text-xs opacity-60">
							Visual shift coverage by support group over the next 14 days (UTC). Uncovered gaps fall back to v1 group rotation.
						</p>
					</div>
					<div class="flex items-center gap-3 text-xs">
						<span class="inline-flex items-center gap-1">
							<span class="inline-block size-2.5 rounded-xs bg-success"></span> Scheduled
						</span>
						<span class="inline-flex items-center gap-1">
							<span class="inline-block size-2.5 rounded-xs bg-warning"></span> Override
						</span>
						<span class="inline-flex items-center gap-1">
							<span class="inline-block size-2.5 rounded-xs bg-error/25 border border-error/40"></span> Uncovered gap
						</span>
					</div>
				</div>

				<div class="space-y-2.5 pt-1">
					{#each data.groups as g (g.id)}
						{@const tl = buildGroupTimeline(g.id, data.shifts)}
						<div class="grid grid-cols-1 sm:grid-cols-[160px_1fr_auto] items-center gap-2 text-xs">
							<div class="font-medium truncate" title={g.name}>{g.name}</div>
							<div class="relative h-6 rounded bg-base-200 overflow-hidden border border-base-300">
								{#each tl.segments as seg, idx (idx)}
									{#if seg.kind === 'gap'}
										<div
											class="absolute top-0 bottom-0 bg-error/15 border-x border-error/30"
											style="left: {seg.leftPct}%; width: {seg.widthPct}%;"
											title={seg.label}
										></div>
									{:else if seg.kind === 'override'}
										<div
											class="absolute top-0.5 bottom-0.5 rounded-xs bg-warning text-warning-content px-1 truncate flex items-center text-[10px] font-medium shadow-xs z-10"
											style="left: {seg.leftPct}%; width: {seg.widthPct}%;"
											title={seg.label}
										>
											{seg.label}
										</div>
									{:else}
										<div
											class="absolute top-1 bottom-1 rounded-xs bg-success text-success-content px-1 truncate flex items-center text-[10px] font-medium"
											style="left: {seg.leftPct}%; width: {seg.widthPct}%;"
											title={seg.label}
										>
											{seg.label}
										</div>
									{/if}
								{/each}
							</div>
							<div class="w-24 text-right font-mono text-[11px]">
								{#if tl.gapHours > 0}
									<span class="text-warning">{tl.gapHours}h gap</span>
								{:else}
									<span class="text-success">100% covered</span>
								{/if}
							</div>
						</div>
					{/each}

					<div class="grid grid-cols-1 sm:grid-cols-[160px_1fr_auto] items-center gap-2 pt-1">
						<div></div>
						<div class="relative h-4 text-[10px] opacity-60 font-mono">
							{#each dayTicks as tick, i (i)}
								{#if i % 2 === 0}
									<span
										class="absolute -translate-x-1/2 whitespace-nowrap"
										style="left: {tick.pct}%;"
									>
										{tick.label}
									</span>
								{/if}
							{/each}
						</div>
						<div class="w-24"></div>
					</div>
				</div>
			</div>
		</div>
	{/if}

	<div class="card bg-base-100 shadow-sm border border-base-200 mt-6">
		<div class="card-body p-4">
			<h2 class="card-title text-base">Next 14 days ({data.shifts.length} shifts)</h2>
			<div class="overflow-x-auto">
				<table class="table table-sm">
					<thead>
						<tr>
							<th>Group</th>
							<th>Who</th>
							<th>Starts ({browserTz} / UTC)</th>
							<th>Ends ({browserTz} / UTC)</th>
							<th>Kind</th>
							<th></th>
						</tr>
					</thead>
					<tbody>
						{#each data.shifts as sh (sh.id)}
							<tr class="hover">
								<td>{groupNames.get(sh.group_id) ?? sh.group_id.slice(0, 8)}</td>
								<td>
									{sh.user_name}
									{#if sh.note}<div class="text-xs opacity-60">{sh.note}</div>{/if}
								</td>
								<td class="text-xs">
									<div>{whenLocal(sh.starts_at)}</div>
									<div class="font-mono text-[11px] opacity-60">{whenUtc(sh.starts_at)}</div>
								</td>
								<td class="text-xs">
									<div>{whenLocal(sh.ends_at)}</div>
									<div class="font-mono text-[11px] opacity-60">{whenUtc(sh.ends_at)}</div>
								</td>
								<td>
									<span class="badge badge-sm {sh.kind === 'override' ? 'badge-warning' : 'badge-ghost'}">
										{sh.kind}
									</span>
								</td>
								<td>
									{#if data.writer}
										<form method="POST" action="?/delshift" use:enhance={enhanceForm()}>
											<input type="hidden" name="id" value={sh.id} />
											<button class="btn btn-xs btn-ghost" type="submit">remove</button>
										</form>
									{/if}
								</td>
							</tr>
						{:else}
							<tr><td colspan="6" class="opacity-60">Nothing scheduled — the v1 rotations hold.</td></tr>
						{/each}
					</tbody>
				</table>
			</div>
		</div>
	</div>

	{#if data.writer}
		<datalist id="oncall-users">
			{#each data.people as p (p.email || p.user_id)}
				<option value={p.email || p.user_id} label={p.name ? `${p.name} (${p.email || p.user_id})` : p.email || p.user_id}></option>
			{/each}
		</datalist>

		<div class="grid gap-4 lg:grid-cols-2 mt-4">
			<div class="card border border-base-200 bg-base-100 shadow-sm">
				<div class="card-body p-4">
					<h2 class="card-title text-base">Schedule a shift</h2>
					<form
						class="space-y-2 text-sm"
						method="POST"
						action="?/shift"
						use:enhance={enhanceForm({ reset: true })}
					>
						<div class="grid grid-cols-2 gap-2">
							<label class="form-control">
								<span class="label-text">Group *</span>
								<select class="select select-sm select-bordered" name="group" required>
									{#each data.groups as g (g.id)}
										<option value={g.name}>{g.name}</option>
									{/each}
								</select>
							</label>
							<label class="form-control">
								<span class="label-text">Kind</span>
								<select class="select select-sm select-bordered" name="kind">
									<option value="schedule">schedule</option>
									<option value="override">override</option>
								</select>
							</label>
						</div>
						<label class="form-control">
							<span class="label-text">User (email or id) *</span>
							<input
								class="input input-sm input-bordered"
								name="user"
								list="oncall-users"
								required
								placeholder="agent@demo.local"
								value={form && 'user' in form && typeof form.user === 'string' ? form.user : ''}
							/>
						</label>
						<div class="grid grid-cols-2 gap-2">
							<label class="form-control">
								<span class="label-text">Starts (UTC) *</span>
								<input
									class="input input-sm input-bordered"
									type="datetime-local"
									name="starts_at"
									required
									value={form && 'starts_at' in form && typeof form.starts_at === 'string' ? form.starts_at : ''}
								/>
							</label>
							<label class="form-control">
								<span class="label-text">Ends (UTC) *</span>
								<input
									class="input input-sm input-bordered"
									type="datetime-local"
									name="ends_at"
									required
									value={form && 'ends_at' in form && typeof form.ends_at === 'string' ? form.ends_at : ''}
								/>
							</label>
						</div>
						<label class="form-control">
							<span class="label-text">Note</span>
							<input
								class="input input-sm input-bordered"
								name="note"
								placeholder="on-call for VPN issues"
								value={form && 'note' in form && typeof form.note === 'string' ? form.note : ''}
							/>
						</label>
						<button class="btn btn-sm btn-primary" type="submit">Schedule</button>
					</form>
				</div>
			</div>

			<div class="card border border-base-200 bg-base-100 shadow-sm">
				<div class="card-body p-4">
					<h2 class="card-title text-base">Weekly rota generator</h2>
					<form
						class="space-y-2 text-sm"
						method="POST"
						action="?/expand"
						use:enhance={enhanceForm({ reset: false })}
					>
						<div class="grid grid-cols-2 gap-2">
							<label class="form-control">
								<span class="label-text">Group *</span>
								<select class="select select-sm select-bordered" name="group" required>
									{#each data.groups as g (g.id)}
										<option value={g.name}>{g.name}</option>
									{/each}
								</select>
							</label>
							<label class="form-control">
								<span class="label-text">Weekday</span>
								<select class="select select-sm select-bordered" name="weekday">
									{#each ['mon', 'tue', 'wed', 'thu', 'fri', 'sat', 'sun'] as d (d)}
										<option value={d}>{d}</option>
									{/each}
								</select>
							</label>
						</div>
						<div class="grid grid-cols-3 gap-2">
							<label class="form-control">
								<span class="label-text">Start (UTC)</span>
								<input
									class="input input-sm input-bordered"
									type="time"
									name="start"
									value={form && 'start' in form && typeof form.start === 'string' ? form.start : '09:00'}
									required
								/>
							</label>
							<label class="form-control">
								<span class="label-text">Hours/shift</span>
								<input
									class="input input-sm input-bordered"
									type="number"
									name="hours"
									value={form && 'hours' in form && typeof form.hours === 'string' ? form.hours : '24'}
									min="1"
									max="168"
									required
								/>
							</label>
							<label class="form-control">
								<span class="label-text">Weeks</span>
								<input
									class="input input-sm input-bordered"
									type="number"
									name="weeks"
									value={form && 'weeks' in form && typeof form.weeks === 'string' ? form.weeks : '4'}
									min="1"
									max="26"
									required
								/>
							</label>
						</div>
						<label class="form-control">
							<span class="label-text">Users (comma-separated, rotate weekly) *</span>
							<input
								class="input input-sm input-bordered"
								name="users"
								list="oncall-users"
								required
								placeholder="alice@demo.local, bob@demo.local"
								value={form && 'users' in form && typeof form.users === 'string' ? form.users : ''}
							/>
						</label>
						<p class="text-xs opacity-60">
							Expands into concrete shifts starting at the next occurrence of that weekday (in UTC) — what you can list, you get.
						</p>
						<button class="btn btn-sm btn-primary" type="submit">Generate rota</button>
					</form>
				</div>
			</div>
		</div>
	{/if}
{/if}
