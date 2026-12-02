<script lang="ts">
  import { api, ApiError, type SwarmKeepLivePreview } from '$lib/api';
  import { Button, Modal } from '$lib/components/ui';
  import { AlertTriangle } from 'lucide-svelte';
  import { diffLines } from '$lib/diffLines';
  import DiffView from './_DiffView.svelte';
  import { m } from '$lib/paraglide/messages.js';
  import { toast } from '$lib/stores/toast.svelte';

  let { open = $bindable(false), name, onkept }: { open?: boolean; name: string; onkept?: () => void } = $props();

  let preview = $state<SwarmKeepLivePreview | null>(null);
  let error = $state<string | null>(null);
  let busy = $state(false);

  $effect(() => {
    if (!open) return;
    preview = null;
    error = null;
    busy = true;
    api.stacks
      .swarmKeepLivePreview(name)
      .then((p) => (preview = p))
      .catch((err) => (error = err instanceof ApiError ? err.message : String(err)))
      .finally(() => (busy = false));
  });

  async function keep() {
    if (!preview) return;
    busy = true;
    error = null;
    try {
      const res = await api.stacks.swarmKeepLive(name, preview.plan_hash);
      toast.success(m.swkl_done({ services: res.services.join(', ') }));
      open = false;
      onkept?.();
    } catch (err) {
      error = err instanceof ApiError ? err.message : String(err);
    } finally {
      busy = false;
    }
  }
</script>

<Modal bind:open title={m.swkl_title({ name })} maxWidth="max-w-4xl">
  <div class="space-y-3 text-sm">
    <p class="text-[var(--fg-muted)]">{m.swkl_intro()}</p>
    <p class="text-xs text-[var(--fg-muted)]">{m.swkl_readable()}</p>
    {#if error}
      <div class="p-2.5 rounded-md border border-[color-mix(in_srgb,var(--color-danger-500)_40%,transparent)] text-xs text-[var(--color-danger-400)]">{error}</div>
    {/if}
    {#if busy && !preview}
      <p class="text-xs text-[var(--fg-muted)]">{m.swkl_loading()}</p>
    {/if}
    {#if preview}
      <p class="text-xs">{m.swkl_services()} <span class="dm-mono">{preview.services.join(', ')}</span></p>
      {#if preview.env_keys.length > 0}
        <p class="text-xs">{m.swkl_env()} <span class="dm-mono">{preview.env_keys.join(', ')}</span></p>
      {/if}
      {#if preview.not_carried.length > 0}
        <section class="space-y-1">
          <div class="flex items-start gap-2 text-xs text-[var(--color-danger-400)]">
            <AlertTriangle class="w-3.5 h-3.5 shrink-0 mt-0.5" />
            {m.swkl_refused()}
          </div>
          <ul class="text-xs dm-mono">
            {#each preview.not_carried as f (f.service + '/' + f.key)}
              <li>{f.service ?? '—'} · {f.key}: <span class="font-sans">{f.message}</span></li>
            {/each}
          </ul>
        </section>
      {/if}
      <section>
        <h3 class="text-xs font-semibold mb-1">{m.swkl_diff()}</h3>
        <DiffView lines={diffLines(preview.current_compose, preview.compose)} />
      </section>
      <div class="flex justify-end gap-2">
        <Button variant="secondary" onclick={() => (open = false)}>{m.common_cancel()}</Button>
        <Button onclick={keep} disabled={busy || preview.not_carried.length > 0} data-testid="keep-live-confirm">{m.swkl_confirm()}</Button>
      </div>
    {/if}
  </div>
</Modal>
