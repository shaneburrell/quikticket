<script lang="ts">
	import { enhance, type SubmitFunction } from '$app/forms';
	import type { FieldDef, TicketDetail } from '#lib/types';
	import { fmtDateTime } from '#lib/time';

	interface Props {
		ticket: TicketDetail['ticket'];
		staff: boolean;
		userId: string;
		assignables: { user_id: string; name: string; email: string; group: string }[];
		fieldDefs: FieldDef[];
		triageCategory?: string;
		error?: string;
		/** A save that went through but could not do everything asked (e.g. the API kept the due date). */
		warning?: string;
		/** The page's enhance factory: marks local writes and raises the stale banner. */
		submit: (opts?: { onOk?: () => void; reset?: boolean; pending?: (p: boolean) => void }) => SubmitFunction;
	}
	let { ticket: t, staff, userId, assignables, fieldDefs, triageCategory, error, warning, submit }: Props = $props();

	const LEVELS = ['critical', 'high', 'medium', 'low'];
	function toLocalInput(iso?: string | null): string {
		if (!iso) return '';
		const d = new Date(iso);
		if (Number.isNaN(d.getTime())) return '';
		const pad = (n: number) => String(n).padStart(2, '0');
		return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}T${pad(d.getHours())}:${pad(d.getMinutes())}`;
	}
	const dueOriginal = $derived(toLocalInput(t.due_at));
	let dueEdit = $state<string | null>(null);
	const dueValue = $derived(dueEdit ?? dueOriginal);
	// The browser knows the user's zone; the SSR action does not, so send UTC.
	const dueIso = $derived.by(() => {
		if (!dueEdit || dueEdit === dueOriginal) return '';
		const d = new Date(dueEdit);
		return Number.isNaN(d.getTime()) ? '' : d.toISOString();
	});
	// An emptied field (or the Clear button) asks the server to drop the due date.
	const dueCleared = $derived(dueEdit === '' && dueOriginal !== '');
	function customValue(key: string): string {
		const v = t.custom_fields?.[key];
		return v === undefined || v === null ? '' : String(v);
	}
	const assigneeId = $derived((t as { assignee_id?: string }).assignee_id ?? '');
	const assigneeKnown = $derived(!assigneeId || assignables.some((a) => a.user_id === assigneeId));
	let savingProps = $state(false);
</script>

{#if staff}
	<div class="card bg-base-100 shadow-sm p-4">
		<h3 class="font-semibold mb-2 text-sm">Properties</h3>
		{#if error}<div class="alert alert-error alert-sm mb-2">{error}</div>{/if}
		{#if warning}<div class="alert alert-warning alert-sm mb-2" role="status">{warning}</div>{/if}
		<div class="text-sm mb-2">
			<span class="text-muted">Assignee:</span>
			<strong>{t.assignee_name || 'unassigned'}</strong>
			{#if t.group_name}<span class="text-muted"> · {t.group_name}</span>{/if}
		</div>
		<form method="POST" action="?/assign" use:enhance={submit()} class="flex gap-2 mb-3">
			<input type="hidden" name="my_id" value={userId} />
			<button class="btn btn-sm" name="assign_me" value="1">Assign to me</button>
			{#if assigneeId || t.assignee_name}
				<button class="btn btn-sm btn-ghost" name="unassign" value="1">Unassign</button>
			{/if}
		</form>
		<form method="POST" action="?/fields"
			use:enhance={submit({ reset: false, onOk: () => (dueEdit = null), pending: (p) => (savingProps = p) })}
			class="flex flex-col gap-2 border-t border-base-300 pt-3">
			<input type="hidden" name="version" value={t.version} />
			{#if assignables.length > 0}
				<label class="flex flex-col gap-1 text-xs">
					<span class="text-muted">Assign to</span>
					<input type="hidden" name="orig_assignee_id" value={assigneeId} />
					<select name="assignee_id" class="select select-sm select-bordered w-full" value={assigneeId}>
						<option value="">— unassigned —</option>
						{#if !assigneeKnown}<option value={assigneeId}>{t.assignee_name ?? 'current assignee'}</option>{/if}
						{#each assignables as a (a.user_id)}
							<option value={a.user_id}>{a.name || a.email} · {a.group}</option>
						{/each}
					</select>
				</label>
			{/if}
			<div class="grid grid-cols-3 gap-2">
				{#each [['priority', t.priority], ['impact', t.impact ?? ''], ['urgency', t.urgency ?? '']] as [key, cur] (key)}
					<label class="flex flex-col gap-1 text-xs">
						<span class="text-muted capitalize">{key}</span>
						<input type="hidden" name="orig_{key}" value={cur} />
						<select name={key} class="select select-sm select-bordered w-full" value={cur}>
							{#if !cur}<option value="">—</option>{/if}
							{#each LEVELS as l (l)}<option value={l}>{l}</option>{/each}
						</select>
					</label>
				{/each}
			</div>
			<label class="flex flex-col gap-1 text-xs">
				<span class="text-muted">Category</span>
				<input type="hidden" name="orig_category" value={t.category ?? ''} />
				<input name="category" class="input input-sm input-bordered w-full" value={t.category ?? ''}
					placeholder={triageCategory ? `AI suggests: ${triageCategory}` : 'e.g. network'} />
			</label>
			<div class="flex flex-col gap-1 text-xs">
				<label class="text-muted" for="ticket-due-at">Due date</label>
				<div class="flex gap-1">
					<input id="ticket-due-at" type="datetime-local" class="input input-sm input-bordered min-w-0 flex-1" value={dueValue}
						aria-describedby={dueCleared ? 'ticket-due-hint' : undefined}
						oninput={(e) => (dueEdit = e.currentTarget.value)} />
					{#if dueValue}
						<button type="button" class="btn btn-sm btn-ghost" aria-label="Clear due date" onclick={() => (dueEdit = '')}>Clear</button>
					{:else if dueCleared}
						<button type="button" class="btn btn-sm btn-ghost" onclick={() => (dueEdit = null)}>Undo</button>
					{/if}
				</div>
				<input type="hidden" name="due_at" value={dueIso} />
				{#if dueCleared}
					<input type="hidden" name="clear_due_at" value="1" />
					<span id="ticket-due-hint" class="text-muted">The due date is removed when you save properties.</span>
				{/if}
			</div>
			{#each fieldDefs as f (f.key)}
				{@const cur = customValue(f.key)}
				<label class="flex flex-col gap-1 text-xs">
					<span class="text-muted">{f.label}</span>
					<input type="hidden" name="orig_cf_{f.key}" value={cur} />
					{#if (f.options?.length ?? 0) > 0}
						<select name="cf_{f.key}" class="select select-sm select-bordered w-full" value={cur}>
							<option value="">—</option>
							{#each f.options ?? [] as o (o.value)}<option value={o.value}>{o.label}</option>{/each}
						</select>
					{:else}
						<input name="cf_{f.key}" class="input input-sm input-bordered w-full" value={cur}
							type={f.kind === 'number' ? 'number' : f.kind === 'date' ? 'date' : 'text'}
							placeholder={f.help_text ?? ''} />
					{/if}
				</label>
			{/each}
			<button class="btn btn-sm btn-neutral w-fit" disabled={savingProps}>
				{#if savingProps}<span class="loading loading-spinner loading-xs"></span>{/if}
				Save properties
			</button>
		</form>
	</div>
{:else}
	<div class="card bg-base-100 shadow-sm p-4">
		<h3 class="font-semibold mb-2 text-sm">Details</h3>
		<dl class="grid grid-cols-[auto_1fr] gap-x-3 gap-y-1 text-sm">
			<dt class="text-muted">Status</dt><dd>{t.status.replaceAll('_', ' ')}</dd>
			<dt class="text-muted">Priority</dt><dd>{t.priority}</dd>
			<dt class="text-muted">Assignee</dt><dd>{t.assignee_name || 'not yet assigned'}</dd>
			{#if t.group_name}<dt class="text-muted">Team</dt><dd>{t.group_name}</dd>{/if}
			{#if t.due_at}<dt class="text-muted">Due</dt><dd>{fmtDateTime(t.due_at, 'short')}</dd>{/if}
		</dl>
	</div>
{/if}
