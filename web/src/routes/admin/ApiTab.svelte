<script lang="ts">
	interface Props {
		/** PUBLIC_API_URL (e.g. http://localhost:8090 under Compose); empty when the API shares the web origin. */
		publicApiBase?: string;
	}
	let { publicApiBase = '' }: Props = $props();

	// Prefer the configured API origin; fall back to the browser's own origin.
	const base = $derived(publicApiBase || (typeof window !== 'undefined' ? window.location.origin : ''));
</script>

<div class="grid gap-3 md:grid-cols-2">
	<a class="card bg-base-100 shadow-sm p-4 hover:bg-base-200" href="{base}/api/v1/openapi.yaml" target="_blank" rel="noreferrer">
		<h3 class="font-semibold">OpenAPI 3.1 ⇗</h3>
		<p class="text-xs opacity-60 mt-1">The full REST contract, served live with ETag caching. Typed clients are generated from this file.</p>
	</a>
	<div class="card bg-base-100 shadow-sm p-4">
		<h3 class="font-semibold">MCP endpoint</h3>
		<p class="text-xs opacity-60 mt-1">Streamable HTTP at <code>/mcp</code> (same bearer tokens as REST). Every tool maps to a REST-callable action — a token can never do more over MCP.</p>
		<p class="font-mono text-xs mt-2 break-all">{base}/mcp</p>
	</div>
	<a class="card bg-base-100 shadow-sm p-4 hover:bg-base-200" href="/admin/tokens">
		<h3 class="font-semibold">API tokens</h3>
		<p class="text-xs opacity-60 mt-1">Mint, scope, and revoke machine credentials.</p>
	</a>
	<a class="card bg-base-100 shadow-sm p-4 hover:bg-base-200" href="{base}/.well-known/oauth-protected-resource" target="_blank" rel="noreferrer">
		<h3 class="font-semibold">OAuth metadata ⇗</h3>
		<p class="text-xs opacity-60 mt-1">RFC 9728 protected-resource document: the permission strings double as scopes.</p>
	</a>
</div>
