// Regenerate the UI screenshots used by README / docs/SCREENSHOTS.md.
//
// Runs against the live compose stack (web :3000, API :8090) with the demo
// tenant seeded. From the web/ directory:
//
//   node scripts/screenshots.mjs           # writes ../../docs/screenshots/*.png
//
// Shots are viewport-sized (1440×900, light theme) so they stay diffable and
// predictable. Every page wait goes through the same hydration gate the e2e
// suite uses — the SSR paint looks complete before client JS attaches.
import { chromium } from '@playwright/test';
import { mkdirSync } from 'node:fs';
import { join, dirname } from 'node:path';
import { fileURLToPath } from 'node:url';

const BASE = process.env.E2E_BASE ?? 'http://localhost:3000';
const API = process.env.API_BASE ?? 'http://localhost:8090';
const OUT = join(dirname(fileURLToPath(import.meta.url)), '..', '..', 'docs', 'screenshots');

const EMAIL = 'admin@demo.local';
const PASSWORD = 'ChangeMe!23';
const TENANT = 'demo';

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

/** Same gate as web/e2e: the layout sets data-qt-hydrated once handlers are live. */
async function hydrated(page) {
	await page.waitForFunction(() => document.documentElement.dataset.qtHydrated === 'true');
	await page.waitForLoadState('networkidle');
}

/** Pick a fresh open incident so the detail shot has a live SLA panel. */
async function pickIncident() {
	const res = await fetch(`${API}/api/v1/auth/login`, {
		method: 'POST',
		headers: { 'Content-Type': 'application/json' },
		body: JSON.stringify({ email: EMAIL, password: PASSWORD, tenant: TENANT })
	});
	if (!res.ok) throw new Error(`api login: ${res.status}`);
	const cookie = (res.headers.getSetCookie?.() ?? [])
		.map((c) => c.split(';')[0])
		.join('; ');
	const list = await (
		await fetch(`${API}/api/v1/tickets?view=all&sort=created_at&dir=desc&limit=40`, {
			headers: { cookie }
		})
	).json();
	const rows = list.items ?? [];
	return (
		rows.find((t) => t.ticket_type === 'incident' && t.status_category === 'open') ??
		rows.find((t) => t.ticket_type === 'incident') ??
		rows[0]
	)?.number;
}

const browser = await chromium.launch();
const ctx = await browser.newContext({
	viewport: { width: 1440, height: 900 },
	deviceScaleFactor: 1
});
const page = await ctx.newPage();
mkdirSync(OUT, { recursive: true });

async function shot(name, { path, wait, scroll, settle = 250 } = {}) {
	await page.goto(`${BASE}${path}`, { waitUntil: 'domcontentloaded' });
	await hydrated(page);
	if (wait) await page.waitForSelector(wait);
	if (scroll) {
		await page.locator(scroll).first().scrollIntoViewIfNeeded();
	}
	await sleep(settle);
	await page.screenshot({ path: join(OUT, `${name}.png`) });
	console.log(`  ${name}.png`);
}

try {
	// Logged-out landing first, then the signed-in tour as admin.
	await shot('01-landing', { path: '/' });

	await page.goto(`${BASE}/login`, { waitUntil: 'domcontentloaded' });
	await hydrated(page);
	await page.fill('input[name="email"]', EMAIL);
	await page.fill('input[name="password"]', PASSWORD);
	await page.fill('input[name="tenant"]', TENANT);
	await page.getByRole('button', { name: 'Sign in' }).click();
	await page.waitForURL(`${BASE}/`, { waitUntil: 'domcontentloaded' });
	await hydrated(page);
	await sleep(300);
	await page.screenshot({ path: join(OUT, '02-overview.png') });
	console.log('  02-overview.png');

	const incident = await pickIncident();
	await shot('03-tickets', { path: '/tickets', wait: 'table tbody tr' });
	await shot('04-board', { path: '/tickets?board=1', wait: 'h3:has-text("in progress")' });
	if (incident) await shot('05-ticket', { path: `/tickets/${incident}`, wait: 'text=Move ticket' });
	await shot('06-incidents', { path: '/incidents' });
	await shot('07-problems', { path: '/problems' });
	await shot('08-changes', { path: '/changes' });
	await shot('09-cmdb', { path: '/cmdb', wait: 'table tbody tr' });

	// Graph view of postgres-primary (which has rich downstream impact nodes).
	await shot('10-cmdb-graph', {
		path: '/cmdb/postgres-primary',
		wait: 'svg[aria-label="impact graph"]',
		scroll: 'svg[aria-label="impact graph"]',
		settle: 400
	});

	await shot('11-catalog', { path: '/catalog' });
	await shot('12-kb', { path: '/kb' });
	await shot('13-sla', { path: '/sla' });
	await shot('14-oncall', { path: '/oncall' });
	await shot('15-reports', { path: '/reports', settle: 1200 }); // charts animate
	await shot('16-portal', { path: '/portal' });
	await shot('17-admin', { path: '/admin' });
	await shot('18-queues', { path: '/queues' });
	await shot('19-notifications', { path: '/notifications' });
} finally {
	await browser.close();
}
