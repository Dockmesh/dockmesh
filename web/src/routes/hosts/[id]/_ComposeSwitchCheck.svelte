<script lang="ts">
  import { m } from '$lib/paraglide/messages.js';
  import { api, ApiError, type ComposeKeyWarning, type ComposeSwitchCheck, type ComposeSwitchStack } from '$lib/api';
  import { toast } from '$lib/stores/toast.svelte';

  interface Props {
    hostId: string;
  }
  let { hostId }: Props = $props();

  let check = $state<ComposeSwitchCheck | null>(null);
  let running = $state(false);

  $effect(() => {
    void hostId;
    check = null;
  });

  async function run() {
    running = true;
    try {
      check = await api.hosts.checkComposeSwitch(hostId);
    } catch (err) {
      toast.error(m.hosts_engine_check_failed(), err instanceof ApiError ? err.message : undefined);
    } finally {
      running = false;
    }
  }

  const keys = (ws: ComposeKeyWarning[]) => ws.map((w) => (w.service ? `${w.service}: ${w.key}` : w.key)).join(', ');
  const why = (ws: ComposeKeyWarning[]) => ws.map((w) => `${w.service ? w.service + ': ' : ''}${w.key} — ${w.message}`).join('\n');

  function stateLabel(s: ComposeSwitchStack): string {
    if (s.state === 'classic') return m.hosts_engine_check_state_classic();
    if (s.state === 'adopted') return m.hosts_engine_check_state_adopted();
    return m.hosts_engine_check_state_not_running();
  }

  function env(s: ComposeSwitchStack): string {
    if (s.env_reading !== 'legacy') return '';
    if (s.env_hidden) return m.hosts_engine_check_env_hidden();
    if (s.env_unreadable) return m.hosts_engine_check_env_unreadable();
    if (s.env_keys.length) return m.hosts_engine_check_env_keys({ keys: s.env_keys.join(', ') });
    return m.hosts_engine_check_env_same();
  }

  const replicas = (s: ComposeSwitchStack) =>
    s.replicas.map((r) => m.hosts_engine_check_replicas({ service: r.service, running: r.running, file: r.file })).join(', ');

  let summary = $derived(check ? {
    stacks: check.stacks.length,
    refused: check.stacks.filter((s) => s.refused.length).length,
    applies: check.stacks.filter((s) => s.now_applied.length).length,
    env: check.stacks.filter((s) => s.env_reading === 'legacy').length,
  } : null);
</script>

<div class="sw" data-testid="compose-switch-check">
  <p class="dm-sub" role="note">{m.hosts_engine_removed()}</p>
  <div class="row">
    <button type="button" class="dm-btn dm-btn-sm" disabled={running} onclick={run} data-testid="compose-switch-check-run">
      {running ? m.hosts_engine_checking() : m.hosts_engine_check()}
    </button>
    <span class="dm-sub">{m.hosts_engine_check_hint()}</span>
  </div>
  {#if summary && check}
    <p class="dm-sub" role="status">{m.hosts_engine_check_summary(summary)}</p>
    <div class="dm-tbl" role="table" aria-label={m.hosts_engine_check()}>
      <div class="dm-tr dm-th cols" role="row">
        <span role="columnheader">{m.hosts_engine_check_col_stack()}</span>
        <span role="columnheader">{m.hosts_engine_check_col_state()}</span>
        <span role="columnheader">{m.hosts_engine_check_col_refused()}</span>
        <span role="columnheader">{m.hosts_engine_check_col_applies()}</span>
        <span role="columnheader">{m.hosts_engine_check_col_replicas()}</span>
        <span role="columnheader">{m.hosts_engine_check_col_env()}</span>
      </div>
      {#each check.stacks as s (s.name)}
        <div class="dm-tr cols" role="row" data-testid="compose-switch-row">
          <span role="cell"><a href={`/stacks/${encodeURIComponent(s.name)}`}>{s.name}</a></span>
          <span role="cell" class="dm-dim">{stateLabel(s)}</span>
          {#if s.checks_hidden}
            <span role="cell" class="dm-dim wrap span4">{m.hosts_engine_check_hidden()}</span>
          {:else if s.error}
            <span role="cell" class="bad wrap span4" title={s.error}>{m.hosts_engine_check_error({ error: s.error })}</span>
          {:else}
            <span role="cell" class="wrap" class:bad={s.refused.length > 0} title={why(s.refused)}>{keys(s.refused) || '—'}</span>
            <span role="cell" class="wrap" title={why(s.now_applied)}>{keys(s.now_applied) || '—'}</span>
            <span role="cell" class="wrap">{replicas(s) || '—'}</span>
            <span role="cell" class="wrap">{env(s) || '—'}</span>
          {/if}
        </div>
      {:else}
        <div class="dm-empty">{m.hosts_engine_check_none()}</div>
      {/each}
    </div>
  {/if}
</div>

<style>
  .sw { display: flex; flex-direction: column; gap: 8px; }
  .sw p { margin: 0; }
  .row { display: flex; gap: 10px; align-items: center; flex-wrap: wrap; }
  .cols { grid-template-columns: minmax(120px, 1fr) 110px minmax(140px, 1.2fr) minmax(160px, 1.6fr) minmax(120px, 1fr) minmax(140px, 1.2fr); }
  .dm-tr.cols:not(.dm-th) { height: auto; padding-top: 6px; padding-bottom: 6px; align-items: start; }
  .wrap { white-space: normal; overflow-wrap: anywhere; }
  .span4 { grid-column: span 4; }
  .bad { color: var(--bad); }
</style>
