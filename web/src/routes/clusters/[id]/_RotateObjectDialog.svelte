<script lang="ts">
  // Rotation of a secret or config of the cluster page: the services of
  // Dockmesh stacks always switch, others only when ticked. With retry it
  // switches the services still on an older version, without a new value.
  import { api, ApiError, type SwarmObjectKind, type SwarmRotatePreview } from '$lib/api';
  import { Button, Modal } from '$lib/components/ui';
  import { toast } from '$lib/stores/toast.svelte';
  import { m } from '$lib/paraglide/messages.js';
  import { objectErrorText } from '$lib/cluster';
  import { AlertTriangle, Info } from 'lucide-svelte';

  let {
    open = $bindable(false),
    cluster,
    kind,
    name,
    retry = false,
    ondone
  }: { open?: boolean; cluster: string; kind: SwarmObjectKind; name: string; retry?: boolean; ondone?: () => void } = $props();

  const limit = $derived((kind === 'secret' ? 500 : 1000) * 1024);

  let preview = $state<SwarmRotatePreview | null>(null);
  let loadError = $state<string | null>(null);
  let value = $state('');
  let file = $state<{ name: string; data: string; size: number } | null>(null);
  let ticked = $state<Record<string, boolean>>({});
  let busy = $state(false);
  let error = $state<string | null>(null);

  $effect(() => {
    if (!open) {
      value = '';
      file = null;
      return;
    }
    load();
  });

  async function load() {
    loadError = null;
    try {
      preview = await api.clusters.rotatePreview(cluster, kind, name, retry);
      ticked = {};
    } catch (e) {
      loadError = objectErrorText(e);
    }
  }

  const size = $derived(file ? file.size : new TextEncoder().encode(value).length);
  const tooLarge = $derived(size > limit);
  const gaps = $derived((preview?.consumers ?? []).filter((c) => c.gap && (c.dockmesh || ticked[c.service_id])));
  const hasOutside = $derived((preview?.consumers ?? []).some((c) => !c.dockmesh));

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

  async function submit(e?: Event) {
    e?.preventDefault();
    if (!preview || (!retry && (tooLarge || size === 0))) return;
    busy = true;
    error = null;
    try {
      const sw = Object.keys(ticked).filter((k) => ticked[k]);
      const body = retry
        ? { retry: true, confirm: preview.hash, switch: sw }
        : file
          ? { value: file.data, encoding: 'base64' as const, confirm: preview.hash, switch: sw }
          : { value, confirm: preview.hash, switch: sw };
      const res = await api.clusters.rotateObject(cluster, kind, name, body);
      value = '';
      file = null;
      const behind = res.results.filter((r) => r.result !== 'updated' && r.result !== 'unchanged').length;
      if (res.error) toast.error(m.cl_obj_rotate_failed({ name }), res.error);
      else if (behind > 0) toast.error(m.cl_obj_rotated_rolling({ name, n: res.version, k: behind }));
      else toast.success(m.cl_obj_rotated({ name, n: res.version }));
      open = false;
      ondone?.();
    } catch (err) {
      if (err instanceof ApiError && err.body?.code === 'rotation_changed' && err.body?.preview) {
        preview = err.body.preview as SwarmRotatePreview;
        error = m.cl_obj_rotate_changed();
      } else {
        error = objectErrorText(err);
      }
    } finally {
      busy = false;
    }
  }
</script>

<Modal bind:open title={retry ? m.cl_obj_retry_title({ name }) : m.cl_obj_rotate_title({ name })} maxWidth="max-w-2xl">
  <form class="space-y-3 text-sm" onsubmit={submit} data-testid="rotate-object-dialog">
    {#if loadError}
      <p class="bad">{loadError}</p>
    {:else if !preview}
      <p class="hint">…</p>
    {:else}
      <p class="dm-mono vers" data-testid="rotate-versions">{m.cl_obj_rotate_versions({ from: preview.from_swarm_name, to: preview.to_swarm_name })}</p>
      {#if !retry}
        <div>
          <label for="rot-value" class="block text-xs text-[var(--fg-muted)] mb-1.5">{m.cl_obj_rotate_new_value()}</label>
          {#if file}
            <p class="file">{m.cl_obj_file_loaded({ name: file.name, size: file.size })}
              <button type="button" class="link" onclick={() => (file = null)}>{m.cl_obj_file_clear()}</button></p>
          {:else}
            <textarea id="rot-value" class="val dm-mono" class:masked={kind === 'secret'} bind:value rows="4" autocomplete="off" spellcheck="false" data-testid="rotate-value"></textarea>
          {/if}
          <label class="pick">
            <input type="file" onchange={pick} />
            <span>{m.cl_obj_file_pick()}</span>
          </label>
          {#if tooLarge}<p class="bad">{m.cl_obj_too_large({ kb: limit / 1024 })}</p>{/if}
        </div>
      {/if}
      <div>
        <p class="block text-xs text-[var(--fg-muted)] mb-1.5">{m.cl_obj_rotate_consumers()}</p>
        {#if preview.consumers.length === 0 && !preview.hidden_consumers}
          <p class="hint">{m.cl_obj_rotate_none()}</p>
        {:else}
          <ul class="cons" data-testid="rotate-consumers">
            {#each preview.consumers as c (c.service_id)}
              <li>
                {#if c.dockmesh}
                  <span class="svc">{c.service}</span>
                  <span class="dm-dim">{m.cl_obj_rotate_auto({ stack: c.stack ?? '' })} · {m.cl_obj_rotate_on({ n: c.version })}</span>
                {:else}
                  <label class="tick">
                    <input type="checkbox" bind:checked={ticked[c.service_id]} aria-label={m.cl_obj_rotate_tick({ service: c.service })} data-testid="rotate-tick" />
                    <span class="svc">{c.service}</span>
                  </label>
                  <span class="dm-dim">{m.cl_obj_rotate_outside()} · {m.cl_obj_rotate_on({ n: c.version })}</span>
                {/if}
                {#if c.update_state === 'updating' || c.update_state === 'paused' || c.update_state === 'rollback_started' || c.update_state === 'rollback_paused'}
                  <span class="warnc">{m.cl_obj_rotate_busy_state({ state: c.update_state })}</span>
                {/if}
              </li>
            {/each}
          </ul>
          {#if preview.hidden_consumers}<p class="hint">{m.cl_obj_rotate_hidden({ n: preview.hidden_consumers })}</p>{/if}
        {/if}
      </div>
      {#each gaps as g (g.service_id)}
        <p class="note warn"><AlertTriangle size={13} strokeWidth={1.8} /> {m.cl_obj_rotate_gap({ service: g.service })}</p>
      {/each}
      {#if hasOutside}<p class="hint">{m.cl_obj_rotate_unticked_note()}</p>{/if}
      <p class="note"><Info size={13} strokeWidth={1.8} /> {m.cl_obj_rotate_gc_note()}</p>
    {/if}
    {#if error}<p class="bad">{error}</p>{/if}
  </form>
  {#snippet footer()}
    <Button variant="secondary" onclick={() => (open = false)}>{m.common_cancel()}</Button>
    <Button variant="primary" loading={busy} disabled={busy || !preview || (!retry && (size === 0 || tooLarge))} onclick={submit} data-testid="rotate-submit">
      {retry ? m.cl_obj_retry_submit() : m.cl_obj_rotate_submit()}
    </Button>
  {/snippet}
</Modal>

<style>
  .hint {
    margin-top: 4px;
    font-size: 12px;
    color: var(--fg-muted);
  }
  .vers {
    font-size: 12px;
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
  .cons {
    border: 1px solid var(--border);
    border-radius: 6px;
  }
  .cons li {
    display: flex;
    flex-wrap: wrap;
    gap: 4px 10px;
    align-items: baseline;
    padding: 6px 10px;
    font-size: 12px;
  }
  .cons li + li {
    border-top: 1px solid var(--border);
  }
  .svc {
    font-weight: 500;
  }
  .tick {
    display: inline-flex;
    gap: 6px;
    align-items: center;
  }
  .warnc {
    color: var(--warn);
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
