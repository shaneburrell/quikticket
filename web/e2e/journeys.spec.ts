import { expect, test, type Page } from '@playwright/test';

const PW = 'ChangeMe!23';

async function login(page: Page, email: string) {
	await page.goto('/login');
	// The email field is rendered from the action result, so hydration resets a
	// value filled against the SSR markup. Wait until the client is live.
	await hydrated(page);
	await page.fill('input[name="email"]', email);
	await page.fill('input[name="password"]', PW);
	await page.fill('input[name="tenant"]', 'demo');
	await Promise.all([
		page.waitForURL((u) => !u.pathname.startsWith('/login')),
		page.getByRole('button', { name: /sign in/i }).click()
	]);
	await hydrated(page);
}

// The SSR paint looks complete before any client JS runs; driving it then
// silently does nothing (listeners attach at hydration). Wait for the
// layout's marker (set once CommandPalette et al. are live) before any
// click/fill/keypress — every goto() is a full reload that re-hydrates.
async function hydrated(page: Page) {
	await page.waitForFunction(() => document.documentElement.dataset.qtHydrated === 'true');
}

// The page's own result banner. enhanceForm also raises a toast with the same
// .alert-* class; the Toaster mounts outside <main>, so scoping keeps these
// locators strict and pointed at the specific server message.
function banner(page: Page, kind: 'success' | 'error') {
	return page.locator(`main .alert-${kind}`);
}

test.describe.configure({ mode: 'default' });

test('portal: ask → ticket → agent resolves → requester rates', async ({ browser }) => {
	const stamp = Date.now();
	const ask = `vpn keeps dropping ${stamp}`;
	const req = await browser.newContext();
	const agent = await browser.newContext();
	const rp = await req.newPage();
	const ap = await agent.newPage();

	// --- requester asks through the KB-first box and falls through to a ticket
	await login(rp, 'requester@demo.local');
	await rp.goto('/portal');
	await hydrated(rp);
	await rp.getByPlaceholder('describe your problem…').fill(ask);
	await rp.getByRole('button', { name: 'Search', exact: true }).click();
	await expect(rp.getByText(/Knowledge base hits/)).toBeVisible();
	await rp.getByRole('button', { name: 'Create request' }).click();
	await rp.waitForURL(/\/tickets\/(INC|REQ)-\d+/);
	const num = new URL(rp.url()).pathname.split('/').pop()!;
	expect(num).toMatch(/^(INC|REQ)-\d+$/);

	// --- agent takes it, claims it, fulfils it (service_request workflow:
	// Fulfil needs an assignee and a comment, no resolution code required)
	await login(ap, 'agent@demo.local');
	await ap.goto(`/tickets/${num}`);
	await hydrated(ap);
	await ap.getByRole('button', { name: 'Start work' }).click();
	await ap.locator('input[name="comment"]').fill('e2e picking this up');
	await ap.getByRole('button', { name: 'Confirm' }).click();
	await ap.getByRole('button', { name: 'Assign to me' }).click();
	await expect(ap.getByRole('button', { name: 'Fulfil' })).toBeVisible();
	await ap.getByRole('button', { name: 'Fulfil' }).click();
	await ap.locator('input[name="comment"]').fill('e2e laptop delivered');
	await ap.getByRole('button', { name: 'Confirm' }).click();
	// the badge carries the raw status name (resolved), the label is "Fulfilled"
	await expect(ap.locator('.badge', { hasText: 'resolved' }).first()).toBeVisible();

	// --- requester sees it finished and scores it five stars from the portal
	await rp.goto('/portal');
	await hydrated(rp);
	const row = rp.locator('tr', { hasText: num });
	await row.getByTitle('rate 5/5').click();
	await expect(banner(rp, 'error')).toHaveCount(0);
	await rp.goto(`/tickets/${num}`);
	await hydrated(rp);
	await expect(rp.getByText(/You rated this/)).toBeVisible();

	await req.close();
	await agent.close();
});

test('requester orders → manager approves', async ({ browser }) => {
	const req = await browser.newContext();
	const mgr = await browser.newContext();
	const rp = await req.newPage();
	const mp = await mgr.newPage();

	await login(rp, 'requester@demo.local');
	await rp.goto('/catalog');
	await hydrated(rp);
	// "New Laptop" is the seeded item that waits for manager sign-off
	const card = rp.locator('.card').filter({ hasText: 'New Laptop' }).first();
	const model = card.locator('label').filter({ hasText: 'Model' }).locator('select');
	const reason = card.locator('label').filter({ hasText: 'Business reason' }).locator('input');
	await model.selectOption({ index: 1 });
	// the fields are Svelte-controlled (value={drafts…}); type like a human so
	// every keystroke round-trips through the component state
	await reason.click();
	await reason.pressSequentially('e2e onboarding kit', { delay: 15 });
	await expect(model).not.toHaveValue('');
	await expect(reason).toHaveValue('e2e onboarding kit');
	await card.getByRole('button', { name: 'Add to cart' }).click();
	await expect(rp.getByText(/Cart \(1\)/)).toBeVisible();
	await rp.locator('textarea[name="reason"]').fill('e2e approval journey');
	await Promise.all([rp.waitForURL(/\/orders\/ORD-\d+/), rp.getByRole('button', { name: 'Place order' }).click()]);
	const order = new URL(rp.url()).pathname.split('/').pop()!;
	expect(order).toMatch(/^ORD-\d+$/);

	// the manager sees it in their approval surface and signs it off
	await login(mp, 'manager@demo.local');
	await mp.goto(`/orders/${order}`);
	await hydrated(mp);
	await mp.getByRole('button', { name: 'Approve' }).click();
	await expect(mp.getByText(/approved/i).first()).toBeVisible();

	await req.close();
	await mgr.close();
});

test('agent bulk-assigns the new queue to themself', async ({ browser }) => {
	const ap = await (await browser.newContext()).newPage();
	await login(ap, 'agent@demo.local');
	await ap.goto('/tickets?status=new');
	await hydrated(ap);
	const boxes = ap.locator('tbody input[type="checkbox"]');
	await expect(boxes.first()).toBeVisible({ timeout: 20_000 });
	// remember which two we grabbed (their aria-labels carry the ticket number)
	const picked = await boxes.evaluateAll((els) =>
		els.slice(0, 2).map((e) => e.getAttribute('aria-label')?.replace('select ', '') ?? '')
	);
	expect(picked.every((n) => n.length > 0)).toBeTruthy();
	await boxes.nth(0).check();
	await boxes.nth(1).check();
	await expect(ap.getByText('2 selected')).toBeVisible();
	// The bulk form is enhanced, so the click returns before the assignment
	// commits. Wait for that action or the follow-up search can miss it.
	await Promise.all([
		ap.waitForResponse((r) => r.url().includes('/bulk') && r.request().method() === 'POST'),
		ap.locator('form[action*="/bulk"] button', { hasText: 'Apply' }).click()
	]);

	// server truth: both tickets now sit in the agent's own worklist.
	// Filter the worklist by the ticket number so the assertion holds no
	// matter how long the agent's backlog grows (repeated local runs).
	for (const n of picked) {
		await ap.goto(`/tickets?mine=1&q=${n}`);
		await hydrated(ap);
		await expect(ap.locator('tbody tr', { hasText: n })).toBeVisible();
	}
});

test('reports page exports the summary as CSV', async ({ browser }) => {
	const ap = await (await browser.newContext()).newPage();
	await login(ap, 'agent@demo.local');
	await ap.goto('/reports');
	await hydrated(ap);
	await expect(ap.getByText('Operations report')).toBeVisible();
	const dl = ap.waitForEvent('download');
	await ap.getByRole('button', { name: /CSV/ }).click();
	const file = await dl;
	expect(file.suggestedFilename()).toMatch(/quikticket-report-\d+d\.csv/);
});

test('command palette jumps to a ticket by number', async ({ browser }) => {
	const ap = await (await browser.newContext()).newPage();
	await login(ap, 'agent@demo.local');
	await ap.goto('/tickets');
	await hydrated(ap);
	// PROB- numbers jump to /problems; this journey stays on a ticket prefix.
	const first = (
		await ap.locator('tbody tr td.font-mono a').filter({ hasText: /^(INC|REQ)-/ }).first().innerText()
	).trim();
	await ap.goto('/');
	await hydrated(ap);
	await ap.keyboard.press('Control+k');
	await ap.getByPlaceholder(/Jump to…/).fill(first.trim());
	await ap.keyboard.press('Enter');
	await ap.waitForURL(new RegExp(`/tickets/${first.trim()}`));
	await expect(ap.getByText('Move ticket')).toBeVisible();
});

test('problems: RCA evidence with a guarded close; incident comms log', async ({ browser }) => {
	const stamp = Date.now();
	const mp = await (await browser.newContext()).newPage();
	await login(mp, 'manager@demo.local');

	// --- a fresh problem from the list page
	await mp.goto('/problems');
	await hydrated(mp);
	await mp.getByText('Open a new problem').click();
	await mp.locator('input[name="title"]').fill(`e2e flaky printer ${stamp}`);
	await mp.getByRole('button', { name: 'Open problem' }).click();
	await mp.waitForURL(/\/problems\/PROB-\d+/);

	// closing without a documented cause is refused — the guard is visible, not silent
	await mp.getByRole('button', { name: '→ closed' }).click();
	await expect(banner(mp, 'error')).toContainText('root cause');

	// RCA evidence through the forms
	await mp.locator('input[name="question"]').fill('why did the print job stall?');
	await mp.locator('input[name="answer"]').fill('firmware buffer overflow');
	await mp.getByRole('button', { name: 'Add why' }).click();
	await expect(mp.getByText('firmware buffer overflow')).toBeVisible();
	await mp.locator('input[name="category"]').fill('technology');
	await mp.locator('input[name="cause"]').fill('stale firmware');
	await mp.getByRole('button', { name: 'Add cause' }).click();
	await expect(mp.getByText('Cause added')).toBeVisible();
	await expect(mp.getByText('stale firmware')).toBeVisible();

	// document the cause via Edit fields, then close cleanly
	await mp.getByText('Edit fields').click();
	await mp.locator('textarea[name="cause"]').fill('firmware 2.1 buffer overflow; upgrade to 2.3');
	await mp.getByRole('button', { name: 'Save' }).click();
	await expect(banner(mp, 'success')).toContainText('Problem updated');
	await mp.getByRole('button', { name: '→ assess' }).click();
	// "→ closed" is offered from both states; wait so it cannot race the assess move.
	await expect(banner(mp, 'success')).toContainText('→ assess');
	await mp.getByRole('button', { name: '→ closed' }).click();
	await expect(banner(mp, 'success')).toContainText('→ closed');
	await expect(mp.locator('.badge', { hasText: 'closed' }).first()).toBeVisible();

	// --- the seeded major incident: comms log accepts a new stakeholder update
	await mp.goto('/incidents');
	await hydrated(mp);
	const row = mp.locator('tbody tr').first();
	await expect(row).toContainText('INC-');
	await row.locator('a.link').first().click();
	await mp.waitForURL(/\/incidents\/[0-9a-f-]+/);
	await hydrated(mp);
	if ((await mp.locator('input[name="body"]').count()) > 0) {
		await mp.locator('input[name="body"]').fill(`e2e stakeholder update ${stamp}`);
		await mp.getByRole('button', { name: 'Post', exact: true }).click();
		await expect(mp.getByText(`e2e stakeholder update ${stamp}`)).toBeVisible();
	}
	await expect(mp.getByText('Post-incident review')).toBeVisible();
});

test('sla calendars: create, edit hours, add exception, delete', async ({ browser }) => {
	const name = `e2e-cal-${Date.now()}`;
	const mp = await (await browser.newContext()).newPage();
	await login(mp, 'manager@demo.local');
	await mp.goto('/sla');
	await hydrated(mp);
	await expect(mp.getByText(/Working-hours calendars/)).toBeVisible();

	await mp.getByText('New calendar').click();
	const creation = mp.locator('form[action="?/newcal"]');
	await creation.locator('input[name="name"]').fill(name);
	await creation.getByRole('button', { name: 'Create' }).click();
	await expect(banner(mp, 'success')).toContainText('created');

	const cal = mp.locator('details').filter({ has: mp.locator('summary', { hasText: name }) }).first();
	await cal.locator('summary').click();
	await cal.locator('input[name="mon_start"]').fill('07:30');
	await cal.locator('input[name="mon_end"]').fill('16:00');
	await cal.getByRole('button', { name: 'Save hours' }).click();
	await expect(banner(mp, 'success')).toContainText('saved');

	const holiday = `${new Date().getUTCFullYear() + 1}-07-04`;
	await cal.locator('input[type="date"]').fill(holiday);
	await cal.getByRole('button', { name: 'Add exception' }).click();
	await expect(banner(mp, 'success')).toContainText(holiday);
	await expect(cal.locator('li').filter({ hasText: holiday })).toBeVisible();

	// Delete is gated by the shared ConfirmDialog; without confirming, the
	// previous exception banner stays and the calendar is not removed.
	await cal.getByRole('button', { name: `Delete ${name}` }).click();
	const confirm = mp.getByRole('dialog', { name: /Delete calendar/ });
	await expect(confirm).toBeVisible();
	await confirm.getByRole('button', { name: 'Delete', exact: true }).click();
	await expect(confirm).toBeHidden();
	await expect(banner(mp, 'success')).toContainText('Calendar deleted');
	await expect(mp.locator('summary').filter({ hasText: name })).toHaveCount(0);
});

test('on-call: board renders, shift round-trip', async ({ browser }) => {
	const mp = await (await browser.newContext()).newPage();
	await login(mp, 'manager@demo.local');
	await mp.goto('/oncall');
	await hydrated(mp);
	await expect(mp.getByText('Who holds the phone', { exact: false })).toBeVisible();
	await expect(mp.getByText('Network Team').first()).toBeVisible();

	const note = `e2e relief ${Date.now()}`;
	const form = mp.locator('form[action="?/shift"]');
	await form.locator('select[name="group"]').selectOption({ label: 'Network Team' });
	await form.locator('select[name="kind"]').selectOption('override');
	await form.locator('input[name="user"]').fill('manager@demo.local');
	// Tomorrow (UTC) keeps the shift inside the 14-day board on any run date.
	const tomorrow = new Date(Date.now() + 86400_000).toISOString().slice(0, 10);
	await form.locator('input[name="starts_at"]').fill(`${tomorrow}T09:00`);
	await form.locator('input[name="ends_at"]').fill(`${tomorrow}T17:00`);
	await form.locator('input[name="note"]').fill(note);
	await form.locator('button').click();
	await expect(banner(mp, 'success')).toContainText('Shift scheduled');

	const row = mp.locator('tbody tr').filter({ hasText: note });
	await expect(row).toBeVisible();
	await expect(row.locator('.badge')).toContainText('override');
	await row.locator('form[action="?/delshift"] button').click();
	await expect(banner(mp, 'success')).toContainText('Shift removed');
	await expect(mp.locator('tbody tr').filter({ hasText: note })).toHaveCount(0);
});

test('integrations: slack stub add and remove', async ({ browser }) => {
	const stamp = Date.now();
	const name = `e2e-slack-${stamp}`;
	const mp = await (await browser.newContext()).newPage();
	await login(mp, 'manager@demo.local');
	await mp.goto('/notifications');
	await hydrated(mp);
	await expect(mp.getByText(/Integrations \(/)).toBeVisible();

	const form = mp.locator('form[action="?/addhook"]');
	await form.locator('input[name="hook_name"]').fill(name);
	await form.locator('select[name="platform"]').selectOption('slack');
	await form.locator('input[name="url"]').fill('https://example.com/inbound');
	await form.getByRole('button', { name: 'Add integration' }).click();
	await expect(banner(mp, 'success')).toContainText('saved');
	const row = mp.locator('li').filter({ hasText: name });
	await expect(row).toBeVisible();
	await expect(row.locator('.badge').first()).toHaveText('slack');

	await row.getByRole('button', { name: 'remove' }).click();
	await expect(banner(mp, 'success')).toContainText('removed');
	await expect(mp.locator('li').filter({ hasText: name })).toHaveCount(0);
});

test('admin bulk-imports people from CSV: preview then commit', async ({ browser }) => {
	const stamp = Date.now();
	const email = `e2e-import-${stamp}@example.test`;
	const p = await (await browser.newContext()).newPage();
	await login(p, 'admin@demo.local');
	await p.goto('/admin?tab=import');
	await hydrated(p);

	await expect(p.getByRole('heading', { name: 'Bulk import' })).toBeVisible();
	await p.locator('textarea[name="csv"]').fill(`email,name,role\n${email},E2E Importee,agent`);

	// Preview first: the honest contract is "read the report before writing".
	await p.getByRole('button', { name: 'Preview (dry run)' }).click();
	await expect(p.getByText(/Dry run/)).toBeVisible();
	await expect(p.locator('tbody .badge').first()).toHaveText('would_invite');

	// Then commit for real, same panel, same CSV (the action echoes it back).
	await p.getByRole('button', { name: 'Import for real' }).click();
	await expect(p.getByText('1 imported, 0 skipped, 0 failed')).toBeVisible();
	await expect(p.locator('tbody .badge').first()).toHaveText('invited');
	await expect(p.getByText(email)).toBeVisible();
});

test('onboarding wizard: live checklist and inline invitation preview', async ({ browser }) => {
	const stamp = Date.now();
	const p = await (await browser.newContext()).newPage();
	await login(p, 'admin@demo.local');
	await p.goto('/onboarding');
	await hydrated(p);

	// The checklist is derived from live data — it renders as such.
	await expect(p.getByRole('heading', { name: /Welcome to/ })).toBeVisible();
	await expect(p.getByText('Invite the team')).toBeVisible();
	await expect(p.getByText(/calendars?.*policies?/i).first()).toBeVisible();

	// Invitations happen right here: preview must preview, not write.
	await p.locator('textarea[name="csv"]').fill(`email,name\nwizard-${stamp}@example.test,Wizard Guest`);
	await p.getByRole('button', { name: 'Preview (dry run)' }).click();
	await expect(p.locator('tbody .badge').first()).toHaveText('would_invite');
});

test('workbench: the home page is role-aware', async ({ browser }) => {
	// --- staff land on a workbench: KPI doors, their queue, triage
	const ap = await (await browser.newContext()).newPage();
	await login(ap, 'agent@demo.local');
	await ap.goto('/');
	await hydrated(ap);
	await expect(ap.getByRole('heading', { level: 1, name: /Welcome back/ })).toBeVisible();
	const kpis = ap.getByTestId('kpi-strip');
	await expect(kpis).toBeVisible();
	const doors = [
		'My Open Work',
		'Unassigned Triage',
		'SLA Attainment (7d)',
		'Pending Approvals',
		'Major Incidents',
		'On-Call Now'
	];
	for (const k of doors) {
		await expect(kpis.getByRole('heading', { name: k })).toBeVisible();
	}
	await expect(ap.getByRole('heading', { name: 'My Open Queue' })).toBeVisible();
	// requester widgets and admin diagnostics stay off an agent's desk
	await expect(ap.getByRole('heading', { name: 'My active tickets' })).toHaveCount(0);
	await expect(ap.getByText('Platform & MCP Diagnostics')).toHaveCount(0);
	// every KPI is a door into the list behind the number
	await kpis.getByRole('link', { name: /My Open Work/ }).click();
	await ap.waitForURL(/\/tickets\?mine=1/);

	// --- requesters get a help-first home, no staff KPIs
	const rp = await (await browser.newContext()).newPage();
	await login(rp, 'requester@demo.local');
	await rp.goto('/');
	await hydrated(rp);
	await expect(rp.getByRole('heading', { level: 1, name: /how can we help/ })).toBeVisible();
	await expect(rp.getByTestId('kpi-strip')).toHaveCount(0);
	await expect(rp.getByRole('heading', { name: 'My active tickets' })).toBeVisible();
	await expect(rp.getByRole('heading', { name: 'My catalog orders' })).toBeVisible();
	await expect(rp.getByRole('link', { name: 'Get Help' })).toBeVisible();
});

test('tickets: save the current filters as a named view, reopen it, delete it', async ({ browser }) => {
	const viewName = `e2e view ${Date.now()}`;
	const ap = await (await browser.newContext()).newPage();
	await login(ap, 'agent@demo.local');
	await ap.goto('/tickets?priority=high&view=all');
	await hydrated(ap);

	await ap.getByRole('button', { name: 'Save view' }).click();
	const dlg = ap.getByRole('dialog', { name: 'Save this view' });
	await expect(dlg).toBeVisible();
	await expect(dlg).toContainText('high');
	await dlg.locator('input[name="name"]').fill(viewName);
	await Promise.all([
		ap.waitForResponse((r) => r.url().includes('/saveView') && r.request().method() === 'POST'),
		dlg.getByRole('button', { name: 'Save view' }).click()
	]);
	await expect(dlg).toHaveCount(0);
	const chip = ap.getByRole('link', { name: viewName, exact: true });
	await expect(chip).toHaveAttribute('aria-current', 'true');

	// from an unfiltered list, the chip restores the saved filters
	await ap.goto('/tickets');
	await hydrated(ap);
	await expect(chip).not.toHaveAttribute('aria-current', 'true');
	await chip.click();
	await ap.waitForURL(/priority=high/);
	await expect(ap.locator('form[method="GET"] select[name="priority"]')).toHaveValue('high');

	// deleting goes through the shared ConfirmDialog
	await ap.getByRole('button', { name: `Delete view ${viewName}` }).click();
	const confirm = ap.getByRole('dialog', { name: /Delete view/ });
	await expect(confirm).toBeVisible();
	await confirm.getByRole('button', { name: 'Delete', exact: true }).click();
	await expect(chip).toHaveCount(0);

	// server truth: the view stays gone after a full reload
	await ap.goto('/tickets');
	await hydrated(ap);
	await expect(chip).toHaveCount(0);
});

test('ticket composer: public reply and internal work note tabs', async ({ browser }) => {
	const note = `e2e internal note ${Date.now()}`;
	const ap = await (await browser.newContext()).newPage();
	await login(ap, 'agent@demo.local');
	await ap.goto('/tickets');
	await hydrated(ap);
	const first = (
		await ap.locator('tbody tr td.font-mono a').filter({ hasText: /^(INC|REQ)-/ }).first().innerText()
	).trim();
	await ap.goto(`/tickets/${first}`);
	await hydrated(ap);

	const modes = ap.getByRole('tablist', { name: 'Composer mode' });
	const publicTab = modes.getByRole('tab', { name: 'Public reply' });
	const internalTab = modes.getByRole('tab', { name: 'Internal work note' });
	const staffOnly = ap.getByText('The requester will not see this note.');

	// public reply is the default
	await expect(publicTab).toHaveAttribute('aria-selected', 'true');
	await expect(ap.getByRole('textbox', { name: 'Reply', exact: true })).toBeVisible();
	await expect(ap.getByRole('button', { name: 'Send', exact: true })).toBeVisible();
	await expect(staffOnly).toHaveCount(0);

	// switching to a work note changes the textbox, the warning and the submit
	await internalTab.click();
	await expect(internalTab).toHaveAttribute('aria-selected', 'true');
	await expect(publicTab).not.toHaveAttribute('aria-selected', 'true');
	await expect(staffOnly).toBeVisible();
	await ap.getByRole('textbox', { name: 'Internal work note' }).fill(note);
	await ap.getByRole('button', { name: 'Add note', exact: true }).click();
	// The note is also copied into the activity row. The comment is the one with the badge.
	const posted = ap.locator('li').filter({ hasText: note }).filter({ has: ap.locator('.badge', { hasText: 'internal' }) });
	await expect(posted).toBeVisible();
	await expect(posted.locator('.badge', { hasText: 'internal' })).toBeVisible();

	// and back again
	await publicTab.click();
	await expect(publicTab).toHaveAttribute('aria-selected', 'true');
	await expect(ap.getByRole('textbox', { name: 'Reply', exact: true })).toBeVisible();
	await expect(staffOnly).toHaveCount(0);
});

test('api tokens: mint one, revoke it through the confirm dialog', async ({ browser }) => {
	const name = `e2e-token-${Date.now()}`;
	const p = await (await browser.newContext()).newPage();
	await login(p, 'admin@demo.local');
	await p.goto('/admin/tokens');
	await hydrated(p);

	await p.locator('form[action="?/mint"] input[name="name"]').fill(name);
	await p.getByRole('button', { name: 'Create token' }).click();
	await expect(banner(p, 'success')).toContainText('Token created');
	const row = p.locator('tbody tr').filter({ hasText: name });
	await expect(row).toBeVisible();

	await row.getByRole('button', { name: 'Revoke' }).click();
	const confirm = p.getByRole('dialog', { name: /Revoke token/ });
	await expect(confirm).toBeVisible();
	await confirm.getByRole('button', { name: 'Revoke token', exact: true }).click();
	await expect(confirm).toBeHidden();
	await expect(p.locator('tbody tr').filter({ hasText: name })).toHaveCount(0);

	// server truth: the active list no longer carries it after a full reload
	await p.goto('/admin/tokens');
	await hydrated(p);
	await expect(p.locator('tbody tr').filter({ hasText: name })).toHaveCount(0);
});

test('profile: changing the password keeps this session and signs the others out', async ({ browser }) => {
	const email = 'requester@demo.local';
	// A second browser for the same user, signed in first and then left idle.
	const other = await (await browser.newContext()).newPage();
	await login(other, email);
	const p = await (await browser.newContext()).newPage();
	await login(p, email);
	await p.goto('/profile');
	await hydrated(p);

	// Every journey signs in with PW, so "change" it to itself: the action still
	// verifies the current password, rehashes, and revokes the other sessions,
	// and a failure halfway can never strand the shared demo user.
	const form = p.locator('form[action="?/password"]');
	await form.locator('input[name="current_password"]').fill(PW);
	await form.locator('input[name="new_password"]').fill(PW);
	await form.locator('input[name="confirm_password"]').fill(PW);
	await expect(form.getByText('Passwords match')).toBeVisible();
	await form.getByRole('button', { name: 'Change password' }).click();
	await expect(banner(p, 'success')).toContainText('Password changed');
	await expect(banner(p, 'error')).toHaveCount(0);

	// this browser is still signed in after a full navigation
	await p.goto('/profile');
	await hydrated(p);
	await expect(p.getByRole('button', { name: 'Account menu' })).toBeVisible();
	await expect(p.getByText('this session')).toBeVisible();

	// the other browser was signed out, and the password still works for it
	await other.goto('/profile');
	await other.waitForURL(/\/login/);
	await hydrated(other);
	await login(other, email);
	await expect(other.getByRole('button', { name: 'Account menu' })).toBeVisible();
});

test('admin workflow editor: add a status, then delete it', async ({ browser }) => {
	const key = `e2e_hold_${Date.now()}`;
	const p = await (await browser.newContext()).newPage();
	await login(p, 'admin@demo.local');
	await p.goto('/admin?tab=workflow');
	await hydrated(p);
	await expect(p.getByRole('heading', { name: 'Statuses', exact: true })).toBeVisible();

	const add = p.locator('form[action$="/addStatus"]');
	await add.getByLabel('status name', { exact: true }).fill(key);
	await add.getByLabel('status category', { exact: true }).selectOption('pending');
	await add.getByRole('button', { name: 'Add status' }).click();
	await expect(banner(p, 'success')).toContainText('added to');
	const row = p.locator('tbody tr').filter({ has: p.locator('td.font-mono', { hasText: key }) });
	await expect(row).toBeVisible();
	await expect(row.locator('.badge').first()).toHaveText('pending');

	// clean up through the shared ConfirmDialog so the tenant schema stays as seeded
	await row.getByRole('button', { name: 'Delete', exact: true }).click();
	const confirm = p.getByRole('dialog', { name: /Delete status/ });
	await expect(confirm).toBeVisible();
	await confirm.getByRole('button', { name: 'Delete', exact: true }).click();
	await expect(banner(p, 'success')).toContainText('deleted');
	await expect(p.locator('tbody tr').filter({ has: p.locator('td.font-mono', { hasText: key }) })).toHaveCount(0);
});

test('Enterprise Wave 4-5 UI surfaces: routing simulator, automations, change freezes, and monitoring alerts', async ({ browser }) => {
	const p = await (await browser.newContext()).newPage();
	await login(p, 'admin@demo.local');

	// 1. Queues page renders Automations and Dry-Run Routing Simulator
	await p.goto('/queues');
	await hydrated(p);
	await expect(p.getByRole('heading', { name: /Automations/i }).first()).toBeVisible();
	await expect(p.getByRole('heading', { name: /Routing simulator|Dry-run/i }).first()).toBeVisible();

	// 2. Changes page renders Change Freeze Windows
	await p.goto('/changes');
	await hydrated(p);
	await expect(p.getByRole('heading', { name: /Change freeze windows/i }).first()).toBeVisible();

	// 3. Incidents page renders Monitoring Alerts
	await p.goto('/incidents');
	await hydrated(p);
	await expect(p.getByRole('heading', { name: /Monitoring alerts/i }).first()).toBeVisible();

	// 4. CMDB Assets view renders Contracts & Licenses
	await p.goto('/cmdb?tab=assets');
	await hydrated(p);
	await expect(p.getByRole('heading', { name: /Contracts/i }).first()).toBeVisible();
	await expect(p.getByRole('heading', { name: /Licenses/i }).first()).toBeVisible();
});

