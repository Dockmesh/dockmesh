<script lang="ts">
  // Drain preview: per service where its tasks on the node can go, the
  // data that stays behind, and what a drain leaves alone. The drain is
  // sent with the hash of the preview shown, so a changed cluster asks
  // again instead of draining on an outdated picture.
  import { api, ApiError, type NodeAvailabilityPreview } from '$lib/api';
  import { Button, Modal } from '$lib/components/ui';
  import { toast } from '$lib/stores/toast.svelte';
  import { m } from '$lib/paraglide/messages.js';
  import { availabilityLabel, drainDataText, drainOutcomeText, drainReasonText, nodeRefusedText } from '$lib/cluster';
  import { AlertTriangle, Info } from 'lucide-svelte';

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
      {#if preview.services.length === 0 && !preview.hidden_services}
        <p class="text-[var(--fg-muted)]">{m.cl_drain_none()}</p>
      {:else if preview.services.length > 0}
        <div class="dm-tbl" role="table" aria-label={m.cl_drain_title({ name })} data-testid="drain-services">
          <div class="dm-tr dm-th" role="row" style="grid-template-columns: {COLS}">
            <span role="columnheader">{m.cl_col_service()}</span>
            <span role="columnheader">{m.cl_col_mode()}</span>
            <span role="columnheader" class="r">{m.cl_drain_col_tasks()}</span>
            <span role="columnheader">{m.cl_drain_col_after()}</span>
          </div>
          {#each preview.services as s (s.id)}
            <div class="dm-tr" role="row" style="grid-template-columns: {COLS}" data-testid="drain-service">
              <span role="cell" class="dm-nm"><span class="nm">{s.name}</span></span>
              <span role="cell" class="dm-dim">{s.mode}</span>
              <span role="cell" class="r dm-num">{s.tasks}</span>
              <span role="cell">
                <span class:badc={s.outcome === 'no_node'} class:warnc={s.outcome === 'partial'} class:dm-dim={s.outcome === 'global'}>{drainOutcomeText(s)}</span>
                {#each s.reasons ?? [] as r (r.code + (r.detail ?? ''))}
                  <small class="reason">{drainReasonText(r)}</small>
                {/each}
                {#if (s.outcome === 'no_node' || s.outcome === 'partial') && !(s.reasons ?? []).length}
                  <small class="reason">{m.cl_drain_reason_only_node()}</small>
                {/if}
              </span>
            </div>
          {/each}
        </div>
      {/if}
      {#if preview.hidden_services}
        <p class="text-[var(--fg-muted)]">{m.cl_drain_hidden({ n: preview.hidden_services })}</p>
      {/if}
      {#if preview.data.length > 0}
        <div class="box warnbox" data-testid="drain-data">
          <b><AlertTriangle size={13} strokeWidth={1.8} /> {m.cl_drain_data_title()}</b>
          <ul>
            {#each preview.data as d, i (i)}<li>{drainDataText(d)}</li>{/each}
          </ul>
        </div>
      {/if}
      {#if preview.info.includes('pending_stays') || preview.info.includes('managers_no_tasks') || preview.truncated}
        <div class="box" data-testid="drain-info">
          {#if preview.info.includes('pending_stays')}<p><Info size={13} strokeWidth={1.8} /> {m.cl_drain_info_pending()}</p>{/if}
          {#if preview.info.includes('managers_no_tasks')}<p><Info size={13} strokeWidth={1.8} /> {m.cl_drain_info_managers()}</p>{/if}
          {#if preview.truncated}<p><Info size={13} strokeWidth={1.8} /> {m.cl_drain_truncated()}</p>{/if}
        </div>
      {/if}
      {#if preview.outside}
        <p class="text-[var(--fg-muted)]" data-testid="drain-outside">
          {m.cl_drain_outside({ n: preview.outside.containers })}
          <a class="lnk" href="/hosts/{preview.outside.host_id}?drain=1">{m.cl_drain_outside_link()}</a>
        </p>
      {/if}
      {#if refused}<p class="bad" data-testid="drain-refused">{refused}</p>{/if}
    {/if}
    {#if error}<p class="bad">{error}</p>{/if}
    <div class="flex justify-end gap-2">
      <Button onclick={() => (open = false)}>{m.common_cancel()}</Button>
      <Button variant="danger" onclick={drain} disabled={busy || loading || !preview || !!refused} data-testid="drain-confirm">{m.cl_drain_confirm()}</Button>
    </div>
  </div>
</Modal>

<script module lang="ts">
  const COLS = 'minmax(160px, 1.4fr) 90px 80px minmax(220px, 2fr)';
</script>

<style>
  .reason {
    display: block;
    color: var(--fg-muted);
    font-size: 11px;
    margin-top: 2px;
  }
  .box {
    border: 1px solid var(--border);
    border-radius: 6px;
    padding: 8px 10px;
    font-size: 12px;
  }
  .box p,
  .warn {
    display: flex;
    align-items: center;
    gap: 6px;
  }
  .warnbox {
    border-color: var(--color-warning-500);
  }
  .warnbox b {
    display: flex;
    align-items: center;
    gap: 6px;
    color: var(--color-warning-400);
  }
  .warnbox ul {
    margin: 4px 0 0 18px;
    list-style: disc;
  }
  .warn,
  .warnc {
    color: var(--color-warning-400);
  }
  .bad,
  .badc {
    color: var(--color-danger-400);
  }
  .r {
    text-align: right;
  }
</style>
