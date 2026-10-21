<script lang="ts">
	import { enhance, type SubmitFunction } from '$app/forms';
	import Icon from '#lib/components/Icon.svelte';

	interface Props {
		ticket: { number?: string; title: string; requester_name?: string | null };
		staff: boolean;
		kbSuggestions: { number: string; title: string }[];
		macros?: { id: string; name: string; body_template: string; comment_visibility: string }[];
		triageCi?: string;
		lastCommentId?: string;
		/** Signed-in agent's display name, substituted for {{agent.name}} in macros. */
		userName?: string;
		error?: string;
		/** The page's enhance factory: marks local writes and raises the stale banner. */
		submit: (opts: { onOk?: () => void; reset?: boolean; pending?: (p: boolean) => void }) => SubmitFunction;
		/** Fired as the agent types, so peers can see a reply is in progress. */
		onTyping?: () => void;
	}
	let { ticket, staff, kbSuggestions, macros = [], triageCi, lastCommentId, userName = 'Support', error, submit, onTyping }: Props =
		$props();

	// ---- comment composer + AI drafting with citations ----
	let note = $state('');
	let isInternal = $state(false);
	let sending = $state(false);
	let macroQuery = $derived.by(() => {
		const trimmed = note.trimStart();
		if (!trimmed.startsWith('/')) return null;
		const firstLine = trimmed.split('\n')[0] ?? '';
		return firstLine.slice(1).toLowerCase();
	});
	let matchingMacros = $derived(
		macroQuery !== null
			? macros.filter((m) => m.name.toLowerCase().includes(macroQuery)).slice(0, 6)
			: []
	);
	function insertMacro(m: { name: string; body_template: string; comment_visibility: string }) {
		const rendered = m.body_template
			.replaceAll('{{ticket.number}}', ticket.number ?? '')
			.replaceAll('{{ticket.title}}', ticket.title)
			.replaceAll('{{requester.name}}', ticket.requester_name ?? 'there')
			.replaceAll('{{agent.name}}', userName);
		note = rendered;
		isInternal = m.comment_visibility === 'internal';
	}
	function draftReply() {
		const lines: string[] = [`Hi ${ticket.requester_name ?? 'there'},`, ''];
		lines.push(`Thanks for reporting "${ticket.title}". Our knowledge base has guidance for this:`);
		lines.push('');
		for (const a of kbSuggestions) lines.push(`- [${a.title}](/kb/${a.number})`);
		if (triageCi) lines.push('', `This ticket is linked to system: ${triageCi}.`);
		lines.push(
			'',
			'If the steps in those articles do not clear it up, reply here and the queue picks it straight back up.',
			'',
			'— the IT service desk (draft assisted by quikticket AI)'
		);
		const draft = lines.join('\n');
		// Never clobber what the agent already typed: append below it.
		if (note.trim()) {
			note = `${note.trimEnd()}\n\n${draft}`;
		} else {
			note = draft;
			isInternal = false;
		}
	}
	function composerKeydown(e: KeyboardEvent & { currentTarget: HTMLTextAreaElement }) {
		if (e.key === 'Enter' && (e.metaKey || e.ctrlKey)) {
			e.preventDefault();
			if (!sending) e.currentTarget.form?.requestSubmit();
		}
	}
</script>

<form method="POST" action="?/comment"
	use:enhance={submit({ reset: false, onOk: () => (note = ''), pending: (p) => (sending = p) })}
	class="mt-4 p-3 rounded-box border {isInternal ? 'surface-note' : 'border-base-300'}">
	<input type="hidden" name="last_comment_id" value={lastCommentId ?? ''} />
	<input type="hidden" name="visibility" value={staff && isInternal ? 'internal' : 'public'} />
	{#if error}<div class="alert alert-error alert-sm mb-2">{error}</div>{/if}
	{#if staff}
		<div role="tablist" aria-label="Composer mode" class="tabs tabs-box tabs-sm mb-2 w-fit">
			<button type="button" role="tab" class="tab gap-1 {!isInternal ? 'tab-active' : ''}"
				aria-selected={!isInternal} onclick={() => (isInternal = false)}>Public reply</button>
			<button type="button" role="tab" class="tab gap-1 {isInternal ? 'tab-active' : ''}"
				aria-selected={isInternal} onclick={() => (isInternal = true)}>
				<Icon name="lock" class="size-3.5" />Internal work note
			</button>
		</div>
		{#if isInternal}
			<p class="text-xs mb-2 flex items-center gap-1 text-muted">
				<span class="badge badge-warning badge-sm gap-1"><Icon name="lock" class="size-3" />Staff only</span>
				The requester will not see this note.
			</p>
		{/if}
	{/if}
	<textarea
		name="body"
		bind:value={note}
		oninput={() => onTyping?.()}
		onkeydown={composerKeydown}
		class="textarea textarea-bordered w-full bg-base-100"
		rows="4"
		aria-label={isInternal ? 'Internal work note' : 'Reply'}
		placeholder={isInternal
			? 'Internal work note visible only to staff… (type / for macros, Cmd+Enter to send)'
			: 'Reply to the requester… (type / for macros, Markdown supported, Cmd+Enter to send)'}
	></textarea>
	{#if staff && matchingMacros.length > 0}
		<div class="mt-1 rounded-box border border-base-300 bg-base-200 p-1.5 text-xs space-y-1">
			<div class="px-2 py-0.5 text-[11px] uppercase tracking-wider opacity-60">Macros (click to insert)</div>
			{#each matchingMacros as m (m.id)}
				<button
					type="button"
					class="w-full text-left px-2 py-1 rounded hover:bg-base-300 flex items-center justify-between gap-2"
					onclick={() => insertMacro(m)}
				>
					<span class="font-medium">/{m.name}</span>
					<span class="truncate opacity-70">{m.body_template}</span>
				</button>
			{/each}
		</div>
	{/if}
	<div class="mt-2 flex flex-wrap items-center gap-2">
		{#if staff && kbSuggestions.length > 0}
			<button type="button" class="btn btn-ghost btn-sm gap-1" onclick={draftReply}>
				<Icon name="sparkles" class="size-4" />
				Draft reply <span class="opacity-60">({kbSuggestions.length} KB cites)</span>
			</button>
		{/if}
		<button class="btn btn-sm ml-auto {isInternal ? 'btn-warning' : 'btn-primary'}" type="submit" disabled={sending}>
			{#if sending}<span class="loading loading-spinner loading-xs"></span>{/if}
			{isInternal ? 'Add note' : 'Send'}
		</button>
	</div>
</form>
