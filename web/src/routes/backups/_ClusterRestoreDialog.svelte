<script lang="ts">
  // Restore a run of a Swarm cluster job: per volume the copy (one per
  // node for node-local volumes) and the node it goes to. The server's
  // restore plan supplies the defaults, the services that keep a volume
  // busy and placement warnings; the restore sends exactly what is shown.
  import { untrack } from 'svelte';
  import { api, ApiError, type BackupRun, type BackupClusterRestorePlan, type BackupClusterVolumeChoice, type BackupRestoreReport } from '$lib/api';
  import { Button, Modal } from '$lib/components/ui';
  import { toast } from '$lib/stores/toast.svelte';
  import { copyWithToast } from '$lib/clipboard';
  import { operations, opRef } from '$lib/stores/operations.svelte';
  import { Undo2, ShieldCheck, ShieldAlert, Copy } from 'lucide-svelte';
  import { m } from '$lib/paraglide/messages.js';

  interface Props {
    run: BackupRun | null;
    preset?: 'in-place' | 'alongside';
    onclose: () => void;
  }
  let { run, preset = 'in-place', onclose }: Props = $props();

  const isStack = $derived(!!run?.sources.some((s) => s.type === 'stack'));
  const unverified = $derived(!!run && !run.sha256);
  const sourceName = $derived(run?.sources[0]?.name ?? '');

  let target = $state('');
  let mode = $state<'replace' | 'merge'>('replace');
  let confirmText = $state('');
  let acceptUnverified = $state(false);
  let busy = $state(false);
  let plan = $state<BackupClusterRestorePlan | null>(null);
  let planError = $state('');
  let choices = $state<Record<string, BackupClusterVolumeChoice>>({});
  let seq = 0;

  $effect(() => {
    if (!run) return;
    untrack(() => {
      target = isStack && preset === 'alongside' ? `${sourceName}-restored` : sourceName;
      mode = unverified ? 'merge' : 'replace';
      confirmText = '';
      acceptUnverified = false;
      choices = {};
      plan = null;
      void loadPlan();
    });
  });

  async function loadPlan() {
    if (!run) return;
    const n = ++seq;
    planError = '';
    try {
      const p = await api.backups.restorePlan(run.id, {
        target_stack: isStack ? target.trim() : undefined,
        volumes: Object.values(choices)
      });
      if (n === seq) plan = p;
    } catch (e) {
      if (n === seq) {
        plan = null;
        planError = e instanceof ApiError ? e.message : m.backups_restore_failed();
      }
    }
  }

  function pick(volume: string, field: 'copy_node' | 'node', value: string) {
    choices = { ...choices, [volume]: { ...(choices[volume] ?? { volume }), [field]: value } };
    void loadPlan();
  }

  let targetTimer: ReturnType<typeof setTimeout> | undefined;
  function targetChanged() {
    clearTimeout(targetTimer);
    targetTimer = setTimeout(() => void loadPlan(), 400);
  }

  const live = $derived(plan?.volumes.filter((v) => !v.skipped) ?? []);
  const blocked = $derived(live.some((v) => !!v.problem || v.in_use.length > 0));
  const inPlace = $derived(!isStack || target.trim() === sourceName);
  const canSubmit = $derived(
    !!plan && !blocked && !!target.trim() && confirmText === target.trim() && (!unverified || acceptUnverified) && !busy
  );

  function scaleLink(stack: string, service: string): string {
    return `/stacks/${encodeURIComponent(stack)}?scale=${encodeURIComponent(service)}`;
  }

  function copyLabel(c: { node_name?: string; node_id?: string }): string {
    return c.node_name || c.node_id || '';
  }


  async function submit() {
    if (!run || !plan || !canSubmit) return;
    busy = true;
    const r = run;
    const ref = opRef.backupRun(r.id);
    const earlier = await operations.known(ref, 'backup.restore');
    const since = Date.now();
    const volumes = live.map((v) => ({ volume: v.volume, copy_node: v.copy_node, node: v.node }));
    let report: BackupRestoreReport | undefined;
    let error: unknown;
    const req = (isStack
      ? api.backups.restoreStack(r.id, { target_stack: target.trim(), mode, accept_unverified: acceptUnverified, volumes })
      : api.backups.restore(r.id, { mode, accept_unverified: acceptUnverified, volumes })
    ).then(
      (rep) => (report = rep),
      (e) => (error = e)
    );
    let op = await Promise.race([operations.find(ref, 'backup.restore', since, 6000, earlier), req.then(() => undefined)]);
    if (!op) op = await operations.find(ref, 'backup.restore', since, 1000, earlier);
    if (op) {
      busy = false;
      onclose();
      void operations.open(op.id);
      await req;
      for (const w of report?.warnings ?? []) toast.warning(m.backups_restore_warning(), w);
      return;
    }
    await req;
    busy = false;
    if (report) {
      toast.success(m.backups_restored(), (report.copies ?? []).map((c) => `${c.volume}@${c.node_name}`).join(', '));
      for (const w of report.warnings ?? []) toast.warning(m.backups_restore_warning(), w);
      onclose();
    } else {
      toast.error(m.backups_restore_failed(), error instanceof ApiError ? error.message : undefined);
      void loadPlan();
    }
  }
</script>

<Modal open={!!run} title={run ? m.backups_restore_run_title({ id: run.id }) : m.backups_restore()} maxWidth="max-w-3xl" onclose={onclose}>
  {#if run}
    <div class="rs">
      {#if isStack}
        <div class="dm-field">
          <label for="crs-target">{m.backups_restore_stack_name()}</label>
          <input id="crs-target" class="dm-filter dm-mono" bind:value={target} oninput={targetChanged} autocomplete="off" />
          <small class="dm-sub">{m.backups_cluster_restore_stack_hint()}</small>
        </div>
      {/if}
      <div class="dm-tbl" role="table" aria-label={m.backups_cluster_restore_volumes()}>
        <div class="dm-tr dm-th crs-row" role="row">
          <span>{m.backups_cluster_col_volume()}</span><span>{m.backups_cluster_restore_copy()}</span><span>{m.backups_cluster_restore_to()}</span><span>{m.common_status()}</span>
        </div>
        {#if !plan}
          <div class="dm-empty">{planError || m.common_loading()}</div>
        {:else}
          {#each plan.volumes as v (v.volume)}
            <div class="dm-tr crs-row" role="row">
              <span class="dm-mono dm-trunc" title={v.dest}>{v.dest}</span>
              {#if v.skipped}
                <span class="dm-dim crs-span">{v.skipped}</span>
              {:else}
                <span>
                  {#if v.class === 'shared'}
                    <span class="dm-dim">{m.backups_cluster_shared()}</span>
                  {:else if v.copies.length === 1}
                    <span>{copyLabel(v.copies[0])}</span>
                  {:else}
                    <select class="dm-filter" value={v.copy_node} onchange={(e) => pick(v.volume, 'copy_node', e.currentTarget.value)} aria-label={m.backups_cluster_restore_copy()}>
                      {#if !v.copy_node}<option value="">{m.backups_cluster_restore_pick()}</option>{/if}
                      {#each v.copies as c (c.entry)}<option value={c.node_id}>{copyLabel(c)}</option>{/each}
                    </select>
                  {/if}
                </span>
                <span>
                  <select class="dm-filter" value={v.node} onchange={(e) => pick(v.volume, 'node', e.currentTarget.value)} aria-label={m.backups_cluster_restore_to()}>
                    {#if !v.node}<option value="">{m.backups_cluster_restore_pick()}</option>{/if}
                    {#each plan.nodes as n (n.node_id)}<option value={n.node_id}>{n.node_name}</option>{/each}
                  </select>
                </span>
                <span class="crs-status">
                  {#if v.problem}
                    <span class="bad">{v.problem}</span>
                  {:else if v.in_use.length}
                    <span class="bad">{m.backups_cluster_restore_in_use({ services: v.in_use.join(', ') })}</span>
                    {#if v.stack}<a href={scaleLink(v.stack, v.in_use[0])}>{m.backups_cluster_restore_scale({ service: v.in_use[0] })}</a>{/if}
                  {:else}
                    <span class="dm-dim">{v.exists ? m.backups_cluster_restore_exists() : m.backups_cluster_restore_created()}</span>
                  {/if}
                </span>
                {#if v.placement_warning && v.constraint}
                  <p class="warn crs-span" role="note">
                    {m.backups_cluster_restore_placement({ service: v.services[0] ?? '', node: v.node_name ?? '' })}
                    <code class="dm-mono">deploy.placement.constraints: [{v.constraint}]</code>
                    <button type="button" class="dm-btn dm-btn-sm" onclick={() => copyWithToast(`- ${v.constraint}`, m.common_copied())} aria-label={m.common_copy()}><Copy size={12} /></button>
                  </p>
                {/if}
              {/if}
            </div>
          {/each}
        {/if}
      </div>
      <fieldset class="dm-field">
        <legend>{m.backups_restore_existing_data()}</legend>
        <label class="opt" class:on={mode === 'replace'} class:off={unverified}>
          <input type="radio" bind:group={mode} value="replace" disabled={unverified} />
          <span><b>{m.backups_restore_mode_replace()}</b> <span class="dm-dim">{unverified ? m.backups_restore_replace_unverified() : isStack ? m.backups_restore_mode_replace_desc_stack() : m.backups_restore_mode_replace_desc_volume()}</span></span>
        </label>
        <label class="opt" class:on={mode === 'merge'}>
          <input type="radio" bind:group={mode} value="merge" />
          <span><b>{m.backups_restore_mode_merge()}</b> <span class="dm-dim">{m.backups_restore_mode_merge_desc()}</span></span>
        </label>
      </fieldset>
      {#if inPlace}
        <p class="warn" role="note">{isStack ? m.backups_restore_in_place_stack() : m.backups_restore_in_place_volume()}</p>
      {/if}
      <div class="dm-field">
        <label for="crs-confirm">{m.backups_restore_type_before()} <span class="dm-mono">{target.trim()}</span> {m.backups_restore_type_after()}</label>
        <input id="crs-confirm" type="text" class="dm-filter dm-mono" bind:value={confirmText} placeholder={target.trim()} autocomplete="off" />
      </div>
      {#if unverified}
        <div class="warn" role="note">
          <p><ShieldAlert size={14} /> {m.backups_restore_unverified()}</p>
          <label><input type="checkbox" bind:checked={acceptUnverified} /> {m.backups_restore_unverified_accept()}</label>
        </div>
      {:else}
        <p class="ok"><ShieldCheck size={14} /> {m.backups_restore_checksum_note()}</p>
      {/if}
    </div>
  {/if}
  {#snippet footer()}
    <Button variant="secondary" onclick={onclose}>{m.common_cancel()}</Button>
    <Button variant="danger" onclick={submit} disabled={!canSubmit} loading={busy}>
      <Undo2 size={14} /> {m.backups_restore()}
    </Button>
  {/snippet}
</Modal>

<style>
  .rs { display: flex; flex-direction: column; gap: 14px; }
  .crs-row { display: grid; grid-template-columns: minmax(140px, 1.2fr) minmax(110px, 1fr) minmax(110px, 1fr) minmax(160px, 1.4fr); gap: 8px; align-items: center; }
  .crs-span { grid-column: 2 / -1; }
  .crs-status { display: flex; flex-direction: column; gap: 2px; font-size: var(--fs-sm); }
  .bad { color: var(--danger); }
  fieldset { border: 0; padding: 0; margin: 0; gap: 6px; }
  legend { font-size: 12px; color: var(--muted); font-weight: 500; margin-bottom: 4px; }
  .opt { display: flex; gap: 8px; align-items: flex-start; padding: 8px 10px; border: 1px solid var(--border); border-radius: var(--r); cursor: pointer; font-size: var(--fs-sm); }
  .opt.on { border-color: var(--accent); background: var(--accent-soft); }
  .opt input { margin-top: 3px; }
  .opt.off { cursor: not-allowed; opacity: 0.6; }
  .warn { margin: 0; padding: 8px 10px; border-radius: var(--r); font-size: var(--fs-sm); color: var(--warn); border: 1px solid color-mix(in srgb, var(--warn) 40%, transparent); background: color-mix(in srgb, var(--warn) 8%, transparent); }
  .warn p { margin: 0 0 6px; display: flex; gap: 6px; align-items: flex-start; }
  .warn p :global(svg) { flex: none; margin-top: 2px; }
  .warn label { display: flex; gap: 8px; align-items: center; color: var(--fg); cursor: pointer; }
  .warn code { margin: 0 6px; }
  .ok { margin: 0; display: flex; gap: 6px; align-items: center; color: var(--subtle); font-size: var(--fs-sm); }
  .ok :global(svg) { color: var(--ok); flex: none; }
</style>
