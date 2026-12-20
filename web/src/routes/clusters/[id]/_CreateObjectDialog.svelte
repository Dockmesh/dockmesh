<script lang="ts">
  // New secret or config on the cluster page. The value is sent once and
  // never shown again; a file is sent as base64, so binary data survives.
  import { api, type SwarmObjectKind } from '$lib/api';
  import { Button, Input, Modal } from '$lib/components/ui';
  import { toast } from '$lib/stores/toast.svelte';
  import { m } from '$lib/paraglide/messages.js';
  import { objectErrorText } from '$lib/cluster';
  import { AlertTriangle, Info } from 'lucide-svelte';

  let {
    open = $bindable(false),
    cluster,
    kind,
    oncreated
  }: { open?: boolean; cluster: string; kind: SwarmObjectKind; oncreated?: () => void } = $props();

  // Docker's limits: 500 KB per secret, 1000 KB per config.
  const limit = $derived((kind === 'secret' ? 500 : 1000) * 1024);

  let name = $state('');
  let value = $state('');
  let file = $state<{ name: string; data: string; size: number } | null>(null);
  let busy = $state(false);
  let error = $state<string | null>(null);

  // Cleared on open and on close, so a value typed and cancelled doesn't
  // stay in the page.
  $effect(() => {
    open;
    name = '';
    value = '';
    file = null;
    error = null;
  });

  const size = $derived(file ? file.size : new TextEncoder().encode(value).length);
  const tooLarge = $derived(size > limit);

  function toBase64(buf: ArrayBuffer): string {
    let bin = '';
    const bytes = new Uint8Array(buf);
    for (let i = 0; i < bytes.length; i += 0x8000) bin += String.fromCharCode(...bytes.subarray(i, i + 0x8000));
    return btoa(bin);
  }

  async function pick(e: Event) {
    const f = (e.currentTarget as HTMLInputElement).files?.[0];
    if (!f) return;
    file = { name: f.name, data: toBase64(await f.arrayBuffer()), size: f.size };
    value = '';
  }

  async function create(e?: Event) {
    e?.preventDefault();
    if (tooLarge || size === 0) return;
    busy = true;
    error = null;
    try {
      const body = file ? { name: name.trim(), value: file.data, encoding: 'base64' as const } : { name: name.trim(), value };
      const res = await api.clusters.createObject(cluster, kind, body);
      value = '';
      file = null;
      if (res.in_swarm) toast.success(kind === 'secret' ? m.cl_obj_secret_created({ name: res.swarm_name }) : m.cl_obj_config_created({ name: res.swarm_name }));
      else toast.error(m.cl_obj_created_not_pushed({ name: res.name }), res.error ?? '');
      open = false;
      oncreated?.();
    } catch (err) {
      error = objectErrorText(err);
    } finally {
      busy = false;
    }
  }
</script>

<Modal bind:open title={kind === 'secret' ? m.cl_obj_new_secret() : m.cl_obj_new_config()} maxWidth="max-w-lg">
  <form class="space-y-3 text-sm" onsubmit={create} data-testid="create-object-dialog">
    <div>
      <label for="cobj-name" class="block text-xs text-[var(--fg-muted)] mb-1.5">{m.common_name()}</label>
      <Input id="cobj-name" bind:value={name} placeholder={kind === 'secret' ? 'db_password' : 'nginx.conf'} required autocomplete="off" />
      <p class="hint">{m.cl_obj_name_hint()}</p>
    </div>
    <div>
      <label for="cobj-value" class="block text-xs text-[var(--fg-muted)] mb-1.5">{m.cl_obj_value()}</label>
      {#if file}
        <p class="file" data-testid="object-file">{m.cl_obj_file_loaded({ name: file.name, size: file.size })}
          <button type="button" class="link" onclick={() => (file = null)}>{m.cl_obj_file_clear()}</button></p>
      {:else}
        <textarea id="cobj-value" class="val dm-mono" class:masked={kind === 'secret'} bind:value rows="6" autocomplete="off" spellcheck="false" data-testid="object-value"></textarea>
      {/if}
      <label class="pick">
        <input type="file" onchange={pick} data-testid="object-file-input" />
        <span>{m.cl_obj_file_pick()}</span>
      </label>
      {#if tooLarge}<p class="bad">{m.cl_obj_too_large({ kb: limit / 1024 })}</p>{/if}
    </div>
    {#if kind === 'secret'}
      <p class="note"><Info size={13} strokeWidth={1.8} /> {m.cl_obj_secret_note()}</p>
    {:else}
      <p class="note warn"><AlertTriangle size={13} strokeWidth={1.8} /> {m.cl_obj_config_note()}</p>
    {/if}
    <p class="hint">{m.cl_obj_use_hint({ kind: kind === 'secret' ? 'secrets' : 'configs', name: name.trim() || '<name>' })}</p>
    {#if error}<p class="bad">{error}</p>{/if}
  </form>
  {#snippet footer()}
    <Button variant="secondary" onclick={() => (open = false)}>{m.common_cancel()}</Button>
    <Button variant="primary" loading={busy} disabled={busy || !name.trim() || size === 0 || tooLarge} onclick={create} data-testid="create-object-submit">{m.common_create()}</Button>
  {/snippet}
</Modal>

<style>
  .hint {
    margin-top: 4px;
    font-size: 12px;
    color: var(--fg-muted);
  }
  .val {
    width: 100%;
    padding: 6px 8px;
    border: 1px solid var(--border);
    border-radius: 6px;
    background: var(--field);
    color: var(--fg);
    font-size: 12px;
    resize: vertical;
  }
  .masked {
    -webkit-text-security: disc;
  }
  .pick {
    display: inline-flex;
    margin-top: 6px;
    font-size: 12px;
    color: var(--accent);
    cursor: pointer;
  }
  .pick input {
    position: absolute;
    width: 1px;
    height: 1px;
    opacity: 0;
  }
  .pick:focus-within span {
    outline: 2px solid var(--accent);
    outline-offset: 2px;
  }
  .file {
    font-size: 12px;
  }
  .link {
    all: unset;
    cursor: pointer;
    color: var(--accent);
    margin-left: 8px;
  }
  .note {
    display: flex;
    align-items: flex-start;
    gap: 6px;
    border: 1px solid var(--border);
    border-radius: 6px;
    padding: 8px 10px;
    font-size: 12px;
  }
  .note.warn {
    border-color: var(--warn-bd);
    background: var(--warn-bg);
    color: var(--warn);
  }
  .bad {
    color: var(--color-danger-400);
    font-size: 12px;
    margin-top: 4px;
  }
</style>
