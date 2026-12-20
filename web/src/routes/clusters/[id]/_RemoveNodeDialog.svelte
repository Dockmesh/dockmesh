<script lang="ts">
  // Remove a worker: the preview says how (drain and leave through its
  // agent, or only take a node that is down off the list) or why not. The
  // remove runs as an operation; its dialog shows the steps.
  import { api, ApiError, type NodeRemovePreview } from '$lib/api';
  import { Button, Modal } from '$lib/components/ui';
  import { operations } from '$lib/stores/operations.svelte';
  import { toast } from '$lib/stores/toast.svelte';
  import { m } from '$lib/paraglide/messages.js';
  import { nodeRefusedText, nodeRemoveRefusedText } from '$lib/cluster';
  import { AlertTriangle, Info } from 'lucide-svelte';
  import DrainImpact from './_DrainImpact.svelte';

  let {
    open = $bindable(false),
    cluster,
    node,
    name,
    ondone
  }: { open?: boolean; cluster: string; node: string; name: string; ondone?: () => void } = $props();

  let preview = $state<NodeRemovePreview | null>(null);
  let loading = $state(false);
  let busy = $state(false);
  let error = $state<string | null>(null);
  let changed = $state(false);

  const refused = $derived(preview?.refused ? nodeRemoveRefusedText(preview.refused, name) : null);

  function errorText(err: unknown): string {
    if (err instanceof ApiError) {
      if (err.body?.code === 'agent_too_old') return m.cl_remove_agent_too_old();
      return nodeRefusedText(err.body?.refused, name) ?? err.message;
    }
    return String(err);
  }

  async function load() {
    loading = true;
    error = null;
    changed = false;
    try {
      preview = await api.clusters.nodeRemovePreview(cluster, node);
    } catch (err) {
      preview = null;
      error = errorText(err);
    } finally {
      loading = false;
    }
  }

  $effect(() => {
    if (open) load();
  });

  async function remove() {
    if (!preview) return;
    busy = true;
    error = null;
    try {
      const res = await api.clusters.removeNode(cluster, node, preview.hash);
      open = false;
      ondone?.();
      if (res.operation_id) await operations.open(res.operation_id);
    } catch (err) {
      if (err instanceof ApiError && err.body?.preview) {
        preview = err.body.preview as NodeRemovePreview;
        changed = err.body.code === 'swarm_node_preview_changed';
      } else {
        error = errorText(err);
        toast.error(m.cl_remove_failed({ name }), error);
      }
    } finally {
      busy = false;
    }
  }
</script>

<Modal bind:open title={m.cl_remove_title({ name })} maxWidth="max-w-3xl">
  <div class="space-y-3 text-sm" data-testid="remove-dialog">
    {#if loading && !preview}
      <p class="text-[var(--fg-muted)]">{m.cl_drain_loading()}</p>
    {/if}
    {#if preview}
      {#if changed}<p class="warn" data-testid="remove-changed"><AlertTriangle size={13} strokeWidth={1.8} /> {m.cl_drain_changed()}</p>{/if}
      {#if refused}
        <p class="bad" data-testid="remove-refused">{refused}</p>
      {:else if preview.mode === 'down'}
        <p data-testid="remove-mode-down">{m.cl_remove_intro_down()}</p>
      {:else if preview.mode === 'leave'}
        <p data-testid="remove-mode-leave">{m.cl_remove_intro_leave()}</p>
        {#if preview.drain}
          <h3 class="hd">{m.cl_remove_drain_heading()}</h3>
          <DrainImpact preview={preview.drain} {name} />
        {:else}
          <p class="text-[var(--fg-muted)]">{m.cl_remove_drained()}</p>
        {/if}
        <p class="note"><Info size={13} strokeWidth={1.8} /> {m.cl_remove_cancel_note()}</p>
      {/if}
    {/if}
    {#if error}<p class="bad">{error}</p>{/if}
    <div class="flex justify-end gap-2">
      <Button onclick={() => (open = false)}>{m.common_cancel()}</Button>
      <Button variant="danger" onclick={remove} disabled={busy || loading || !preview || !!refused} data-testid="remove-confirm">{m.cl_remove_confirm()}</Button>
    </div>
  </div>
</Modal>

<style>
  .warn,
  .note {
    display: flex;
    align-items: center;
    gap: 6px;
  }
  .warn {
    color: var(--color-warning-400);
  }
  .note {
    color: var(--fg-muted);
  }
  .bad {
    color: var(--color-danger-400);
  }
  .hd {
    font-weight: 600;
  }
</style>
