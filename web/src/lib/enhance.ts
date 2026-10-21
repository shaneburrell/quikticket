// enhanceForm wraps SvelteKit's form enhancement with the behavior every
// form in the app wants: pending state, toast feedback, a stable
// idempotency key across retries, and never wiping what the user typed
// when the server rejects it.
//
//   <form method="post" action="?/save" use:enhance={enhanceForm({ successMessage: 'Saved' })}>
//
// While a submit is in flight the form carries `aria-busy="true"` and
// `data-pending`; <SubmitButton /> keys off that.

import { applyAction, type SubmitFunction } from '$app/forms';
import { toast } from './toasts.svelte';

export interface EnhanceFormOptions {
	/** Toast shown on success. Without it, success toasts need `data.ok`. */
	successMessage?: string;
	/** Fallback toast text for a failure/error with no message. */
	errorMessage?: string;
	/** Callback with the in-flight state (e.g. to drive a local `pending`). */
	onPending?: (pending: boolean) => void;
	/** Called after a successful result, before the page is invalidated. */
	onSuccess?: (data: Record<string, unknown> | undefined) => void | Promise<void>;
	/** Called after a successful update(), once the page URL has settled. */
	afterUpdate?: () => void | Promise<void>;
	/** Reset the form after success. Default true. Never reset on failure. */
	reset?: boolean;
	/** Refresh load() data after success. Default true. */
	invalidate?: boolean;
	/**
	 * Add an `idempotency_key` field to the POST so the server can dedupe a
	 * double-click or retry. The key is stable until the submit succeeds.
	 * Default true.
	 */
	idempotency?: boolean;
}

function newKey(): string {
	return typeof crypto !== 'undefined' && 'randomUUID' in crypto
		? crypto.randomUUID()
		: `${Date.now().toString(36)}-${Math.random().toString(36).slice(2)}`;
}

function str(v: unknown): string | undefined {
	return typeof v === 'string' && v.trim() !== '' ? v : undefined;
}

export function enhanceForm(opts: EnhanceFormOptions = {}): SubmitFunction {
	const { idempotency = true, reset = true, invalidate = true } = opts;
	let key = newKey();
	let inflight = false;

	return ({ formData, formElement, cancel }) => {
		// Double-submit guard: the button is disabled, but Enter can still fire.
		if (inflight) {
			cancel();
			return;
		}
		inflight = true;
		const setPending = (p: boolean) => {
			if (p) {
				formElement.setAttribute('aria-busy', 'true');
				formElement.dataset.pending = '';
			} else {
				formElement.removeAttribute('aria-busy');
				delete formElement.dataset.pending;
			}
			opts.onPending?.(p);
		};
		setPending(true);
		if (idempotency && !formData.has('idempotency_key')) {
			formData.set('idempotency_key', key);
		}

		return async ({ result, update }) => {
			try {
				if (result.type === 'success') {
					const data = result.data as Record<string, unknown> | undefined;
					const failedInBody = str(data?.error);
					if (failedInBody) {
						// 200 with an error body: treat as a validation failure.
						toast.error(failedInBody, { requestId: str(data?.requestId) });
						await update({ reset: false });
						return;
					}
					key = newKey();
					const message = opts.successMessage ?? (data?.ok ? (str(data?.message) ?? 'Saved') : undefined);
					if (message) toast.success(message, { requestId: str(data?.requestId) });
					await opts.onSuccess?.(data);
					await update({ reset, invalidateAll: invalidate });
					await opts.afterUpdate?.();
				} else if (result.type === 'failure') {
					// Keep the user's input: reset: false.
					const data = result.data as Record<string, unknown> | undefined;
					toast.error(str(data?.error) ?? str(data?.message) ?? opts.errorMessage ?? 'Could not save your changes.', {
						requestId: str(data?.requestId)
					});
					await update({ reset: false });
				} else if (result.type === 'error') {
					toast.error(str(result.error?.message) ?? opts.errorMessage ?? 'Something went wrong. Please try again.');
					await applyAction(result);
				} else {
					// redirect
					await update();
				}
			} finally {
				inflight = false;
				setPending(false);
			}
		};
	};
}
