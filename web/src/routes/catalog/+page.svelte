<script lang="ts">
	import { enhance } from '$app/forms';
	import { enhanceForm } from '#lib/enhance';
	import type { ActionData, PageData } from './$types';
	import type { CatalogCard, FormField, ManageCategory, ManageItem } from './+page.server';
	import PageHeader from '#lib/components/PageHeader.svelte';

	interface Props {
		data: PageData;
		form: ActionData;
	}

	let { data, form }: Props = $props();

	interface CartLine {
		item: string;
		quantity: number;
		form_data: Record<string, unknown>;
	}

	let drafts = $state<Record<string, Record<string, string>>>({});
	let qty = $state<Record<string, number>>({});
	let cart = $state<CartLine[]>([]);
	let notice = $state('');
	let categoryFilter = $state('All');

	const categories = $derived([...new Set(data.items.map((it) => it.category))]);

	const grouped = $derived.by(() => {
		const map = new Map<string, CatalogCard[]>();
		for (const it of data.items) {
			if (categoryFilter !== 'All' && it.category !== categoryFilter) continue;
			const list = map.get(it.category) ?? [];
			list.push(it);
			map.set(it.category, list);
		}
		return [...map.entries()];
	});

	const linesJSON = $derived(JSON.stringify(cart));
	const total = $derived(cart.reduce((n, l) => {
		const item = data.items.find((i) => i.name === l.item);
		return n + (item?.price_cents ?? 0) * l.quantity;
	}, 0));

	function price(cents: number): string {
		return cents ? `$${(cents / 100).toFixed(2)}` : 'no charge';
	}

	function setField(itemName: string, key: string, v: string) {
		// spread, never structuredClone: $state values are proxies and
		// structuredClone throws DataCloneError on them, silently killing
		// every keystroke (only visible in the console, or in e2e).
		const d = { ...(drafts[itemName] ?? {}) };
		d[key] = v;
		drafts = { ...drafts, [itemName]: d };
	}

	function quantityOf(name: string): number {
		const n = qty[name];
		return n >= 1 && n <= 20 ? n : 1;
	}

	function setQty(name: string, raw: number) {
		const n = Number.isFinite(raw) ? Math.trunc(raw) : 1;
		qty = { ...qty, [name]: Math.min(20, Math.max(1, n)) };
	}

	function fieldValue(itemName: string, f: FormField): string {
		return drafts[itemName]?.[f.key] ?? f.default ?? '';
	}

	function addToCart(item: CatalogCard) {
		notice = '';
		const d = drafts[item.name] ?? {};
		const formData: Record<string, unknown> = {};
		for (const f of item.fields) {
			const raw = d[f.key] ?? f.default ?? '';
			if (f.required && raw === '') {
				notice = `${item.name}: "${f.label}" is required.`;
				return;
			}
			if (raw === '') continue;
			if (f.type === 'number' || f.type === 'integer') formData[f.key] = Number(raw);
			else if (f.type === 'boolean') formData[f.key] = raw === 'true';
			else formData[f.key] = raw;
		}
		cart = [...cart, { item: item.name, quantity: quantityOf(item.name), form_data: formData }];
		drafts[item.name] = {};
		qty = { ...qty, [item.name]: 1 };
	}

	function removeLine(idx: number) {
		cart = cart.filter((_, i) => i !== idx);
	}

	function lineSummary(line: CartLine): string {
		const item = data.items.find((i) => i.name === line.item);
		return Object.entries(line.form_data)
			.map(([k, v]) => {
				const label = item?.fields.find((f) => f.key === k)?.label ?? k.replaceAll('_', ' ');
				return `${label}: ${v}`;
			})
			.join(', ');
	}

	function inputKind(f: FormField): string {
		if (f.format === 'date' || f.format === 'email') return f.format;
		if (f.type === 'number' || f.type === 'integer') return 'number';
		return 'text';
	}

	function isLongText(f: FormField): boolean {
		return f.format === 'textarea';
	}

	const emptySchema = '{\n  "type": "object",\n  "properties": {}\n}';
</script>

<svelte:head>
	<title>Catalog · quikticket</title>
</svelte:head>

<PageHeader
	title="Request catalog"
	description="Order hardware, software and services. Items requiring sign-off wait for your manager."
>
	{#snippet actions()}
		<a class="btn btn-ghost btn-sm" href="/orders">My requests →</a>
	{/snippet}
</PageHeader>

{#if data.denied}
	<div class="alert alert-warning">The catalog is not available for your role.</div>
{:else if data.items.length === 0}
	<div class="alert">The catalog is empty.</div>
{/if}

{#if form?.error}
	<div class="alert alert-error mb-4">{form.error}</div>
{:else if form?.ok}
	<div class="alert alert-success mb-4">{form.ok}</div>
{/if}

{#if data.publisher}
	<div class="card bg-base-100 shadow-sm mb-6">
		<div class="card-body p-4 gap-4">
			<div>
				<h2 class="card-title text-base">Publish</h2>
				<p class="text-sm opacity-70">Saved categories and items show up in the catalog for people who can order them.</p>
			</div>

			<details class="border rounded-lg">
				<summary class="p-3 cursor-pointer text-sm font-semibold">New category</summary>
				<div class="border-t p-3">
					{@render categoryForm(null)}
				</div>
			</details>
			{#each data.categories as c (c.name)}
				<details class="border rounded-lg">
					<summary class="flex flex-wrap items-center gap-2 p-3 cursor-pointer text-sm">
						{#if c.icon}<span>{c.icon}</span>{/if}
						<span class="font-semibold">{c.name}</span>
						<span class="badge badge-ghost badge-sm">sort {c.sort_order}</span>
					</summary>
					<div class="border-t p-3">
						{@render categoryForm(c)}
					</div>
				</details>
			{/each}

			<details class="border rounded-lg">
				<summary class="p-3 cursor-pointer text-sm font-semibold">New item</summary>
				<div class="border-t p-3">
					{@render itemForm(null)}
				</div>
			</details>
			{#each data.manageItems as it (it.id)}
				<details class="border rounded-lg">
					<summary class="flex flex-wrap items-center gap-2 p-3 cursor-pointer text-sm">
						{#if it.icon}<span>{it.icon}</span>{/if}
						<span class="font-semibold">{it.name}</span>
						{#if it.category}<span class="badge badge-outline badge-sm">{it.category}</span>{/if}
					</summary>
					<div class="border-t p-3">
						{@render itemForm(it)}
					</div>
				</details>
			{/each}
		</div>
	</div>
{/if}
{#if notice}
	<div class="alert alert-warning mb-4">{notice}</div>
{/if}

{#if categories.length > 0}
	<div class="mb-4 flex flex-wrap gap-2" role="tablist" aria-label="Catalog categories">
		<button
			type="button"
			class="btn btn-sm {categoryFilter === 'All' ? 'btn-primary' : 'btn-ghost'}"
			aria-pressed={categoryFilter === 'All'}
			onclick={() => (categoryFilter = 'All')}>All</button
		>
		{#each categories as c (c)}
			<button
				type="button"
				class="btn btn-sm {categoryFilter === c ? 'btn-primary' : 'btn-ghost'}"
				aria-pressed={categoryFilter === c}
				onclick={() => (categoryFilter = c)}>{c}</button
			>
		{/each}
	</div>
{/if}

<div class="grid gap-6 lg:grid-cols-[1fr_320px]">
	<div class="space-y-8">
		{#each grouped as [category, items] (category)}
			<section>
				<h2 class="mb-3 text-lg font-semibold">{category}</h2>
				<div class="grid gap-4 md:grid-cols-2">
					{#each items as item (item.id)}
						<div class="card bg-base-100 shadow-sm">
							<div class="card-body gap-2">
								<div class="flex items-start justify-between gap-2">
									<h3 class="card-title text-base">
										{#if item.icon}<span>{item.icon}</span>{/if}
										{item.name}
									</h3>
									<div class="flex gap-1">
										<span class="badge badge-outline badge-sm">{price(item.price_cents)}</span>
										{#if item.approval_required}
											<span class="badge badge-warning badge-sm">approval</span>
										{/if}
									</div>
								</div>
								{#if item.description}
									<p class="text-sm opacity-80">{item.description}</p>
								{/if}
								{#if item.tasks.length}
									<p class="text-xs opacity-60">Fulfilment: {item.tasks.join(' → ')}</p>
								{/if}

								{#if item.entitled}
									{#if item.fields.length}
										<div class="mt-2 space-y-2 border-t border-base-200 pt-3">
											{#each item.fields as f (f.key)}
												<label class="form-control block text-xs">
													<span class="label-text font-semibold">
														{f.label}{#if f.required}<span class="text-error">*</span>{/if}
													</span>
													{#if f.description}
														<span class="mb-1 block text-xs opacity-60">{f.description}</span>
													{/if}
													{#if f.enum}
														<select
															class="select select-sm select-bordered w-full"
															value={fieldValue(item.name, f)}
															oninput={(e) => setField(item.name, f.key, (e.target as HTMLSelectElement).value)}
														>
															<option value="">— choose —</option>
															{#each f.enum as opt (opt)}
																<option value={opt}>{opt}</option>
															{/each}
														</select>
													{:else if f.type === 'boolean'}
														<select
															class="select select-sm select-bordered w-full"
															value={fieldValue(item.name, f)}
															oninput={(e) => setField(item.name, f.key, (e.target as HTMLSelectElement).value)}
														>
															<option value="">— choose —</option>
															<option value="true">yes</option>
															<option value="false">no</option>
														</select>
													{:else if isLongText(f)}
														<textarea
															class="textarea textarea-sm textarea-bordered w-full"
															rows="3"
															value={fieldValue(item.name, f)}
															oninput={(e) => setField(item.name, f.key, (e.target as HTMLTextAreaElement).value)}
														></textarea>
													{:else}
														<input
															class="input input-sm input-bordered w-full"
															type={inputKind(f)}
															min={f.minimum}
															max={f.maximum}
															step={f.type === 'integer' ? 1 : undefined}
															value={fieldValue(item.name, f)}
															oninput={(e) => setField(item.name, f.key, (e.target as HTMLInputElement).value)}
														/>
													{/if}
												</label>
											{/each}
										</div>
										<div class="mt-1 flex flex-wrap items-center gap-2">
											<span class="label-text text-xs font-semibold">Quantity</span>
											<button type="button" class="btn btn-xs" disabled={quantityOf(item.name) <= 1} onclick={() => setQty(item.name, quantityOf(item.name) - 1)} aria-label="Decrease quantity">−</button>
											<input
												class="input input-xs input-bordered w-16"
												type="number"
												min="1"
												max="20"
												aria-label="Quantity"
												value={quantityOf(item.name)}
												oninput={(e) => setQty(item.name, Number((e.target as HTMLInputElement).value))}
											/>
											<button type="button" class="btn btn-xs" disabled={quantityOf(item.name) >= 20} onclick={() => setQty(item.name, quantityOf(item.name) + 1)} aria-label="Increase quantity">+</button>
										</div>
										<button class="btn btn-primary btn-sm mt-1 self-start" onclick={() => addToCart(item)}>
											Add to cart
										</button>
									{:else}
										<div class="mt-1 flex flex-wrap items-center gap-2">
											<span class="label-text text-xs font-semibold">Quantity</span>
											<button type="button" class="btn btn-xs" disabled={quantityOf(item.name) <= 1} onclick={() => setQty(item.name, quantityOf(item.name) - 1)} aria-label="Decrease quantity">−</button>
											<input
												class="input input-xs input-bordered w-16"
												type="number"
												min="1"
												max="20"
												aria-label="Quantity"
												value={quantityOf(item.name)}
												oninput={(e) => setQty(item.name, Number((e.target as HTMLInputElement).value))}
											/>
											<button type="button" class="btn btn-xs" disabled={quantityOf(item.name) >= 20} onclick={() => setQty(item.name, quantityOf(item.name) + 1)} aria-label="Increase quantity">+</button>
										</div>
										<button class="btn btn-primary btn-sm mt-1 self-start" onclick={() => addToCart(item)}>
											Add to cart
										</button>
									{/if}
								{:else}
									<p class="text-xs text-warning">Not available for your role.</p>
								{/if}
							</div>
						</div>
					{/each}
				</div>
			</section>
		{/each}
	</div>

	<aside class="lg:sticky lg:top-6 lg:self-start">
		<div class="card bg-base-100 shadow-sm">
			<div class="card-body gap-3">
				<h2 class="card-title text-base">Cart ({cart.length})</h2>
				{#if cart.length === 0}
					<p class="text-sm opacity-60">Nothing selected yet.</p>
				{:else}
					<ul class="divide-y divide-base-200 text-sm">
						{#each cart as line, i (i)}
							<li class="flex items-start justify-between gap-2 py-2">
								<div class="min-w-0">
									<div class="truncate font-medium">
										{line.item}{#if line.quantity > 1} ×{line.quantity}{/if}
									</div>
									{#if lineSummary(line)}
										<p class="text-xs opacity-70">{lineSummary(line)}</p>
									{/if}
								</div>
								<button class="btn btn-ghost btn-xs" onclick={() => removeLine(i)}>remove</button>
							</li>
						{/each}
					</ul>
					<p class="text-sm">
						Estimated total: <span class="font-semibold">{price(total)}</span>
					</p>
				{/if}
				<form method="POST" action="?/order" class="space-y-2" use:enhance={enhanceForm()}>
					<input type="hidden" name="lines" value={linesJSON} />
					<textarea
						name="reason"
						class="textarea textarea-sm textarea-bordered w-full"
						rows="3"
						placeholder="Business reason (shared across all lines)"
					></textarea>
					<button class="btn btn-primary btn-sm w-full" disabled={cart.length === 0}>Place order</button>
				</form>
			</div>
		</div>
	</aside>
</div>

{#snippet categoryForm(c: ManageCategory | null)}
	<form class="space-y-2 text-sm" method="POST" action="?/category" use:enhance={enhanceForm({ reset: false })}>
		{#if c}
			<input type="hidden" name="name" value={c.name} />
		{:else}
			<label class="form-control">
				<span class="label-text">Name *</span>
				<input class="input input-sm input-bordered" name="name" required placeholder="IT Support" />
			</label>
		{/if}
		<div class="grid gap-2 sm:grid-cols-3">
			<label class="form-control sm:col-span-2">
				<span class="label-text">Description</span>
				<input class="input input-sm input-bordered" name="description" value={c?.description ?? ''} />
			</label>
			<label class="form-control">
				<span class="label-text">Icon</span>
				<input class="input input-sm input-bordered" name="icon" value={c?.icon ?? ''} placeholder="💻" />
			</label>
		</div>
		<label class="form-control w-32">
			<span class="label-text">Sort</span>
			<input class="input input-sm input-bordered" type="number" name="sort_order" value={c?.sort_order ?? 0} />
		</label>
		<p class="text-xs opacity-60">Saving an existing name updates that category.</p>
		<button class="btn btn-sm btn-primary" type="submit">{c ? 'Save category' : 'Create category'}</button>
	</form>
{/snippet}

{#snippet itemForm(it: ManageItem | null)}
	<form class="space-y-3 text-sm" method="POST" action="?/item" use:enhance={enhanceForm({ reset: false })}>
		{#if it}
			<input type="hidden" name="name" value={it.name} />
		{:else}
			<label class="form-control">
				<span class="label-text">Name *</span>
				<input class="input input-sm input-bordered" name="name" required placeholder="New Laptop" />
			</label>
		{/if}
		<div class="grid gap-2 sm:grid-cols-2">
			<label class="form-control">
				<span class="label-text">Category</span>
				<select class="select select-sm select-bordered" name="category">
					<option value="" selected={!it?.category}>— none —</option>
					{#each data.categories as c (c.name)}
						<option value={c.name} selected={it?.category === c.name}>{c.name}</option>
					{/each}
					{#if it?.category && !data.categories.some((c) => c.name === it.category)}
						<option value={it.category} selected>{it.category}</option>
					{/if}
				</select>
			</label>
			<label class="form-control">
				<span class="label-text">Icon</span>
				<input class="input input-sm input-bordered" name="icon" value={it?.icon ?? ''} />
			</label>
			<label class="form-control sm:col-span-2">
				<span class="label-text">Description</span>
				<input class="input input-sm input-bordered" name="description" value={it?.description ?? ''} />
			</label>
			<label class="form-control">
				<span class="label-text">Price (cents)</span>
				<input class="input input-sm input-bordered" type="number" min="0" step="1" name="price_cents" value={it?.price_cents ?? 0} />
			</label>
			<label class="form-control">
				<span class="label-text">Cost center</span>
				<input class="input input-sm input-bordered" name="cost_center" value={it?.cost_center ?? ''} placeholder="IT-CAPEX" />
			</label>
			<label class="form-control">
				<span class="label-text">Generates</span>
				<select class="select select-sm select-bordered" name="generates">
					<option value="ticket" selected={!it || it.generates === 'ticket'}>ticket</option>
					<option value="change" selected={it?.generates === 'change'}>change</option>
				</select>
			</label>
			<div class="flex flex-wrap items-center gap-4 pt-6">
				<label class="flex items-center gap-2">
					<input type="checkbox" name="approval_required" class="toggle toggle-sm" checked={it ? it.approval_required : true} />
					<span>approval required</span>
				</label>
				<label class="flex items-center gap-2">
					<input type="checkbox" name="is_active" class="toggle toggle-sm" checked={it ? it.is_active : true} />
					<span>active</span>
				</label>
			</div>
		</div>
		<label class="form-control">
			<span class="label-text">Form schema</span>
			<textarea class="textarea textarea-sm textarea-bordered font-mono text-xs" name="form_schema" rows="6" value={it?.form_schema ?? emptySchema}></textarea>
			<span class="text-xs opacity-60">JSON Schema object. type must be object. Properties become the order form.</span>
		</label>
		<label class="form-control">
			<span class="label-text">Entitlements</span>
			<textarea class="textarea textarea-sm textarea-bordered font-mono text-xs" name="entitlements" rows="3" value={it?.entitlements ?? '[]'}></textarea>
			<span class="text-xs opacity-60">JSON array of {'{'}kind, ref{'}'}. kind is role, group, or manager. [] means everyone.</span>
		</label>
		<label class="form-control">
			<span class="label-text">Fulfillment</span>
			<textarea class="textarea textarea-sm textarea-bordered font-mono text-xs" name="fulfillment" rows="3" value={it?.fulfillment ?? '[]'}></textarea>
			<span class="text-xs opacity-60">JSON array of {'{'}desc{'}'} tasks. [] means none.</span>
		</label>
		<label class="form-control">
			<span class="label-text">Generate config</span>
			<textarea class="textarea textarea-sm textarea-bordered font-mono text-xs" name="generate_config" rows="2" value={it?.generate_config ?? '{}'}></textarea>
			<span class="text-xs opacity-60">JSON object. For a change, {`{"change_model":"Model name"}`}.</span>
		</label>
		<p class="text-xs opacity-60">Saving an existing name replaces that item. Unchecking active hides it from the catalog.</p>
		<button class="btn btn-sm btn-primary" type="submit">{it ? 'Save item' : 'Create item'}</button>
	</form>
{/snippet}
