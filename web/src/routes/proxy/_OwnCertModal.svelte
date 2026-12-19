<script lang="ts">
  import { m } from '$lib/paraglide/messages.js';
  import { api, ApiError, type ProxyCertificate } from '$lib/api';
  import { fmtDate } from '$lib/i18n';
  import { Modal } from '$lib/components/ui';
  import { toast } from '$lib/stores/toast.svelte';
  import { certFormError, toCertForm, toCertInput, type CertForm, type CertFormError } from './_certs';

  let {
    open = $bindable(false),
    editing = null,
    first = false,
    onsaved
  }: { open: boolean; editing?: ProxyCertificate | null; first?: boolean; onsaved?: () => void } = $props();

  let form = $state<CertForm>(toCertForm(null));
  let replacingKey = $state(false);
  let saving = $state(false);
  let error = $state('');
  let certFile = $state<HTMLInputElement>();
  let keyFile = $state<HTMLInputElement>();

  // The key is dropped from memory when the dialog closes, not only on the
  // next open.
  $effect(() => {
    if (!open) {
      form = toCertForm(null);
      return;
    }
    form = toCertForm(editing);
    replacingKey = false;
    error = '';
    saving = false;
  });

  const keySet = $derived(
    editing?.key_changed_at
      ? m.proxy_dns_secret_set({ name: editing.key_changed_by || '—', date: fmtDate(editing.key_changed_at) })
      : m.proxy_dns_secret_set_short()
  );

  const ERRORS: Record<Exclude<CertFormError, ''>, () => string> = {
    name: m.proxy_dns_err_name,
    certificate: m.proxy_oc_err_cert,
    key: m.proxy_oc_err_key,
    key_without_cert: m.proxy_oc_err_key_without_cert
  };

  async function load(e: Event, field: 'certificate' | 'privateKey') {
    const input = e.currentTarget as HTMLInputElement;
    const file = input.files?.[0];
    input.value = '';
    if (!file) return;
    try {
      form[field] = await file.text();
    } catch {
      toast.error(m.proxy_oc_file_failed(), file.name);
    }
  }

  async function save() {
    const fe = certFormError(form, !!editing);
    error = fe ? ERRORS[fe]() : '';
    if (error) return;
    saving = true;
    try {
      const input = toCertInput(form);
      if (editing) await api.proxy.updateCertificate(editing.id, input);
      else await api.proxy.createCertificate(input);
      toast.success(editing ? m.proxy_oc_saved() : m.proxy_oc_created(), input.name);
      open = false;
      onsaved?.();
    } catch (e) {
      error = e instanceof ApiError ? e.message : m.proxy_saving_failed();
    } finally {
      saving = false;
    }
  }
</script>

<Modal bind:open title={editing ? m.proxy_oc_edit_title({ name: editing.name }) : m.proxy_oc_upload()} maxWidth="max-w-2xl">
  <div class="oc">
    {#if first && !editing}<p class="note" role="note">{m.proxy_oc_first_hint()}</p>{/if}

    <div class="dm-field">
      <label for="oc-name">{m.common_name()}</label>
      <input id="oc-name" class="dm-input" bind:value={form.name} maxlength="64" autocomplete="off" placeholder={m.proxy_oc_name_ph()} />
    </div>

    <div class="dm-field">
      <div class="lbl-row">
        <label for="oc-cert">{m.proxy_oc_certificate()}</label>
        <button type="button" class="dm-btn dm-btn-ghost dm-btn-sm" onclick={() => certFile?.click()}>{m.proxy_oc_load_file()}</button>
        <input bind:this={certFile} type="file" accept=".pem,.crt,.cer" hidden onchange={(e) => load(e, 'certificate')} />
      </div>
      {#if editing}
        <span class="hint">{m.proxy_oc_current({ domains: editing.domains.join(', '), date: fmtDate(editing.not_after) })}</span>
      {/if}
      <textarea id="oc-cert" class="dm-input dm-mono pem" rows="7" bind:value={form.certificate} autocomplete="off" spellcheck="false"
        placeholder="-----BEGIN CERTIFICATE-----"></textarea>
      <span class="hint">{editing ? m.proxy_oc_cert_keep_hint() : m.proxy_oc_cert_hint()}</span>
    </div>

    <div class="dm-field">
      <div class="lbl-row">
        <label for="oc-key">{m.proxy_oc_key()}</label>
        {#if !editing || replacingKey}
          <button type="button" class="dm-btn dm-btn-ghost dm-btn-sm" onclick={() => keyFile?.click()}>{m.proxy_oc_load_file()}</button>
          <input bind:this={keyFile} type="file" accept=".pem,.key" hidden onchange={(e) => load(e, 'privateKey')} />
        {/if}
      </div>
      {#if editing && !replacingKey}
        <div class="set">
          <span class="dm-dim">{keySet}</span>
          <button id="oc-key" type="button" class="dm-btn dm-btn-sm" onclick={() => (replacingKey = true)}>{m.proxy_dns_replace()}</button>
        </div>
      {:else}
        <textarea id="oc-key" class="dm-input dm-mono pem" rows="5" bind:value={form.privateKey} autocomplete="off" spellcheck="false"
          placeholder="-----BEGIN PRIVATE KEY-----"></textarea>
        {#if editing}
          <button type="button" class="dm-btn dm-btn-ghost dm-btn-sm keep" onclick={() => { replacingKey = false; form.privateKey = ''; }}>{m.proxy_dns_keep()}</button>
        {/if}
        <span class="hint">{m.proxy_oc_key_hint()}</span>
      {/if}
    </div>

    {#if error}<p class="err" role="alert">{error}</p>{/if}
  </div>

  {#snippet footer()}
    <button type="button" class="dm-btn" onclick={() => (open = false)}>{m.common_cancel()}</button>
    <button type="button" class="dm-btn dm-btn-primary" disabled={saving} onclick={save}>{editing ? m.common_save() : m.proxy_oc_upload_btn()}</button>
  {/snippet}
</Modal>

<style>
  .oc { display: flex; flex-direction: column; gap: 14px; margin-top: 4px; }
  .lbl-row { display: flex; align-items: center; justify-content: space-between; gap: 8px; }
  .hint { font-size: var(--fs-xs); color: var(--subtle); }
  .note { margin: 0; padding: 8px 12px; font-size: var(--fs-sm); border: 1px solid color-mix(in srgb, var(--warn) 45%, transparent); background: color-mix(in srgb, var(--warn) 8%, transparent); border-radius: var(--r); }
  .set { display: flex; align-items: center; gap: 10px; min-height: 32px; }
  .set span { flex: 1; min-width: 0; font-size: var(--fs-sm); }
  .keep { align-self: flex-start; }
  .pem { font-size: 12px; resize: vertical; }
  .err { margin: 0; color: var(--bad); font-size: var(--fs-sm); white-space: pre-wrap; }
</style>
