<script lang="ts">
  import type { SwarmService } from '$lib/api';
  import { m } from '$lib/paraglide/messages.js';
  import { allowed } from '$lib/rbac.svelte';
  import { serviceActions, serviceTone, updateLabel, updateTone } from '$lib/cluster';
  import { swarmServiceAction } from '$lib/swarmServiceAction';
  import Menu, { type MenuItem } from '$lib/components/ui/Menu.svelte';
  import ScaleServiceDialog from '../clusters/[id]/_ScaleServiceDialog.svelte';

  // scaleService opens the scale dialog of that service once (a link such
  // as "scale to 0 first" from a refused restore).
  let { stack, services, onchanged, scaleService = '' }: { stack: string; services: SwarmService[]; onchanged: () => void; scaleService?: string } = $props();

  const COLS = '20px minmax(150px, 1.3fr) 92px 74px minmax(160px, 1.6fr) 34px';
  let acting = $state('');
  let scaleOf = $state<SwarmService | null>(null);
  let scaleOpen = $state(false);
  let scaleLinkDone = false;

  $effect(() => {
    if (scaleLinkDone || !scaleService || !allowed('stacks.deploy')) return;
    const s = services.find((x) => x.name === scaleService || x.name === `${stack}_${scaleService}`);
    if (!s) return;
    scaleLinkDone = true;
    scaleOf = s;
    scaleOpen = true;
  });

  async function run(s: SwarmService, action: 'rollback' | 'resume') {
    if (await swarmServiceAction(stack, s, action, (on) => (acting = on ? s.id : ''))) onchanged();
  }

  function menu(s: SwarmService): MenuItem[] {
    const can = serviceActions(s);
    const out: MenuItem[] = [];
    if (can.resume && allowed('stacks.deploy')) out.push({ label: m.cl_svc_resume(), disabled: acting === s.id, onclick: () => run(s, 'resume') });
    if (can.scale && allowed('stacks.deploy')) out.push({ label: m.cl_svc_scale(), onclick: () => { scaleOf = s; scaleOpen = true; } });
    if (can.rollback && allowed('stacks.operate')) out.push({ label: m.cl_svc_rollback(), disabled: acting === s.id, onclick: () => run(s, 'rollback') });
    return out;
  }
</script>

<div class="dm-tbl" role="table" aria-label={m.cl_tab_services()} data-testid="stack-swarm-services">
  <div class="dm-tr dm-th" role="row" style="grid-template-columns: {COLS}">
    <span role="columnheader"></span>
    <span role="columnheader">{m.cl_col_service()}</span>
    <span role="columnheader">{m.cl_col_mode()}</span>
    <span role="columnheader" class="r">{m.cl_col_replicas()}</span>
    <span role="columnheader">{m.cl_col_image()}</span>
    <span role="columnheader"></span>
  </div>
  {#each services as s (s.id)}
    {@const items = menu(s)}
    <div class="dm-tr" role="row" style="grid-template-columns: {COLS}">
      <span role="cell"><span class="dm-dot {serviceTone(s)}"></span></span>
      <span role="cell" class="dm-nm">
        <span class="dm-t" title={s.name}>{s.name.slice(stack.length + 1)}</span>
        {#if s.update_state && s.update_state !== 'completed'}
          <small title={s.update_message ?? ''}><span class="dm-pill {updateTone(s.update_state)}">{updateLabel(s.update_state)}</span></small>
        {/if}
      </span>
      <span role="cell" class="dm-dim">{s.mode || '—'}</span>
      <span role="cell" class="r dm-num" class:warn={s.running_tasks < s.desired_tasks}>{s.running_tasks}/{s.desired_tasks}</span>
      <span role="cell" class="dm-mono dm-dim dm-trunc" title={s.image}>{s.image ? s.image.split('@')[0] : '—'}</span>
      <span role="cell" class="dm-tr-menu">
        {#if items.length}<Menu label={m.stacks_actions_for({ name: s.name })} {items} width={200} />{/if}
      </span>
    </div>
  {/each}
</div>

{#if scaleOpen && scaleOf}
  <ScaleServiceDialog bind:open={scaleOpen} {stack} service={scaleOf} onscaled={onchanged} />
{/if}

<style>
  .warn { color: var(--warn); }
</style>
