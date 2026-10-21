import adapter from '@sveltejs/adapter-node';
import { sveltekit } from '@sveltejs/kit/vite';
import tailwindcss from '@tailwindcss/vite';
import { defineConfig } from 'vite';

const apiTarget = process.env.QUIK_API_URL ?? 'http://localhost:8090';

// Kit 3 derives its "self" origin as https (adapter-node assumes a TLS-terminating
// proxy), so plain-HTTP form posts fail its CSRF check. Compose bakes the plain dev
// origin in at image build time; TLS deployments leave this unset.
const trustedOrigins = (process.env.PUBLIC_WEB_TRUSTED_ORIGINS ?? '')
	.split(',')
	.map((s) => s.trim())
	.filter(Boolean);

// Origins the browser talks to directly (SSE, command palette, avatars). Compose serves the
// API on :8090 while the UI is on :3000, so those must be allowed alongside any origin
// supplied at build time via PUBLIC_API_URL / PUBLIC_WEB_TRUSTED_ORIGINS.
function originOf(value: string): string | null {
	try {
		return new URL(value).origin;
	} catch {
		return null;
	}
}
const browserOrigins: `${string}.${string}`[] = [
	...new Set(
		[
			'http://localhost:8090',
			'http://127.0.0.1:8090',
			process.env.PUBLIC_API_URL ?? '',
			...trustedOrigins
		]
			.map((v) => originOf(v.trim()))
			.filter((v): v is `${string}.${string}` => Boolean(v))
	)
];

export default defineConfig(({ command }) => {
	// CSP via Kit's native csp config: Kit manages the per-request nonce for the
	// inline script it renders itself (app.html's theme.js is external on purpose).
	// Dev keeps script-src 'unsafe-inline' because Vite's HMR injects un-nonceable
	// bootstrap code; the production build is the strict one smoke asserts on.
	const dev = command === 'serve';
	return {
		plugins: [
			tailwindcss(),
			sveltekit({
				compilerOptions: {
					// Runes everywhere (Svelte 5). Can be dropped in Svelte 6.
					runes: ({ filename }) =>
						filename.split(/[/\\]/).includes('node_modules') ? undefined : true
				},
				csrf: { trustedOrigins },
				csp: {
					mode: 'auto',
					// Values are bare: Kit wraps keywords in single quotes itself.
					directives: {
						'default-src': ['self'],
						'script-src': dev ? ['self', 'unsafe-inline'] : ['self'],
						// Svelte injects component <style> blocks; inline styles need this.
						'style-src': ['self', 'unsafe-inline'],
						// Browser-side SSE, command-palette search and avatars hit PUBLIC_API_URL
						// directly (port 8090 under Compose), so that origin must be allowed.
						'connect-src': ['self', ...browserOrigins, 'https:'],
						'img-src': ['self', 'data:', ...browserOrigins, 'https:'],
						'object-src': ['none'],
						'base-uri': ['self'],
						'frame-ancestors': ['none'],
						// form-action does not fall back to default-src.
						'form-action': ['self']
					}
				},
				adapter: adapter({ out: 'build', precompress: true })
			})
		],
		server: {
			proxy: {
				// Dev convenience: browser traffic to /api and /mcp goes to the Go server.
				// In production the Go API and this server sit behind the same ingress.
				'/api': { target: apiTarget, changeOrigin: true },
				'/mcp': { target: apiTarget, changeOrigin: true }
			}
		},
		ssr: {
			// The runtime image carries no node_modules, so the server bundle must be
			// self-contained: Kit's auto-external would leave `import ... 'chart.js/auto'`
			// from the reports page dangling and crash the SSR render (500).
			noExternal: ['chart.js']
		},
		build: {
			target: 'es2023'
		}
	};
});
