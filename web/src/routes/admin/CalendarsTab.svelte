<script lang="ts">
	import type { PageData } from './$types';

	interface Props {
		calendars: PageData['calendars'];
	}
	let { calendars }: Props = $props();

	const DAYS = ['mon', 'tue', 'wed', 'thu', 'fri', 'sat', 'sun'];
</script>

<div class="mb-3 flex flex-wrap items-center justify-between gap-2">
	<p class="text-xs opacity-70">
		Business-hours calendars govern SLA clocks across all queues and ticket policies.
	</p>
	<a class="btn btn-sm btn-primary" href="/sla#sla-config-heading">
		Edit Calendars &amp; SLA Policies →
	</a>
</div>
<div class="grid gap-3 md:grid-cols-2">
	{#each calendars as c (c.id)}
		<div class="card bg-base-100 shadow-sm p-4">
			<div class="flex items-center gap-2">
				<h3 class="font-semibold">{c.name}</h3>
				<span class="badge badge-ghost badge-sm">{c.timezone}</span>
				{#if !c.is_active}<span class="badge badge-error badge-sm">inactive</span>{/if}
			</div>
			<p class="text-xs opacity-60 mt-1">{c.description}</p>
			<div class="flex flex-wrap gap-1 mt-2">
				{#each DAYS as d (d)}
					<span class="badge badge-outline badge-xs">
						{d} {c.hours[d]?.length ? c.hours[d].map((h) => `${h.start}–${h.end}`).join(', ') : 'closed'}
					</span>
				{/each}
			</div>
		</div>
	{:else}
		<p class="opacity-60">No calendars, or the SLA service is unreachable.</p>
	{/each}
</div>
