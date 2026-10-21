<script lang="ts">
	interface ConditionRow {
		field: string;
		op: string;
		value?: unknown;
	}

	/** A row plus a stable client-side key so {#each} survives removals/reordering. */
	interface KeyedRow extends ConditionRow {
		id: number;
	}

	interface Props {
		name?: string;
		initial?: unknown;
	}

	let { name = 'conditions', initial = [] }: Props = $props();

	const FIELDS = [
		'priority',
		'type',
		'status',
		'category',
		'subcategory',
		'source',
		'impact',
		'urgency',
		'title',
		'description',
		'tags'
	];
	const OPS = ['eq', 'ne', 'in', 'not_in', 'contains', 'has_tag', 'older_than_hours', 'set', 'empty'];

	// Operators whose value is a number. gt/lt/gte/lte are kept so rules authored through the
	// API round-trip unchanged; they are only listed for rows that already use them.
	const NUMERIC_OPS = new Set(['gt', 'lt', 'gte', 'lte', 'older_than_hours']);
	const NO_VALUE_OPS = new Set(['set', 'empty']);

	let nextId = 0;
	const newId = () => nextId++;

	function parseInitial(v: unknown): KeyedRow[] {
		if (Array.isArray(v)) {
			return v.map((r) => ({
				id: newId(),
				field: String((r as ConditionRow).field ?? 'priority'),
				op: String((r as ConditionRow).op ?? 'eq'),
				value: (r as ConditionRow).value ?? ''
			}));
		}
		if (typeof v === 'string' && v.trim()) {
			try {
				const parsed = JSON.parse(v);
				if (Array.isArray(parsed)) return parseInitial(parsed);
			} catch {
				// ignore
			}
		}
		return [];
	}

	/** Turn a numeric-looking string into a number so numeric ops stay numeric in the JSON. */
	function numeric(val: unknown): unknown {
		if (typeof val === 'number') return val;
		const str = String(val ?? '').trim();
		if (str !== '' && Number.isFinite(Number(str))) return Number(str);
		return str;
	}

	function serializeRows(list: KeyedRow[]): string {
		const clean = list.map((r) => {
			const c: Record<string, unknown> = { field: r.field, op: r.op };
			if (NO_VALUE_OPS.has(r.op)) return c;
			if (r.op === 'in' || r.op === 'not_in') {
				c.value = Array.isArray(r.value)
					? r.value
					: String(r.value ?? '')
							.split(',')
							.map((s) => s.trim())
							.filter(Boolean);
			} else if (NUMERIC_OPS.has(r.op)) {
				c.value = numeric(r.value);
			} else if (typeof r.value === 'number' || typeof r.value === 'boolean') {
				c.value = r.value; // untouched non-string value: keep its type
			} else {
				c.value = Array.isArray(r.value) ? r.value.join(', ') : String(r.value ?? '');
			}
			return c;
		});
		return JSON.stringify(clean);
	}

	// svelte-ignore state_referenced_locally
	let rows = $state<KeyedRow[]>(parseInitial(initial));
	let rawMode = $state(false);
	// svelte-ignore state_referenced_locally
	let rawText = $state(JSON.stringify(parseInitial(initial).map(({ id: _id, ...r }) => r), null, 2));
	let modeError = $state('');

	/** Returns the parsed array, or an error message. Never falls back to []. */
	function parseRaw(text: string): { rows: KeyedRow[] } | { error: string } {
		if (!text.trim()) return { rows: [] };
		let parsed: unknown;
		try {
			parsed = JSON.parse(text);
		} catch (err) {
			return { error: `Invalid JSON: ${err instanceof Error ? err.message : 'parse error'}` };
		}
		if (!Array.isArray(parsed)) return { error: 'Conditions must be a JSON array.' };
		for (const [i, r] of parsed.entries()) {
			if (!r || typeof r !== 'object' || typeof (r as ConditionRow).field !== 'string' || typeof (r as ConditionRow).op !== 'string') {
				return { error: `Condition ${i + 1} needs string "field" and "op" keys.` };
			}
		}
		return { rows: parseInitial(parsed) };
	}

	const rawError = $derived.by(() => {
		if (!rawMode) return '';
		const res = parseRaw(rawText);
		return 'error' in res ? res.error : '';
	});

	const serialized = $derived(rawMode ? rawText : serializeRows(rows));

	function toggleMode() {
		modeError = '';
		if (!rawMode) {
			rawText = JSON.stringify(JSON.parse(serializeRows(rows)), null, 2);
			rawMode = true;
			return;
		}
		const res = parseRaw(rawText);
		if ('error' in res) {
			// Stay in JSON mode: never replace a typo with a match-all [].
			modeError = res.error;
			return;
		}
		rows = res.rows;
		rawMode = false;
	}

	function addRow() {
		rows = [...rows, { id: newId(), field: 'priority', op: 'eq', value: 'high' }];
	}

	function removeRow(id: number) {
		rows = rows.filter((r) => r.id !== id);
	}

	function displayValue(val: unknown): string {
		if (Array.isArray(val)) return val.join(', ');
		if (val == null) return '';
		return String(val);
	}
</script>

<div class="space-y-2 rounded-lg border border-base-200 bg-base-200/30 p-2.5 text-xs">
	<div class="flex items-center justify-between">
		<span class="font-semibold opacity-75">Conditions ({rows.length === 0 ? 'matches all tickets' : `${rows.length} guard(s)`})</span>
		<div class="flex items-center gap-2">
			{#if !rawMode}
				<button type="button" class="btn btn-xs btn-outline" onclick={addRow}>+ Add condition</button>
			{/if}
			<button
				type="button"
				class="btn btn-xs btn-ghost"
				onclick={toggleMode}
			>
				{rawMode ? 'Visual builder' : 'JSON'}
			</button>
		</div>
	</div>

	{#if rawMode}
		<textarea
			class="textarea textarea-xs textarea-bordered w-full font-mono text-xs"
			rows="3"
			bind:value={rawText}
			aria-invalid={rawError ? 'true' : undefined}
		></textarea>
		{#if rawError}
			<p class="text-error" role="alert">{rawError}</p>
		{/if}
	{:else if rows.length > 0}
		<div class="space-y-1.5">
			{#each rows as row (row.id)}
				<div class="flex flex-wrap items-center gap-1.5">
					<select class="select select-xs select-bordered" bind:value={row.field} aria-label="Condition field">
						{#each FIELDS as f (f)}
							<option value={f}>{f}</option>
						{/each}
					</select>
					<select class="select select-xs select-bordered" bind:value={row.op} aria-label="Condition operator">
						{#each OPS as op (op)}
							<option value={op}>{op}</option>
						{/each}
						{#if !OPS.includes(row.op)}
							<option value={row.op}>{row.op}</option>
						{/if}
					</select>
					{#if !NO_VALUE_OPS.has(row.op)}
						<input
							class="input input-xs input-bordered flex-1 min-w-[8rem]"
							placeholder={row.op === 'in' || row.op === 'not_in' ? 'val1, val2' : 'value'}
							value={displayValue(row.value)}
							oninput={(e) => {
								row.value = (e.currentTarget as HTMLInputElement).value;
							}}
						/>
					{/if}
					<button
						type="button"
						class="btn btn-xs btn-ghost text-error"
						onclick={() => removeRow(row.id)}
						aria-label="Remove condition"
					>
						✕
					</button>
				</div>
			{/each}
		</div>
	{/if}

	{#if modeError}
		<p class="text-error" role="alert">{modeError} Fix the JSON before switching to the visual builder.</p>
	{/if}

	<input type="hidden" {name} value={serialized} />
</div>
