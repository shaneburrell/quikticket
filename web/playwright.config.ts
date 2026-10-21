import { defineConfig, devices } from '@playwright/test';

/**
 * E2E runs against the live compose stack (web :3000, API :8090).
 * CI starts compose first — see .github/workflows/ci.yml.
 */
export default defineConfig({
	testDir: './e2e',
	timeout: 90_000,
	expect: { timeout: 15_000 },
	fullyParallel: false,
	workers: 1,
	// One retry on CI only: the runner is contended and argon2 logins make
	// journeys slow. The real fix for the observed flakes was the hydration
	// gate in journeys.spec.ts; this is belt for the remaining slowness.
	retries: process.env.CI ? 1 : 0,
	reporter: [['list']],
	use: {
		baseURL: process.env.E2E_BASE ?? 'http://localhost:3000',
		trace: 'retain-on-failure'
	},
	projects: [
		{ name: 'chromium', use: { ...devices['Desktop Chrome'] } },
		{ name: 'firefox', use: { ...devices['Desktop Firefox'] } }
	]
});
