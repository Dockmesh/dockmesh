<script lang="ts">
  import { m } from '$lib/paraglide/messages.js';
  import { api, ApiError, type ProxyVersionInfo, type ProxySettings, type ProxyImageUpdates, type ProxyImageUpdateMode } from '$lib/api';
  import { fmtAgo } from '$lib/format';
  import { fmtDateTime } from '$lib/i18n';
  import { allowed } from '$lib/rbac.svelte';
  import { toast } from '$lib/stores/toast.svelte';
  import { confirm } from '$lib/stores/confirm.svelte';

  // Caddy version and the options that apply to every site.
  let { running, onchanged }: { running: boolean; onchanged?: () => void } = $props();

  const canEdit = $derived(allowed('proxy.update'));
  const canCustom = $derived(allowed('proxy.dns.manage') && allowed('proxy.certs.manage'));
  let customImage = $state('');
  let customBusy = $state(false);
  let info = $state<ProxyVersionInfo | null>(null);
  let settings = $state<ProxySettings | null>(null);
  let form = $state<ProxySettings>({ acme_email: '', acme_ca: '', trusted_proxies: '' });
  let pick = $state('');
  let switching = $state(false);
  let saving = $state(false);
  let upd = $state<ProxyImageUpdates | null>(null);
  let updBusy = $state(false);

  async function load() {
    const [v, s, u] = await Promise.all([
      api.proxy.version().catch(() => null),
      api.proxy.settings().catch(() => null),
      api.proxy.imageUpdates().catch(() => null)
    ]);
    info = v;
    settings = s;
    upd = u;
    if (s) form = { ...s };
    if (v && !pick) pick = v.current || v.default;
    if (v && !customBusy) customImage = v.custom_image ?? '';
  }
  $effect(() => {
    void load();
  });

  async function switchTo(version: string, rollback = false) {
    const ok = await confirm.ask({
      title: rollback ? m.proxy_caddy_rollback_title() : m.proxy_caddy_switch_title({ version }),
      message: m.proxy_caddy_switch_message({ version }),
      body: m.proxy_caddy_switch_body(),
      confirmLabel: rollback ? m.proxy_caddy_go_back() : m.proxy_caddy_switch()
    });
    if (!ok) return;
    switching = true;
    try {
      info = rollback
        ? await api.proxy.rollbackVersion()
        : await api.proxy.setVersion(version);
      toast.success(m.proxy_caddy_runs({ version: info.current }));
      upd = await api.proxy.imageUpdates().catch(() => upd);
      onchanged?.();
    } catch (e) {
      toast.error(m.proxy_caddy_switch_failed(), e instanceof ApiError ? e.message : undefined);
      await load();
    } finally {
      switching = false;
    }
  }

  async function setCustom(image: string) {
    const ok = await confirm.ask({
      title: image ? m.proxy_custom_set_title() : m.proxy_custom_clear_title(),
      message: image ? m.proxy_custom_set_message({ image }) : m.proxy_custom_clear_message(),
      body: m.proxy_caddy_switch_body(),
      confirmLabel: image ? m.proxy_custom_use() : m.proxy_custom_clear()
    });
    if (!ok) return;
    customBusy = true;
    try {
      info = await api.proxy.setCustomImage(image);
      customImage = info.custom_image ?? '';
      toast.success(image ? m.proxy_custom_set_done() : m.proxy_custom_cleared());
      upd = await api.proxy.imageUpdates().catch(() => upd);
      onchanged?.();
    } catch (e) {
      toast.error(m.proxy_caddy_switch_failed(), e instanceof ApiError ? e.message : undefined);
      await load();
    } finally {
      customBusy = false;
    }
  }

  const modeHints: Record<ProxyImageUpdateMode, () => string> = {
    automatic: m.proxy_imgupd_automatic_hint,
    notify: m.proxy_imgupd_notify_hint,
    pinned: m.proxy_imgupd_pinned_hint
  };
  const shortDigest = (d: string) => (d ? d.replace(/^sha256:/, '').slice(0, 12) : '');

  async function setMode(mode: ProxyImageUpdateMode) {
    if (!upd || mode === upd.mode) return;
    updBusy = true;
    try {
      upd = await api.proxy.setImageUpdateMode(mode);
      toast.success(m.proxy_imgupd_mode_saved());
    } catch (e) {
      toast.error(m.proxy_saving_failed(), e instanceof ApiError ? e.message : undefined);
    } finally {
      updBusy = false;
    }
  }

  async function checkNow() {
    updBusy = true;
    try {
      upd = await api.proxy.checkImageUpdates();
      if (upd.last_error) toast.error(m.proxy_imgupd_check_failed(), upd.last_error);
      else toast.success(m.proxy_imgupd_checked());
      info = await api.proxy.version().catch(() => info);
    } catch (e) {
      toast.error(m.proxy_imgupd_check_failed(), e instanceof ApiError ? e.message : undefined);
    } finally {
      updBusy = false;
    }
  }

  async function applyNow() {
    const a = upd?.available;
    if (!a) return;
    const ok = await confirm.ask({
      title: m.proxy_imgupd_apply_title({ version: a.version }),
      message: m.proxy_caddy_switch_message({ version: a.version }),
      body: m.proxy_imgupd_apply_body(),
      confirmLabel: m.proxy_imgupd_apply()
    });
    if (!ok) return;
    updBusy = true;
    try {
      upd = await api.proxy.applyImageUpdate(a.digest);
      toast.success(m.proxy_caddy_runs({ version: upd.current.version || a.version }));
      info = await api.proxy.version().catch(() => info);
      onchanged?.();
    } catch (e) {
      toast.error(m.proxy_caddy_switch_failed(), e instanceof ApiError ? e.message : undefined);
      await load();
    } finally {
      updBusy = false;
    }
  }

  async function saveSettings() {
    saving = true;
    try {
      settings = await api.proxy.updateSettings(form);
      form = { ...settings };
      toast.success(m.proxy_settings_saved());
    } catch (e) {
      toast.error(m.proxy_saving_failed(), e instanceof ApiError ? e.message : undefined);
    } finally {
      saving = false;
    }
  }
  const dirty = $derived(!!settings && (form.acme_email !== settings.acme_email || form.acme_ca !== settings.acme_ca || form.trusted_proxies !== settings.trusted_proxies));
</script>

<div class="cad">
  <div class="dm-form-sec">
    <div><h4>{m.proxy_caddy_version()}</h4><p>{m.proxy_caddy_version_hint()}</p></div>
    <div>
      {#if !info}
        <span class="dm-dim">{m.proxy_not_available()}</span>
      {:else if !info.managed}
        <span class="dm-mono">{info.image || m.proxy_custom_image()}</span>
        <span class="dm-sub">{info.read_only_reason ?? m.proxy_custom_image_hint()}</span>
      {:else}
        <span>{m.proxy_caddy_running()} <b class="dm-mono">{info.current || '—'}</b>{#if info.default && info.current !== info.default} · {m.proxy_caddy_recommended()} <b class="dm-mono">{info.default}</b>{/if}</span>
        {#if canEdit}
          <div class="row">
            <select class="dm-input" bind:value={pick} disabled={switching || !running} aria-label={m.proxy_caddy_version()}>
              {#each info.available as v (v.version)}<option value={v.version}>{v.version}{v.version === info.default ? ` (${m.proxy_caddy_recommended()})` : ''}</option>{/each}
            </select>
            <button type="button" class="dm-btn" disabled={switching || !running || pick === info.current} onclick={() => switchTo(pick)}>{m.proxy_caddy_switch()}</button>
            {#if info.previous}
              <button type="button" class="dm-btn dm-btn-ghost" disabled={switching || !running} onclick={() => switchTo(info!.previous!, true)}>{m.proxy_caddy_back_to({ version: info.previous })}</button>
            {/if}
          </div>
          {#if !running}<span class="dm-sub">{m.proxy_caddy_start_to_switch()}</span>{/if}
          {#if upd && upd.mode !== 'pinned'}<span class="dm-sub">{m.proxy_imgupd_manual_pins()}</span>{/if}
        {/if}
      {/if}
    </div>
  </div>

  {#if info && (canCustom || info.custom_image || info.custom_from_env)}
    <div class="dm-form-sec">
      <div><h4>{m.proxy_custom_title()}</h4><p>{m.proxy_custom_hint()}</p></div>
      <div>
        {#if info.custom_from_env}
          <span class="dm-sub">{m.proxy_custom_from_env()}</span>
        {:else if canCustom}
          <div class="row">
            <input class="dm-input dm-mono img" bind:value={customImage} placeholder="registry.example.com/caddy-dns:2.11.9" autocomplete="off" spellcheck="false" aria-label={m.proxy_custom_title()} />
            <button type="button" class="dm-btn" disabled={customBusy || !customImage.trim() || customImage.trim() === info.custom_image} onclick={() => setCustom(customImage.trim())}>{m.proxy_custom_use()}</button>
            {#if info.custom_image}
              <button type="button" class="dm-btn dm-btn-ghost" disabled={customBusy} onclick={() => setCustom('')}>{m.proxy_custom_clear()}</button>
            {/if}
          </div>
        {:else}
          <span class="dm-mono">{info.custom_image}</span>
        {/if}
      </div>
    </div>
  {/if}

  {#if upd}
    <div class="dm-form-sec">
      <div><h4>{m.proxy_imgupd_title()}</h4><p>{m.proxy_imgupd_hint({ track: upd.track })}</p></div>
      <div class="upd">
        {#if !upd.managed}
          <span class="dm-sub">{m.proxy_imgupd_custom()}</span>
        {:else}
          <div class="row">
            <select class="dm-input" value={upd.mode} disabled={!canEdit || updBusy} aria-label={m.proxy_imgupd_mode()}
              onchange={(e) => setMode((e.currentTarget as HTMLSelectElement).value as ProxyImageUpdateMode)}>
              <option value="automatic">{m.proxy_imgupd_automatic()}</option>
              <option value="notify">{m.proxy_imgupd_notify()}</option>
              <option value="pinned">{m.proxy_imgupd_pinned()}</option>
            </select>
            {#if canEdit}
              <button type="button" class="dm-btn" disabled={updBusy} onclick={checkNow}>{m.proxy_imgupd_check()}</button>
            {/if}
          </div>
          <span class="dm-sub">{modeHints[upd.mode]()}</span>
          <dl class="kv">
            <dt>{m.proxy_imgupd_current()}</dt>
            <dd><span class="dm-mono">{upd.current.version || '—'}</span>{#if upd.current.digest} <span class="dm-mono dm-dim" title={upd.current.digest}>{shortDigest(upd.current.digest)}</span>{/if} <span class="dm-dim">· {upd.image === 'dockmesh' ? m.proxy_imgupd_image_dockmesh() : m.proxy_imgupd_image_official()} · {upd.track} · {upd.channel}</span></dd>
            <dt>{m.proxy_imgupd_available()}</dt>
            <dd>
              {#if upd.available}
                <span class="dm-mono">{upd.available.version}</span> <span class="dm-mono dm-dim" title={upd.available.digest}>{shortDigest(upd.available.digest)}</span>
                {#if upd.available.security}<span class="dm-badge dm-badge-warning">{m.proxy_imgupd_security()}</span>{/if}
                <span class="dm-dim">· {upd.available.rollout_reached ? m.proxy_imgupd_rollout_reached({ percent: upd.available.rollout_percent }) : m.proxy_imgupd_rollout_waiting({ percent: upd.available.rollout_percent })}</span>
                {#if canEdit && upd.mode !== 'pinned'}
                  <button type="button" class="dm-btn dm-btn-primary sm" disabled={updBusy || !running} onclick={applyNow}>{m.proxy_imgupd_apply()}</button>
                {/if}
              {:else}
                <span class="dm-dim">{m.proxy_imgupd_up_to_date()}</span>
              {/if}
            </dd>
            <dt>{m.proxy_imgupd_manifest()}</dt>
            <dd>
              {#if upd.manifest}
                <span title={fmtDateTime(upd.manifest.verified_at)}>{m.proxy_imgupd_verified({ ago: fmtAgo(upd.manifest.verified_at) })}</span>
                <span class="dm-dim">· {m.proxy_imgupd_expires({ date: fmtDateTime(upd.manifest.expires_at) })} · {m.proxy_imgupd_serial({ serial: String(upd.manifest.serial) })}</span>
              {:else}
                <span class="dm-dim">{m.proxy_imgupd_no_manifest()}</span>
              {/if}
              {#if upd.last_check}<span class="dm-dim"> · {m.proxy_imgupd_last_check({ ago: fmtAgo(upd.last_check) })}</span>{/if}
            </dd>
            {#if upd.last_error}
              <dt>{m.proxy_imgupd_last_error()}</dt>
              <dd class="err">{upd.last_error}</dd>
            {/if}
            {#if upd.skipped.length}
              <dt>{m.proxy_imgupd_skipped()}</dt>
              <dd>
                <ul class="skipped">
                  {#each upd.skipped as s (s.digest)}
                    <li><span class="dm-mono">{s.version}</span> <span class="dm-mono dm-dim" title={s.digest}>{shortDigest(s.digest)}</span> <span class="dm-dim">· {s.reason} · {fmtAgo(s.at)}</span></li>
                  {/each}
                </ul>
              </dd>
            {/if}
          </dl>
        {/if}
      </div>
    </div>
  {/if}

  {#if settings}
    <div class="dm-form-sec">
      <div><h4>{m.proxy_cert_contact()}</h4><p>{m.proxy_cert_contact_hint()}</p></div>
      <div><input class="dm-input" type="email" bind:value={form.acme_email} disabled={!canEdit} placeholder="admin@example.org" /></div>
    </div>
    <div class="dm-form-sec">
      <div><h4>{m.proxy_cert_authority()}</h4><p>{m.proxy_cert_authority_hint()}</p></div>
      <div>
        <select class="dm-input" bind:value={form.acme_ca} disabled={!canEdit}>
          <option value="">Let's Encrypt</option>
          <option value="zerossl">ZeroSSL</option>
          <option value="letsencrypt_staging">{m.proxy_le_staging()}</option>
        </select>
      </div>
    </div>
    <div class="dm-form-sec">
      <div><h4>{m.proxy_trusted_proxies()}</h4><p>{m.proxy_trusted_proxies_hint()}</p></div>
      <div>
        <select class="dm-input" bind:value={form.trusted_proxies} disabled={!canEdit}>
          <option value="">{m.common_none()}</option>
          <option value="cloudflare">Cloudflare</option>
        </select>
      </div>
    </div>
    {#if canEdit}
      <div class="save"><button type="button" class="dm-btn dm-btn-primary" disabled={!dirty || saving} onclick={saveSettings}>{m.proxy_save_settings()}</button></div>
    {/if}
  {/if}
</div>

<style>
  .cad { display: flex; flex-direction: column; }
  .row { display: flex; gap: 8px; align-items: center; flex-wrap: wrap; }
  .img { flex: 1 1 28rem; max-width: 40rem; }
  .upd { display: flex; flex-direction: column; gap: 6px; }
  .kv { display: grid; grid-template-columns: max-content 1fr; gap: 4px 12px; margin: 4px 0 0; font-size: 13px; }
  .kv dt { opacity: 0.7; }
  .kv dd { margin: 0; display: flex; flex-wrap: wrap; gap: 4px; align-items: center; }
  .kv dd.err { color: var(--color-danger-500); }
  .skipped { margin: 0; padding: 0; list-style: none; }
  .sm { padding: 2px 8px; font-size: 12px; }
  .save { display: flex; justify-content: flex-end; padding-top: 12px; }
</style>
