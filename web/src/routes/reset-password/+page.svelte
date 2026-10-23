<script lang="ts">
	import { enhance } from '$app/forms';
	import { enhanceForm } from '#lib/enhance';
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
		ok?: string;
		token?: string;
		email?: string;
	};
	const form = $derived(actionForm as FormResult | null | undefined);
	let requesting = $state(false);
	let confirming = $state(false);
	const requestEnhance = enhanceForm({
		reset: false,
		idempotency: false,
		onPending: (pending) => {
			requesting = pending;
		}
	});
	const confirmEnhance = enhanceForm({
		reset: false,
		idempotency: false,
		onPending: (pending) => {
			confirming = pending;
		}
	});
	let manualToken = $state(false);
	let password = $state('');
	let confirm = $state('');

	const updated = $derived(form?.ok?.startsWith('Password updated') === true);
	const showSetPassword = $derived(
		!updated && (Boolean(data.token) || manualToken || Boolean(form?.token))
	);
	const mismatch = $derived(confirm.length > 0 && password !== confirm);
	const strength = $derived(passwordStrength(password));

	function passwordStrength(value: string): { score: number; label: string } {
		if (!value) return { score: 0, label: '' };
		let score = 0;
		if (value.length >= 10) score++;
		if (value.length >= 14) score++;
		if (/[a-z]/.test(value) && /[A-Z]/.test(value)) score++;
		if (/\d/.test(value)) score++;
		if (/[^A-Za-z0-9]/.test(value)) score++;
		if (value.length < 10) return { score: 1, label: 'At least 10 characters' };
		const labels = ['Weak', 'Weak', 'Fair', 'Good', 'Strong'];
		return { score, label: labels[Math.min(score, 4)] };
	}
</script>

<svelte:head>
	<title>Reset password — quikticket</title>
</svelte:head>

<div class="mx-auto max-w-md">
	<div class="mb-6 text-center">
		<h1 class="text-3xl font-semibold tracking-tight">
			<span class="text-primary">quik</span>ticket
		</h1>
		<p class="mt-1 text-sm text-base-content/70">Reset a password.</p>
	</div>

	{#if !data.passwordReset}
		<div class="alert alert-warning text-sm">Password reset is turned off for this deployment.</div>
	{:else}
		{#if form?.error}
			<div class="alert alert-error alert-soft mb-4 text-sm"><span>{form.error}</span></div>
		{/if}
		{#if form?.ok}
			<div class="alert alert-success alert-soft mb-4 text-sm">
				<span>{form.ok}</span>
				{#if updated}
					<a class="link" href="/login">Sign in</a>
				{/if}
			</div>
		{/if}

		{#if !updated && showSetPassword}
			<div class="card border border-base-300/80 bg-base-100 shadow-sm">
				<div class="card-body">
					<h2 class="card-title text-base">Choose a new password</h2>
					<form method="POST" action="?/confirm" class="grid gap-3" use:enhance={confirmEnhance}>
						<label class="flex flex-col gap-1">
							<span class="text-sm opacity-80">Reset token</span>
							<input class="input" name="token" required value={form?.token || data.token} />
						</label>
						<label class="flex flex-col gap-1">
							<span class="text-sm opacity-80">New password</span>
							<input
								class="input"
								type="password"
								name="password"
								autocomplete="new-password"
								minlength="10"
								required
								bind:value={password}
							/>
						</label>
						{#if strength.label}
							<div class="flex items-center gap-2">
								<progress class="progress progress-primary w-full" value={strength.score} max="5"></progress>
								<span class="text-xs whitespace-nowrap opacity-70">{strength.label}</span>
							</div>
						{/if}
						<label class="flex flex-col gap-1">
							<span class="text-sm opacity-80">Confirm new password</span>
							<input
								class="input"
								type="password"
								name="confirm"
								autocomplete="new-password"
								minlength="10"
								required
								bind:value={confirm}
							/>
						</label>
						{#if confirm.length > 0}
							<p class="text-xs {mismatch ? 'text-error' : 'text-success'}">
								{mismatch ? 'Passwords do not match' : 'Passwords match'}
							</p>
						{/if}
						<button class="btn btn-primary" disabled={confirming || mismatch} type="submit">
							{#if confirming}
								<span class="loading loading-spinner loading-sm"></span>
							{/if}
							Update password
						</button>
					</form>
					{#if data.token}
						<a class="link text-sm" href="/reset-password">Request a reset link instead</a>
					{:else}
						<button class="link text-left text-sm" type="button" onclick={() => (manualToken = false)}>
							Request a reset link instead
						</button>
					{/if}
				</div>
			</div>
		{:else if !updated}
			<div class="card border border-base-300/80 bg-base-100 shadow-sm">
				<div class="card-body">
					<h2 class="card-title text-base">Request a reset link</h2>
					<form method="POST" action="?/request" class="grid gap-3" use:enhance={requestEnhance}>
						<label class="flex flex-col gap-1">
							<span class="text-sm opacity-80">Email</span>
							<input class="input" type="email" name="email" autocomplete="username" required value={form?.email ?? ''} />
						</label>
						<button class="btn btn-outline" disabled={requesting} type="submit">
							{#if requesting}
								<span class="loading loading-spinner loading-sm"></span>
							{/if}
							Send reset link
						</button>
					</form>
					<button class="link text-left text-sm" type="button" onclick={() => (manualToken = true)}>
						Already have a token? Enter it manually
					</button>
				</div>
			</div>
		{/if}
	{/if}
</div>
