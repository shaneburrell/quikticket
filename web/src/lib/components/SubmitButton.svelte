<script lang="ts">
	import type { Snippet } from 'svelte';

	interface Props {
		/** Force the pending state (otherwise it follows the parent form). */
		loading?: boolean;
		disabled?: boolean;
		/** Extra daisyUI classes, e.g. "btn-primary btn-sm". */
		class?: string;
		/** Text announced/shown while pending. Defaults to the normal label. */
		pendingLabel?: string;
		type?: 'submit' | 'button';
		formaction?: string;
		children?: Snippet;
	}

	let {
		loading = false,
		disabled = false,
		class: cls = 'btn-primary',
		pendingLabel,
		type = 'submit',
		formaction,
		children
	}: Props = $props();

	let formPending = $state(false);
	const busy = $derived(loading || formPending);

	// enhanceForm marks the form `aria-busy` while a submit is in flight.
	function watchForm(node: HTMLButtonElement) {
		const form = node.form ?? node.closest('form');
		if (!form) return;
		const sync = () => (formPending = form.getAttribute('aria-busy') === 'true');
		sync();
		const mo = new MutationObserver(sync);
		mo.observe(form, { attributes: true, attributeFilter: ['aria-busy'] });
		return { destroy: () => mo.disconnect() };
	}
</script>

<button
	use:watchForm
	{type}
	{formaction}
	class="btn {cls}"
	disabled={disabled || busy}
	aria-busy={busy}
>
	{#if busy}
		<span class="loading loading-spinner loading-xs" aria-hidden="true"></span>
	{/if}
	{#if busy && pendingLabel}
		{pendingLabel}
	{:else}
		{@render children?.()}
	{/if}
</button>
