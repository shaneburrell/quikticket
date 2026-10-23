<script lang="ts">
	import { enhance } from '$app/forms';
	import { enhanceForm } from '#lib/enhance';
	import { publicApi } from '#lib/public-env';
	import type { ActionData, PageData } from './$types';

	interface Props {
		data: PageData;
		form?: ActionData;
	}

	let { data, form: actionForm }: Props = $props();

	/** actionFail types its extra values loosely, so name the fields this page reads back. */
	type FormResult = {
		error?: string;
		code?: string;
		requestId?: string;
		email?: string;
		tenant?: string;
		next?: string;
		mfa?: boolean;
	};
	const form = $derived(actionForm as FormResult | null | undefined);
	let submitting = $state(false);
	const stepUp = $derived(form?.mfa === true);
	const submit = enhanceForm({
		reset: false,
		idempotency: false,
		onPending: (pending) => {
			submitting = pending;
		}
	});
</script>

<svelte:head>
	<title>Sign in — quikticket</title>
</svelte:head>

<div class="mx-auto max-w-md">
	<div class="mb-6 text-center">
		<h1 class="text-3xl font-semibold tracking-tight">
			<span class="text-primary">quik</span>ticket
		</h1>
		<p class="mt-1 text-sm text-base-content/70">Sign in to the ITSM workspace.</p>
	</div>

	<div class="card border border-base-300/80 bg-base-100 shadow-sm">
		<div class="card-body">
			{#if data.flags?.oidc}
				<a href={publicApi(data.publicApiUrl, '/api/v1/auth/oidc/start')} class="btn btn-outline w-full gap-2">Sign in with SSO</a>
				<div class="divider text-xs text-base-content/60">or continue with password</div>
			{/if}

			<form method="POST" action="?/login" class="grid gap-4" use:enhance={submit}>
				<input type="hidden" name="next" value={form?.next ?? data.next ?? ''} />

				<div class="sr-only" aria-live="polite">
					{#if stepUp}Authenticator code required. Enter the 6-digit code from your authenticator app. Your email is still filled in.{/if}
				</div>

				{#if form?.error}
					<div class="alert alert-error alert-soft text-sm">
						<span>{form.error}</span>
					</div>
				{/if}

				<label class="flex w-full flex-col gap-1">
					<span class="text-sm opacity-80">Email</span>
					<input
						class="input"
						type="email"
						name="email"
						autocomplete="username"
						required
						value={form?.email ?? ''}
					/>
				</label>

				<label class="flex w-full flex-col gap-1">
					<span class="text-sm opacity-80">Password</span>
					<input class="input" type="password" name="password" autocomplete="current-password" required />
				</label>

				{#if data.passwordReset}
					<a class="link text-sm" href="/reset-password">Forgot password</a>
				{/if}

				{#if stepUp}
					<label class="flex w-full flex-col gap-1 rounded-box border border-primary/40 bg-primary/5 p-3">
						<span class="text-sm font-medium">Authenticator code</span>
						<span class="text-xs opacity-70">Enter the 6-digit code from your authenticator app. Your email is still filled in.</span>
						<!-- The step-up only appears after the password was accepted, so focus belongs on the code. -->
						<!-- svelte-ignore a11y_autofocus -->
						<input
							class="input input-lg border-primary text-center font-mono tracking-[0.4em]"
							type="text"
							name="totp_code"
							inputmode="numeric"
							autocomplete="one-time-code"
							placeholder="000000"
							maxlength="6"
							pattern={'[0-9]{6}'}
							required
							autofocus
						/>
					</label>
				{:else if data.mfaEnabled}
					<details class="text-sm">
						<summary class="cursor-pointer text-sm text-base-content/70">Have an authenticator code?</summary>
						<label class="mt-2 flex w-full flex-col gap-1">
							<span class="text-sm opacity-80">Authenticator code</span>
							<input
								class="input"
								type="text"
								name="totp_code"
								inputmode="numeric"
								autocomplete="one-time-code"
								placeholder="6-digit code"
								maxlength="6"
							/>
						</label>
					</details>
				{/if}

				<label class="flex w-full flex-col gap-1">
					<span class="text-sm opacity-80">
						Tenant
						<span class="opacity-60">(optional with one workspace)</span>
					</span>
					<input class="input" type="text" name="tenant" placeholder="demo" value={form?.tenant ?? ''} />
				</label>

				<button class="btn btn-primary" disabled={submitting} type="submit">
					{#if submitting}
						<span class="loading loading-spinner loading-sm"></span>
					{/if}
					Sign in
				</button>
			</form>
		</div>
	</div>

	<details class="mt-4 text-sm text-base-content/70">
		<summary class="cursor-pointer text-xs">Local demo accounts</summary>
		<div class="mt-2 grid gap-1 text-xs">
			<div><span class="badge badge-outline badge-xs">admin</span> admin@demo.local</div>
			<div><span class="badge badge-outline badge-xs">agent</span> agent@demo.local</div>
			<div><span class="badge badge-outline badge-xs">requester</span> requester@demo.local</div>
			<p class="mt-2">Local compose passwords come from <span class="font-mono">.env</span>.</p>
		</div>
	</details>
</div>
