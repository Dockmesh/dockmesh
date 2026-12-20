<script lang="ts">
  // Drain preview: per service where its tasks on the node can go, the
  // data that stays behind, and what a drain leaves alone. The drain is
  // sent with the hash of the preview shown, so a changed cluster asks
  // again instead of draining on an outdated picture.
  import { api, ApiError, type NodeAvailabilityPreview } from '$lib/api';
  import { Button, Modal } from '$lib/components/ui';
  import { toast } from '$lib/stores/toast.svelte';
  import { m } from '$lib/paraglide/messages.js';
  import { availabilityLabel, nodeRefusedText } from '$lib/cluster';
  import { AlertTriangle } from 'lucide-svelte';
  import DrainImpact from './_DrainImpact.svelte';

  let {
    open = $bindable(false),
    cluster,
    node,
    name,
    ondone
  }: { open?: boolean; cluster: string; node: string; name: string; ondone?: () => void } = $props();

  let preview = $state<NodeAvailabilityPreview | null>(null);
  let loading = $state(false);
  let busy = $state(false);
  let error = $state<string | null>(null);
  let changed = $state(false);

  const refused = $derived(preview?.refused ? nodeRefusedText(preview.refused, name) : null);

  function errorText(err: unknown): string {
    if (err instanceof ApiError) {
      if (err.body?.code === 'agent_too_old') return m.cl_node_agent_too_old();
      return nodeRefusedText(err.body?.refused, name) ?? err.message;
    }
    return String(err);
  }

  async function load() {
    loading = true;
    error = null;
    changed = false;
    try {
      preview = await api.clusters.nodeAvailabilityPreview(cluster, node, 'drain');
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

  async function drain() {
    if (!preview) return;
    busy = true;
    error = null;
    try {
      await api.clusters.setNodeAvailability(cluster, node, 'drain', preview.hash);
      toast.success(m.cl_node_avail_done({ name, availability: availabilityLabel('drain') }));
      open = false;
      ondone?.();
    } catch (err) {
      if (err instanceof ApiError && err.body?.code === 'swarm_node_preview_changed' && err.body.preview) {
        preview = err.body.preview as NodeAvailabilityPreview;
        changed = true;
      } else {
        error = errorText(err);
      }
    } finally {
      busy = false;
    }
  }
</script>

<Modal bind:open title={m.cl_drain_title({ name })} maxWidth="max-w-3xl">
  <div class="space-y-3 text-sm" data-testid="drain-dialog">
    <p class="text-[var(--fg-muted)]">{m.cl_drain_intro()}</p>
    {#if loading && !preview}
      <p class="text-[var(--fg-muted)]">{m.cl_drain_loading()}</p>
    {/if}
    {#if preview}
      {#if changed}<p class="warn" data-testid="drain-changed"><AlertTriangle size={13} strokeWidth={1.8} /> {m.cl_drain_changed()}</p>{/if}
      <DrainImpact {preview} {name} />
      {#if refused}<p class="bad" data-testid="drain-refused">{refused}</p>{/if}
    {/if}
    {#if error}<p class="bad">{error}</p>{/if}
    <div class="flex justify-end gap-2">
      <Button onclick={() => (open = false)}>{m.common_cancel()}</Button>
      <Button variant="danger" onclick={drain} disabled={busy || loading || !preview || !!refused} data-testid="drain-confirm">{m.cl_drain_confirm()}</Button>
    </div>
  </div>
</Modal>

<style>
  .warn {
    display: flex;
    align-items: center;
    gap: 6px;
    color: var(--color-warning-400);
  }
  .bad {
    color: var(--color-danger-400);
  }
</style>
