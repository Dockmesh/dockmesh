<script lang="ts">
  // Adds a host as a worker: pick a host, check the ports from it, join.
  // The join token never reaches the browser; the server hands it from a
  // manager's agent to the host's agent.
  import { api, type JoinCandidate, type JoinPreview, type JoinRequest } from '$lib/api';
  import { Button, Input, Modal } from '$lib/components/ui';
  import { toast } from '$lib/stores/toast.svelte';
  import { m } from '$lib/paraglide/messages.js';
  import { joinCheckText, joinErrorText, joinRefusalText } from '$lib/cluster';
  import { AlertTriangle, Check, Info, X } from 'lucide-svelte';

  let { open = $bindable(false), cluster, ondone }: { open?: boolean; cluster: string; ondone?: () => void } = $props();

  let candidates = $state<JoinCandidate[] | null>(null);
  let hostId = $state('');
  let advertise = $state('');
  let dataPath = $state('');
  let showAddrs = $state(false);
  let preview = $state<JoinPreview | null>(null);
  let checkedFor = $state('');
  let checking = $state(false);
  let joining = $state(false);
  let error = $state<string | null>(null);
  let notReady = $state<string | null>(null);

  $effect(() => {
    if (!open) return;
    candidates = null;
    hostId = advertise = dataPath = checkedFor = '';
    showAddrs = false;
    preview = null;
    error = notReady = null;
    api.clusters
      .joinCandidates(cluster)
      .then((list) => {
        candidates = list;
        const first = list.find((c) => !c.refused);
        if (first) hostId = first.host_id;
      })
      .catch((err) => {
        candidates = [];
        error = joinErrorText(err);
      });
  });

  const body = $derived<JoinRequest>({
    host_id: hostId,
    advertise_addr: advertise.trim() || undefined,
    data_path_addr: dataPath.trim() || undefined
  });
  const key = $derived(JSON.stringify(body));
  const usable = $derived((candidates ?? []).filter((c) => !c.refused));
  const blocked = $derived((candidates ?? []).filter((c) => c.refused));
  const current = $derived(!!preview && checkedFor === key);
  const canJoin = $derived(current && !preview?.refused && !joining);

  async function check() {
    if (!hostId) return;
    checking = true;
    error = notReady = null;
    const sent = key;
    try {
      preview = await api.clusters.joinPreview(cluster, body);
      checkedFor = sent;
    } catch (err) {
      preview = null;
      error = joinErrorText(err);
    } finally {
      checking = false;
    }
  }

  async function join() {
    if (!canJoin) return;
    joining = true;
    error = notReady = null;
    const name = preview?.host_name ?? hostId;
    try {
      const res = await api.clusters.join(cluster, body);
      if (!res.ready) {
        notReady = m.cl_join_not_ready({ host: name, state: res.state || '?' });
        ondone?.();
        return;
      }
      toast.success(res.linked ? m.cl_join_done({ host: name }) : m.cl_join_not_linked({ host: name }));
      open = false;
      ondone?.();
    } catch (err) {
      const e = err as { body?: { code?: string; preview?: JoinPreview } };
      if (e?.body?.code === 'swarm_join_advertise_addr') showAddrs = true;
      if (e?.body?.preview) {
        preview = e.body.preview;
        checkedFor = key;
      }
      error = joinErrorText(err);
    } finally {
      joining = false;
    }
  }
</script>

<Modal bind:open title={m.cl_join_title()} maxWidth="max-w-xl">
  <div class="space-y-3 text-sm" data-testid="join-node-dialog">
    <p class="dm-sub">{m.cl_join_intro()}</p>
    {#if candidates === null}
      <p class="dm-sub">{m.common_loading()}</p>
    {:else if usable.length === 0}
      <p class="warn" data-testid="join-none"><AlertTriangle size={13} strokeWidth={1.8} /> {m.cl_join_none()}</p>
    {:else}
      <div>
        <label for="join-host" class="block text-xs text-[var(--fg-muted)] mb-1.5">{m.common_host()}</label>
        <select id="join-host" class="dm-input w-full" bind:value={hostId} data-testid="join-host">
          {#each usable as c (c.host_id)}
            <option value={c.host_id}>{c.host_name}</option>
          {/each}
        </select>
      </div>
      <div>
        <button type="button" class="linkbtn" onclick={() => (showAddrs = !showAddrs)} aria-expanded={showAddrs}>{m.cl_join_addrs()}</button>
        {#if showAddrs}
          <div class="grid grid-cols-2 gap-3 mt-2">
            <div>
              <label for="join-adv" class="block text-xs text-[var(--fg-muted)] mb-1.5">{m.cl_join_advertise()}</label>
              <Input id="join-adv" bind:value={advertise} placeholder="10.0.0.5" />
              <p class="hint">{m.cl_join_advertise_hint()}</p>
            </div>
            <div>
              <label for="join-dp" class="block text-xs text-[var(--fg-muted)] mb-1.5">{m.cl_join_datapath()}</label>
              <Input id="join-dp" bind:value={dataPath} placeholder="eth1" />
              <p class="hint">{m.cl_join_datapath_hint()}</p>
            </div>
          </div>
        {/if}
      </div>
    {/if}
    {#if blocked.length > 0}
      <details class="blocked">
        <summary>{m.cl_join_blocked({ n: blocked.length })}</summary>
        <ul>
          {#each blocked as c (c.host_id)}
            <li><span class="nm">{c.host_name}</span> {joinRefusalText(c.refused)}</li>
          {/each}
        </ul>
      </details>
    {/if}

    {#if preview}
      <div class="sec" data-testid="join-preview">
        {#if preview.refused}
          <p class="bad" data-testid="join-refused"><X size={13} strokeWidth={2} /> {joinRefusalText(preview.refused)}</p>
        {/if}
        {#if preview.checks.length > 0}
          <p class="lbl">{m.cl_join_checks({ host: preview.host_name })}</p>
          <ul class="checks">
            {#each preview.checks as c (c.addr + ':' + c.port)}
              <li class:ok={c.ok} class:fail={!c.ok}>
                {#if c.ok}<Check size={13} strokeWidth={2} />{:else}<X size={13} strokeWidth={2} />{/if}
                <span class="dm-mono">TCP {c.addr.includes(':') ? `[${c.addr}]` : c.addr}:{c.port}</span>
                {#if c.manager}<span class="dm-sub">{c.manager}</span>{/if}
                <span>{joinCheckText(c)}</span>
              </li>
            {/each}
          </ul>
        {/if}
        {#if preview.udp_ports.length > 0}
          <p class="hint"><Info size={13} strokeWidth={1.8} /> {m.cl_join_udp({ ports: preview.udp_ports.join(', ') })}</p>
        {/if}
        {#each preview.warnings as w (w.code + w.text)}
          <p class="warn"><AlertTriangle size={13} strokeWidth={1.8} /> {w.text}</p>
        {/each}
        {#if !preview.refused}
          <p class="hint"><Info size={13} strokeWidth={1.8} /> {m.cl_join_token_note()}</p>
        {/if}
        {#if !current}
          <p class="warn">{m.cl_join_changed()}</p>
        {/if}
      </div>
    {/if}
    {#if joining}<p class="dm-sub">{m.cl_join_running()}</p>{/if}
    {#if notReady}<p class="warn" data-testid="join-not-ready"><AlertTriangle size={13} strokeWidth={1.8} /> {notReady}</p>{/if}
    {#if error}<p class="bad" data-testid="join-error">{error}</p>{/if}
  </div>
  {#snippet footer()}
    <Button variant="secondary" onclick={() => (open = false)}>{notReady ? m.common_close() : m.common_cancel()}</Button>
    {#if !notReady}
      <Button variant="secondary" loading={checking} disabled={!hostId || checking || joining} onclick={check} data-testid="join-check">{m.cl_join_check()}</Button>
      <Button variant="primary" loading={joining} disabled={!canJoin} onclick={join} data-testid="join-confirm">{m.cl_join_confirm()}</Button>
    {/if}
  {/snippet}
</Modal>

<style>
  .hint,
  .warn,
  .bad {
    display: flex;
    align-items: flex-start;
    gap: 6px;
    font-size: 12px;
    color: var(--fg-muted);
    margin-top: 4px;
  }
  .warn {
    color: var(--color-warning-400);
  }
  .bad {
    color: var(--color-danger-400);
  }
  .linkbtn {
    font-size: 12px;
    color: var(--fg-muted);
    text-decoration: underline;
  }
  .lbl {
    font-size: 12px;
    color: var(--fg-muted);
    margin-bottom: 4px;
  }
  .sec {
    border-top: 1px solid var(--border);
    padding-top: 10px;
  }
  .checks {
    display: flex;
    flex-direction: column;
    gap: 2px;
    font-size: 12px;
  }
  .checks li {
    display: flex;
    align-items: center;
    gap: 8px;
  }
  .checks li.ok {
    color: var(--color-success-400);
  }
  .checks li.fail {
    color: var(--color-danger-400);
  }
  .blocked {
    font-size: 12px;
    color: var(--fg-muted);
  }
  .blocked ul {
    margin: 4px 0 0 16px;
    list-style: disc;
  }
  .nm {
    font-weight: 500;
    color: var(--fg);
  }
</style>
