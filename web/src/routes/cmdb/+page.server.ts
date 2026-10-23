import { redirect } from '@sveltejs/kit';
import { actionFail, apiGet, apiSend, csrfFrom } from '#lib/server/api';
import { redirectAnonymous } from '#lib/server/auth';
import type { Asset, BusinessService, CI, CIType, GroupRow, MaintenanceWindow } from '#lib/types';
import type { Actions, PageServerLoad } from './$types';

interface Contract {
	id: string;
	number: string;
	title: string;
	vendor?: string;
	kind: string;
	start_date?: string;
	end_date?: string;
	value: number;
	auto_renew: boolean;
	notes?: string;
}

interface License {
	id: string;
	name: string;
	publisher?: string;
	part_number?: string;
	kind: string;
	seats: number;
	used_seats: number;
	expiry_date?: string;
	cost: number;
	notes?: string;
}

interface Member {
	user_id: string;
	name: string;
	email: string;
}

/**
 * Convert a datetime-local wall time to a UTC instant using the browser's
 * Date#getTimezoneOffset() (minutes, positive west of UTC) so the Node
 * server's own timezone never decides when a window starts.
 */
function wallToIso(raw: string, tzOffset: number | null): string | null {
	const s = raw.trim();
	const m = /^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2})(?::(\d{2}))?$/.exec(s);
	if (m && tzOffset !== null) {
		const [y, mo, d, h, mi, sec] = [m[1], m[2], m[3], m[4], m[5], m[6] ?? '0'].map(Number);
		const utc = Date.UTC(y, mo - 1, d, h, mi, sec) + tzOffset * 60_000;
		const date = new Date(utc);
		return Number.isNaN(date.getTime()) ? null : date.toISOString();
	}
	return toIsoInstant(s);
}

function parseTzOffset(raw: FormDataEntryValue | null): number | null {
	if (raw === null || String(raw).trim() === '') return null;
	const n = Number(raw);
	return Number.isFinite(n) && Math.abs(n) <= 14 * 60 ? n : null;
}

function toIsoInstant(raw: string): string | null {
	const s = raw.trim();
	if (!s) return null;
	if (/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}(?::\d{2}(?:\.\d+)?)?(?:[Zz]|[+-]\d{2}:\d{2})$/.test(s)) {
		return s;
	}
	const d = new Date(s);
	if (Number.isNaN(d.getTime())) return null;
	return d.toISOString();
}

/** Validation failure: a 400 so the form is not treated as saved and keeps its input. */
const invalid = (message: string, values: Record<string, unknown> = {}) =>
	actionFail({ status: 400, body: { message } }, values);

export const load: PageServerLoad = async ({ request, url, cookies, parent }) => {
	const cookie = request.headers.get('cookie');
	const q = url.searchParams.get('q') ?? '';
	const cls = url.searchParams.get('class') ?? '';
	const fwd = { cookie };
	const [cis, types, services, assets, windows, contracts, licenses, workload, layout] = await Promise.all([
		apiGet<{ cis: CI[]; total: number }>(
			`/api/v1/cmdb/cis?limit=200${q ? `&q=${encodeURIComponent(q)}` : ''}${cls ? `&class=${encodeURIComponent(cls)}` : ''}`,
			{ cookie }
		),
		apiGet<{ types: CIType[] }>('/api/v1/cmdb/types', { cookie }),
		apiGet<{ services: BusinessService[] }>('/api/v1/cmdb/services', { cookie }),
		apiGet<{ assets: Asset[]; total: number }>('/api/v1/cmdb/assets?limit=100', { cookie }),
		apiGet<{ windows: MaintenanceWindow[] }>('/api/v1/cmdb/windows', { cookie }),
		apiGet<{ contracts: Contract[] | null }>('/api/v1/cmdb/contracts', fwd),
		apiGet<{ licenses: License[] | null }>('/api/v1/cmdb/licenses', fwd),
		apiGet<{ groups: GroupRow[] }>('/api/v1/groups/workload', fwd),
		parent()
	]);
	redirectAnonymous(layout.user, url, [cis, types, services, assets, windows, contracts, licenses, workload]);
	// Checkout targets: every member of any group the caller can see.
	const memberMap = new Map<string, Member>();
	if (workload.ok) {
		for (const g of workload.data.groups ?? []) {
			for (const m of g.members ?? []) {
				if (!m.user_id) continue;
				memberMap.set(m.user_id, { user_id: m.user_id, name: m.name ?? '', email: m.email ?? '' });
			}
		}
	}
	const members = [...memberMap.values()].sort((a, b) =>
		(a.name || a.email).localeCompare(b.name || b.email)
	);
	return {
		q,
		cls,
		cis: cis.ok ? cis.data.cis : [],
		total: cis.ok ? cis.data.total : 0,
		types: types.ok ? types.data.types : [],
		services: services.ok ? services.data.services : [],
		assets: assets.ok ? assets.data.assets : [],
		windows: windows.ok ? windows.data.windows ?? [] : [],
		contracts: contracts.ok ? (contracts.data.contracts ?? []) : [],
		licenses: licenses.ok ? (licenses.data.licenses ?? []) : [],
		members,
		denied: !cis.ok && cis.status === 403,
		csrf: csrfFrom(cookies, request)
	};
};

export const actions: Actions = {
	create: async ({ request, cookies }) => {
		const f = await request.formData();
		const name = String(f.get('name') ?? '').trim();
		const type = String(f.get('type') ?? '').trim();
		const description = String(f.get('description') ?? '').trim();
		const status = String(f.get('status') ?? '').trim();
		const criticality = String(f.get('criticality') ?? '').trim();
		const values = { name, type, description, status, criticality };
		if (name.length < 2) return invalid('A CI name needs at least 2 characters.', values);
		if (!type) return invalid('Pick a CI type.', values);
		const body: Record<string, string> = { name, type };
		if (description) body.description = description;
		if (status) body.status = status;
		if (criticality) body.criticality = criticality;
		try {
			await apiSend('POST', '/api/v1/cmdb/cis', body, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
		} catch (err) {
			return actionFail(err, values);
		}
		redirect(303, `/cmdb/${encodeURIComponent(name)}`);
	},
	createType: async ({ request, cookies }) => {
		const f = await request.formData();
		const name = String(f.get('name') ?? '').trim();
		const cls = String(f.get('class') ?? 'application').trim();
		const description = String(f.get('description') ?? '').trim();
		const values = { name, class: cls, description };
		if (name.length < 2) return invalid('A CI type name needs at least 2 characters.', values);
		if (name.includes('/')) return invalid('CI type names cannot contain a slash.', values);
		try {
			await apiSend(
				'PUT',
				`/api/v1/cmdb/types/${encodeURIComponent(name)}`,
				{ class: cls, description, is_active: true },
				{ cookie: request.headers.get('cookie'), csrf: csrfFrom(cookies, request) }
			);
			return { saved: `Saved CI type ${name}` };
		} catch (err) {
			return actionFail(err, values);
		}
	},
	createWindow: async ({ request, cookies }) => {
		const f = await request.formData();
		const name = String(f.get('name') ?? '').trim();
		const kind = String(f.get('kind') ?? 'planned').trim() || 'planned';
		const description = String(f.get('description') ?? '').trim();
		const startRaw = String(f.get('start_at') ?? '');
		const endRaw = String(f.get('end_at') ?? '');
		const tz = parseTzOffset(f.get('tz_offset'));
		const startAt = wallToIso(startRaw, tz);
		const endAt = wallToIso(endRaw, tz);
		const cisRaw = String(f.get('ci_ids') ?? '').trim();
		const values = { name, kind, description, start_at: startRaw, end_at: endRaw, ci_ids: cisRaw };
		if (name.length < 2) return invalid('A maintenance window name needs at least 2 characters.', values);
		if (name.includes('/')) return invalid('Window names cannot contain a slash.', values);
		if (!startAt || !endAt) return invalid('Valid start and end times are required.', values);
		if (Date.parse(endAt) <= Date.parse(startAt)) {
			return invalid('Window end time must be after start time.', values);
		}
		const ci_ids = cisRaw
			? cisRaw
					.split(',')
					.map((s) => s.trim())
					.filter(Boolean)
			: [];
		try {
			await apiSend(
				'PUT',
				`/api/v1/cmdb/windows/${encodeURIComponent(name)}`,
				{ kind, description, start_at: startAt, end_at: endAt, ci_ids },
				{ cookie: request.headers.get('cookie'), csrf: csrfFrom(cookies, request) }
			);
			return { saved: `Saved maintenance window ${name}` };
		} catch (err) {
			return actionFail(err, values);
		}
	},
	checkoutAsset: async ({ request, cookies }) => {
		const f = await request.formData();
		const tag = String(f.get('asset') ?? '').trim();
		const user = String(f.get('user') ?? '').trim();
		const note = String(f.get('note') ?? '').trim();
		const values = { asset: tag, user, note };
		if (!tag) return invalid('Pick an asset to check out.', values);
		if (!user) return invalid('Pick a member to receive the asset.', values);
		try {
			await apiSend(
				'POST',
				`/api/v1/cmdb/assets/${encodeURIComponent(tag)}/checkout`,
				{ user, ...(note ? { note } : {}) },
				{ cookie: request.headers.get('cookie'), csrf: csrfFrom(cookies, request) }
			);
			return { saved: `Checked out ${tag}` };
		} catch (err) {
			return actionFail(err, values);
		}
	},
	checkinAsset: async ({ request, cookies }) => {
		const f = await request.formData();
		const tag = String(f.get('asset') ?? '').trim();
		// The API's inventory state is "procured"; the UI labels it "in stock".
		const status = String(f.get('status') ?? 'procured').trim() || 'procured';
		const note = String(f.get('note') ?? '').trim();
		const values = { asset: tag, status, note };
		if (!tag) return invalid('Pick an asset to check in.', values);
		if (!['procured', 'in_maintenance', 'retired'].includes(status)) {
			return invalid('Return status must be in stock, maintenance, or retired.', values);
		}
		try {
			await apiSend(
				'POST',
				`/api/v1/cmdb/assets/${encodeURIComponent(tag)}/checkin`,
				{ status, ...(note ? { note } : {}) },
				{ cookie: request.headers.get('cookie'), csrf: csrfFrom(cookies, request) }
			);
			return { saved: `Checked in ${tag}` };
		} catch (err) {
			return actionFail(err, values);
		}
	},
	saveContract: async ({ request, cookies }) => {
		const f = await request.formData();
		const number = String(f.get('number') ?? '').trim();
		const title = String(f.get('title') ?? '').trim();
		const vendor = String(f.get('vendor') ?? '').trim();
		const kind = String(f.get('kind') ?? 'support').trim() || 'support';
		const start_date = String(f.get('start_date') ?? '').trim();
		const end_date = String(f.get('end_date') ?? '').trim();
		const valueRaw = String(f.get('value') ?? '').trim();
		const auto_renew = f.get('auto_renew') === 'on';
		const notes = String(f.get('notes') ?? '').trim();
		const values = { number, title, vendor, kind, start_date, end_date, value: valueRaw, notes };
		if (number.length < 2) return invalid('A contract number needs at least 2 characters.', values);
		if (number.includes('/')) return invalid('Contract numbers cannot contain a slash.', values);
		if (!title) return invalid('A contract title is required.', values);
		const value = valueRaw ? Number(valueRaw) : 0;
		if (!Number.isFinite(value) || value < 0) return invalid('Contract value must be a non-negative number.', values);
		if (start_date && end_date && end_date < start_date) {
			return invalid('Contract end date must not be before its start date.', values);
		}
		try {
			await apiSend(
				'PUT',
				`/api/v1/cmdb/contracts/${encodeURIComponent(number)}`,
				{ title, vendor, kind, start_date, end_date, value, auto_renew, notes },
				{ cookie: request.headers.get('cookie'), csrf: csrfFrom(cookies, request) }
			);
			return { saved: `Saved contract ${number}` };
		} catch (err) {
			return actionFail(err, values);
		}
	},
	saveLicense: async ({ request, cookies }) => {
		const f = await request.formData();
		const name = String(f.get('name') ?? '').trim();
		const publisher = String(f.get('publisher') ?? '').trim();
		const kind = String(f.get('kind') ?? 'per_device').trim() || 'per_device';
		const seatsRaw = String(f.get('seats') ?? '').trim();
		const usedRaw = String(f.get('used_seats') ?? '').trim();
		const expiry_date = String(f.get('expiry_date') ?? '').trim();
		const costRaw = String(f.get('cost') ?? '').trim();
		const contract = String(f.get('contract') ?? '').trim();
		const notes = String(f.get('notes') ?? '').trim();
		const values = { name, publisher, kind, seats: seatsRaw, used_seats: usedRaw, expiry_date, cost: costRaw, contract, notes };
		if (name.length < 2) return invalid('A license name needs at least 2 characters.', values);
		if (name.includes('/')) return invalid('License names cannot contain a slash.', values);
		const seats = seatsRaw ? Number(seatsRaw) : 0;
		const used_seats = usedRaw ? Number(usedRaw) : 0;
		const cost = costRaw ? Number(costRaw) : 0;
		if (!Number.isInteger(seats) || seats < 0) return invalid('Seats must be a whole number.', values);
		if (!Number.isInteger(used_seats) || used_seats < 0) return invalid('Used seats must be a whole number.', values);
		if (used_seats > seats) return invalid('Used seats cannot exceed total seats.', values);
		if (!Number.isFinite(cost) || cost < 0) return invalid('Cost must be a non-negative number.', values);
		try {
			await apiSend(
				'PUT',
				`/api/v1/cmdb/licenses/${encodeURIComponent(name)}`,
				{ publisher, kind, seats, used_seats, expiry_date, cost, contract, notes },
				{ cookie: request.headers.get('cookie'), csrf: csrfFrom(cookies, request) }
			);
			return { saved: `Saved license ${name}` };
		} catch (err) {
			return actionFail(err, values);
		}
	}
};
