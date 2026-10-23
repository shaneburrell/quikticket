<script lang="ts">
	import { enhance } from '$app/forms';
	import { enhanceForm } from '#lib/enhance';
	import PageHeader from '#lib/components/PageHeader.svelte';
	import { qrSvg } from '#lib/qr';
	import type { ActionData, PageData } from './$types';

	interface Props {
		data: PageData;
		form?: ActionData;
	}

	let { data, form }: Props = $props();
	let saving = $state(false);
	let newPassword = $state('');
	let confirmPassword = $state('');
	let avatarPreview = $state('');
	let avatarBroken = $state(false);
	let avatarError = $state('');
	/** API avatar cap (maxAvatarBytes = 2<<20). */
	const MAX_AVATAR_BYTES = 2 * 1024 * 1024;
	let copied = $state('');

	const user = $derived(data.user);
	const saved = $derived(form && 'display_name' in form ? form : null);
	const passwordMismatch = $derived(confirmPassword.length > 0 && newPassword !== confirmPassword);
	const enrolled = $derived(form?.enrolled === true);
	const enrollment = $derived.by(() => {
		if (!form || !('enroll' in form) || form.enroll !== true) return null;
		const secret = 'secret' in form && typeof form.secret === 'string' ? form.secret : '';
		const otpauth = 'otpauth_url' in form && typeof form.otpauth_url === 'string' ? form.otpauth_url : '';
		if (!secret && !otpauth) return null;
		return { secret, otpauth, svg: otpauth ? qrSvg(otpauth) : '' };
	});
	const storedAvatarUrl = $derived.by(() => {
		if (data.avatarUrl) return data.avatarUrl;
		const raw = (user as { avatar_url?: string } | null)?.avatar_url?.trim();
		if (!raw) return '';
		if (/^https?:\/\//.test(raw)) return raw;
		const path = raw.startsWith('/api/v1/') ? raw : `/api/v1${raw.startsWith('/') ? '' : '/'}${raw}`;
		return `${data.apiPublic ?? ''}${path}`;
	});
	const avatarRev = $derived(form && 'avatarRev' in form && typeof form.avatarRev === 'string' ? form.avatarRev : '');
	const avatarSrc = $derived(
		avatarPreview || (storedAvatarUrl ? `${storedAvatarUrl}${avatarRev ? `?v=${avatarRev}` : ''}` : '')
	);
	$effect(() => {
		if (avatarSrc) avatarBroken = false;
	});
	const initial = $derived((user?.name ?? user?.email ?? '?').slice(0, 1).toUpperCase());

	function previewAvatar(event: Event) {
		const input = event.currentTarget as HTMLInputElement;
		const file = input.files?.[0];
		avatarBroken = false;
		avatarError = '';
		if (!file) {
			avatarPreview = '';
			return;
		}
		if (file.size > MAX_AVATAR_BYTES) {
			avatarError = 'Avatar must be a non-empty image under 2MB.';
			avatarPreview = '';
			input.value = '';
			return;
		}
		const reader = new FileReader();
		reader.onload = () => {
			avatarPreview = typeof reader.result === 'string' ? reader.result : '';
		};
		reader.readAsDataURL(file);
	}

	async function copyValue(value: string, which: string) {
		try {
			await navigator.clipboard.writeText(value);
			copied = which;
		} catch {
			copied = '';
		}
	}
</script>

<svelte:head>
	<title>Profile — quikticket</title>
</svelte:head>

<div class="mx-auto max-w-2xl">
	<PageHeader title="Profile" description="Name, contact details, password, and sessions for this account." />

	{#if form?.error}
		<div class="alert alert-error alert-soft mb-4 text-sm"><span>{form.error}</span></div>
	{/if}
	{#if form?.ok}
		<div class="alert alert-success alert-soft mb-4 text-sm"><span>{form.ok}</span></div>
	{/if}

	<section class="card mb-6 border border-base-300/80 bg-base-100 shadow-sm">
		<div class="card-body">
			<h2 class="card-title text-base">Details</h2>
			<form
				method="POST"
				action="?/profile"
				class="grid gap-3"
				use:enhance={enhanceForm({
					onPending: (pending) => {
						saving = pending;
					}
				})}
			>
				<label class="flex flex-col gap-1">
					<span class="text-sm opacity-80">Display name</span>
					<input class="input" name="display_name" required value={saved?.display_name ?? user?.name ?? ''} />
				</label>
				<label class="flex flex-col gap-1">
					<span class="text-sm opacity-80">Title</span>
					<input class="input" name="title" value={saved?.title ?? user?.title ?? ''} />
				</label>
				<label class="flex flex-col gap-1">
					<span class="text-sm opacity-80">Phone</span>
					<input class="input" name="phone" value={saved?.phone ?? user?.phone ?? ''} autocomplete="tel" />
				</label>
				<div class="grid gap-3 sm:grid-cols-2">
					<label class="flex flex-col gap-1">
						<span class="text-sm opacity-80">Locale</span>
						<input class="input" name="locale" value={saved?.locale ?? user?.locale ?? 'en-US'} />
					</label>
					<label class="flex flex-col gap-1">
						<span class="text-sm opacity-80">Timezone</span>
						<input class="input" name="timezone" value={saved?.timezone ?? user?.timezone ?? 'UTC'} />
					</label>
				</div>
				<p class="text-sm opacity-70">{user?.email}</p>
				<button class="btn btn-primary w-fit" disabled={saving} type="submit">Save profile</button>
			</form>
		</div>
	</section>

	<section class="card mb-6 border border-base-300/80 bg-base-100 shadow-sm">
		<div class="card-body">
			<h2 class="card-title text-base">Password</h2>
			<form
				method="POST"
				action="?/password"
				class="grid gap-3"
				use:enhance={enhanceForm({
					onSuccess: () => {
						newPassword = '';
						confirmPassword = '';
					}
				})}
				onsubmit={(event) => {
					if (newPassword !== confirmPassword || newPassword.length < 10) event.preventDefault();
				}}
			>
				<label class="flex flex-col gap-1">
					<span class="text-sm opacity-80">Current password</span>
					<input class="input" type="password" name="current_password" autocomplete="current-password" required />
				</label>
				<label class="flex flex-col gap-1">
					<span class="text-sm opacity-80">New password</span>
					<input
						class="input"
						type="password"
						name="new_password"
						autocomplete="new-password"
						minlength="10"
						required
						bind:value={newPassword}
					/>
				</label>
				<label class="flex flex-col gap-1">
					<span class="text-sm opacity-80">Confirm new password</span>
					<input
						class="input"
						type="password"
						name="confirm_password"
						autocomplete="new-password"
						minlength="10"
						required
						bind:value={confirmPassword}
					/>
				</label>
				{#if confirmPassword.length > 0}
					<p class="text-xs {passwordMismatch ? 'text-error' : 'text-success'}">
						{passwordMismatch ? 'Passwords do not match' : 'Passwords match'}
					</p>
				{/if}
				<button class="btn btn-outline w-fit" type="submit" disabled={passwordMismatch}>Change password</button>
			</form>
		</div>
	</section>

	<section class="card mb-6 border border-base-300/80 bg-base-100 shadow-sm">
		<div class="card-body">
			<h2 class="card-title text-base">Sessions</h2>
			{#if data.sessionsError}
				<p class="text-sm text-error">{data.sessionsError}</p>
			{:else if data.sessions.length === 0}
				<p class="text-sm opacity-70">No live sessions.</p>
			{:else}
				<ul class="divide-y divide-base-200">
					{#each data.sessions as session (session.id)}
						<li class="flex items-start justify-between gap-3 py-3">
							<div class="min-w-0 text-sm">
								<p class="truncate">{session.user_agent || 'Unknown client'}</p>
								<p class="opacity-70">{session.ip || '—'} · {session.current ? 'this session' : session.last_seen_at}</p>
							</div>
							{#if !session.current}
								<form method="POST" action="?/revoke" use:enhance={enhanceForm({ successMessage: 'Session revoked.' })}>
									<input type="hidden" name="id" value={session.id} />
									<button class="btn btn-ghost btn-sm" type="submit">Revoke</button>
								</form>
							{/if}
						</li>
					{/each}
				</ul>
			{/if}
		</div>
	</section>

	{#if data.flags?.mfa}
		<section class="card mb-6 border border-base-300/80 bg-base-100 shadow-sm">
			<div class="card-body">
				<h2 class="card-title text-base">
					Authenticator
					{#if enrolled}
						<span class="badge badge-success badge-sm">Enrolled</span>
					{/if}
				</h2>
				<p class="text-sm opacity-70">
					Once confirmed, sign-in will prompt for your 6-digit authenticator code when MFA is enabled.
				</p>
				<div class="sr-only" aria-live="polite">
					{#if enrollment}
						Authenticator setup is ready. Scan the QR code or copy the secret, then enter the 6-digit code.
					{/if}
				</div>
				{#if enrollment}
					<div class="mt-2 grid gap-4 sm:grid-cols-[11rem_1fr] sm:items-start">
						<div class="w-44 max-w-full rounded-box bg-white p-2">
							{#if enrollment.svg}
								<!-- qrSvg encodes the otpauth URL as modules only; no user string is embedded in the SVG. -->
								<div class="[&>svg]:h-auto [&>svg]:w-full">
									{@html enrollment.svg}
								</div>
							{:else}
								<p class="text-xs text-neutral">This setup link is too long to draw as a QR code. Copy it instead.</p>
							{/if}
						</div>
						<div class="grid gap-3">
							<div>
								<p class="text-xs opacity-70">Secret</p>
								<p class="font-mono text-sm break-all">{enrollment.secret}</p>
								<button class="btn btn-ghost btn-xs mt-1" type="button" onclick={() => copyValue(enrollment.secret, 'secret')}>
									{copied === 'secret' ? 'Copied' : 'Copy secret'}
								</button>
							</div>
							<div>
								<p class="text-xs opacity-70">otpauth URL</p>
								<p class="text-xs break-all opacity-80">{enrollment.otpauth}</p>
								<button class="btn btn-ghost btn-xs mt-1" type="button" onclick={() => copyValue(enrollment.otpauth, 'otpauth')}>
									{copied === 'otpauth' ? 'Copied' : 'Copy otpauth URL'}
								</button>
							</div>
						</div>
					</div>
					<form method="POST" action="?/mfa_confirm" class="mt-4 flex flex-wrap items-end gap-2" use:enhance={enhanceForm()}>
						<input type="hidden" name="secret" value={enrollment.secret} />
						<input type="hidden" name="otpauth_url" value={enrollment.otpauth} />
						<label class="flex flex-col gap-1">
							<span class="text-sm opacity-80">6-digit code</span>
							<!-- svelte-ignore a11y_autofocus -->
							<input
								class="input input-lg w-40 text-center font-mono tracking-[0.3em]"
								name="code"
								inputmode="numeric"
								autocomplete="one-time-code"
								maxlength="6"
								pattern={'[0-9]{6}'}
								required
								autofocus
							/>
						</label>
						<button class="btn btn-primary" type="submit">Confirm</button>
					</form>
				{:else}
					<form method="POST" action="?/mfa_enroll" use:enhance={enhanceForm()}>
						<button class="btn btn-outline btn-sm" type="submit">Start enrollment</button>
					</form>
				{/if}
			</div>
		</section>
	{/if}

	{#if data.flags?.avatars}
		<section class="card border border-base-300/80 bg-base-100 shadow-sm">
			<div class="card-body">
				<h2 class="card-title text-base">Avatar</h2>
				<div class="flex items-center gap-3">
					<div class="avatar">
						<div class="w-16 rounded-full bg-base-200">
							{#if avatarSrc && !avatarBroken}
								<img src={avatarSrc} alt="Your avatar" onerror={() => (avatarBroken = true)} />
							{:else}
								<span class="text-xl">{initial}</span>
							{/if}
						</div>
					</div>
					<p class="text-sm opacity-70">
						{avatarPreview ? 'Preview of the image you selected. Upload to save it.' : 'Current avatar'}
					</p>
				</div>
				{#if avatarError}
					<div class="alert alert-error alert-soft text-sm"><span>{avatarError}</span></div>
				{/if}
				<form
					method="POST"
					action="?/avatar"
					enctype="multipart/form-data"
					class="flex flex-wrap items-end gap-3"
					onsubmit={(event) => {
						const field = event.currentTarget.elements.namedItem('file');
						const file = field instanceof HTMLInputElement ? field.files?.[0] : undefined;
						if (file && file.size > MAX_AVATAR_BYTES) {
							event.preventDefault();
							avatarError = 'Avatar must be a non-empty image under 2MB.';
						}
					}}
					use:enhance={enhanceForm({
						onSuccess: () => {
							avatarPreview = '';
							avatarError = '';
						}
					})}
				>
					<input
						class="file-input"
						type="file"
						name="file"
						accept="image/png,image/jpeg,image/gif,image/webp"
						onchange={previewAvatar}
					/>
					<button class="btn btn-outline btn-sm" type="submit">Upload</button>
				</form>
			</div>
		</section>
	{/if}
</div>
