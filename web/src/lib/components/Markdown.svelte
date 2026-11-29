<script lang="ts" module>
	// Small markdown renderer. It parses to a typed tree and renders with
	// Svelte elements: there is no {@html}, so user text can never become
	// markup. Links are limited to http(s):// and site-relative "/" paths.

	export type Inline =
		| { t: 'text'; v: string }
		| { t: 'code'; v: string }
		| { t: 'br' }
		| { t: 'strong' | 'em'; c: Inline[] }
		| { t: 'link'; href: string; c: Inline[] };

	export type Block =
		| { t: 'h'; level: 1 | 2 | 3 | 4; c: Inline[] }
		| { t: 'p'; c: Inline[] }
		| { t: 'code'; v: string; lang: string }
		| { t: 'ul' | 'ol'; items: Inline[][] }
		| { t: 'quote'; c: Block[] }
		| { t: 'hr' };

	const INLINE_RE =
		/`([^`\n]+)`|\*\*(?!\s)(.+?)\*\*|__(?!\s)(.+?)__|\*(?![\s*])(.+?)\*|(?<![\w])_(?![\s_])(.+?)_(?![\w])|\[([^\]\n]+)\]\(([^)\s]+)\)/g;

	export function safeHref(href: string): string | null {
		if (/\\|%5[cC]/.test(href)) return null;
		return /^https?:\/\/[^\s]+$/i.test(href) || /^\/(?!\/)[^\s]*$/.test(href) ? href : null;
	}

	export function parseInline(src: string, depth = 0): Inline[] {
		const out: Inline[] = [];
		let last = 0;
		const push = (v: string) => v && out.push({ t: 'text', v });
		for (const m of src.matchAll(INLINE_RE)) {
			push(src.slice(last, m.index));
			last = m.index + m[0].length;
			const nest = (s: string) => (depth < 4 ? parseInline(s, depth + 1) : [{ t: 'text', v: s } as Inline]);
			if (m[1] !== undefined) out.push({ t: 'code', v: m[1] });
			else if (m[2] !== undefined || m[3] !== undefined) out.push({ t: 'strong', c: nest(m[2] ?? m[3]) });
			else if (m[4] !== undefined || m[5] !== undefined) out.push({ t: 'em', c: nest(m[4] ?? m[5]) });
			else {
				const href = safeHref(m[7]);
				// Unsafe URL: keep the label as plain text, drop the link.
				if (href) out.push({ t: 'link', href, c: nest(m[6]) });
				else push(m[6]);
			}
		}
		push(src.slice(last));
		return out;
	}

	function paragraph(lines: string[]): Inline[] {
		const out: Inline[] = [];
		lines.forEach((l, i) => {
			if (i > 0) out.push({ t: 'br' });
			out.push(...parseInline(l.trim()));
		});
		return out;
	}

	export function parseBlocks(src: string, depth = 0): Block[] {
		const lines = src.replace(/\r\n?/g, '\n').split('\n');
		const blocks: Block[] = [];
		let para: string[] = [];
		const flush = () => {
			if (para.length) blocks.push({ t: 'p', c: paragraph(para) });
			para = [];
		};
		let i = 0;
		while (i < lines.length) {
			const line = lines[i];
			const fence = /^\s*```\s*([\w+-]*)\s*$/.exec(line);
			const heading = /^\s{0,3}(#{1,4})\s+(.*?)\s*#*\s*$/.exec(line);
			const ul = /^\s*[-*+]\s+(.*)$/.exec(line);
			const ol = /^\s*\d+[.)]\s+(.*)$/.exec(line);
			if (fence) {
				flush();
				const body: string[] = [];
				i++;
				while (i < lines.length && !/^\s*```\s*$/.test(lines[i])) body.push(lines[i++]);
				i++; // closing fence (or EOF for an unterminated block)
				blocks.push({ t: 'code', v: body.join('\n'), lang: fence[1] });
			} else if (line.trim() === '') {
				flush();
				i++;
			} else if (heading) {
				flush();
				blocks.push({ t: 'h', level: heading[1].length as 1 | 2 | 3 | 4, c: parseInline(heading[2]) });
				i++;
			} else if (/^\s{0,3}([-*_])(\s*\1){2,}\s*$/.test(line)) {
				flush();
				blocks.push({ t: 'hr' });
				i++;
			} else if (/^\s{0,3}>/.test(line)) {
				flush();
				const q: string[] = [];
				while (i < lines.length && /^\s{0,3}>/.test(lines[i])) q.push(lines[i++].replace(/^\s{0,3}>\s?/, ''));
				blocks.push({ t: 'quote', c: depth < 3 ? parseBlocks(q.join('\n'), depth + 1) : [{ t: 'p', c: paragraph(q) }] });
			} else if (ul || ol) {
				flush();
				const ordered = !!ol;
				const re = ordered ? /^\s*\d+[.)]\s+(.*)$/ : /^\s*[-*+]\s+(.*)$/;
				const items: Inline[][] = [];
				while (i < lines.length) {
					const m = re.exec(lines[i]);
					if (!m) break;
					items.push(parseInline(m[1]));
					i++;
				}
				blocks.push({ t: ordered ? 'ol' : 'ul', items });
			} else {
				para.push(line);
				i++;
			}
		}
		flush();
		return blocks;
	}
</script>

<script lang="ts">
	interface Props {
		source?: string;
		class?: string;
	}

	let { source = '', class: cls = '' }: Props = $props();

	const blocks = $derived(parseBlocks(source));
</script>

{#snippet inl(nodes: Inline[])}
	{#each nodes as n, i (i)}
		{#if n.t === 'text'}{n.v}{:else if n.t === 'br'}<br />{:else if n.t === 'code'}<code>{n.v}</code>{:else if n.t === 'strong'}<strong
				>{@render inl(n.c)}</strong
			>{:else if n.t === 'em'}<em>{@render inl(n.c)}</em>{:else if n.t === 'link'}<a
				href={n.href}
				rel="noopener noreferrer nofollow"
				target={n.href.startsWith('/') ? undefined : '_blank'}>{@render inl(n.c)}</a
			>{/if}
	{/each}
{/snippet}

{#snippet blks(list: Block[])}
	{#each list as b, i (i)}
		{#if b.t === 'h'}
			<svelte:element this={`h${b.level}`}>{@render inl(b.c)}</svelte:element>
		{:else if b.t === 'p'}
			<p>{@render inl(b.c)}</p>
		{:else if b.t === 'code'}
			<pre><code data-lang={b.lang || undefined}>{b.v}</code></pre>
		{:else if b.t === 'ul'}
			<ul>
				{#each b.items as item, j (j)}<li>{@render inl(item)}</li>{/each}
			</ul>
		{:else if b.t === 'ol'}
			<ol>
				{#each b.items as item, j (j)}<li>{@render inl(item)}</li>{/each}
			</ol>
		{:else if b.t === 'quote'}
			<blockquote>{@render blks(b.c)}</blockquote>
		{:else if b.t === 'hr'}
			<hr />
		{/if}
	{/each}
{/snippet}

<div class="qt-markdown {cls}">
	{@render blks(blocks)}
</div>
