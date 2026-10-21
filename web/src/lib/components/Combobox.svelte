<script lang="ts">
	// Accessible searchable select (ARIA 1.2 combobox with a listbox popup).
	// The chosen value is mirrored into a hidden <input name={name}>, so it
	// posts in a plain <form> and survives use:enhance.

	interface Option {
		value: string;
		label: string;
		sublabel?: string;
		badge?: string;
	}

	interface Props {
		options: Option[];
		name: string;
		value?: string;
		placeholder?: string;
		/** Accept free text that is not in `options`. */
		allowCustom?: boolean;
		required?: boolean;
		label?: string;
		id?: string;
		disabled?: boolean;
		class?: string;
	}

	let {
		options,
		name,
		value = $bindable(''),
		placeholder = 'Search…',
		allowCustom = false,
		required = false,
		label,
		id,
		disabled = false,
		class: cls = ''
	}: Props = $props();

	const uid = $props.id();
	const inputId = $derived(id ?? `cb-${uid}`);
	const listId = $derived(`${inputId}-list`);

	let open = $state(false);
	let query = $state('');
	let typed = $state(false); // user edited since opening: filter by query
	let active = $state(0);
	let input = $state<HTMLInputElement>();

	const selected = $derived(options.find((o) => o.value === value));

	const filtered = $derived.by(() => {
		const q = typed ? query.trim().toLowerCase() : '';
		if (!q) return options;
		return options.filter((o) =>
			`${o.label} ${o.sublabel ?? ''} ${o.value}`.toLowerCase().includes(q)
		);
	});

	// Keep the visible text in step with the bound value when not editing.
	$effect(() => {
		if (open) return;
		query = selected ? selected.label : allowCustom ? value : '';
	});

	// Native validity: a typed string that matched nothing is not a value.
	$effect(() => {
		if (!input) return;
		const invalid = !allowCustom && query.trim() !== '' && !selected;
		input.setCustomValidity(invalid ? 'Choose one of the listed options.' : '');
	});

	function choose(o: Option) {
		value = o.value;
		query = o.label;
		typed = false;
		open = false;
	}

	function onInput(e: Event & { currentTarget: HTMLInputElement }) {
		query = e.currentTarget.value;
		typed = true;
		open = true;
		active = 0;
		value = allowCustom ? query : '';
	}

	function onKeydown(e: KeyboardEvent) {
		if (e.key === 'ArrowDown') {
			e.preventDefault();
			if (!open) open = true;
			else active = Math.min(active + 1, filtered.length - 1);
		} else if (e.key === 'ArrowUp') {
			e.preventDefault();
			active = Math.max(active - 1, 0);
		} else if (e.key === 'Enter' && open) {
			e.preventDefault(); // do not submit the form while picking
			const o = filtered[active];
			if (o) choose(o);
		} else if (e.key === 'Escape' && open) {
			e.preventDefault();
			e.stopPropagation();
			open = false;
			typed = false;
		}
	}

	function onFocusOut(e: FocusEvent) {
		const next = e.relatedTarget as Node | null;
		if (next && (e.currentTarget as HTMLElement).contains(next)) return;
		open = false;
		typed = false;
	}

	$effect(() => {
		if (open && active >= filtered.length) active = Math.max(0, filtered.length - 1);
	});

	$effect(() => {
		if (!open) return;
		document.getElementById(`${inputId}-opt-${active}`)?.scrollIntoView({ block: 'nearest' });
	});
</script>

<div class="relative w-full {cls}" onfocusout={onFocusOut}>
	{#if label}
		<label class="mb-1 block text-sm font-medium" for={inputId}>
			{label}{#if required}<span class="text-error" aria-hidden="true"> *</span>{/if}
		</label>
	{/if}
	<input type="hidden" {name} {value} />
	<input
		bind:this={input}
		id={inputId}
		type="text"
		class="input input-bordered w-full"
		role="combobox"
		aria-expanded={open}
		aria-controls={listId}
		aria-autocomplete="list"
		aria-activedescendant={open && filtered[active] ? `${inputId}-opt-${active}` : undefined}
		autocomplete="off"
		{placeholder}
		{disabled}
		required={required}
		value={query}
		oninput={onInput}
		onfocus={() => (open = true)}
		onclick={() => (open = true)}
		onkeydown={onKeydown}
	/>
	{#if open}
		<ul
			id={listId}
			role="listbox"
			aria-label={label ?? placeholder}
			class="menu bg-base-100 rounded-box border-base-300 absolute z-30 mt-1 block max-h-64 w-full overflow-y-auto border p-1 shadow-lg"
		>
			{#each filtered as o, i (o.value)}
				<li role="presentation">
					<!-- svelte-ignore a11y_click_events_have_key_events -->
					<div
						id="{inputId}-opt-{i}"
						role="option"
						tabindex="-1"
						aria-selected={o.value === value}
						class="flex cursor-pointer items-center justify-between gap-2 rounded px-3 py-2 text-sm {i === active
							? 'bg-base-200'
							: ''} {o.value === value ? 'font-medium' : ''}"
						onmousedown={(e) => e.preventDefault()}
						onmouseenter={() => (active = i)}
						onclick={() => choose(o)}
					>
						<span class="min-w-0">
							<span class="block truncate">{o.label}</span>
							{#if o.sublabel}
								<span class="text-muted block truncate text-xs">{o.sublabel}</span>
							{/if}
						</span>
						{#if o.badge}
							<span class="badge badge-ghost badge-sm shrink-0">{o.badge}</span>
						{/if}
					</div>
				</li>
			{:else}
				<li class="text-muted px-3 py-2 text-sm" role="presentation">
					{allowCustom && query.trim() ? `Use “${query.trim()}”` : 'No matches'}
				</li>
			{/each}
		</ul>
	{/if}
</div>
