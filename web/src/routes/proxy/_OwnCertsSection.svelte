<script lang="ts">
  import { m } from '$lib/paraglide/messages.js';
  import { api, ApiError, type ProxyCertificate } from '$lib/api';
  import { fmtDate, fmtDateTime } from '$lib/i18n';
  import { Menu, Skeleton, StatusChip } from '$lib/components/ui';
  import type { MenuItem } from '$lib/components/ui/Menu.svelte';
  import { allowed } from '$lib/rbac.svelte';
  import { toast } from '$lib/stores/toast.svelte';
  import { confirm } from '$lib/stores/confirm.svelte';
  import { Upload } from 'lucide-svelte';
  import OwnCertModal from './_OwnCertModal.svelte';
  import { expiryState } from './_dns';

  let { onchanged }: { onchanged?: () => void } = $props();

  const canManage = $derived(allowed('proxy.certs.manage'));
  let certs = $state<ProxyCertificate[]>([]);
  let loading = $state(true);
  let loadErr = $state('');
  let showModal = $state(false);
  let editing = $state<ProxyCertificate | null>(null);

  async function load() {
    try {
      certs = (await api.proxy.certificates()).certificates.sort((a, b) => a.name.localeCompare(b.name));
      loadErr = '';
    } catch (e) {
      loadErr = e instanceof ApiError ? e.message : m.proxy_oc_load_failed();
    } finally {
      loading = false;
    }
  }
  $effect(() => {
    void load();
  });

  function openNew() {
    editing = null;
    showModal = true;
  }
  function openEdit(c: ProxyCertificate) {
    editing = c;
    showModal = true;
  }
  async function remove(c: ProxyCertificate) {
    if (!(await confirm.ask({
      title: m.proxy_oc_delete_title(),
      message: m.proxy_dns_delete_message({ name: c.name }),
      body: m.proxy_oc_delete_body(),
      confirmLabel: m.common_delete(), danger: true
    }))) return;
    try {
      await api.proxy.deleteCertificate(c.id);
      toast.success(m.proxy_oc_deleted(), c.name);
      await load();
    } catch (e) {
      toast.error(m.proxy_oc_delete_failed(), e instanceof ApiError ? e.message : undefined);
    }
  }
  function menuFor(c: ProxyCertificate): MenuItem[] {
    const inUse = c.used_by.length > 0;
    return [
      { label: m.proxy_oc_replace(), onclick: () => openEdit(c) },
      { separator: true },
      {
        label: m.common_delete_ellipsis(), danger: true, disabled: inUse,
        hint: inUse ? m.proxy_dns_delete_in_use({ hosts: c.used_by.join(', ') }) : undefined,
        onclick: () => remove(c)
      }
    ];
  }
  function saved() {
    void load();
    onchanged?.();
  }

  const COLS = $derived(`minmax(130px, 0.9fr) minmax(160px, 1.3fr) minmax(140px, 1fr) 130px minmax(120px, 1fr) minmax(200px, 1.3fr)${canManage ? ' 36px' : ''}`);
</script>

<section class="own" aria-labelledby="own-h">
  <div class="dm-toolbar">
    <h2 id="own-h" class="dm-h2">{m.proxy_oc_section()}</h2>
    <span class="dm-sub">{m.proxy_oc_intro()}</span>
    <span class="dm-sp"></span>
    {#if canManage}
      <button type="button" class="dm-btn dm-btn-sm" onclick={openNew}><Upload size={14} strokeWidth={2} /> {m.proxy_oc_upload()}</button>
    {/if}
  </div>

  {#if loading}
    <div class="dm-tbl">
      {#each Array(2) as _, i (i)}<div class="dm-tr" style="grid-template-columns: 1fr"><Skeleton width="50%" height="0.9rem" /></div>{/each}
    </div>
  {:else if loadErr}
    <p class="err" role="alert">{loadErr}</p>
  {:else if certs.length === 0}
    <div class="dm-tbl"><div class="dm-empty">{m.proxy_oc_empty()}</div></div>
  {:else}
    <div class="dm-tbl" role="table" aria-label={m.proxy_oc_section()}>
      <div class="dm-tr dm-th" role="row" style="grid-template-columns: {COLS}">
        <span role="columnheader">{m.common_name()}</span>
        <span role="columnheader">{m.proxy_oc_col_domains()}</span>
        <span role="columnheader">{m.proxy_col_issuer()}</span>
        <span role="columnheader">{m.proxy_oc_col_expires()}</span>
        <span role="columnheader">{m.proxy_dns_col_used_by()}</span>
        <span role="columnheader">{m.proxy_oc_col_key()}</span>
        {#if canManage}<span role="columnheader"></span>{/if}
      </div>
      {#each certs as c (c.id)}
        {@const exp = expiryState(c.not_after)}
        <div class="dm-tr" class:dm-click={canManage} role="row" style="grid-template-columns: {COLS}" tabindex={canManage ? 0 : -1}
          onclick={() => canManage && openEdit(c)} onkeydown={(e) => { if (e.key === 'Enter' && canManage && e.target === e.currentTarget) openEdit(c); }}>
          <span role="cell" class="dm-nm" title={m.proxy_oc_fingerprint({ fp: c.fingerprint })}><b>{c.name}</b></span>
          <span role="cell" class="dm-mono" title={c.domains.join(', ')}>{c.domains.length ? c.domains.join(', ') : '—'}</span>
          <span role="cell" class="dm-dim iss" title={c.issuer}>
            <span class="dm-trunc">{c.issuer || '—'}</span>
            {#if c.self_signed}<StatusChip tone="warn" label={m.proxy_oc_self_signed()} />{/if}
          </span>
          <span role="cell" class="dm-num" class:warn={exp === 'soon'} class:bad={exp === 'past'}
            title={`${fmtDateTime(c.not_after)}${exp === 'soon' ? ` · ${m.proxy_dns_expires_soon()}` : ''}`}>
            {fmtDate(c.not_after)}{#if exp === 'past'} · {m.proxy_dns_expired()}{/if}
          </span>
          <span role="cell" class="dm-mono dm-dim" title={c.used_by.join(', ')}>{c.used_by.length ? c.used_by.join(', ') : '—'}</span>
          <span role="cell" class="dm-dim" title={c.key_changed_at ? fmtDateTime(c.key_changed_at) : undefined}>
            {c.key_changed_at ? m.proxy_dns_secret_set({ name: c.key_changed_by || '—', date: fmtDate(c.key_changed_at) }) : m.proxy_dns_secret_set_short()}
          </span>
          {#if canManage}
            <span role="cell" class="dm-tr-menu"><span role="presentation" onclick={(e) => e.stopPropagation()} onkeydown={(e) => e.stopPropagation()}>
              <Menu label={m.proxy_dns_actions_for({ name: c.name })} items={menuFor(c)} />
            </span></span>
          {/if}
        </div>
      {/each}
    </div>
    <p class="dm-sub foot">{m.proxy_oc_foot()}</p>
  {/if}
</section>

<OwnCertModal bind:open={showModal} {editing} first={certs.length === 0} onsaved={saved} />

<style>
  .own { margin-top: 22px; }
  .own .dm-h2 { margin: 0; }
  .iss { display: flex; align-items: center; gap: 6px; min-width: 0; }
  .warn { color: var(--warn); font-weight: 600; }
  .bad { color: var(--bad); font-weight: 600; }
  .err { margin: 0; color: var(--bad); font-size: var(--fs-sm); }
  .foot { margin: 8px 0 0; }
</style>
