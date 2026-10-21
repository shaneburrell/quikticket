<script lang="ts">
	import { enhance } from '$app/forms';
	import { enhanceForm } from '#lib/enhance';
	import type { PageData } from './$types';

	interface VerifyReport {
		valid: boolean;
		rows_checked: number;
		purged_rows: number;
		anchor: string;
		reason?: string;
		first_bad_seq?: number;
	}

	interface Props {
		entries: PageData['audit'];
		filters: PageData['auditFilters'];
		nextCursor: string;
		auditError: string | null;
		report?: VerifyReport;
		verifyError?: string;
	}
	let { entries, filters, nextCursor, auditError, report, verifyError }: Props = $props();

	const fmt = (iso: string) => iso.slice(0, 16).replace('T', ' ');

	function buildAuditUrl(overrides: Record<string, string>): string {
		const params = new URLSearchParams();
		params.set('tab', 'audit');
		const merged: Record<string, string> = {
			actor: filters?.actor ?? '',
			entity_type: filters?.entity_type ?? '',
			action: filters?.action ?? '',
			cursor: filters?.cursor ?? '',
			...overrides
		};
		for (const [k, v] of Object.entries(merged)) {
			if (v) params.set(k, v);
		}
		return `/admin?${params.toString()}`;
	}
</script>

<div class="mb-3 flex flex-wrap items-center justify-between gap-3">
	<div class="flex flex-wrap items-center gap-3">
		<form method="POST" action="?tab=audit&/verify" use:enhance={enhanceForm()}>
			<button class="btn btn-sm btn-primary">Verify chain</button>
		</form>
		<a class="btn btn-sm btn-ghost" href="/admin/export">Download CSV</a>
		{#if report}
			{#if report.valid}
				<span class="badge badge-success gap-1">
					chain intact — {report.rows_checked} rows
					{#if report.purged_rows > 0}({report.purged_rows} purged){/if}
				</span>
			{:else}
				<span class="badge badge-error gap-1">chain broken at seq {report.first_bad_seq ?? '?'}: {report.reason}</span>
			{/if}
		{/if}
		{#if verifyError}
			<span class="badge badge-error">verify failed: {verifyError}</span>
		{/if}
	</div>
</div>

<!-- Filterable Audit Log Bar -->
<form method="GET" action="/admin" class="card bg-base-100 shadow-xs p-3 mb-3 border border-base-200">
	<input type="hidden" name="tab" value="audit" />
	<div class="flex flex-wrap items-end gap-2">
		<label class="text-xs flex flex-col gap-1">
			<span>Actor ID</span>
			<input
				name="actor"
				value={filters?.actor ?? ''}
				placeholder="UUID of actor"
				class="input input-xs input-bordered w-52 font-mono"
			/>
		</label>
		<label class="text-xs flex flex-col gap-1">
			<span>Entity type</span>
			<input
				name="entity_type"
				value={filters?.entity_type ?? ''}
				placeholder="ticket, change, token…"
				class="input input-xs input-bordered w-40"
			/>
		</label>
		<label class="text-xs flex flex-col gap-1">
			<span>Action</span>
			<input
				name="action"
				value={filters?.action ?? ''}
				placeholder="ticket.transition, token.revoke…"
				class="input input-xs input-bordered w-48 font-mono"
			/>
		</label>
		<button type="submit" class="btn btn-xs btn-primary">Filter</button>
		{#if filters?.actor || filters?.entity_type || filters?.action || filters?.cursor}
			<a href="?tab=audit" class="btn btn-xs btn-ghost">Clear</a>
		{/if}
	</div>
</form>

{#if auditError}
	<div class="alert alert-warning alert-soft text-xs mb-3">
		<span>Filter warning: {auditError}</span>
	</div>
{/if}

<p class="text-xs opacity-60 mb-3">
	Every row's hash covers its payload plus the previous row's hash, so any edit or removal
	breaks the chain and Verify surfaces it. New entries land here as agents and admins act:
	transitions, token changes, SLA config, webhook changes.
</p>
<div class="overflow-x-auto">
	<table class="table table-sm">
		<thead>
			<tr>
				<th>Seq</th><th>When (UTC)</th><th>Actor</th><th>Action</th><th>Entity</th><th>Summary</th>
			</tr>
		</thead>
		<tbody>
			{#each entries as e (e.seq)}
				<tr class="hover">
					<td class="font-mono text-xs">{e.seq}</td>
					<td class="whitespace-nowrap text-xs">{fmt(e.occurred_at)}</td>
					<td>
						{#if e.actor_id}
							<a class="link link-hover" href={buildAuditUrl({ actor: e.actor_id, cursor: '' })} title={e.actor_id}>
								{e.actor_name || e.actor_id}
							</a>
						{:else}
							{e.actor_name || '—'}
						{/if}
					</td>
					<td>
						<a href={buildAuditUrl({ action: e.action, cursor: '' })} class="badge badge-outline badge-sm hover:badge-primary">
							{e.action}
						</a>
					</td>
					<td class="text-xs">
						<a href={buildAuditUrl({ entity_type: e.entity, cursor: '' })} class="link link-hover">
							{e.entity}
						</a>
						{#if e.entity_id} <span class="font-mono">{e.entity_id}</span>{/if}
					</td>
					<td class="text-xs">{e.summary}</td>
				</tr>
			{:else}
				<tr><td colspan="6" class="opacity-60">No recorded actions match the current filters.</td></tr>
			{/each}
		</tbody>
	</table>
</div>

{#if nextCursor || filters?.cursor}
	<div class="mt-3 flex items-center justify-between">
		{#if filters?.cursor}
			<a class="btn btn-xs btn-outline" href={buildAuditUrl({ cursor: '' })}>← First page</a>
		{:else}
			<span></span>
		{/if}
		{#if nextCursor}
			<a class="btn btn-xs btn-outline" href={buildAuditUrl({ cursor: nextCursor })}>Next page →</a>
		{/if}
	</div>
{/if}
