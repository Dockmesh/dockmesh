<script lang="ts">
	import { m } from '$lib/paraglide/messages.js';
	// Globally-mounted dialog for `confirm.ask(opts)`. One dialog at a time.
	import Modal from './Modal.svelte';
	import { confirm } from '$lib/stores/confirm.svelte';
	import { afterNavigate } from '$app/navigation';

	let open = $state(false);
	let typed = $state('');

	afterNavigate(({ from, to }) => {
		// Volumes and images of several hosts differ only in ?host=.
		const target = (url?: URL) => url && `${url.pathname} ${url.searchParams.get('host') ?? ''}`;
		if (from && target(from.url) !== target(to?.url)) confirm.leave();
	});

	$effect(() => {
		open = confirm.current !== null;
		if (confirm.current) typed = '';
	});

	// Dismissing via X, backdrop or Esc closes the Modal; treat that as cancel.
	$effect(() => {
		if (!open && confirm.current !== null) {
			confirm.reject();
		}
	});

	const locked = $derived(
		!!confirm.current?.blocked ||
			(!!confirm.current?.typeToConfirm && typed.trim() !== confirm.current.typeToConfirm)
	);

	function accept() {
		if (locked) return;
		confirm.accept();
	}
</script>

{#if confirm.current}
	{@const req = confirm.current}
	<Modal bind:open title={req.title} maxWidth="max-w-md" {footer}>
		<form
			class="cf"
			onsubmit={(e) => {
				e.preventDefault();
				accept();
			}}
		>
			<p>{req.message}</p>
			{#if req.body}
				<p class="cf-body">{req.body}</p>
			{/if}
			{#if req.items?.length}
				<ul class="cf-items">
					{#each req.items as item, i (i)}<li>{item}</li>{/each}
				</ul>
			{/if}
			{#if req.typeToConfirm && !req.blocked}
				<div class="dm-field">
					<label for="cf-word">{m.ui_confirm_type_before()}<b class="dm-mono">{req.typeToConfirm}</b>{m.ui_confirm_type_after()}</label>
					<input id="cf-word" class="dm-input dm-mono" autocomplete="off" spellcheck="false" bind:value={typed} data-autofocus />
				</div>
			{/if}
		</form>
	</Modal>
{/if}

{#snippet footer()}
	{#if confirm.current}
		{@const req = confirm.current}
		<button type="button" class="dm-btn" onclick={() => confirm.reject()}>{req.cancelLabel ?? (req.blocked ? m.common_close() : m.common_cancel())}</button>
		{#if !req.blocked}
			<button
				type="button"
				class="dm-btn {req.danger ? 'dm-btn-danger' : 'dm-btn-primary'}"
				disabled={locked}
				onclick={accept}
			>
				{req.confirmLabel ?? m.common_confirm()}
			</button>
		{/if}
	{/if}
{/snippet}

<style>
	.cf { display: flex; flex-direction: column; gap: 12px; }
	.cf p { margin: 0; }
	.cf-body { color: var(--muted); font-size: var(--fs-sm); }
	.cf-items {
		margin: 0; padding: 6px 10px 6px 26px; max-height: 180px; overflow-y: auto;
		border: 1px solid var(--border); border-radius: var(--r); font-size: var(--fs-sm);
	}
</style>
