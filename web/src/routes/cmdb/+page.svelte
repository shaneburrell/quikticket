<script lang="ts">
	import { enhance, type SubmitFunction } from '$app/forms';
	import { enhanceForm } from '#lib/enhance';
	import PageHeader from '#lib/components/PageHeader.svelte';
	import type { ActionData, PageData } from './$types';
	import type { Asset, BusinessService, CI, MaintenanceWindow } from '#lib/types';
	import { ciCriticalityTone } from '#lib/badges';

	interface Props {
		data: PageData;
		form: ActionData;
	}

	let { data, form }: Props = $props();

	const canWrite = $derived(
		!!data.user?.permissions?.some((p) => p === '*' || p === 'cmdb:write')
	);
	const ciStatuses = ['operational', 'in_maintenance', 'in_testing', 'defective', 'retired'];
	const criticals = ['unknown', 'low', 'medium', 'high', 'critical'];

	// seeded once from the URL-driven load: these are filter *defaults*, and
	// the input owns the value from then on
	// svelte-ignore state_referenced_locally
	let q = $state(data.q);
	// svelte-ignore state_referenced_locally
	let cls = $state(data.cls);

	let activeTab = $state<'all' | 'cis' | 'services' | 'assets' | 'windows'>('all');

	function statusBadge(s: string): string {
		switch (s) {
			case 'operational':
				return 'badge-success';
			case 'in_maintenance':
				return 'badge-info';
			case 'defective':
				return 'badge-error';
			default:
				return 'badge-ghost';
		}
	}

	function assetBadge(s: string): string {
		switch (s) {
			case 'deployed':
				return 'badge-success';
			case 'in_maintenance':
				return 'badge-warning';
			case 'retired':
				return 'badge-ghost';
			default:
				return 'badge-info';
		}
	}

	function isLive(w: { start_at: string; end_at: string }): boolean {
		const now = Date.now();
		return new Date(w.start_at).getTime() <= now && new Date(w.end_at).getTime() >= now;
	}

	function money(n: number): string {
		return n.toLocaleString('en-US', { style: 'currency', currency: 'USD', maximumFractionDigits: 0 });
	}

	/** Browser offset (minutes west of UTC) so datetime-local is read in the user's clock, not the server's. */
	function withBrowserOffset(opts: Parameters<typeof enhanceForm>[0] = {}): SubmitFunction {
		const base = enhanceForm(opts);
		return (input) => {
			input.formData.set('tz_offset', String(new Date().getTimezoneOffset()));
			return base(input);
		};
	}

	// SSR renders the server's offset; hydration swaps in the browser's (and the
	// submit wrapper re-stamps it, so even a stale value cannot win).
	let browserOffset = $state('');
	$effect(() => {
		browserOffset = String(new Date().getTimezoneOffset());
	});

	const licenseKinds = ['per_device', 'per_user', 'per_core', 'site'];
	const contractKinds = ['support', 'license', 'lease', 'service'];

	function dateOnly(iso?: string | null): string {
		return iso ? iso.slice(0, 10) : '—';
	}

	const classList = ['application', 'service', 'hardware', 'software', 'network', 'cloud', 'database', 'other'];
	const nowWindows = $derived(data.windows.filter(isLive));
	const ciNames = $derived(new Set(data.cis.map((c: CI) => c.name)));

	// Client-side filter for Services, Assets, and Windows using the active search query `q`
	const queryLower = $derived((q ?? '').trim().toLowerCase());
	const filteredCIs = $derived(
		!queryLower
			? data.cis
			: data.cis.filter(
					(ci: CI) =>
						ci.name.toLowerCase().includes(queryLower) ||
						(ci.description ?? '').toLowerCase().includes(queryLower) ||
						(ci.sys_id ?? '').toLowerCase().includes(queryLower) ||
						ci.ci_type.toLowerCase().includes(queryLower)
				)
	);
	const filteredServices = $derived(
		!queryLower
			? data.services
			: data.services.filter(
					(s: BusinessService) =>
						s.name.toLowerCase().includes(queryLower) ||
						s.ci_name.toLowerCase().includes(queryLower) ||
						(s.owner_name ?? '').toLowerCase().includes(queryLower) ||
						(s.sla_policy ?? '').toLowerCase().includes(queryLower)
				)
	);
	const filteredAssets = $derived(
		!queryLower
			? data.assets
			: data.assets.filter(
					(a: Asset) =>
						a.asset_tag.toLowerCase().includes(queryLower) ||
						a.name.toLowerCase().includes(queryLower) ||
						(a.ci_name ?? '').toLowerCase().includes(queryLower) ||
						(a.vendor ?? '').toLowerCase().includes(queryLower) ||
						(a.model ?? '').toLowerCase().includes(queryLower)
				)
	);
	const filteredWindows = $derived(
		!queryLower
			? data.windows
			: data.windows.filter(
					(w: MaintenanceWindow) =>
						w.name.toLowerCase().includes(queryLower) ||
						w.kind.toLowerCase().includes(queryLower) ||
						(w.description ?? '').toLowerCase().includes(queryLower)
				)
	);
</script>

<svelte:head>
	<title>quikticket — CMDB</title>
</svelte:head>

<PageHeader title="Configuration registry">
	{#snippet actions()}
		<form class="flex flex-wrap items-center gap-2" method="GET">
			<input
				type="search"
				name="q"
				bind:value={q}
				aria-label="search CIs"
				placeholder="name, sys_id, description…"
				class="input input-sm input-bordered w-56"
			/>
			<select name="class" bind:value={cls} class="select select-sm select-bordered">
				<option value="">all classes</option>
				{#each classList as c (c)}
					<option value={c}>{c}</option>
				{/each}
			</select>
			<button class="btn btn-sm btn-primary" type="submit">Filter</button>
		</form>
	{/snippet}
	{#snippet tabs()}
		<div role="tablist" class="tabs tabs-box tabs-sm" aria-label="CMDB sections">
			<button
				type="button"
				role="tab"
				class="tab {activeTab === 'all' ? 'tab-active' : ''}"
				onclick={() => (activeTab = 'all')}
			>
				All
			</button>
			<button
				type="button"
				role="tab"
				class="tab {activeTab === 'cis' ? 'tab-active' : ''}"
				onclick={() => (activeTab = 'cis')}
			>
				Configuration Items ({data.cis.length})
			</button>
			<button
				type="button"
				role="tab"
				class="tab {activeTab === 'services' ? 'tab-active' : ''}"
				onclick={() => (activeTab = 'services')}
			>
				Business Services ({data.services.length})
			</button>
			<button
				type="button"
				role="tab"
				class="tab {activeTab === 'assets' ? 'tab-active' : ''}"
				onclick={() => (activeTab = 'assets')}
			>
				Assets ({data.assets.length})
			</button>
			<button
				type="button"
				role="tab"
				class="tab {activeTab === 'windows' ? 'tab-active' : ''}"
				onclick={() => (activeTab = 'windows')}
			>
				Maintenance Windows ({data.windows.length})
			</button>
		</div>
	{/snippet}
</PageHeader>

{#if form?.error}
	<div class="alert alert-error mt-4 text-sm">{form.error}</div>
{/if}
{#if form?.saved}
	<div class="alert alert-success mt-4 text-sm">{form.saved}</div>
{/if}

{#if data.denied}
	<div class="alert alert-warning mt-4">The registry needs <code>cmdb:read</code> — sign in as staff.</div>
{:else}
	{#if activeTab === 'all' || activeTab === 'cis'}
		{#if canWrite}
			<div class="mt-4 grid gap-4 lg:grid-cols-3">
				<form method="POST" action="?/create" use:enhance={enhanceForm()} class="card border lg:col-span-2">
					<input type="hidden" name="csrf" value={data.csrf ?? ''} />
					<div class="card-body gap-3">
						<h2 class="card-title text-lg">New configuration item</h2>
						{#if data.types.length === 0}
							<p class="text-sm opacity-60">
								No CI types yet — create a CI type first using the form on the right.
							</p>
						{:else}
							<div class="flex flex-wrap items-end gap-2">
								<input
									name="name"
									required
									minlength="2"
									aria-label="CI name"
									placeholder="Name"
									class="input input-sm input-bordered w-48"
								/>
								<select name="type" aria-label="CI type" class="select select-sm select-bordered" required>
									{#each data.types as ty (ty.id)}
										<option value={ty.name}>{ty.name}</option>
									{/each}
								</select>
								<select name="status" aria-label="CI status" class="select select-sm select-bordered">
									{#each ciStatuses as s (s)}
										<option value={s} selected={s === 'operational'}>{s}</option>
									{/each}
								</select>
								<select name="criticality" aria-label="CI criticality" class="select select-sm select-bordered">
									{#each criticals as c (c)}
										<option value={c}>{c}</option>
									{/each}
								</select>
								<input
									name="description"
									aria-label="CI description"
									placeholder="Description"
									class="input input-sm input-bordered w-64"
								/>
								<button class="btn btn-sm btn-primary" type="submit">Create</button>
							</div>
						{/if}
					</div>
				</form>

				<form method="POST" action="?/createType" use:enhance={enhanceForm()} class="card border">
					<input type="hidden" name="csrf" value={data.csrf ?? ''} />
					<div class="card-body gap-2">
						<h2 class="card-title text-lg">New CI type</h2>
						<div class="flex flex-wrap items-end gap-2">
							<input
								name="name"
								required
								minlength="2"
								aria-label="CI type name"
								placeholder="Type name (e.g. server)"
								class="input input-sm input-bordered flex-1"
							/>
							<select name="class" aria-label="CI type class" class="select select-sm select-bordered">
								{#each classList as c (c)}
									<option value={c}>{c}</option>
								{/each}
							</select>
						</div>
						<div class="flex items-center gap-2">
							<input
								name="description"
								aria-label="CI type description"
								placeholder="Description (optional)"
								class="input input-sm input-bordered flex-1"
							/>
							<button class="btn btn-sm btn-outline" type="submit">Save type</button>
						</div>
					</div>
				</form>
			</div>
		{/if}

		<div class="mt-4 overflow-x-auto">
			<table class="table table-sm">
				<thead>
					<tr>
						<th>CI</th>
						<th>Type</th>
						<th>Criticality</th>
						<th>Status</th>
						<th>Source</th>
						<th>Support group</th>
					</tr>
				</thead>
				<tbody>
					{#each filteredCIs as ci (ci.id)}
						<tr class="hover">
							<td>
								<a class="link link-primary font-medium" href="/cmdb/{encodeURIComponent(ci.name)}">{ci.name}</a>
								{#if ci.description}<div class="text opacity-60 text-xs">{ci.description}</div>{/if}
							</td>
							<td>{ci.ci_type}<div class="opacity-60 text-xs">{ci.class}</div></td>
							<td><span class="badge {ciCriticalityTone(ci.criticality)} badge-sm">{ci.criticality}</span></td>
							<td><span class="badge {statusBadge(ci.status)} badge-sm">{ci.status}</span></td>
							<td>{ci.source}</td>
							<td>{ci.support_group ?? '—'}</td>
						</tr>
					{:else}
						<tr>
							<td colspan="6" class="opacity-60">No configuration items yet.</td>
						</tr>
					{/each}
				</tbody>
			</table>
			<div class="text opacity-60 text-sm">{filteredCIs.length} of {data.total} configuration items</div>
		</div>
	{/if}

	{#if activeTab === 'all' || activeTab === 'services'}
		<h2 class="mt-8 text-xl font-bold">Business services</h2>
		<div class="mt-2 overflow-x-auto">
			<table class="table table-sm">
				<thead>
					<tr>
						<th>Service</th>
						<th>CI</th>
						<th>Criticality</th>
						<th>Owner</th>
						<th>SLA policy</th>
					</tr>
				</thead>
				<tbody>
					{#each filteredServices as svc (svc.id)}
						<tr class="hover">
							<td>{svc.name}</td>
							<td>
								{#if ciNames.has(svc.ci_name)}
									<a class="link link-primary" href="/cmdb/{encodeURIComponent(svc.ci_name)}">{svc.ci_name}</a>
								{:else}
									{svc.ci_name}
								{/if}
							</td>
							<td><span class="badge {ciCriticalityTone(svc.criticality)} badge-sm">{svc.criticality}</span></td>
							<td>{svc.owner_name ?? '—'}</td>
							<td>{svc.sla_policy ?? '—'}</td>
						</tr>
					{:else}
						<tr>
							<td colspan="5" class="opacity-60">No business services mapped yet.</td>
						</tr>
					{/each}
				</tbody>
			</table>
		</div>
	{/if}

	{#if activeTab === 'all' || activeTab === 'assets' || activeTab === 'windows'}
		<div
			class="mt-8 grid gap-6 {activeTab === 'all' ? 'lg:grid-cols-2' : 'grid-cols-1'}"
		>
			{#if activeTab === 'all' || activeTab === 'assets'}
				<div>
					<h2 class="text-xl font-bold">Assets</h2>
					<div class="mt-2 overflow-x-auto">
						<table class="table table-sm">
							<thead>
								<tr>
									<th>Tag</th>
									<th>Name</th>
									<th>CI</th>
									<th>Status</th>
									<th class="text-right">Cost</th>
									<th>Custody</th>
								</tr>
							</thead>
							<tbody>
								{#each filteredAssets as a (a.id)}
									<tr class="hover">
										<td class="font-mono text-xs">{a.asset_tag}</td>
										<td>
											{a.name}
											{#if a.vendor}<div class="opacity-60 text-xs">{a.vendor} {a.model}</div>{/if}
										</td>
										<td>
											{#if a.ci_name && ciNames.has(a.ci_name)}
												<a class="link link-primary" href="/cmdb/{encodeURIComponent(a.ci_name)}">{a.ci_name}</a>
											{:else}
												{a.ci_name ?? '—'}
											{/if}
										</td>
										<td>
											<span class="badge {assetBadge(a.status)} badge-sm">{a.status}</span>
											{#if a.assigned_name}<div class="opacity-60 text-xs">{a.assigned_name}</div>{/if}
										</td>
										<td class="text-right">{money(a.cost)}</td>
										<td>
											{#if canWrite}
												<details class="dropdown dropdown-end">
													<summary class="btn btn-xs btn-outline">Custody</summary>
													<div class="dropdown-content card card-compact z-10 w-72 border bg-base-100 shadow">
														<div class="card-body gap-3">
															{#if a.status !== 'deployed' && a.status !== 'retired'}
																<form method="POST" action="?/checkoutAsset" use:enhance={enhanceForm()} class="space-y-2">
																	<input type="hidden" name="csrf" value={data.csrf ?? ''} />
																	<input type="hidden" name="asset" value={a.asset_tag} />
																	<h4 class="text-sm font-semibold">Checkout</h4>
																	<select
																		name="user"
																		required
																		aria-label="Check out {a.asset_tag} to"
																		class="select select-xs select-bordered w-full"
																	>
																		<option value="" disabled selected>Select member…</option>
																		{#each data.members as m (m.user_id)}
																			<option value={m.user_id}>{m.name || m.email}</option>
																		{/each}
																	</select>
																	<input
																		name="note"
																		aria-label="Checkout notes for {a.asset_tag}"
																		placeholder="Notes (optional)"
																		class="input input-xs input-bordered w-full"
																	/>
																	<button class="btn btn-xs btn-primary" type="submit">Check out</button>
																</form>
															{/if}
															{#if a.assigned_name || a.status === 'deployed' || a.status === 'in_maintenance'}
																<form method="POST" action="?/checkinAsset" use:enhance={enhanceForm()} class="space-y-2">
																	<input type="hidden" name="csrf" value={data.csrf ?? ''} />
																	<input type="hidden" name="asset" value={a.asset_tag} />
																	<h4 class="text-sm font-semibold">Checkin</h4>
																	<select
																		name="status"
																		aria-label="Return status for {a.asset_tag}"
																		class="select select-xs select-bordered w-full"
																	>
																		<option value="procured">in stock</option>
																		<option value="in_maintenance">maintenance</option>
																		<option value="retired">retired</option>
																	</select>
																	<input
																		name="note"
																		aria-label="Checkin notes for {a.asset_tag}"
																		placeholder="Notes (optional)"
																		class="input input-xs input-bordered w-full"
																	/>
																	<button class="btn btn-xs btn-outline" type="submit">Check in</button>
																</form>
															{/if}
															{#if a.status === 'retired'}
																<p class="text-xs opacity-60">Retired assets cannot be checked out.</p>
															{/if}
														</div>
													</div>
												</details>
											{:else}
												—
											{/if}
										</td>
									</tr>
								{:else}
									<tr>
										<td colspan="6" class="opacity-60">No assets registered.</td>
									</tr>
								{/each}
							</tbody>
						</table>
					</div>
				</div>
			{/if}

			{#if activeTab === 'all' || activeTab === 'windows'}
				<div>
					<h2 class="text-xl font-bold">Maintenance windows</h2>
					{#if canWrite}
						<form method="POST" action="?/createWindow" use:enhance={withBrowserOffset()} class="card card-compact mt-2 border">
							<input type="hidden" name="csrf" value={data.csrf ?? ''} />
							<input type="hidden" name="tz_offset" value={browserOffset} />
							<div class="card-body gap-2">
								<h3 class="text-sm font-semibold">Schedule maintenance window</h3>
								<div class="grid gap-2 sm:grid-cols-2">
									<input
										name="name"
										required
										minlength="2"
										aria-label="Window name"
										placeholder="Window name"
										class="input input-sm input-bordered w-full"
									/>
									<select name="kind" aria-label="Window kind" class="select select-sm select-bordered w-full">
										<option value="planned">planned</option>
										<option value="emergency">emergency</option>
									</select>
									<label class="text-xs opacity-70">
										Start
										<input
											type="datetime-local"
											name="start_at"
											required
											class="input input-sm input-bordered mt-1 w-full"
										/>
									</label>
									<label class="text-xs opacity-70">
										End
										<input
											type="datetime-local"
											name="end_at"
											required
											class="input input-sm input-bordered mt-1 w-full"
										/>
									</label>
								</div>
								<div class="flex flex-wrap items-center gap-2">
									<input
										name="ci_ids"
										aria-label="Window CIs"
										placeholder="CI names (comma-separated, optional)"
										class="input input-sm input-bordered flex-1"
									/>
									<input
										name="description"
										aria-label="Window description"
										placeholder="Description (optional)"
										class="input input-sm input-bordered flex-1"
									/>
									<button class="btn btn-sm btn-outline" type="submit">Save window</button>
								</div>
							</div>
						</form>
					{/if}
					<ul class="mt-2 space-y-2">
						{#each filteredWindows as w (w.id)}
							<li class="card card-compact border">
								<div class="card-body">
									<div class="flex items-center justify-between">
										<span class="font-semibold">{w.name}</span>
										{#if isLive(w)}
											<span class="badge badge-warning badge-sm">in effect</span>
										{:else}
											<span class="badge badge-ghost badge-sm">{w.kind}</span>
										{/if}
									</div>
									<div class="text opacity-70 text-xs">
										{new Date(w.start_at).toLocaleString()} → {new Date(w.end_at).toLocaleString()}
									</div>
									{#if w.description}<div class="text opacity-60 text-xs">{w.description}</div>{/if}
								</div>
							</li>
						{:else}
							<li class="opacity-60">No maintenance planned.</li>
						{/each}
					</ul>
					{#if nowWindows.length > 0}
						<div class="alert alert-warning mt-3 text-sm">
							{nowWindows.length} window(s) active right now — expect planned downtime downstream.
						</div>
					{/if}
				</div>
			{/if}
		</div>
	{/if}

	{#if activeTab === 'all' || activeTab === 'assets'}
		<div class="mt-8 grid gap-6 lg:grid-cols-2">
			<section aria-labelledby="contracts-heading">
				<h2 id="contracts-heading" class="text-xl font-bold">Contracts</h2>
				{#if canWrite}
					<form method="POST" action="?/saveContract" use:enhance={enhanceForm()} class="card card-compact mt-2 border">
						<input type="hidden" name="csrf" value={data.csrf ?? ''} />
						<div class="card-body gap-2">
							<h3 class="text-sm font-semibold">New contract</h3>
							<div class="grid gap-2 sm:grid-cols-2">
								<input name="number" required minlength="2" aria-label="Contract number" placeholder="Number (e.g. CT-1001)" class="input input-sm input-bordered w-full" />
								<input name="title" required aria-label="Contract title" placeholder="Title" class="input input-sm input-bordered w-full" />
								<input name="vendor" aria-label="Contract vendor" placeholder="Vendor" class="input input-sm input-bordered w-full" />
								<select name="kind" aria-label="Contract kind" class="select select-sm select-bordered w-full">
									{#each contractKinds as k (k)}
										<option value={k}>{k}</option>
									{/each}
								</select>
								<label class="text-xs opacity-70">
									Start
									<input type="date" name="start_date" class="input input-sm input-bordered mt-1 w-full" />
								</label>
								<label class="text-xs opacity-70">
									End
									<input type="date" name="end_date" class="input input-sm input-bordered mt-1 w-full" />
								</label>
								<input type="number" name="value" min="0" step="any" aria-label="Contract value" placeholder="Value (USD)" class="input input-sm input-bordered w-full" />
								<label class="label cursor-pointer justify-start gap-2 text-xs">
									<input type="checkbox" name="auto_renew" class="checkbox checkbox-xs" />
									Auto-renew
								</label>
							</div>
							<div class="flex items-center gap-2">
								<input name="notes" aria-label="Contract notes" placeholder="Notes (optional)" class="input input-sm input-bordered flex-1" />
								<button class="btn btn-sm btn-outline" type="submit">Save contract</button>
							</div>
						</div>
					</form>
				{/if}
				<div class="mt-2 overflow-x-auto">
					<table class="table table-sm">
						<thead>
							<tr>
								<th>Number</th>
								<th>Vendor</th>
								<th>Term</th>
								<th class="text-right">Value</th>
							</tr>
						</thead>
						<tbody>
							{#each data.contracts as ct (ct.id)}
								<tr class="hover">
									<td>
										<span class="font-mono text-xs">{ct.number}</span>
										<div class="text-xs opacity-70">{ct.title}</div>
									</td>
									<td>
										{ct.vendor || '—'}
										<div class="text-xs opacity-60">{ct.kind}</div>
									</td>
									<td class="text-xs">
										{dateOnly(ct.start_date)} → {dateOnly(ct.end_date)}
										{#if ct.auto_renew}<span class="badge badge-ghost badge-xs ml-1">auto-renew</span>{/if}
									</td>
									<td class="text-right">{money(ct.value)}</td>
								</tr>
							{:else}
								<tr><td colspan="4" class="opacity-60">No contracts recorded.</td></tr>
							{/each}
						</tbody>
					</table>
				</div>
			</section>

			<section aria-labelledby="licenses-heading">
				<h2 id="licenses-heading" class="text-xl font-bold">Licenses</h2>
				{#if canWrite}
					<form method="POST" action="?/saveLicense" use:enhance={enhanceForm()} class="card card-compact mt-2 border">
						<input type="hidden" name="csrf" value={data.csrf ?? ''} />
						<div class="card-body gap-2">
							<h3 class="text-sm font-semibold">New license</h3>
							<div class="grid gap-2 sm:grid-cols-2">
								<input name="name" required minlength="2" aria-label="License name" placeholder="Name" class="input input-sm input-bordered w-full" />
								<input name="publisher" aria-label="License publisher" placeholder="Publisher" class="input input-sm input-bordered w-full" />
								<select name="kind" aria-label="License kind" class="select select-sm select-bordered w-full">
									{#each licenseKinds as k (k)}
										<option value={k}>{k}</option>
									{/each}
								</select>
								<label class="text-xs opacity-70">
									Expiry
									<input type="date" name="expiry_date" class="input input-sm input-bordered mt-1 w-full" />
								</label>
								<input type="number" name="seats" min="1" step="1" aria-label="License seats" placeholder="Seats" class="input input-sm input-bordered w-full" />
								<input type="number" name="used_seats" min="0" step="1" aria-label="License used seats" placeholder="Used seats" class="input input-sm input-bordered w-full" />
								<input type="number" name="cost" min="0" step="any" aria-label="License cost" placeholder="Cost (USD)" class="input input-sm input-bordered w-full" />
								<select name="contract" aria-label="License contract" class="select select-sm select-bordered w-full">
									<option value="">no contract</option>
									{#each data.contracts as ct (ct.id)}
										<option value={ct.number}>{ct.number}</option>
									{/each}
								</select>
							</div>
							<div class="flex items-center gap-2">
								<input name="notes" aria-label="License notes" placeholder="Notes (optional)" class="input input-sm input-bordered flex-1" />
								<button class="btn btn-sm btn-outline" type="submit">Save license</button>
							</div>
						</div>
					</form>
				{/if}
				<div class="mt-2 overflow-x-auto">
					<table class="table table-sm">
						<thead>
							<tr>
								<th>License</th>
								<th>Seats</th>
								<th>Expiry</th>
								<th class="text-right">Cost</th>
							</tr>
						</thead>
						<tbody>
							{#each data.licenses as l (l.id)}
								<tr class="hover">
									<td>
										{l.name}
										<div class="text-xs opacity-60">{l.publisher || '—'} · {l.kind}</div>
									</td>
									<td>
										{l.used_seats}/{l.seats}
										{#if l.seats > 0 && l.used_seats >= l.seats}
											<span class="badge badge-warning badge-xs ml-1">full</span>
										{/if}
									</td>
									<td class="text-xs">{dateOnly(l.expiry_date)}</td>
									<td class="text-right">{money(l.cost)}</td>
								</tr>
							{:else}
								<tr><td colspan="4" class="opacity-60">No licenses recorded.</td></tr>
							{/each}
						</tbody>
					</table>
				</div>
			</section>
		</div>
	{/if}
{/if}
