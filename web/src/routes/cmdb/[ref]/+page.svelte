<script lang="ts">
	import { enhance } from '$app/forms';
	import { enhanceForm } from '#lib/enhance';
	import PageHeader from '#lib/components/PageHeader.svelte';
	import type { ActionData, PageData } from './$types';
	import type { CIRelation, ImpactRow } from '#lib/types';
	import { fmtDateTime } from '#lib/time';
	import { ciCriticalityTone } from '#lib/badges';

	interface Props {
		data: PageData;
		form: ActionData;
	}

	let { data, form }: Props = $props();

	const ci = $derived(data.ci);
	const writer = $derived(
		!!data.user?.permissions?.some((p) => p === '*' || p === 'cmdb:write')
	);
	const others = $derived((data.catalog ?? []).filter((c) => ci && c.id !== ci.id));
	const ciStatuses = ['operational', 'in_maintenance', 'in_testing', 'defective', 'retired'];
	const useStatuses = ['live', 'pre-production', 'retired'];
	const criticals = ['unknown', 'low', 'medium', 'high', 'critical'];
	const relations = ['depends_on', 'runs_on', 'hosted_by', 'load_balanced_by', 'connects_to'];

	let graphDir = $state<'impacts' | 'dependencies'>('impacts');
	const activeRows = $derived(graphDir === 'impacts' ? data.impact : data.dependencies);

	function toAttrRows(obj: Record<string, unknown> | undefined | null): { key: string; val: string }[] {
		return Object.entries(obj ?? {}).map(([key, val]) => ({ key, val: String(val ?? '') }));
	}

	// Seeded at declaration so SSR renders the saved attributes and a submit
	// before hydration cannot post an empty list (which would wipe them).
	// svelte-ignore state_referenced_locally
	let editableAttrs = $state(toAttrRows(data.ci?.attributes));
	// svelte-ignore state_referenced_locally
	let seededKey = $state(`${data.ci?.id}|${data.ci?.updated_at}`);
	// Re-seed only when the CI record itself changed, not on every unrelated invalidateAll.
	$effect(() => {
		const key = `${data.ci?.id}|${data.ci?.updated_at}`;
		if (key === seededKey) return;
		seededKey = key;
		editableAttrs = toAttrRows(data.ci?.attributes);
	});

	function outgoing(rels: CIRelation[]): CIRelation[] {
		return rels.filter((r) => ci && r.source_id === ci.id);
	}
	function incoming(rels: CIRelation[]): CIRelation[] {
		return rels.filter((r) => ci && r.target_id === ci.id);
	}

	function attrs(obj: Record<string, unknown>): { key: string; val: string }[] {
		return Object.entries(obj ?? {}).map(([key, val]) => ({ key, val: String(val) }));
	}

	// --- blast-radius & upstream dependency graph ------------------------------
	const graph = $derived.by(() => {
		const rows = activeRows.slice(0, 24);
		if (!ci || rows.length === 0) return null;
		const nodeIds = new Set<string>([ci.id, ...rows.map((r) => r.id)]);
		const parentOf = new Map<string, string>();
		for (const r of rows) {
			// 1. Prefer backend-resolved parent_id from the recursive walk (Wave 1A)
			if (r.parent_id && nodeIds.has(r.parent_id)) {
				parentOf.set(r.id, r.parent_id);
				continue;
			}
			// 2. Fall back to checking direct relationships for depth 1
			const prevDepthNodes = r.depth === 1 ? [ci] : rows.filter((p) => p.depth === r.depth - 1);
			let matched = false;
			for (const p of prevDepthNodes) {
				const hit = data.rels.some(
					(rel) =>
						((rel.source_id === r.id && rel.target_id === p.id) ||
							(rel.source_id === p.id && rel.target_id === r.id)) &&
						rel.relation === r.via
				);
				if (hit) {
					parentOf.set(r.id, p.id);
					matched = true;
					break;
				}
			}
			// 3. Final fallback: connect to first node at depth - 1 so depth >= 2 never floats disconnected
			if (!matched) {
				const fallback = prevDepthNodes[0]?.id ?? ci.id;
				parentOf.set(r.id, fallback);
			}
		}
		const cols = new Map<number, ImpactRow[]>();
		for (const r of rows) {
			if (!cols.has(r.depth)) cols.set(r.depth, []);
			cols.get(r.depth)!.push(r);
		}
		const maxDepth = Math.max(...[...cols.keys()]);
		const maxRows = Math.max(...[...cols.values()].map((v) => v.length));
		const colW = 190;
		const rowH = 44;
		const w = colW * (maxDepth + 1) + 20;
		const h = Math.max(rowH * maxRows + 20, 80);
		const pos = new Map<string, { x: number; y: number; label: string; crit: string; hard: boolean }>([
			[ci.id, { x: 10, y: h / 2 - 14, label: ci.name, crit: ci.criticality, hard: true }]
		]);
		for (const [d, list] of cols) {
			list.forEach((r, i) => {
				pos.set(r.id, {
					x: 10 + d * colW,
					y: 10 + i * rowH,
					label: r.name,
					crit: r.criticality,
					hard: r.hard
				});
			});
		}
		const edges: { x1: number; y1: number; x2: number; y2: number; hard: boolean }[] = [];
		for (const r of rows) {
			const p = parentOf.get(r.id);
			if (!p) continue;
			const a = pos.get(p);
			const b = pos.get(r.id);
			if (!a || !b) continue;
			edges.push({ x1: a.x + 130, y1: a.y + 14, x2: b.x, y2: b.y + 14, hard: r.hard });
		}
		const nodes = [...pos.values()];
		return { w, h, edges, nodes };
	});
</script>

<svelte:head>
	<title>quikticket — {ci?.name ?? 'CMDB'}</title>
</svelte:head>

{#if !ci}
	<div class="alert alert-warning">
		{data.status === 403
			? 'The registry needs cmdb:read — sign in as staff.'
			: `No configuration item named “${data.ref}”.`}
	</div>
{:else}
	{#if form?.error}
		<div class="alert alert-error mb-4 text-sm">{form.error}</div>
	{:else if form?.outcome}
		<div class="alert alert-success mb-4 text-sm">{form.outcome}</div>
	{/if}
	<PageHeader
		title={ci.name}
		description={ci.description}
		breadcrumbs={[{ label: 'CMDB', href: '/cmdb' }, { label: ci.name }]}
	>
		{#snippet actions()}
			<span class="badge badge-outline badge-sm">{ci.ci_type} · {ci.class}</span>
			<span class="badge {ciCriticalityTone(ci.criticality)} badge-sm">{ci.criticality}</span>
			<span class="badge badge-info badge-sm">{ci.status}</span>
			<span class="badge badge-ghost badge-sm">{ci.use_status}</span>
			{#if ci.sys_id}<span class="badge badge-ghost badge-sm font-mono">{ci.sys_id}</span>{/if}
			<div class="text-right text opacity-60 text-xs">
				source: {ci.source}{#if ci.last_seen_at}<br />last seen {fmtDateTime(ci.last_seen_at)}{/if}<br />
				updated {fmtDateTime(ci.updated_at)}
			</div>
		{/snippet}
	</PageHeader>

	{#if data.windows.length > 0}
		<div class="alert alert-warning mt-4 text-sm">
			Under maintenance now:
			{#each data.windows as w (w.id)}<span class="font-semibold">{w.name}</span>{/each}
		</div>
	{/if}

	<div class="mt-6 grid gap-6 lg:grid-cols-2">
		<div class="card border">
			<div class="card-body">
				<h2 class="card-title text-lg">Attributes</h2>
				{#if attrs(ci.attributes).length > 0}
					<dl class="grid grid-cols-[auto_1fr] gap-x-4 gap-y-1 text-sm">
						{#each attrs(ci.attributes) as a (a.key)}
							<dt class="font-mono opacity-70">{a.key}</dt>
							<dd class="font-mono">{a.val}</dd>
						{/each}
					</dl>
				{:else}
					<p class="opacity-60 text-sm">No attributes recorded.</p>
				{/if}
				<div class="divider my-0"></div>
				<div class="text-sm">
					<span class="opacity-70">Owner:</span> {ci.owner_name || '—'} ·
					<span class="opacity-70">Support:</span> {ci.support_group || '—'} ·
					<span class="opacity-70">Location:</span> {ci.location || '—'}
				</div>
				{#if writer}
					<form method="POST" action="?/update" use:enhance={enhanceForm({ reset: false })} class="mt-3 space-y-2 border-t border-base-300 pt-3">
						<input type="hidden" name="csrf" value={data.csrf ?? ''} />
						<input type="hidden" name="attributes_present" value="1" />
						<h3 class="text-sm font-semibold">Update</h3>
						{#if data.types.length > 0}
							<select name="type" aria-label="CI type" class="select select-sm select-bordered w-full">
								{#each data.types as ty (ty.id)}
									<option value={ty.name} selected={ty.name === ci.ci_type}>{ty.name}</option>
								{/each}
								{#if !data.types.some((ty) => ty.name === ci.ci_type)}
									<option value={ci.ci_type} selected>{ci.ci_type}</option>
								{/if}
							</select>
						{:else}
							<input type="hidden" name="type" value={ci.ci_type} />
						{/if}
						<textarea name="description" aria-label="description" rows="2" class="textarea textarea-sm textarea-bordered w-full">{ci.description ?? ''}</textarea>
						<div class="flex flex-wrap gap-2">
							<select name="status" aria-label="status" class="select select-sm select-bordered">
								{#each ciStatuses as s (s)}
									<option value={s} selected={s === ci.status}>{s}</option>
								{/each}
							</select>
							<select name="use_status" aria-label="use status" class="select select-sm select-bordered">
								{#each useStatuses as s (s)}
									<option value={s} selected={s === ci.use_status}>{s}</option>
								{/each}
							</select>
							<select name="criticality" aria-label="criticality" class="select select-sm select-bordered">
								{#each criticals as c (c)}
									<option value={c} selected={c === ci.criticality}>{c}</option>
								{/each}
							</select>
						</div>
						<input name="location" aria-label="location" placeholder="Location" value={ci.location ?? ''} class="input input-sm input-bordered w-full" />
						<input name="support_group" aria-label="support group" placeholder="Support group" value={ci.support_group ?? ''} class="input input-sm input-bordered w-full" />

						<div class="space-y-1.5 pt-1">
							<div class="flex items-center justify-between">
								<span class="text-xs font-semibold opacity-70">Custom attributes</span>
								<button
									type="button"
									class="btn btn-ghost btn-xs"
									onclick={() => (editableAttrs = [...editableAttrs, { key: '', val: '' }])}
								>
									+ Add attribute
								</button>
							</div>
							{#each editableAttrs as attr, idx (idx)}
								<div class="flex items-center gap-1.5">
									<input
										name="attr_key"
										aria-label="attribute key"
										placeholder="key"
										bind:value={attr.key}
										class="input input-xs input-bordered w-32 font-mono"
									/>
									<input
										name="attr_val"
										aria-label="attribute value"
										placeholder="value"
										bind:value={attr.val}
										class="input input-xs input-bordered flex-1 font-mono"
									/>
									<button
										type="button"
										class="btn btn-ghost btn-xs text-error"
										aria-label="Remove attribute"
										onclick={() => (editableAttrs = editableAttrs.filter((_, i) => i !== idx))}
									>
										✕
									</button>
								</div>
							{/each}
						</div>

						<button class="btn btn-sm btn-primary" type="submit">Save</button>
					</form>
				{/if}
			</div>
		</div>

		<div class="card border">
			<div class="card-body">
				<h2 class="card-title text-lg">Relationships</h2>
				<ul class="space-y-1 text-sm">
					{#each outgoing(data.rels) as r (r.id)}
						<li class="flex items-center justify-between gap-2">
							<span>
								<span class="opacity-70">{r.relation} →</span>
								<a class="link link-primary" href="/cmdb/{encodeURIComponent(r.target_name)}">{r.target_name}</a>
							</span>
							{#if writer}
								<form method="POST" action="?/unlink" use:enhance={enhanceForm()}>
									<input type="hidden" name="csrf" value={data.csrf ?? ''} />
									<input type="hidden" name="id" value={r.id} />
									<button class="btn btn-ghost btn-xs" type="submit">Remove</button>
								</form>
							{/if}
						</li>
					{/each}
					{#each incoming(data.rels) as r (r.id)}
						<li class="flex items-center justify-between gap-2">
							<span>
								<a class="link link-primary" href="/cmdb/{encodeURIComponent(r.source_name)}">{r.source_name}</a>
								<span class="opacity-70">→ {r.relation}</span>
							</span>
							{#if writer}
								<form method="POST" action="?/unlink" use:enhance={enhanceForm()}>
									<input type="hidden" name="csrf" value={data.csrf ?? ''} />
									<input type="hidden" name="id" value={r.id} />
									<button class="btn btn-ghost btn-xs" type="submit">Remove</button>
								</form>
							{/if}
						</li>
					{/each}
					{#if data.rels.length === 0}<li class="opacity-60">Not connected to anything yet.</li>{/if}
				</ul>
				{#if writer}
					<form method="POST" action="?/relate" use:enhance={enhanceForm()} class="mt-3 flex flex-wrap items-end gap-2 border-t border-base-300 pt-3">
						<input type="hidden" name="csrf" value={data.csrf ?? ''} />
						<select name="relation" aria-label="relationship" class="select select-sm select-bordered">
							{#each relations as rel (rel)}
								<option value={rel}>{rel}</option>
							{/each}
						</select>
						<input
							name="target"
							required
							list="cmdb-ci-names"
							aria-label="target CI"
							placeholder="Target CI name"
							class="input input-sm input-bordered w-48"
						/>
						<datalist id="cmdb-ci-names">
							{#each others as c (c.id)}
								<option value={c.name}></option>
							{/each}
						</datalist>
						<button class="btn btn-sm btn-primary" type="submit">Add link</button>
					</form>
				{/if}
			</div>
		</div>
	</div>

	<div class="card mt-6 border">
		<div class="card-body">
			<div class="flex flex-wrap items-center justify-between gap-2">
				<div class="flex flex-wrap items-center gap-2">
					<h2 class="card-title text-lg">
						{#if graphDir === 'impacts'}
							Blast radius — what breaks if {ci.name} dies
						{:else}
							Upstream dependencies — what {ci.name} relies on
						{/if}
					</h2>
					{#if activeRows.length > 24}
						<span class="badge badge-warning badge-sm">
							Showing 24 of {activeRows.length} nodes
						</span>
					{/if}
				</div>
				<div role="tablist" class="tabs tabs-box tabs-xs" aria-label="Graph direction">
					<button
						type="button"
						role="tab"
						class="tab {graphDir === 'impacts' ? 'tab-active' : ''}"
						onclick={() => (graphDir = 'impacts')}
					>
						Blast radius (Impacts)
					</button>
					<button
						type="button"
						role="tab"
						class="tab {graphDir === 'dependencies' ? 'tab-active' : ''}"
						onclick={() => (graphDir = 'dependencies')}
					>
						Upstream (Dependencies)
					</button>
				</div>
			</div>

			{#if graph}
				<div class="overflow-x-auto">
					<svg width={graph.w} height={graph.h} role="img" aria-label="impact graph">
						{#each graph.edges as e, i (i)}
							<path
								d={`M ${e.x1} ${e.y1} C ${e.x1 + 30} ${e.y1}, ${e.x2 - 30} ${e.y2}, ${e.x2} ${e.y2}`}
								fill="none"
								stroke={e.hard ? 'var(--color-error)' : 'var(--color-warning)'}
								stroke-width="1.5"
							/>
						{/each}
						{#each graph.nodes as n, i (i)}
							<a href="/cmdb/{encodeURIComponent(n.label)}">
								<g class="cursor-pointer">
									<title>{n.label} ({n.crit})</title>
									<rect
										x={n.x}
										y={n.y}
										width="130"
										height="28"
										rx="6"
										fill={i === 0
											? 'color-mix(in oklab, var(--color-primary) 22%, var(--color-base-200))'
											: n.hard
												? 'color-mix(in oklab, var(--color-error) 18%, var(--color-base-200))'
												: 'color-mix(in oklab, var(--color-warning) 20%, var(--color-base-200))'}
										stroke={i === 0
											? 'var(--color-primary)'
											: n.hard
												? 'var(--color-error)'
												: 'var(--color-warning)'}
										stroke-width="1.5"
									/>
									<text
										x={n.x + 8}
										y={n.y + 18}
										fill="var(--color-base-content)"
										font-size="11"
										class="font-medium"
										>{n.label.length > 18 ? n.label.slice(0, 17) + '…' : n.label}</text
									>
								</g>
							</a>
						{/each}
					</svg>
				</div>
				<table class="table table-sm mt-2">
					<thead>
						<tr>
							<th>{graphDir === 'impacts' ? 'Impacted CI' : 'Dependency CI'}</th>
							<th>Depth</th>
							<th>Via</th>
							<th>Effect</th>
							<th>Criticality</th>
						</tr>
					</thead>
					<tbody>
						{#each activeRows as row (row.id)}
							<tr class="hover">
								<td><a class="link link-primary" href="/cmdb/{encodeURIComponent(row.name)}">{row.name}</a></td>
								<td>{row.depth}</td>
								<td class="font-mono text-xs">{row.via}</td>
								<td>
									<span class="badge badge-sm {row.breaks === 'breaks' ? 'badge-error' : 'badge-warning'}"
										>{row.breaks}</span>
								</td>
								<td><span class="badge {ciCriticalityTone(row.criticality)} badge-sm">{row.criticality}</span></td>
							</tr>
						{:else}
							<tr>
								<td colspan="5" class="opacity-60">
									{graphDir === 'impacts'
										? 'Nothing depends on this CI — it can fail alone.'
										: 'Self-sufficient — no upstream dependencies.'}
								</td>
							</tr>
						{/each}
					</tbody>
				</table>
			{:else}
				<p class="opacity-60 text-sm">
					{graphDir === 'impacts'
						? 'Nothing depends on this CI — it can fail alone.'
						: 'Self-sufficient — no upstream dependencies.'}
				</p>
			{/if}
		</div>
	</div>

	<div class="mt-6 grid gap-6 lg:grid-cols-2">
		<div class="card border">
			<div class="card-body">
				<h2 class="card-title text-lg">Depends on</h2>
				<ul class="space-y-1 text-sm">
					{#each data.dependencies as row (row.id)}
						<li>
							<a class="link link-primary" href="/cmdb/{encodeURIComponent(row.name)}">{row.name}</a>
							<span class="opacity-60">d{row.depth} · {row.via} · {row.breaks}</span>
						</li>
					{:else}
						<li class="opacity-60">Self-sufficient.</li>
					{/each}
				</ul>
			</div>
		</div>
		<div class="card border">
			<div class="card-body">
				<h2 class="card-title text-lg">Related tickets</h2>
				<ul class="space-y-1 text-sm">
					{#each data.tickets as t (t.id)}
						<li>
							<a class="link link-primary" href="/tickets/{t.number}">{t.number}</a>
							{t.title}
							<span class="badge badge-ghost badge-sm">{t.status}</span>
						</li>
					{:else}
						<li class="opacity-60">No tickets linked to this CI.</li>
					{/each}
				</ul>
			</div>
		</div>
	</div>
{/if}
