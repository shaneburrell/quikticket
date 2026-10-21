// Toast store (Svelte 5 runes). Mount <Toaster /> once in +layout.svelte.
// Import from client code only: timers are skipped during SSR.

export type ToastKind = 'success' | 'error' | 'info';

export interface Toast {
	id: number;
	kind: ToastKind;
	message: string;
	requestId?: string;
	duration: number;
}

export interface ToastOptions {
	/** Server request id, shown as a badge so users can quote it to support. */
	requestId?: string;
	/** Milliseconds before auto-dismiss; 0 keeps it until dismissed. */
	duration?: number;
}

const DEFAULT_DURATION: Record<ToastKind, number> = {
	success: 4000,
	info: 5000,
	error: 8000
};

const MAX_VISIBLE = 5;

/** Reactive list; read it inside components/effects. */
export const toasts = $state<Toast[]>([]);

const timers = new Map<number, ReturnType<typeof setTimeout>>();
let nextId = 1;

function push(kind: ToastKind, message: string, opts: ToastOptions = {}): number {
	const id = nextId++;
	const duration = opts.duration ?? DEFAULT_DURATION[kind];
	toasts.push({ id, kind, message, requestId: opts.requestId, duration });
	while (toasts.length > MAX_VISIBLE) {
		dismiss(toasts[0].id);
	}
	if (duration > 0 && typeof window !== 'undefined') {
		timers.set(
			id,
			setTimeout(() => dismiss(id), duration)
		);
	}
	return id;
}

function dismiss(id: number): void {
	const timer = timers.get(id);
	if (timer) {
		clearTimeout(timer);
		timers.delete(id);
	}
	const i = toasts.findIndex((t) => t.id === id);
	if (i >= 0) toasts.splice(i, 1);
}

export const toast = {
	success: (message: string, opts?: ToastOptions) => push('success', message, opts),
	error: (message: string, opts?: ToastOptions) => push('error', message, opts),
	info: (message: string, opts?: ToastOptions) => push('info', message, opts),
	dismiss
};
