<script lang="ts">
  import { m } from '$lib/paraglide/messages.js';
  import { api, ApiError, isFanOut } from '$lib/api';
  import { Modal, Stepper } from '$lib/components/ui';
  import { toast } from '$lib/stores/toast.svelte';
  import { operations, opRef } from '$lib/stores/operations.svelte';
  import { TLS_LABEL, TUNNEL_LABEL, TUNNEL_LABEL_KEY, TUNNEL_PORTS_LABEL_KEY, containerUpstream, labelPorts, swarmUpstream, upstreamLabel, type Site, type TLSMode } from './_site';
  import type { Cluster, HostInfo, ProxyCertificate, ProxyDNSProvider } from '$lib/api';
  import OptionsEditor from './_OptionsEditor.svelte';
  import { toForm, toPayload, changedGroups, parseFieldError, withTLSRefs, type OptionsForm } from './_options';
  import { isWildcardHost } from './_dns';
  import { sortForHost } from './_certs';

  // New site as three short questions (name, where it goes, certificate)
  // and an optional fourth with the advanced options; editing an existing
  // site is one form for its destination and HTTPS.
  let {
    open = $bindable(false),
    editing = null,
    onsaved
  }: { open: boolean; editing?: Site | null; onsaved?: () => void } = $props();

  interface Target {
    container: string;
    stack: string;
    ports: number[];
  }

  let step = $state(0);
  let host = $state('');
  let kind = $state<'container' | 'agent' | 'swarm' | 'address'>('container');
  let container = $state('');
  let port = $state('');
  let address = $state('');
  let tls = $state<TLSMode>('auto');
  let saving = $state(false);
  let error = $state('');
  let targets = $state<Target[]>([]);
  let options = $state<OptionsForm>(toForm(null));
  let fieldErrors = $state<Record<string, string>>({});
  let agentHosts = $state<HostInfo[]>([]);
  let agentHost = $state('');
  let agentTargets = $state<Target[]>([]);
  let agentUnlabelled = $state(0);
  let agentLoading = $state(false);
  let clusterList = $state<Cluster[]>([]);
  let cluster = $state('');
  let service = $state('');
  let swarmServices = $state<Array<{ name: string; stack?: string; ports: number[] }>>([]);
  let swarmLoading = $state(false);
  let dnsProviders = $state<ProxyDNSProvider[]>([]);
  let dnsProvider = $state(0);
  let certs = $state<ProxyCertificate[]>([]);
  let certId = $state(0);

  const STEPS = [m.common_name(), m.proxy_sm_step_destination(), m.proxy_sm_certificate(), m.proxy_sm_advanced()];
  const ADVANCED = 3;

  $effect(() => {
    if (!open) return;
    error = '';
    saving = false;
    fieldErrors = {};
    options = toForm(null);
    if (editing) {
      host = editing.host;
      tls = editing.tls_mode;
      dnsProvider = editing.options?.https?.dns_provider ?? 0;
      certId = editing.options?.https?.certificate ?? 0;
      if (editing.swarm_target) {
        kind = 'swarm';
        cluster = editing.swarm_target.cluster_id;
        service = editing.swarm_target.service;
        port = String(editing.swarm_target.port);
        address = '';
      } else if (editing.target) {
        kind = 'agent';
        agentHost = editing.target.host_id;
        container = editing.target.container;
        port = String(editing.target.port);
        address = '';
      } else {
        kind = 'address';
        address = editing.upstream;
      }
    } else {
      step = 0;
      host = '';
      address = '';
      container = '';
      port = '';
      kind = 'container';
      tls = 'auto';
      dnsProvider = 0;
      certId = 0;
      agentHost = '';
      cluster = '';
      service = '';
    }
    void loadTargets();
    void loadAgentHosts();
    void loadClusters();
    void loadDNSProviders();
    void loadCerts();
  });

  async function loadDNSProviders() {
    try {
      dnsProviders = (await api.proxy.dnsProviders()).providers;
    } catch {
      dnsProviders = [];
    }
    if (!dnsProvider && dnsProviders.length === 1) dnsProvider = dnsProviders[0].id;
  }

  async function loadCerts() {
    try {
      certs = (await api.proxy.certificates()).certificates;
    } catch {
      certs = [];
    }
  }

  // The www redirect needs the www name on the same certificate; editing
  // keeps the stored options, creating uses the advanced form.
  const www = $derived(editing ? !!editing.options?.routing?.www_redirect : options.routing.wwwRedirect);
  const certChoices = $derived(sortForHost(certs, host, www));
  $effect(() => {
    if (open && tls === 'own' && !certId) {
      const fit = certChoices.filter((c) => c.covers);
      if (fit.length === 1) certId = fit[0].cert.id;
    }
  });
  const tlsShown = $derived.by(() => {
    if (tls === 'own') {
      const c = certs.find((x) => x.id === certId);
      if (c) return `${TLS_LABEL.own} (${c.name})`;
    }
    if (tls === 'dns') {
      const p = dnsProviders.find((x) => x.id === dnsProvider);
      if (p) return `${TLS_LABEL.dns} (${p.name})`;
    }
    return TLS_LABEL[tls];
  });

  async function loadAgentHosts() {
    try {
      agentHosts = (await api.hosts.list()).filter((h) => h.kind === 'agent' && h.status === 'online');
    } catch {
      agentHosts = [];
    }
    if (!agentHost && agentHosts.length) agentHost = agentHosts[0].id;
  }

  // The agent only connects to containers that carry the tunnel label
  // themselves, on a TCP port they expose or list in the ports label;
  // others are counted, not listed.
  async function loadAgentTargets(hostId: string) {
    agentLoading = true;
    try {
      const res = await api.containers.list(false, hostId);
      const items: any[] = isFanOut(res) ? (res.items as any[]) : (res as any[]);
      const out: Target[] = [];
      let unlabelled = 0;
      for (const c of items) {
        const name = (c.Names?.[0] ?? '').replace(/^\//, '');
        if (!name) continue;
        if (c.Labels?.[TUNNEL_LABEL_KEY] !== 'true') {
          unlabelled++;
          continue;
        }
        const exposed = (c.Ports ?? []).filter((p: any) => p?.Type === 'tcp').map((p: any) => Number(p?.PrivatePort));
        const ports = [...new Set([...exposed, ...labelPorts(c.Labels?.[TUNNEL_PORTS_LABEL_KEY])].filter((n: number) => n > 0))] as number[];
        out.push({ container: name, stack: c.Labels?.['com.docker.compose.project'] ?? '', ports: ports.sort((a, b) => a - b) });
      }
      agentTargets = out.sort((a, b) => (a.stack || '~').localeCompare(b.stack || '~') || a.container.localeCompare(b.container));
      agentUnlabelled = unlabelled;
    } catch {
      agentTargets = [];
      agentUnlabelled = 0;
    } finally {
      agentLoading = false;
    }
  }

  $effect(() => {
    if (open && kind === 'agent' && agentHost) void loadAgentTargets(agentHost);
  });

  // Caddy runs on the server's host network, so it reaches a container
  // through a port published on the server, not by container name.
  async function loadTargets() {
    try {
      const res = await api.containers.list(false, 'local');
      const items: any[] = isFanOut(res) ? (res.items as any[]) : (res as any[]);
      const out: Target[] = [];
      for (const c of items) {
        const name = (c.Names?.[0] ?? '').replace(/^\//, '');
        if (!name) continue;
        const ports = [...new Set((c.Ports ?? []).map((p: any) => Number(p?.PublicPort)).filter((n: number) => n > 0))] as number[];
        if (!ports.length) continue;
        out.push({ container: name, stack: c.Labels?.['com.docker.compose.project'] ?? '', ports: ports.sort((a, b) => a - b) });
      }
      targets = out.sort((a, b) => (a.stack || '~').localeCompare(b.stack || '~') || a.container.localeCompare(b.container));
      if (!targets.length) kind = 'address';
    } catch {
      targets = [];
      kind = 'address';
    }
  }

  async function loadClusters() {
    try {
      clusterList = await api.clusters.list();
    } catch {
      clusterList = [];
    }
    if (!cluster && clusterList.length === 1) cluster = clusterList[0].id;
  }

  async function loadSwarmServices(id: string) {
    swarmLoading = true;
    try {
      swarmServices = (await api.proxy.swarmServices(id)).services;
    } catch {
      swarmServices = [];
    } finally {
      swarmLoading = false;
    }
  }
  $effect(() => {
    if (open && kind === 'swarm' && cluster) void loadSwarmServices(cluster);
  });

  const picked = $derived(
    kind === 'swarm'
      ? swarmServices.find((s) => s.name === service)
      : (kind === 'agent' ? agentTargets : targets).find((t) => t.container === container)
  );
  $effect(() => {
    if (picked && picked.ports.length && !picked.ports.map(String).includes(port)) port = String(picked.ports[0]);
  });
  const upstream = $derived.by(() => {
    if (kind === 'container') return container && port ? `localhost:${port}` : '';
    if (kind === 'agent') return agentHost && container && port ? containerUpstream({ host_id: agentHost, container, port: Number(port) }) : '';
    if (kind === 'swarm') return cluster && service && port ? swarmUpstream({ cluster_id: cluster, service, port: Number(port) }) : '';
    return address.trim();
  });
  const agentName = $derived(agentHosts.find((h) => h.id === agentHost)?.name ?? agentHost);
  const clusterName = $derived(clusterList.find((c) => c.id === cluster)?.name);
  const shown = $derived.by(() => {
    if (kind === 'agent' && container && port) return upstreamLabel({ upstream, target: { host_id: agentHost, container, port: Number(port) } }, agentName);
    if (kind === 'swarm' && cluster && service && port) return upstreamLabel({ upstream, swarm_target: { cluster_id: cluster, service, port: Number(port) } }, undefined, clusterName);
    return upstream;
  });

  const HOST_RE = /^(\*\.)?([a-z0-9]([a-z0-9-]*[a-z0-9])?\.)*[a-z0-9]([a-z0-9-]*[a-z0-9])?$/i;
  const UPSTREAM_RE = /^(\[[0-9a-f:.]+\]|[a-z0-9.-]+):\d{1,5}$/i;
  const CONTAINER_RE = /^container:[a-z0-9][a-z0-9_.-]*\/[a-z0-9][a-z0-9_.-]*:\d{1,5}$/i;
  const SWARM_RE = /^swarm:[a-z0-9]{1,64}\/[a-z0-9][a-z0-9_.-]*:\d{1,5}$/i;
  const valid = (u: string) => (kind === 'agent' ? CONTAINER_RE : kind === 'swarm' ? SWARM_RE : UPSTREAM_RE).test(u);
  const pickError = () => (kind === 'swarm' ? m.proxy_sm_err_swarm() : m.proxy_sm_err_container());

  function next() {
    error = '';
    if (step === 0) {
      const h = host.trim().toLowerCase();
      if (!h || !HOST_RE.test(h)) {
        error = m.proxy_sm_err_host();
        return;
      }
      host = h;
    }
    if (step === 1 && !valid(upstream)) {
      error = kind === 'address' ? m.proxy_sm_err_address() : pickError();
      return;
    }
    if (step === 2 && tls === 'dns' && !dnsProvider) {
      error = m.proxy_sm_err_dns_provider();
      return;
    }
    if (step === 2 && tls === 'own' && !certChoices.some((c) => c.covers && c.cert.id === certId)) {
      error = m.proxy_sm_err_own_cert({ host });
      return;
    }
    step++;
  }

  async function save() {
    error = '';
    fieldErrors = {};
    if (editing && !valid(upstream)) {
      error = kind === 'address' ? m.proxy_sm_err_address_edit() : pickError();
      return;
    }
    if (tls === 'dns' && !dnsProvider) {
      error = m.proxy_sm_err_dns_provider();
      return;
    }
    if (tls === 'own' && !certChoices.some((c) => c.covers && c.cert.id === certId)) {
      error = m.proxy_sm_err_own_cert({ host });
      return;
    }
    saving = true;
    try {
      if (editing) {
        // Options left out keep the stored ones, which still carry the old
        // provider or certificate; send them whenever dns or own is or was
        // the mode.
        const refs = (t: TLSMode) => t === 'dns' || t === 'own';
        const opts = refs(tls) || refs(editing.tls_mode) ? withTLSRefs(toPayload(toForm(editing.options)), tls, { dns_provider: dnsProvider, certificate: certId }) : undefined;
        await api.proxy.updateRoute(editing.id, upstream, tls, undefined, opts);
        toast.success(m.proxy_site_updated(), editing.host);
      } else {
        const since = Date.now();
        const custom = changedGroups(options, toForm(null)).length > 0;
        await api.proxy.createRoute(host, upstream, tls, withTLSRefs(custom ? toPayload(options) : undefined, tls, { dns_provider: dnsProvider, certificate: certId }));
        const op = await operations.find(opRef.proxySite(host), 'proxy.site', since);
        if (op) await operations.open(op.id);
        else toast.success(m.proxy_site_created(), host);
      }
      open = false;
      onsaved?.();
    } catch (e) {
      error = e instanceof ApiError ? e.message : m.proxy_saving_failed();
      const fe = parseFieldError(error);
      if (fe && (fe.field === 'https.certificate' || fe.field === 'https.dns_provider')) {
        error = fe.message;
        if (!editing) step = 2;
      } else if (fe && !editing) {
        fieldErrors = { [fe.field]: fe.message };
        error = m.proxy_sm_err_check_advanced();
        step = ADVANCED;
      }
    } finally {
      saving = false;
    }
  }

  const TLS_OPTS: Array<{ id: TLSMode; hint: string }> = [
    { id: 'auto', hint: m.proxy_sm_tls_auto_hint() },
    { id: 'internal', hint: m.proxy_sm_tls_internal_hint() },
    { id: 'dns', hint: m.proxy_sm_tls_dns_hint() },
    { id: 'own', hint: m.proxy_sm_tls_own_hint() },
    { id: 'none', hint: m.proxy_sm_tls_none_hint() }
  ];
</script>

<Modal bind:open title={editing ? m.proxy_sm_edit_title({ host: editing.host }) : m.proxy_new_site()} maxWidth={step === ADVANCED && !editing ? 'max-w-3xl' : 'max-w-xl'}>
  {#if !editing}
    <Stepper steps={STEPS} current={step} />
  {/if}

  <div class="ns">
    {#if editing || step === 1}
      <div class="opts" role="radiogroup" aria-label={m.proxy_sm_where_aria({ host })}>
        <span class="lbl">{m.proxy_sm_where_before()} <b class="dm-mono">{host}</b> {m.proxy_sm_where_after()}</span>
        {#if !editing}
          <label class="opt" class:on={kind === 'container'}>
            <input type="radio" bind:group={kind} value="container" disabled={!targets.length} />
            <span><b>{m.proxy_sm_kind_container()}</b> <span class="dm-dim">{m.proxy_sm_kind_container_hint()}</span></span>
          </label>
        {/if}
        <label class="opt" class:on={kind === 'agent'}>
          <input type="radio" bind:group={kind} value="agent" disabled={!agentHosts.length && kind !== 'agent'} />
          <span><b>{m.proxy_sm_kind_agent()}</b> <span class="dm-dim">{m.proxy_sm_kind_agent_hint()}</span></span>
        </label>
        <label class="opt" class:on={kind === 'swarm'}>
          <input type="radio" bind:group={kind} value="swarm" disabled={!clusterList.length && kind !== 'swarm'} />
          <span><b>{m.proxy_sm_kind_swarm()}</b> <span class="dm-dim">{m.proxy_sm_kind_swarm_hint()}</span></span>
        </label>
        <label class="opt" class:on={kind === 'address'}>
          <input type="radio" bind:group={kind} value="address" />
          <span><b>{m.proxy_sm_kind_address()}</b> <span class="dm-dim">{m.proxy_sm_kind_address_hint()}</span></span>
        </label>
      </div>
      {#if kind === 'agent'}
        <div class="grid3">
          <div class="dm-field">
            <label for="ns-ah">{m.common_host()}</label>
            <select id="ns-ah" class="dm-input" bind:value={agentHost} onchange={() => { container = ''; port = ''; }}>
              {#if agentHost && !agentHosts.some((h) => h.id === agentHost)}<option value={agentHost}>{agentHost}</option>{/if}
              {#each agentHosts as h (h.id)}<option value={h.id}>{h.name}</option>{/each}
            </select>
          </div>
          <div class="dm-field">
            <label for="ns-act">{m.common_container()}</label>
            <select id="ns-act" class="dm-input" bind:value={container} disabled={agentLoading}>
              <option value="" disabled>{m.proxy_sm_pick_container()}</option>
              {#if container && !agentTargets.some((t) => t.container === container)}<option value={container}>{container}</option>{/if}
              {#each agentTargets as t (t.container)}
                <option value={t.container}>{t.container}{t.stack ? ` · ${t.stack}` : ''}</option>
              {/each}
            </select>
          </div>
          <div class="dm-field">
            <label for="ns-aport">{m.common_port()}</label>
            <input id="ns-aport" class="dm-input dm-mono" bind:value={port} inputmode="numeric" list="ns-aports" autocomplete="off" />
            <datalist id="ns-aports">{#each picked?.ports ?? [] as p (p)}<option value={String(p)}></option>{/each}</datalist>
          </div>
        </div>
        <span class="hint">{m.proxy_sm_agent_hint({ label: TUNNEL_LABEL })}{#if !agentLoading && agentUnlabelled > 0} {m.proxy_sm_agent_unlabelled({ n: agentUnlabelled })}{/if}</span>
      {:else if kind === 'swarm'}
        <div class="grid3">
          <div class="dm-field">
            <label for="ns-cl">{m.proxy_cluster()}</label>
            <select id="ns-cl" class="dm-input" bind:value={cluster} onchange={() => { service = ''; port = ''; }}>
              <option value="" disabled>{m.proxy_sm_pick_cluster()}</option>
              {#if cluster && !clusterList.some((c) => c.id === cluster)}<option value={cluster}>{cluster}</option>{/if}
              {#each clusterList as c (c.id)}<option value={c.id}>{c.name}</option>{/each}
            </select>
          </div>
          <div class="dm-field">
            <label for="ns-svc">{m.proxy_service()}</label>
            <select id="ns-svc" class="dm-input" bind:value={service} disabled={swarmLoading || !cluster}>
              <option value="" disabled>{m.proxy_sm_pick_service()}</option>
              {#if service && !swarmServices.some((x) => x.name === service)}<option value={service}>{service}</option>{/if}
              {#each swarmServices as x (x.name)}
                <option value={x.name}>{x.name}{x.stack ? ` · ${x.stack}` : ''}</option>
              {/each}
            </select>
          </div>
          <div class="dm-field">
            <label for="ns-sport">{m.common_port()}</label>
            <input id="ns-sport" class="dm-input dm-mono" bind:value={port} inputmode="numeric" list="ns-sports" autocomplete="off" />
            <datalist id="ns-sports">{#each picked?.ports ?? [] as p (p)}<option value={String(p)}></option>{/each}</datalist>
          </div>
        </div>
        {#if cluster && !swarmLoading && !swarmServices.length}<span class="hint">{m.proxy_sm_swarm_none()}</span>{/if}
        <span class="hint">{m.proxy_sm_swarm_hint({ label: TUNNEL_LABEL })}</span>
        <span class="hint">{m.proxy_sm_swarm_no_sticky()}</span>
      {:else if kind === 'container' && !editing}
        <div class="grid">
          <div class="dm-field">
            <label for="ns-ct">{m.common_container()}</label>
            <select id="ns-ct" class="dm-input" bind:value={container}>
              <option value="" disabled>{m.proxy_sm_pick_container()}</option>
              {#each targets as t (t.container)}
                <option value={t.container}>{t.container}{t.stack ? ` · ${t.stack}` : ''}</option>
              {/each}
            </select>
          </div>
          <div class="dm-field">
            <label for="ns-port">{m.proxy_sm_published_port()}</label>
            <select id="ns-port" class="dm-input" bind:value={port} disabled={!picked}>
              {#each picked?.ports ?? [] as p (p)}<option value={String(p)}>{p}</option>{/each}
            </select>
          </div>
        </div>
      {:else}
        <div class="dm-field">
          <label for="ns-addr">{m.proxy_sm_goes_to()}</label>
          <input id="ns-addr" class="dm-input dm-mono" bind:value={address} placeholder={m.proxy_sm_goes_to_ph()} autocomplete="off" list="ns-targets" />
          <datalist id="ns-targets">
            {#each targets as t (t.container)}{#each t.ports as p (p)}<option value="localhost:{p}">{t.container}</option>{/each}{/each}
          </datalist>
          <span class="hint">{m.proxy_sm_goes_to_hint()}</span>
        </div>
      {/if}
    {/if}

    {#if !editing && step === 0}
      <div class="dm-field">
        <label for="ns-host">{m.common_name()}</label>
        <input id="ns-host" class="dm-input dm-mono" bind:value={host} placeholder="photos.example.org" autocomplete="off"
          onkeydown={(e) => { if (e.key === 'Enter') { e.preventDefault(); next(); } }} />
        <span class="hint">{m.proxy_sm_host_hint()}</span>
      </div>
    {/if}

    {#if editing || step === 2}
      <div class="opts" role="radiogroup" aria-label={m.proxy_sm_certificate()}>
        <span class="lbl">{m.proxy_sm_certificate()}</span>
        {#each TLS_OPTS as o (o.id)}
          <label class="opt" class:on={tls === o.id}>
            <input type="radio" bind:group={tls} value={o.id} />
            <span><b>{TLS_LABEL[o.id]}</b> <span class="dm-dim">{o.hint}</span></span>
          </label>
        {/each}
      </div>
      {#if tls === 'dns'}
        {#if dnsProviders.length}
          <div class="dm-field">
            <label for="ns-dns">{m.proxy_sm_dns_provider()}</label>
            <select id="ns-dns" class="dm-input" bind:value={dnsProvider} required>
              <option value={0} disabled>{m.proxy_sm_dns_pick()}</option>
              {#each dnsProviders as p (p.id)}<option value={p.id}>{p.name}{p.zone ? ` · ${p.zone}` : ''}</option>{/each}
            </select>
          </div>
        {:else}
          <p class="warn" role="note">{m.proxy_sm_dns_none()} <a href="/proxy?tab=dns" onclick={() => (open = false)}>{m.proxy_sm_dns_none_link()}</a></p>
        {/if}
      {:else if tls === 'own'}
        {#if certs.length}
          <div class="dm-field">
            <label for="ns-cert">{m.proxy_sm_own_cert()}</label>
            <select id="ns-cert" class="dm-input" bind:value={certId} required>
              <option value={0} disabled>{m.proxy_sm_own_pick()}</option>
              {#each certChoices as c (c.cert.id)}
                <option value={c.cert.id} disabled={!c.covers}>{c.cert.name} · {c.cert.domains.join(', ')}{c.covers ? '' : ` ${m.proxy_sm_own_not_covering({ host: www ? `${host}, www.${host}` : host })}`}</option>
              {/each}
            </select>
          </div>
        {:else}
          <p class="warn" role="note">{m.proxy_sm_own_none()} <a href="/proxy?tab=certificates" onclick={() => (open = false)}>{m.proxy_sm_own_none_link()}</a></p>
        {/if}
      {:else if isWildcardHost(host)}
        <p class="warn" role="note">{m.proxy_sm_wildcard_hint()}</p>
      {/if}
      {#if !editing}
        <p class="result"><b class="dm-mono">{host}</b> → <span class="dm-mono">{shown}</span> {m.proxy_sm_result({ tls: tlsShown })}</p>
      {/if}
    {/if}

    {#if !editing && step === ADVANCED}
      <p class="result">{m.proxy_sm_advanced_hint()}</p>
      <OptionsEditor bind:form={options} {tls} {host} errors={fieldErrors} collapsible />
    {/if}

    {#if error}<p class="err" role="alert">{error}</p>{/if}
  </div>

  {#snippet footer()}
    {#if editing}
      <button type="button" class="dm-btn" onclick={() => (open = false)}>{m.common_cancel()}</button>
      <button type="button" class="dm-btn dm-btn-primary" disabled={saving} onclick={save}>{m.common_save()}</button>
    {:else}
      {#if step > 0}<button type="button" class="dm-btn" onclick={() => { error = ''; step--; }}>{m.common_back()}</button>
      {:else}<button type="button" class="dm-btn" onclick={() => (open = false)}>{m.common_cancel()}</button>{/if}
      {#if step < 2}<button type="button" class="dm-btn dm-btn-primary" onclick={next}>{m.common_next()}</button>
      {:else}
        {#if step === 2}<button type="button" class="dm-btn" onclick={next}>{m.proxy_sm_advanced()}</button>{/if}
        <button type="button" class="dm-btn dm-btn-primary" disabled={saving} onclick={save}>{m.proxy_sm_create()}</button>
      {/if}
    {/if}
  {/snippet}
</Modal>

<style>
  .ns { display: flex; flex-direction: column; gap: 14px; margin-top: 14px; }
  .grid { display: grid; grid-template-columns: minmax(0, 1fr) 110px; gap: 10px; }
  .grid3 { display: grid; grid-template-columns: minmax(0, 1fr) minmax(0, 1.4fr) 90px; gap: 10px; }
  .hint { font-size: var(--fs-xs); color: var(--subtle); }
  .lbl { font-size: 12px; color: var(--muted); font-weight: 500; }
  .opts { display: flex; flex-direction: column; gap: 6px; }
  .opt { display: flex; align-items: center; gap: 10px; min-height: 40px; padding: 0 12px; border: 1px solid var(--border); border-radius: var(--r); cursor: pointer; }
  .opt.on { border-color: var(--accent); background: var(--accent-soft); }
  .opt span { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  .result { margin: 0; font-size: var(--fs-sm); color: var(--muted); }
  .err { margin: 0; color: var(--bad); font-size: var(--fs-sm); }
  .warn { margin: 0; color: var(--warn); font-size: var(--fs-sm); }
</style>
