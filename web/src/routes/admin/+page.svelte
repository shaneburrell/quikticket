<script lang="ts">
	import { page } from '$app/state';
	import type { ImportReport } from '#lib/types';
	import type { ActionData, PageData } from './$types';
	import PageHeader from '#lib/components/PageHeader.svelte';
	import RolesTab from './RolesTab.svelte';
	import WorkflowTab from './WorkflowTab.svelte';
	import CalendarsTab from './CalendarsTab.svelte';
	import ImportTab from './ImportTab.svelte';
	import FlagsTab from './FlagsTab.svelte';
	import AuditTab from './AuditTab.svelte';
	import ApiTab from './ApiTab.svelte';

	interface Props {
		data: PageData;
		form?: ActionData;
	}
	let { data, form }: Props = $props();

	const TABS = ['roles', 'workflow', 'calendars', 'import', 'flags', 'audit', 'api'] as const;
	type Tab = (typeof TABS)[number];

	interface VerifyReport {
		valid: boolean;
		rows_checked: number;
		purged_rows: number;
		anchor: string;
		reason?: string;
		first_bad_seq?: number;
	}
	const actionData = $derived(
		form as
			| {
					report?: VerifyReport;
					verify_error?: string;
					import_report?: ImportReport;
					import_error?: string;
					import_csv?: string;
					import_kind?: string;
					flag_note?: string;
					flag_error?: string;
					workflow_note?: string;
					workflow_error?: string;
			  }
			| undefined
	);
	// An unknown ?tab= (typo, stale bookmark) falls back to roles instead of a blank panel.
	const requestedTab = $derived.by<Tab>(() => {
		const raw = page.url.searchParams.get('tab');
		return (TABS as readonly string[]).includes(raw ?? '') ? (raw as Tab) : 'roles';
	});
	const tab = $derived<Tab>(
		actionData?.workflow_note || actionData?.workflow_error
			? 'workflow'
			: actionData?.flag_note || actionData?.flag_error
				? 'flags'
				: actionData?.report || actionData?.verify_error
					? 'audit'
					: actionData?.import_report || actionData?.import_error
						? 'import'
						: requestedTab
	);

	// Role × permission matrix. "effective_permissions" already expands role
	// inheritance plus per-tenant custom grants, so this is exactly what authz
	// will enforce — the same table the docs promise, straight from the server.
	const perms = $derived.by(() => {
		const set = new Set<string>();
		for (const r of data.roles) for (const p of r.effective_permissions) if (p !== '*') set.add(p);
		return [...set].sort();
	});

	let typeIdx = $state(0);
</script>

<svelte:head>
	<title>Admin · quikticket</title>
</svelte:head>

<PageHeader title="Admin">
	{#snippet actions()}
		{#if data.broken}
			<span class="badge badge-warning">some sources unreachable — data may be partial</span>
		{/if}
		<a class="btn btn-sm btn-outline" href="/onboarding">Onboarding wizard</a>
		<a class="btn btn-sm btn-primary" href="/admin/tokens">API &amp; MCP Tokens</a>
	{/snippet}
</PageHeader>

<!-- Cross-domain admin sub-navigation bar -->
<nav aria-label="Admin domains" class="mb-4 rounded-box border border-base-300 bg-base-100 p-2 shadow-xs">
	<div class="flex flex-wrap items-center gap-1.5 text-xs">
		<a
			role="tab"
			aria-selected={tab === 'roles'}
			class="btn btn-xs {tab === 'roles' ? 'btn-primary' : 'btn-ghost'}"
			href="?tab=roles"
		>
			Roles
		</a>
		<a
			role="tab"
			aria-selected={tab === 'workflow'}
			class="btn btn-xs {tab === 'workflow' ? 'btn-primary' : 'btn-ghost'}"
			href="?tab=workflow"
		>
			Workflow &amp; Fields
		</a>
		<a
			role="tab"
			aria-selected={tab === 'calendars'}
			class="btn btn-xs {tab === 'calendars' ? 'btn-primary' : 'btn-ghost'}"
			href="?tab=calendars"
		>
			Calendars &amp; SLA
		</a>
		<a class="btn btn-xs btn-ghost" href="/sla#sla-config-heading">
			Edit SLA &amp; Calendars ↗
		</a>
		<a class="btn btn-xs btn-ghost" href="/queues#routing-config-heading">
			Queues &amp; Routing ↗
		</a>
		<a class="btn btn-xs btn-ghost" href="/notifications#webhooks">
			Webhooks ↗
		</a>
		<a
			role="tab"
			aria-selected={tab === 'import'}
			class="btn btn-xs {tab === 'import' ? 'btn-primary' : 'btn-ghost'}"
			href="?tab=import"
		>
			Import
		</a>
		<a
			role="tab"
			aria-selected={tab === 'flags'}
			class="btn btn-xs {tab === 'flags' ? 'btn-primary' : 'btn-ghost'}"
			href="?tab=flags"
		>
			Feature Flags
		</a>
		<a
			role="tab"
			aria-selected={tab === 'audit'}
			class="btn btn-xs {tab === 'audit' ? 'btn-primary' : 'btn-ghost'}"
			href="?tab=audit"
		>
			Audit Log
		</a>
		<a
			role="tab"
			aria-selected={tab === 'api'}
			class="btn btn-xs {tab === 'api' ? 'btn-primary' : 'btn-ghost'}"
			href="?tab=api"
		>
			API &amp; Spec
		</a>
		<a class="btn btn-xs btn-outline ml-auto" href="/admin/tokens">
			API &amp; MCP Tokens →
		</a>
	</div>
</nav>

{#if tab === 'roles'}
	<RolesTab roles={data.roles} {perms} />
{:else if tab === 'workflow'}
	<WorkflowTab
		types={data.types}
		{perms}
		note={actionData?.workflow_note}
		error={actionData?.workflow_error}
		bind:typeIdx
	/>
{:else if tab === 'calendars'}
	<CalendarsTab calendars={data.calendars} />
{:else if tab === 'import'}
	<ImportTab
		report={actionData?.import_report}
		error={actionData?.import_error}
		csv={actionData?.import_csv ?? ''}
		kind={actionData?.import_kind ?? 'users'}
	/>
{:else if tab === 'flags'}
	<FlagsTab features={data.features} note={actionData?.flag_note} error={actionData?.flag_error} />
{:else if tab === 'audit'}
	<AuditTab
		entries={data.audit}
		filters={data.auditFilters}
		nextCursor={data.auditNextCursor}
		auditError={data.auditError}
		report={actionData?.report}
		verifyError={actionData?.verify_error}
	/>
{:else if tab === 'api'}
	<ApiTab publicApiBase={data.publicApiBase} />
{/if}
