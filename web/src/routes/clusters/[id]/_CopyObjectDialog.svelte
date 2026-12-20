<script lang="ts">
  // Copies a secret or config of the cluster page to another cluster, e.g.
  // the one a rebuilt Swarm became. The copy starts at version 1 there.
  import { api, type Cluster, type SwarmObjectKind } from '$lib/api';
  import { Button, Modal } from '$lib/components/ui';
  import { toast } from '$lib/stores/toast.svelte';
  import { m } from '$lib/paraglide/messages.js';
  import { objectErrorText } from '$lib/cluster';

  let {
    open = $bindable(false),
    cluster,
    kind,
    name
  }: { open?: boolean; cluster: string; kind: SwarmObjectKind; name: string } = $props();

  let targets = $state<Cluster[] | null>(null);
  let target = $state('');
  let busy = $state(false);
  let error = $state<string | null>(null);

  $effect(() => {
    if (!open) return;
    target = '';
    error = null;
    targets = null;
    api.clusters
      .list()
      .then((list) => {
        targets = list.filter((c) => c.id !== cluster);
        if (targets.length === 1) target = targets[0].id;
      })
      .catch((e) => {
        targets = [];
        error = objectErrorText(e);
      });
  });

  async function copy() {
    busy = true;
    error = null;
    try {
      const res = await api.clusters.copyObject(cluster, kind, name, target);
      const to = targets?.find((c) => c.id === target)?.name ?? target;
      if (res.in_swarm) toast.success(m.cl_obj_copied({ name, cluster: to }));
      else toast.error(m.cl_obj_created_not_pushed({ name }), res.error ?? '');
      open = false;
    } catch (e) {
      error = objectErrorText(e);
    } finally {
      busy = false;
    }
  }
</script>

<Modal bind:open title={m.cl_obj_copy_title({ name })} maxWidth="max-w-md">
  <div class="space-y-3 text-sm" data-testid="copy-object-dialog">
    <p>{m.cl_obj_copy_text()}</p>
    {#if targets === null}
      <p class="dim">{m.cl_loading()}</p>
    {:else if targets.length === 0}
      <p class="dim">{m.cl_obj_copy_none()}</p>
    {:else}
      <div>
        <label for="cobj-target" class="block text-xs text-[var(--fg-muted)] mb-1.5">{m.cl_obj_copy_to()}</label>
        <select id="cobj-target" class="dm-input" bind:value={target} data-testid="copy-object-target">
          <option value="" disabled>{m.cl_obj_copy_pick()}</option>
          {#each targets as c (c.id)}<option value={c.id}>{c.name}</option>{/each}
        </select>
      </div>
    {/if}
    {#if error}<p class="bad">{error}</p>{/if}
  </div>
  {#snippet footer()}
    <Button variant="secondary" onclick={() => (open = false)}>{m.common_cancel()}</Button>
    <Button variant="primary" loading={busy} disabled={busy || !target} onclick={copy} data-testid="copy-object-submit">{m.cl_obj_copy()}</Button>
  {/snippet}
</Modal>

<style>
  .dim {
    color: var(--fg-muted);
  }
  .bad {
    color: var(--color-danger-400);
  }
</style>
