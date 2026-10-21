<script lang="ts">
	import type { PageData } from './$types';

	interface Props {
		roles: PageData['roles'];
		/** Every concrete permission any role holds, sorted. */
		perms: string[];
	}
	let { roles, perms }: Props = $props();

	const group = (p: string) => p.split(':')[0];
	function mark(eff: string[], p: string): string {
		if (eff.includes('*')) return '✱';
		return eff.includes(p) ? '✓' : '·';
	}
</script>

<div class="card bg-base-100 shadow-sm p-4 overflow-x-auto">
	<h3 class="font-semibold mb-2">Roles × permissions</h3>
	<p class="text-xs opacity-60 mb-3">
		✱ = wildcard (everything, including future permissions). This is the server-side truth,
		custom grants included — REST and MCP enforce exactly this table.
	</p>
	<table class="table table-xs">
		<thead>
			<tr>
				<th>permission</th>
				{#each roles as r (r.name)}
					<th title={r.description} class="text-center">{r.name}</th>
				{/each}
			</tr>
		</thead>
		<tbody>
			{#each perms as p, i (p)}
				<tr class={i > 0 && group(p) !== group(perms[i - 1]) ? 'border-t-2 border-base-300' : ''}>
					<td class="font-mono">{p}</td>
					{#each roles as r (r.name)}
						<td class="text-center {mark(r.effective_permissions, p) === '·' ? 'opacity-30' : ''}">
							{mark(r.effective_permissions, p)}
						</td>
					{/each}
				</tr>
			{/each}
		</tbody>
	</table>
</div>
