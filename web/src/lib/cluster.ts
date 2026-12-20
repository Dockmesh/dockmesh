import { m } from '$lib/paraglide/messages.js';
import { fmtAgo } from '$lib/format';
import type { ClusterState, ClusterStatus, ClusterMembership, ClusterDistribution, ClusterDistNode, SwarmService, SwarmTask, NodeAvailabilityReason, NodeAvailabilityImpact, NodeAvailabilityPreview, NetworkDeleteRefusal, ClusterNetworkUse, SwarmNetwork, JoinRefusal, JoinPreview, NodeRemoveRefusal, SwarmObject } from '$lib/api';
import type { Tone } from '$lib/components/ui/StatusChip.svelte';

export function clusterTone(state: ClusterState | undefined): Tone {
  switch (state) {
    case 'healthy':
      return 'ok';
    case 'degraded':
      return 'warn';
    case 'no_quorum':
      return 'bad';
    default:
      return 'off';
  }
}

export function clusterStateLabel(state: ClusterState | undefined): string {
  switch (state) {
    case 'healthy':
      return m.cluster_state_healthy();
    case 'degraded':
      return m.cluster_state_degraded();
    case 'no_quorum':
      return m.cluster_state_no_quorum();
    case 'unreachable':
      return m.cluster_state_unreachable();
    default:
      return m.cluster_state_unknown();
  }
}

/** "Swarm · 3 managers, 1 worker · 1 node without agent", from the last
 * node list the managing node returned. */
export function clusterSummary(st: ClusterStatus | undefined): string {
  if (!st?.known_at) return m.cluster_swarm();
  const shape = [
    st.managers === 1 ? m.cluster_managers_one() : m.cluster_managers({ n: st.managers }),
    st.workers === 1 ? m.cluster_workers_one() : m.cluster_workers({ n: st.workers })
  ].join(', ');
  const parts = [m.cluster_swarm(), shape];
  if (st.nodes_without_agent > 0) {
    parts.push(st.nodes_without_agent === 1 ? m.cluster_no_agent_one() : m.cluster_no_agent({ n: st.nodes_without_agent }));
  }
  return parts.join(' · ');
}

/** The group row's second line: what the managing node last said, and
 *  which host it was read through when readName is given. */
export function clusterLine(st: ClusterStatus | undefined, readName?: string): string {
  if (!st || st.state === 'unknown') return m.cluster_line_not_checked();
  if (st.state === 'unreachable') return st.known_at ? m.cluster_line_last_known({ ago: fmtAgo(st.known_at) }) : clusterStateLabel(st.state);
  if (st.state === 'no_quorum') return m.cluster_line_no_quorum();
  const base = st.leader ? m.cluster_line_leader({ leader: st.leader, ago: fmtAgo(st.checked_at) }) : m.cluster_line_checked({ ago: fmtAgo(st.checked_at) });
  if (!readName) return base;
  return `${base} · ${st.failover ? m.cluster_line_read_failover({ host: readName }) : m.cluster_line_read({ host: readName })}`;
}

/** "Manager · reachable · leader" for a host page. */
export function memberRoleLine(ms: ClusterMembership): string {
  const parts = [ms.role === 'manager' ? m.hosts_member_role_manager() : m.hosts_member_role_worker()];
  const n = ms.node;
  if (n?.leader) parts.push(m.hosts_member_leader());
  else if (ms.role === 'manager' && n?.reachability) parts.push(n.reachability === 'reachable' ? m.hosts_member_reachable() : m.hosts_member_unreachable());
  if (n?.availability === 'drain') parts.push(m.hosts_member_drain());
  if (n?.availability === 'pause') parts.push(m.hosts_member_pause());
  return parts.join(' · ');
}

/** Task states after which Swarm starts a replacement because the task broke. */
export const FAILED_STATES = new Set(['failed', 'rejected', 'orphaned']);

/** Window in which repeated failures of one slot count as restarting. */
export const RESTART_WINDOW_MS = 60 * 60 * 1000;

export interface TaskProblem {
  kind: 'failed' | 'restarting';
  /** Failed tasks of the slot within RESTART_WINDOW_MS. */
  failures: number;
  /** The error of the slot's newest failed task. */
  lastError?: string;
}

// A replicated task keeps its slot across replacements; a global task is
// replaced on the same node.
function slotKey(t: SwarmTask): string {
  return `${t.service_id}/${t.slot ? `s${t.slot}` : `n${t.node_id ?? ''}`}`;
}

/** Problems by the id of each slot's newest task: the newest failed, or
 * the slot failed at least twice within the window. */
export function taskProblems(tasks: SwarmTask[], now = Date.now()): Map<string, TaskProblem> {
  const slots = new Map<string, SwarmTask[]>();
  for (const t of tasks) {
    const k = slotKey(t);
    const list = slots.get(k);
    if (list) list.push(t);
    else slots.set(k, [t]);
  }
  const out = new Map<string, TaskProblem>();
  for (const list of slots.values()) {
    list.sort((a, b) => Date.parse(b.updated_at) - Date.parse(a.updated_at));
    const newest = list[0];
    const failed = list.filter((t) => FAILED_STATES.has(t.state));
    const failures = failed.filter((t) => now - Date.parse(t.updated_at) <= RESTART_WINDOW_MS).length;
    const lastError = failed[0]?.error || failed[0]?.message || undefined;
    if (FAILED_STATES.has(newest.state) && newest.desired_state !== 'shutdown') out.set(newest.id, { kind: 'failed', failures, lastError });
    else if (failures >= 2) out.set(newest.id, { kind: 'restarting', failures, lastError });
  }
  return out;
}

/** Services grouped by their stack label, stacks by name, services
 * without a stack last. */
export function servicesByStack<T extends { name: string; stack?: string }>(services: T[]): { stack: string; services: T[] }[] {
  const by = new Map<string, T[]>();
  for (const s of services) {
    const k = s.stack ?? '';
    const list = by.get(k);
    if (list) list.push(s);
    else by.set(k, [s]);
  }
  return [...by.entries()]
    .sort(([a], [b]) => (a === '' ? 1 : b === '' ? -1 : a.localeCompare(b)))
    .map(([stack, list]) => ({ stack, services: [...list].sort((a, b) => a.name.localeCompare(b.name)) }));
}

/** A node's host name, or its short id when the manager reported none. */
export function nodeLabel(n: { id: string; hostname?: string }): string {
  return n.hostname || n.id.slice(0, 12);
}

/** The placement constraint that ties a service to one node, as the
 * server's pinned rule reads it, or null. */
export function pinningConstraint(constraints: string[] | undefined): string | null {
  return constraints?.find((c) => /^\s*node\.(hostname|id)\s*==\s*\S+\s*$/.test(c)) ?? null;
}

/** The busiest heavy node, or null when the spread is even. */
export function heaviest(d: ClusterDistribution | null | undefined): ClusterDistNode | null {
  if (!d || d.stale) return null;
  let top: ClusterDistNode | null = null;
  for (const n of d.nodes) if (n.heavy && (!top || n.tasks > top.tasks)) top = n;
  return top;
}

/** The group row's load line: "Load spread: uneven · m1 runs 14 of 31 tasks". */
export function spreadLine(d: ClusterDistribution | null | undefined): { text: string; uneven: boolean } | null {
  if (!d || d.stale || d.tasks === 0) return null;
  const h = heaviest(d);
  if (!h) return { text: m.cluster_spread_even(), uneven: false };
  return { text: m.cluster_spread_uneven({ node: nodeLabel(h), n: h.tasks, total: d.tasks }), uneven: true };
}

export function nodeStateLabel(state: string | undefined): string {
  switch (state) {
    case 'ready':
      return m.cluster_node_ready();
    case 'down':
      return m.cluster_node_down();
    case 'disconnected':
      return m.cluster_node_disconnected();
    default:
      return m.cluster_node_unknown();
  }
}

export function availabilityLabel(a: string | undefined): string {
  switch (a) {
    case 'active':
      return m.cluster_avail_active();
    case 'pause':
      return m.cluster_avail_pause();
    case 'drain':
      return m.cluster_avail_drain();
    default:
      return '—';
  }
}

export function serviceTone(s: SwarmService): Tone {
  if (s.desired_tasks === 0) return 'off';
  return s.running_tasks >= s.desired_tasks ? 'ok' : s.running_tasks === 0 ? 'bad' : 'warn';
}

export function updateLabel(state: string): string {
  return (
    {
      updating: m.cl_upd_updating(),
      paused: m.cl_upd_paused(),
      rollback_started: m.cl_upd_rolling_back(),
      rollback_paused: m.cl_upd_rollback_paused(),
      rollback_completed: m.cl_upd_rolled_back()
    }[state] ?? state
  );
}

export function updateTone(state: string): string {
  if (state === 'paused' || state === 'rollback_paused') return 'dm-pill-danger';
  return state === 'rollback_completed' ? 'dm-pill-warning' : 'dm-pill-info';
}

/** Running and wanted tasks of a stack's services. */
export function taskTotals(services: SwarmService[]): { running: number; desired: number } {
  return {
    running: services.reduce((a, s) => a + s.running_tasks, 0),
    desired: services.reduce((a, s) => a + s.desired_tasks, 0)
  };
}

/** The state of a stack on a cluster; null services could not be read. */
export function clusterStackState(services: SwarmService[] | null): 'running' | 'partial' | 'stopped' | 'unknown' {
  if (!services) return 'unknown';
  const { running } = taskTotals(services);
  if (running === 0) return 'stopped';
  return services.every((s) => s.running_tasks >= s.desired_tasks) ? 'running' : 'partial';
}

/** What Dockmesh offers for a service. One it neither deployed nor adopted
 * carries no spec hash and is read-only. */
export function serviceActions(s: SwarmService): { resume: boolean; scale: boolean; rollback: boolean } {
  const own = !!s.spec_hash;
  return {
    resume: own && (s.update_state === 'paused' || s.update_state === 'rollback_paused'),
    scale: own && s.mode === 'replicated',
    rollback: own && !!s.rollback && s.update_state !== 'rollback_started'
  };
}

/** The node's platform as "os/arch", or "" when it reports none. */
export function nodePlatform(n: { os?: string; arch?: string }): string {
  return [n.os, n.arch].filter(Boolean).join('/');
}

/** One line per cause that keeps a drained node's task off other nodes. */
export function drainReasonText(r: NodeAvailabilityReason): string {
  const nodes = r.more ? m.cl_drain_reason_more({ nodes: r.nodes.join(', '), n: r.more }) : r.nodes.join(', ');
  const detail = r.code === 'not_active' ? availabilityLabel(r.detail) : (r.detail ?? '');
  switch (r.code) {
    case 'down':
      return m.cl_drain_reason_down({ nodes });
    case 'not_active':
      return m.cl_drain_reason_not_active({ detail, nodes });
    case 'constraint':
      return m.cl_drain_reason_constraint({ detail, nodes });
    case 'platform':
      return m.cl_drain_reason_platform({ detail, nodes });
    case 'max_per_node':
      return m.cl_drain_reason_max_per_node({ detail, nodes });
    case 'cpu':
      return m.cl_drain_reason_cpu({ nodes });
    case 'memory':
      return m.cl_drain_reason_memory({ nodes });
    case 'host_port':
      return m.cl_drain_reason_host_port({ detail, nodes });
  }
  return nodes;
}

/** What a drain does to one service, as the preview predicts it. */
export function drainOutcomeText(s: NodeAvailabilityImpact): string {
  switch (s.outcome) {
    case 'moves':
      return m.cl_drain_moves();
    case 'no_node':
      return m.cl_drain_no_node();
    case 'global':
      return m.cl_drain_global();
    case 'partial':
      if (s.replicas != null) return m.cl_drain_partial({ k: s.replicas - (s.tasks - s.placeable), n: s.replicas });
      return m.cl_drain_partial_tasks({ k: s.placeable, n: s.tasks });
  }
  return '';
}

/** The warning for data a moving task leaves on the drained node. */
export function drainDataText(d: NodeAvailabilityPreview['data'][number]): string {
  if (d.type === 'bind') return m.cl_drain_data_bind({ service: d.service, source: d.source ?? '' });
  if (!d.source) return m.cl_drain_data_anon({ service: d.service, target: d.target });
  return m.cl_drain_data_volume({ service: d.service, source: d.source });
}

/** The localized reason a node availability change was refused, from the
 * server's `refused` code; null for any other error. */
export function nodeRefusedText(refused: unknown, name: string): string | null {
  switch (refused) {
    case 'last_active':
      return m.cl_node_refused_last_active({ name });
    case 'unchanged':
      return m.cl_node_refused_unchanged({ name });
    case 'no_quorum':
      return m.cl_node_refused_no_quorum();
    case 'unreachable':
      return m.cl_node_refused_unreachable();
  }
  return null;
}

export function nodeRemoveRefusedText(refused: NodeRemoveRefusal, name: string): string {
  switch (refused) {
    case 'manager':
      return m.cl_remove_refused_manager({ name });
    case 'node_running':
      return m.cl_remove_refused_running({ name });
    case 'agent_too_old':
      return m.cl_remove_refused_agent_old({ name });
    case 'last_active':
      return m.cl_node_refused_last_active({ name });
  }
}

// unreadableStackList joins the visible stack names and the count of hidden ones.
export function unreadableStackList(use: Pick<ClusterNetworkUse, 'unreadable_stacks' | 'hidden_unreadable_stacks'>): string {
  const hidden = use.hidden_unreadable_stacks ?? 0;
  return [...use.unreadable_stacks, ...(hidden ? [m.cl_net_hidden_n({ n: hidden })] : [])].join(', ');
}

export function networkRefusalText(r: NetworkDeleteRefusal, use?: Pick<ClusterNetworkUse, 'unreadable_stacks' | 'hidden_unreadable_stacks'>): string {
  switch (r) {
    case 'ingress':
      return m.cl_net_refused_ingress();
    case 'stack':
      return m.cl_net_refused_stack();
    case 'services':
      return m.cl_net_refused_services();
    case 'external':
      return m.cl_net_refused_external();
    case 'unreadable': {
      const stacks = use?.unreadable_stacks ?? [];
      const hidden = use?.hidden_unreadable_stacks ?? 0;
      if (stacks.length) return m.cl_net_refused_unreadable_named({ stacks: unreadableStackList(use!) });
      if (hidden) return m.cl_net_refused_unreadable_hidden({ n: hidden });
      return m.cl_net_refused_unreadable();
    }
    case 'containers':
      return m.cl_net_refused_containers();
  }
  return r;
}

// parseLabels reads one key=value per line (a bare key has an empty
// value); error is the first line that is no label.
export function parseLabels(text: string): { labels: Record<string, string>; error: string | null } {
  const labels: Record<string, string> = {};
  for (const raw of text.split('\n')) {
    const line = raw.trim();
    if (!line) continue;
    const eq = line.indexOf('=');
    const key = (eq < 0 ? line : line.slice(0, eq)).trim();
    if (!key || /\s/.test(key)) return { labels, error: line };
    labels[key] = eq < 0 ? '' : line.slice(eq + 1).trim();
  }
  return { labels, error: null };
}

export function networkOptions(n: SwarmNetwork): string {
  return [n.ingress ? m.cl_net_ingress() : '', n.internal ? m.cl_net_internal() : '', n.encrypted ? m.cl_net_encrypted() : '', n.attachable ? m.cl_net_attachable() : '']
    .filter(Boolean)
    .join(', ');
}

export function labelText(l: Record<string, string> | undefined): string[] {
  return Object.entries(l ?? {}).map(([k, v]) => (v ? `${k}=${v}` : k));
}

// netErrorText reads a failed cluster network call; err is an ApiError or
// anything thrown.
export function netErrorText(err: unknown): string {
  const e = err as { body?: { code?: string }; message?: string };
  if (e?.body?.code === 'agent_too_old') return m.cl_net_agent_too_old();
  return e?.message ?? String(err);
}

// fileToBase64 reads a picked file for a secret or config value, so binary
// data survives the JSON body.
export async function fileToBase64(f: File): Promise<{ name: string; data: string; size: number }> {
  const bytes = new Uint8Array(await f.arrayBuffer());
  let bin = '';
  for (let i = 0; i < bytes.length; i += 0x8000) bin += String.fromCharCode(...bytes.subarray(i, i + 0x8000));
  return { name: f.name, data: btoa(bin), size: f.size };
}

// objectErrorText is the message of a failed secret or config write.
export function objectErrorText(err: unknown): string {
  const e = err as { body?: { code?: string }; message?: string };
  switch (e?.body?.code) {
    case 'agent_too_old':
      return m.cl_obj_write_agent_too_old();
    case 'encryption_off':
      return m.cl_obj_encryption_off();
  }
  return e?.message ?? String(err);
}

export function joinRefusalText(code: JoinRefusal | undefined): string {
  switch (code) {
    case 'host_offline':
      return m.cl_join_r_offline();
    case 'agent_too_old':
      return m.cl_join_r_agent_old();
    case 'state_unknown':
      return m.cl_join_r_unknown();
    case 'in_swarm':
      return m.cl_join_r_in_swarm();
    case 'not_linux':
      return m.cl_join_r_not_linux();
    case 'no_managers':
      return m.cl_join_r_no_managers();
    case 'ports_closed':
      return m.cl_join_r_ports();
  }
  return '';
}

export function joinCheckText(c: JoinPreview['checks'][number]): string {
  if (c.ok) return m.cl_join_c_ok();
  switch (c.error) {
    case 'timeout':
      return m.cl_join_c_timeout();
    case 'refused':
      return m.cl_join_c_refused();
    case 'unreachable':
      return m.cl_join_c_unreachable();
  }
  return m.cl_join_c_failed();
}

export function joinErrorText(err: unknown): string {
  const e = err as { body?: { code?: string; refused?: JoinRefusal | 'no_quorum' | 'unreachable' }; message?: string };
  switch (e?.body?.code) {
    case 'agent_too_old':
      return m.cl_join_r_agent_old();
    case 'swarm_join_advertise_addr':
      return m.cl_join_advertise_needed();
    case 'swarm_join_refused':
      if (e.body.refused === 'no_quorum' || e.body.refused === 'unreachable') break;
      return joinRefusalText(e.body.refused) || (e.message ?? String(err));
  }
  return e?.message ?? String(err);
}

// objectOrigin says who created a Swarm secret or config.
export function objectOrigin(o: SwarmObject): string {
  switch (o.kind) {
    case 'stack':
      return o.stack ? m.cl_obj_origin_stack({ stack: o.stack }) : m.cl_obj_origin_stack_hidden();
    case 'ui':
      return m.cl_obj_origin_ui();
    default:
      return m.cl_obj_origin_external();
  }
}

// objectUsers names the services of a secret or config; a service that
// only its previous spec references is marked, since a rollback needs it.
export function objectUsers(o: SwarmObject): string {
  if (o.hidden_users) return m.cl_obj_hidden_users({ n: o.hidden_users });
  return o.used_by.map((u) => (u.current ? u.service : m.cl_obj_previous_only({ service: u.service }))).join(', ');
}
