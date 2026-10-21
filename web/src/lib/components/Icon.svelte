<script lang="ts">
	// Static SVG paths only. Do not build markup from a string.
	type Name =
		| 'menu'
		| 'sun'
		| 'moon'
		| 'search'
		| 'bell'
		| 'plus'
		| 'list'
		| 'board'
		| 'x'
		| 'chevron'
		| 'home'
		| 'ticket'
		| 'inbox'
		| 'clock'
		| 'git-pull'
		| 'bug'
		| 'flame'
		| 'phone'
		| 'lifebuoy'
		| 'shopping-bag'
		| 'package'
		| 'book'
		| 'chart'
		| 'server'
		| 'shield'
		| 'rocket'
		| 'check'
		| 'alert-triangle'
		| 'info'
		| 'filter'
		| 'sort'
		| 'edit'
		| 'trash'
		| 'copy'
		| 'external-link'
		| 'user'
		| 'users'
		| 'settings'
		| 'log-out'
		| 'refresh'
		| 'more'
		| 'calendar'
		| 'lock'
		| 'eye'
		| 'sparkles'
		| 'download'
		| 'arrow-left'
		| 'arrow-right'
		| 'sliders'
		| 'key'
		| 'webhook';

	interface Props {
		name: Name;
		class?: string;
	}

	let { name, class: cls = 'size-4' }: Props = $props();
</script>

<svg
	class={cls}
	viewBox="0 0 24 24"
	fill="none"
	stroke="currentColor"
	stroke-width="2"
	stroke-linecap="round"
	stroke-linejoin="round"
	aria-hidden="true"
>
	{#if name === 'menu'}
		<path d="M4 6h16M4 12h16M4 18h16" />
	{:else if name === 'sun'}
		<circle cx="12" cy="12" r="4" />
		<path d="M12 2v2M12 20v2M4.9 4.9l1.4 1.4M17.7 17.7l1.4 1.4M2 12h2M20 12h2M4.9 19.1l1.4-1.4M17.7 6.3l1.4-1.4" />
	{:else if name === 'moon'}
		<path d="M21 14.5A8.5 8.5 0 1 1 9.5 3 7 7 0 0 0 21 14.5z" />
	{:else if name === 'search'}
		<circle cx="11" cy="11" r="7" />
		<path d="m20 20-3.5-3.5" />
	{:else if name === 'bell'}
		<path d="M6 8a6 6 0 0 1 12 0c0 7 3 7 3 9H3c0-2 3-2 3-9" />
		<path d="M10 21a2 2 0 0 0 4 0" />
	{:else if name === 'plus'}
		<path d="M12 5v14M5 12h14" />
	{:else if name === 'list'}
		<path d="M8 6h13M8 12h13M8 18h13M3 6h.01M3 12h.01M3 18h.01" />
	{:else if name === 'board'}
		<path d="M4 4h6v7H4zM14 4h6v4h-6zM14 12h6v8h-6zM4 15h6v5H4z" />
	{:else if name === 'x'}
		<path d="M6 6l12 12M18 6 6 18" />
	{:else if name === 'chevron'}
		<path d="m9 6 6 6-6 6" />
	{:else if name === 'home'}
		<path d="m3 11 9-8 9 8" />
		<path d="M5 10v10h5v-6h4v6h5V10" />
	{:else if name === 'ticket'}
		<path d="M3 9a2 2 0 0 0 0 6v3h18v-3a2 2 0 0 1 0-6V6H3z" />
		<path d="M13 6v12" stroke-dasharray="2 3" />
	{:else if name === 'inbox'}
		<path d="M22 12h-6l-2 3h-4l-2-3H2" />
		<path d="M5.5 5h13l3.5 7v6a2 2 0 0 1-2 2H4a2 2 0 0 1-2-2v-6z" />
	{:else if name === 'clock'}
		<circle cx="12" cy="12" r="9" />
		<path d="M12 7v5l3 2" />
	{:else if name === 'git-pull'}
		<circle cx="6" cy="6" r="2.5" />
		<circle cx="6" cy="18" r="2.5" />
		<circle cx="18" cy="18" r="2.5" />
		<path d="M6 8.5v7M18 15.5V9a3 3 0 0 0-3-3h-3" />
		<path d="m14 3-3 3 3 3" />
	{:else if name === 'bug'}
		<path d="M9 8a3 3 0 0 1 6 0v1H9z" />
		<path d="M7 9h10v5a5 5 0 0 1-10 0z" />
		<path d="M12 14v6M3 13h4M17 13h4M4 6l3 2M20 6l-3 2M4 20l3-3M20 20l-3-3" />
	{:else if name === 'flame'}
		<path d="M12 3c1 3 5 5 5 10a5 5 0 0 1-10 0c0-2 1-3 2-4 0 2 1 3 2 3 0-3-1-6 1-9z" />
	{:else if name === 'phone'}
		<path d="M5 4h4l2 5-2.5 1.5a11 11 0 0 0 5 5L15 13l5 2v4a2 2 0 0 1-2 2A16 16 0 0 1 3 6a2 2 0 0 1 2-2z" />
	{:else if name === 'lifebuoy'}
		<circle cx="12" cy="12" r="9" />
		<circle cx="12" cy="12" r="3.5" />
		<path d="m5.6 5.6 3.9 3.9M14.5 14.5l3.9 3.9M18.4 5.6l-3.9 3.9M9.5 14.5l-3.9 3.9" />
	{:else if name === 'shopping-bag'}
		<path d="M5 8h14l-1 12H6z" />
		<path d="M9 8V6a3 3 0 0 1 6 0v2" />
	{:else if name === 'package'}
		<path d="m12 3 8 4.5v9L12 21l-8-4.5v-9z" />
		<path d="m4 7.5 8 4.5 8-4.5M12 12v9" />
	{:else if name === 'book'}
		<path d="M4 5a2 2 0 0 1 2-2h13v16H6a2 2 0 0 0-2 2z" />
		<path d="M4 19V5M8 7h7" />
	{:else if name === 'chart'}
		<path d="M3 3v18h18" />
		<path d="M8 17v-5M13 17V8M18 17v-9" />
	{:else if name === 'server'}
		<rect x="3" y="4" width="18" height="7" rx="1.5" />
		<rect x="3" y="13" width="18" height="7" rx="1.5" />
		<path d="M7 7.5h.01M7 16.5h.01" />
	{:else if name === 'shield'}
		<path d="M12 3 5 6v6c0 4.5 3 7.5 7 9 4-1.5 7-4.5 7-9V6z" />
	{:else if name === 'rocket'}
		<path d="M12 15c-3-2-4-5-3-9 2-2 4-3 6-3 1 2 1 4 0 7 0 0-1 3-3 5z" />
		<path d="M9 14l-4 1 2-4M13 18l-1 4 4-2M14.5 8.5h.01" />
	{:else if name === 'check'}
		<path d="m5 12.5 4.5 4.5L19 7" />
	{:else if name === 'alert-triangle'}
		<path d="M10.3 4 2.5 18a2 2 0 0 0 1.7 3h15.6a2 2 0 0 0 1.7-3L13.7 4a2 2 0 0 0-3.4 0z" />
		<path d="M12 9.5v4M12 17h.01" />
	{:else if name === 'info'}
		<circle cx="12" cy="12" r="9" />
		<path d="M12 11v5M12 8h.01" />
	{:else if name === 'filter'}
		<path d="M3 5h18l-7 8v6l-4 2v-8z" />
	{:else if name === 'sort'}
		<path d="M8 4v16M4 16l4 4 4-4M16 20V4M12 8l4-4 4 4" />
	{:else if name === 'edit'}
		<path d="M4 20h4L19 9a2.8 2.8 0 0 0-4-4L4 16z" />
		<path d="m13.5 6.5 4 4" />
	{:else if name === 'trash'}
		<path d="M4 7h16M10 11v6M14 11v6" />
		<path d="M6 7l1 13h10l1-13M9 7V4h6v3" />
	{:else if name === 'copy'}
		<rect x="9" y="9" width="11" height="11" rx="2" />
		<path d="M5 15V6a2 2 0 0 1 2-2h9" />
	{:else if name === 'external-link'}
		<path d="M14 4h6v6M20 4l-9 9" />
		<path d="M18 14v5a1 1 0 0 1-1 1H5a1 1 0 0 1-1-1V7a1 1 0 0 1 1-1h5" />
	{:else if name === 'user'}
		<circle cx="12" cy="8" r="4" />
		<path d="M4 21a8 8 0 0 1 16 0" />
	{:else if name === 'users'}
		<circle cx="9" cy="8" r="3.5" />
		<path d="M2.5 20a6.5 6.5 0 0 1 13 0" />
		<path d="M16 4.7a3.5 3.5 0 0 1 0 6.6M18 14a6.5 6.5 0 0 1 3.5 6" />
	{:else if name === 'settings'}
		<circle cx="12" cy="12" r="3" />
		<path
			d="M19.4 15a1.7 1.7 0 0 0 .3 1.9l.1.1a2 2 0 1 1-2.8 2.8l-.1-.1a1.7 1.7 0 0 0-1.9-.3 1.7 1.7 0 0 0-1 1.5V21a2 2 0 1 1-4 0v-.1a1.7 1.7 0 0 0-1.1-1.5 1.7 1.7 0 0 0-1.9.3l-.1.1a2 2 0 1 1-2.8-2.8l.1-.1a1.7 1.7 0 0 0 .3-1.9 1.7 1.7 0 0 0-1.5-1H3a2 2 0 1 1 0-4h.1a1.7 1.7 0 0 0 1.5-1.1 1.7 1.7 0 0 0-.3-1.9l-.1-.1a2 2 0 1 1 2.8-2.8l.1.1a1.7 1.7 0 0 0 1.9.3H9a1.7 1.7 0 0 0 1-1.5V3a2 2 0 1 1 4 0v.1a1.7 1.7 0 0 0 1 1.5 1.7 1.7 0 0 0 1.9-.3l.1-.1a2 2 0 1 1 2.8 2.8l-.1.1a1.7 1.7 0 0 0-.3 1.9V9a1.7 1.7 0 0 0 1.5 1H21a2 2 0 1 1 0 4h-.1a1.7 1.7 0 0 0-1.5 1z"
		/>
	{:else if name === 'log-out'}
		<path d="M9 4H5a1 1 0 0 0-1 1v14a1 1 0 0 0 1 1h4" />
		<path d="M16 8l4 4-4 4M20 12H9" />
	{:else if name === 'refresh'}
		<path d="M20 11a8 8 0 0 0-14.5-3.5L4 9" />
		<path d="M4 4v5h5M4 13a8 8 0 0 0 14.5 3.5L20 15M20 20v-5h-5" />
	{:else if name === 'more'}
		<path d="M5 12h.01M12 12h.01M19 12h.01" stroke-width="3" />
	{:else if name === 'calendar'}
		<rect x="3" y="5" width="18" height="16" rx="2" />
		<path d="M3 10h18M8 3v4M16 3v4" />
	{:else if name === 'lock'}
		<rect x="5" y="11" width="14" height="10" rx="2" />
		<path d="M8 11V8a4 4 0 0 1 8 0v3M12 15v2" />
	{:else if name === 'eye'}
		<path d="M2 12s3.5-7 10-7 10 7 10 7-3.5 7-10 7S2 12 2 12z" />
		<circle cx="12" cy="12" r="3" />
	{:else if name === 'sparkles'}
		<path d="M10 3l1.8 5.2L17 10l-5.2 1.8L10 17l-1.8-5.2L3 10l5.2-1.8z" />
		<path d="M18 15l.8 2.2L21 18l-2.2.8L18 21l-.8-2.2L15 18l2.2-.8z" />
	{:else if name === 'download'}
		<path d="M12 4v11M7 11l5 5 5-5M4 20h16" />
	{:else if name === 'arrow-left'}
		<path d="M20 12H5M11 6l-6 6 6 6" />
	{:else if name === 'arrow-right'}
		<path d="M4 12h15M13 6l6 6-6 6" />
	{:else if name === 'sliders'}
		<path d="M4 6h10M18 6h2M4 12h2M10 12h10M4 18h12" />
		<circle cx="16" cy="6" r="2" />
		<circle cx="8" cy="12" r="2" />
		<circle cx="18" cy="18" r="2" />
	{:else if name === 'key'}
		<circle cx="8" cy="15" r="4" />
		<path d="m11 12 9-9M16 7l3 3M14 9l2 2" />
	{:else if name === 'webhook'}
		<circle cx="12" cy="6" r="2.5" />
		<circle cx="6" cy="17" r="2.5" />
		<circle cx="18" cy="17" r="2.5" />
		<path d="M10.8 8.3 7.2 14.7M8.5 17H15.5M13.2 8.3l3.6 6.4" />
	{/if}
</svg>
