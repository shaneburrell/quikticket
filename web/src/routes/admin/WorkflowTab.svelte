<script lang="ts">
	import { enhance, type SubmitFunction } from '$app/forms';
	import { enhanceForm } from '#lib/enhance';
	import { confirmAction } from '#lib/confirm.svelte';
	import type { PageData } from './$types';

	interface Props {
		types: PageData['types'];
		/** Every concrete permission any role holds, sorted. */
		perms: string[];
		note?: string;
		error?: string;
		/** Selected ticket type; owned by the page so it survives tab switches. */
		typeIdx: number;
	}
	let { types, perms, note, error, typeIdx = $bindable() }: Props = $props();

	const transitionPermissions = $derived.by(() => {
		const defaults = ['tickets:transition', 'tickets:update', 'tickets:assign', 'change:approve', 'admin:*'];
		const set = new Set<string>(defaults);
		for (const p of perms) {
			if (p.startsWith('tickets:') || p.startsWith('change:') || p.startsWith('admin:')) {
				set.add(p);
			}
		}
		return [...set];
	});

	const t = $derived(types[Math.min(typeIdx, Math.max(0, types.length - 1))]);
	const catTone: Record<string, string> = {
		open: 'badge-info',
		in_progress: 'badge-info',
		pending: 'badge-warning',
		resolved: 'badge-success',
		closed: 'badge-neutral',
		canceled: 'badge-error'
	};

	let newFieldKind = $state('text');
	let newStatusKey = $state('');
	let newStatusLabel = $state('');

	function syncStatusKeyFromLabel(label: string) {
		if (!newStatusKey) {
			newStatusKey = label
				.toLowerCase()
				.trim()
				.replace(/[^a-z0-9_-]+/g, '_')
				.replace(/^_+|_+$/g, '');
		}
	}

	function confirmDelete(title: string, description: string): SubmitFunction {
		const submit = enhanceForm();
		return async (input) => {
			const res = await confirmAction({
				title,
				description,
				confirmLabel: 'Delete',
				tone: 'danger'
			});
			if (!res.confirmed) {
				input.cancel();
				return;
			}
			return submit(input);
		};
	}
</script>

{#if error}
	<div class="alert alert-error alert-soft text-sm mb-3"><span>{error}</span></div>
{:else if note}
	<div class="alert alert-success alert-soft text-sm mb-3"><span>{note}</span></div>
{/if}
{#if t}
	<div class="mb-4 flex flex-wrap items-center justify-between gap-2">
		<div class="flex items-center gap-2">
			<span class="text-sm opacity-70">Ticket type</span>
			<select class="select select-sm select-bordered" bind:value={typeIdx}>
				{#each types as ty, i (ty.name)}
					<option value={i}>{ty.label} ({ty.prefix})</option>
				{/each}
			</select>
			<span class="badge badge-ghost badge-sm">{t.description}</span>
		</div>
		<span class="text-xs opacity-60 font-mono">
			{t.statuses.length} statuses · {t.transitions.length} transitions · {t.fields.length} custom fields
		</span>
	</div>

	<!-- Interactive visual workflow state flow diagram -->
	<div class="card bg-base-100 shadow-sm p-4 mb-4 border border-base-200">
		<div class="flex items-center justify-between mb-3">
			<div>
				<h3 class="font-semibold text-sm">Visual workflow state diagram — {t.label}</h3>
				<p class="text-xs opacity-60">
					State flow showing outgoing transitions (`from → to`), required permissions, and field guards.
				</p>
			</div>
		</div>
		<div class="grid gap-3 sm:grid-cols-2 lg:grid-cols-3 xl:grid-cols-4">
			{#each t.statuses as s (s.name)}
				{@const outgoing = t.transitions.filter((tr) => tr.from_status === s.name)}
				{@const incoming = t.transitions.filter((tr) => tr.to_status === s.name)}
				<div class="rounded-box border border-base-300 bg-base-200/40 p-3 flex flex-col justify-between gap-2">
					<div>
						<div class="flex items-center justify-between gap-1">
							<span class="badge badge-sm {catTone[s.category] ?? 'badge-neutral'}">{s.label}</span>
							<div class="flex items-center gap-1">
								{#if s.is_default}
									<span class="badge badge-xs badge-primary">default</span>
								{/if}
								{#if s.is_final}
									<span class="badge badge-xs badge-outline">final</span>
								{/if}
							</div>
						</div>
						<div class="mt-1 flex items-center justify-between text-[11px] opacity-60 font-mono">
							<span>{s.name}</span>
							<span>{s.category}</span>
						</div>
					</div>

					<div class="border-t border-base-300 pt-2 space-y-1">
						{#if outgoing.length > 0}
							<div class="text-[11px] font-medium opacity-70">Transitions out ({outgoing.length}):</div>
							{#each outgoing as edge (`${edge.from_status}->${edge.to_status}`)}
								<div class="flex flex-wrap items-center gap-1 text-xs bg-base-100 rounded px-2 py-1 border border-base-300">
									<span class="opacity-60">→</span>
									<span class="font-mono font-medium">{edge.to_status}</span>
									{#if edge.comment_required}
										<span class="badge badge-warning badge-xs">comment</span>
									{/if}
									{#if edge.required_fields?.length}
										<span class="badge badge-info badge-xs" title="Required fields">
											+{edge.required_fields.length} field{edge.required_fields.length === 1 ? '' : 's'}
										</span>
									{/if}
								</div>
							{/each}
						{:else}
							<div class="text-[11px] opacity-50 italic">Terminal / no outgoing edges</div>
						{/if}
						{#if incoming.length === 0 && !s.is_default}
							<div class="text-[11px] text-warning">Unreachable (no incoming edges)</div>
						{/if}
					</div>
				</div>
			{/each}
		</div>
	</div>

	<div class="grid gap-4 lg:grid-cols-2 items-start">
		<div class="space-y-4">
			<!-- Statuses Card -->
			<div class="card bg-base-100 shadow-sm p-4">
				<h3 class="font-semibold mb-2 text-sm">Statuses</h3>
				<div class="overflow-x-auto">
					<table class="table table-xs">
						<thead>
							<tr>
								<th>Key</th>
								<th>Label</th>
								<th>Category</th>
								<th>Flags</th>
								<th class="text-right">Action</th>
							</tr>
						</thead>
						<tbody>
							{#each t.statuses as s (s.name)}
								<tr>
									<td class="font-mono">{s.name}</td>
									<td>{s.label}</td>
									<td>
										<span class="badge badge-outline badge-xs {catTone[s.category] ?? 'badge-neutral'}">
											{s.category}
										</span>
									</td>
									<td class="space-x-1">
										{#if s.is_default}<span class="badge badge-primary badge-xs">default</span>{/if}
										{#if s.is_final}<span class="badge badge-ghost badge-xs">final</span>{/if}
									</td>
									<td class="text-right">
										{#if !s.is_default}
											<form
												method="POST"
												action="?tab=workflow&/deleteStatus"
												use:enhance={confirmDelete(
													`Delete status “${s.label}”?`,
													`This removes status "${s.name}" and any transitions connected to it on ${t.label}.`
												)}
												class="inline"
											>
												<input type="hidden" name="key" value={s.id || s.name} />
												<input type="hidden" name="label" value={s.label} />
												<button class="btn btn-ghost btn-xs text-error" type="submit">Delete</button>
											</form>
										{:else}
											<span class="text-xs opacity-40">default</span>
										{/if}
									</td>
								</tr>
							{/each}
						</tbody>
					</table>
				</div>

				<form
					method="POST"
					action="?tab=workflow&/addStatus"
					use:enhance={enhanceForm({
						onSuccess: () => {
							newStatusKey = '';
							newStatusLabel = '';
						}
					})}
					class="mt-4 border-t border-base-200 pt-3 space-y-2"
				>
					<div class="text-xs font-semibold opacity-75">Add status</div>
					<input type="hidden" name="type" value={t.name} />
					<div class="flex flex-wrap items-end gap-2">
						<label class="text-xs flex flex-col gap-1">
							key / name
							<input
								name="name"
								required
								maxlength="40"
								aria-label="status name"
								placeholder="on_hold"
								bind:value={newStatusKey}
								class="input input-sm input-bordered w-32 font-mono"
							/>
						</label>
						<label class="text-xs flex flex-col gap-1">
							label
							<input
								name="label"
								maxlength="60"
								aria-label="status label"
								placeholder="On Hold"
								bind:value={newStatusLabel}
								oninput={() => syncStatusKeyFromLabel(newStatusLabel)}
								class="input input-sm input-bordered w-36"
							/>
						</label>
						<label class="text-xs flex flex-col gap-1">
							category
							<select name="category" aria-label="status category" class="select select-sm select-bordered">
								<option value="open">open</option>
								<option value="in_progress">in_progress</option>
								<option value="pending">pending</option>
								<option value="resolved">resolved</option>
								<option value="closed">closed</option>
								<option value="canceled">canceled</option>
							</select>
						</label>
					</div>
					<div class="flex flex-wrap items-center justify-between gap-3 pt-1">
						<div class="flex flex-wrap items-center gap-4">
							<label class="flex items-center gap-1.5 text-xs cursor-pointer">
								<input type="checkbox" name="is_default" class="checkbox checkbox-xs" />
								<span>Default status</span>
							</label>
							<label class="flex items-center gap-1.5 text-xs cursor-pointer">
								<input type="checkbox" name="is_final" class="checkbox checkbox-xs" />
								<span>Final status</span>
							</label>
						</div>
						<button class="btn btn-sm btn-primary" type="submit">Add status</button>
					</div>
				</form>
			</div>

			<!-- Custom Fields Card -->
			<div class="card bg-base-100 shadow-sm p-4">
				<h3 class="font-semibold mb-2 text-sm">Custom fields</h3>
				{#if t.fields.length > 0}
					<div class="overflow-x-auto">
						<table class="table table-xs">
							<thead>
								<tr>
									<th>Key / Label</th>
									<th>Kind</th>
									<th>On create</th>
									<th>In list</th>
									<th class="text-right">Action</th>
								</tr>
							</thead>
							<tbody>
								{#each t.fields as f (f.key)}
									<tr>
										<td>
											<span title={f.help_text} class="font-medium">{f.label}</span>
											<span class="opacity-50 font-mono ml-1">{f.key}</span>
										</td>
										<td>
											<span class="badge badge-ghost badge-xs">{f.kind}</span>
											{#if f.options?.length}
												<span class="text-xs opacity-70 ml-1">({f.options.join(', ')})</span>
											{/if}
										</td>
										<td>{f.required_on_create ? 'required' : '—'}</td>
										<td>{f.show_in_list ? 'yes' : '—'}</td>
										<td class="text-right">
											<form
												method="POST"
												action="?tab=workflow&/deleteField"
												use:enhance={confirmDelete(
													`Delete custom field “${f.label}”?`,
													`Removes field "${f.key}" from ${t.label}.`
												)}
												class="inline"
											>
												<input type="hidden" name="type" value={t.name} />
												<input type="hidden" name="key" value={f.key} />
												<button class="btn btn-ghost btn-xs text-error" type="submit">Delete</button>
											</form>
										</td>
									</tr>
								{/each}
							</tbody>
						</table>
					</div>
				{:else}
					<p class="text-xs opacity-60">No custom fields defined on {t.label} yet.</p>
				{/if}

				<form method="POST" action="?tab=workflow&/addField" use:enhance={enhanceForm()} class="mt-4 border-t border-base-200 pt-3 space-y-2">
					<div class="text-xs font-semibold opacity-75">Add custom field</div>
					<input type="hidden" name="type" value={t.name} />
					<div class="flex flex-wrap items-end gap-2">
						<label class="text-xs flex flex-col gap-1">
							key
							<input
								name="key"
								required
								maxlength="40"
								aria-label="field key"
								placeholder="vendor_ref"
								class="input input-sm input-bordered w-32 font-mono"
							/>
						</label>
						<label class="text-xs flex flex-col gap-1">
							label
							<input
								name="label"
								required
								maxlength="200"
								aria-label="field label"
								placeholder="Vendor reference"
								class="input input-sm input-bordered w-40"
							/>
						</label>
						<label class="text-xs flex flex-col gap-1">
							kind
							<select
								name="kind"
								aria-label="field kind"
								bind:value={newFieldKind}
								class="select select-sm select-bordered"
							>
								<option value="text">text</option>
								<option value="textarea">textarea</option>
								<option value="number">number</option>
								<option value="boolean">boolean</option>
								<option value="select">select</option>
								<option value="date">date</option>
							</select>
						</label>
					</div>
					{#if newFieldKind === 'select'}
						<label class="text-xs flex flex-col gap-1">
							options (comma-separated)
							<input
								name="options"
								required
								placeholder=" Sev-1, Sev-2, Sev-3 "
								class="input input-sm input-bordered w-full"
							/>
						</label>
					{/if}
					<div class="flex flex-wrap items-center justify-between gap-3 pt-1">
						<div class="flex flex-wrap items-center gap-4">
							<label class="flex items-center gap-1.5 text-xs cursor-pointer">
								<input type="checkbox" name="required_on_create" class="checkbox checkbox-xs" />
								<span>Required on create</span>
							</label>
							<label class="flex items-center gap-1.5 text-xs cursor-pointer">
								<input type="checkbox" name="show_in_list" class="checkbox checkbox-xs" />
								<span>Show in list</span>
							</label>
						</div>
						<button class="btn btn-sm btn-outline" type="submit">Add field</button>
					</div>
				</form>
			</div>
		</div>

		<!-- Transitions Card -->
		<div class="card bg-base-100 shadow-sm p-4 overflow-x-auto">
			<h3 class="font-semibold mb-2 text-sm">Workflow transitions</h3>
			<table class="table table-xs">
				<thead>
					<tr>
						<th>From</th>
						<th></th>
						<th>To</th>
						<th>Guards &amp; Permission</th>
						<th class="text-right">Action</th>
					</tr>
				</thead>
				<tbody>
					{#each t.transitions as tr (`${tr.from_status}>${tr.to_status}`)}
						<tr>
							<td class="font-mono">{tr.from_status}</td>
							<td class="opacity-50">→</td>
							<td class="font-mono">{tr.to_status}</td>
							<td class="text-xs space-x-1">
								<span>{tr.label}</span>
								{#if tr.permission}
									<span class="badge badge-ghost badge-xs font-mono">{tr.permission}</span>
								{/if}
								{#if tr.comment_required}
									<span class="badge badge-warning badge-xs">comment</span>
								{/if}
								{#if tr.required_fields.length > 0}
									<span class="badge badge-info badge-xs">{tr.required_fields.join(', ')}</span>
								{/if}
							</td>
							<td class="text-right">
								<form
									method="POST"
									action="?tab=workflow&/deleteTransition"
									use:enhance={confirmDelete(
										`Delete transition ${tr.from_status} → ${tr.to_status}?`,
										`Tickets on ${t.label} will no longer be able to move directly from ${tr.from_status} to ${tr.to_status}.`
									)}
									class="inline"
								>
									<input type="hidden" name="type" value={t.name} />
									<input type="hidden" name="from" value={tr.from_status} />
									<input type="hidden" name="to" value={tr.to_status} />
									<button class="btn btn-ghost btn-xs text-error" type="submit">Delete</button>
								</form>
							</td>
						</tr>
					{/each}
				</tbody>
			</table>
			{#if t.statuses.length < 2}
				<p class="text-xs opacity-60 mt-2">Add another status before linking a transition.</p>
			{:else}
				<form method="POST" action="?tab=workflow&/addTransition" use:enhance={enhanceForm()} class="mt-4 border-t border-base-200 pt-3 space-y-3">
					<div class="text-xs font-semibold opacity-75">Add transition</div>
					<input type="hidden" name="type" value={t.name} />
					<div class="flex flex-wrap items-end gap-2">
						<label class="text-xs flex flex-col gap-1">
							from
							<select name="from" aria-label="transition from" class="select select-sm select-bordered">
								{#each t.statuses as s (s.name)}
									<option value={s.name}>{s.label} ({s.name})</option>
								{/each}
							</select>
						</label>
						<label class="text-xs flex flex-col gap-1">
							to
							<select name="to" aria-label="transition to" class="select select-sm select-bordered">
								{#each t.statuses as s, i (s.name)}
									<option value={s.name} selected={i === t.statuses.length - 1}>{s.label} ({s.name})</option>
								{/each}
							</select>
						</label>
						<label class="text-xs flex flex-col gap-1">
							permission
							<select name="permission" aria-label="transition permission" class="select select-sm select-bordered font-mono">
								{#each transitionPermissions as perm (perm)}
									<option value={perm} selected={perm === 'tickets:transition'}>{perm}</option>
								{/each}
							</select>
						</label>
					</div>

					{#if t.fields.length > 0}
						<fieldset class="border border-base-300 rounded-box p-2">
							<legend class="text-xs opacity-70 px-1">Required fields before transition</legend>
							<div class="flex flex-wrap gap-3">
								{#each t.fields as f (f.key)}
									<label class="flex items-center gap-1.5 text-xs cursor-pointer">
										<input type="checkbox" name="required_fields" value={f.key} class="checkbox checkbox-xs" />
										<span>{f.label} <span class="font-mono opacity-60">({f.key})</span></span>
									</label>
								{/each}
							</div>
						</fieldset>
					{/if}

					<div class="flex flex-wrap items-center justify-between gap-3">
						<label class="flex items-center gap-1.5 text-xs cursor-pointer">
							<input type="checkbox" name="comment_required" class="checkbox checkbox-xs" />
							<span>Require comment on transition</span>
						</label>
						<button class="btn btn-sm btn-primary" type="submit">Add transition</button>
					</div>
				</form>
			{/if}
		</div>
	</div>
{:else}
	<div class="alert alert-error">The ticket schema is unreachable.</div>
{/if}
