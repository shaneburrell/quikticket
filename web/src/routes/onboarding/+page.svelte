<script lang="ts">
	import { enhance } from '$app/forms';
	import { enhanceForm } from '#lib/enhance';
	import ImportPanel from '#lib/components/ImportPanel.svelte';
	import PageHeader from '#lib/components/PageHeader.svelte';
	import type { ImportReport } from '#lib/types';
	import type { ActionData, PageData } from './$types';

	interface Props {
		data: PageData;
		form?: ActionData;
	}
	let { data, form }: Props = $props();

	const actionData = $derived(
		form as
			| {
					import_report?: ImportReport;
					import_error?: string;
					import_csv?: string;
					import_kind?: string;
					invite_report?: ImportReport;
					invite_error?: string;
			  }
			| undefined
	);
	const importReport = $derived(actionData?.import_report);
	const importError = $derived(actionData?.import_error);
	const importCsv = $derived(actionData?.import_csv ?? '');
	const importKind = $derived(actionData?.import_kind ?? 'users');
	const inviteReport = $derived(actionData?.invite_report);
	const inviteError = $derived(actionData?.invite_error);
	const doneCount = $derived(data.status.items.filter((i) => i.done).length);
</script>

<svelte:head>
	<title>Onboarding — quikticket</title>
</svelte:head>

<div class="mx-auto max-w-3xl">
	<PageHeader
		title="Welcome to {data.status.tenant}"
		description={`This checklist is computed from live tenant data on every load — there is no "wizard completed" flag to forget to flip, so what you see is what the tenant actually has. The tenant itself was provisioned by your operator (quikticket tenant create); you take it from here.`}
	/>

	{#if data.status.complete}
		<div class="alert alert-success alert-soft text-sm mb-4">
			<span>Setup complete. {doneCount}/{data.status.items.length} checkpoints green.</span>
		</div>
	{:else}
		<div class="alert alert-info alert-soft text-sm mb-4">
			<span>{doneCount} of {data.status.items.length} checkpoints done — optional ones can wait.</span>
		</div>
	{/if}

	<div class="card bg-base-100 shadow-sm p-4 mb-4">
		<h3 class="font-semibold mb-2">Setup checklist</h3>
		<ul class="grid gap-2">
			{#each data.status.items as item (item.label)}
				<li class="flex items-start gap-3">
					<span class="badge badge-sm mt-0.5 {item.done ? 'badge-success' : item.optional ? 'badge-ghost' : 'badge-warning'}">
						{item.done ? '✓' : item.optional ? '○' : '!'}
					</span>
					<div class="flex-1">
						<span class={item.done ? 'opacity-60' : 'font-medium'}>{item.label}</span>
						{#if item.optional}<span class="badge badge-ghost badge-xs ml-1">optional</span>{/if}
						<span class="block text-xs opacity-60">{item.detail}</span>
					</div>
					{#if item.route}
						<a class="link link-sm text-xs self-center" href={item.route}>open</a>
					{/if}
				</li>
			{/each}
		</ul>
	</div>

	<div class="card bg-base-100 shadow-sm p-4 mb-4">
		<h3 class="font-semibold mb-1">Invite a teammate</h3>
		<p class="text-xs opacity-60 mb-3">
			Quickly invite a single colleague without formatting CSV by hand.
		</p>
		<form method="POST" action="?/inviteOne" use:enhance={enhanceForm()} class="flex flex-wrap items-end gap-2">
			<label class="text-xs flex flex-col gap-1 flex-1 min-w-48">
				<span>Email</span>
				<input
					type="email"
					name="email"
					required
					placeholder="teammate@example.com"
					class="input input-sm input-bordered w-full"
					value={form && 'email' in form && typeof form.email === 'string' ? form.email : ''}
				/>
			</label>
			<label class="text-xs flex flex-col gap-1 flex-1 min-w-40">
				<span>Name</span>
				<input
					type="text"
					name="name"
					placeholder="Alex Rivera"
					class="input input-sm input-bordered w-full"
					value={form && 'name' in form && typeof form.name === 'string' ? form.name : ''}
				/>
			</label>
			<label class="text-xs flex flex-col gap-1 w-36">
				<span>Role</span>
				<select
					name="role"
					class="select select-sm select-bordered w-full"
					value={form && 'role' in form && typeof form.role === 'string' ? form.role : 'agent'}
				>
					<option value="agent">agent</option>
					<option value="manager">manager</option>
					<option value="admin">admin</option>
					<option value="requester">requester</option>
				</select>
			</label>
			<button type="submit" class="btn btn-sm btn-primary">Send invite</button>
		</form>

		{#if inviteError}
			<div class="alert alert-error alert-soft text-xs mt-3"><span>{inviteError}</span></div>
		{/if}
		{#if inviteReport}
			{@const firstRow = inviteReport.rows?.[0]}
			<div class="alert {inviteReport.failed > 0 ? 'alert-error' : 'alert-success'} alert-soft text-xs mt-3">
				<div class="space-y-1">
					<div>
						<strong>{firstRow?.key ?? 'Teammate'}</strong>: {firstRow?.status ?? 'processed'}
						{#if firstRow?.detail} — {firstRow.detail}{/if}
					</div>
					{#if firstRow?.invite_link}
						<div>
							Accept link:
							<a class="link font-mono break-all" href={firstRow.invite_link}>{firstRow.invite_link}</a>
						</div>
					{/if}
				</div>
			</div>
		{/if}
	</div>

	<div class="card bg-base-100 shadow-sm p-4">
		<h3 class="font-semibold mb-1">Invite your team</h3>
		<p class="text-xs opacity-60 mb-3">
			New people are never created by spreadsheet: every row becomes an invitation, the human follows
			the link, and <em>they</em> choose the password. Rows already in the tenant or already invited
			are skipped — preview first and the report tells you line by line what will happen.
		</p>
		<ImportPanel
			report={importReport}
			importError={importError}
			initialCsv={importCsv}
			initialKind={importKind}
			formAction="?/bulkImport"
		/>
	</div>
</div>
