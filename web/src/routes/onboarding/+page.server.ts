import { error } from '@sveltejs/kit';
import { actionFail, apiGet, apiSendRaw, csrfFrom, errMessage } from '#lib/server/api';
import { hasPerm } from '#lib/server/auth';
import type { ImportReport, OnboardingStatus } from '#lib/types';
import type { Actions, PageServerLoad } from './$types';

export const load: PageServerLoad = async ({ request, parent }) => {
	const { user } = await parent();
	// Same rule the API enforces (user:invite): this page is for the person
	// whose job is bringing others in.
	if (!user || !hasPerm(user, 'user:invite')) error(403, 'Only those who can invite people run this wizard.');

	const res = await apiGet<OnboardingStatus>('/api/v1/onboarding/status', {
		cookie: request.headers.get('cookie')
	});
	if (!res.ok) error(res.status === 403 ? 403 : 502, 'the checklist could not be loaded');
	return { status: res.data };
};

export const actions: Actions = {
	// Quick 1-row teammate invite that formats a single-row CSV and calls the
	// same verified bulk-import endpoint with dry_run=0.
	inviteOne: async ({ request, cookies }) => {
		const form = await request.formData();
		const email = String(form.get('email') ?? '').trim();
		const name = String(form.get('name') ?? '').trim();
		const role = String(form.get('role') ?? 'agent').trim() || 'agent';
		const submitted = { email, name, role };
		if (!email) {
			return actionFail(
				{ status: 400, message: 'Email address is required.' },
				{ ...submitted, invite_error: 'Email address is required.' }
			);
		}
		const safeName = name.replace(/[\r\n,]+/g, ' ').trim();
		const csv = `email,name,role\n${email},${safeName},${role}`;
		try {
			const invite_report = await apiSendRaw<ImportReport>('POST', '/api/v1/imports/users?dry_run=0', csv, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
			return { invite_report };
		} catch (e) {
			return actionFail(e, { ...submitted, invite_error: errMessage(e) });
		}
	},

	// Mirrors the admin page's bulkImport (same single action for both kinds;
	// `dry` rides on the clicked button) so the wizard and admin import can
	// never drift.
	bulkImport: async ({ request, cookies }) => {
		const form = await request.formData();
		const kind = String(form.get('kind') ?? 'users');
		const dry = form.get('dry') === '1';
		const csv = String(form.get('csv') ?? '');
		if (!csv.trim()) return actionFail({ status: 400, message: 'Paste CSV or choose a file first.' }, { import_error: 'Paste CSV or choose a file first.' });
		const path =
			(kind === 'tickets' ? '/api/v1/imports/tickets?dry_run=' : '/api/v1/imports/users?dry_run=') +
			(dry ? '1' : '0');
		try {
			const import_report = await apiSendRaw<ImportReport>('POST', path, csv, {
				cookie: request.headers.get('cookie'),
				csrf: csrfFrom(cookies, request)
			});
			return { import_report, import_csv: csv, import_kind: kind };
		} catch (e) {
			return actionFail(e, { import_error: errMessage(e), import_csv: csv, import_kind: kind });
		}
	}
};
