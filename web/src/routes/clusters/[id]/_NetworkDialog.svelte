<script lang="ts">
  // One Swarm network: its settings, what uses it, and removing it. The
  // server refuses a remove while anything listed here holds the network.
  import { api, ApiError, type ClusterNetworkDetail, type ClusterNetworkUse, type NetworkDeleteRefusal } from '$lib/api';
  import { Button, Modal } from '$lib/components/ui';
  import { toast } from '$lib/stores/toast.svelte';
  import { m } from '$lib/paraglide/messages.js';
  import { labelText, netErrorText, networkOptions, networkRefusalText } from '$lib/cluster';
  import { fmtAgo } from '$lib/format';
  import { AlertTriangle, Info } from 'lucide-svelte';

  let {
    open = $bindable(false),
    cluster,
    network,
    canDelete = false,
    ondeleted
  }: { open?: boolean; cluster: string; network: string; canDelete?: boolean; ondeleted?: () => void } = $props();

  let detail = $state<ClusterNetworkDetail | null>(null);
  let loading = $state(false);
  let busy = $state(false);
  let confirming = $state(false);
  let error = $state<string | null>(null);

  async function load() {
    loading = true;
    error = null;
    try {
      detail = await api.clusters.network(cluster, network);
    } catch (err) {
      detail = null;
      error = err instanceof ApiError ? err.message : String(err);
    } finally {
      loading = false;
    }
  }

  $effect(() => {
    if (!open) return;
    confirming = false;
    load();
  });

  const n = $derived(detail?.network);
  const use = $derived(detail?.in_use);
  const refused = $derived(detail?.delete_refused ?? []);
  const used = $derived(
    !!use && (use.services.length + (use.hidden_services ?? 0) + use.stacks.length + (use.hidden_stacks ?? 0) + use.containers.length + (use.hidden_containers ?? 0)) > 0
  );

  async function remove() {
    if (!detail) return;
    busy = true;
    error = null;
    try {
      await api.clusters.deleteNetwork(cluster, detail.network.id);
      toast.success(m.cl_net_deleted({ name: detail.network.name }));
      open = false;
      ondeleted?.();
    } catch (err) {
      if (err instanceof ApiError && err.body?.code === 'swarm_network_in_use') {
        detail = { ...detail, in_use: err.body.in_use as ClusterNetworkUse, delete_refused: err.body.refused as NetworkDeleteRefusal[] };
        confirming = false;
      }
      error = netErrorText(err);
    } finally {
      busy = false;
    }
  }
</script>

<Modal bind:open title={m.cl_net_detail_title({ name: n?.name ?? network })} maxWidth="max-w-2xl">
  <div class="space-y-3 text-sm" data-testid="network-dialog">
    {#if loading && !detail}<p class="text-[var(--fg-muted)]">{m.cl_loading()}</p>{/if}
    {#if n && use}
      <dl class="props">
        <dt>{m.cl_col_driver()}</dt><dd>{n.driver}</dd>
        <dt>{m.cl_col_subnet()}</dt><dd class="dm-mono">{(n.subnets ?? []).join(', ') || '—'}</dd>
        <dt>{m.cl_net_gateway()}</dt><dd class="dm-mono">{(n.gateways ?? []).join(', ') || '—'}</dd>
        <dt>{m.cl_col_options()}</dt>
        <dd>
          {networkOptions(n) || '—'}
        </dd>
        <dt>{m.cl_net_origin()}</dt>
        <dd>{detail?.created_here ? m.cl_net_origin_page() : n.stack ? m.cl_net_origin_stack({ stack: n.stack }) : m.cl_net_origin_outside()}</dd>
        <dt>{m.cl_net_created_at()}</dt><dd>{fmtAgo(n.created_at)}</dd>
        {#if n.labels && Object.keys(n.labels).length}
          <dt>{m.cl_net_labels()}</dt>
          <dd class="dm-mono labels">{labelText(n.labels).join(' · ')}</dd>
        {/if}
      </dl>

      <h3 class="sec">{m.cl_net_in_use()}</h3>
      {#if !used}
        <p class="text-[var(--fg-muted)]" data-testid="network-unused">{m.cl_net_unused()}</p>
      {:else}
        <ul class="uses" data-testid="network-uses">
          {#each use.services as s (s.id)}<li><span class="kind">{m.cl_net_use_service()}</span> {s.name}</li>{/each}
          {#if use.hidden_services}<li class="dim">{m.cl_net_use_hidden_services({ n: use.hidden_services })}</li>{/if}
          {#each use.stacks as s (s.how + s.name)}
            <li><span class="kind">{m.cl_net_use_stack()}</span> {s.name} <span class="dim">{s.how === 'external' ? m.cl_net_use_external() : s.dockmesh ? m.cl_net_use_namespace() : m.cl_net_use_namespace_outside()}</span></li>
          {/each}
          {#if use.hidden_stacks}<li class="dim">{m.cl_net_use_hidden_stacks({ n: use.hidden_stacks })}</li>{/if}
          {#each use.containers as c (c.host_id + c.id)}
            <li><span class="kind">{m.cl_net_use_container()}</span> {c.name} <span class="dim">{c.host_name ?? c.host_id}</span></li>
          {/each}
          {#if use.hidden_containers}<li class="dim">{m.cl_net_use_hidden_containers({ n: use.hidden_containers })}</li>{/if}
        </ul>
      {/if}
      {#if use.partial}<p class="text-[var(--fg-muted)]" data-testid="network-partial">{m.cl_net_partial()}</p>{/if}
      {#if use.unchecked_hosts.length || use.hidden_unchecked_hosts || use.nodes_without_agent || use.unreadable_stacks.length || use.hidden_unreadable_stacks}
        <div class="box">
          {#if use.unchecked_hosts.length || use.hidden_unchecked_hosts}
            <p><Info size={13} strokeWidth={1.8} /> {m.cl_net_unchecked_hosts({ n: use.unchecked_hosts.length + (use.hidden_unchecked_hosts ?? 0) })}</p>
          {/if}
          {#if use.nodes_without_agent}<p><Info size={13} strokeWidth={1.8} /> {m.cl_net_nodes_without_agent({ n: use.nodes_without_agent })}</p>{/if}
          {#if use.unreadable_stacks.length || use.hidden_unreadable_stacks}
            <p><Info size={13} strokeWidth={1.8} /> {m.cl_net_unreadable_stacks({ stacks: [...use.unreadable_stacks, ...(use.hidden_unreadable_stacks ? [m.cl_net_hidden_n({ n: use.hidden_unreadable_stacks })] : [])].join(', ') })}</p>
          {/if}
        </div>
      {/if}
      {#if canDelete && refused.length}
        <div class="refused" data-testid="network-refused">
          {#each refused as r (r)}<p><AlertTriangle size={13} strokeWidth={1.8} /> {networkRefusalText(r, use)}</p>{/each}
        </div>
      {/if}
    {/if}
    {#if error}<p class="bad">{error}</p>{/if}
    {#if confirming}<p class="warnc" data-testid="network-confirm-text">{m.cl_net_delete_confirm({ name: n?.name ?? network })}</p>{/if}
  </div>
  {#snippet footer()}
    <Button variant="secondary" onclick={() => (open = false)}>{m.common_close()}</Button>
    {#if canDelete && detail}
      {#if confirming}
        <Button variant="danger" loading={busy} disabled={busy} onclick={remove} data-testid="network-delete-confirm">{m.common_delete()}</Button>
      {:else}
        <Button variant="danger" disabled={busy || loading || refused.length > 0} onclick={() => (confirming = true)} data-testid="network-delete">{m.cl_net_delete()}</Button>
      {/if}
    {/if}
  {/snippet}
</Modal>

<style>
  .props {
    display: grid;
    grid-template-columns: max-content 1fr;
    gap: 4px 16px;
    font-size: 13px;
  }
  .props dt {
    color: var(--fg-muted);
  }
  .labels {
    word-break: break-all;
  }
  .sec {
    font-size: 13px;
    font-weight: 600;
    margin-top: 8px;
  }
  .uses {
    display: flex;
    flex-direction: column;
    gap: 3px;
  }
  .kind {
    display: inline-block;
    min-width: 72px;
    color: var(--fg-muted);
    font-size: 12px;
  }
  .dim {
    color: var(--fg-muted);
  }
  .box,
  .refused {
    border: 1px solid var(--border);
    border-radius: 6px;
    padding: 8px 10px;
    font-size: 12px;
  }
  .box p,
  .refused p {
    display: flex;
    align-items: flex-start;
    gap: 6px;
  }
  .refused {
    border-color: var(--color-warning-500);
    color: var(--color-warning-400);
  }
  .warnc {
    color: var(--color-warning-400);
  }
  .bad {
    color: var(--color-danger-400);
  }
</style>
