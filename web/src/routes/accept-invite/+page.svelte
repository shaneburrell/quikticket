<script lang="ts">
	import { page } from '$app/state';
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
		accountExists?: boolean;
		needsPassword?: boolean;
		wrongUser?: boolean;
	};
	const form = $derived(actionForm as FormResult | null | undefined);
	let submitting = $state(false);
	const submit = enhanceForm({
		reset: false,
		idempotency: false,
		onPending: (pending) => {
			submitting = pending;
		}
	});
	let password = $state('');
	let confirm = $state('');
	const token = $derived(page.url.searchParams.get('token') ?? '');
	const signedInEmail = $derived(data.signedInEmail ?? '');
	const code = $derived(form?.code ?? '');
	const accountExists = $derived(form?.accountExists === true);
	const wrongUser = $derived(form?.wrongUser === true || code === 'invite_wrong_user');
	const mismatch = $derived(confirm.length > 0 && password !== confirm);
	const strength = $derived(passwordStrength(password));
	// A signed-in account joins without choosing a password. The fields come
	// back only when the API says this invite still needs one (a new account).
	const showPassword = $derived(
		!accountExists && code !== 'invite_invalid' && (!signedInEmail || form?.needsPassword === true)
	);
	const submitLabel = $derived(
		submitting ? (showPassword ? 'Setting up…' : 'Joining…') : showPassword ? 'Create my account' : 'Accept invite'
	);
	const mustSignIn = $derived(code === 'invite_signin_required' && !signedInEmail);
	const signInHref = $derived(
		`/login?next=${encodeURIComponent(page.url.pathname + page.url.search)}`
	);

	const lead = $derived.by(() => {
		if (mustSignIn) return 'This invite is for an existing account. Sign in as that email, then accept it.';
		if (code === 'invite_wrong_user') {
			return signedInEmail
				? `You are signed in as ${signedInEmail}. This invite is for a different account.`
				: 'This invite is for a different account.';
		}
		if (code === 'already_member') return 'This account is already a member of the workspace.';
		if (signedInEmail && !showPassword) {
			return `Signed in as ${signedInEmail}. Accepting keeps the password this account already has.`;
		}
		return 'You have been invited. Choose a password to join.';
	});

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
	<title>Accept invite — quikticket</title>
</svelte:head>

<div class="mx-auto max-w-md">
	<div class="mb-6 text-center">
		<h1 class="text-3xl font-semibold tracking-tight">
			<span class="text-primary">quik</span>ticket
		</h1>
		<p class="mt-1 text-sm text-base-content/70">{lead}</p>
	</div>

	<div class="card border border-base-300/80 bg-base-100 shadow-sm">
		<div class="card-body">
			{#if !token}
				<div class="alert alert-error alert-soft text-sm">
					<span>This link is missing its invite token. Ask the person who invited you to resend it.</span>
				</div>
			{:else}
				<form method="POST" class="grid gap-4" use:enhance={submit}>
					<input type="hidden" name="token" value={token} />

					{#if form?.error}
						<div
							class="alert alert-soft text-sm {code === 'invite_signin_required' || code === 'already_member'
								? 'alert-warning'
								: 'alert-error'}"
						>
							<span>{form.error}</span>
						</div>
					{/if}

					{#if mustSignIn}
						<a class="btn btn-primary" href={signInHref}>Sign in as the invited email</a>
					{:else if code === 'already_member'}
						<a class="btn btn-primary" href="/">Continue</a>
					{:else}
						{#if showPassword}
							<label class="flex w-full flex-col gap-1">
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

							<label class="flex w-full flex-col gap-1">
								<span class="text-sm opacity-80">Repeat password</span>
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
						{/if}

						{#if !wrongUser && code !== 'invite_invalid'}
							<button class="btn btn-primary" disabled={submitting || mismatch} type="submit">
								{#if submitting}
									<span class="loading loading-spinner loading-sm"></span>
								{/if}
								{submitLabel}
							</button>
						{/if}

						{#if showPassword}
							<a class="link text-center text-sm" href={signInHref}>Already have an account? Sign in as the invited email</a>
						{/if}
					{/if}
				</form>
				{#if wrongUser}
					<form method="POST" action="/login?/logout" class="mt-3">
						<input type="hidden" name="next" value={page.url.pathname + page.url.search} />
						<button class="btn btn-outline w-full" type="submit">Sign out and switch account</button>
					</form>
				{/if}
			{/if}
		</div>
	</div>
</div>
