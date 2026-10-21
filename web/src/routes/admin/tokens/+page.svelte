<script lang="ts">
	import { enhance, type SubmitFunction } from '$app/forms';
	import { enhanceForm } from '#lib/enhance';
	import PageHeader from '#lib/components/PageHeader.svelte';
	import { confirmAction } from '#lib/confirm.svelte';
	import type { ActionData, PageData } from './$types';

	interface Props {
		data: PageData;
		form?: ActionData;
	}

	let { data, form }: Props = $props();

	// PUBLIC_API_URL points at the API origin (:8090 in Docker Compose); the web origin is only the fallback.
	const apiBase = $derived(
		data.publicApiBase || (typeof window !== 'undefined' ? window.location.origin : '')
	);
	const mcpURL = $derived(`${apiBase}/mcp`);
	let copied = $state(false);

	function confirmRevoke(name: string, prefix: string): SubmitFunction {
		const submit = enhanceForm({ successMessage: 'Token revoked.' });
		return async (input) => {
			const res = await confirmAction({
				title: `Revoke token “${name}”?`,
				description: `Any scripts or MCP clients authenticating with prefix ${prefix}… will immediately lose access.`,
				confirmLabel: 'Revoke token',
				tone: 'danger'
			});
			if (!res.confirmed) {
				input.cancel();
				return;
			}
			return submit(input);
		};
	}

	const commonScopes = [
		'tickets:read',
		'tickets:create',
		'tickets:update',
		'tickets:assign',
		'tickets:transition',
		'cmdb:read',
		'cmdb:write',
		'change:read',
		'change:approve',
		'kb:read',
		'kb:write',
		'report:read',
		'sla:read',
		'user:read',
		'token:manage'
	];

	const allScopes = $derived.by(() => {
		const set = new Set<string>();
		for (const r of data.roles ?? []) {
			for (const p of r.effective_permissions ?? []) {
				if (p && p !== '*') set.add(p);
			}
		}
		if (set.size === 0) {
			for (const s of commonScopes) set.add(s);
		}
		return [...set].sort();
	});

	let scopeFilter = $state('');
	let selectedScopes = $state<Set<string>>(new Set());

	const filteredGroups = $derived.by(() => {
		const q = scopeFilter.trim().toLowerCase();
		const groups = new Map<string, string[]>();
		for (const s of allScopes) {
			if (q && !s.toLowerCase().includes(q)) continue;
			const domain = s.includes(':') ? s.split(':')[0] : 'other';
			const arr = groups.get(domain) ?? [];
			arr.push(s);
			groups.set(domain, arr);
		}
		return [...groups.entries()];
	});

	function toggleScope(scope: string, checked: boolean) {
		const next = new Set(selectedScopes);
		if (checked) next.add(scope);
		else next.delete(scope);
		selectedScopes = next;
	}

	function selectAllRead() {
		const next = new Set(selectedScopes);
		for (const s of allScopes) {
			if (s.endsWith(':read') || s.includes(':read_')) {
				next.add(s);
			}
		}
		selectedScopes = next;
	}

	function clearScopes() {
		selectedScopes = new Set();
	}

	let expiryPreset = $state('720h');
	let customExpiry = $state('');
</script>

<svelte:head>
	<title>API tokens — quikticket</title>
</svelte:head>

<PageHeader
	title="API tokens"
	description="One credential for the REST API and the MCP endpoint. Scopes narrow what a token may do; with no scopes it inherits your role exactly."
>
	{#snippet actions()}
		<a class="btn btn-sm btn-ghost" href="/admin">← Back to Admin</a>
	{/snippet}
</PageHeader>

{#if form?.createdToken}
	<div class="alert alert-success alert-soft mb-6">
		<div class="min-w-0">
			<h3 class="font-bold">Token created — copy it now</h3>
			<p class="text-sm">
				<span class="font-mono break-all">{form.createdToken}</span>
			</p>
			<p class="text-sm opacity-80">
				quikticket stores only a hash, so this value cannot be shown again.
			</p>
			<div class="mt-2 flex flex-wrap items-center gap-2">
				<button
					class="btn btn-sm"
					onclick={async () => {
						await navigator.clipboard.writeText(form?.createdToken ?? '');
						copied = true;
						setTimeout(() => (copied = false), 2000);
					}}>{copied ? 'Copied' : 'Copy token'}</button
				>
			</div>
			{#if form?.mcpEndpoint}
				<p class="mt-2 text-xs opacity-80">
					Point MCP clients at <span class="font-mono">{form.mcpEndpoint}</span> with
					<span class="font-mono">Authorization: Bearer &lt;token&gt;</span>.
				</p>
			{/if}
		</div>
	</div>
{/if}

{#if form && 'formError' in form && typeof form.formError === 'string'}
	<div class="alert alert-error alert-soft mb-6">
		<span>{form.formError}</span>
	</div>
{/if}

{#if data.loadError}
	<div class="alert alert-warning mb-6">
		<span>Could not load tokens from the API: {data.loadError}</span>
	</div>
{/if}

<div class="grid gap-6 lg:grid-cols-3">
	<div class="card bg-base-100 shadow-sm lg:col-span-2">
		<div class="card-body">
			<div class="flex items-center justify-between">
				<h2 class="card-title">Active tokens</h2>
				<span class="badge badge-ghost">{data.tokens.length}</span>
			</div>
			<div class="overflow-x-auto">
				<table class="table table-sm">
					<thead>
						<tr>
							<th>Name</th>
							<th>Prefix</th>
							<th>Scopes</th>
							<th>Last used</th>
							<th>Expires</th>
							<th></th>
						</tr>
					</thead>
					<tbody>
						{#each data.tokens as t (t.id)}
							<tr class="hover">
								<td class="font-medium">{t.name}</td>
								<td><span class="font-mono text-xs">{t.prefix}…</span></td>
								<td>
									{#if t.scopes.length === 0}
										<span class="badge badge-ghost badge-sm">role default</span>
									{:else}
										<div class="flex flex-wrap gap-1">
											{#each t.scopes as s (s)}
												<span class="badge badge-outline badge-xs font-mono">{s}</span>
											{/each}
										</div>
									{/if}
								</td>
								<td class="text-xs">
									{t.last_used_at ? new Date(t.last_used_at).toLocaleString() : 'never'}
								</td>
								<td class="text-xs">
									{t.expires_at ? new Date(t.expires_at).toLocaleDateString() : 'never'}
								</td>
								<td>
									<form
										method="POST"
										action="?/revoke"
										use:enhance={confirmRevoke(t.name, t.prefix)}
									>
										<input type="hidden" name="id" value={t.id} />
										<button class="btn btn-error btn-soft btn-xs" type="submit">Revoke</button>
									</form>
								</td>
							</tr>
						{:else}
							<tr>
								<td colspan="6" class="opacity-70">
									No tokens yet. Create one to let an AI agent or script act as you.
								</td>
							</tr>
						{/each}
					</tbody>
				</table>
			</div>
		</div>
	</div>

	<div class="card bg-base-100 shadow-sm">
		<div class="card-body">
			<h2 class="card-title">New token</h2>
			<form
				method="POST"
				action="?/mint"
				class="grid gap-4"
				use:enhance={enhanceForm({
					onSuccess: () => {
						// The form resets on success; keep the scope badge and checkboxes in step.
						selectedScopes = new Set();
					}
				})}
			>
				<label class="flex w-full flex-col gap-1">
					<span class="text-sm opacity-80">Name</span>
					<input
						class="input input-bordered"
						name="name"
						placeholder="claude desktop"
						required
						value={form && 'name' in form && typeof form.name === 'string' ? form.name : ''}
					/>
				</label>

				<div class="flex w-full flex-col gap-1">
					<label class="text-sm opacity-80" for="token-expiry-preset">
						Expiry
					</label>
					{#if expiryPreset !== 'custom'}
						<select
							id="token-expiry-preset"
							name="expires_in"
							class="select select-bordered"
							bind:value={expiryPreset}
						>
							<option value="24h">24h (1 day)</option>
							<option value="168h">168h (7 days)</option>
							<option value="720h">720h (30 days)</option>
							<option value="2160h">2160h (90 days)</option>
							<option value="8760h">8760h (1 year)</option>
							<option value="">Never</option>
							<option value="custom">Custom…</option>
						</select>
					{:else}
						<div class="flex gap-2">
							<select
								id="token-expiry-preset"
								class="select select-bordered w-36"
								bind:value={expiryPreset}
							>
								<option value="24h">24h (1 day)</option>
								<option value="168h">168h (7 days)</option>
								<option value="720h">720h (30 days)</option>
								<option value="2160h">2160h (90 days)</option>
								<option value="8760h">8760h (1 year)</option>
								<option value="">Never</option>
								<option value="custom">Custom…</option>
							</select>
							<input
								class="input input-bordered flex-1 font-mono text-sm"
								name="expires_in"
								bind:value={customExpiry}
								placeholder="e.g. 48h or 360h"
							/>
						</div>
					{/if}
				</div>

				<fieldset class="flex flex-col gap-2">
					<div class="flex items-center justify-between gap-2">
						<legend class="text-sm opacity-80">
							Scopes
							{#if selectedScopes.size > 0}
								<span class="badge badge-xs badge-primary ml-1">{selectedScopes.size}</span>
							{:else}
								<span class="text-xs opacity-60">(empty = role default)</span>
							{/if}
						</legend>
						<div class="flex items-center gap-1">
							<button type="button" class="btn btn-ghost btn-xs" onclick={selectAllRead}>
								Select all read
							</button>
							{#if selectedScopes.size > 0}
								<button type="button" class="btn btn-ghost btn-xs" onclick={clearScopes}>
									Clear
								</button>
							{/if}
						</div>
					</div>

					<input
						type="search"
						placeholder="Filter scopes (e.g. tickets:, cmdb:)…"
						bind:value={scopeFilter}
						class="input input-xs input-bordered w-full"
					/>

					<!-- Hidden inputs for any selected scopes currently filtered out of view -->
					{#each [...selectedScopes] as s (s)}
						{#if scopeFilter.trim() && !s.toLowerCase().includes(scopeFilter.trim().toLowerCase())}
							<input type="hidden" name="scopes" value={s} />
						{/if}
					{/each}

					<div class="flex max-h-64 flex-col gap-3 overflow-y-auto rounded-box border border-base-300 p-2.5">
						{#each filteredGroups as [domain, scopes] (domain)}
							<div class="space-y-1">
								<div class="text-[11px] font-semibold uppercase tracking-wider opacity-60 font-mono">
									{domain}:*
								</div>
								<div class="grid gap-1 pl-1">
									{#each scopes as scope (scope)}
										<label class="flex cursor-pointer items-center gap-2 text-xs">
											<input
												type="checkbox"
												name="scopes"
												value={scope}
												checked={selectedScopes.has(scope)}
												onchange={(e) => toggleScope(scope, (e.currentTarget as HTMLInputElement).checked)}
												class="checkbox checkbox-xs"
											/>
											<span class="font-mono">{scope}</span>
										</label>
									{/each}
								</div>
							</div>
						{:else}
							<p class="text-xs opacity-60 py-2 text-center">No scopes match “{scopeFilter}”.</p>
						{/each}
					</div>
				</fieldset>

				<button class="btn btn-primary" type="submit">Create token</button>
			</form>

			<div class="divider text-xs">your roles</div>
			{#each data.roles as r (r.name)}
				<div class="text-xs">
					<span class="badge badge-sm {r.name === data.user.role ? 'badge-primary' : 'badge-ghost'}"
						>{r.name}</span
					>
					{#if r.name === data.user.role}
						<span class="opacity-70">your effective permissions</span>
						<div class="mt-1 flex flex-wrap gap-1">
							{#each r.effective_permissions as p (p)}
								<span class="badge badge-outline badge-xs font-mono">{p}</span>
							{/each}
						</div>
					{/if}
				</div>
			{/each}

			<div class="divider text-xs">connect an agent</div>
			<pre class="rounded-box bg-base-200 p-2 text-[10px] leading-tight whitespace-pre-wrap">{JSON.stringify(
				{
					mcpServers: {
						quikticket: {
							url: mcpURL,
							headers: { Authorization: 'Bearer <token>' }
						}
					}
				},
				null,
				1
			)}</pre>
		</div>
	</div>
</div>
