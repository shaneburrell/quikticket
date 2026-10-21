<script lang="ts">
	import ImportPanel from '#lib/components/ImportPanel.svelte';
	import type { ImportReport } from '#lib/types';

	interface Props {
		report?: ImportReport;
		error?: string;
		csv: string;
		kind: string;
	}
	let { report, error, csv, kind }: Props = $props();
</script>

<div class="card bg-base-100 shadow-sm p-4 max-w-4xl">
	<h3 class="font-semibold mb-1">Bulk import</h3>
	<p class="text-xs opacity-60 mb-3">
		People are never created by CSV — every row becomes an invitation the human accepts and sets a
		password in. Tickets go through the normal create path: workflow, routing and SLA all apply,
		provenance recorded as source "import". Preview first: the report tells you line by line what
		would happen before anything is written.
	</p>
	<ImportPanel {report} importError={error} initialCsv={csv} initialKind={kind} />
</div>

<div class="card bg-base-100 shadow-sm p-4 max-w-4xl mt-3">
	<h3 class="font-semibold mb-1">Whole-tenant export</h3>
	<p class="text-xs opacity-60 mb-3">
		One JSON bundle of everything this tenant owns — tickets with comments and ratings, people, CMDB,
		changes, problems, KB, SLA state, catalog orders, the inbound mail ledger — for GDPR or a platform
		exit. The audit trail keeps its own verified export; sessions, tokens and webhook signing secrets
		are excluded, and the bundle states every exclusion it makes.
	</p>
	<a class="btn btn-sm btn-outline" href="/admin/export/tenant">Download tenant bundle (JSON)</a>
</div>
