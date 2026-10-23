<script lang="ts">
	import { goto } from '$app/navigation';
	import Icon from '#lib/components/Icon.svelte';
	import { navGroups, isNavVisible } from '#lib/nav';

	interface Props {
		isStaff: boolean;
		/** Signed-in role; drives which nav entries the palette offers. */
		role?: string;
		/** Browser-reachable API origin for live search. Empty = same origin. */
		apiBase?: string;
	}
	let { isStaff, role = isStaff ? 'agent' : 'requester', apiBase = '' }: Props = $props();

	let open = $state(false);
	let helpOpen = $state(false);
	let query = $state('');
	let sel = $state(0);
	let input = $state<HTMLInputElement>();
	let dialog = $state<HTMLDialogElement>();
	let helpDialog = $state<HTMLDialogElement>();
	/** Element that had focus when a dialog opened; restored when the last one closes. */
	let opener = $state<HTMLElement | null>(null);

	function captureOpener() {
		const current = document.activeElement;
		if (current instanceof HTMLElement) opener = current;
	}

	function restoreOpener() {
		const el = opener;
		opener = null;
		if (el?.isConnected) el.focus();
	}

	function openHelp() {
		if (!opener) captureOpener();
		open = false;
		helpOpen = true;
	}

	function closeHelp() {
		helpOpen = false;
	}

	type Entry = {
		key: string;
		label: string;
		hint?: string;
		href?: string;
		run?: () => void;
	};

	type LiveTicket = { number: string; title: string; status?: string };
	type LiveArticle = { number: string; title: string };
	let liveTickets = $state<LiveTicket[]>([]);
	let liveArticles = $state<LiveArticle[]>([]);

	// Record-number jump: PREFIX-123. Kept case-insensitive so `inc-42` works.
	const numberRe = /^[A-Z]{2,5}-\d+$/i;

	function recordJump(raw: string): Entry {
		const n = raw.toUpperCase();
		const prefix = n.slice(0, n.indexOf('-'));
		switch (prefix) {
			case 'CHG':
				return { key: `jump:${n}`, label: `Open ${n}`, href: `/changes/${n}`, hint: 'change' };
			case 'PRB':
			case 'PROB':
				return { key: `jump:${n}`, label: `Open ${n}`, href: `/problems/${n}`, hint: 'problem' };
			case 'KB':
				return { key: `jump:${n}`, label: `Open ${n}`, href: `/kb/${n}`, hint: 'article' };
			case 'ORD':
				return { key: `jump:${n}`, label: `Open ${n}`, href: `/orders/${n}`, hint: 'order' };
			default:
				return { key: `jump:${n}`, label: `Open ${n}`, href: `/tickets/${n}`, hint: 'ticket' };
		}
	}

	function toggleTheme() {
		window.dispatchEvent(new Event('qt-toggle-theme'));
	}

	// Pages every role can reach plus the role-gated ones, straight from nav.ts.
	const navEntries = $derived<(Entry & { words: string })[]>(
		navGroups.flatMap((g) =>
			g.items
				.filter((i) => isNavVisible(i, role))
				.map((i) => ({
					key: `nav:${i.href}`,
					label: i.label,
					href: i.href,
					hint: g.label.toLowerCase(),
					words: [i.label, i.href, g.label, ...(i.keywords ?? [])].join(' ').toLowerCase()
				}))
		)
	);

	const extraEntries = $derived<(Entry & { words: string })[]>([
		...(isStaff
			? [
					{ key: 'act:new', label: 'New ticket', href: '/tickets?new=1', hint: 'create', words: 'new ticket create open log' },
					{ key: 'act:mine', label: 'My work', href: '/tickets?mine=1', hint: 'assigned to me', words: 'my work assigned mine' },
					{ key: 'act:unassigned', label: 'Unassigned queue', href: '/tickets?status=new', hint: 'triage feed', words: 'unassigned queue triage new' },
					{ key: 'act:kb-write', label: 'Write KB article', href: '/kb', hint: 'knowledge', words: 'write kb article knowledge author' }
				]
			: []),
		{ key: 'pg:notifications', label: 'Notifications', href: '/notifications', hint: 'inbox', words: 'notifications inbox alerts' },
		{ key: 'pg:profile', label: 'Profile', href: '/profile', hint: 'account', words: 'profile account password mfa avatar settings' },
		...(role === 'admin'
			? [{ key: 'pg:tokens', label: 'API tokens', href: '/admin/tokens', hint: 'admin', words: 'api tokens keys service credentials admin' }]
			: []),
		{ key: 'act:theme', label: 'Toggle theme', hint: 'light / dark', run: toggleTheme, words: 'toggle theme dark light mode appearance' },
		{
			key: 'act:help',
			label: 'Keyboard shortcuts (?)',
			hint: 'help',
			run: openHelp,
			words: 'keyboard shortcuts help keys hotkeys'
		}
	]);

	const entries = $derived<Entry[]>(
		(() => {
			const q = query.trim();
			const lower = q.toLowerCase();
			const isNumber = q !== '' && numberRe.test(q);
			const out: Entry[] = [];
			if (isNumber) out.push(recordJump(q));

			const seen = new Set<string>();
			const local = [...extraEntries.slice(0, isStaff ? 4 : 0), ...navEntries, ...extraEntries.slice(isStaff ? 4 : 0)]
				.filter((e) => {
					// "Write KB article" and "Knowledge" both point at /kb; keep both, dedupe by key only.
					if (seen.has(e.key)) return false;
					seen.add(e.key);
					return !q || e.words.includes(lower);
				})
				.map(({ words: _words, ...e }) => e);
			out.push(...local.slice(0, q ? 8 : 24));

			if (!isNumber) {
				for (const t of liveTickets) {
					out.push({
						key: `tk:${t.number}`,
						label: `${t.number} · ${t.title}`,
						href: `/tickets/${t.number}`,
						hint: t.status ?? 'ticket'
					});
				}
				for (const a of liveArticles) {
					out.push({
						key: `kb:${a.number}`,
						label: `${a.number} · ${a.title}`,
						href: `/kb/${a.number}`,
						hint: 'article'
					});
				}
			}
			if (q.length > 1) {
				out.push({
					key: 'search:full',
					label: `Search tickets for “${q}”`,
					href: `/tickets?q=${encodeURIComponent(q)}`,
					hint: 'full-text'
				});
			}
			return out;
		})()
	);

	// Debounced live search. Skipped for record numbers (the jump handles them)
	// and for short queries; each keystroke aborts the previous request.
	$effect(() => {
		const q = query.trim();
		if (!open || q.length < 2 || numberRe.test(q)) {
			liveTickets = [];
			liveArticles = [];
			return;
		}
		const ctrl = new AbortController();
		const timer = setTimeout(async () => {
			const enc = encodeURIComponent(q);
			const get = async <T,>(path: string): Promise<T | null> => {
				try {
					const res = await fetch(`${apiBase}${path}`, { credentials: 'include', signal: ctrl.signal });
					return res.ok ? ((await res.json()) as T) : null;
				} catch {
					return null; // aborted, offline, or denied: the palette still works without it
				}
			};
			const [tk, kb] = await Promise.all([
				get<{ items?: LiveTicket[] | null }>(`/api/v1/tickets?q=${enc}&limit=4`),
				get<{ articles?: LiveArticle[] | null }>(`/api/v1/kb/articles?q=${enc}&limit=3`)
			]);
			if (ctrl.signal.aborted) return;
			liveTickets = (tk?.items ?? []).slice(0, 4);
			liveArticles = (kb?.articles ?? []).slice(0, 3);
		}, 250);
		return () => {
			clearTimeout(timer);
			ctrl.abort();
		};
	});

	function show() {
		if (!opener) captureOpener();
		helpOpen = false;
		open = true;
		query = '';
		sel = 0;
	}

	function closePalette() {
		open = false;
	}
	// the navbar button (and anything else) can raise the palette too
	$effect(() => {
		const h = () => show();
		window.addEventListener('qt-palette', h);
		return () => window.removeEventListener('qt-palette', h);
	});

	// Native showModal traps focus. Closing the last dialog returns focus to the opener.
	$effect(() => {
		if (!dialog) return;
		if (open) {
			if (!dialog.open) dialog.showModal();
			return;
		}
		if (!dialog.open) return;
		dialog.close();
		if (!helpOpen) restoreOpener();
	});

	$effect(() => {
		if (!helpDialog) return;
		if (helpOpen) {
			if (!helpDialog.open) helpDialog.showModal();
			return;
		}
		if (!helpDialog.open) return;
		helpDialog.close();
		if (!open) restoreOpener();
	});

	// Autofocus whenever the palette opens (and the input has mounted).
	$effect(() => {
		if (open && input) input.focus();
	});

	// Keep the highlighted row valid as async results arrive or filters narrow.
	$effect(() => {
		if (sel > entries.length - 1) sel = Math.max(0, entries.length - 1);
	});

	// Keep the active option scrolled into view during arrow navigation.
	$effect(() => {
		if (!open) return;
		document.getElementById(`qt-opt-${sel}`)?.scrollIntoView({ block: 'nearest' });
	});

	function typing(target: EventTarget | null): boolean {
		const el = target as HTMLElement | null;
		if (!el) return false;
		const tag = el.tagName;
		return tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT' || el.isContentEditable;
	}

	// "g" then a letter jumps to a page (shortcuts live in nav.ts).
	let gPending = false;
	let gTimer: ReturnType<typeof setTimeout> | undefined;

	function keys(e: KeyboardEvent) {
		if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === 'k') {
			e.preventDefault();
			helpOpen = false;
			if (open) open = false;
			else show();
			return;
		}
		if (helpOpen) {
			if (e.key === 'Escape') helpOpen = false;
			return;
		}
		if (!open) {
			if (e.metaKey || e.ctrlKey || e.altKey || e.defaultPrevented || typing(e.target)) return;
			if (e.key === '?') {
				e.preventDefault();
				openHelp();
				return;
			}
			if (gPending) {
				gPending = false;
				clearTimeout(gTimer);
				const hit = navGroups
					.flatMap((g) => g.items)
					.find((i) => i.shortcut === e.key.toLowerCase() && isNavVisible(i, role));
				if (hit) {
					e.preventDefault();
					goto(hit.href);
				}
				return;
			}
			if (e.key === 'g') {
				gPending = true;
				clearTimeout(gTimer);
				gTimer = setTimeout(() => (gPending = false), 1200);
			}
			return;
		}
		if (e.key === 'Escape') {
			closePalette();
		} else if (e.key === 'ArrowDown') {
			e.preventDefault();
			sel = Math.min(sel + 1, entries.length - 1);
		} else if (e.key === 'ArrowUp') {
			e.preventDefault();
			sel = Math.max(sel - 1, 0);
		} else if (e.key === 'Enter' && entries[sel]) {
			e.preventDefault();
			choose(entries[sel]);
		}
	}

	function choose(e: Entry) {
		open = false;
		if (e.run) e.run();
		else if (e.href) goto(e.href);
	}

	const shortcutRows = $derived(
		navGroups.flatMap((g) => g.items).filter((i) => i.shortcut && isNavVisible(i, role))
	);
</script>

<svelte:window onkeydown={keys} />

<dialog
	bind:this={dialog}
	class="modal"
	aria-label="command palette"
	oncancel={(e) => {
		e.preventDefault();
		closePalette();
	}}
>
	{#if open}
		<!-- click-away catcher: the modal box is the only thing that stays up -->
		<button type="button" class="modal-backdrop" tabindex="-1" onclick={closePalette} aria-label="close palette">close</button>
		<div class="modal-box max-w-lg p-0 shadow-2xl">
			<div class="flex items-center gap-2 px-4">
				<Icon name="search" class="size-4 shrink-0 opacity-50" />
				<input
					bind:this={input}
					class="input input-ghost w-full px-0 py-3 text-base focus:outline-none"
					bind:value={query}
					oninput={() => (sel = 0)}
					placeholder="Jump to… (ticket number, page, or search)"
					aria-label="command query"
					role="combobox"
					aria-expanded={entries.length > 0}
					aria-controls="qt-palette-list"
					aria-autocomplete="list"
					aria-activedescendant={entries[sel] ? `qt-opt-${sel}` : undefined}
					autocomplete="off"
					spellcheck="false"
				/>
			</div>
			<ul id="qt-palette-list" role="listbox" aria-label="results" class="border-t border-base-300 py-1 max-h-80 overflow-y-auto">
				{#each entries as e, i (e.key)}
					<li role="presentation">
						<button
							id="qt-opt-{i}"
							role="option"
							aria-selected={i === sel}
							tabindex="-1"
							class="w-full px-4 py-2 text-left flex items-baseline gap-2 hover:bg-base-200 {i === sel ? 'bg-base-200 border-l-4 border-l-primary' : 'border-l-4 border-l-transparent'}"
							onclick={() => choose(e)}
							onmouseenter={() => (sel = i)}
						>
							<span class="flex-1 truncate">{e.label}</span>
							{#if e.hint}<span class="shrink-0 text-xs opacity-50">{e.hint}</span>{/if}
						</button>
					</li>
				{:else}
					<li class="px-4 py-3 text-sm opacity-60">Nothing matches.</li>
				{/each}
			</ul>
			<div class="border-t border-base-300 px-4 py-2 text-xs opacity-60 flex gap-3">
				<span>↑↓ select</span><span>↵ go</span><span>esc close</span>
				<span class="ml-auto">⌘K / Ctrl+K</span>
			</div>
		</div>
	{/if}
</dialog>

<dialog
	bind:this={helpDialog}
	class="modal"
	aria-labelledby="qt-help-title"
	oncancel={(e) => {
		e.preventDefault();
		closeHelp();
	}}
>
	{#if helpOpen}
		<button type="button" class="modal-backdrop" tabindex="-1" onclick={closeHelp} aria-label="close shortcuts">close</button>
		<div class="modal-box max-w-md">
			<div class="flex items-center justify-between">
				<h3 id="qt-help-title" class="text-lg font-semibold">Keyboard shortcuts</h3>
				<button type="button" class="btn btn-ghost btn-xs btn-square" aria-label="Close" onclick={closeHelp}>
					<Icon name="x" class="size-4" />
				</button>
			</div>
			<dl class="mt-3 grid grid-cols-[auto_1fr] items-center gap-x-4 gap-y-2 text-sm">
				<dt><kbd class="kbd kbd-sm">⌘</kbd> <kbd class="kbd kbd-sm">K</kbd></dt>
				<dd>Open the command palette</dd>
				<dt><kbd class="kbd kbd-sm">?</kbd></dt>
				<dd>Show this help</dd>
				<dt><kbd class="kbd kbd-sm">Esc</kbd></dt>
				<dd>Close dialogs and menus</dd>
				{#each shortcutRows as i (i.href)}
					<dt><kbd class="kbd kbd-sm">g</kbd> <kbd class="kbd kbd-sm">{i.shortcut}</kbd></dt>
					<dd>Go to {i.label}</dd>
				{/each}
			</dl>
			<p class="mt-4 text-xs opacity-60">
				Type a record number such as INC-123 or CHG-4 in the palette to jump straight to it.
			</p>
		</div>
	{/if}
</dialog>
