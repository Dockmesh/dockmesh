<script lang="ts">
  // What draining a node does, per service, with the data it leaves behind;
  // shared by the drain and the remove dialog.
  import type { NodeAvailabilityPreview } from '$lib/api';
  import { m } from '$lib/paraglide/messages.js';
  import { drainDataText, drainOutcomeText, drainReasonText } from '$lib/cluster';
  import { AlertTriangle, Info } from 'lucide-svelte';

  let { preview, name }: { preview: NodeAvailabilityPreview; name: string } = $props();
</script>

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
  .box p {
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
  .warnc {
    color: var(--color-warning-400);
  }
  .badc {
    color: var(--color-danger-400);
  }
  .r {
    text-align: right;
  }
</style>
