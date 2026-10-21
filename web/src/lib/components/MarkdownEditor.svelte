<script lang="ts">
	import Markdown from './Markdown.svelte';

	interface Props {
		name: string;
		value?: string;
		placeholder?: string;
		rows?: number;
		required?: boolean;
		label?: string;
		id?: string;
		disabled?: boolean;
		class?: string;
	}

	let {
		name,
		value = $bindable(''),
		placeholder = '',
		rows = 6,
		required = false,
		label,
		id,
		disabled = false,
		class: cls = ''
	}: Props = $props();

	const uid = $props.id();
	const fieldId = $derived(id ?? `md-${uid}`);
	let tab = $state<'write' | 'preview'>('write');
</script>

<div class="w-full {cls}">
	{#if label}
		<label class="mb-1 block text-sm font-medium" for={fieldId}>
			{label}{#if required}<span class="text-error" aria-hidden="true"> *</span>{/if}
		</label>
	{/if}
	<div role="tablist" class="tabs tabs-border tabs-sm mb-2">
		<button
			type="button"
			role="tab"
			class="tab {tab === 'write' ? 'tab-active' : ''}"
			aria-selected={tab === 'write'}
			onclick={() => (tab = 'write')}>Write</button
		>
		<button
			type="button"
			role="tab"
			class="tab {tab === 'preview' ? 'tab-active' : ''}"
			aria-selected={tab === 'preview'}
			onclick={() => (tab = 'preview')}>Preview</button
		>
	</div>
	<!-- The textarea stays mounted (hidden) in preview so the field still
	     posts and keeps its required validation. -->
	<textarea
		id={fieldId}
		{name}
		{rows}
		{placeholder}
		{required}
		{disabled}
		class="textarea textarea-bordered w-full font-mono text-sm {tab === 'preview' ? 'hidden' : ''}"
		bind:value
	></textarea>
	{#if tab === 'preview'}
		<div class="surface-subtle min-h-24 p-3" role="tabpanel" aria-label="Preview">
			{#if value.trim()}
				<Markdown source={value} />
			{:else}
				<p class="text-muted text-sm">Nothing to preview.</p>
			{/if}
		</div>
	{/if}
	<p class="text-muted mt-1 text-xs">Markdown supported: **bold**, *italic*, `code`, lists, links.</p>
</div>
