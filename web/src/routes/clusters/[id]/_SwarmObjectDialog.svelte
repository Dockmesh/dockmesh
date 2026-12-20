<script lang="ts">
  // One Swarm secret or config: who created it, its versions and the
  // services that use it. A secret's value is never shown; a config's
  // content only on request, with configs.read.
  import { api, ApiError, type SwarmConfigContent, type SwarmObjectDetail, type SwarmObjectKind } from '$lib/api';
  import { Button, Modal } from '$lib/components/ui';
  import { m } from '$lib/paraglide/messages.js';
  import { labelText, objectOrigin } from '$lib/cluster';
  import { fmtAgo } from '$lib/format';
  import { Info } from 'lucide-svelte';

  let {
    open = $bindable(false),
    cluster,
    kind,
    name,
    canRead = false
  }: { open?: boolean; cluster: string; kind: SwarmObjectKind; name: string; canRead?: boolean } = $props();

  let detail = $state<SwarmObjectDetail | null>(null);
  let content = $state<SwarmConfigContent | null>(null);
  let loading = $state(false);
  let reading = $state(false);
  let error = $state<string | null>(null);

  const errText = (e: unknown) => (e instanceof ApiError && e.body?.code === 'agent_too_old' ? m.cl_obj_agent_too_old() : e instanceof ApiError ? e.message : String(e));

  async function load() {
    loading = true;
    error = null;
    content = null;
    try {
      detail = await api.clusters.object(cluster, kind, name);
    } catch (e) {
      detail = null;
      error = errText(e);
    } finally {
      loading = false;
    }
  }

  async function readContent() {
    reading = true;
    error = null;
    try {
      content = await api.clusters.configContent(cluster, name);
    } catch (e) {
      error = errText(e);
    } finally {
      reading = false;
    }
  }

  $effect(() => {
    if (!open) return;
    load();
  });

  const o = $derived(detail?.object);
</script>

<Modal bind:open title={kind === 'secret' ? m.cl_obj_detail_secret({ name }) : m.cl_obj_detail_config({ name })} maxWidth="max-w-2xl">
  <div class="space-y-3 text-sm" data-testid="swarm-object-dialog">
    {#if loading && !detail}<p class="text-[var(--fg-muted)]">{m.cl_loading()}</p>{/if}
    {#if o && detail}
      {#if !o.managed}
        <p class="note"><Info size={13} strokeWidth={1.8} /> {m.cl_obj_external_note()}</p>
      {/if}
      {#if o.missing}
        <p class="note" data-testid="swarm-object-missing"><Info size={13} strokeWidth={1.8} /> {m.cl_obj_missing_note()}</p>
      {/if}
      <dl class="props">
        <dt>{m.cl_obj_col_origin()}</dt><dd>{objectOrigin(o)}</dd>
        <dt>{m.cl_obj_col_age()}</dt><dd>{fmtAgo(o.created_at)}</dd>
        {#if o.stored}
          <dt>{m.cl_obj_swarm_name()}</dt><dd class="dm-mono">{o.name}</dd>
          <dt>{m.cl_obj_stored()}</dt><dd>{m.cl_obj_stored_yes()}</dd>
        {/if}
        <dt>ID</dt><dd class="dm-mono">{o.id || '—'}</dd>
        {#if o.driver}<dt>{m.cl_obj_driver()}</dt><dd>{o.driver}</dd>{/if}
        {#if o.templated}<dt>{m.cl_obj_templated()}</dt><dd>{m.cl_obj_templated_yes()}</dd>{/if}
        {#if o.labels && Object.keys(o.labels).length}
          <dt>{m.cl_net_labels()}</dt><dd class="dm-mono wrap">{labelText(o.labels).join(' · ')}</dd>
        {/if}
      </dl>

      <h3 class="sec">{m.cl_obj_col_used_by()}</h3>
      {#if o.hidden_users}
        <p class="dim">{m.cl_obj_used_hidden({ n: o.hidden_users })}</p>
      {:else if o.used_by.length === 0}
        <p class="dim" data-testid="swarm-object-unused">{m.cl_obj_unused()}</p>
      {:else}
        <ul class="uses" data-testid="swarm-object-uses">
          {#each o.used_by as u (u.service_id)}
            <li>
              {u.service}
              <span class="dim">{u.current ? m.cl_obj_current() : m.cl_obj_previous()}{u.target ? ` · ${m.cl_obj_target({ target: u.target })}` : ''}</span>
            </li>
          {/each}
        </ul>
      {/if}

      {#if detail.referenced_by?.length || detail.hidden_references}
        <h3 class="sec">{m.cl_obj_referenced_by()}</h3>
        <p data-testid="swarm-object-refs">
          {(detail.referenced_by ?? []).join(', ')}{#if detail.hidden_references}<span class="dim">{detail.referenced_by?.length ? ' · ' : ''}{m.cl_obj_refs_hidden({ n: detail.hidden_references })}</span>{/if}
        </p>
      {/if}

      {#if detail.versions.length > 1}
        <h3 class="sec">{m.cl_obj_versions()}</h3>
        <ul class="uses">
          {#each detail.versions as v (v.id)}
            <li class:cur={v.id === o.id}>
              <span class="dm-mono">{v.name}</span>
              <span class="dim">{fmtAgo(v.created_at)}{v.in_use ? ` · ${m.cl_obj_in_use()}` : ''}</span>
            </li>
          {/each}
        </ul>
      {/if}

      {#if kind === 'config' && content}
        <h3 class="sec">{m.cl_obj_content()}</h3>
        {#if content.encoding === 'base64'}<p class="dim">{m.cl_obj_content_binary({ size: content.size })}</p>{/if}
        <pre class="content" data-testid="swarm-config-content">{content.content}</pre>
      {:else if kind === 'config' && canRead}
        <p class="dim">{m.cl_obj_content_note()}</p>
      {/if}
    {/if}
    {#if error}<p class="bad">{error}</p>{/if}
  </div>
  {#snippet footer()}
    <Button variant="secondary" onclick={() => (open = false)}>{m.common_close()}</Button>
    {#if kind === 'config' && canRead && detail && !content}
      <Button variant="primary" loading={reading} disabled={reading} onclick={readContent} data-testid="swarm-config-show">{m.cl_obj_show_content()}</Button>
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
  .wrap {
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
  .cur {
    font-weight: 600;
  }
  .dim {
    color: var(--fg-muted);
  }
  .note {
    display: flex;
    align-items: flex-start;
    gap: 6px;
    border: 1px solid var(--border);
    border-radius: 6px;
    padding: 8px 10px;
    font-size: 12px;
  }
  .content {
    max-height: 360px;
    overflow: auto;
    padding: 8px 10px;
    border: 1px solid var(--border);
    border-radius: 6px;
    background: var(--field);
    font-family: var(--font-mono, monospace);
    font-size: 12px;
    white-space: pre-wrap;
    word-break: break-all;
  }
  .bad {
    color: var(--color-danger-400);
  }
</style>
