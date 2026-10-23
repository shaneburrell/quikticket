import { redirect } from '@sveltejs/kit';
import { actionFail, apiGet, apiSend, csrfFrom } from '#lib/server/api';
import { hasPerm, redirectAnonymous, whoami } from '#lib/server/auth';
import type { Actions, PageServerLoad } from './$types';

export interface FormField {
	key: string;
	type: string;
	enum?: string[];
	label: string;
	required: boolean;
	description?: string;
	/** JSON Schema format: date, email, textarea, or anything else the input maps. */
	format?: string;
	default?: string;
	minimum?: number;
	maximum?: number;
}

export interface CatalogCard {
	id: string;
	name: string;
	description: string;
	icon: string;
	category: string;
	price_cents: number;
	approval_required: boolean;
	entitled: boolean;
	tasks: string[];
	fields: FormField[];
}

interface RawItem {
	id: string;
	name: string;
	description: string;
	icon: string;
	category_name?: string;
	price_cents: number;
	cost_center?: string;
	approval_required: boolean;
	is_active?: boolean;
	entitled: boolean;
	form_schema?: unknown;
	entitlements?: unknown;
	fulfillment?: unknown;
	generates?: string;
	generate_config?: unknown;
}

export interface ManageCategory {
	name: string;
	description: string;
	icon: string;
	sort_order: number;
}

export interface ManageItem {
	id: string;
	name: string;
	category: string;
	description: string;
	icon: string;
	price_cents: number;
	cost_center: string;
	approval_required: boolean;
	is_active: boolean;
	generates: string;
	form_schema: string;
	entitlements: string;
	fulfillment: string;
	generate_config: string;
}

function prettyJSON(v: unknown, empty: string): string {
	if (v == null) return empty;
	try {
		return JSON.stringify(v, null, 2);
	} catch {
		return empty;
	}
}

// form_schema is a JSON-Schema subset ({"properties":{...},"required":[...]})
// shipped as raw JSONB; flatten it into the handful of field kinds the order
// form renders (string, enum, number/integer, boolean).
type SchemaProp = {
	type?: string;
	enum?: string[];
	title?: string;
	description?: string;
	format?: string;
	default?: unknown;
	minimum?: number;
	maximum?: number;
};

function flatten(item: RawItem): FormField[] {
	const s = (item.form_schema ?? {}) as {
		properties?: Record<string, SchemaProp>;
		required?: string[];
	};
	const required = new Set(s.required ?? []);
	const out: FormField[] = [];
	for (const [key, prop] of Object.entries(s.properties ?? {})) {
		const field: FormField = {
			key,
			type: prop.type ?? 'string',
			enum: prop.enum,
			label: prop.title ?? key.replace(/_/g, ' '),
			required: required.has(key)
		};
		if (prop.description) field.description = prop.description;
		if (prop.format) field.format = prop.format;
		if (prop.default != null && String(prop.default) !== '') field.default = String(prop.default);
		if (typeof prop.minimum === 'number') field.minimum = prop.minimum;
		if (typeof prop.maximum === 'number') field.maximum = prop.maximum;
		out.push(field);
	}
	return out;
}

function taskList(raw: unknown): string[] {
	if (!Array.isArray(raw)) return [];
	return raw
		.map((t) => (typeof t === 'string' ? t : ((t as { desc?: string })?.desc ?? '')))
		.filter((d) => d !== '');
}

/** Validation failure: a 400 so the form is not treated as saved and keeps its input. */
const invalid = (message: string, values: Record<string, unknown> = {}) =>
	actionFail({ status: 400, body: { message } }, values);

export const load: PageServerLoad = async ({ request, url, parent }) => {
	const cookie = request.headers.get('cookie');
	const [cat, me, layout] = await Promise.all([
		apiGet<{ categories: ManageCategory[]; items: RawItem[] }>('/api/v1/catalog', { cookie }),
		whoami(cookie),
		parent()
	]);
	redirectAnonymous(layout.user ?? me, url, [cat]);
	// PUT /catalog/categories and /catalog/items both require catalog:manage.
	const publisher = hasPerm(me, 'catalog:manage');
	const rawItems = cat.ok ? cat.data.items ?? [] : [];
	const items: CatalogCard[] = rawItems.map((it) => ({
		id: it.id,
		name: it.name,
		description: it.description,
		icon: it.icon,
		category: it.category_name || 'General',
		price_cents: it.price_cents,
		approval_required: it.approval_required,
		entitled: it.entitled,
		tasks: taskList(it.fulfillment),
		fields: flatten(it)
	}));
	const categories: ManageCategory[] = publisher
		? (cat.ok ? cat.data.categories ?? [] : []).map((c) => ({
				name: c.name,
				description: c.description ?? '',
				icon: c.icon ?? '',
				sort_order: c.sort_order ?? 0
			}))
		: [];
	const manageItems: ManageItem[] = publisher
		? rawItems.map((it) => ({
				id: it.id,
				name: it.name,
				category: it.category_name || '',
				description: it.description ?? '',
				icon: it.icon ?? '',
				price_cents: it.price_cents ?? 0,
				cost_center: it.cost_center ?? '',
				approval_required: it.approval_required,
				is_active: it.is_active !== false,
				generates: it.generates || 'ticket',
				form_schema: prettyJSON(it.form_schema, '{}'),
				entitlements: prettyJSON(it.entitlements, '[]'),
				fulfillment: prettyJSON(it.fulfillment, '[]'),
				generate_config: prettyJSON(it.generate_config, '{}')
			}))
		: [];
	return {
		items,
		categories,
		manageItems,
		publisher,
		denied: !cat.ok && cat.status === 403
	};
};

interface CartLine {
	item: string;
	quantity: number;
	form_data: Record<string, unknown>;
}

export const actions: Actions = {
	order: async ({ request, cookies }) => {
		const f = await request.formData();
		const reason = String(f.get('reason') ?? '');
		const values = { reason };
		let lines: CartLine[] = [];
		try {
			const raw = JSON.parse(String(f.get('lines') ?? '[]'));
			if (Array.isArray(raw)) lines = raw as CartLine[];
		} catch {
			return invalid('The cart could not be read; reload the page and try again.', values);
		}
		if (lines.length === 0) return invalid('Your cart is empty.', values);
		let number: string;
		try {
			const created = await apiSend<{ number: string }>(
				'POST',
				'/api/v1/catalog/orders',
				{ reason, items: lines },
				{ cookie: request.headers.get('cookie'), csrf: csrfFrom(cookies, request) }
			);
			number = created.number;
		} catch (err) {
			return actionFail(err, values);
		}
		// outside the try: redirect throws, and a catch here would flash an
		// error page for an order that was actually placed.
		redirect(303, `/orders/${number}`);
	},
	category: async ({ request, cookies }) => {
		const f = await request.formData();
		const name = String(f.get('name') ?? '').trim();
		const values = {
			name,
			description: String(f.get('description') ?? ''),
			icon: String(f.get('icon') ?? ''),
			sort_order: String(f.get('sort_order') ?? '')
		};
		if (!name) return invalid('Category name is required.', values);
		const sort = wholeNumber(values.sort_order, 'Sort');
		if (sort.error) return invalid(sort.error, values);
		try {
			await apiSend(
				'PUT',
				`/api/v1/catalog/categories/${encodeURIComponent(name)}`,
				{
					description: values.description,
					icon: values.icon,
					sort_order: sort.n ?? 0
				},
				{ cookie: request.headers.get('cookie'), csrf: csrfFrom(cookies, request) }
			);
			return { ok: `Category ${name} saved.` };
		} catch (err) {
			return actionFail(err, values);
		}
	},
	item: async ({ request, cookies }) => {
		const f = await request.formData();
		const name = String(f.get('name') ?? '').trim();
		const values = {
			name,
			category: String(f.get('category') ?? '').trim(),
			description: String(f.get('description') ?? ''),
			icon: String(f.get('icon') ?? ''),
			price_cents: String(f.get('price_cents') ?? ''),
			cost_center: String(f.get('cost_center') ?? ''),
			generates: String(f.get('generates') ?? 'ticket').trim(),
			form_schema: String(f.get('form_schema') ?? ''),
			entitlements: String(f.get('entitlements') ?? ''),
			fulfillment: String(f.get('fulfillment') ?? ''),
			generate_config: String(f.get('generate_config') ?? ''),
			approval_required: f.get('approval_required') === 'on',
			is_active: f.get('is_active') === 'on'
		};
		if (!name) return invalid('Item name is required.', values);
		const price = wholeNumber(values.price_cents, 'Price');
		if (price.error) return invalid(price.error, values);
		if (price.n != null && price.n < 0) {
			return invalid('Price must be zero or a positive number of cents.', values);
		}
		const generates = values.generates;
		if (generates !== 'ticket' && generates !== 'change') {
			return invalid('Generates must be ticket or change.', values);
		}
		const formSchema = jsonObject(values.form_schema, 'Form schema', {});
		if ('error' in formSchema) return invalid(formSchema.error, values);
		const entitlements = jsonArray(values.entitlements, 'Entitlements');
		if ('error' in entitlements) return invalid(entitlements.error, values);
		const fulfillment = jsonArray(values.fulfillment, 'Fulfillment');
		if ('error' in fulfillment) return invalid(fulfillment.error, values);
		const genConfig = jsonObject(values.generate_config, 'Generate config', {});
		if ('error' in genConfig) return invalid(genConfig.error, values);
		const active = values.is_active;
		try {
			await apiSend(
				'PUT',
				`/api/v1/catalog/items/${encodeURIComponent(name)}`,
				{
					category: values.category,
					description: values.description,
					icon: values.icon,
					form_schema: formSchema.value,
					price_cents: price.n ?? 0,
					cost_center: values.cost_center,
					entitlements: entitlements.value,
					fulfillment: fulfillment.value,
					generates,
					generate_config: genConfig.value,
					approval_required: values.approval_required,
					is_active: active
				},
				{ cookie: request.headers.get('cookie'), csrf: csrfFrom(cookies, request) }
			);
			return {
				ok: active ? `Item ${name} saved.` : `Item ${name} saved and hidden from the catalog.`
			};
		} catch (err) {
			return actionFail(err, values);
		}
	}
};

function wholeNumber(raw: string, label: string): { n?: number; error?: string } {
	const s = raw.trim();
	if (!s) return {};
	const n = Number(s);
	if (!Number.isInteger(n)) return { error: `${label} must be a whole number.` };
	return { n };
}

function jsonObject(
	raw: string,
	label: string,
	empty: Record<string, unknown>
): { value: Record<string, unknown> } | { error: string } {
	const s = raw.trim();
	if (!s) return { value: empty };
	let value: unknown;
	try {
		value = JSON.parse(s);
	} catch {
		return { error: `${label} must be JSON.` };
	}
	if (value == null || typeof value !== 'object' || Array.isArray(value)) {
		return { error: `${label} must be a JSON object.` };
	}
	return { value: value as Record<string, unknown> };
}

function jsonArray(raw: string, label: string): { value: unknown[] } | { error: string } {
	const s = raw.trim();
	if (!s) return { value: [] };
	let value: unknown;
	try {
		value = JSON.parse(s);
	} catch {
		return { error: `${label} must be JSON.` };
	}
	if (!Array.isArray(value)) return { error: `${label} must be a JSON array.` };
	return { value };
}
