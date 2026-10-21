<script lang="ts">
	import Icon from './Icon.svelte';
	import { toast, toasts } from '../toasts.svelte';

	const ALERT: Record<string, string> = {
		success: 'alert-success',
		error: 'alert-error',
		info: 'alert-info'
	};
	const ICON = { success: 'check', error: 'alert-triangle', info: 'info' } as const;
</script>

<div
	class="pointer-events-none fixed right-4 bottom-4 z-[100] flex w-[min(24rem,calc(100vw-2rem))] flex-col gap-2"
	aria-live="polite"
	aria-atomic="false"
>
	{#each toasts as t (t.id)}
		<div
			class="alert {ALERT[t.kind]} pointer-events-auto items-start gap-2 py-2 text-sm shadow-lg"
			role={t.kind === 'error' ? 'alert' : 'status'}
		>
			<Icon name={ICON[t.kind]} class="mt-0.5 size-4 shrink-0" />
			<div class="min-w-0 flex-1">
				<p class="break-words">{t.message}</p>
				{#if t.requestId}
					<span class="badge badge-ghost badge-xs mt-1 font-mono" title="Request ID">
						req {t.requestId}
					</span>
				{/if}
			</div>
			<button
				type="button"
				class="btn btn-ghost btn-xs btn-square shrink-0"
				aria-label="Dismiss notification"
				onclick={() => toast.dismiss(t.id)}
			>
				<Icon name="x" class="size-3.5" />
			</button>
		</div>
	{/each}
</div>
