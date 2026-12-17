<script lang="ts">
  import { api, ApiError, type EnvImportPreview } from '$lib/api';
  import { Button, Modal } from '$lib/components/ui';
  import { toast } from '$lib/stores/toast.svelte';
  import { m } from '$lib/paraglide/messages.js';

  let {
    open = $bindable(false),
    name,
    onimported
  }: {
    open?: boolean;
    name: string;
    onimported?: () => void;
  } = $props();

  let content = $state('');
  let preview = $state<EnvImportPreview | null>(null);
  let replace = $state<Record<string, boolean>>({});
  let busy = $state(false);
  let error = $state('');

  const counts = $derived.by(() => {
    const c = { new: 0, same: 0, changed: 0 };
    for (const r of preview?.rows ?? []) c[r.status]++;
    return c;
  });
  const writes = $derived(counts.new + Object.values(replace).filter(Boolean).length);

  $effect(() => {
    if (!open) {
      content = '';
      preview = null;
      replace = {};
      error = '';
    }
  });

  async function upload(e: Event) {
    const file = (e.currentTarget as HTMLInputElement).files?.[0];
    if (!file) return;
    if (file.size > 1 << 20) {
      error = m.stacks_d_env_import_too_large();
      return;
    }
    content = await file.text();
    preview = null;
  }

  async function runPreview() {
    busy = true;
    error = '';
    try {
      preview = await api.stacks.importEnvPreview(name, content);
      replace = {};
    } catch (err) {
      preview = null;
      error = err instanceof ApiError ? err.message : String(err);
    } finally {
      busy = false;
    }
  }

  async function apply() {
    if (!preview) return;
    busy = true;
    try {
      const keys = Object.entries(replace).filter(([, v]) => v).map(([k]) => k);
      const res = await api.stacks.importEnv(name, content, keys, preview.env_version);
      toast.success(m.stacks_d_env_imported({ count: res.written.length }));
      open = false;
      onimported?.();
    } catch (err) {
      error = err instanceof ApiError ? err.message : String(err);
    } finally {
      busy = false;
    }
  }
</script>

<Modal bind:open title={m.stacks_d_env_import_title()} maxWidth="max-w-3xl">
  <div class="ei">
    {#if !preview}
      <p class="ei-hint">{m.stacks_d_env_import_hint()}</p>
      <textarea class="dm-input dm-mono ei-text" bind:value={content} spellcheck="false" placeholder="KEY=value" aria-label=".env"></textarea>
      <label class="ei-upload">
        <span>{m.stacks_d_env_import_upload()}</span>
        <input type="file" accept=".env,text/plain" onchange={upload} />
      </label>
    {:else}
      <p class="ei-hint">{m.stacks_d_env_import_summary({ added: counts.new, changed: counts.changed, same: counts.same })}</p>
      <table class="ei-t" data-testid="env-import-preview">
        <thead>
          <tr><th>{m.common_key()}</th><th>{m.stacks_d_env_import_new_value()}</th><th>{m.stacks_d_env_import_current()}</th><th></th></tr>
        </thead>
        <tbody>
          {#each preview.rows as r (r.key)}
            <tr class={r.status}>
              <td class="dm-mono">{r.key}</td>
              <td class="dm-mono">{r.secret ? m.stacks_d_env_import_hidden() : r.value}</td>
              <td class="dm-mono">{#if r.status !== 'new'}{r.secret ? m.stacks_d_env_import_hidden() : r.current}{/if}</td>
              <td>
                {#if r.status === 'new'}
                  {m.stacks_d_env_import_add()}
                {:else if r.status === 'same'}
                  {m.stacks_d_env_import_same()}
                {:else}
                  <label class="ei-choice"><input type="radio" name={'k-' + r.key} checked={!replace[r.key]} onchange={() => (replace[r.key] = false)} /> {m.stacks_d_env_import_keep()}</label>
                  <label class="ei-choice"><input type="radio" name={'k-' + r.key} checked={!!replace[r.key]} onchange={() => (replace[r.key] = true)} /> {m.stacks_d_env_import_replace()}</label>
                {/if}
              </td>
            </tr>
          {/each}
        </tbody>
      </table>
    {/if}
    {#if error}<p class="ei-err">{error}</p>{/if}
  </div>
  {#snippet footer()}
    <Button variant="secondary" onclick={() => (open = false)}>{m.common_cancel()}</Button>
    {#if preview}
      <Button variant="secondary" onclick={() => (preview = null)} disabled={busy}>{m.stacks_d_env_import_back()}</Button>
      <Button variant="primary" loading={busy} disabled={busy || writes === 0} onclick={apply}>
        {m.stacks_d_env_import_apply({ count: writes })}
      </Button>
    {:else}
      <Button variant="primary" loading={busy} disabled={busy || !content.trim()} onclick={runPreview}>{m.stacks_d_env_import_preview()}</Button>
    {/if}
  {/snippet}
</Modal>

<style>
  .ei { display: flex; flex-direction: column; gap: 10px; font-size: 12px; }
  .ei-hint { margin: 0; color: var(--fg-muted); }
  .ei-text { width: 100%; height: 220px; font-size: 12px; }
  .ei-upload { display: flex; gap: 8px; align-items: center; color: var(--fg-muted); }
  .ei-t { width: 100%; border-collapse: collapse; }
  .ei-t th { text-align: left; font-weight: 500; color: var(--fg-muted); padding: 4px 8px; border-bottom: 1px solid var(--border); }
  .ei-t td { padding: 4px 8px; border-bottom: 1px solid var(--border); word-break: break-all; }
  .ei-t tr.same td { color: var(--fg-muted); }
  .ei-t tr.changed td:first-child { color: var(--warn); }
  .ei-choice { display: inline-flex; gap: 4px; align-items: center; margin-right: 10px; white-space: nowrap; }
  .ei-err { margin: 0; color: var(--danger, #dc2626); }
</style>
