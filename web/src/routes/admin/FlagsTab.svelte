<script lang="ts">
	import { enhance } from '$app/forms';
	import { enhanceForm } from '#lib/enhance';
	import type { PageData } from './$types';

	interface Props {
		features: PageData['features'];
		note?: string;
		error?: string;
	}
	let { features, note, error }: Props = $props();
</script>

{#if error}
	<div class="alert alert-error alert-soft text-sm mb-3"><span>{error}</span></div>
{:else if note}
	<div class="alert alert-success alert-soft text-sm mb-3"><span>{note}</span></div>
{/if}
<p class="text-xs opacity-60 mb-3 max-w-3xl">
	What can be toggled is decided in code (one reviewable diff per flag, same doctrine as the role
	matrix); a tenant storing no override simply runs the defaults. Every flag here gates something
	real — flipping one changes what the services answer, over REST, MCP and the web alike.
</p>
<div class="grid gap-3 md:grid-cols-2">
	{#each features as flag (flag.key)}
		<div class="card bg-base-100 shadow-sm p-4">
			<div class="flex items-start justify-between gap-2">
				<h3 class="font-semibold font-mono text-sm">{flag.key}</h3>
				<span class="badge {flag.enabled ? 'badge-success' : 'badge-neutral'} badge-outline">
					{flag.enabled ? 'on' : 'off'}
				</span>
			</div>
			<p class="text-xs opacity-70 mt-1">{flag.description}</p>
			<p class="text-xs opacity-50 mt-1">
				default {flag.default ? 'on' : 'off'}{flag.overridden ? ' · overridden for this tenant' : ''}
			</p>
			<form method="POST" action="?tab=flags&/setFlag" use:enhance={enhanceForm()} class="flex flex-wrap items-center gap-2 mt-3">
				<input type="hidden" name="key" value={flag.key} />
				<select class="select select-sm w-24" name="enabled">
					<option value="true" selected={flag.enabled}>on</option>
					<option value="false" selected={!flag.enabled}>off</option>
				</select>
				<input class="input input-sm flex-1 min-w-40" name="note" aria-label="why this change (optional)" placeholder="why (optional)" maxlength="200" />
				<button class="btn btn-sm btn-primary">Save</button>
			</form>
		</div>
	{:else}
		<p class="opacity-60">The flag registry is empty — features are toggled in code.</p>
	{/each}
</div>
