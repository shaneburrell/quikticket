<script lang="ts">
	import { enhance } from '$app/forms';
	import type { ImportReport } from '#lib/types';

	interface Props {
		report?: ImportReport | undefined;
		importError?: string | undefined;
		initialCsv?: string | undefined;
		initialKind?: string | undefined;
		/** Where the form posts; the admin page carries its tab in the query. */
		formAction?: string;
	}

	let {
		report,
		importError,
		initialCsv = '',
		initialKind = 'users',
		formAction = '?tab=import&/bulkImport'
	}: Props = $props();

	// Seeded from props once by design: the server echoes import_kind back on
	// every round-trip, and a re-render arrives as a fresh mount.
	// svelte-ignore state_referenced_locally
	let kind = $state(initialKind);
	let submitting = $state(false);
	// The textarea and kind select are deliberately DOM-driven, not bound:
	// enhance resets the form to its server-rendered state after a round-trip,
	// and the action echoes csv/kind back as props, so the server round-trip
	// is the single source of truth for what the next submit sends.
	let csvEl = $state<HTMLTextAreaElement>();
	// svelte-ignore state_referenced_locally
	let rawCsvText = $state(initialCsv);
	let unpreviewedWarning = $state(false);

	$effect(() => {
		if (initialCsv) {
			rawCsvText = initialCsv;
		}
	});

	const rowCount = $derived.by(() => {
		const lines = (rawCsvText ?? '')
			.split(/\r?\n/)
			.map((l) => l.trim())
			.filter(Boolean);
		if (lines.length === 0) return 0;
		const first = lines[0].toLowerCase();
		const hasHeader =
			first.includes('email') ||
			first.includes('title') ||
			first.includes('name') ||
			first.includes('priority');
		return hasHeader ? Math.max(0, lines.length - 1) : lines.length;
	});

	const hasPreviewedCurrent = $derived(
		Boolean(report && (report.dry_run || !unpreviewedWarning) && rawCsvText.trim() === (initialCsv ?? '').trim())
	);

	function badge(status: string): string {
		if (status === 'created' || status === 'invited') return 'badge-success';
		if (status.startsWith('would_')) return 'badge-info';
		if (status === 'skipped') return 'badge-ghost';
		return 'badge-error';
	}

	function pick(e: Event): void {
		const file = (e.target as HTMLInputElement).files?.[0];
		if (!file || !csvEl) return;
		file.text().then((t) => {
			if (csvEl) {
				csvEl.value = t;
				rawCsvText = t;
			}
		});
	}
</script>

<!-- Where the form posts is a prop: the admin page lives under ?tab=import
     (a `?/action` URL replaces the whole query string), the wizard does not. -->
<form
	method="POST"
	action={formAction}
	class="grid gap-3"
	use:enhance={({ formData }) => {
		const isDry = formData.get('dry') === '1';
		if (!isDry && !hasPreviewedCurrent) {
			unpreviewedWarning = true;
		} else if (isDry) {
			unpreviewedWarning = false;
		}
		submitting = true;
		return async ({ update }) => {
			submitting = false;
			await update();
		};
	}}
>
	<div class="flex flex-wrap items-center gap-3">
		<label class="flex items-center gap-2 text-sm">
			Import
			<select class="select select-sm" name="kind" bind:value={kind}>
				<option value="users">people (as invitations)</option>
				<option value="tickets">tickets</option>
			</select>
		</label>
		<label class="flex items-center gap-2 text-sm opacity-80">
			or choose a .csv file
			<input class="file-input file-input-sm w-56" type="file" accept=".csv,text/csv" oninput={pick} />
		</label>
		<span class="badge badge-ghost badge-sm font-mono ml-auto">
			{rowCount} {rowCount === 1 ? 'row' : 'rows'} detected
		</span>
	</div>

	<textarea
		class="textarea font-mono text-xs"
		rows="6"
		name="csv"
		bind:this={csvEl}
		oninput={(e) => {
			rawCsvText = (e.currentTarget as HTMLTextAreaElement).value;
		}}
		placeholder={kind === 'users' ? 'email,name,role\npat@example.com,Pat Example,agent' : 'title,type,priority,description\nPrinter on fire,incident,high,second floor'}
	>{initialCsv}</textarea>

	{#if rowCount > 0 && !hasPreviewedCurrent}
		<div class="text-xs text-warning flex items-center gap-1.5">
			<span>Tip: run <strong>Preview (dry run)</strong> first to inspect line-by-line results before importing for real.</span>
		</div>
	{/if}

	{#if unpreviewedWarning}
		<div class="alert alert-warning alert-soft text-xs py-2">
			<span>Imported without running a dry-run preview first. Review the report below to verify each row.</span>
		</div>
	{/if}

	{#if importError}
		<div class="alert alert-error alert-soft text-sm"><span>{importError}</span></div>
	{/if}

	<div class="flex gap-2">
		<button class="btn btn-outline btn-sm" name="dry" value="1" disabled={submitting}>Preview (dry run)</button>
		<button class="btn btn-primary btn-sm" name="dry" value="0" disabled={submitting}>Import for real</button>
	</div>
</form>

{#if report}
	<div class="mt-4">
		<p class="text-sm">
			<strong>{report.dry_run ? 'Dry run' : 'Import'}</strong>:
			{report.total} row{report.total === 1 ? '' : 's'} —
			{report.did} {report.dry_run ? 'would import' : 'imported'},
			{report.skipped} skipped, {report.failed} failed.
		</p>
		{#if report.note}<p class="text-xs opacity-70">{report.note}</p>{/if}
		<div class="mt-2 max-h-72 overflow-auto rounded border border-base-300">
			<table class="table table-sm">
				<thead>
					<tr>
						<th>Line</th>
						<th>Row</th>
						<th>Status</th>
						<th>Detail</th>
						<th>Invite</th>
					</tr>
				</thead>
				<tbody>
					{#each report.rows as row}
						<tr>
							<td class="align-top opacity-60">{row.line}</td>
							<td class="max-w-64 truncate align-top" title={row.key}>{row.key}</td>
							<td class="align-top"><span class="badge {badge(row.status)} badge-outline">{row.status}</span></td>
							<td class="align-top opacity-80">{row.detail ?? ''}</td>
							<td class="max-w-xs align-top">
								{#if row.invite_link}
									{#if row.invite_link.startsWith('/') && !row.invite_link.startsWith('//')}
										<a class="link font-mono text-xs break-all" href={row.invite_link}>{row.invite_link}</a>
									{:else}
										<span class="font-mono text-xs break-all">{row.invite_link}</span>
									{/if}
								{/if}
							</td>
						</tr>
					{/each}
				</tbody>
			</table>
		</div>
	</div>
{/if}
