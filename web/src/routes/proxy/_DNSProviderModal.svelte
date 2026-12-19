<script lang="ts">
  import { m } from '$lib/paraglide/messages.js';
  import { api, ApiError, type ProxyDNSProvider, type ProxyDNSProviderKind, type ProxyDNSTestResult } from '$lib/api';
  import { fmtDate } from '$lib/i18n';
  import { Modal } from '$lib/components/ui';
  import { toast } from '$lib/stores/toast.svelte';
  import { formFields, formMethod, markedOptional, toDNSForm, toDNSInput, type DNSForm } from './_dns';

  let {
    open = $bindable(false),
    editing = null,
    kinds,
    first = false,
    onsaved
  }: { open: boolean; editing?: ProxyDNSProvider | null; kinds: ProxyDNSProviderKind[]; first?: boolean; onsaved?: () => void } = $props();

  let form = $state<DNSForm>(toDNSForm(null, ''));
  let replacing = $state<Record<string, boolean>>({});
  let saving = $state(false);
  let testing = $state(false);
  let error = $state('');
  let result = $state<ProxyDNSTestResult | null>(null);

  $effect(() => {
    if (!open) return;
    form = toDNSForm(editing, kinds[0]?.key ?? '');
    replacing = {};
    error = '';
    result = null;
    saving = false;
  });

  const kind = $derived(kinds.find((k) => k.key === form.provider));
  const fields = $derived(formFields(form, kind));
  const method = $derived(kind?.methods?.find((x) => x.key === formMethod(form, kind)));
  const tokenHelp = $derived(method?.token_help || kind?.token_help);
  // A stored secret counts only while the provider keeps its sign-in method.
  const stored = (key: string) =>
    !!editing?.secrets_set.includes(key) && (!method || !editing?.method || editing.method === method.key);
  const changedBy = $derived(
    editing?.secret_changed_at
      ? m.proxy_dns_secret_set({ name: editing.secret_changed_by || '—', date: fmtDate(editing.secret_changed_at) })
      : m.proxy_dns_secret_set_short()
  );

  function validate(): string {
    if (!form.name.trim()) return m.proxy_dns_err_name();
    for (const fd of fields) {
      if (!fd.required) continue;
      const v = fd.secret ? form.secrets[fd.key] ?? '' : form.config[fd.key] ?? '';
      if (!v.trim() && !(fd.secret && stored(fd.key))) return m.proxy_dns_err_required({ field: fd.label });
    }
    return '';
  }

  async function test() {
    error = '';
    result = null;
    testing = true;
    try {
      result = await api.proxy.testDNSProvider(toDNSInput(form, kind), editing?.id);
    } catch (e) {
      result = { ok: false, message: e instanceof ApiError ? e.message : m.proxy_dns_test_failed(), warnings: [] };
    } finally {
      testing = false;
    }
  }

  async function save() {
    error = validate();
    if (error) return;
    saving = true;
    try {
      const input = toDNSInput(form, kind);
      if (editing) await api.proxy.updateDNSProvider(editing.id, input);
      else await api.proxy.createDNSProvider(input);
      toast.success(editing ? m.proxy_dns_saved() : m.proxy_dns_created(), input.name);
      open = false;
      onsaved?.();
    } catch (e) {
      error = e instanceof ApiError ? e.message : m.proxy_saving_failed();
    } finally {
      saving = false;
    }
  }
</script>

<Modal bind:open title={editing ? m.proxy_dns_edit_title({ name: editing.name }) : m.proxy_dns_add()} maxWidth="max-w-2xl">
  <div class="dns">
    {#if first && !editing}<p class="note" role="note">{m.proxy_dns_first_hint()}</p>{/if}

    <div class="grid2">
      <div class="dm-field">
        <label for="dns-kind">{m.proxy_dns_col_provider()}</label>
        <select id="dns-kind" class="dm-input" bind:value={form.provider} disabled={!!editing} onchange={() => (result = null)}>
          {#each kinds as k (k.key)}<option value={k.key}>{k.label}</option>{/each}
        </select>
      </div>
      <div class="dm-field">
        <label for="dns-name">{m.common_name()}</label>
        <input id="dns-name" class="dm-input" bind:value={form.name} maxlength="64" autocomplete="off" placeholder={kind?.label ?? ''} />
      </div>
    </div>

    {#if kind?.methods?.length}
      <div class="dm-field">
        <label for="dns-method">{m.proxy_dns_method()}</label>
        <select id="dns-method" class="dm-input" value={formMethod(form, kind)} onchange={(e) => { form.method = e.currentTarget.value; result = null; }}>
          {#each kind.methods as x (x.key)}<option value={x.key}>{x.label}</option>{/each}
        </select>
      </div>
    {/if}

    {#if tokenHelp}
      <div class="tok" role="note"><b>{m.proxy_dns_token_hint()}</b> {tokenHelp}</div>
    {/if}

    {#each fields as fd (fd.key)}
      {@const id = `dns-f-${fd.key}`}
      <div class="dm-field">
        <label for={id}>{fd.label}{#if !fd.required && !markedOptional(fd.label)} <span class="dm-dim">({m.common_optional()})</span>{/if}</label>
        {#if fd.secret && stored(fd.key) && !replacing[fd.key]}
          <div class="set">
            <span class="dm-dim">{changedBy}</span>
            <button {id} type="button" class="dm-btn dm-btn-sm" onclick={() => (replacing = { ...replacing, [fd.key]: true })}>{m.proxy_dns_replace()}</button>
          </div>
        {:else if fd.secret}
          {#if fd.multiline}
            <textarea {id} class="dm-input dm-mono sec" rows="5" bind:value={form.secrets[fd.key]} autocomplete="off" spellcheck="false"></textarea>
          {:else}
            <input {id} class="dm-input dm-mono" type="password" bind:value={form.secrets[fd.key]} autocomplete="new-password" />
          {/if}
          {#if stored(fd.key)}
            <button type="button" class="dm-btn dm-btn-ghost dm-btn-sm keep" onclick={() => { replacing = { ...replacing, [fd.key]: false }; form.secrets[fd.key] = ''; }}>{m.proxy_dns_keep()}</button>
          {/if}
        {:else if fd.multiline}
          <textarea {id} class="dm-input dm-mono" rows="3" bind:value={form.config[fd.key]} autocomplete="off"></textarea>
        {:else}
          <input {id} class="dm-input dm-mono" bind:value={form.config[fd.key]} autocomplete="off" />
        {/if}
        {#if fd.help}<span class="hint">{fd.help}</span>{/if}
      </div>
    {/each}

    <div class="grid2">
      <div class="dm-field">
        <label for="dns-zone">{m.proxy_dns_col_zone()} <span class="dm-dim">({m.common_optional()})</span></label>
        <input id="dns-zone" class="dm-input dm-mono" bind:value={form.zone} placeholder="example.com" autocomplete="off" />
        <span class="hint">{m.proxy_dns_zone_hint()}</span>
      </div>
      <div class="dm-field">
        <label for="dns-exp">{m.proxy_dns_expiry()} <span class="dm-dim">({m.common_optional()})</span></label>
        <input id="dns-exp" class="dm-input" type="date" bind:value={form.expires} />
        <span class="hint">{m.proxy_dns_expiry_hint()}</span>
      </div>
      <div class="dm-field">
        <label for="dns-wc">{m.proxy_dns_wildcards()} <span class="dm-dim">({m.common_optional()})</span></label>
        <textarea id="dns-wc" class="dm-input dm-mono" rows="3" bind:value={form.wildcards} placeholder="*.example.com" autocomplete="off" spellcheck="false"></textarea>
        <span class="hint">{m.proxy_dns_wildcards_hint()}</span>
      </div>
      <div class="dm-field">
        <label for="dns-res">{m.proxy_dns_resolvers()} <span class="dm-dim">({m.common_optional()})</span></label>
        <textarea id="dns-res" class="dm-input dm-mono" rows="3" bind:value={form.resolvers} placeholder="1.1.1.1" autocomplete="off" spellcheck="false"></textarea>
        <span class="hint">{m.proxy_dns_resolvers_hint()}</span>
      </div>
    </div>

    {#if result}
      <div class="res" class:ok={result.ok} class:bad={!result.ok} role="status">
        <b>{result.ok ? m.proxy_dns_test_ok() : m.proxy_dns_test_failed()}</b>{#if result.message} {result.message}{/if}
        {#if result.warnings?.length}
          <ul class="warn">{#each result.warnings as w, i (i)}<li>{w}</li>{/each}</ul>
        {/if}
      </div>
    {/if}

    {#if error}<p class="err" role="alert">{error}</p>{/if}
  </div>

  {#snippet footer()}
    <button type="button" class="dm-btn" disabled={testing || !kind} onclick={test}>{testing ? m.proxy_dns_testing() : m.proxy_dns_test()}</button>
    <span class="dm-sp"></span>
    <button type="button" class="dm-btn" onclick={() => (open = false)}>{m.common_cancel()}</button>
    <button type="button" class="dm-btn dm-btn-primary" disabled={saving || !kind} onclick={save}>{m.common_save()}</button>
  {/snippet}
</Modal>

<style>
  .dns { display: flex; flex-direction: column; gap: 14px; margin-top: 4px; }
  .grid2 { display: grid; grid-template-columns: minmax(0, 1fr) minmax(0, 1fr); gap: 12px 14px; }
  .hint { font-size: var(--fs-xs); color: var(--subtle); }
  .note { margin: 0; padding: 8px 12px; font-size: var(--fs-sm); border: 1px solid color-mix(in srgb, var(--warn) 45%, transparent); background: color-mix(in srgb, var(--warn) 8%, transparent); border-radius: var(--r); }
  .tok { padding: 8px 12px; font-size: var(--fs-sm); border: 1px solid var(--accent); background: var(--accent-soft); border-radius: var(--r); }
  .set { display: flex; align-items: center; gap: 10px; min-height: 32px; }
  .set span { flex: 1; min-width: 0; font-size: var(--fs-sm); }
  .keep { align-self: flex-start; }
  .sec { font-size: 12px; }
  .res { padding: 8px 12px; font-size: var(--fs-sm); border-radius: var(--r); border: 1px solid; }
  .res.ok { border-color: color-mix(in srgb, var(--ok) 45%, transparent); background: color-mix(in srgb, var(--ok) 8%, transparent); }
  .res.ok b { color: var(--ok); }
  .res.bad { border-color: color-mix(in srgb, var(--bad) 45%, transparent); background: color-mix(in srgb, var(--bad) 8%, transparent); }
  .res.bad b { color: var(--bad); }
  .warn { margin: 6px 0 0; padding: 6px 10px 6px 26px; color: var(--fg); background: color-mix(in srgb, var(--warn) 12%, transparent); border-left: 3px solid var(--warn); border-radius: 2px; }
  .err { margin: 0; color: var(--bad); font-size: var(--fs-sm); }
</style>
