<script lang="ts">
	import { enhance } from '$app/forms';
	import { invalidateAll } from '$app/navigation';
	import { enhanceForm } from '#lib/enhance';
	import PageHeader from '#lib/components/PageHeader.svelte';
	import { notificationPath } from '#lib/notif-link';
	import { publicApi } from '#lib/public-env';
	import type { NotifItem } from '#lib/types';
	import type { ActionData, PageData } from './$types';

	interface Props {
		data: PageData;
		form?: ActionData;
	}

	let { data, form }: Props = $props();

	const MUTE_KINDS = [
		'ticket.created',
		'ticket.assigned',
		'ticket.commented',
		'ticket.transitioned',
		'sla.breached',
		'change.approval_requested',
		'incident.declared'
	];

	const TIMEZONES = [
		'UTC',
		'America/New_York',
		'America/Chicago',
		'America/Denver',
		'America/Phoenix',
		'America/Los_Angeles',
		'America/Anchorage',
		'America/Toronto',
		'America/Sao_Paulo',
		'Europe/London',
		'Europe/Berlin',
		'Europe/Paris',
		'Europe/Amsterdam',
		'Asia/Dubai',
		'Asia/Kolkata',
		'Asia/Singapore',
		'Asia/Shanghai',
		'Asia/Tokyo',
		'Australia/Sydney',
		'Pacific/Auckland'
	];

	// Seeded from saved prefs; the effect resyncs after a save round-trip.
	// svelte-ignore state_referenced_locally
	let muted = $state<string[]>([...(data.prefs?.muted_kinds ?? [])]);
	// svelte-ignore state_referenced_locally
	let muteKey = $state((data.prefs?.muted_kinds ?? []).join(','));
	let customKind = $state('');

	$effect(() => {
		const key = (data.prefs?.muted_kinds ?? []).join(',');
		if (key === muteKey) return;
		muteKey = key;
		muted = [...(data.prefs?.muted_kinds ?? [])];
	});

	const extraMutes = $derived(muted.filter((k) => !MUTE_KINDS.includes(k)));

	function toggleMute(kind: string, on: boolean) {
		muted = on ? [...new Set([...muted, kind])] : muted.filter((k) => k !== kind);
	}

	function addCustomKind() {
		const parts = customKind.split(',').map((s) => s.trim()).filter(Boolean);
		if (parts.length === 0) return;
		muted = [...new Set([...muted, ...parts])];
		customKind = '';
	}

	function openable(link: unknown): string | null {
		return notificationPath(link);
	}

	function followNotification(n: NotifItem) {
		if (n.read_at || !openable(n.link)) return;
		// Absolute PUBLIC_API_URL origin: a relative /api/v1 path 404s on the web server
		// under Compose. keepalive lets the request outlive the navigation the click triggers.
		const headers: Record<string, string> = {};
		if (data.csrf) headers['X-CSRF-Token'] = data.csrf;
		fetch(publicApi(data.apiPublic, `/api/v1/notifications/${encodeURIComponent(n.id)}/read`), {
			method: 'POST',
			credentials: 'include',
			keepalive: true,
			headers
		}).catch(() => {});
	}

	$effect(() => {
		let timer: ReturnType<typeof setTimeout> | undefined;
		const refresh = () => {
			clearTimeout(timer);
			timer = setTimeout(() => {
				invalidateAll().catch(() => {});
			}, 300);
		};
		const onEntity = () => refresh();
		window.addEventListener('qt:entity-updated', onEntity);
		let es: EventSource | undefined;
		const base = data.apiPublic;
		if (base && typeof EventSource !== 'undefined') {
			es = new EventSource(`${base}/api/v1/events/stream`, { withCredentials: true });
			es.addEventListener('notification', refresh);
		}
		return () => {
			clearTimeout(timer);
			window.removeEventListener('qt:entity-updated', onEntity);
			es?.close();
		};
	});

	function relTime(iso: string): string {
		const s = (Date.now() - new Date(iso).getTime()) / 1000;
		if (s < 60) return 'just now';
		if (s < 3600) return `${Math.floor(s / 60)}m ago`;
		if (s < 86400) return `${Math.floor(s / 3600)}h ago`;
		return new Date(iso).toLocaleString();
	}
</script>

<svelte:head>
	<title>quikticket — Notifications</title>
</svelte:head>

<PageHeader
	title="Notifications"
	description="{data.inbox.unread} unread · delivered by the worker from every ticket event you are part of."
>
	{#snippet actions()}
		<a class="btn btn-sm" class:btn-primary={!data.unread} href="/notifications">All</a>
		<a class="btn btn-sm" class:btn-primary={data.unread} href="/notifications?unread=true">Unread</a>
		<form method="POST" action="?/read_all" use:enhance={enhanceForm()}>
			<button class="btn btn-sm btn-ghost" disabled={data.inbox.unread === 0}>Mark all read</button>
		</form>
	{/snippet}
</PageHeader>

{#if data.inboxError}
	<div class="alert alert-error alert-sm mb-4">Could not load notifications: {data.inboxError}</div>
{/if}
{#if form?.marked}
	<div class="alert alert-success alert-sm mb-4">Marked {form.marked} notification(s) read.</div>
{/if}
{#if form?.prefsSaved}
	<div class="alert alert-success alert-sm mb-4">Preferences saved.</div>
{/if}
{#if form?.error}
	<div class="alert alert-error alert-sm mb-4">{form.error}</div>
{/if}
{#if form?.ok}
	<div class="alert alert-success alert-sm mb-4">{form.ok}</div>
{/if}

<div class="grid gap-6 lg:grid-cols-[1fr_320px]">
	<div class="card bg-base-100 shadow-sm">
		<div class="card-body p-0">
			{#if data.inbox.items.length === 0}
				<p class="p-6 text-sm opacity-60">Inbox zero. Stay a while.</p>
			{:else}
				<ul class="divide-y divide-base-200">
					{#each data.inbox.items as item (item.id)}
						<li class="flex items-start gap-3 px-4 py-3">
							{#if !item.read_at}
								<span class="badge badge-primary badge-xs mt-1.5" title="unread"></span>
							{:else}
								<span class="w-2 mt-1.5"></span>
							{/if}
							<a
								class="min-w-0 flex-1"
								href={openable(item.link) ?? '/notifications'}
								onclick={() => followNotification(item)}
							>
								<p class="text-sm font-medium">{item.title}</p>
								{#if item.body}<p class="text-xs opacity-70 whitespace-pre-line">{item.body}</p>{/if}
								<p class="text-xs opacity-50">{relTime(item.created_at)} · {item.kind}</p>
							</a>
							{#if !item.read_at}
								<form
									method="POST"
									action="?/read"
									use:enhance={enhanceForm({ successMessage: 'Marked read' })}
								>
									<input type="hidden" name="id" value={item.id} />
									<button class="btn btn-ghost btn-xs">Mark read</button>
								</form>
							{/if}
						</li>
					{/each}
				</ul>
			{/if}
		</div>
	</div>

	<div class="card bg-base-100 shadow-sm h-fit">
		<div class="card-body p-4">
			<h2 class="card-title text-base">How they arrive</h2>
			{#if !data.prefs}
				<p class="text-sm opacity-60">Preferences unavailable (API offline?).</p>
			{:else}
				<form method="POST" action="?/prefs" class="space-y-3" use:enhance={enhanceForm({ successMessage: 'Preferences saved.' })}>
					<label class="flex items-center justify-between gap-2 text-sm">
						In-app bell
						<input
							type="checkbox"
							name="in_app"
							class="toggle toggle-sm toggle-primary"
							checked={form && 'prefs_form' in form && form.prefs_form === true && 'in_app' in form && typeof form.in_app === 'boolean'
								? form.in_app
								: (data.prefs.channels?.in_app ?? true)}
						/>
					</label>
					<label class="flex items-center justify-between gap-2 text-sm">
						Email
						<input
							type="checkbox"
							name="email"
							class="toggle toggle-sm toggle-primary"
							checked={form && 'prefs_form' in form && form.prefs_form === true && 'email' in form && typeof form.email === 'boolean'
								? form.email
								: (data.prefs.channels?.email ?? true)}
						/>
					</label>
					<label class="block text-sm">
						Email rhythm
						<select
							name="digest"
							class="select select-sm w-full mt-1"
							value={form && 'prefs_form' in form && form.prefs_form === true && 'digest' in form && typeof form.digest === 'string'
								? form.digest
								: data.prefs.digest}
						>
							<option value="instant">One email per event</option>
							<option value="daily">One digest email per day</option>
							<option value="off">No email</option>
						</select>
					</label>
					<label class="block text-sm">
						Quiet hours
						<div class="mt-1 grid grid-cols-2 gap-2">
							<input
								class="input input-sm w-full"
								type="time"
								name="quiet_start"
								step="60"
								value={form && 'prefs_form' in form && form.prefs_form === true && 'quiet_start' in form && typeof form.quiet_start === 'string'
									? form.quiet_start
									: (data.prefs.quiet_hours?.start ?? '')}
								aria-label="Quiet hours start"
							/>
							<input
								class="input input-sm w-full"
								type="time"
								name="quiet_end"
								step="60"
								value={form && 'prefs_form' in form && form.prefs_form === true && 'quiet_end' in form && typeof form.quiet_end === 'string'
									? form.quiet_end
									: (data.prefs.quiet_hours?.end ?? '')}
								aria-label="Quiet hours end"
							/>
						</div>
					</label>
					<label class="block text-sm">
						Timezone
						<input
							class="input input-sm w-full mt-1"
							name="quiet_tz"
							list="quiet-timezones"
							value={form && 'prefs_form' in form && form.prefs_form === true && 'quiet_tz' in form && typeof form.quiet_tz === 'string'
								? form.quiet_tz
								: (data.prefs.quiet_hours?.tz ?? '')}
							placeholder="America/New_York"
						/>
						<datalist id="quiet-timezones">
							{#each TIMEZONES as tz (tz)}
								<option value={tz}></option>
							{/each}
						</datalist>
					</label>
					<fieldset class="space-y-1">
						<legend class="text-sm">Mute kinds</legend>
						{#each MUTE_KINDS as kind (kind)}
							<label class="flex items-center gap-2 text-sm">
								<input
									type="checkbox"
									class="checkbox checkbox-xs"
									name="muted_kinds"
									value={kind}
									checked={muted.includes(kind)}
									onchange={(e) => toggleMute(kind, (e.target as HTMLInputElement).checked)}
								/>
								<span class="font-mono text-xs">{kind}</span>
							</label>
						{/each}
						{#each extraMutes as kind (kind)}
							<input type="hidden" name="muted_kinds" value={kind} />
							<span class="badge badge-ghost badge-sm gap-1">
								{kind}
								<button type="button" class="btn btn-ghost btn-xs" onclick={() => toggleMute(kind, false)} aria-label="Unmute {kind}">×</button>
							</span>
						{/each}
						<div class="mt-2 flex gap-2">
							<input
								class="input input-sm w-full"
								name="muted_extra"
								bind:value={customKind}
								placeholder="custom.kind"
								aria-label="Custom mute kind"
								onkeydown={(e) => {
									if (e.key === 'Enter') {
										e.preventDefault();
										addCustomKind();
									}
								}}
							/>
							<button type="button" class="btn btn-sm" onclick={addCustomKind}>Add</button>
						</div>
					</fieldset>
					<p class="text-xs opacity-60">
						Quiet hours defer email until the window ends. Muted kinds skip the inbox and email.
						Leave mute blank to mute nothing.
					</p>
					<button class="btn btn-primary btn-sm w-full">Save preferences</button>
				</form>
			{/if}
		</div>
	</div>
</div>

{#if data.integrator}
	<div id="webhooks" class="card bg-base-100 shadow-sm mt-6 scroll-mt-20">
		<div class="card-body p-4">
			<h2 id="routing-config-heading" class="card-title text-base">Integrations ({data.webhooks.length})</h2>
			<p class="text-xs opacity-60">
				Outbound webhooks to Slack, Teams, or a custom endpoint. Slack/Teams get a human text card;
				generic endpoints receive the signed event JSON. All outbound only — these are delivery stubs,
				nothing reads replies back yet.
			</p>
			{#if data.webhooks.length === 0}
				<p class="text-sm opacity-60">No integrations yet.</p>
			{:else}
				<ul class="divide-y divide-base-200">
					{#each data.webhooks as hook (hook.id)}
						{@const edited =
							form && 'hook_form' in form && form.hook_form === 'edit' && 'hook_name' in form && form.hook_name === hook.name
								? form
								: null}
						<li class="py-2 text-sm">
							<div class="flex items-center gap-2">
								<span class="badge badge-sm {hook.platform === 'generic' ? 'badge-ghost' : 'badge-info'}">{hook.platform}</span>
								<span class="font-medium">{hook.name}</span>
								<span class="opacity-60 truncate max-w-xs">{hook.url}</span>
								{#if !hook.is_active}<span class="badge badge-ghost badge-xs">disabled</span>{/if}
								{#if hook.last_error}<span class="badge badge-error badge-xs" title={hook.last_error}>error</span>{/if}
								<form method="POST" action="?/delhook" class="ml-auto" use:enhance={enhanceForm({ successMessage: 'Integration removed.' })}>
									<input type="hidden" name="id" value={hook.id} />
									<button class="btn btn-ghost btn-xs">remove</button>
								</form>
							</div>
							<form method="POST" action="?/edithook" class="mt-2 grid gap-2 sm:grid-cols-2" use:enhance={enhanceForm()}>
								<input type="hidden" name="hook_name" value={hook.name} />
								<label class="form-control w-full sm:col-span-2">
									<span class="label-text">URL</span>
									<input
										class="input input-sm input-bordered"
										name="url"
										required
										value={edited && 'url' in edited && typeof edited.url === 'string' ? edited.url : hook.url}
									/>
								</label>
								<label class="form-control w-full">
									<span class="label-text">Platform</span>
									<select
										class="select select-sm select-bordered"
										name="platform"
										value={edited && 'platform' in edited && typeof edited.platform === 'string' ? edited.platform : hook.platform}
									>
										<option value="slack">Slack</option>
										<option value="msteams">Microsoft Teams</option>
										<option value="generic">Generic (JSON)</option>
									</select>
								</label>
								<label class="form-control w-full">
									<span class="label-text">Event patterns</span>
									<input
										class="input input-sm input-bordered"
										name="events"
										value={edited && 'events' in edited && typeof edited.events === 'string'
											? edited.events
											: (hook.events?.join(', ') ?? '')}
										placeholder="ticket.*, sla.breached"
									/>
								</label>
								<label class="flex items-center gap-2 text-sm">
									<input
										type="checkbox"
										name="is_active"
										class="checkbox checkbox-sm"
										checked={edited && 'is_active' in edited && typeof edited.is_active === 'boolean' ? edited.is_active : hook.is_active}
									/>
									Active
								</label>
								<button class="btn btn-sm">Save</button>
							</form>
						</li>
					{/each}
				</ul>
			{/if}
			<form method="POST" action="?/addhook" class="mt-3 border-t pt-3" use:enhance={enhanceForm()}>
				<div class="grid gap-2 sm:grid-cols-2">
					<label class="form-control w-full">
						<span class="label-text">Name *</span>
						<input
							class="input input-sm input-bordered"
							name="hook_name"
							required
							placeholder="Network on-call Slack"
							value={form && 'hook_form' in form && form.hook_form === 'add' && 'hook_name' in form && typeof form.hook_name === 'string'
								? form.hook_name
								: ''}
						/>
					</label>
					<label class="form-control w-full">
						<span class="label-text">Platform</span>
						<select
							class="select select-sm select-bordered"
							name="platform"
							value={form && 'hook_form' in form && form.hook_form === 'add' && 'platform' in form && typeof form.platform === 'string'
								? form.platform
								: 'slack'}
						>
							<option value="slack">Slack</option>
							<option value="msteams">Microsoft Teams</option>
							<option value="generic">Generic (JSON)</option>
						</select>
					</label>
					<label class="form-control w-full sm:col-span-2">
						<span class="label-text">URL *</span>
						<input
							class="input input-sm input-bordered"
							name="url"
							required
							placeholder="https://hooks.slack.com/services/…"
							value={form && 'hook_form' in form && form.hook_form === 'add' && 'url' in form && typeof form.url === 'string' ? form.url : ''}
						/>
					</label>
					<label class="form-control w-full sm:col-span-2">
						<span class="label-text">Event patterns (comma-separated, blank = all)</span>
						<input
							class="input input-sm input-bordered"
							name="events"
							placeholder="ticket.*, sla.breached"
							value={form && 'hook_form' in form && form.hook_form === 'add' && 'events' in form && typeof form.events === 'string'
								? form.events
								: ''}
						/>
					</label>
				</div>
				<button class="btn btn-primary btn-sm mt-2">Add integration</button>
			</form>
		</div>
	</div>
{/if}
