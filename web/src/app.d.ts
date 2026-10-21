// See https://svelte.dev/docs/kit/types#app.d.ts
declare global {
	namespace App {
		interface Error {
			code?: string;
			requestId?: string;
		}

		interface Locals {
			/** Base URL of the Go API as seen from the server process. */
			apiBase: string;
			/** Session cookie header forwarded to the API during SSR. */
			cookieHeader?: string;
		}

		interface PageData {
			appVersion?: string;
		}
	}
}

export {};
