// Programmatic confirmation. Mount <ConfirmDialog /> once in +layout.svelte,
// then `await confirmAction({...})` from any event handler.

export type ConfirmTone = 'danger' | 'warning' | 'primary';

export interface ConfirmOptions {
	title: string;
	description?: string;
	confirmLabel?: string;
	cancelLabel?: string;
	tone?: ConfirmTone;
	/** Show a required reason textarea; the trimmed text is returned. */
	requireReason?: boolean;
	reasonLabel?: string;
}

export interface ConfirmResult {
	confirmed: boolean;
	reason?: string;
}

export interface ConfirmRequest extends ConfirmOptions {
	resolve: (r: ConfirmResult) => void;
}

/** The pending request (null when closed). Read by <ConfirmDialog />. */
export const confirmState = $state<{ current: ConfirmRequest | null }>({ current: null });

export function confirmAction(opts: ConfirmOptions): Promise<ConfirmResult> {
	// A second request while one is open cancels the first.
	confirmState.current?.resolve({ confirmed: false });
	return new Promise<ConfirmResult>((resolve) => {
		confirmState.current = { ...opts, resolve };
	});
}
