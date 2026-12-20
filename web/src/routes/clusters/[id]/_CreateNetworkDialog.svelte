<script lang="ts">
  // New overlay network on the cluster. Attachable and encrypted are off by
  // default; each says what it costs when switched on.
  import { api, ApiError } from '$lib/api';
  import { Button, Input, Modal, Switch } from '$lib/components/ui';
  import { toast } from '$lib/stores/toast.svelte';
  import { m } from '$lib/paraglide/messages.js';
  import { parseLabels } from '$lib/cluster';
  import { AlertTriangle, Info } from 'lucide-svelte';

  let { open = $bindable(false), cluster, oncreated }: { open?: boolean; cluster: string; oncreated?: () => void } = $props();

  let name = $state('');
  let attachable = $state(false);
  let encrypted = $state(false);
  let internal = $state(false);
  let subnet = $state('');
  let gateway = $state('');
  let labelText = $state('');
  let busy = $state(false);
  let error = $state<string | null>(null);

  $effect(() => {
    if (!open) return;
    name = '';
    attachable = encrypted = internal = false;
    subnet = gateway = labelText = '';
    error = null;
  });

  const labels = $derived(parseLabels(labelText));

  function errorText(err: unknown): string {
    if (err instanceof ApiError) return err.body?.code === 'agent_too_old' ? m.cl_net_agent_too_old() : err.message;
    return String(err);
  }

  async function create(e?: Event) {
    e?.preventDefault();
    if (labels.error) return;
    busy = true;
    error = null;
    try {
      const res = await api.clusters.createNetwork(cluster, {
        name: name.trim(), attachable, internal, encrypted,
        subnet: subnet.trim() || undefined, gateway: gateway.trim() || undefined,
        labels: Object.keys(labels.labels).length ? labels.labels : undefined
      });
      toast.success(m.cl_net_created({ name: res.name }));
      open = false;
      oncreated?.();
    } catch (err) {
      error = errorText(err);
    } finally {
      busy = false;
    }
  }
</script>

<Modal bind:open title={m.cl_net_create_title()} maxWidth="max-w-lg">
  <form class="space-y-3 text-sm" onsubmit={create} data-testid="create-network-dialog">
    <div>
      <label for="cnet-name" class="block text-xs text-[var(--fg-muted)] mb-1.5">{m.common_name()}</label>
      <Input id="cnet-name" bind:value={name} placeholder="shared" required />
      <p class="hint">{m.cl_net_name_hint()}</p>
    </div>
    <div class="opt">
      <Switch bind:checked={attachable} label={m.cl_net_opt_attachable()} />
      {#if attachable}<p class="warn"><AlertTriangle size={13} strokeWidth={1.8} /> {m.cl_net_attachable_note()}</p>{/if}
    </div>
    <div class="opt">
      <Switch bind:checked={encrypted} label={m.cl_net_opt_encrypted()} />
      {#if encrypted}
        <ul class="notes" data-testid="encrypted-notes">
          <li>{m.cl_net_encrypted_cost()}</li>
          <li>{m.cl_net_encrypted_esp()}</li>
          <li>{m.cl_net_encrypted_windows()}</li>
          <li>{m.cl_net_encrypted_engine()}</li>
        </ul>
      {/if}
    </div>
    <div class="opt">
      <Switch bind:checked={internal} label={m.cl_net_opt_internal()} />
      {#if internal}<p class="hint"><Info size={13} strokeWidth={1.8} /> {m.cl_net_internal_note()}</p>{/if}
    </div>
    <div class="grid grid-cols-2 gap-3">
      <div>
        <label for="cnet-subnet" class="block text-xs text-[var(--fg-muted)] mb-1.5">{m.cl_col_subnet()}</label>
        <Input id="cnet-subnet" bind:value={subnet} placeholder="10.20.0.0/24" />
      </div>
      <div>
        <label for="cnet-gw" class="block text-xs text-[var(--fg-muted)] mb-1.5">{m.cl_net_gateway()}</label>
        <Input id="cnet-gw" bind:value={gateway} placeholder="10.20.0.1" disabled={!subnet.trim()} />
      </div>
    </div>
    <p class="hint">{m.cl_net_subnet_hint()}</p>
    <div>
      <label for="cnet-labels" class="block text-xs text-[var(--fg-muted)] mb-1.5">{m.cl_net_labels()}</label>
      <textarea id="cnet-labels" class="dm-input w-full font-mono text-xs" rows="2" bind:value={labelText} placeholder="team=web"></textarea>
      {#if labels.error}<p class="bad">{m.cl_net_labels_invalid({ line: labels.error })}</p>{/if}
    </div>
    {#if error}<p class="bad" data-testid="create-network-error">{error}</p>{/if}
  </form>
  {#snippet footer()}
    <Button variant="secondary" onclick={() => (open = false)}>{m.common_cancel()}</Button>
    <Button variant="primary" loading={busy} disabled={busy || !name.trim() || !!labels.error} onclick={create} data-testid="create-network-confirm">{m.common_create()}</Button>
  {/snippet}
</Modal>

<style>
  .opt {
    display: flex;
    flex-direction: column;
    gap: 4px;
  }
  .hint,
  .warn {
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
  .notes {
    margin: 2px 0 0 18px;
    list-style: disc;
    font-size: 12px;
    color: var(--color-warning-400);
  }
  .bad {
    color: var(--color-danger-400);
    font-size: 12px;
  }
</style>
