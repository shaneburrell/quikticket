<script lang="ts">
	import { enhance, type SubmitFunction } from '$app/forms';
	import PageHeader from '#lib/components/PageHeader.svelte';
	import ConditionBuilder from '#lib/components/ConditionBuilder.svelte';
	import { priorityBadgeClass, ticketStatusTone } from '#lib/badges';
	import { enhanceForm } from '#lib/enhance';
	import { confirmAction } from '#lib/confirm.svelte';
	import { ago } from '#lib/time';
	import type { ActionData, PageData } from './$types';
	import type { AutomationView, RoutingGroup, RoutingRuleView, SimulationResult } from './+page.server';

	interface Props {
		data: PageData;
		form?: ActionData;
	}

	let { data, form }: Props = $props();

	const selected = $derived(data.selected || 'All open work');

	const STRATEGIES = ['round_robin', 'least_loaded', 'manual', 'on_call'];
	const ASSIGNS = ['group_strategy', 'round_robin', 'least_loaded', 'on_call', 'lead', 'keep'];
	const PRIORITIES = ['critical', 'high', 'medium', 'low'];
	const COND_FIELDS = ['priority', 'type', 'category', 'subcategory', 'source', 'impact', 'urgency', 'tags'];
	const COND_OPS = ['eq', 'ne', 'in', 'not_in', 'set', 'empty'];

	function statusBadge(status?: string | null, category?: string | null): string {
		if (category) return `badge badge-sm ${ticketStatusTone(category)}`;
		const s = (status ?? '').toLowerCase();
		if (s === 'pending' || s === 'awaiting_approval' || s === 'on_hold') return 'badge badge-sm badge-warning';
		if (s === 'resolved') return 'badge badge-sm badge-success';
		if (s === 'closed') return 'badge badge-sm badge-neutral';
		if (s === 'canceled' || s === 'cancelled') return 'badge badge-sm badge-error';
		return `badge badge-sm ${ticketStatusTone('open')}`;
	}

	function priorityBadge(priority?: string | null): string {
		return priorityBadgeClass(priority);
	}

	function pretty(v: unknown, empty = ''): string {
		if (v == null) return empty;
		try {
			return JSON.stringify(v, null, 2);
		} catch {
			return empty;
		}
	}

	function condSummary(conditions: unknown): string {
		if (!Array.isArray(conditions) || conditions.length === 0) return 'every ticket';
		return conditions
			.map((c) => {
				const row = c as { field?: string; op?: string; value?: unknown };
				const value = row.value === undefined ? '' : ` ${JSON.stringify(row.value)}`;
				return `${row.field ?? ''} ${row.op ?? ''}${value}`.trim();
			})
			.join(' · ');
	}

	function actionSummary(a: RoutingRuleView['actions']): string {
		const parts = [
			a.queue ? `queue ${a.queue}` : '',
			a.group ? `group ${a.group}` : '',
			a.assign ? `assign ${a.assign}` : '',
			a.priority ? `priority ${a.priority}` : '',
			a.category ? `category ${a.category}` : ''
		].filter(Boolean);
		return parts.length ? parts.join(' · ') : 'no actions';
	}

	function onCallValue(g: RoutingGroup): string {
		try {
			return JSON.stringify(g.on_call ?? {});
		} catch {
			return '{}';
		}
	}

	// Visual condition builder & JSON validator state for new rule
	let newRuleConditions = $state('[]');
	let newRuleFields = $state('');
	let helperField = $state('priority');
	let helperOp = $state('eq');
	let helperVal = $state('critical');

	function validateJsonArray(raw: string): string | null {
		const s = raw.trim();
		if (!s) return null;
		try {
			const parsed = JSON.parse(s);
			if (!Array.isArray(parsed)) return 'Must be a JSON array (e.g. [{"field":"priority","op":"eq","value":"high"}]).';
			return null;
		} catch (e) {
			return `Invalid JSON syntax: ${e instanceof Error ? e.message : 'parse error'}`;
		}
	}

	function validateJsonObject(raw: string): string | null {
		const s = raw.trim();
		if (!s) return null;
		try {
			const parsed = JSON.parse(s);
			if (parsed == null || typeof parsed !== 'object' || Array.isArray(parsed)) {
				return 'Must be a JSON object (e.g. {"custom.site":"nyc"}).';
			}
			return null;
		} catch (e) {
			return `Invalid JSON syntax: ${e instanceof Error ? e.message : 'parse error'}`;
		}
	}

	const newCondError = $derived(validateJsonArray(newRuleConditions));
	const newFieldsError = $derived(validateJsonObject(newRuleFields));
	// Same check for each existing rule's Fields box, keyed by rule id.
	let editFieldsErrors = $state<Record<string, string | null>>({});

	/** enhanceForm behind a confirmation dialog, for anything that deletes. */
	function confirmDelete(title: string, description: string): SubmitFunction {
		const submit = enhanceForm();
		return async (input) => {
			const res = await confirmAction({ title, description, confirmLabel: 'Delete', tone: 'danger' });
			if (!res.confirmed) {
				input.cancel();
				return;
			}
			return submit(input);
		};
	}

	// ---- automations ----
	const TRIGGERS = ['ticket_updated', 'comment_added', 'status_changed', 'schedule_hourly'];
	function triggerLabel(t: string): string {
		return t === 'schedule_hourly' ? 'hourly sweep' : `on ${t.replaceAll('_', ' ')}`;
	}
	function automationSummary(a: AutomationView['actions']): string {
		const parts = Object.entries(a ?? {})
			.filter(([, v]) => v !== '' && v != null && !(Array.isArray(v) && v.length === 0))
			.map(([k, v]) => `${k.replaceAll('_', ' ')} ${Array.isArray(v) ? v.join(', ') : typeof v === 'object' ? JSON.stringify(v) : String(v)}`);
		return parts.length ? parts.join(' · ') : 'no actions';
	}
	const eventAutomations = $derived(data.automations.filter((a) => a.trigger !== 'schedule_hourly').length);
	const hourlyAutomations = $derived(data.automations.length - eventAutomations);

	// ---- dry-run routing simulator ----
	type SimForm = {
		simulation?: SimulationResult;
		sim_title?: string;
		sim_type?: string;
		sim_priority?: string;
		sim_category?: string;
		sim_tags?: string;
	};
	const simForm = $derived(form as SimForm | null | undefined);
	const simulation = $derived(simForm?.simulation ?? null);
	function personName(id?: string): string {
		if (!id) return '';
		const p = data.people.find((x) => x.user_id === id);
		return p ? p.name || p.email || id : id;
	}

	function appendConditionToNewRule() {
		let list: unknown[] = [];
		try {
			const parsed = JSON.parse(newRuleConditions.trim() || '[]');
			if (Array.isArray(parsed)) list = parsed;
		} catch {
			// if invalid, start fresh only if empty
			return;
		}
		const cond: Record<string, unknown> = { field: helperField, op: helperOp };
		if (helperOp !== 'set' && helperOp !== 'empty') {
			if (helperOp === 'in' || helperOp === 'not_in') {
				cond.value = helperVal
					.split(',')
					.map((s) => s.trim())
					.filter(Boolean);
			} else {
				cond.value = helperVal.trim();
			}
		}
		list.push(cond);
		newRuleConditions = JSON.stringify(list, null, 2);
	}
</script>

<svelte:head>
	<title>quikticket — Queues</title>
</svelte:head>

<PageHeader
	title="Queues & teams"
	description="Where work lands: routing rules stamp queues and owners, this page shows the result."
/>

{#if form?.error}
	<div class="alert alert-error text-sm mb-4" role="alert" aria-live="polite">{form.error}</div>
{:else if form?.ok}
	<div class="alert alert-success text-sm mb-4" role="status" aria-live="polite">{form.ok}</div>
{/if}

<section aria-labelledby="triage-workload-heading" class="space-y-4">
	<div class="flex items-center justify-between">
		<h2 id="triage-workload-heading" class="text-sm font-semibold uppercase tracking-wider opacity-70">
			Triage Queue &amp; Team Workload
		</h2>
	</div>

	<div class="grid gap-6 lg:grid-cols-[320px_1fr]">
		<div class="space-y-6">
			<div class="card bg-base-100 shadow-sm border border-base-200">
				<div class="card-body p-4">
					<h3 class="card-title text-base">Queues</h3>
					{#if data.queues.length === 0}
						<p class="text-sm opacity-60">No queues visible (staff only).</p>
					{:else}
						<ul class="menu menu-sm -mx-2">
							<li>
								<a href="/queues" class={!data.selected ? 'active' : ''}>
									<span>All open work</span>
								</a>
							</li>
							{#each data.queues as q (q.id)}
								<li>
									<a
										href="/queues?queue={encodeURIComponent(q.name)}"
										class={data.selected === q.name ? 'active' : ''}
									>
										<span class="truncate">{q.name}</span>
										<span class="badge badge-sm badge-ghost">{q.open_count}</span>
									</a>
								</li>
							{/each}
						</ul>
					{/if}
				</div>
			</div>

			<div class="card bg-base-100 shadow-sm border border-base-200">
				<div class="card-body p-4">
					<h3 class="card-title text-base">Team workload</h3>
					{#each data.groups as g (g.id)}
						<div class="border-t border-base-200 pt-2 mt-2 first:border-0 first:pt-0 first:mt-0">
							<div class="flex items-center justify-between">
								<span class="font-semibold text-sm">{g.name}</span>
								<span class="flex items-center gap-1">
									<span class="badge badge-xs badge-outline" title="assignment strategy">{g.strategy}</span>
									<span class="badge badge-sm badge-ghost" title="open tickets owned">{g.open_tickets}</span>
								</span>
							</div>
							<ul class="mt-1 space-y-0.5">
								{#each g.members ?? [] as m (m.user_id)}
									<li class="flex items-center justify-between text-xs">
										<span class="truncate">
											{#if m.member_role === 'lead'}<span class="badge badge-xs badge-primary mr-1">lead</span>{/if}
											{m.name}
										</span>
										<span class="font-mono opacity-70">{m.open_tickets}</span>
									</li>
								{/each}
							</ul>
						</div>
					{/each}
				</div>
			</div>
		</div>

		<div class="card bg-base-100 shadow-sm border border-base-200">
			<div class="card-body p-4">
				<div class="flex flex-wrap items-center justify-between gap-2">
					<h3 class="card-title text-base">{selected}</h3>
					<span class="badge badge-sm badge-ghost">{data.tickets.length} open</span>
				</div>
				{#if data.ticketsError}
					<div class="alert alert-warning text-sm" role="alert">{data.ticketsError}</div>
				{:else if data.tickets.length === 0}
					<p class="text-sm opacity-60">Nothing open here. The queue gods are smiling.</p>
				{:else}
					<div class="overflow-x-auto">
						<table class="table table-sm">
							<thead>
								<tr class="text-left">
									<th>Number</th>
									<th>Title</th>
									<th>Status</th>
									<th>Priority</th>
									<th>Assignee</th>
									{#if !data.selected}<th>Queue</th>{/if}
									{#if data.canAssign}<th class="text-right">Action</th>{/if}
								</tr>
							</thead>
							<tbody>
								{#each data.tickets as t (t.id)}
									<tr class="hover:bg-base-200/50">
										<td class="font-mono text-xs whitespace-nowrap">
											<a class="link link-primary font-mono" href="/tickets/{t.number}">{t.number}</a>
										</td>
										<td class="max-w-md truncate">
											<a class="link link-hover" href="/tickets/{t.number}">{t.title}</a>
										</td>
										<td>
											<span class={statusBadge(t.status, t.status_category)}>
												{t.status.replaceAll('_', ' ')}
											</span>
										</td>
										<td>
											<span class={priorityBadge(t.priority)}>{t.priority}</span>
										</td>
										<td class="text-xs">{t.assignee_name ?? '—'}</td>
										{#if !data.selected}<td class="text-xs opacity-70">{t.queue_name ?? '—'}</td>{/if}
										{#if data.canAssign}
											<td class="text-right whitespace-nowrap">
												{#if data.meName && t.assignee_name === data.meName}
													<span class="text-xs opacity-50">Assigned to you</span>
												{:else}
													<form
														method="POST"
														action="?/assignMe"
														use:enhance={enhanceForm({ successMessage: `Claimed ${t.number}` })}
														class="inline"
													>
														<input type="hidden" name="ticket" value={t.number} />
														<button class="btn btn-xs btn-outline btn-primary" type="submit">
															Assign to me
														</button>
													</form>
												{/if}
											</td>
										{/if}
									</tr>
								{/each}
							</tbody>
						</table>
					</div>
				{/if}
			</div>
		</div>
	</div>
</section>

{#if data.rules.length > 0 || data.automations.length > 0 || data.writer}
	<section aria-labelledby="routing-config-heading" class="mt-8 space-y-6">
		<div class="flex items-center justify-between border-t border-base-300 pt-6">
			<div>
				<h2 id="routing-config-heading" class="text-sm font-semibold uppercase tracking-wider opacity-70">
					Routing Rules, Groups &amp; Queue Configuration
				</h2>
				<p class="text-xs opacity-60 mt-0.5">
					Configure automated intake rules, team assignment strategies, and queue ownership.
				</p>
			</div>
		</div>

		<div class="card bg-base-100 shadow-sm border border-base-200">
			<div class="card-body p-4">
				<div class="flex flex-wrap items-center justify-between gap-2">
					<h3 class="card-title text-base">Routing rules ({data.rules.length})</h3>
				</div>
				<p class="text-xs opacity-60">First match in sort order wins. A blank condition list matches every ticket.</p>

				{#if data.writer}
					<details class="border rounded-lg mt-3">
						<summary class="p-3 cursor-pointer text-sm font-semibold">New rule</summary>
						<form
							class="border-t p-3 space-y-3 text-sm"
							method="POST"
							action="?/saverule"
							use:enhance={enhanceForm({ reset: true })}
						>
							<div class="grid gap-2 sm:grid-cols-2 lg:grid-cols-4">
								<label class="form-control">
									<span class="label-text">Name *</span>
									<input class="input input-sm input-bordered" name="name" required minlength="2" />
								</label>
								<label class="form-control">
									<span class="label-text">Sort</span>
									<input class="input input-sm input-bordered" type="number" name="sort" value="100" />
								</label>
								<label class="form-control sm:col-span-2">
									<span class="label-text">Description</span>
									<input class="input input-sm input-bordered" name="description" />
								</label>
							</div>

							<div class="rounded-lg bg-base-200/50 p-3 space-y-2 border border-base-300">
								<div class="flex flex-wrap items-end gap-2">
									<span class="text-xs font-semibold uppercase opacity-70 w-full">Condition builder helper</span>
									<label class="form-control">
										<span class="label-text text-xs">Field</span>
										<select class="select select-xs select-bordered" bind:value={helperField}>
											{#each COND_FIELDS as cf (cf)}
												<option value={cf}>{cf}</option>
											{/each}
										</select>
									</label>
									<label class="form-control">
										<span class="label-text text-xs">Operator</span>
										<select class="select select-xs select-bordered" bind:value={helperOp}>
											{#each COND_OPS as op (op)}
												<option value={op}>{op}</option>
											{/each}
										</select>
									</label>
									{#if helperOp !== 'set' && helperOp !== 'empty'}
										<label class="form-control flex-1 min-w-36">
											<span class="label-text text-xs">
												Value {helperOp === 'in' || helperOp === 'not_in' ? '(comma-separated)' : ''}
											</span>
											<input
												class="input input-xs input-bordered"
												bind:value={helperVal}
												placeholder="critical"
											/>
										</label>
									{/if}
									<button
										type="button"
										class="btn btn-xs btn-secondary"
										disabled={!!newCondError}
										onclick={appendConditionToNewRule}
									>
										+ Add condition to JSON
									</button>
									<button
										type="button"
										class="btn btn-xs btn-ghost"
										onclick={() => (newRuleConditions = '[]')}
									>
										Reset []
									</button>
								</div>
							</div>

							<label class="form-control">
								<span class="label-text">Conditions (JSON array)</span>
								<textarea
									class="textarea textarea-sm textarea-bordered font-mono text-xs"
									class:textarea-error={!!newCondError}
									name="conditions"
									rows="3"
									bind:value={newRuleConditions}
									placeholder={'[{"field":"priority","op":"eq","value":"critical"}]'}
								></textarea>
								{#if newCondError}
									<span class="text-xs text-error mt-1" role="alert">{newCondError}</span>
								{:else}
									<span class="text-xs opacity-60">Ops: set, empty, eq, ne, in, not_in. in and not_in take a list of strings. [] matches every ticket.</span>
								{/if}
							</label>
							<div class="grid gap-2 sm:grid-cols-2 lg:grid-cols-3">
								<label class="form-control">
									<span class="label-text">Queue</span>
									<select class="select select-sm select-bordered" name="queue">
										<option value="">—</option>
										{#each data.queues as q (q.id)}
											<option value={q.name}>{q.name}</option>
										{/each}
									</select>
								</label>
								<label class="form-control">
									<span class="label-text">Group</span>
									<select class="select select-sm select-bordered" name="group">
										<option value="">—</option>
										{#each data.groups as g (g.id)}
											<option value={g.name}>{g.name}</option>
										{/each}
									</select>
								</label>
								<label class="form-control">
									<span class="label-text">Assign</span>
									<select class="select select-sm select-bordered" name="assign">
										<option value="">—</option>
										{#each ASSIGNS as s (s)}
											<option value={s}>{s}</option>
										{/each}
									</select>
								</label>
								<label class="form-control">
									<span class="label-text">Priority</span>
									<select class="select select-sm select-bordered" name="priority">
										<option value="">—</option>
										{#each PRIORITIES as p (p)}
											<option value={p}>{p}</option>
										{/each}
									</select>
								</label>
								<label class="form-control">
									<span class="label-text">Category</span>
									<input class="input input-sm input-bordered" name="category" />
								</label>
								<label class="flex items-center gap-3 pt-6">
									<input type="checkbox" name="is_active" class="toggle toggle-sm" checked />
									<span>active</span>
								</label>
								<label class="flex items-center gap-3 pt-6">
									<input type="checkbox" name="stop_on_match" class="toggle toggle-sm" checked />
									<span>stop on match</span>
								</label>
							</div>
							<label class="form-control">
								<span class="label-text">Fields (optional JSON object)</span>
								<textarea
									class="textarea textarea-sm textarea-bordered font-mono text-xs"
									class:textarea-error={!!newFieldsError}
									name="fields"
									rows="2"
									bind:value={newRuleFields}
									placeholder={'{"custom.site":"nyc"}'}
								></textarea>
								{#if newFieldsError}
									<span class="text-xs text-error mt-1" role="alert">{newFieldsError}</span>
								{/if}
							</label>
							<button
								class="btn btn-sm btn-primary"
								type="submit"
								disabled={!!newCondError || !!newFieldsError}
							>
								Create rule
							</button>
						</form>
					</details>
				{/if}

				<div class="mt-3 space-y-2">
					{#each data.rules as r (r.id)}
						<details class="border rounded-lg">
							<summary class="flex flex-wrap items-center gap-2 p-3 cursor-pointer text-sm">
								<span class="font-mono text-xs opacity-60">{r.sort}</span>
								<span class="font-semibold">{r.name}</span>
								{#if !r.is_active}<span class="badge badge-xs badge-ghost">inactive</span>{/if}
								{#if r.stop_on_match}<span class="badge badge-xs badge-outline">stop</span>{/if}
								<span class="opacity-60 truncate">{condSummary(r.conditions)} → {actionSummary(r.actions)}</span>
							</summary>
							<div class="border-t p-3 text-sm space-y-3">
								{#if r.description}<p class="opacity-70">{r.description}</p>{/if}
								{#if data.writer}
									<form
										class="space-y-3"
										method="POST"
										action="?/saverule"
										use:enhance={enhanceForm({ reset: false })}
									>
										<input type="hidden" name="name" value={r.name} />
										<div class="grid gap-2 sm:grid-cols-2 lg:grid-cols-4">
											<label class="form-control sm:col-span-2">
												<span class="label-text">Description</span>
												<input class="input input-sm input-bordered" name="description" value={r.description} />
											</label>
											<label class="form-control">
												<span class="label-text">Sort</span>
												<input class="input input-sm input-bordered" type="number" name="sort" value={r.sort} />
											</label>
											<div class="flex items-center gap-4 pt-6">
												<label class="flex items-center gap-2">
													<input type="checkbox" name="is_active" class="toggle toggle-sm" checked={r.is_active} />
													<span>active</span>
												</label>
												<label class="flex items-center gap-2">
													<input type="checkbox" name="stop_on_match" class="toggle toggle-sm" checked={r.stop_on_match} />
													<span>stop</span>
												</label>
											</div>
										</div>
										<ConditionBuilder name="conditions" initial={r.conditions ?? []} />
										<div class="grid gap-2 sm:grid-cols-2 lg:grid-cols-3">
											<label class="form-control">
												<span class="label-text">Queue</span>
												<select class="select select-sm select-bordered" name="queue">
													<option value="" selected={!r.actions.queue}>—</option>
													{#each data.queues as q (q.id)}
														<option value={q.name} selected={r.actions.queue === q.name}>{q.name}</option>
													{/each}
													{#if r.actions.queue && !data.queues.some((q) => q.name === r.actions.queue)}
														<option value={r.actions.queue} selected>{r.actions.queue}</option>
													{/if}
												</select>
											</label>
											<label class="form-control">
												<span class="label-text">Group</span>
												<select class="select select-sm select-bordered" name="group">
													<option value="" selected={!r.actions.group}>—</option>
													{#each data.groups as g (g.id)}
														<option value={g.name} selected={r.actions.group === g.name}>{g.name}</option>
													{/each}
													{#if r.actions.group && !data.groups.some((g) => g.name === r.actions.group)}
														<option value={r.actions.group} selected>{r.actions.group}</option>
													{/if}
												</select>
											</label>
											<label class="form-control">
												<span class="label-text">Assign</span>
												<select class="select select-sm select-bordered" name="assign">
													<option value="" selected={!r.actions.assign}>—</option>
													{#each ASSIGNS as s (s)}
														<option value={s} selected={r.actions.assign === s}>{s}</option>
													{/each}
												</select>
											</label>
											<label class="form-control">
												<span class="label-text">Priority</span>
												<select class="select select-sm select-bordered" name="priority">
													<option value="" selected={!r.actions.priority}>—</option>
													{#each PRIORITIES as p (p)}
														<option value={p} selected={r.actions.priority === p}>{p}</option>
													{/each}
												</select>
											</label>
											<label class="form-control">
												<span class="label-text">Category</span>
												<input class="input input-sm input-bordered" name="category" value={r.actions.category ?? ''} />
											</label>
										</div>
										<label class="form-control">
											<span class="label-text">Fields</span>
											<textarea
												class="textarea textarea-sm textarea-bordered font-mono text-xs"
												class:textarea-error={!!editFieldsErrors[r.id]}
												name="fields"
												rows="2"
												value={r.actions.fields ? pretty(r.actions.fields) : ''}
												placeholder={'{"custom.site":"nyc"}'}
												oninput={(e) => (editFieldsErrors[r.id] = validateJsonObject(e.currentTarget.value))}
											></textarea>
											{#if editFieldsErrors[r.id]}
												<span class="text-xs text-error mt-1" role="alert">{editFieldsErrors[r.id]}</span>
											{/if}
										</label>
										<button class="btn btn-sm btn-primary" type="submit" disabled={!!editFieldsErrors[r.id]}>Save rule</button>
									</form>
									<form
										method="POST"
										action="?/delrule"
										use:enhance={confirmDelete(`Delete routing rule “${r.name}”?`, 'Tickets already routed stay where they are; new tickets stop matching this rule.')}
									>
										<input type="hidden" name="rule_id" value={r.id} />
										<button class="btn btn-sm btn-error btn-outline" type="submit">Delete {r.name}</button>
									</form>
								{:else}
									<p class="font-mono text-xs">{pretty(r.conditions, '[]')}</p>
									<p class="text-xs opacity-60">{actionSummary(r.actions)}</p>
								{/if}
							</div>
						</details>
					{:else}
						<p class="text-sm opacity-60">No routing rules yet.</p>
					{/each}
				</div>
			</div>
		</div>

		<div class="card bg-base-100 shadow-sm border border-base-200" data-testid="routing-simulator">
			<div class="card-body p-4">
				<h3 class="card-title text-base">Dry-run routing simulator</h3>
				<p class="text-xs opacity-60">
					Test a sample ticket against the live rules. Nothing is written and round-robin counters do not move.
				</p>
				<form
					class="grid gap-2 sm:grid-cols-2 lg:grid-cols-6 items-end text-sm"
					method="POST"
					action="?/simulateRouting"
					use:enhance={enhanceForm({ reset: false, invalidate: false })}
				>
					<label class="form-control lg:col-span-2">
						<span class="label-text">Title *</span>
						<input class="input input-sm input-bordered" name="title" required value={simForm?.sim_title ?? ''}
							placeholder="VPN drops every hour" />
					</label>
					<label class="form-control">
						<span class="label-text">Type</span>
						<select class="select select-sm select-bordered" name="type" value={simForm?.sim_type ?? 'incident'}>
							<option value="incident">incident</option>
							<option value="service_request">service request</option>
							<option value="problem">problem</option>
							<option value="change_request">change request</option>
						</select>
					</label>
					<label class="form-control">
						<span class="label-text">Priority</span>
						<select class="select select-sm select-bordered" name="priority" value={simForm?.sim_priority ?? ''}>
							<option value="">auto (matrix)</option>
							{#each PRIORITIES as p (p)}<option value={p}>{p}</option>{/each}
						</select>
					</label>
					<label class="form-control">
						<span class="label-text">Category</span>
						<input class="input input-sm input-bordered" name="category" value={simForm?.sim_category ?? ''} placeholder="network" />
					</label>
					<label class="form-control">
						<span class="label-text">Tags (comma-separated)</span>
						<input class="input input-sm input-bordered" name="tags" value={simForm?.sim_tags ?? ''} placeholder="vpn, remote" />
					</label>
					<button class="btn btn-sm btn-secondary lg:col-start-6" type="submit">Simulate</button>
				</form>

				{#if simulation}
					<div class="mt-3 rounded-lg border border-base-300 p-3 text-sm space-y-3" aria-live="polite">
						<div class="flex flex-wrap gap-2">
							<span class="badge badge-outline">queue: {simulation.queue || '—'}</span>
							<span class="badge badge-outline">group: {simulation.group || '—'}</span>
							<span class="badge badge-outline">assignee: {personName(simulation.assignee_id) || '—'}</span>
							<span class={priorityBadge(simulation.priority)}>{simulation.priority}</span>
							{#if simulation.category}<span class="badge badge-ghost">category: {simulation.category}</span>{/if}
						</div>
						<ol class="space-y-1.5">
							{#each simulation.steps ?? [] as step, i (`${step.rule_id ?? step.rule_name}-${i}`)}
								<li class="flex flex-wrap items-baseline gap-2 text-xs">
									<span class="badge badge-xs {step.matched ? 'badge-success' : 'badge-ghost'}">{step.matched ? 'match' : 'skip'}</span>
									<span class="font-medium">{step.rule_name}</span>
									<span class="opacity-60">{step.reason}</span>
									{#if step.applied && Object.keys(step.applied).length}
										<span class="opacity-80">→ {Object.entries(step.applied).map(([k, v]) => `${k} ${personName(String(v)) || v}`).join(' · ')}</span>
									{/if}
									{#if step.matched && step.stop_on_match}<span class="badge badge-xs badge-outline">stopped here</span>{/if}
								</li>
							{:else}
								<li class="text-xs opacity-60">No routing rules to evaluate.</li>
							{/each}
						</ol>
					</div>
				{/if}
			</div>
		</div>

		<div class="card bg-base-100 shadow-sm border border-base-200" data-testid="automations">
			<div class="card-body p-4">
				<div class="flex flex-wrap items-center justify-between gap-2">
					<h3 class="card-title text-base">Automations ({data.automations.length})</h3>
					<span class="text-xs opacity-60">{eventAutomations} event-driven · {hourlyAutomations} hourly</span>
				</div>
				<p class="text-xs opacity-60">
					Run after a ticket exists: on updates, comments, status changes, or an hourly sweep of open tickets. Each rule fires at
					most once per ticket version. The per-ticket trace on each ticket shows what ran.
				</p>

				{#if data.writer}
					<details class="border rounded-lg mt-3">
						<summary class="p-3 cursor-pointer text-sm font-semibold">New automation</summary>
						<form
							class="border-t p-3 space-y-3 text-sm"
							method="POST"
							action="?/saveAutomation"
							use:enhance={enhanceForm({ reset: true })}
						>
							<div class="grid gap-2 sm:grid-cols-2 lg:grid-cols-4">
								<label class="form-control">
									<span class="label-text">Name *</span>
									<input class="input input-sm input-bordered" name="name" required minlength="2" />
								</label>
								<label class="form-control">
									<span class="label-text">Trigger</span>
									<select class="select select-sm select-bordered" name="trigger">
										{#each TRIGGERS as tr (tr)}<option value={tr}>{triggerLabel(tr)}</option>{/each}
									</select>
								</label>
								<label class="form-control">
									<span class="label-text">Sort</span>
									<input class="input input-sm input-bordered" type="number" name="sort" value="100" />
								</label>
								<label class="form-control">
									<span class="label-text">Description</span>
									<input class="input input-sm input-bordered" name="description" />
								</label>
							</div>
							<ConditionBuilder name="conditions" initial={[]} />
							<div class="grid gap-2 sm:grid-cols-2 lg:grid-cols-4">
								<label class="form-control">
									<span class="label-text">Move to queue</span>
									<select class="select select-sm select-bordered" name="queue">
										<option value="">—</option>
										{#each data.queues as q (q.id)}<option value={q.name}>{q.name}</option>{/each}
									</select>
								</label>
								<label class="form-control">
									<span class="label-text">Group</span>
									<select class="select select-sm select-bordered" name="group">
										<option value="">—</option>
										{#each data.groups as g (g.id)}<option value={g.name}>{g.name}</option>{/each}
									</select>
								</label>
								<label class="form-control">
									<span class="label-text">Assign</span>
									<select class="select select-sm select-bordered" name="assign">
										<option value="">—</option>
										{#each ASSIGNS as s (s)}<option value={s}>{s}</option>{/each}
									</select>
								</label>
								<label class="form-control">
									<span class="label-text">Set priority</span>
									<select class="select select-sm select-bordered" name="priority">
										<option value="">—</option>
										{#each PRIORITIES as p (p)}<option value={p}>{p}</option>{/each}
									</select>
								</label>
								<label class="form-control">
									<span class="label-text">Set category</span>
									<input class="input input-sm input-bordered" name="category" />
								</label>
								<label class="form-control">
									<span class="label-text">Set status</span>
									<input class="input input-sm input-bordered" name="status" placeholder="in_progress" />
								</label>
								<label class="form-control">
									<span class="label-text">Add tags (comma-separated)</span>
									<input class="input input-sm input-bordered" name="add_tags" placeholder="vip, follow-up" />
								</label>
								<label class="form-control">
									<span class="label-text">Public comment</span>
									<input class="input input-sm input-bordered" name="comment" placeholder="We're on it." />
								</label>
								<label class="flex items-center gap-3">
									<input type="checkbox" name="is_active" class="toggle toggle-sm" checked />
									<span>active</span>
								</label>
								<label class="flex items-center gap-3">
									<input type="checkbox" name="stop_on_match" class="toggle toggle-sm" />
									<span>stop on match</span>
								</label>
							</div>
							<p class="text-xs opacity-60">Saving an existing name replaces that automation.</p>
							<button class="btn btn-sm btn-primary" type="submit">Create automation</button>
						</form>
					</details>
				{/if}

				<ul class="mt-3 space-y-2">
					{#each data.automations as a (a.id)}
						<li class="border rounded-lg p-3 text-sm flex flex-wrap items-center gap-2">
							<span class="font-mono text-xs opacity-60">{a.sort}</span>
							<span class="font-semibold">{a.name}</span>
							<span class="badge badge-xs {a.trigger === 'schedule_hourly' ? 'badge-info' : 'badge-outline'}">{triggerLabel(a.trigger)}</span>
							{#if !a.is_active}<span class="badge badge-xs badge-ghost">paused</span>{/if}
							{#if a.stop_on_match}<span class="badge badge-xs badge-outline">stop</span>{/if}
							<span class="opacity-60 truncate min-w-0 flex-1">
								{condSummary(a.conditions)} → {automationSummary(a.actions)}
							</span>
							{#if a.updated_at}<span class="text-xs opacity-50" title={a.updated_at}>edited {ago(a.updated_at)}</span>{/if}
							{#if data.writer}
								<form method="POST" action="?/toggleAutomation" use:enhance={enhanceForm()}>
									<input type="hidden" name="automation_id" value={a.id} />
									<button class="btn btn-xs btn-ghost" type="submit">{a.is_active ? 'Pause' : 'Enable'}</button>
								</form>
								<form
									method="POST"
									action="?/deleteAutomation"
									use:enhance={confirmDelete(`Delete automation “${a.name}”?`, 'It stops running immediately. Changes it already made to tickets stay.')}
								>
									<input type="hidden" name="automation_id" value={a.id} />
									<button class="btn btn-xs btn-error btn-outline" type="submit" aria-label="Delete automation {a.name}">Delete</button>
								</form>
							{/if}
						</li>
					{:else}
						<li class="text-sm opacity-60">No automations yet.</li>
					{/each}
				</ul>
			</div>
		</div>

		{#if data.writer}
			<datalist id="routing-people">
				{#each data.people as p (p.user_id)}
					<option value={p.user_id} label={p.email ? `${p.name} · ${p.email}` : p.name || p.user_id}></option>
				{/each}
			</datalist>

			<div class="grid gap-6 xl:grid-cols-2">
				<div class="card bg-base-100 shadow-sm border border-base-200">
					<div class="card-body p-4">
						<h3 class="card-title text-base">Groups</h3>
						<details class="border rounded-lg">
							<summary class="p-3 cursor-pointer text-sm font-semibold">New group</summary>
							<form
								class="border-t p-3 space-y-2 text-sm"
								method="POST"
								action="?/savegroup"
								use:enhance={enhanceForm({ reset: true })}
							>
								<label class="form-control">
									<span class="label-text">Name *</span>
									<input class="input input-sm input-bordered" name="name" required minlength="2" />
								</label>
								<label class="form-control">
									<span class="label-text">Description</span>
									<input class="input input-sm input-bordered" name="description" />
								</label>
								<label class="form-control">
									<span class="label-text">Strategy</span>
									<select class="select select-sm select-bordered" name="strategy">
										{#each STRATEGIES as s (s)}
											<option value={s} selected={s === 'round_robin'}>{s}</option>
										{/each}
									</select>
								</label>
								<label class="flex items-center gap-2">
									<input type="checkbox" name="is_active" class="toggle toggle-sm" checked />
									<span>active</span>
								</label>
								<div class="grid gap-2 sm:grid-cols-2">
									<label class="form-control">
										<span class="label-text">First member (user id)</span>
										<input class="input input-sm input-bordered font-mono" name="add_user_id" list="routing-people" placeholder="user id" />
									</label>
									<label class="form-control">
										<span class="label-text">Role</span>
										<select class="select select-sm select-bordered" name="add_role">
											<option value="member">member</option>
											<option value="lead" selected>lead</option>
										</select>
									</label>
								</div>
								<p class="text-xs opacity-60">Leave the member blank to create the group with its current roster unchanged. Saving an existing name updates that group.</p>
								<button class="btn btn-sm btn-primary" type="submit">Create group</button>
							</form>
						</details>

						<div class="mt-3 space-y-2">
							{#each data.groups as g (g.id)}
								<details class="border rounded-lg">
									<summary class="flex flex-wrap items-center gap-2 p-3 cursor-pointer text-sm">
										<span class="font-semibold">{g.name}</span>
										<span class="badge badge-outline badge-sm">{g.strategy}</span>
										{#if !g.is_active}<span class="badge badge-ghost badge-sm">inactive</span>{/if}
										<span class="opacity-60">{g.members?.length ?? 0} members</span>
									</summary>
									<div class="border-t p-3 space-y-4 text-sm">
										<form
											class="space-y-2"
											method="POST"
											action="?/savegroup"
											use:enhance={enhanceForm({ reset: false })}
										>
											<input type="hidden" name="name" value={g.name} />
											<input type="hidden" name="on_call" value={onCallValue(g)} />
											<label class="form-control">
												<span class="label-text">Description</span>
												<input class="input input-sm input-bordered" name="description" value={g.description ?? ''} />
											</label>
											<div class="flex flex-wrap items-end gap-3">
												<label class="form-control w-48">
													<span class="label-text">Strategy</span>
													<select class="select select-sm select-bordered" name="strategy">
														{#each STRATEGIES as s (s)}
															<option value={s} selected={g.strategy === s}>{s}</option>
														{/each}
														{#if g.strategy && !STRATEGIES.includes(g.strategy)}
															<option value={g.strategy} selected>{g.strategy}</option>
														{/if}
													</select>
												</label>
												<label class="flex items-center gap-2 pb-1">
													<input type="checkbox" name="is_active" class="toggle toggle-sm" checked={g.is_active} />
													<span>active</span>
												</label>
											</div>
											<button class="btn btn-sm btn-primary" type="submit">Save group</button>
										</form>

										<form
											class="border-t pt-3 space-y-2"
											method="POST"
											action="?/savemembers"
											use:enhance={enhanceForm({ reset: false })}
										>
											<input type="hidden" name="name" value={g.name} />
											<input type="hidden" name="description" value={g.description ?? ''} />
											<input type="hidden" name="strategy" value={g.strategy} />
											<input type="hidden" name="on_call" value={onCallValue(g)} />
											<input type="hidden" name="is_active" value={g.is_active ? 'on' : ''} />
											<h4 class="font-semibold">Members</h4>
											<ul class="space-y-1">
												{#each g.members ?? [] as m (m.user_id)}
													<li class="flex flex-wrap items-center gap-2">
														<input type="hidden" name="member_id" value={m.user_id} />
														<span class="truncate text-xs w-40" title={m.email}>{m.name}</span>
														<select class="select select-xs select-bordered" name="member_role">
															<option value="member" selected={m.member_role !== 'lead'}>member</option>
															<option value="lead" selected={m.member_role === 'lead'}>lead</option>
														</select>
														<label class="flex items-center gap-1 text-xs">
															<input type="checkbox" name="member_remove" value={m.user_id} class="checkbox checkbox-xs" />
															remove
														</label>
													</li>
												{:else}
													<li class="text-xs opacity-60">No members yet.</li>
												{/each}
											</ul>
											<div class="grid gap-2 sm:grid-cols-2">
												<label class="form-control">
													<span class="label-text">Add user id</span>
													<input class="input input-sm input-bordered font-mono" name="add_user_id" list="routing-people" placeholder="user id" />
												</label>
												<label class="form-control">
													<span class="label-text">Role</span>
													<select class="select select-sm select-bordered" name="add_role">
														<option value="member">member</option>
														<option value="lead">lead</option>
													</select>
												</label>
											</div>
											<p class="text-xs opacity-60">Saving replaces the roster. Pick someone already on a team, or paste a user id.</p>
											<button class="btn btn-sm btn-primary" type="submit">Save members</button>
										</form>
									</div>
								</details>
							{/each}
						</div>
					</div>
				</div>

				<div class="card bg-base-100 shadow-sm border border-base-200">
					<div class="card-body p-4">
						<h3 class="card-title text-base">Queues</h3>
						<details class="border rounded-lg">
							<summary class="p-3 cursor-pointer text-sm font-semibold">New queue</summary>
							<form
								class="border-t p-3 space-y-2 text-sm"
								method="POST"
								action="?/savequeue"
								use:enhance={enhanceForm({ reset: true })}
							>
								<label class="form-control">
									<span class="label-text">Name *</span>
									<input class="input input-sm input-bordered" name="name" required minlength="2" />
								</label>
								<label class="form-control">
									<span class="label-text">Description</span>
									<input class="input input-sm input-bordered" name="description" />
								</label>
								<div class="grid gap-2 sm:grid-cols-2">
									<label class="form-control">
										<span class="label-text">Owning group</span>
										<select class="select select-sm select-bordered" name="group">
											<option value="">— none —</option>
											{#each data.groups as g (g.id)}
												<option value={g.name}>{g.name}</option>
											{/each}
										</select>
									</label>
									<label class="form-control">
										<span class="label-text">Sort</span>
										<input class="input input-sm input-bordered" type="number" name="sort" value="100" />
									</label>
								</div>
								<div class="flex flex-wrap items-center gap-4">
									<label class="flex items-center gap-2">
										<input type="checkbox" name="is_active" class="toggle toggle-sm" checked />
										<span>active</span>
									</label>
									<label class="flex items-center gap-2">
										<input type="checkbox" name="restricted" class="toggle toggle-sm" />
										<span>restricted to group members</span>
									</label>
								</div>
								<p class="text-xs opacity-60">Saving an existing name updates that queue.</p>
								<button class="btn btn-sm btn-primary" type="submit">Create queue</button>
							</form>
						</details>

						<div class="mt-3 space-y-2">
							{#each data.queues as q (q.id)}
								<details class="border rounded-lg">
									<summary class="flex flex-wrap items-center gap-2 p-3 cursor-pointer text-sm">
										<span class="font-semibold">{q.name}</span>
										{#if q.group_name}<span class="badge badge-outline badge-sm">{q.group_name}</span>{/if}
										{#if !q.is_active}<span class="badge badge-ghost badge-sm">inactive</span>{/if}
										<span class="badge badge-ghost badge-sm">{q.open_count} open</span>
									</summary>
									<div class="border-t p-3 space-y-3 text-sm">
										<form
											class="space-y-2"
											method="POST"
											action="?/savequeue"
											use:enhance={enhanceForm({ reset: false })}
										>
											<input type="hidden" name="name" value={q.name} />
											<label class="form-control">
												<span class="label-text">Description</span>
												<input class="input input-sm input-bordered" name="description" value={q.description ?? ''} />
											</label>
											<div class="grid gap-2 sm:grid-cols-2">
												<label class="form-control">
													<span class="label-text">Owning group</span>
													<select class="select select-sm select-bordered" name="group">
														<option value="" selected={!q.group_name}>— none —</option>
														{#each data.groups as g (g.id)}
															<option value={g.name} selected={q.group_name === g.name}>{g.name}</option>
														{/each}
														{#if q.group_name && !data.groups.some((g) => g.name === q.group_name)}
															<option value={q.group_name} selected>{q.group_name}</option>
														{/if}
													</select>
												</label>
												<label class="form-control">
													<span class="label-text">Sort</span>
													<input class="input input-sm input-bordered" type="number" name="sort" value={q.sort} />
												</label>
											</div>
											<div class="flex flex-wrap items-center gap-4">
												<label class="flex items-center gap-2">
													<input type="checkbox" name="is_active" class="toggle toggle-sm" checked={q.is_active} />
													<span>active</span>
												</label>
												<label class="flex items-center gap-2">
													<input type="checkbox" name="restricted" class="toggle toggle-sm" checked={q.restricted ?? false} />
													<span>restricted to group members</span>
												</label>
											</div>
											<button class="btn btn-sm btn-primary" type="submit">Save queue</button>
										</form>
										<form
											method="POST"
											action="?/delqueue"
											use:enhance={confirmDelete(`Delete queue “${q.name}”?`, `Its ${q.open_count} open ticket(s) stay open but leave the queue.`)}
										>
											<input type="hidden" name="queue_id" value={q.id} />
											<button class="btn btn-sm btn-error btn-outline" type="submit">Delete {q.name}</button>
											<span class="text-xs opacity-60 ml-2">Open tickets stay; they just leave this queue.</span>
										</form>
									</div>
								</details>
							{/each}
						</div>
					</div>
				</div>
			</div>
		{/if}
	</section>
{/if}
