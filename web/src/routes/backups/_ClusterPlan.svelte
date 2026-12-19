<script lang="ts">
  // Where the volumes of a cluster job live right now: per volume shared
  // storage (read once) or node-local (one copy per node), what a run
  // warns about and what would fail it. Read-only; the "treat as shared"
  // boxes write back into `shared`.
  import { api, ApiError, type BackupClusterPlan, type BackupSource } from '$lib/api';
  import { RefreshCw } from 'lucide-svelte';
  import { m } from '$lib/paraglide/messages.js';

  interface Props {
    clusterId: string;
    source: BackupSource | null;
    shared: string[];
    onshared?: (names: string[]) => void;
  }
  let { clusterId, source, shared, onshared }: Props = $props();

  let plan = $state<BackupClusterPlan | null>(null);
  let error = $state('');
  let loading = $state(false);
  let seq = 0;

  async function load() {
    if (!clusterId || !source?.name) {
      plan = null;
      return;
    }
    const mine = ++seq;
    loading = true;
    error = '';
    try {
      const got = await api.backups.preview({ cluster_id: clusterId, sources: [source], shared_volumes: shared });
      if (mine === seq) plan = got;
    } catch (err) {
      if (mine === seq) {
        plan = null;
        error = err instanceof ApiError ? err.message : (err as Error).message;
      }
    } finally {
      if (mine === seq) loading = false;
    }
  }

  $effect(() => {
    void clusterId;
    void source?.type;
    void source?.name;
    void shared.join(',');
    void load();
  });

  function toggleShared(name: string, on: boolean) {
    const next = on ? [...shared, name] : shared.filter((n) => n !== name);
    onshared?.(next);
  }
</script>

<div class="cp" data-testid="cluster-plan">
  <div class="cp-head">
    <span class="cp-title">{m.backups_cluster_where()}</span>
    {#if loading}<span class="cp-dim">{m.backups_cluster_reading()}</span>{/if}
    <span class="cp-sp"></span>
    <button type="button" class="cp-btn" disabled={loading} onclick={load}><RefreshCw size={12} /> {m.backups_cluster_check_again()}</button>
  </div>
  {#if error}
    <div class="cp-msg cp-bad" role="alert">{error}</div>
  {:else if plan}
    {#if plan.blockers.length}
      <div class="cp-msg cp-bad" role="alert">
        <b>{m.backups_cluster_blocked()}</b>
        <ul>
          {#each plan.blockers as b, i (i)}
            <li>
              {b.message}
              {#if b.code === 'node_without_agent' && b.node_name}
                <a href="/hosts?add=1&name={encodeURIComponent(b.node_name)}">{m.backups_cluster_add_host({ node: b.node_name })}</a>
              {/if}
            </li>
          {/each}
        </ul>
      </div>
    {/if}
    {#if plan.volumes.length === 0}
      <div class="cp-dim">{m.backups_cluster_no_volumes()}</div>
    {:else}
      <div class="cp-tbl" role="table">
        <div class="cp-tr cp-th" role="row">
          <span>{m.backups_cluster_col_volume()}</span>
          <span>{m.backups_cluster_col_storage()}</span>
          <span>{m.backups_cluster_col_copies()}</span>
          <span></span>
        </div>
        {#each plan.volumes as v (v.name)}
          <div class="cp-tr" role="row">
            <span class="cp-mono" title={v.services.join(', ')}>{v.name}</span>
            <span>{v.class === 'shared' ? m.backups_cluster_shared() : m.backups_cluster_local()}</span>
            <span class="cp-mono">{v.copies.map((c) => c.node_name).join(', ') || '—'}</span>
            <label class="cp-check" title={m.backups_cluster_treat_shared_hint()}>
              <input type="checkbox" checked={shared.includes(v.name)} disabled={!onshared} onchange={(e) => toggleShared(v.name, (e.currentTarget as HTMLInputElement).checked)} />
              {m.backups_cluster_treat_shared()}
            </label>
          </div>
        {/each}
      </div>
    {/if}
    {#each plan.warnings as w, i (i)}
      <div class="cp-msg cp-warn">{w}</div>
    {/each}
  {/if}
</div>

<style>
  .cp { display: flex; flex-direction: column; gap: 8px; border: 1px solid var(--border); border-radius: var(--r-sm, 6px); padding: 10px 12px; }
  .cp-head { display: flex; align-items: center; gap: 8px; }
  .cp-title { font-weight: 600; font-size: 12.5px; }
  .cp-sp { flex: 1; }
  .cp-dim { color: var(--subtle); font-size: 12px; }
  .cp-btn { display: inline-flex; align-items: center; gap: 4px; font-size: 12px; background: none; border: 1px solid var(--border); border-radius: var(--r-sm, 6px); padding: 2px 8px; color: inherit; cursor: pointer; }
  .cp-btn:disabled { opacity: 0.6; cursor: default; }
  .cp-tbl { display: flex; flex-direction: column; font-size: 12px; }
  .cp-tr { display: grid; grid-template-columns: minmax(0, 1.4fr) 110px minmax(0, 1.4fr) 130px; gap: 8px; padding: 4px 0; border-bottom: 1px solid var(--border); align-items: center; }
  .cp-tr:last-child { border-bottom: 0; }
  .cp-th { color: var(--subtle); font-size: 11px; text-transform: uppercase; letter-spacing: 0.03em; }
  .cp-mono { font-family: var(--font-mono, monospace); overflow-wrap: anywhere; }
  .cp-check { display: inline-flex; align-items: center; gap: 4px; font-size: 11.5px; color: var(--subtle); }
  .cp-msg { font-size: 12px; border-radius: var(--r-sm, 6px); padding: 6px 8px; overflow-wrap: anywhere; }
  .cp-msg ul { margin: 4px 0 0; padding-left: 16px; }
  .cp-msg a { color: var(--accent); margin-left: 4px; }
  .cp-bad { border: 1px solid color-mix(in srgb, var(--bad) 45%, transparent); background: color-mix(in srgb, var(--bad) 8%, transparent); }
  .cp-warn { border: 1px solid color-mix(in srgb, var(--warn) 45%, transparent); background: color-mix(in srgb, var(--warn) 8%, transparent); }
</style>
