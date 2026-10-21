<script lang="ts">
	import type { Snippet } from 'svelte';
	import Icon from './Icon.svelte';

	interface Crumb {
		label: string;
		href?: string;
	}

	interface Props {
		title: string;
		description?: string;
		actions?: Snippet;
		tabs?: Snippet;
		breadcrumbs?: Crumb[];
		backHref?: string;
		backLabel?: string;
		badge?: Snippet;
	}

	let {
		title,
		description = '',
		actions,
		tabs,
		breadcrumbs,
		backHref,
		backLabel = 'Back',
		badge
	}: Props = $props();
</script>

<header class="mb-6 flex flex-col gap-3">
	{#if breadcrumbs?.length}
		<nav aria-label="Breadcrumb" class="text-muted text-xs">
			<ol class="flex flex-wrap items-center gap-1">
				{#each breadcrumbs as crumb, i (i)}
					<li class="flex items-center gap-1">
						{#if i > 0}
							<Icon name="chevron" class="size-3 opacity-60" />
						{/if}
						{#if crumb.href && i < breadcrumbs.length - 1}
							<a class="link link-hover" href={crumb.href}>{crumb.label}</a>
						{:else}
							<span aria-current={i === breadcrumbs.length - 1 ? 'page' : undefined}>{crumb.label}</span>
						{/if}
					</li>
				{/each}
			</ol>
		</nav>
	{/if}
	{#if backHref}
		<a class="link link-hover text-muted inline-flex items-center gap-1 text-sm" href={backHref}>
			<Icon name="arrow-left" class="size-3.5" />
			{backLabel}
		</a>
	{/if}
	<div class="flex flex-col gap-3 sm:flex-row sm:items-end sm:justify-between">
		<div class="min-w-0">
			<div class="flex flex-wrap items-center gap-2">
				<h1 class="text-2xl font-semibold tracking-tight text-base-content">{title}</h1>
				{#if badge}
					{@render badge()}
				{/if}
			</div>
			{#if description}
				<p class="mt-1 text-sm text-base-content/70">{description}</p>
			{/if}
		</div>
		{#if actions}
			<div class="flex shrink-0 flex-wrap items-center gap-2">
				{@render actions()}
			</div>
		{/if}
	</div>
	{#if tabs}
		<div class="w-full">
			{@render tabs()}
		</div>
	{/if}
</header>
