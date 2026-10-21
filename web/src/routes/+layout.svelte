<script lang="ts">
	import '../app.css';
	import NotificationBell from '#lib/components/NotificationBell.svelte';
	import CommandPalette from '#lib/components/CommandPalette.svelte';
	import Icon from '#lib/components/Icon.svelte';
	import Toaster from '#lib/components/Toaster.svelte';
	import ConfirmDialog from '#lib/components/ConfirmDialog.svelte';
	import { isAuthRoute, isNavActive, isNavVisible, navGroups } from '#lib/nav';
	import { navigating, page } from '$app/state';
	import type { Snippet } from 'svelte';

	interface Props {
		data: import('./$types.js').LayoutData;
		children: Snippet;
	}

	let { data, children }: Props = $props();

	const build = $derived(data?.version ?? null);
	const user = $derived(data?.user ?? null);
	const role = $derived(user?.role ?? '');
	const apiOnline = $derived(data?.apiOnline ?? null);
	const authShell = $derived(!user && isAuthRoute(page.url.pathname));
	const avatarUrl = $derived(data?.flags?.avatars ? (data?.avatarUrl ?? null) : null);

	let menuOpen = $state(false);
	let bannerDismissed = $state(false);
	let avatarFailed = $state(false);

	// e2e hydration gate: the SSR paint looks complete before any client JS
	// has run, so a Playwright click/keypress too early silently hits dead
	// markup (no listener attached yet — the palette's Ctrl/Cmd+K included).
	// This effect flushes only after the tree (palette included) has mounted
	// and its handlers are live, so e2e waits for the attribute instead of
	// sleeping a guess.
	$effect(() => {
		document.documentElement.dataset.qtHydrated = 'true';
	});

	// theme.js restores the stored choice pre-paint ("light" | "dark" | unset =
	// follow the OS). localStorage keeps the words; the document attribute is
	// the daisyUI theme name, so the attribute is the source of truth here and
	// a MutationObserver keeps this state in sync with anything that flips it
	// (theme.js following the OS, another tab's palette action, …).
	let theme = $state<'light' | 'dark'>('light');
	function readTheme(): 'light' | 'dark' {
		const attr = document.documentElement.getAttribute('data-theme');
		if (attr === 'qt-dark' || attr === 'dark') return 'dark';
		if (attr === 'qt-light' || attr === 'light') return 'light';
		return matchMedia('(prefers-color-scheme: dark)').matches ? 'dark' : 'light';
	}
	$effect(() => {
		theme = readTheme();
		const mo = new MutationObserver(() => (theme = readTheme()));
		mo.observe(document.documentElement, { attributes: true, attributeFilter: ['data-theme'] });
		return () => mo.disconnect();
	});
	function toggleTheme() {
		const next = readTheme() === 'dark' ? 'light' : 'dark';
		theme = next;
		document.documentElement.setAttribute('data-theme', next === 'dark' ? 'qt-dark' : 'qt-light');
		try {
			localStorage.setItem('qt-theme', next);
		} catch {
			/* private mode: live with it for this page view */
		}
	}
	// The command palette's "Toggle theme" action raises this.
	$effect(() => {
		const h = () => toggleTheme();
		window.addEventListener('qt-toggle-theme', h);
		return () => window.removeEventListener('qt-toggle-theme', h);
	});

	// Close the mobile drawer after a navigation. The desktop sidebar stays
	// open through lg:drawer-open regardless of this flag.
	$effect(() => {
		void page.url.pathname;
		menuOpen = false;
	});

	// A new avatar URL deserves a fresh attempt.
	$effect(() => {
		void avatarUrl;
		avatarFailed = false;
	});

	function onWindowKeydown(event: KeyboardEvent) {
		if (event.key === 'Escape') menuOpen = false;
	}

	const initial = $derived((user?.name || user?.email || '?').slice(0, 1).toUpperCase());
	const navigatingNow = $derived(navigating.to !== null);
</script>

<svelte:window onkeydown={onWindowKeydown} />

{#snippet themeToggle()}
	<button
		type="button"
		class="btn btn-ghost btn-sm btn-circle"
		onclick={toggleTheme}
		aria-label={theme === 'dark' ? 'Switch to light theme' : 'Switch to dark theme'}
		title={theme === 'dark' ? 'Light mode' : 'Dark mode'}
	>
		<Icon name={theme === 'dark' ? 'sun' : 'moon'} class="size-4" />
	</button>
{/snippet}

{#if authShell}
	<!-- Standalone shell for signed-out routes: no sidebar column to leave empty. -->
	<div class="flex min-h-screen flex-col bg-base-200">
		<a
			class="btn btn-primary btn-sm absolute left-2 top-2 z-50 -translate-y-20 focus:translate-y-0 transition-transform"
			href="#main">Skip to content</a
		>
		<header class="navbar border-b border-base-300 bg-base-100">
			<div class="navbar-start">
				<a class="btn btn-ghost text-lg font-bold tracking-tight" href="/">
					<span class="text-primary">quik</span>ticket
				</a>
			</div>
			<div class="navbar-end">
				{@render themeToggle()}
			</div>
		</header>
		<main id="main" tabindex="-1" class="flex flex-1 items-center justify-center px-4 py-10 focus:outline-none">
			<div class="w-full max-w-md">
				{@render children()}
			</div>
		</main>
	</div>
{:else}
	{#if navigatingNow}
		<div
			class="pointer-events-none fixed inset-x-0 top-0 z-[90] h-0.5 overflow-hidden bg-primary/15"
			role="progressbar"
			aria-label="Loading page"
		>
			<div class="qt-progress h-full w-1/3 bg-primary"></div>
		</div>
	{/if}

	<div class="drawer lg:drawer-open">
		<input id="nav-drawer" type="checkbox" class="drawer-toggle" bind:checked={menuOpen} tabindex="-1" />
		<div class="drawer-content min-h-screen bg-base-200 flex flex-col">
			<a
				class="btn btn-primary btn-sm absolute left-2 top-2 z-50 -translate-y-20 focus:translate-y-0 transition-transform"
				href="#main">Skip to content</a
			>
			{#if apiOnline === false && !bannerDismissed}
				<div role="alert" class="alert alert-warning rounded-none py-2 text-sm">
					<Icon name="alert-triangle" class="size-4 shrink-0" />
					<span class="flex-1">Backend API is currently unreachable — showing cached/degraded view</span>
					<button
						type="button"
						class="btn btn-ghost btn-xs btn-square"
						aria-label="Dismiss warning"
						onclick={() => (bannerDismissed = true)}
					>
						<Icon name="x" class="size-3.5" />
					</button>
				</div>
			{/if}
			<header class="navbar sticky top-0 z-20 border-b border-base-300 bg-base-100">
				<div class="navbar-start gap-1">
					<button
						type="button"
						class="btn btn-ghost btn-sm lg:hidden"
						aria-label="Navigation menu"
						aria-expanded={menuOpen}
						aria-controls="nav-drawer"
						onclick={() => (menuOpen = !menuOpen)}
					>
						<Icon name="menu" class="size-4" />
					</button>
					<a class="btn btn-ghost text-lg font-bold tracking-tight" href="/">
						<span class="text-primary">quik</span>ticket
					</a>
				</div>
				<div class="navbar-end gap-2">
					{#if user}
						<button
							type="button"
							class="btn btn-ghost btn-sm gap-2 border border-base-300 normal-case font-normal opacity-80"
							onclick={() => window.dispatchEvent(new Event('qt-palette'))}
							title="Search and jump (Ctrl+K)"
						>
							<Icon name="search" class="size-4" />
							<span class="hidden md:inline">Search…</span>
							<kbd class="kbd kbd-xs">⌘</kbd><kbd class="kbd kbd-xs">K</kbd>
						</button>
					{/if}
					{@render themeToggle()}
					{#if user}
						<NotificationBell
							apiBase={data.apiPublic}
							csrf={data.csrf}
							initialItems={data.inbox?.items ?? []}
							initialUnread={data.inbox?.unread ?? 0}
						/>
						<div class="dropdown dropdown-end">
							<div tabindex="0" role="button" class="btn btn-ghost btn-sm gap-2" aria-label="Account menu">
								<span class="avatar {avatarUrl && !avatarFailed ? '' : 'placeholder'}">
									{#if avatarUrl && !avatarFailed}
										<div class="w-6 rounded-full">
											<img
												src={avatarUrl}
												alt=""
												width="24"
												height="24"
												referrerpolicy="no-referrer"
												onerror={() => (avatarFailed = true)}
											/>
										</div>
									{:else}
										<div class="bg-primary text-primary-content rounded-full w-6">
											<span class="text-xs">{initial}</span>
										</div>
									{/if}
								</span>
								<span class="hidden sm:inline">{user.name || user.email}</span>
								<span class="badge badge-primary badge-outline badge-xs">{role}</span>
							</div>
							<ul class="dropdown-content menu qt-popover z-[80] mt-2 w-64 p-2">
								<li><span class="font-semibold break-all">{user.email}</span></li>
								<li><span class="opacity-70">tenant: {user.tenant}</span></li>
								<li><span class="opacity-70">via: {user.via}</span></li>
								<li><span class="font-mono opacity-70">{build?.version ?? 'dev'}</span></li>
								<li><a href="/profile">Profile</a></li>
								<li>
									<form method="POST" action="/login?/logout" class="w-full">
										<button type="submit" class="btn btn-ghost btn-sm w-full justify-start">Sign out</button>
									</form>
								</li>
							</ul>
						</div>
					{:else}
						<a class="btn btn-primary btn-sm" href="/login">Sign in</a>
					{/if}
				</div>
			</header>

			<main id="main" tabindex="-1" class="flex-1 px-6 py-6 focus:outline-none">
				{@render children()}
			</main>
		</div>
		<!-- Above the sticky bar (z-20) while the drawer is open on small screens. -->
		<div class="drawer-side" style="z-index: 40">
			<label for="nav-drawer" aria-label="Close menu" class="drawer-overlay"></label>
			<aside class="flex w-60 min-h-full flex-col bg-base-100 border-r border-base-300">
				<nav aria-label="Primary" class="flex-1">
					{#each navGroups as group (group.label)}
						{#if user && group.items.some((i) => isNavVisible(i, role))}
							<p class="px-3 pt-3 text-xs uppercase tracking-wide text-base-content/50">{group.label}</p>
							<ul class="menu menu-sm">
								{#each group.items as item (item.href)}
									{#if isNavVisible(item, role)}
										<li>
											<a
												href={item.href}
												aria-current={isNavActive(item.href, page.url.pathname) ? 'page' : undefined}
												onclick={() => (menuOpen = false)}
											>
												<Icon name={item.icon} class="size-4 shrink-0" />
												{item.label}
											</a>
										</li>
									{/if}
								{/each}
							</ul>
						{/if}
					{/each}
				</nav>
				{#if user}
					<div class="border-t border-base-300 p-3 text-xs">
						<div class="flex items-center gap-2">
							<span
								class="size-2 shrink-0 rounded-full {apiOnline === false ? 'bg-error' : 'bg-success'}"
								aria-hidden="true"
							></span>
							<span class="opacity-70">{apiOnline === false ? 'API unreachable' : 'API connected'}</span>
							<span class="ml-auto font-mono opacity-50" title="Build version">{build?.version ?? 'dev'}</span>
						</div>
						<div class="mt-2 flex gap-1">
							<a
								class="btn btn-ghost btn-xs flex-1 gap-1"
								href="/notifications"
								onclick={() => (menuOpen = false)}
							>
								<Icon name="bell" class="size-3.5" />Inbox
							</a>
							<a class="btn btn-ghost btn-xs flex-1 gap-1" href="/profile" onclick={() => (menuOpen = false)}>
								<Icon name="user" class="size-3.5" />Profile
							</a>
						</div>
					</div>
				{/if}
			</aside>
		</div>
	</div>

	{#if user}
		<CommandPalette isStaff={role !== 'requester'} {role} apiBase={data.apiPublic} />
	{/if}
{/if}

<Toaster />
<ConfirmDialog />

<style>
	.qt-progress {
		animation: qt-progress 1.1s ease-in-out infinite;
	}
	@keyframes qt-progress {
		0% {
			transform: translateX(-100%);
		}
		100% {
			transform: translateX(300%);
		}
	}
	@media (prefers-reduced-motion: reduce) {
		.qt-progress {
			animation: none;
			width: 100%;
		}
	}
</style>
