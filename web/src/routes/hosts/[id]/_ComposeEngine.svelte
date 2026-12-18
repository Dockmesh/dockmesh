<script lang="ts">
  import { m } from '$lib/paraglide/messages.js';
  import { api, ApiError, type ComposeEngine, type HostComposeEngine } from '$lib/api';
  import { allowed } from '$lib/rbac.svelte';
  import { docsUrl } from '$lib/docs';
  import { hosts } from '$lib/stores/host.svelte';
  import { toast } from '$lib/stores/toast.svelte';
  import ComposeSwitchCheck from './_ComposeSwitchCheck.svelte';

  interface Props {
    hostId: string;
    hostName: string;
  }
  let { hostId, hostName }: Props = $props();

  let engine = $state<HostComposeEngine | null>(null);
  let choice = $state<ComposeEngine>('classic');
  let saving = $state(false);

  $effect(() => {
    const id = hostId;
    let stale = false;
    engine = null;
    api.hosts.list()
      .then((list) => {
        if (stale) return;
        hosts.setAvailable(list);
        engine = list.find((h) => h.id === id)?.compose_engine ?? null;
        if (engine) choice = engine.setting;
      })
      .catch(() => {});
    return () => { stale = true; };
  });

  async function save() {
    saving = true;
    try {
      engine = await api.hosts.setComposeEngine(hostId, choice);
      toast.success(m.hosts_engine_saved(), m.hosts_engine_saved_hint());
      api.hosts.list().then((list) => hosts.setAvailable(list)).catch(() => {});
    } catch (err) {
      toast.error(m.hosts_engine_save_failed(), err instanceof ApiError ? err.message : undefined);
    } finally {
      saving = false;
    }
  }
</script>

{#if engine}
  <div class="dm-form-sec" data-testid="compose-engine">
    <div>
      <h4>{m.hosts_engine()}</h4>
      <p>{m.hosts_engine_hint({ name: hostName })} <a href={docsUrl('concepts/stacks#compose-engine')} target="_blank" rel="noopener noreferrer">Docs ↗</a></p>
    </div>
    <div class="ce">
      {#each ['compose', 'classic'] as const as e (e)}
        <label>
          <input type="radio" name="compose-engine" value={e} bind:group={choice} disabled={saving || !allowed('hosts.update')} />
          <span><b>{e === 'compose' ? m.hosts_engine_compose() : m.hosts_engine_classic()}</b>
            <span class="dm-sub">{e === 'compose' ? m.hosts_engine_compose_hint() : m.hosts_engine_classic_hint()}</span></span>
        </label>
      {/each}
      {#if engine.setting === 'classic'}
        <ComposeSwitchCheck {hostId} />
      {/if}
      {#if engine.issue}
        <p class="dm-sub" role="status" data-testid="compose-engine-issue">{engine.issue === 'agent_outdated' ? m.hosts_engine_agent_outdated() : m.hosts_engine_agent_offline()}</p>
      {/if}
      <div>
        <button type="button" class="dm-btn" disabled={saving || choice === engine.setting || !allowed('hosts.update')} onclick={save}>
          {saving ? m.common_saving() : m.common_save()}
        </button>
      </div>
    </div>
  </div>
{/if}

<style>
  .ce { display: flex; flex-direction: column; gap: 10px; }
  .ce label { display: flex; gap: 8px; align-items: flex-start; font-size: var(--fs-sm); }
  .ce label > span { display: flex; flex-direction: column; gap: 2px; }
  .ce b { font-weight: 500; }
  .ce p { margin: 0; }
</style>
