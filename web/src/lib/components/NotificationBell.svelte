<script lang="ts">
	import { goto, invalidateAll } from '$app/navigation';
	import Icon from '#lib/components/Icon.svelte';
	import { notificationPath } from '#lib/notif-link';
	import { ago } from '#lib/time';
	import { toast } from '#lib/toasts.svelte';
	import type { NotifItem } from '#lib/types';

	interface Props {
		apiBase: string;
		csrf: string | null;
		initialItems: NotifItem[];
		initialUnread: number;
	}

	let { apiBase, csrf, initialItems, initialUnread }: Props = $props();

	// Intentionally seeded from the SSR payload, then owned by SSE frames.
	// svelte-ignore state_referenced_locally
	let items = $state(initialItems);
	// svelte-ignore state_referenced_locally
	let unread = $state(initialUnread);
	let live = $state(false);
	let open = $state(false);
	let readError = $state('');
	let pendingRead = $state<Record<string, boolean>>({});
	let root = $state<HTMLElement>();

	// Keep local state in step with fresh SSR data (e.g. after invalidateAll() on
	// mark-all-read). SSE frames still win between invalidations.
	$effect(() => {
		items = initialItems;
		unread = initialUnread;
	});

	// One EventSource per tab. The API only forwards frames addressed to this user,
	// so the badge is the server's truth, not a client-side guess.
	$effect(() => {
		if (!apiBase || typeof EventSource === 'undefined') return;
		let es: EventSource | undefined;
		let timer: ReturnType<typeof setTimeout> | undefined;
		let attempt = 0;
		let disposed = false;

		function connect() {
			if (disposed) return;
			es = new EventSource(`${apiBase}/api/v1/events/stream`, { withCredentials: true });
			es.addEventListener('ready', (ev) => {
				live = true; // only now is the stream actually established
				attempt = 0;
				try {
					unread = (JSON.parse((ev as MessageEvent).data).unread as number) ?? unread;
				} catch {
					/* keep last known count */
				}
			});
			es.addEventListener('notification', (ev) => {
				try {
					const frame = JSON.parse((ev as MessageEvent).data) as { item: NotifItem; unread: number };
					// Reconnects and replays can resend a row: dedupe by id.
					const isNew = !items.some((it) => it.id === frame.item.id);
					items = [frame.item, ...items.filter((it) => it.id !== frame.item.id)].slice(0, 8);
					unread = frame.unread;
					if (isNew && frame.item.title) toast.info(frame.item.title);
				} catch {
					/* malformed frame: reconnect will fix it */
				}
			});
			// Something a user is looking at changed elsewhere: let active pages react.
			es.addEventListener('entity_updated', (ev) => {
				try {
					const payload = JSON.parse((ev as MessageEvent).data);
					window.dispatchEvent(new CustomEvent('qt:entity-updated', { detail: payload }));
				} catch {
					/* malformed frame: ignore */
				}
			});
			es.onerror = () => {
				live = false;
				// While CONNECTING the browser is already retrying. CLOSED means it gave up
				// (a 401/403 or other non-event-stream answer): reconnect ourselves with
				// exponential backoff so a rejected session cannot spin in a tight loop.
				if (es && es.readyState === EventSource.CLOSED) {
					es.close();
					const delay = Math.min(60_000, 1_000 * 2 ** attempt) + Math.random() * 500;
					attempt = Math.min(attempt + 1, 6);
					clearTimeout(timer);
					timer = setTimeout(connect, delay);
				}
			};
		}

		connect();
		return () => {
			disposed = true;
			clearTimeout(timer);
			live = false;
			es?.close();
		};
	});

	function notifHref(link: unknown): string {
		return notificationPath(link) ?? '/notifications';
	}

	// Close after the click, then navigate ourselves. Unmounting the anchor
	// inside the click (open = false) cancels the browser's default navigation,
	// which is why a click on an alert looked like it did nothing.
	function openItem(item: NotifItem) {
		const href = notifHref(item.link);
		open = false;
		if (!item.read_at) void markRead(item.id);
		void goto(href);
	}

	function stampRead(ids: Set<string> | null): void {
		const now = new Date().toISOString();
		items = items.map((it) => {
			if (it.read_at) return it;
			if (ids && !ids.has(it.id)) return it;
			return { ...it, read_at: now };
		});
	}

	async function markRead(id: string): Promise<void> {
		const current = items.find((it) => it.id === id);
		if (!current || current.read_at || pendingRead[id]) return;
		pendingRead = { ...pendingRead, [id]: true };
		readError = '';
		try {
			const res = await fetch(`${apiBase}/api/v1/notifications/${encodeURIComponent(id)}/read`, {
				method: 'POST',
				credentials: 'include',
				headers: csrf ? { 'X-CSRF-Token': csrf } : {}
			});
			if (!res.ok) {
				readError = "Couldn't mark read.";
				return;
			}
			stampRead(new Set([id]));
			unread = Math.max(0, unread - 1);
		} catch {
			readError = "Couldn't mark read.";
		} finally {
			const next = { ...pendingRead };
			delete next[id];
			pendingRead = next;
		}
	}

	async function markAllRead(): Promise<void> {
		readError = '';
		try {
			const res = await fetch(`${apiBase}/api/v1/notifications/read-all`, {
				method: 'POST',
				credentials: 'include',
				headers: csrf ? { 'X-CSRF-Token': csrf } : {}
			});
			if (!res.ok) {
				readError = "Couldn't mark all read.";
				return;
			}
			stampRead(null);
			unread = 0;
			await invalidateAll();
		} catch {
			readError = "Couldn't mark all read.";
		}
	}

	function relTime(iso: string): string {
		const a = ago(iso);
		return a === 'now' ? 'just now' : `${a} ago`;
	}

	function onWindowKeydown(e: KeyboardEvent) {
		if (open && e.key === 'Escape') open = false;
	}

	function onWindowPointerDown(e: PointerEvent) {
		if (open && root && !root.contains(e.target as Node)) open = false;
	}
</script>

<svelte:window onkeydown={onWindowKeydown} onpointerdown={onWindowPointerDown} />

<div class="dropdown dropdown-end" class:dropdown-open={open} bind:this={root}>
	<button
		type="button"
		class="btn btn-ghost btn-sm relative"
		onclick={() => (open = !open)}
		aria-label="Notifications ({unread} unread)"
		aria-expanded={open}
		aria-haspopup="true"
		title={live ? 'Live (SSE connected)' : 'Reconnecting…'}
	>
		<Icon name="bell" class="size-4" />
		{#if unread > 0}
			<span class="badge badge-primary badge-xs absolute -top-0.5 -right-0.5">
				{unread > 99 ? '99+' : unread}
			</span>
		{/if}
		<span class="size-1.5 rounded-full {live ? 'bg-success' : 'bg-base-content/20'}"></span>
	</button>

	{#if open}
		<div class="dropdown-content qt-popover z-[80] mt-2 w-96 p-2" role="dialog" aria-label="Notifications">
			<div class="flex items-center justify-between px-2 py-1">
				<span class="font-semibold text-sm">Notifications</span>
				<div class="flex items-center gap-1">
					{#if unread > 0}
						<button class="btn btn-ghost btn-xs" onclick={markAllRead}>Mark all read</button>
					{/if}
					<a class="btn btn-ghost btn-xs" href="/notifications" onclick={() => (open = false)}>Center →</a>
				</div>
			</div>
			{#if readError}
				<p class="px-2 text-xs text-error">{readError}</p>
			{/if}
			<div class="max-h-80 overflow-y-auto">
				{#if items.length === 0}
					<p class="px-2 py-4 text-sm opacity-60">Nothing yet. New activity appears here in real time.</p>
				{:else}
					{#each items as item (item.id)}
						<div class="flex items-start gap-2 rounded-lg px-2 py-2 hover:bg-base-200 {item.read_at ? 'opacity-55' : ''}">
							{#if !item.read_at}
								<span class="badge badge-primary badge-xs mt-1.5"></span>
							{:else}
								<span class="w-2 mt-1.5"></span>
							{/if}
							<a
								class="min-w-0 flex-1"
								href={notifHref(item.link)}
								onclick={(event) => {
									event.preventDefault();
									openItem(item);
								}}
							>
								<p class="text-sm leading-snug truncate">{item.title}</p>
								<p class="text-xs opacity-60">{relTime(item.created_at)}</p>
							</a>
							{#if !item.read_at}
								<button type="button" class="btn btn-ghost btn-xs shrink-0" onclick={() => markRead(item.id)}>
									Mark read
								</button>
							{/if}
						</div>
					{/each}
				{/if}
			</div>
		</div>
	{/if}
</div>
