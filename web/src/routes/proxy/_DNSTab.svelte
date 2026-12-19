<script lang="ts">
  import { m } from '$lib/paraglide/messages.js';
  import { api, ApiError, type ProxyDNSProvider, type ProxyDNSProviderKind } from '$lib/api';
  import { fmtDate, fmtDateTime } from '$lib/i18n';
  import { EmptyState, Menu, Skeleton } from '$lib/components/ui';
  import type { MenuItem } from '$lib/components/ui/Menu.svelte';
  import { allowed } from '$lib/rbac.svelte';
  import { toast } from '$lib/stores/toast.svelte';
  import { confirm } from '$lib/stores/confirm.svelte';
  import { Plus } from 'lucide-svelte';
  import DNSProviderModal from './_DNSProviderModal.svelte';
  import { expiryState } from './_dns';

  let { onchanged }: { onchanged?: () => void } = $props();

  const canManage = $derived(allowed('proxy.dns.manage'));
  let providers = $state<ProxyDNSProvider[]>([]);
  let kinds = $state<ProxyDNSProviderKind[]>([]);
  let loading = $state(true);
  let loadErr = $state('');
  let showModal = $state(false);
  let editing = $state<ProxyDNSProvider | null>(null);

  async function load() {
    try {
      const r = await api.proxy.dnsProviders();
      providers = r.providers;
      kinds = r.kinds;
      loadErr = '';
    } catch (e) {
      loadErr = e instanceof ApiError ? e.message : m.proxy_dns_load_failed();
    } finally {
      loading = false;
    }
  }
  $effect(() => {
    void load();
  });

  const kindLabel = (key: string) => kinds.find((k) => k.key === key)?.label ?? key;

  function openNew() {
    editing = null;
    showModal = true;
  }
  function openEdit(p: ProxyDNSProvider) {
    editing = p;
    showModal = true;
  }
  async function remove(p: ProxyDNSProvider) {
    if (!(await confirm.ask({
      title: m.proxy_dns_delete_title(),
      message: m.proxy_dns_delete_message({ name: p.name }),
      body: m.proxy_dns_delete_body(),
      confirmLabel: m.common_delete(), danger: true
    }))) return;
    try {
      await api.proxy.deleteDNSProvider(p.id);
      toast.success(m.proxy_dns_deleted(), p.name);
      await load();
    } catch (e) {
      toast.error(m.proxy_dns_delete_failed(), e instanceof ApiError ? e.message : undefined);
    }
  }
  function menuFor(p: ProxyDNSProvider): MenuItem[] {
    const inUse = p.used_by.length > 0;
    return [
      { label: m.common_edit(), onclick: () => openEdit(p) },
      { separator: true },
      {
        label: m.common_delete_ellipsis(), danger: true, disabled: inUse,
        hint: inUse ? m.proxy_dns_delete_in_use({ hosts: p.used_by.join(', ') }) : undefined,
        onclick: () => remove(p)
      }
    ];
  }
  function saved() {
    void load();
    onchanged?.();
  }

  const COLS = $derived(`minmax(140px, 1fr) 120px minmax(120px, 0.8fr) minmax(140px, 1fr) minmax(140px, 1fr) minmax(200px, 1.3fr) 110px${canManage ? ' 36px' : ''}`);
</script>

{#if canManage && providers.length}
  <div class="dm-toolbar">
    <span class="dm-sub">{m.proxy_dns_intro()}</span>
    <span class="dm-sp"></span>
    <button type="button" class="dm-btn dm-btn-primary" disabled={!kinds.length} onclick={openNew}><Plus size={14} strokeWidth={2} /> {m.proxy_dns_add()}</button>
  </div>
{/if}

{#if loading}
  <div class="dm-tbl">
    {#each Array(3) as _, i (i)}<div class="dm-tr" style="grid-template-columns: 1fr"><Skeleton width="50%" height="0.9rem" /></div>{/each}
  </div>
{:else if loadErr}
  <p class="err" role="alert">{loadErr}</p>
{:else if providers.length === 0}
  <EmptyState title={m.proxy_dns_empty_title()} description={m.proxy_dns_empty_hint()}>
    {#snippet action()}
      {#if canManage}
        <button type="button" class="dm-btn dm-btn-primary" disabled={!kinds.length} onclick={openNew}><Plus size={14} /> {m.proxy_dns_add()}</button>
      {/if}
    {/snippet}
  </EmptyState>
{:else}
  <div class="dm-tbl" role="table" aria-label={m.proxy_tab_dns()}>
    <div class="dm-tr dm-th" role="row" style="grid-template-columns: {COLS}">
      <span role="columnheader">{m.common_name()}</span>
      <span role="columnheader">{m.proxy_dns_col_provider()}</span>
      <span role="columnheader">{m.proxy_dns_col_zone()}</span>
      <span role="columnheader">{m.proxy_dns_wildcards()}</span>
      <span role="columnheader">{m.proxy_dns_col_used_by()}</span>
      <span role="columnheader">{m.proxy_dns_col_credentials()}</span>
      <span role="columnheader">{m.proxy_dns_col_expiry()}</span>
      {#if canManage}<span role="columnheader"></span>{/if}
    </div>
    {#each providers as p (p.id)}
      {@const exp = expiryState(p.expires_at)}
      <div class="dm-tr" class:dm-click={canManage} role="row" style="grid-template-columns: {COLS}" tabindex={canManage ? 0 : -1}
        onclick={() => canManage && openEdit(p)} onkeydown={(e) => { if (e.key === 'Enter' && canManage && e.target === e.currentTarget) openEdit(p); }}>
        <span role="cell" class="dm-nm"><b>{p.name}</b></span>
        <span role="cell">{kindLabel(p.provider)}</span>
        <span role="cell" class="dm-mono" title={p.zone}>{p.zone || '—'}</span>
        <span role="cell" class="dm-mono" title={p.wildcards.join(', ')}>{p.wildcards.length ? p.wildcards.join(', ') : '—'}</span>
        <span role="cell" class="dm-mono dm-dim" title={p.used_by.join(', ')}>{p.used_by.length ? p.used_by.join(', ') : '—'}</span>
        <span role="cell" class="dm-dim" title={p.secret_changed_at ? fmtDateTime(p.secret_changed_at) : undefined}>
          {#if !p.secrets_set.length}{m.proxy_dns_secret_none()}
          {:else if p.secret_changed_at}{m.proxy_dns_secret_set({ name: p.secret_changed_by || '—', date: fmtDate(p.secret_changed_at) })}
          {:else}{m.proxy_dns_secret_set_short()}{/if}
        </span>
        <span role="cell" class="dm-num" class:warn={exp === 'soon'} class:bad={exp === 'past'}
          title={exp === 'past' ? m.proxy_dns_expired() : exp === 'soon' ? m.proxy_dns_expires_soon() : undefined}>
          {#if p.expires_at}{fmtDate(p.expires_at)}{#if exp === 'past'} · {m.proxy_dns_expired()}{/if}{:else}—{/if}
        </span>
        {#if canManage}
          <span role="cell" class="dm-tr-menu"><span role="presentation" onclick={(e) => e.stopPropagation()} onkeydown={(e) => e.stopPropagation()}>
            <Menu label={m.proxy_dns_actions_for({ name: p.name })} items={menuFor(p)} />
          </span></span>
        {/if}
      </div>
    {/each}
  </div>
  <p class="dm-sub foot">{m.proxy_dns_foot()}</p>
{/if}

<DNSProviderModal bind:open={showModal} {editing} {kinds} first={providers.length === 0} onsaved={saved} />

<style>
  .warn { color: var(--warn); font-weight: 600; }
  .bad { color: var(--bad); font-weight: 600; }
  .err { margin: 0; color: var(--bad); font-size: var(--fs-sm); }
  .foot { margin: 8px 0 0; }
</style>
