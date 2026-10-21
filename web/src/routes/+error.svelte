<script lang="ts">
	import { page } from '$app/state';

	let copied = $state(false);

	function errorTitle(status: number): string {
		switch (status) {
			case 401:
				return 'Sign-in Required';
			case 403:
				return 'Access Denied';
			case 404:
				return 'Page Not Found';
			case 409:
			case 412:
				return 'Version Conflict';
			case 502:
				return 'Backend API Unavailable';
			default:
				return 'Unexpected Error';
		}
	}

	function fallbackMessage(status: number): string {
		if (status === 401) return 'Sign in to continue.';
		if (status === 403) return 'Your account does not have access to this page.';
		if (status === 404) return 'The page you requested could not be found.';
		if (status === 409 || status === 412) return 'This record changed. Reload it before trying again.';
		if (status === 502) return 'Quikticket could not reach the backend API. Try again in a moment.';
		return 'Something went wrong while loading this page.';
	}

	const title = $derived(errorTitle(page.status));
	const message = $derived(page.error?.message || fallbackMessage(page.status));
	const code = $derived(page.error?.code);
	const requestId = $derived(page.error?.requestId);
	const showSignIn = $derived(page.status === 401 || page.status === 403);

	async function copyRequestId(): Promise<void> {
		if (!requestId) return;
		try {
			await navigator.clipboard.writeText(requestId);
			copied = true;
			window.setTimeout(() => (copied = false), 1800);
		} catch {
			copied = false;
		}
	}
</script>

<svelte:head>
	<title>{page.status} {title} · quikticket</title>
</svelte:head>

<section class="mx-auto flex min-h-[60vh] max-w-2xl items-center justify-center px-4 py-12" aria-labelledby="error-title">
	<div class="card w-full border border-base-300 bg-base-100 shadow-sm">
		<div class="card-body gap-5 p-6 sm:p-10">
			<div>
				<span class="badge badge-outline font-mono" aria-label={`HTTP status ${page.status}`}>{page.status}</span>
				<h1 id="error-title" class="mt-4 text-3xl font-bold tracking-tight text-base-content">{title}</h1>
				<p class="mt-3 max-w-prose text-base leading-7 text-base-content/70">{message}</p>
			</div>

			{#if code || requestId}
				<div class="flex w-fit max-w-full flex-wrap items-center gap-2 rounded-box bg-base-200 px-3 py-2 font-mono text-xs text-base-content/60">
					{#if code}<span>code={code}</span>{/if}
					{#if requestId}
						<span class="break-all">request_id={requestId}</span>
						<button
							type="button"
							class="btn btn-ghost btn-xs"
							onclick={copyRequestId}
							aria-label="Copy request ID"
							title="Copy request ID"
						>
							{copied ? 'Copied' : 'Copy'}
						</button>
						<span class="sr-only" aria-live="polite">{copied ? 'Request ID copied.' : ''}</span>
					{/if}
				</div>
			{/if}

			<div class="card-actions flex-wrap">
				<button type="button" class="btn btn-primary" onclick={() => history.back()}>Go back</button>
				<a class="btn btn-ghost" href="/">Overview</a>
				{#if showSignIn}<a class="btn btn-ghost" href="/login">Sign in</a>{/if}
			</div>
		</div>
	</div>
</section>
