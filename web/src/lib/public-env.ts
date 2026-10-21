/**
 * Browser-side API origin helper.
 *
 * Under Compose the web server (:3000) and the Go API (:8090) are different origins and
 * no `/api` proxy exists in the production image, so a relative `/api/v1/...` fetch from
 * the browser 404s. The layout load exposes the runtime `PUBLIC_API_URL` as `apiPublic`;
 * pass it here to build an absolute URL. An empty base falls back to a relative path,
 * which is correct behind an ingress (or the vite dev proxy) that serves both.
 */
export function publicApi(base: string | null | undefined, path: string): string {
	const root = (base ?? '').replace(/\/+$/, '');
	return `${root}${path.startsWith('/') ? path : `/${path}`}`;
}
