<script lang="ts">
	import { confirmState } from '../confirm.svelte';

	let dialog = $state<HTMLDialogElement>();
	let reason = $state('');
	let showError = $state(false);

	const req = $derived(confirmState.current);
	const tone = $derived(req?.tone ?? 'primary');
	const BTN = { danger: 'btn-error', warning: 'btn-warning', primary: 'btn-primary' } as const;

	// Open/close the native dialog as requests come and go.
	$effect(() => {
		if (!dialog) return;
		if (req) {
			reason = '';
			showError = false;
			if (!dialog.open) dialog.showModal();
		} else if (dialog.open) {
			dialog.close();
		}
	});

	function finish(confirmed: boolean) {
		const r = confirmState.current;
		if (!r) return;
		if (confirmed && r.requireReason && reason.trim() === '') {
			showError = true;
			return;
		}
		confirmState.current = null;
		r.resolve(confirmed ? { confirmed, reason: r.requireReason ? reason.trim() : undefined } : { confirmed });
	}

	// Esc / backdrop close arrive as the native cancel/close events.
	function onCancel(e: Event) {
		e.preventDefault();
		finish(false);
	}
</script>

<dialog
	bind:this={dialog}
	class="modal"
	aria-labelledby="qt-confirm-title"
	aria-describedby="qt-confirm-desc"
	oncancel={onCancel}
>
	{#if req}
		<form
			class="modal-box"
			method="dialog"
			onsubmit={(e) => {
				e.preventDefault();
				finish(true);
			}}
		>
			<h3 id="qt-confirm-title" class="text-lg font-semibold">{req.title}</h3>
			{#if req.description}
				<p id="qt-confirm-desc" class="text-muted mt-2 text-sm">{req.description}</p>
			{/if}
			{#if req.requireReason}
				<label class="mt-4 block text-sm">
					<span class="mb-1 block font-medium">{req.reasonLabel ?? 'Reason'}</span>
					<textarea
						class="textarea textarea-bordered w-full {showError ? 'textarea-error' : ''}"
						rows="3"
						required
						aria-invalid={showError}
						bind:value={reason}
					></textarea>
					{#if showError}
						<span class="text-error mt-1 block text-xs" role="alert">A reason is required.</span>
					{/if}
				</label>
			{/if}
			<div class="modal-action">
				<button type="button" class="btn btn-ghost" onclick={() => finish(false)}>
					{req.cancelLabel ?? 'Cancel'}
				</button>
				<button type="submit" class="btn {BTN[tone]}">{req.confirmLabel ?? 'Confirm'}</button>
			</div>
		</form>
		<button
			type="button"
			class="modal-backdrop"
			aria-label="Close dialog"
			tabindex="-1"
			onclick={() => finish(false)}
		></button>
	{/if}
</dialog>
