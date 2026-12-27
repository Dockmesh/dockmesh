import { m } from '$lib/paraglide/messages.js';
import { getLocale } from '$lib/paraglide/runtime.js';
import { apiErrorText } from './apiErrors';
import { rbacText } from './rbacText';
import { auth } from './stores/auth.svelte';

const BASE = '/api/v1';

export type Severity = 'critical' | 'high' | 'medium' | 'low' | 'negligible' | 'unknown';

export interface StackFileNote {
  path: string;
  reason: string;
}

// What an agent deploy did with the files next to compose.yaml.
export interface StackFilesReport {
  copied: number;
  removed: number;
  kept?: StackFileNote[];
  skipped?: StackFileNote[];
  not_sent?: number;
}

export interface StackDirMount {
  service: string;
  source: string;
  target: string;
}

export interface ScanVuln {
  id: string;
  severity: Severity;
  package: string;
  version: string;
  fixed_in?: string;
  type?: string;
  url?: string;
}

export interface ImageHistoryEntry {
  id?: string;
  created: number;
  created_by: string;
  tags?: string[];
  size: number;
  comment?: string;
}

export interface ScanReport {
  scanned?: boolean;
  image: string;
  scanner: string;
  scanner_version?: string;
  scanned_at: string;
  summary: {
    critical: number;
    high: number;
    medium: number;
    low: number;
    negligible: number;
    unknown: number;
  };
  vulnerabilities: ScanVuln[];
}

export interface UpdateResult {
  container_id: string;
  container_name: string;
  image: string;
  old_digest: string;
  new_digest: string;
  updated: boolean;
  rollback_tag?: string;
  history_id?: number;
}

// UpdatePreview mirrors internal/updater.UpdatePreview — non-destructive
// lookup of what a container's next update would pull plus any Docker
// Hub / GitHub release metadata we can dig up. Used by the container
// detail page's "Updates" tab to let the user see what's waiting without
// actually touching the image.
export interface GitHubRelease {
  tag: string;
  name: string;
  url: string;
  body: string;
  published?: string;
}
export interface UpdatePreview {
  image: string;
  current_digest?: string;
  current_created?: string;
  local_size?: number;
  remote_last_updated?: string;
  remote_size?: number;
  docker_hub_url?: string;
  github_url?: string;
  latest_release?: GitHubRelease;
  warnings?: string[];
}

export interface MetricsSample {
  ts: number;
  // 0..100 of the host; cpu_percent_core is 100 per busy core.
  cpu_percent: number;
  cpu_percent_core: number;
  mem_used: number;
  mem_limit: number;
  net_rx: number;
  net_tx: number;
  blk_read: number;
  blk_write: number;
}

// Why a host has no stored history.
export type HistoryReason = 'agent_outdated' | 'agent_offline';

export interface ContainerMetrics {
  host_id: string;
  history: boolean;
  reason?: HistoryReason;
  mem_unlimited: boolean;
  samples: MetricsSample[];
}

export interface HostMetricsSample {
  ts: number;
  cpu_percent: number;
  cpu_cores: number;
  mem_used: number;
  mem_total: number;
  disk_used: number;
  disk_total: number;
}

export interface HostMetrics {
  host_id: string;
  history: boolean;
  reason?: HistoryReason;
  samples: HostMetricsSample[];
}

export interface ContainerLatest {
  id: string;
  name: string;
  stack?: string;
  ts: number;
  cpu_percent: number;
  cpu_percent_core: number;
  mem_used: number;
  mem_limit: number;
  mem_unlimited: boolean;
}

export interface ContainerStatsBatch {
  host_id: string;
  history: boolean;
  reason?: HistoryReason;
  containers: ContainerLatest[];
}

export type ClusterProof = 'verified' | 'local' | 'pending' | 'agent_too_old' | 'no_trust_root' | 'key_locked' | 'invalid' | 'failed';

export interface ClusterMember {
  host_id: string;
  node_id: string;
  role: 'manager' | 'worker';
  linked_at: string;
  verified: boolean;
  verified_at?: string;
  cert_not_after?: string;
  proof: ClusterProof;
  // "<agent address>|<node address>" when they differ.
  addr_warning?: string;
}

export interface ClusterTrust {
  pinned: boolean;
  pinned_fingerprint?: string;
  pending_fingerprint?: string;
  pending?: boolean;
  pending_since?: string;
  confirmable?: boolean;
  origin_verified: boolean;
}

export interface Cluster {
  id: string;
  name: string;
  origin_host: string;
  created_by?: string;
  created_at: string;
  members: ClusterMember[];
  status?: ClusterStatus;
  trust: ClusterTrust;
}

export type ClusterState = 'healthy' | 'degraded' | 'no_quorum' | 'unreachable' | 'unknown';

export interface ClusterStatus {
  state: ClusterState;
  managers: number;
  managers_reachable: number;
  workers: number;
  nodes_down: number;
  nodes_without_agent: number;
  leader?: string;
  checked_at?: string;
  known_at?: string;
  read_host?: string;
  verified_managers: number;
  failover: boolean;
}

export interface ClusterMembership {
  host_id: string;
  cluster_id: string;
  cluster_name: string;
  node_id: string;
  role: 'manager' | 'worker';
  node?: { state?: string; availability?: string; reachability?: string; leader?: boolean };
}

export interface ClusterAccess {
  assignments: { id: number; username: string; role: string; via?: string }[];
  invites: { id: number; email_hint?: string; role: string; expired: boolean }[];
  mappings: { kind: 'oidc' | 'saml' | 'ldap' | 'oauth2'; provider: string; group: string; role: string }[];
  tokens: { id: number; name: string; owner?: string }[];
  counts: { assignments: number; invites: number; mappings: number; tokens: number; secrets: number; configs: number };
  // False when names the caller may not see were left out of the lists.
  complete: boolean;
  // Permissions the caller lacks to erase the cluster's stored values.
  missing?: ('secrets.manage' | 'configs.manage')[];
}

export interface ClusterCandidate {
  cluster_id: string;
  managers: { host_id: string; host_name: string; node_id: string }[];
}

export interface SwarmNode {
  id: string;
  hostname?: string;
  role: 'manager' | 'worker';
  state?: string;
  availability?: string;
  leader?: boolean;
  reachability?: string;
  addr?: string;
  engine_version?: string;
  nano_cpus?: number;
  memory_bytes?: number;
  /** Node labels (node.labels.* in placement constraints). */
  labels?: Record<string, string>;
  /** Labels of the node's Docker daemon (engine.labels.*). */
  engine_labels?: Record<string, string>;
  os?: string;
  arch?: string;
}

export type NodeAvailability = 'active' | 'pause' | 'drain';

export interface NodeAvailabilityReason {
  code: 'down' | 'not_active' | 'constraint' | 'platform' | 'max_per_node' | 'cpu' | 'memory' | 'host_port';
  detail?: string;
  nodes: string[];
  more?: number;
}

export interface NodeAvailabilityImpact {
  id: string;
  name: string;
  stack?: string;
  mode: string;
  replicas?: number;
  tasks: number;
  placeable: number;
  outcome: 'moves' | 'partial' | 'no_node' | 'global';
  reasons?: NodeAvailabilityReason[];
}

export interface JoinRequest {
  host_id: string;
  advertise_addr?: string;
  data_path_addr?: string;
}

export type JoinRefusal =
  | 'host_offline' | 'agent_too_old' | 'state_unknown' | 'in_swarm' | 'not_linux' | 'no_managers' | 'ports_closed';

export interface JoinCandidate {
  host_id: string;
  host_name: string;
  kind: 'local' | 'agent';
  refused?: JoinRefusal;
  reason?: string;
}

export interface JoinPreview {
  cluster_id: string;
  host_id: string;
  host_name: string;
  manager?: string;
  checks: { manager?: string; addr: string; port: number; ok: boolean; error?: 'timeout' | 'refused' | 'unreachable' | 'failed' }[];
  udp_ports: number[];
  warnings: { code: 'engine_version' | 'manager_port_unchecked'; text: string }[];
  refused?: JoinRefusal;
  reason?: string;
}

export interface JoinResult {
  cluster_id: string;
  host_id: string;
  node_id?: string;
  hostname?: string;
  state?: string;
  role?: string;
  ready: boolean;
  linked: boolean;
  verified: boolean;
}

export interface NodeAvailabilityPreview {
  cluster_id: string;
  manager: string;
  node_id: string;
  hostname?: string;
  role: 'manager' | 'worker';
  state?: string;
  from: NodeAvailability;
  to: NodeAvailability;
  refused?: 'last_active' | 'unchanged';
  services: NodeAvailabilityImpact[];
  data: { service: string; type: 'bind' | 'volume'; source?: string; target: string }[];
  info: ('pending_stays' | 'managers_no_tasks' | 'pause_keeps_tasks')[];
  truncated?: boolean;
  hash: string;
  hidden_services?: number;
  outside?: { host_id: string; containers: number };
}

export type NodeRemoveRefusal = 'manager' | 'node_running' | 'agent_too_old' | 'last_active';

export interface NodeRemovePreview {
  cluster_id: string;
  manager: string;
  node_id: string;
  hostname?: string;
  role: 'manager' | 'worker';
  state?: string;
  availability?: NodeAvailability;
  host_id?: string;
  mode?: 'leave' | 'down';
  refused?: NodeRemoveRefusal;
  reason?: string;
  drain?: NodeAvailabilityPreview;
  hash: string;
}

export interface SwarmService {
  id: string;
  name: string;
  image?: string;
  mode: string;
  replicas?: number;
  running_tasks: number;
  desired_tasks: number;
  stack?: string;
  update_state?: string;
  update_message?: string;
  /** The service has a previous spec Swarm can roll back to. */
  rollback?: boolean;
  /** The stack file names the image by digest. */
  image_pinned?: boolean;
  /** Set on services Dockmesh deployed or adopted. */
  spec_hash?: string;
  constraints?: string[];
  created_at: string;
  updated_at: string;
}

export interface SwarmImageCheck {
  stack: string;
  cluster_id: string;
  manager: string;
  services: { service: string; image: string; running_digest?: string; registry_digest?: string; update: boolean; pinned?: boolean; error?: string }[];
}

export interface SwarmAdoptPreview {
  stack: string;
  cluster_id: string;
  manager: string;
  compose: string;
  env_keys: string[];
  services: { name: string; id: string; changes: string[] }[];
  not_carried: SwarmPreviewFinding[];
  refusals: SwarmPreviewFinding[];
  warnings: SwarmPreviewFinding[];
  kept_networks: string[];
  plan_hash: string;
}

export interface SwarmAdoptResult {
  stack: string;
  cluster_id: string;
  manager: string;
  outcome: 'applied' | 'partial' | 'unknown';
  error?: string;
  services: SwarmWriteResult[];
}

export interface SwarmTask {
  id: string;
  service_id: string;
  node_id?: string;
  slot?: number;
  desired_state: string;
  state: string;
  message?: string;
  error?: string;
  container_id?: string;
  image?: string;
  updated_at: string;
}

export interface SwarmNetwork {
  id: string;
  name: string;
  driver: string;
  attachable?: boolean;
  ingress?: boolean;
  internal?: boolean;
  encrypted?: boolean;
  subnets?: string[];
  gateways?: string[];
  stack?: string;
  dockmesh?: boolean;
  labels?: Record<string, string>;
  created_at: string;
  services?: { id: string; name: string; stack?: string }[];
  created_here?: boolean;
}

export interface ClusterNetworkCreate {
  name: string;
  attachable: boolean;
  internal: boolean;
  encrypted: boolean;
  subnet?: string;
  gateway?: string;
  labels?: Record<string, string>;
}

export type NetworkDeleteRefusal = 'ingress' | 'stack' | 'services' | 'external' | 'unreadable' | 'containers';

export interface ClusterNetworkUse {
  services: { id: string; name: string; stack?: string }[];
  hidden_services?: number;
  stacks: { name: string; how: 'namespace' | 'external'; dockmesh: boolean }[];
  hidden_stacks?: number;
  containers: { host_id: string; host_name?: string; id: string; name: string }[];
  hidden_containers?: number;
  unchecked_hosts: string[];
  hidden_unchecked_hosts?: number;
  nodes_without_agent: number;
  unreadable_stacks: string[];
  hidden_unreadable_stacks?: number;
  partial?: boolean;
}

export type SwarmObjectKind = 'secret' | 'config';

export interface SwarmObjectUse {
  service_id: string;
  service: string;
  stack?: string;
  current: boolean;
  previous: boolean;
  target?: string;
}

export interface SwarmObject {
  id: string;
  name: string;
  kind: 'stack' | 'ui' | 'external';
  managed: boolean;
  stack?: string;
  key?: string;
  version?: number;
  driver?: string;
  templated?: boolean;
  labels?: Record<string, string>;
  created_at: string;
  updated_at: string;
  used_by: SwarmObjectUse[];
  hidden_users?: number;
  // Created on the cluster page: Dockmesh keeps the value. Missing: its
  // active version isn't in the Swarm (id is empty then).
  stored?: boolean;
  missing?: boolean;
  // Retiring: a rotation replaced this version. Rolling: set on the
  // active version while services still use an older one.
  retiring?: boolean;
  rolling?: SwarmObjectRolling;
}

export interface SwarmObjectRolling {
  version: number;
  switched: number;
  behind: string[];
  hidden_behind?: number;
}

// A service a rotation switches: services of Dockmesh stacks always,
// others only when ticked.
export interface SwarmRotateConsumer {
  service_id: string;
  service: string;
  stack?: string;
  dockmesh: boolean;
  version: number;
  gap?: boolean;
  update_state?: string;
}

export interface SwarmRotatePreview {
  cluster_id: string;
  kind: SwarmObjectKind;
  name: string;
  retry: boolean;
  from_version: number;
  from_swarm_name: string;
  to_version: number;
  to_swarm_name: string;
  consumers: SwarmRotateConsumer[];
  hidden_consumers?: number;
  hash: string;
}

export interface SwarmRotateRequest {
  value?: string;
  encoding?: 'utf-8' | 'base64';
  retry?: boolean;
  confirm: string;
  switch?: string[];
}

export interface SwarmRotateResult {
  cluster_id: string;
  kind: SwarmObjectKind;
  name: string;
  version: number;
  swarm_name: string;
  manager: string;
  results: { service?: string; stack?: string; result: 'updated' | 'unchanged' | 'busy' | 'failed' | 'unknown' | 'skipped'; error?: string }[];
  rolling: boolean;
  error?: string;
}

export interface SwarmObjectList {
  read_host: string;
  objects: SwarmObject[];
  truncated?: boolean;
  secrets_encrypted: boolean;
  read_error?: string;
}

export interface SwarmObjectDetail {
  cluster_id: string;
  read_host: string;
  object: SwarmObject;
  versions: { id: string; name: string; version?: number; created_at: string; in_use: boolean }[];
  referenced_by?: string[];
  hidden_references?: number;
}

export interface SwarmObjectCreate {
  name: string;
  value: string;
  encoding?: 'utf-8' | 'base64';
}

export interface SwarmObjectWritten {
  cluster_id: string;
  kind: SwarmObjectKind;
  name: string;
  version: number;
  swarm_name: string;
  id?: string;
  manager?: string;
  in_swarm: boolean;
  error?: string;
}

export interface SwarmConfigContent {
  id: string;
  name: string;
  size: number;
  encoding: 'utf-8' | 'base64';
  content: string;
}

export interface ClusterNetworkDetail {
  cluster_id: string;
  read_host: string;
  network: SwarmNetwork;
  created_here: boolean;
  in_use: ClusterNetworkUse;
  delete_refused: NetworkDeleteRefusal[];
}

export interface ClusterDistNode extends SwarmNode {
  host_id?: string;
  tasks: number;
  cpu_percent?: number;
  mem_percent?: number;
  no_metrics?: 'no_agent' | 'unreachable' | 'agent_offline' | 'no_access';
  counted: boolean;
  heavy?: boolean;
  pinned?: { service: string; tasks: number }[];
}

export interface ClusterDistService {
  id: string;
  name: string;
  stack?: string;
  per_node: Record<string, number>;
  running: number;
  cpu_cores?: number;
  mem_bytes?: number;
  partial?: boolean;
}

export interface ClusterDistribution {
  read_host?: string;
  nodes: ClusterDistNode[];
  tasks: number;
  counted_nodes: number;
  fair_share: number;
  services?: ClusterDistService[];
  truncated?: boolean;
  stale?: boolean;
  known_at?: string;
}

export interface HostInfo {
  id: string;
  name: string;
  kind: 'local' | 'agent' | 'all';
  status: 'online' | 'offline' | 'pending' | 'removed' | 'revoked';
  tags?: string[];
  needs_setup?: boolean;
  compose_engine?: HostComposeEngine;
}

export type ComposeEngine = 'classic' | 'compose';

// What the first deploy of a stack with the compose engine would change
// (GET /hosts/{id}/compose-engine/check). env_keys are names only.
export interface ComposeSwitchStack {
  name: string;
  state: 'classic' | 'adopted' | 'not_running';
  now_applied: ComposeKeyWarning[];
  refused: ComposeKeyWarning[];
  replicas: { service: string; file: number; running: number }[];
  env_reading: 'compose' | 'legacy';
  env_keys: string[];
  env_unreadable?: boolean;
  env_hidden?: boolean;
  checks_hidden?: boolean;
  error?: string;
}

export interface ComposeSwitchCheck {
  host_id: string;
  engine: HostComposeEngine;
  stacks: ComposeSwitchStack[];
}

// active is what a deploy uses now, setting what was chosen; issue says why
// they differ.
export interface HostComposeEngine {
  setting: ComposeEngine;
  active: ComposeEngine;
  issue?: 'agent_outdated' | 'agent_offline';
}

// SystemMetrics is the host-level CPU / memory / disk / uptime snapshot
// returned by GET /api/v1/system/metrics. In all-mode the response is a
// FanOutResponse<SystemMetrics>, one row per host, with host_id and
// host_name flattened alongside the metrics fields via backend struct
// embedding.
// BackupStatus is the compact state record used by the sidebar "last
// backup" pill and the Settings > System automated-backup section.
// state:
//   never     — default job doesn't exist or has never run
//   ok        — most recent run succeeded ≤ 36 h ago
//   stale     — most recent run succeeded but is older than 36 h
//   failed    — most recent run's status is not "success"
//   disabled  — default job exists but is disabled
export interface BackupStatus {
  state: 'never' | 'ok' | 'stale' | 'failed' | 'disabled';
  enabled: boolean;
  job_exists: boolean;
  last_run_at?: string;
  last_status?: string;
  last_error?: string;
  last_size_bytes?: number;
  age_seconds?: number;
}

export type HealthStatus = 'ok' | 'warn' | 'fail' | 'off';

export interface HealthCheck {
  name: string;
  label: string;
  status: HealthStatus;
  detail?: string;
  link_to?: string;
  message?: string;
}

export interface HealthResponse {
  overall: HealthStatus;
  checks: HealthCheck[];
}

export interface ContainerSummary {
  total: number;
  running: number;
  stopped: number;
  unhealthy: number;
  by_stack: Record<string, {
    total: number;
    running: number;
    unhealthy: number;
    hosts: string[];
    services: string[];
  }>;
}

export interface ImageUpdateCheck {
  kind: 'host' | 'cluster';
  host_id?: string;
  cluster_id?: string;
  image: string;
  /** Named by digest: no update check. */
  pinned?: boolean;
  update_available: boolean;
  announce_at?: string;
  newer_tag?: string;
  newer_tag_announce_at?: string;
  min_age_days: number;
  ignored_labels?: string[];
  local_digest?: string;
  remote_digest?: string;
  platform?: string;
  via_host?: boolean;
  checked_at: string;
  error?: string;
  stale?: boolean;
  services?: string[];
}

export interface ImageCheckTarget {
  kind: 'host' | 'cluster';
  id: string;
  name: string;
  checked_at: string;
  offline?: boolean;
  error?: string;
}

export interface ImageUpdateChecks {
  checks: ImageUpdateCheck[];
  targets: ImageCheckTarget[];
  check_every: number;
}

export interface UpdateStatus {
  current_version: string;
  latest_version: string;
  latest_prerelease: boolean;
  channel: 'stable' | 'prerelease';
  update_available: boolean;
  is_dev_build: boolean;
  release_url: string;
  release_notes: string;
  published_at?: string;
  checked_at?: string;
  enabled: boolean;
  error?: string;
  severity?: 'security' | 'recommended' | 'normal';
  security?: string[];
}

export interface UpdateResult {
  status: 'updated' | 'refused' | 'rolled_back' | 'failed';
  from: string;
  to?: string;
  step?: string;
  reason?: string;
  finished: string;
}

export interface UpdateInstallState {
  phase: 'idle' | 'downloading' | 'waiting_for_stacks' | 'applying' | 'failed';
  version?: string;
  error?: string;
  started?: string;
  pending?: boolean;
  unavailable?: 'container' | 'no_updater' | 'unsupported';
  last_result?: UpdateResult;
}

// UnitRewriteState says which local backup directories the service can
// write to, and whether a restart to allow the read-only ones is pending.
export interface UnitRewriteState {
  phase: 'idle' | 'waiting_for_stacks' | 'restarting' | 'failed';
  error?: string;
  restart_pending: boolean;
  unavailable?: 'container' | 'no_updater' | 'unsupported';
  last_result?: { status: 'done' | 'refused' | 'rolled_back' | 'failed'; step?: string; reason?: string; finished?: string };
  dirs: Array<{ path: string; state: 'writable' | 'read_only' | 'permission_denied' | 'missing' | 'error'; error?: string; in_use: boolean }>;
}

// StackDeployment tracks which host a stack is deployed on (P.7).
export interface StackDeployment {
  stack_name: string;
  target_kind: 'host' | 'cluster';
  target_id: string;
  /** Name of the cluster, for a stack on one. */
  target_name?: string;
  host_id: string;
  host_name?: string;
  status: 'deployed' | 'stopped' | 'migrating' | 'delete_pending';
  deployed_at: string;
  updated_at: string;
}

export interface StackListEntry {
  name: string;
  compose_path: string;
  deployment?: StackDeployment;
  // Host the stack was created for; applies until it is deployed.
  target_host?: string;
  // "needs_recovery" when compose.yaml is missing/empty but a
  // deployment row or running containers still exist. UI groups these
  // under "needs attention" and routes to the recovery panel.
  status?: 'ok' | 'needs_recovery';
  // Optional summary fields the host-detail editorial UI references.
  // Populated by ListStacks since 2026-05-29: containers is the count
  // of running containers labeled with the compose project on the
  // local host (remote-only stacks stay 0 pending the multi-host
  // batch). has_volumes is a cheap top-level `volumes:` scan of the
  // compose file.
  containers?: number;
  has_volumes?: boolean;
  // A git commit whose auto-deploy found the stack busy.
  pending_deploy?: GitPendingDeploy;
  // Set for a stack left without a host at the upgrade.
  hostless?: StackHostless;
}

export interface StackHostless {
  reason: 'several_hosts' | 'no_host' | 'deployed_elsewhere' | 'listing_failed';
  // Where its containers run, or for listing_failed the hosts that could not be listed.
  hosts: Array<{ id: string; name: string }>;
}

export interface GitPendingDeploy {
  sha: string;
  // Operation that held the stack at the last attempt, e.g. "image update".
  operation: string;
  since: string;
}

export interface DiscoveredStackService {
  name: string;
  container_id: string;
  container_name?: string;
  state: string;
  image?: string;
}

export interface DiscoveredStack {
  project_name: string;
  host_id: string;
  host_name: string;
  service_count: number;
  services: DiscoveredStackService[];
  first_seen?: string;
}

export interface StackAdoptInput {
  name: string;
  host_id: string;
  compose: string;
  env?: string;
  // base64-encoded tar.gz of supporting files. The web UI only does
  // metadata-only adoption (no bundle) — full bundle adoption requires
  // the local filesystem which only dmctl has access to.
  bundle?: string;
  accepted_warnings?: string[];
  // Take .env and the referenced files from the project folder as the
  // preview with this sum showed them.
  from_project?: { with_env: boolean; sum: string };
}

export interface StackProjectFile {
  path: string;
  size: number;
  sha256: string;
}

export interface StackAdoptPreview {
  dir: string;
  compose: string;
  compose_files: StackProjectFile[];
  has_env: boolean;
  env?: Array<{ key: string; value?: string; secret?: boolean }>;
  env_unreadable?: boolean;
  files: StackProjectFile[] | null;
  skipped: Array<{ path: string; reason: string }> | null;
  sum: string;
}

export interface StackAdoptResult {
  name: string;
  host_id: string;
  bound_containers: number;
  warnings?: string[];
  drift_services?: string[];
}

// Scaling (P.8)
export interface ScaleCheck {
  service: string;
  current_replicas: number;
  has_container_name: boolean;
  has_hard_port: boolean;
  hard_port_detail?: string;
  is_stateful: boolean;
  stateful_image?: string;
  has_volumes: boolean;
}

export interface ScaleResult {
  service: string;
  previous: number;
  current: number;
  created: number;
  removed: number;
  /** Stacks on a Swarm cluster: the compose file's deploy.replicas, which the next deploy applies. */
  file_replicas?: number;
}

export interface ScalingConfig {
  enabled: boolean;
  rules: ScalingRule[];
}

export interface ScalingRule {
  service: string;
  min_replicas: number;
  max_replicas: number;
  scale_up: ThresholdConfig;
  scale_down: ThresholdConfig;
  cooldown_seconds: number;
  cpu_unit?: 'host' | 'core';
}

export interface ThresholdConfig {
  metric: 'cpu' | 'memory';
  threshold_percent: number;
  duration_seconds: number;
}

// Deploy history + rollback (P.12.6)
export interface DeployHistoryService {
  service: string;
  image: string;
}

export interface DeployHistoryEntry {
  id: number;
  /** Per-stack version counter (1, 2, 3, …) — what the UI should show. */
  version: number;
  stack_name: string;
  host_id: string;
  compose_yaml?: string; // only populated on the single-entry GET
  /** Override (compose.<environment>.yaml) applied on top of compose_yaml. */
  environment?: string;
  services?: DeployHistoryService[];
  note?: string;
  deployed_by?: string;
  deployed_by_name?: string;
  deployed_at: string;
  // P.12.6 extensions — nullable on legacy rows from before migration 051.
  success?: boolean | null;
  duration_ms?: number | null;
  git_commit_sha?: string;
  error_message?: string;
}

export interface RollbackResult {
  rolled_back_to: number;
  deployed_at_orig?: string;
  result: { stack: string; services: Array<{ name: string; container_id: string; image: string }> };
}

// Stack dependencies (P.12.7)
export interface StackDependencies {
  stack_name: string;
  depends_on: string[];
  dependents: string[];
}

export interface SwarmPreviewFinding {
  service?: string;
  key: string;
  message: string;
  hint?: string;
  code?: string;
}

export interface SwarmPreview {
  stack: string;
  cluster_id: string;
  environment?: string;
  deployable: boolean;
  refusals: SwarmPreviewFinding[];
  warnings: SwarmPreviewFinding[];
  services: Array<Record<string, unknown> & { Name?: string }>;
  networks: Array<Record<string, unknown> & { Name?: string }>;
  external_networks: string[];
  objects: SwarmObjectPlan[];
  modified_outside: string[];
  modified_links?: StackLink[];
  confirm_token?: string;
  plan_hash?: string;
  prune?: SwarmPrune;
  prune_unknown?: string;
  changed_outside: SwarmChangedService[];
  changed_outside_unknown?: string;
  changed_outside_file?: boolean;
}

// A secret or config the stack owns, as a deploy writes it. Never a value;
// size is set for configs only.
export interface SwarmObjectPlan {
  kind: 'secret' | 'config';
  key: string;
  name: string;
  status?: 'new' | 'unchanged' | 'new_version';
  size?: number;
  services: string[];
}

// One way a running Swarm service differs from what Dockmesh deployed.
// Env variables and labels come by key only.
export interface SwarmChange {
  field: string;
  from?: string;
  to?: string;
  added?: string[];
  removed?: string[];
  changed?: string[];
}

export interface SwarmChangedService {
  name: string;
  service: string;
  id: string;
  spec_changed: boolean;
  replicas_changed: boolean;
  unmarked?: boolean;
  changes: SwarmChange[];
}

export interface SwarmChanges {
  stack: string;
  cluster_id: string;
  services: SwarmChangedService[];
  file_changed?: boolean;
  unknown?: string;
}

export interface SwarmKeepLivePreview {
  stack: string;
  cluster_id: string;
  services: string[];
  compose: string;
  current_compose: string;
  env_keys: string[];
  not_carried: SwarmPreviewFinding[];
  plan_hash: string;
}

export interface SwarmPrune {
  services: string[];
  networks: string[];
}

export interface SwarmWriteResult {
  name: string;
  id?: string;
  action: 'created' | 'updated' | 'exists' | 'removed' | 'missing' | 'failed' | 'unknown';
  error?: string;
  warnings?: string[];
}

export interface SwarmDeployResult {
  stack: string;
  cluster_id: string;
  manager: string;
  outcome: 'applied' | 'partial' | 'unknown';
  checked_via?: string;
  error?: string;
  networks: SwarmWriteResult[];
  secrets: SwarmWriteResult[];
  configs: SwarmWriteResult[];
  services: Array<SwarmWriteResult & { applied?: boolean; running_tasks: number; desired_tasks: number; update_state?: string }>;
  warnings: SwarmPreviewFinding[];
  pruned?: { services: SwarmWriteResult[]; networks: SwarmWriteResult[] };
  not_pruned?: SwarmPrune;
  prune_error?: string;
}

// Resources that a stack delete would touch (networks / volumes / images).
// External volumes and images still used by other projects are already
// filtered out of the plan.
export interface StackCleanupPlan {
  networks: string[];
  volumes: string[];
  images: string[];
  skipped_external?: string[];
  skipped_in_use?: string[];
}

// What deleting a stack on a Swarm cluster removes there; kept is what
// Dockmesh didn't create.
export interface ClusterStackRemoval {
  cluster_id: string;
  services: string[];
  networks: string[];
  secrets: string[];
  configs: string[];
  kept: string[];
  cluster_removed?: boolean;
}

export interface StackCleanupResult {
  networks: string[];
  volumes: string[];
  images: string[];
  errors?: string[];
}

export interface StackCleanupDeleteResult {
  cleanup?: StackCleanupResult | null;
  cleanup_error?: string;
  // Set on 202: the stack's agent is offline and the delete waits for it.
  pending_host_id?: string;
  pending_host_name?: string;
  // Set when the stack's Swarm cluster is no longer in Dockmesh.
  cluster_removed?: boolean;
}

// A link or special file in a stack folder that a save replaced with a
// regular file; target is empty for a special file.
export interface ReplacedLink {
  file: string;
  target?: string;
}

// A stack file that is a link, with the file it leads to. stack names the
// other stack whose folder holds that file; a blocked link is never followed.
export interface StackLink {
  file: string;
  target: string;
  stack?: string;
  blocked?: boolean;
}

export interface StackDetail {
  name: string;
  compose: string;
  env?: string;
  compose_version?: string;
  env_version?: string;
  env_hidden?: boolean;
  status?: 'ok' | 'needs_recovery';
  modified_outside?: string[];
  replaced_links?: ReplacedLink[];
  held_links?: StackLink[];
  held_links_token?: string;
  scaler_paused?: ScalerPause;
  writable_stack_dir_mounts?: StackDirMount[];
  swarm_name_warnings?: string[];
  compose_warnings?: ComposeKeyWarning[];
  replicas_kept?: boolean;
  replicas_from_file?: boolean;
  env_reading?: EnvReading;
  env_reading_keys?: string[];
  env_unreadable?: boolean;
  env_readings_unchecked?: boolean;
}

// How a stack's .env is read for ${VAR}: like docker compose, or the
// literal reading upgraded stacks keep until someone switches.
export type EnvReading = 'compose' | 'legacy';

export interface EnvImportRow {
  key: string;
  status: 'new' | 'same' | 'changed';
  secret?: boolean;
  value?: string;
  current?: string;
}

export interface EnvImportPreview {
  rows: EnvImportRow[];
  env_version: string;
  env_reading: EnvReading;
}

// A compose key a deploy to a host does not apply.
export interface ComposeKeyWarning {
  service?: string;
  key: string;
  message: string;
}

// Why the auto-scaler leaves a stack alone.
export interface ScalerPause {
  reason: 'modified_outside' | 'override_unconfirmed' | 'invalid_rules' | 'file_limit';
  files?: string[];
  override?: string;
  error?: string;
}

// Confirmations a retry sends after 409s the user agreed to: the
// confirm_token of each modified_outside answer (one per stack) and the
// settings_token of a settings_now_apply answer.
export interface Confirmations {
  external: string[];
  settings: string;
}

export function noConfirmations(): Confirmations {
  return { external: [], settings: '' };
}

function setConfirmations(params: URLSearchParams, c?: Confirmations) {
  for (const t of c?.external ?? []) params.append('confirm_external', t);
  if (c?.settings) params.set('settings_confirmed', c.settings);
}

// GET /stacks/{name}/unfinished: a deploy, scale, rolling update or image
// update of the stack that did not finish, and how far it got.
export interface UnfinishedOp {
  unfinished: {
    id: number;
    host_id: string;
    stack: string;
    op: 'deploy' | 'scale' | 'rolling update' | 'image update';
    started_at: string;
    ended_at?: string;
    error?: string;
    running: boolean;
  } | null;
  replaced: number;
  total: number;
  rollback_to?: number;
  rollback_version?: number;
}

function stackQuery(host: string, confirmed?: Confirmations): string {
  const params = new URLSearchParams();
  if (host && host !== 'local') params.set('host', host);
  setConfirmations(params, confirmed);
  return params.toString() ? '?' + params.toString() : '';
}

// Result of POST /stacks/{name}/recover — the reconstructed compose
// has already been written to disk; the response contains the new
// stack detail (compose, env) plus a list of human-readable warnings
// the operator should review before redeploying.
export interface StackRecoverResult {
  stack: StackDetail;
  warnings?: string[];
  recovered_from?: {
    host_id: string;
    container_count: number;
    reconstructed_at: string;
  };
}

// Environment overrides (P.12.8)
export interface StackEnvironments {
  stack_name: string;
  active: string;
  available: string[];
}

// Migration (P.9)
export interface Migration {
  id: string;
  stack_name: string;
  source_host_id: string;
  target_host_id: string;
  status: string;
  phase?: string;
  progress?: MigrationProgress;
  started_at?: string;
  completed_at?: string;
  error_message?: string;
  initiated_by: string;
  created_at: string;
}

export interface MigrationProgress {
  current_volume?: string;
  volume_index: number;
  volumes_total: number;
  bytes_total: number;
  bytes_done: number;
  images_pulled: number;
  images_total: number;
  created_volumes?: string[];
  volumes_copied?: { name: string; bytes: number; entries: number }[];
  failed_phase?: string;
  undo?: MigrationUndoStep[];
  purged?: boolean;
}

export type MigrationUndoStep = 'stop_target' | 'remove_target_volumes' | 'keep_target_volumes' | 'restart_source';

// Hook commands a migration would run; digest confirms exactly these.
export interface HookCommands {
  pre_dump?: string;
  post_restore?: string;
  digest: string;
}

export interface PreflightResult {
  passed: boolean;
  hooks?: HookCommands;
  // status 'unknown': could not be evaluated (e.g. an older agent); doesn't block.
  checks: Array<{ name: string; passed: boolean; status?: 'pass' | 'fail' | 'unknown'; detail?: string }>;
}

// Drain Host (P.10)
export interface DrainPlan {
  source_host_id: string;
  source_name: string;
  entries: DrainPlanEntry[];
  feasible: boolean;
}

export interface DrainPlanEntry {
  stack_name: string;
  target_host_id: string;
  target_name: string;
  weight_bytes: number;
  feasible: boolean;
  detail?: string;
  hooks?: HookCommands;
}

export interface Drain {
  id: string;
  source_host_id: string;
  status: string;
  plan: DrainPlanEntry[];
  started_at?: string;
  completed_at?: string;
  initiated_by: string;
  created_at: string;
}

// Roles are levels per area plus extras; access comes from assignments of
// a role on a scope.
export interface CustomRole {
  name: string;
  display: string;
  description?: string;
  builtin: boolean;
  levels: Record<string, string>;
  extras: string[];
  permissions: string[];
  assignments?: number;
}

export type ScopeType = 'global' | 'host' | 'host_tag' | 'stack' | 'cluster';

export interface Scope {
  type: ScopeType;
  host?: string;
  value?: string;
}

export interface Assignment {
  id: number;
  user_id: string;
  role: string;
  scope: Scope;
  source: 'manual' | 'idp';
  via?: string;
  created_at?: string;
  created_by?: string;
  username?: string;
}

export interface RoleLevel {
  key: string;
  label: string;
  items: string[];
}

export interface RoleArea {
  key: string;
  label: string;
  scoped: boolean;
  levels: RoleLevel[];
}

export interface RoleExtra {
  key: string;
  label: string;
  warning: string;
}

export interface RoleCatalog {
  areas: RoleArea[];
  extras: RoleExtra[];
}

// Built-in roles and the catalog come in English; custom roles keep the
// text their author typed, since it is sent back unchanged on save.
function localRole(r: CustomRole): CustomRole {
  if (!r?.builtin) return r;
  return { ...r, display: rbacText(r.display), description: rbacText(r.description) };
}

function localCatalog(c: RoleCatalog): RoleCatalog {
  return {
    ...c,
    areas: c.areas.map((a) => ({
      ...a,
      label: rbacText(a.label),
      levels: a.levels.map((l) => ({ ...l, label: rbacText(l.label), items: l.items.map(rbacText) }))
    })),
    extras: c.extras.map((e) => ({ ...e, label: rbacText(e.label), warning: rbacText(e.warning) }))
  };
}

export interface RoleInput {
  name?: string;
  display: string;
  description?: string;
  levels: Record<string, string>;
  extras: string[];
}

export interface AccessCheckInput {
  user_id: string;
  area?: string;
  level?: string;
  extra?: string;
  host?: string;
  host_tag?: string;
  stack?: string;
}

export interface AccessCheckResult {
  allowed: boolean;
  granted_by?: Assignment;
  closest: Assignment[];
  needed: string;
}

export interface UserRow {
  id: string;
  username: string;
  display_name?: string;
  email?: string;
  source: 'manual' | 'sso';
  mfa_enabled: boolean;
  last_login_at?: string;
  password_changed_at?: string;
  locked_until?: string;
  has_avatar?: boolean;
  assignments: Assignment[];
}

export interface InviteRow {
  id: number;
  role: string;
  scopes: Scope[];
  email_hint?: string;
  expires_at: string;
  used_at?: string;
  created_by: string;
  created_at: string;
}

export interface ApiToken {
  id: number;
  prefix: string;            // e.g. "dmt_A7f3X9c4"
  name: string;
  // Optional restriction on top of the owner's access; "" = none.
  role: string;
  scope?: Scope;
  created_by?: string;       // owning user id
  // Created before tokens were tied to a user: no owner, pinned role.
  legacy: boolean;
  // Owner was deleted; the token no longer authenticates.
  owner_missing?: boolean;
  created_at: string;
  expires_at?: string;
  last_used_at?: string;
  last_used_ip?: string;
  revoked_at?: string;
}

// P.11.7. Password is never returned — `has_password` tells the UI
// whether one is stored so the edit dialog can render
// "leave blank to keep existing".
export interface Registry {
  id: number;
  name: string;
  url: string;
  username?: string;
  has_password: boolean;
  scope_tags?: string[];
  last_tested_at?: string;
  last_test_ok?: boolean;
  last_test_error?: string;
  created_at: string;
  updated_at: string;
}

export interface RegistryInput {
  name: string;
  url: string;
  username?: string;
  password?: string;       // optional on update — empty = keep existing
  clear_password?: boolean; // explicit wipe; takes precedence over password
  scope_tags?: string[];
}

export interface RegistryTestResult {
  ok: boolean;
  status?: string;
  identity?: boolean;
  error?: string;
}

// P.12.4 — backup verification (upload or by-run-id).
export interface BackupVerifyCheck {
  name: string;
  status: 'ok' | 'warn' | 'fail';
  message?: string;
}

export interface BackupVerifyResult {
  filename?: string;
  counts?: { files: number; bytes: number };
  sanity: {
    passed: boolean;
    summary?: string;
    checks: BackupVerifyCheck[];
  };
}

// P.12.1 — sessions + password policy.
export interface Session {
  family_id: string;
  user_agent?: string;
  ip?: string;
  created_at: string;
  last_seen_at?: string;
  expires_at: string;
  revoked_at?: string;
  is_current: boolean;
}

export interface PasswordPolicy {
  min_length: number;
  require_upper: boolean;
  require_lower: boolean;
  require_digit: boolean;
  require_symbol: boolean;
  rotation_days: number;
  lockout_max_attempts: number;
  lockout_duration_minutes: number;
}

// Mirrors auth.SignInConfig — sign-in-flow + session-lifecycle settings.
// The session_* fields are what the Sessions card edits; the booleans
// (allow_local_password etc.) are read-through fields for the SSO
// section's "is local password still enabled" check.
export interface SignInConfig {
  allow_local_password: boolean;
  allow_self_register: boolean;
  auto_create_on_sso: boolean;
  require_tfa_for_admin: boolean;
  session_idle_ttl_min: number;       // 0 = no idle timeout
  session_absolute_ttl_hr: number;    // hard cap on a single session
  session_remember_me_days: number;
  session_max_per_user: number;       // 0 = unlimited
  password_forbid_reuse_count: number;
}

// P.11.16 — agent upgrade policy.
export interface AgentUpgradePolicy {
  mode: 'auto' | 'manual' | 'staged';
  stage_percent?: number;
  stage_gap_sec?: number;
  server_version: string;
  connected_total: number;
  connected_up_to_date: number;
  connected_pending: number;
  last_run_at?: string;
}

export interface AgentUpgradeInput {
  mode: 'auto' | 'manual' | 'staged';
  stage_percent?: number;
  stage_gap_sec?: number;
}

// P.11.14 — audit webhook.
export interface AuditWebhookConfig {
  url?: string;
  has_secret: boolean;
  filter_actions?: string[];
}

export interface AuditWebhookInput {
  url: string;
  secret?: string;
  clear_secret?: boolean;
  filter_actions?: string[];
}

// P.11.13 — audit retention.
export interface AuditRetentionConfig {
  mode: 'forever' | 'days' | 'archive_local' | 'archive_target';
  days?: number;
  target_id?: number;
  local_dir?: string;
}

export interface AuditRetentionPreview {
  mode: string;
  cutoff_at?: string;
  would_prune: number;
  total_rows: number;
  oldest_at?: string;
}

export interface AuditRetentionResult {
  mode: string;
  cutoff_at?: string;
  pruned: number;
  archived?: boolean;
  archive_path?: string;
  bridge_row_id?: number;
  duration_ms: number;
}

// P.11.12 — stack templates.
export interface StackTemplateParam {
  name: string;
  description?: string;
  type?: 'string' | 'number' | 'bool' | 'secret';
  default?: string;
  secret?: boolean;
  enum?: string[];
  pattern?: string;
  required?: boolean;
}

export interface StackTemplate {
  id: number;
  slug: string;
  name: string;
  description?: string;
  icon_url?: string;
  compose: string;
  env?: string;
  parameters: StackTemplateParam[];
  author?: string;
  version?: string;
  builtin: boolean;
  created_at: string;
  updated_at: string;
}

export interface StackTemplateInput {
  slug: string;
  name: string;
  description?: string;
  icon_url?: string;
  compose: string;
  env?: string;
  parameters?: StackTemplateParam[];
  author?: string;
  version?: string;
}

export interface TemplateDeployResponse {
  stack: string;
  compose: string;
  values: Record<string, string>;
  deploy_result?: unknown;
}

// P.11.11 — git-backed stacks.
export interface EnvDrift {
  new_from_repo?: string[];
  new_from_compose?: string[];
  user_only?: string[];
}

export interface StackGitSource {
  stack_name: string;
  repo_url: string;
  branch: string;
  path_in_repo: string;
  auth_kind: 'none' | 'http' | 'ssh';
  username?: string;
  has_password: boolean;
  has_ssh_key: boolean;
  auto_deploy: boolean;
  poll_interval_sec: number;
  has_webhook_secret: boolean;
  last_sync_sha?: string;
  last_sync_at?: string;
  last_sync_error?: string;
  last_env_drift?: EnvDrift;
  pending_deploy?: GitPendingDeploy;
  // Folders the agent installer moved to the agent; syncs don't update them.
  moved_folders?: string[];
  created_at: string;
  updated_at: string;
}

export interface StackGitSourceInput {
  repo_url: string;
  branch?: string;
  path_in_repo?: string;
  auth_kind?: 'none' | 'http' | 'ssh';
  username?: string;
  password?: string;
  clear_password?: boolean;
  ssh_key?: string;
  clear_ssh_key?: boolean;
  auto_deploy?: boolean;
  poll_interval_sec?: number;
  webhook_secret?: string;
  clear_webhook_secret?: boolean;
}

export interface StackGitSyncResult {
  old_sha?: string;
  new_sha: string;
  changed: boolean;
  deployed?: boolean;
  deploy_result?: unknown;
  env_drift?: EnvDrift;
  duration_ms: number;
}

export interface StackFromGitResult {
  source: StackGitSource;
  sync_ok: boolean;
  sync?: StackGitSyncResult;
  sync_error?: string;
  stack?: unknown;
}

// P.11.8 — volume content browsing.
export interface VolumeEntry {
  name: string;
  type: 'file' | 'dir' | 'symlink';
  size: number;
  mode: string;
  mod_time: string;
  link_dest?: string;
}

export interface VolumeFileResult {
  content: string; // base64 (Go []byte marshals to base64)
  size: number;
  truncated: boolean;
  binary: boolean;
}

export interface SystemMetrics {
  cpu_percent: number;
  cpu_cores: number;
  cpu_used_cores: number;
  mem_percent: number;
  mem_total: number;
  mem_used: number;
  disk_percent: number;
  disk_total: number;
  disk_used: number;
  disk_path: string;
  uptime_seconds: number;
  // Per-filesystem breakdown, fullest first; disk_* then describe the
  // fullest mount holding Docker, containerd, stacks or Dockmesh data.
  mounts?: DiskMount[];
  // Set for agents too old to report per-mount usage.
  mounts_unsupported?: boolean;
  // Present only when Docker's configured resource limits differ from
  // raw host hardware — most commonly on macOS / Windows where Docker
  // Desktop caps the VM at some fraction of the Mac's cores + RAM.
  // When `docker_limited` is true, the primary `cpu_cores` / `mem_total`
  // fields reflect Docker's allocation, and `host_cpu_cores` /
  // `host_mem_total` carry the raw hardware numbers so the dashboard
  // can show both ("8 GB of 64 GB host RAM allocated to Docker").
  docker_limited?: boolean;
  host_cpu_percent?: number;
  host_cpu_cores?: number;
  host_cpu_used_cores?: number;
  host_mem_percent?: number;
  host_mem_total?: number;
  host_mem_used?: number;
}

// FanOutResponse is the shape returned by list endpoints when called
// with ?host=all. Per-row host metadata (host_id / host_name) is
// flattened into each item via backend struct embedding, and any
// hosts that failed or timed out are reported under unreachable_hosts
// so the frontend can render a "showing N of M hosts" banner.
export interface FanOutResponse<T> {
  items: Array<T & { host_id: string; host_name: string }>;
  unreachable_hosts: Array<{ host_id: string; host_name: string; reason: string }>;
}

// "?host=<id>" for a host other than the server's own, else "".
function hostQs(host: string): string {
  return host && host !== 'local' ? '?host=' + encodeURIComponent(host) : '';
}

// isFanOut narrows a list response returned by one of the ?host=all
// endpoints. Single-host responses return a bare array; the FanOutResponse
// shape is the wrapper object. Pages that call the list with either mode
// use this to branch on shape without a second query.
//
// Not generic over T because TypeScript's union-narrowing can't cross
// a generic instantiation boundary — narrowing
// `any[] | FanOutResponse<any>` via `isFanOut<Container>` leaves the
// else branch as `any[] | FanOutResponse<any>` instead of `any[]`.
// The non-generic form narrows cleanly.
export function isFanOut(r: unknown): r is FanOutResponse<any> {
  return typeof r === 'object' && r !== null && 'items' in r && 'unreachable_hosts' in r;
}

export interface Agent {
  id: string;
  name: string;
  status: 'pending' | 'online' | 'offline' | 'removed' | 'revoked';
  version?: string;
  os?: string;
  arch?: string;
  hostname?: string;
  docker_version?: string;
  cert_fingerprint?: string;
  last_seen_at?: string;
  online_since?: string;
  cert_expires_at?: string;
  protocol_version?: number;
  update_recommended?: boolean;
  layout?: 'legacy' | 'managed';
  rerun_command?: string;
  stacks_dirs?: AgentStacksDir[];
  // The host is "Waiting for setup" and refuses deploys.
  needs_setup?: boolean;
  stacks_dir?: AgentStacksDirRequest;
  data_dir?: string;
  run_user?: string;
  created_at: string;
  updated_at: string;
}

export interface StacksDirCheck {
  path: string;
  status: 'ok' | 'warn' | 'fail';
  issue?: string;
  message: string;
  command?: string;
  will_create?: boolean;
  fs_type?: string;
  total_bytes?: number;
  free_bytes?: number;
}

export interface StacksDirDisk {
  mountpoint: string;
  fs_type: string;
  total_bytes: number;
  free_bytes: number;
  suggested: string;
  usable: boolean;
  reason?: string;
}

export interface AgentStacksDirRequest {
  path: string;
  status: 'pending' | 'applied' | 'refused';
  error?: string;
}

export interface AgentStacksDir {
  path: string;
  current: boolean;
  stacks: number;
}

export interface AgentCreateResult {
  agent: Agent;
  token: string;
  token_expires_at: string;
  enroll_url: string;
  agent_url: string;
  ca_fingerprint: string;
  install_hint: string;
  behind_proxy?: boolean;
}

export interface AgentReachabilityCheck {
  id: 'listener' | 'url' | 'cert' | 'dns' | 'connect' | 'tls';
  status: 'ok' | 'warn' | 'fail' | 'skip';
  message: string;
}

export interface AgentReachability {
  base_url: string;
  base_source: 'env' | 'setting' | 'default';
  agent_url: string;
  agent_source: 'env' | 'setting' | 'derived';
  listener_enabled: boolean;
  cert_sans: string[] | null;
  resolved_ips: string[] | null;
  checks: AgentReachabilityCheck[] | null;
  ok: boolean;
}

export interface TopoNetwork {
  id: string;
  name: string;
  driver: string;
  scope: string;
  internal: boolean;
  system: boolean;
  stack?: string;
}

export interface TopoContainer {
  id: string;
  name: string;
  state: string;
  image: string;
  stack?: string;
  ports?: TopoPort[];
  /** Running/desired tasks, set when the node is a Swarm service. */
  tasks?: string;
}

export interface TopoPort {
  host_port: number;
  container_port: number;
  protocol: string;
}

export interface TopoLink {
  network_id: string;
  container_id?: string;
  service_id?: string;
  ipv4?: string;
  aliases?: string[];
}

export interface TopoTarget {
  kind: 'host' | 'cluster';
  id: string;
  name: string;
}

export interface Topology {
  target: TopoTarget;
  networks: TopoNetwork[];
  containers: TopoContainer[];
  links: TopoLink[];
  services?: TopoService[];
  truncated?: boolean;
}

/** A Swarm service in a cluster graph. */
export interface TopoService {
  id: string;
  name: string;
  image?: string;
  mode: string;
  running_tasks: number;
  desired_tasks: number;
  stack?: string;
  ports?: { protocol?: string; target_port: number; published_port?: number; publish_mode?: string }[];
}

export interface BackupTarget {
  id: number;
  name: string;
  type: string;
  config: any;
  status: string;
  total_bytes: number;
  used_bytes: number;
  free_bytes: number;
  last_checked_at?: string;
  job_count?: number;
  /** Set when stored credentials can't be decrypted; enter them again. */
  credentials_error?: string;
  created_at: string;
  updated_at: string;
  // Set in the answer to an update that moved the target.
  runs_at_previous_location?: number;
}

// targetUsage tells whoever edits a shared target what the change affects.
export function targetUsage(jobCount: number): string {
  if (jobCount === 0) return m.lead_target_usage_none();
  return m.lead_target_usage({ count: jobCount });
}

export interface BackupSource {
  type: 'volume' | 'stack' | 'system';
  name: string;
}

export interface BackupHook {
  container: string;
  // Cluster jobs: the Swarm service whose tasks run the hook.
  service?: string;
  cmd: string[];
}

export interface BackupJob {
  id: number;
  name: string;
  host_id?: string;
  /** Set on jobs that back up a Swarm stack or volume across a cluster. */
  cluster_id: string;
  shared_volumes: string[];
  /** Cluster stack jobs: scale the services to 0 during each run. */
  stop_services?: boolean;
  target_id?: number;
  target_type: string;
  target_config: any;
  sources: BackupSource[];
  schedule: string;
  retention_count: number;
  retention_days: number;
  encrypt: boolean;
  pre_hooks: BackupHook[];
  post_hooks: BackupHook[];
  enabled: boolean;
  // P.13.2: true when this job was auto-created by an older dockmesh
  // version and the operator hasn't yet confirmed Keep / Disable.
  needs_review?: boolean;
  review_reason?: string;
  last_run_at?: string;
  next_run_at?: string;
  created_at: string;
  updated_at: string;
  // Set in the answer to an update that moved the job to another target.
  runs_at_previous_location?: number;
}

export interface BackupHost {
  id: string;
  name: string;
  kind: 'local' | 'agent' | 'cluster';
  status: string;
  can_create: boolean;
  can_update: boolean;
}

export interface BackupJobInput {
  name: string;
  host_id?: string;
  cluster_id?: string;
  shared_volumes?: string[];
  stop_services?: boolean;
  // A saved target; without it target_type/target_config are saved as a
  // new target named after the job.
  target_id?: number;
  target_type: string;
  target_config: any;
  sources: BackupSource[];
  schedule: string;
  retention_count: number;
  retention_days: number;
  encrypt: boolean;
  pre_hooks: BackupHook[];
  post_hooks: BackupHook[];
  enabled: boolean;
}

export interface BackupRun {
  id: number;
  job_id: number;
  job_name: string;
  host_id?: string;
  status: string;
  started_at: string;
  finished_at?: string;
  size_bytes: number;
  target_path?: string;
  sha256?: string;
  encrypted: boolean;
  error?: string;
  sources: BackupSource[];
  pruned_at?: string;
  // Set when the archive was looked for on a reachable target and was not
  // there; the reason only comes with getRun.
  archive_missing_at?: string;
  archive_missing_reason?: string;
  target_id?: number;
  /** Cluster a run of a cluster job read its copies from. */
  cluster_id?: string;
  /** Every volume copy in the archive; only in getRun of a cluster run. */
  copies?: BackupRunCopy[];
}

export interface BackupRunCopy {
  volume: string;
  class: 'shared' | 'local';
  node_id?: string;
  node_name?: string;
  host_id?: string;
  entry: string;
  size_bytes: number;
  sha256?: string;
}

/** Where the volumes of a cluster job live, as a run would read them. */
export interface BackupClusterPlan {
  cluster_id: string;
  stack?: string;
  volumes: {
    name: string;
    class: 'shared' | 'local';
    services: string[];
    copies: { node_id: string; node_name: string; host_id: string; entry: string }[];
  }[];
  warnings: string[];
  blockers: { code: 'node_without_agent' | 'agent_offline' | 'volume_missing'; volume: string; node_id?: string; node_name?: string; message: string }[];
}

export interface StagedRestore {
  staged_at: string;
  source: string;
  files: number;
  bytes: number;
  prev_dir?: string;
  prev_stacks?: string;
}

// A copy of the files a system restore replaced, kept on the server.
export interface RestoreLeftover {
  path: string;
  restored_at: string;
  bytes: number;
}

export interface StageSystemRestoreResult {
  staged?: StagedRestore;
  counts?: { files: number; bytes: number };
  sanity?: { passed: boolean; summary?: string; checks: { name: string; status: string; message?: string }[] };
}

// uploadSystemBackup posts a system backup (and optional key file) as
// multipart. 422 carries the failed restore checks, so it is returned.
export async function uploadSystemBackup(
  url: string,
  file: File,
  key?: File | null,
  token?: string | null
): Promise<StageSystemRestoreResult & { error?: string }> {
  const form = new FormData();
  form.append('file', file);
  if (key) form.append('key', key);
  const headers: Record<string, string> = {};
  if (token) headers.Authorization = `Bearer ${token}`;
  const res = await fetch(url, { method: 'POST', headers, body: form });
  const data = await res.json().catch(() => ({}));
  if (!res.ok && !(res.status === 422 && data?.sanity)) throw new ApiError(apiErrorText(data?.code, res.status, data?.error ?? res.statusText), res.status);
  return data;
}

export interface BackupRestoreOptions {
  dest_volume?: string;
  target_stack?: string;
  host_id?: string;
  mode?: 'merge' | 'replace';
  // Confirms restoring a run without a recorded checksum.
  accept_unverified?: boolean;
  // Cluster runs: copy and node per volume.
  volumes?: BackupClusterVolumeChoice[];
}

export interface BackupClusterVolumeChoice {
  volume: string;
  copy_node?: string;
  node?: string;
}

/** Which copy of each volume of a cluster run a restore takes, and where to. */
export interface BackupClusterRestorePlan {
  cluster_id: string;
  stack?: string;
  nodes: { node_id: string; node_name: string; host_id: string }[];
  volumes: {
    volume: string;
    dest: string;
    class: 'shared' | 'local';
    copies: BackupRunCopy[];
    copy_node: string;
    node: string;
    node_name?: string;
    skipped?: string;
    services: string[];
    // Stack of the services that mount the volume.
    stack?: string;
    in_use: string[];
    exists: boolean;
    placement_warning?: string;
    constraint?: string;
    problem?: string;
  }[];
}

export interface BackupRestoreReport {
  kind: 'volume' | 'stack';
  stack_name?: string;
  host_id: string;
  cluster_id?: string;
  copies?: { volume: string; from_node?: string; node: string; node_name: string; created?: boolean }[];
  mode: 'merge' | 'replace';
  files_restored: string[];
  volumes_restored: string[];
  warnings?: string[];
}

// runRestorable mirrors the server: the archive exists and is complete.
export function runRestorable(r: BackupRun): boolean {
  return (r.status === 'success' || r.status === 'success_with_warnings') && !r.pruned_at && !r.archive_missing_at;
}

export interface DiskMount {
  mount_point: string;
  fs_type: string;
  total: number;
  used: number;
  percent: number;
  roles?: string[];
  error?: string;
}

export interface NotificationChannel {
  id: number;
  type: string;
  name: string;
  config: any;
  enabled: boolean;
  mute_schedule?: string;
  last_sent_at?: string;
  last_error?: string;
  last_error_at?: string;
  created_at: string;
  updated_at: string;
}

export interface AlertRule {
  id: number;
  name: string;
  kind?: string;
  container_filter: string;
  scope_host?: string;
  scope_tag?: string;
  scope_stack?: string;
  mute_schedule?: string;
  metric: string;
  /** CPU rules only: "host" = share of the whole host, "core" = 100 per busy core. */
  cpu_unit?: 'host' | 'core' | '';
  operator: string;
  threshold: number;
  duration_seconds: number;
  channel_ids: number[];
  enabled: boolean;
  severity: string;
  cooldown_seconds: number;
  muted_until?: string;
  // Built-in rules (P.11.5) ship with the server. UI disables delete,
  // keeps edit + enable/disable available so admins can tune thresholds
  // or silence the rule without removing the baseline coverage.
  builtin: boolean;
  firing_since?: string;
  last_triggered_at?: string;
  last_resolved_at?: string;
  created_at: string;
  updated_at: string;
}

export interface AlertRuleInput {
  name: string;
  kind?: string;
  container_filter: string;
  scope_host?: string;
  scope_tag?: string;
  scope_stack?: string;
  mute_schedule?: string;
  metric: string;
  /** CPU rules only: "host" = share of the whole host, "core" = 100 per busy core. */
  cpu_unit?: 'host' | 'core' | '';
  operator: string;
  threshold: number;
  duration_seconds: number;
  channel_ids: number[];
  enabled: boolean;
  severity: string;
  cooldown_seconds: number;
  muted_until?: string;
}

export interface AlertHistoryEntry {
  id: number;
  rule_id: number;
  rule_name: string;
  container_name: string;
  status: string;
  message: string;
  value: number;
  threshold: number;
  kind?: string;
  host_id?: string;
  notified: boolean;
  /** Repeats of a one-shot alert inside the cooldown counted on this entry. */
  repeats?: number;
  occurred_at: string;
}

export interface OIDCProvider {
  id: number;
  slug: string;
  display_name: string;
  issuer_url: string;
  client_id: string;
  scopes: string;
  group_claim?: string;
  group_mappings?: Array<{ group_value: string; role_name: string; scope?: Scope }>;
  default_role: string;
  allow_email_link?: boolean;
  enabled: boolean;
  created_at: string;
  updated_at: string;
}

export interface OIDCProviderInput {
  slug: string;
  display_name: string;
  issuer_url: string;
  client_id: string;
  client_secret: string;
  scopes: string;
  group_claim?: string;
  group_mappings?: Array<{ group_value: string; role_name: string; scope?: Scope }>;
  default_role: string;
  allow_email_link?: boolean;
  enabled: boolean;
}

// Notification Center (bell icon). Per-user feed; broadcast rows have
// user_id empty. Kind is a stable string the UI maps to icon+filter;
// severity drives badge color.
export type NotificationKind =
  | 'deploy.ok' | 'deploy.fail'
  | 'alert.fire'
  | 'backup.ok' | 'backup.fail'
  | 'image.update' | 'agent.offline' | 'system.upgrade';

export type NotificationSeverity = 'info' | 'success' | 'warning' | 'error';

export interface NotificationItem {
  id: number;
  user_id?: string;
  kind: NotificationKind | string;
  severity: NotificationSeverity;
  title: string;
  body?: string;
  link?: string;
  read_at?: string;
  created_at: string;
}

// Action-required notices: open conditions someone has to act on, shown
// in the banner or in Needs attention until the server resolves them.
export type NoticeSeverity = 'info' | 'warning' | 'critical';

export interface Notice {
  id: number;
  key: string;
  severity: NoticeSeverity;
  title: string;
  body?: string;
  link?: string;
  created_at: string;
  blocking: boolean;
  dismissible: boolean;
  dismissed: boolean;
  hidden_until?: string;
}

// SAML / LDAP / OAuth2 — Tier C SSO. Field names match
// internal/saml/ldapauth/oauth2auth packages exactly so we don't have
// a translation layer in api.ts. The {group, role} shape is shared
// with the in-page GroupMapping type in routes/authentication/_types.ts.

export interface GroupMapping {
  group: string;
  role: string;
  scope?: Scope;
}

export interface SAMLProvider {
  id: number;
  slug: string;
  display_name: string;
  entity_id: string;
  sso_url: string;
  slo_url?: string;
  idp_metadata_xml?: string;
  idp_metadata_url?: string;
  metadata_fetched_at?: string;
  metadata_error?: string;
  sp_entity_id?: string;
  signing_cert_pem?: string;
  encryption_cert_pem?: string;
  idp_cert_pem?: string;
  nameid_format: string;
  subject_attribute?: string;
  username_attribute: string;
  email_attribute: string;
  groups_attribute: string;
  groups_delimited?: boolean;
  default_role: string;
  allow_email_link?: boolean;
  group_mappings: GroupMapping[];
  enabled: boolean;
  is_default: boolean;
  last_tested_at?: string;
  last_test_ok?: boolean;
  last_test_error?: string;
  created_at: string;
  updated_at: string;
}

export interface SAMLProviderInput {
  slug: string;
  display_name: string;
  idp_metadata_xml: string;
  idp_metadata_url?: string;
  sp_entity_id?: string;
  signing_cert_pem?: string;
  encryption_cert_pem?: string;
  nameid_format: string;
  subject_attribute?: string;
  username_attribute: string;
  email_attribute: string;
  groups_attribute: string;
  groups_delimited?: boolean;
  default_role: string;
  allow_email_link?: boolean;
  group_mappings?: GroupMapping[];
  enabled: boolean;
  is_default?: boolean;
}

export interface LDAPProvider {
  id: number;
  slug: string;
  display_name: string;
  host: string;
  port: number;
  tls: 'ldaps' | 'starttls' | 'none';
  skip_verify: boolean;
  bind_dn?: string;
  user_search_base: string;
  user_search_filter: string;
  subject_attribute?: string;
  username_attribute: string;
  email_attribute: string;
  group_search_base?: string;
  group_membership_attribute: string;
  default_role: string;
  allow_email_link?: boolean;
  group_mappings: GroupMapping[];
  enabled: boolean;
  is_default: boolean;
  last_tested_at?: string;
  last_test_ok?: boolean;
  last_test_error?: string;
  created_at: string;
  updated_at: string;
}

export interface LDAPProviderInput {
  slug: string;
  display_name: string;
  host: string;
  port: number;
  tls: 'ldaps' | 'starttls' | 'none';
  skip_verify: boolean;
  bind_dn: string;
  bind_password: string;
  user_search_base: string;
  user_search_filter: string;
  subject_attribute?: string;
  username_attribute: string;
  email_attribute: string;
  group_search_base: string;
  group_membership_attribute: string;
  default_role: string;
  allow_email_link?: boolean;
  group_mappings?: GroupMapping[];
  enabled: boolean;
  is_default?: boolean;
}

export interface OAuth2Provider {
  id: number;
  slug: string;
  display_name: string;
  authorization_url: string;
  token_url: string;
  userinfo_url: string;
  client_id: string;
  scopes: string;
  subject_field?: string;
  username_field: string;
  email_field: string;
  groups_field: string;
  default_role: string;
  allow_email_link?: boolean;
  group_mappings: GroupMapping[];
  enabled: boolean;
  is_default: boolean;
  last_tested_at?: string;
  last_test_ok?: boolean;
  last_test_error?: string;
  created_at: string;
  updated_at: string;
}

export interface OAuth2ProviderInput {
  slug: string;
  display_name: string;
  authorization_url: string;
  token_url: string;
  userinfo_url: string;
  client_id: string;
  client_secret: string;
  scopes: string;
  subject_field?: string;
  username_field: string;
  email_field: string;
  groups_field: string;
  default_role: string;
  allow_email_link?: boolean;
  group_mappings?: GroupMapping[];
  enabled: boolean;
  is_default?: boolean;
}

export interface UpdateHistoryEntry {
  id: number;
  container_name: string;
  image_ref: string;
  old_digest: string;
  new_digest: string;
  rollback_tag: string;
  applied_at: string;
  rolled_back_at?: string;
}

// GET /attention: what needs attention in the caller's scope.
export interface AttentionItem {
  id: string;
  kind: string;
  severity: 'critical' | 'warning' | 'info';
  title: string;
  detail?: string;
  title_key?: string;
  detail_key?: string;
  params?: Record<string, string | number>;
  link: string;
  object: { type: string; id: string; name?: string; host_id?: string };
  since?: string;
}

export interface ProxyVersionInfo {
  current: string;
  image: string;
  default: string;
  previous?: string;
  available: Array<{ version: string; image: string }>;
  managed: boolean;
  read_only_reason?: string;
  custom_image?: string;
  custom_from_env?: boolean;
}
export type ProxyImageUpdateMode = 'automatic' | 'notify' | 'pinned';
export interface ProxyImageUpdates {
  mode: ProxyImageUpdateMode;
  managed: boolean;
  image: 'official' | 'dockmesh';
  track: string;
  channel: 'stable' | 'canary';
  current: { version: string; digest: string };
  available?: {
    version: string;
    digest: string;
    security: boolean;
    rollout_percent: number;
    rollout_reached: boolean;
  };
  manifest?: { serial: number; issued_at: string; expires_at: string; verified_at: string };
  last_check?: string;
  last_error?: string;
  skipped: Array<{ version: string; digest: string; reason: string; at: string }>;
}
export interface ProxySettings {
  acme_email: string;
  acme_ca: string;
  trusted_proxies: string;
}
export interface ProxyDNSField {
  key: string;
  label: string;
  help: string;
  secret: boolean;
  required: boolean;
  multiline?: boolean;
  method?: string;
}
export interface ProxyDNSMethod {
  key: string;
  label: string;
  token_help: string;
}
export interface ProxyDNSProviderKind {
  key: string;
  label: string;
  token_help: string;
  fields: ProxyDNSField[];
  methods?: ProxyDNSMethod[];
}
export interface ProxyDNSProvider {
  id: number;
  name: string;
  provider: string;
  method?: string;
  config: Record<string, string>;
  secrets_set: string[];
  zone: string;
  wildcards: string[];
  resolvers: string[];
  expires_at?: string;
  secret_changed_by: string;
  secret_changed_at: string;
  used_by: string[];
  created_at?: string;
  updated_at?: string;
}
export interface ProxyDNSProviderInput {
  name: string;
  provider: string;
  config: Record<string, string>;
  secrets: Record<string, string>;
  zone: string;
  wildcards: string[];
  resolvers: string[];
  expires_at: string | null;
}
export interface ProxyDNSTestResult {
  ok: boolean;
  message: string;
  warnings: string[];
}
export interface ProxyCertificate {
  id: number;
  name: string;
  domains: string[];
  subject: string;
  issuer: string;
  chain: number;
  self_signed: boolean;
  not_before: string;
  not_after: string;
  fingerprint: string;
  key_changed_by: string;
  key_changed_at: string;
  used_by: string[];
  created_at?: string;
  updated_at?: string;
}
// On update an empty certificate and key rename only; a certificate alone
// is a renewal with the stored key.
export interface ProxyCertificateInput {
  name: string;
  certificate?: string;
  private_key?: string;
}
export interface ProxyImportSite {
  host: string;
  upstream: string;
  tls_mode: string;
  status: 'ready' | 'partial' | 'skipped';
  unsupported: string[] | null;
  error?: string;
  route_id?: number;
}
export interface ProxyImportResult {
  sites: ProxyImportSite[];
  global_unsupported: string[] | null;
  warnings: string[] | null;
}

// Long-running work the server tracks (internal/operations).
export type OperationStatus = 'queued' | 'running' | 'succeeded' | 'failed' | 'cancelled';
export type OperationStepStatus = 'pending' | 'running' | 'succeeded' | 'failed' | 'skipped' | 'warning' | 'cancelled';
export interface OperationStep {
  key: string;
  label: string;
  status: OperationStepStatus;
  detail?: string;
  // 0..1; absent when the step cannot measure its progress.
  progress?: number;
  started_at?: string;
  finished_at?: string;
}
export interface OperationLogLine {
  ts: string;
  level: 'info' | 'warn' | 'error';
  text: string;
}
export interface Operation {
  id: string;
  kind: 'image.update' | 'backup.run' | 'backup.restore' | 'proxy.site' | string;
  target: string;
  ref?: string;
  group_id?: string;
  host_id?: string;
  stack?: string;
  actor?: string;
  actor_name?: string;
  status: OperationStatus;
  // Set while a cancel request would stop the work now.
  cancellable?: boolean;
  cancel_requested?: boolean;
  error?: string;
  steps: OperationStep[];
  created_at: string;
  started_at?: string;
  finished_at?: string;
  log?: OperationLogLine[];
}

export class ApiError extends Error {
  status: number;
  body?: any;
  constructor(message: string, status: number, body?: any) {
    super(message);
    this.status = status;
    this.body = body;
  }
}

// Sends a request with the current access token. On 401 it waits for the
// shared session refresh and retries once.
async function authFetch(url: string, init: RequestInit = {}): Promise<Response> {
  const send = (token: string | null) => {
    const headers = new Headers(init.headers);
    if (token) headers.set('Authorization', `Bearer ${token}`);
    return fetch(url, { ...init, headers }).catch(() => {
      throw new ApiError(m.apierr_network(), 0);
    });
  };
  const used = auth.accessToken;
  const userId = auth.user?.id;
  const res = await send(used);
  if (res.status !== 401 || !auth.refreshToken) return res;
  // Another caller may already have renewed the token while this one was in flight.
  if (auth.accessToken === used && !(await auth.refresh())) {
    if (auth.isAuthenticated) throw new ApiError(m.apierr_session_renew(), 0);
    return res;
  }
  // Never replay a request under a different account.
  if (auth.user?.id !== userId) return res;
  return send(auth.accessToken);
}

// saveDownload fetches path with the session's bearer token and hands the
// body to the browser as a file; a plain link would carry no token.
async function saveDownload(path: string, filename: string): Promise<void> {
  const res = await authFetch(`${BASE}${path}`);
  if (!res.ok) {
    let msg = `${res.status} ${res.statusText}`;
    let code: unknown;
    try { const body = await res.json(); if (body.error) msg = body.error; code = body.code; } catch { /* ignore */ }
    throw new ApiError(apiErrorText(code, res.status, msg), res.status);
  }
  const blob = await res.blob();
  const url = URL.createObjectURL(blob);
  const a = document.createElement('a');
  a.href = url;
  a.download = filename;
  document.body.appendChild(a);
  a.click();
  document.body.removeChild(a);
  // Revoke after a tick so Safari has a chance to start the download.
  setTimeout(() => URL.revokeObjectURL(url), 1000);
}

export interface LoginResponse {
  access_token?: string;
  refresh_token?: string;
  user?: { id: string; username: string; mfa_enabled?: boolean; permissions?: string[] };
  mfa_required?: boolean;
  mfa_token?: string;
}

// An enabled identity provider as the sign-in page lists it.
export interface PublicProvider {
  slug: string;
  display_name: string;
}

async function request<T>(path: string, init: RequestInit = {}): Promise<T> {
  const headers = new Headers(init.headers);
  if (!headers.has('Content-Type')) headers.set('Content-Type', 'application/json');
  const res = await authFetch(`${BASE}${path}`, { ...init, headers });

  if (!res.ok) throw await responseError(res);
  if (res.status === 204) return undefined as T;
  return res.json() as Promise<T>;
}

async function responseError(res: Response): Promise<ApiError> {
  let msg = `${res.status} ${res.statusText}`;
  let body: any;
  try {
    body = await res.json();
    if (body.error) msg = body.error;
  } catch { /* ignore */ }
  return new ApiError(apiErrorText(body?.code, res.status, msg), res.status, body);
}

// A pull answers 200 with ndjson progress, and reports a failure that
// happens later as an {"error": …} line of that stream.
async function pullImage(image: string, host: string): Promise<void> {
  const res = await authFetch(`${BASE}/images/pull${hostQs(host)}`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ image })
  });
  if (!res.ok) throw await responseError(res);
  for (const line of (await res.text()).split('\n')) {
    if (!line.trim()) continue;
    let event: { error?: string };
    try {
      event = JSON.parse(line);
    } catch {
      continue;
    }
    if (event.error) throw new ApiError(event.error, 502, event);
  }
}

export const api = {
  health: () => request<{ status: string; version: string; docker: boolean }>('/health'),

  auth: {
    // Unified identity-provider list (OIDC + OAuth2 + SAML + LDAP) so
    // the Authentication page can render every kind in one round-trip.
    // `raw` carries the underlying kind-specific record for forms that
    // need it; ignore for plain row rendering.
    providers: () => request<Array<{
      kind: 'oidc' | 'oauth2' | 'saml' | 'ldap';
      id: number;
      slug: string;
      display_name: string;
      enabled: boolean;
      raw?: any;
    }>>('/auth/providers'),
    callbackBase: () =>
      request<{ base_url: string; from_env: boolean; source: 'env' | 'setting' | 'default' }>('/auth/callback-base'),
    login: (username: string, password: string) =>
      request<LoginResponse>('/auth/login', { method: 'POST', body: JSON.stringify({ username, password }) }),
    verifyMFA: (mfaToken: string, code: string) =>
      request<{
        access_token: string;
        refresh_token: string;
        user: { id: string; username: string; mfa_enabled?: boolean; permissions?: string[] };
      }>('/auth/mfa', { method: 'POST', body: JSON.stringify({ mfa_token: mfaToken, code }) }),
    ssoExchange: (code: string) =>
      request<{
        access_token: string;
        refresh_token: string;
        user: { id: string; username: string; mfa_enabled?: boolean; permissions?: string[] };
      }>('/auth/sso/exchange', { method: 'POST', body: JSON.stringify({ code }) }),
    logout: () => {
      const body = auth.refreshToken ? JSON.stringify({ refresh_token: auth.refreshToken }) : '{}';
      return request<void>('/auth/logout', { method: 'POST', body }).finally(() => auth.clear());
    },
    // P.12.1 — session management + policy
    sessions: (includeRevoked = false) =>
      request<Session[]>('/sessions' + (includeRevoked ? '?include_revoked=1' : '')),
    revokeSession: (familyId: string) =>
      request<void>(`/sessions/${encodeURIComponent(familyId)}`, { method: 'DELETE' }),
    // Ends this session too, so its local tokens are dropped.
    revokeAllSessions: () => request<void>('/sessions/revoke-all', { method: 'POST' }).then(() => auth.clear()),
    getPolicy: () => request<PasswordPolicy>('/auth/policy'),
    setPolicy: (p: PasswordPolicy) =>
      request<PasswordPolicy>('/auth/policy', {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(p)
      }),
    getSignInConfig: () => request<SignInConfig>('/auth/signin'),
    setSignInConfig: (c: SignInConfig) =>
      request<SignInConfig>('/auth/signin', {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(c)
      }),
    unlockUser: (id: string) =>
      request<void>(`/users/${encodeURIComponent(id)}/unlock`, { method: 'POST' })
  },

  mfa: {
    enrollStart: () =>
      request<{ secret: string; url: string; qr_data_url: string }>('/mfa/enroll/start', { method: 'POST' }),
    enrollVerify: (code: string) =>
      request<{ recovery_codes: string[] }>('/mfa/enroll/verify', {
        method: 'POST',
        body: JSON.stringify({ code })
      }),
    disable: (code: string) =>
      request<void>('/mfa', { method: 'DELETE', body: JSON.stringify({ code }) }),
    reset: (userId: string) => request<void>(`/users/${userId}/mfa`, { method: 'DELETE' })
  },

  stacks: {
    list: () => request<StackListEntry[]>('/stacks'),
    get: (name: string) => request<StackDetail>(`/stacks/${encodeURIComponent(name)}`),
    create: (name: string, compose: string, env?: string, hostId?: string) =>
      request<{ name: string }>('/stacks', { method: 'POST', body: JSON.stringify({ name, compose, env, host_id: hostId }) }),
    createFromGit: (name: string, git: StackGitSourceInput, hostId?: string) =>
      request<StackFromGitResult>('/stacks/from-git', {
        method: 'POST',
        body: JSON.stringify({ name, git, host_id: hostId })
      }),
    update: (name: string, compose: string, env?: string, opts: { composeVersion?: string; envVersion?: string; force?: boolean } = {}) =>
      request<StackDetail>(`/stacks/${encodeURIComponent(name)}`, {
        method: 'PUT',
        body: JSON.stringify({
          compose,
          env,
          compose_version: opts.composeVersion || undefined,
          env_version: opts.envVersion || undefined,
          force: opts.force || undefined
        })
      }),
    delete: (name: string, opts?: { stop?: boolean; networks?: boolean; volumes?: boolean; images?: boolean; force?: boolean }) => {
      const params = new URLSearchParams();
      if (opts?.stop) params.set('stop', 'true');
      if (opts?.networks) params.set('networks', 'true');
      if (opts?.volumes) params.set('volumes', 'true');
      if (opts?.images) params.set('images', 'true');
      if (opts?.force) params.set('force', 'true');
      const qs = params.toString() ? '?' + params.toString() : '';
      return request<StackCleanupDeleteResult | null>(`/stacks/${encodeURIComponent(name)}${qs}`, { method: 'DELETE' });
    },
    cleanupPreview: (name: string) =>
      request<StackCleanupPlan>(`/stacks/${encodeURIComponent(name)}/cleanup-preview`),
    clusterDeletePreview: (name: string) =>
      request<ClusterStackRemoval>(`/stacks/${encodeURIComponent(name)}/cleanup-preview`),
    swarmPreview: (name: string, cluster: string) =>
      request<SwarmPreview>(`/stacks/${encodeURIComponent(name)}/swarm-preview?cluster=${encodeURIComponent(cluster)}`),
    swarmDeploy: (name: string, cluster: string, planHash: string, prune: boolean, confirmToken = '', overwriteOutside = false) => {
      const params = new URLSearchParams({ cluster });
      if (confirmToken) params.set('confirm_external', confirmToken);
      return request<SwarmDeployResult>(`/stacks/${encodeURIComponent(name)}/swarm-deploy?${params}`, {
        method: 'POST',
        body: JSON.stringify({ plan_hash: planHash, prune, overwrite_outside: overwriteOutside })
      });
    },
    swarmServices: (name: string) =>
      request<{ stack: string; cluster_id: string; services: SwarmService[]; truncated?: boolean }>(`/stacks/${encodeURIComponent(name)}/swarm-services`),
    swarmChanges: (name: string) => request<SwarmChanges>(`/stacks/${encodeURIComponent(name)}/swarm-changes`),
    swarmKeepLivePreview: (name: string, services: string[] = []) => {
      const params = new URLSearchParams();
      for (const s of services) params.append('service', s);
      const qs = params.toString();
      return request<SwarmKeepLivePreview>(`/stacks/${encodeURIComponent(name)}/swarm-keep-live${qs ? `?${qs}` : ''}`);
    },
    swarmKeepLive: (name: string, planHash: string, services: string[] = []) =>
      request<{ stack: string; cluster_id: string; services: string[] }>(`/stacks/${encodeURIComponent(name)}/swarm-keep-live`, {
        method: 'POST',
        body: JSON.stringify({ plan_hash: planHash, services })
      }),
    swarmImageUpdates: (name: string) => request<SwarmImageCheck>(`/stacks/${encodeURIComponent(name)}/swarm-image-updates`),
    swarmServiceAction: (name: string, service: string, action: 'rollback' | 'resume') =>
      request<SwarmWriteResult & { stack: string; service: string; cluster_id: string; manager: string }>(
        `/stacks/${encodeURIComponent(name)}/swarm-services/${encodeURIComponent(service)}/${action}`,
        { method: 'POST' }
      ),
    // Recovery — when compose.yaml is missing/empty but containers
    // are still running with the project label. Reconstructs the
    // compose from inspect data, returns warnings.
    recover: (name: string) =>
      request<StackRecoverResult>(`/stacks/${encodeURIComponent(name)}/recover`, { method: 'POST' }),
    // Drop a ghost record without touching containers — for when the
    // operator wants to forget the stack but keep workloads running.
    discard: (name: string) =>
      request<void>(`/stacks/${encodeURIComponent(name)}/discard`, { method: 'POST' }),
    // Git source (P.11.11)
    getGitSource: (name: string) =>
      request<StackGitSource>(`/stacks/${encodeURIComponent(name)}/git`),
    configureGitSource: (name: string, input: StackGitSourceInput) =>
      request<{ source: StackGitSource; sync?: StackGitSyncResult; sync_error?: string }>(
        `/stacks/${encodeURIComponent(name)}/git`,
        { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(input) }
      ),
    deleteGitSource: (name: string) =>
      request<void>(`/stacks/${encodeURIComponent(name)}/git`, { method: 'DELETE' }),
    syncGitSource: (name: string) =>
      request<StackGitSyncResult>(`/stacks/${encodeURIComponent(name)}/git/sync`, { method: 'POST' }),
    // Adopt existing compose projects that are running outside dockmesh.
    // Discovery surfaces projects by their com.docker.compose.project label
    // that have no stack dir; adopt writes the compose + supporting files
    // into dockmesh's stacks root and binds the running containers.
    discovered: (host = 'local') => {
      const qs = host && host !== 'local' ? '?host=' + encodeURIComponent(host) : '';
      return request<DiscoveredStack[]>(`/stacks/discovered${qs}`);
    },
    adopt: (input: StackAdoptInput) =>
      request<StackAdoptResult>('/stacks/adopt', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(input)
      }),
    adoptPreview: (name: string, hostId: string, withEnv: boolean) =>
      request<StackAdoptPreview>('/stacks/adopt/preview', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ name, host_id: hostId, with_env: withEnv })
      }),
    deploy: (name: string, host = 'local', environment?: string, confirmed?: Confirmations, recreate = false) => {
      const params = new URLSearchParams();
      if (host && host !== 'local') params.set('host', host);
      if (environment) params.set('environment', environment);
      if (recreate) params.set('recreate', '1');
      setConfirmations(params, confirmed);
      const qs = params.toString() ? '?' + params.toString() : '';
      return request<{
        stack: string;
        services: Array<{ name: string; container_id: string; image: string }>;
        dependencies_deployed?: string[];
        stack_files?: StackFilesReport;
        warnings?: string[];
        compose_warnings?: ComposeKeyWarning[];
      }>(`/stacks/${encodeURIComponent(name)}/deploy${qs}`, { method: 'POST' });
    },
    stop: (name: string, host = 'local') => {
      const qs = host && host !== 'local' ? '?host=' + encodeURIComponent(host) : '';
      return request<void>(`/stacks/${encodeURIComponent(name)}/stop${qs}`, { method: 'POST' });
    },
    unfinished: (name: string, host = 'local') => {
      const qs = host && host !== 'local' ? '?host=' + encodeURIComponent(host) : '';
      return request<UnfinishedOp>(`/stacks/${encodeURIComponent(name)}/unfinished${qs}`);
    },
    status: (name: string, host = 'local') => {
      const qs = host && host !== 'local' ? '?host=' + encodeURIComponent(host) : '';
      return request<Array<{ service: string; container_id: string; state: string; status: string; image: string; adopted?: boolean }>>(
        `/stacks/${encodeURIComponent(name)}/status${qs}`
      );
    },
    // Scaling (P.8)
    listScale: (name: string, host = 'local') => {
      const qs = host && host !== 'local' ? '?host=' + encodeURIComponent(host) : '';
      return request<Array<{ service: string; replicas: number }>>(`/stacks/${encodeURIComponent(name)}/scale${qs}`);
    },
    getScale: (name: string, service: string, host = 'local') => {
      const qs = host && host !== 'local' ? '?host=' + encodeURIComponent(host) : '';
      return request<ScaleCheck>(`/stacks/${encodeURIComponent(name)}/services/${encodeURIComponent(service)}/scale${qs}`);
    },
    scale: (name: string, service: string, replicas: number, force = false, host = 'local', confirmed?: Confirmations) => {
      const qs = stackQuery(host, confirmed);
      return request<ScaleResult>(
        `/stacks/${encodeURIComponent(name)}/services/${encodeURIComponent(service)}/scale${qs}`,
        { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ replicas, force }) }
      );
    },
    // P.12.5b — rolling-replace existing replicas (no replica count change).
    rollingUpdate: (name: string, service: string, opts: {
      order?: 'stop-first' | 'start-first';
      parallelism?: number;
      delay_seconds?: number;
      failure_action?: 'pause' | 'continue' | 'rollback';
    }, host = 'local', confirmed?: Confirmations) => {
      const qs = stackQuery(host, confirmed);
      return request<any>(
        `/stacks/${encodeURIComponent(name)}/services/${encodeURIComponent(service)}/rolling-update${qs}`,
        { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(opts) }
      );
    },
    getScalingRules: (name: string) =>
      request<ScalingConfig>(`/stacks/${encodeURIComponent(name)}/scaling-rules`),
    setScalingRules: (name: string, config: ScalingConfig) =>
      request<ScalingConfig>(`/stacks/${encodeURIComponent(name)}/scaling-rules`, {
        method: 'PUT', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(config)
      }),
    deleteScalingRules: (name: string) =>
      request<void>(`/stacks/${encodeURIComponent(name)}/scaling-rules`, { method: 'DELETE' }),
    // Live deploy progress — polled by the stack-detail UI while a
    // deploy is in flight. Returns null when no deploy is tracked.
    deployProgress: (name: string) =>
      request<unknown | null>(`/stacks/${encodeURIComponent(name)}/deploy/progress`),

    // Deploy history + rollback (P.12.6)
    listDeployments: (name: string, limit = 50) =>
      request<DeployHistoryEntry[]>(`/stacks/${encodeURIComponent(name)}/deployments?limit=${limit}`),
    getDeployment: (name: string, id: number) =>
      request<DeployHistoryEntry>(`/stacks/${encodeURIComponent(name)}/deployments/${id}`),
    rollback: (name: string, id: number, host = 'local', confirmed?: Confirmations) => {
      const qs = stackQuery(host, confirmed);
      return request<RollbackResult>(
        `/stacks/${encodeURIComponent(name)}/deployments/${id}/rollback${qs}`,
        { method: 'POST' }
      );
    },
    // Stack dependencies (P.12.7)
    getDependencies: (name: string) =>
      request<StackDependencies>(`/stacks/${encodeURIComponent(name)}/dependencies`),
    setDependencies: (name: string, dependsOn: string[]) =>
      request<{ stack_name: string; depends_on: string[] }>(
        `/stacks/${encodeURIComponent(name)}/dependencies`,
        { method: 'PUT', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ depends_on: dependsOn }) }
      ),
    // Environment overrides (P.12.8)
    getEnvironments: (name: string) =>
      request<StackEnvironments>(`/stacks/${encodeURIComponent(name)}/environments`),
    setActiveEnvironment: (name: string, active: string) =>
      request<{ stack_name: string; active: string }>(
        `/stacks/${encodeURIComponent(name)}/environments/active`,
        { method: 'PUT', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ active }) }
      ),
    followFileReplicas: (name: string) =>
      request<{ stack_name: string; replicas_kept: boolean }>(
        `/stacks/${encodeURIComponent(name)}/replicas-from-file`,
        { method: 'POST' }
      ),
    setEnvReading: (name: string, reading: EnvReading) =>
      request<{ stack_name: string; env_reading: EnvReading }>(
        `/stacks/${encodeURIComponent(name)}/env-reading`,
        { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ reading }) }
      ),
    confirmLinks: (name: string, token: string) =>
      request<void>(`/stacks/${encodeURIComponent(name)}/links/confirm`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ confirm_token: token })
      }),
    importEnvPreview: (name: string, content: string) =>
      request<EnvImportPreview>(`/stacks/${encodeURIComponent(name)}/env-import`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ content })
      }),
    importEnv: (name: string, content: string, replace: string[], envVersion: string) =>
      request<{ written: string[] }>(`/stacks/${encodeURIComponent(name)}/env-import`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ content, apply: true, replace, env_version: envVersion })
      })
  },

  migrations: {
    list: (limit = 100) => request<Migration[]>(`/migrations?limit=${limit}`),
    active: () => request<Migration[]>('/migrations/active'),
    get: (name: string, id: string) =>
      request<Migration>(`/stacks/${encodeURIComponent(name)}/migrate/${id}`),
    initiate: (name: string, targetHostId: string, confirmed?: Confirmations, confirmHooks?: string) => {
      const params = new URLSearchParams();
      setConfirmations(params, confirmed);
      const qs = params.toString() ? '?' + params.toString() : '';
      return request<Migration>(`/stacks/${encodeURIComponent(name)}/migrate${qs}`, {
        method: 'POST', headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ target_host_id: targetHostId, confirm_hooks: confirmHooks })
      });
    },
    preflight: (name: string, targetHostId: string) =>
      request<PreflightResult>(`/stacks/${encodeURIComponent(name)}/migrate/preflight`, {
        method: 'POST', headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ target_host_id: targetHostId })
      }),
    rollback: (name: string, id: string) =>
      request<void>(`/stacks/${encodeURIComponent(name)}/migrate/${id}/rollback`, { method: 'POST' }),
    purgeSource: (name: string, id: string) =>
      request<void>(`/stacks/${encodeURIComponent(name)}/migrate/${id}/source`, { method: 'DELETE' })
  },

  drains: {
    plan: (hostId: string) =>
      request<DrainPlan>(`/hosts/${encodeURIComponent(hostId)}/drain/plan`, { method: 'POST' }),
    execute: (hostId: string, confirmHooks?: Record<string, string>) =>
      request<Drain>(`/hosts/${encodeURIComponent(hostId)}/drain/execute`, {
        method: 'POST', headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ confirm_hooks: confirmHooks ?? {} })
      }),
    get: (hostId: string, drainId: string) =>
      request<Drain>(`/hosts/${encodeURIComponent(hostId)}/drain/${drainId}`),
    pause: (hostId: string, drainId: string) =>
      request<void>(`/hosts/${encodeURIComponent(hostId)}/drain/${drainId}/pause`, { method: 'POST' }),
    resume: (hostId: string, drainId: string) =>
      request<void>(`/hosts/${encodeURIComponent(hostId)}/drain/${drainId}/resume`, { method: 'POST' }),
    abort: (hostId: string, drainId: string) =>
      request<void>(`/hosts/${encodeURIComponent(hostId)}/drain/${drainId}/abort`, { method: 'POST' })
  },

  roles: {
    list: () => request<CustomRole[]>('/roles').then((rs) => rs.map(localRole)),
    get: (name: string) =>
      request<{ role: CustomRole; assignments: Assignment[] }>(`/roles/${encodeURIComponent(name)}`).then((r) => ({
        ...r,
        role: localRole(r.role)
      })),
    catalog: () => request<RoleCatalog>('/roles/catalog').then(localCatalog),
    create: (role: RoleInput & { name: string }) =>
      request<CustomRole>('/roles', { method: 'POST', body: JSON.stringify(role) }),
    update: (name: string, role: RoleInput) =>
      request<CustomRole>(`/roles/${encodeURIComponent(name)}`, { method: 'PUT', body: JSON.stringify(role) }),
    delete: (name: string) =>
      request<void>(`/roles/${encodeURIComponent(name)}`, { method: 'DELETE' })
  },

  assignments: {
    list: (filter: { user?: string; role?: string } = {}) => {
      const q = new URLSearchParams();
      if (filter.user) q.set('user', filter.user);
      if (filter.role) q.set('role', filter.role);
      const qs = q.toString();
      return request<Assignment[]>('/assignments' + (qs ? '?' + qs : ''));
    },
    create: (input: { user_id: string; role: string; scope: Scope }) =>
      request<Assignment>('/assignments', { method: 'POST', body: JSON.stringify(input) }),
    delete: (id: number) => request<void>(`/assignments/${id}`, { method: 'DELETE' })
  },

  access: {
    check: (input: AccessCheckInput) =>
      request<AccessCheckResult>('/access/check', { method: 'POST', body: JSON.stringify(input) })
  },

  apiTokens: {
    list: () => request<ApiToken[]>('/settings/api-tokens'),
    create: (input: { name: string; role?: string; scope?: Scope; expires_in_days: number }) =>
      request<ApiToken & { token: string }>('/settings/api-tokens', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(input)
      }),
    revoke: (id: number) =>
      request<void>(`/settings/api-tokens/${id}`, { method: 'DELETE' })
  },

  registries: {
    list: () => request<Registry[]>('/settings/registries'),
    create: (input: RegistryInput) =>
      request<Registry>('/settings/registries', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(input)
      }),
    update: (id: number, input: RegistryInput) =>
      request<Registry>(`/settings/registries/${id}`, {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(input)
      }),
    delete: (id: number) =>
      request<void>(`/settings/registries/${id}`, { method: 'DELETE' }),
    test: (id: number) =>
      request<RegistryTestResult>(`/settings/registries/${id}/test`, { method: 'POST' })
  },

  globalEnv: {
    list: () => request<Array<{ id: number; key: string; value: string; group_name: string; encrypted: boolean; created_at: string; updated_at: string }>>('/global-env'),
    create: (data: { key: string; value: string; group_name: string; encrypted?: boolean }) =>
      request<any>('/global-env', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(data) }),
    update: (id: number, data: { key: string; value: string; group_name: string; encrypted?: boolean }) =>
      request<any>(`/global-env/${id}`, { method: 'PUT', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(data) }),
    delete: (id: number) => request<void>(`/global-env/${id}`, { method: 'DELETE' }),
    groups: () => request<string[]>('/global-env/groups')
  },

  templates: {
    list: () => request<StackTemplate[]>('/templates'),
    get: (id: number) => request<StackTemplate>(`/templates/${id}`),
    create: (input: StackTemplateInput) =>
      request<StackTemplate>('/templates', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(input)
      }),
    update: (id: number, input: StackTemplateInput) =>
      request<StackTemplate>(`/templates/${id}`, {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(input)
      }),
    delete: (id: number) => request<void>(`/templates/${id}`, { method: 'DELETE' }),
    deploy: (id: number, payload: { stack_name: string; host_id?: string; values?: Record<string, string> }) =>
      request<TemplateDeployResponse>(`/templates/${id}/deploy`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(payload)
      }),
    download: (id: number, slug: string): Promise<void> => saveDownload(`/templates/${id}/export`, `${slug}.yaml`)
  },

  clusters: {
    list: () => request<Cluster[]>('/clusters'),
    candidates: () => request<ClusterCandidate[]>('/clusters/candidates'),
    memberships: () => request<ClusterMembership[]>('/clusters/memberships'),
    create: (hostId: string, name?: string) =>
      request<Cluster>('/clusters', { method: 'POST', body: JSON.stringify({ host_id: hostId, name: name ?? '' }) }),
    access: (id: string) => request<ClusterAccess>(`/clusters/${encodeURIComponent(id)}/access`),
    delete: (id: string) => request<void>(`/clusters/${encodeURIComponent(id)}`, { method: 'DELETE' }),
    confirmTrustRoot: (id: string, fingerprint: string) =>
      request<Cluster>(`/clusters/${encodeURIComponent(id)}/trust-root/confirm`, { method: 'POST', body: JSON.stringify({ fingerprint }) }),
    distribution: (id: string, usage = true) =>
      request<ClusterDistribution>(`/clusters/${encodeURIComponent(id)}/distribution${usage ? '' : '?usage=false'}`),
    services: (id: string) =>
      request<{ read_host: string; services: SwarmService[]; truncated?: boolean }>(`/clusters/${encodeURIComponent(id)}/services`),
    tasks: (id: string) =>
      request<{ read_host: string; tasks: SwarmTask[]; truncated?: boolean }>(`/clusters/${encodeURIComponent(id)}/tasks`),
    networks: (id: string) =>
      request<{ read_host: string; networks: SwarmNetwork[]; truncated?: boolean }>(`/clusters/${encodeURIComponent(id)}/networks`),
    network: (id: string, network: string) =>
      request<ClusterNetworkDetail>(`/clusters/${encodeURIComponent(id)}/networks/${encodeURIComponent(network)}`),
    createNetwork: (id: string, body: ClusterNetworkCreate) =>
      request<{ cluster_id: string; id: string; name: string; manager: string }>(`/clusters/${encodeURIComponent(id)}/networks`, {
        method: 'POST',
        body: JSON.stringify(body)
      }),
    deleteNetwork: (id: string, network: string) =>
      request<void>(`/clusters/${encodeURIComponent(id)}/networks/${encodeURIComponent(network)}`, { method: 'DELETE' }),
    objects: (id: string, kind: SwarmObjectKind) => request<SwarmObjectList>(`/clusters/${encodeURIComponent(id)}/${kind}s`),
    createObject: (id: string, kind: SwarmObjectKind, body: SwarmObjectCreate) =>
      request<SwarmObjectWritten>(`/clusters/${encodeURIComponent(id)}/${kind}s`, { method: 'POST', body: JSON.stringify(body) }),
    deleteObject: (id: string, kind: SwarmObjectKind, name: string) =>
      request<void>(`/clusters/${encodeURIComponent(id)}/${kind}s/${encodeURIComponent(name)}`, { method: 'DELETE' }),
    rotatePreview: (id: string, kind: SwarmObjectKind, name: string, retry = false) =>
      request<SwarmRotatePreview>(`/clusters/${encodeURIComponent(id)}/${kind}s/${encodeURIComponent(name)}/rotate/preview`, {
        method: 'POST',
        body: JSON.stringify({ retry })
      }),
    rotateObject: (id: string, kind: SwarmObjectKind, name: string, body: SwarmRotateRequest) =>
      request<SwarmRotateResult>(`/clusters/${encodeURIComponent(id)}/${kind}s/${encodeURIComponent(name)}/rotate`, {
        method: 'POST',
        body: JSON.stringify(body)
      }),
    pushObject: (id: string, kind: SwarmObjectKind, name: string) =>
      request<SwarmObjectWritten>(`/clusters/${encodeURIComponent(id)}/${kind}s/${encodeURIComponent(name)}/push`, { method: 'POST' }),
    copyObject: (id: string, kind: SwarmObjectKind, name: string, target: string) =>
      request<SwarmObjectWritten>(`/clusters/${encodeURIComponent(id)}/${kind}s/${encodeURIComponent(name)}/copy`, {
        method: 'POST',
        body: JSON.stringify({ cluster: target })
      }),
    object: (id: string, kind: SwarmObjectKind, name: string) =>
      request<SwarmObjectDetail>(`/clusters/${encodeURIComponent(id)}/${kind}s/${encodeURIComponent(name)}`),
    configContent: (id: string, name: string) =>
      request<SwarmConfigContent>(`/clusters/${encodeURIComponent(id)}/configs/${encodeURIComponent(name)}/content`),
    volumes: (id: string) =>
      request<{ volumes: { stack: string; name: string; nodes: { host_id: string; host_name: string; driver: string }[] }[] }>(`/clusters/${encodeURIComponent(id)}/volumes`),
    nodeAvailabilityPreview: (id: string, node: string, availability: NodeAvailability) =>
      request<NodeAvailabilityPreview>(`/clusters/${encodeURIComponent(id)}/nodes/${encodeURIComponent(node)}/availability/preview`, {
        method: 'POST',
        body: JSON.stringify({ availability })
      }),
    setNodeAvailability: (id: string, node: string, availability: NodeAvailability, confirm?: string) =>
      request<{ cluster_id: string; node_id: string; hostname?: string; from: NodeAvailability; to: NodeAvailability; manager: string }>(
        `/clusters/${encodeURIComponent(id)}/nodes/${encodeURIComponent(node)}/availability`,
        { method: 'POST', body: JSON.stringify({ availability, confirm }) }
      ),
    nodeRemovePreview: (id: string, node: string) =>
      request<NodeRemovePreview>(`/clusters/${encodeURIComponent(id)}/nodes/${encodeURIComponent(node)}/remove/preview`, { method: 'POST' }),
    removeNode: (id: string, node: string, confirm: string) =>
      request<{ cluster_id: string; node_id: string; hostname?: string; mode: 'leave' | 'down'; operation_id?: string }>(
        `/clusters/${encodeURIComponent(id)}/nodes/${encodeURIComponent(node)}/remove`,
        { method: 'POST', body: JSON.stringify({ confirm }) }
      ),
    rotateJoinTokens: (id: string) =>
      request<{ cluster_id: string; manager: string }>(`/clusters/${encodeURIComponent(id)}/nodes/join/tokens/rotate`, { method: 'POST' }),
    joinCandidates: (id: string) => request<JoinCandidate[]>(`/clusters/${encodeURIComponent(id)}/nodes/join/candidates`),
    joinPreview: (id: string, body: JoinRequest) =>
      request<JoinPreview>(`/clusters/${encodeURIComponent(id)}/nodes/join/preview`, { method: 'POST', body: JSON.stringify(body) }),
    join: (id: string, body: JoinRequest) =>
      request<JoinResult>(`/clusters/${encodeURIComponent(id)}/nodes/join`, { method: 'POST', body: JSON.stringify(body) }),
    adoptPreview: (id: string, stack: string) =>
      request<SwarmAdoptPreview>(`/clusters/${encodeURIComponent(id)}/stacks/${encodeURIComponent(stack)}/adopt`),
    adopt: (id: string, stack: string, planHash: string) =>
      request<SwarmAdoptResult>(`/clusters/${encodeURIComponent(id)}/stacks/${encodeURIComponent(stack)}/adopt`, {
        method: 'POST',
        body: JSON.stringify({ plan_hash: planHash })
      })
  },

  hosts: {
    list: () => request<HostInfo[]>('/hosts'),
    setComposeEngine: (hostId: string, engine: ComposeEngine) =>
      request<HostComposeEngine>(`/hosts/${encodeURIComponent(hostId)}/compose-engine`, { method: 'PUT', body: JSON.stringify({ engine }) }),
    checkComposeSwitch: (hostId: string) =>
      request<ComposeSwitchCheck>(`/hosts/${encodeURIComponent(hostId)}/compose-engine/check`),
    // 200: the current directory was confirmed; 202: sent to the host.
    setStacksDir: (hostId: string, path: string) =>
      request<Agent>(`/hosts/${encodeURIComponent(hostId)}/stacks-dir`, { method: 'PUT', body: JSON.stringify({ path }) }),
    checkStacksDir: (hostId: string, path: string, signal?: AbortSignal) =>
      request<StacksDirCheck>(`/hosts/${encodeURIComponent(hostId)}/stacks-dir/check`, { method: 'POST', body: JSON.stringify({ path }), signal }),
    stacksDirDisks: (hostId: string) =>
      request<{ disks: StacksDirDisk[]; unsupported?: boolean }>(`/hosts/${encodeURIComponent(hostId)}/stacks-dir/disks`),
    // Host tag management (P.11.2). Reads work for any authenticated
    // user; mutations require user.manage.
    listTags: (hostId: string) =>
      request<string[]>(`/hosts/${encodeURIComponent(hostId)}/tags`),
    setTags: (hostId: string, tags: string[]) =>
      request<string[]>(`/hosts/${encodeURIComponent(hostId)}/tags`, {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ tags })
      }),
    addTag: (hostId: string, tag: string) =>
      request<string[]>(`/hosts/${encodeURIComponent(hostId)}/tags`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ tag })
      }),
    removeTag: (hostId: string, tag: string) =>
      request<void>(`/hosts/${encodeURIComponent(hostId)}/tags/${encodeURIComponent(tag)}`, {
        method: 'DELETE'
      }),
    allTags: () => request<string[]>('/hosts/tags/all'),
    metrics: (hostId: string, from: number, to: number, resolution: 'raw' | '1m' | '1h' = 'raw') =>
      request<HostMetrics>(
        `/hosts/${encodeURIComponent(hostId)}/metrics?from=${from}&to=${to}&resolution=${resolution}`
      ),
    containerStats: (hostId: string) =>
      request<ContainerStatsBatch>(`/hosts/${encodeURIComponent(hostId)}/stats/containers`)
  },

  containers: {
    // Returns a bare array for single-host mode (including the default
    // "local" host). Returns a FanOutResponse wrapper when host='all',
    // in which case each row already has host_id + host_name attached
    // via backend struct embedding, and unreachable_hosts reports any
    // hosts that failed the fan-out.
    list: (all = false, host = 'local') => {
      const params = new URLSearchParams();
      if (all) params.set('all', 'true');
      if (host && host !== 'local') params.set('host', host);
      const qs = params.toString();
      return request<any[] | FanOutResponse<any>>(`/containers${qs ? '?' + qs : ''}`);
    },
    // Compact container summary (counts + per-stack rollup). Used by
    // the dashboard's auto-refresh — ~1 KB instead of ~15 KB.
    summary: (host = 'local') => {
      const qs = host && host !== 'local' ? '?host=' + encodeURIComponent(host) : '';
      return request<ContainerSummary>(`/containers/summary${qs}`);
    },
    inspect: (id: string, host = 'local') => {
      const qs = host && host !== 'local' ? '?host=' + encodeURIComponent(host) : '';
      return request<any>(`/containers/${id}${qs}`);
    },
    _hostQuery: (host?: string) => (host && host !== 'local' ? '?host=' + encodeURIComponent(host) : ''),
    start: (id: string, host = 'local') => {
      const qs = host && host !== 'local' ? '?host=' + encodeURIComponent(host) : '';
      return request<void>(`/containers/${id}/start${qs}`, { method: 'POST' });
    },
    stop: (id: string, host = 'local') => {
      const qs = host && host !== 'local' ? '?host=' + encodeURIComponent(host) : '';
      return request<void>(`/containers/${id}/stop${qs}`, { method: 'POST' });
    },
    restart: (id: string, host = 'local') => {
      const qs = host && host !== 'local' ? '?host=' + encodeURIComponent(host) : '';
      return request<void>(`/containers/${id}/restart${qs}`, { method: 'POST' });
    },
    pause: (id: string, host = 'local') => {
      const qs = host && host !== 'local' ? '?host=' + encodeURIComponent(host) : '';
      return request<void>(`/containers/${id}/pause${qs}`, { method: 'POST' });
    },
    unpause: (id: string, host = 'local') => {
      const qs = host && host !== 'local' ? '?host=' + encodeURIComponent(host) : '';
      return request<void>(`/containers/${id}/unpause${qs}`, { method: 'POST' });
    },
    kill: (id: string, signal = '', host = 'local') => {
      const qs = host && host !== 'local' ? '?host=' + encodeURIComponent(host) : '';
      return request<void>(`/containers/${id}/kill${qs}`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ signal })
      });
    },
    remove: (id: string, force = false, host = 'local') => {
      const params = new URLSearchParams();
      if (force) params.set('force', 'true');
      if (host && host !== 'local') params.set('host', host);
      const qs = params.toString();
      return request<void>(`/containers/${id}${qs ? '?' + qs : ''}`, { method: 'DELETE' });
    },
    updateInfo: (id: string) =>
      request<UpdatePreview>(`/containers/${id}/update-info`),
    doUpdate: (id: string) =>
      request<UpdateResult>(`/containers/${id}/update`, { method: 'POST' }),
    // Queues image updates that run one after another on the server.
    updateBulk: (ids: string[]) =>
      request<{ group_id: string; operations: Operation[]; skipped?: { container_id: string; service: string }[] }>('/containers/updates', {
        method: 'POST',
        body: JSON.stringify({ container_ids: ids })
      }),
    rollback: (id: string, historyId: number) =>
      request<UpdateResult>(`/containers/${id}/rollback`, {
        method: 'POST',
        body: JSON.stringify({ history_id: historyId })
      }),
    updateHistory: (id: string) =>
      request<UpdateHistoryEntry[]>(`/containers/${id}/update-history`),
    metrics: (id: string, from: number, to: number, resolution: 'raw' | '1m' | '1h' = 'raw', host = 'local') => {
      const qs = new URLSearchParams({ from: String(from), to: String(to), resolution });
      if (host && host !== 'local') qs.set('host', host);
      return request<ContainerMetrics>(`/containers/${id}/metrics?${qs.toString()}`);
    },
    files: {
      // Path defaults to "/" — the root of the container filesystem.
      // Reuses VolumeEntry/VolumeFileResult shapes since a single
      // listed entry is structurally identical between the two.
      browse: (id: string, path = '/', host = 'local') => {
        const qs = new URLSearchParams();
        if (path) qs.set('path', path);
        if (host && host !== 'local') qs.set('host', host);
        return request<VolumeEntry[]>(`/containers/${id}/files?${qs.toString()}`);
      },
      read: (id: string, path: string, host = 'local') => {
        const qs = new URLSearchParams({ path });
        if (host && host !== 'local') qs.set('host', host);
        return request<VolumeFileResult>(`/containers/${id}/files/content?${qs.toString()}`);
      },
      // Returns a browser-triggered download URL — the server streams
      // application/octet-stream with Content-Disposition: attachment.
      // We can't use the JSON request() helper here because the body
      // is binary; instead we build the auth'd URL the caller assigns
      // to a hidden <a download>. Using a temporary signed link would
      // be cleaner but the auth header is good enough for now.
      downloadUrl: (id: string, path: string, host = 'local') => {
        const qs = new URLSearchParams({ path });
        if (host && host !== 'local') qs.set('host', host);
        return `${BASE}/containers/${id}/files/download?${qs.toString()}`;
      },
      // Fetches the file as a Blob with the auth header attached. The
      // caller saves it via URL.createObjectURL — required because
      // <a download href="…"> can't carry an Authorization header.
      downloadBlob: async (id: string, path: string, host = 'local') => {
        const qs = new URLSearchParams({ path });
        if (host && host !== 'local') qs.set('host', host);
        const res = await authFetch(`${BASE}/containers/${id}/files/download?${qs.toString()}`);
        if (!res.ok) {
          let msg = `${res.status} ${res.statusText}`;
          let code: unknown;
          try { const j = await res.json(); if (j.error) msg = j.error; code = j.code; } catch { /* ignore */ }
          throw new ApiError(apiErrorText(code, res.status, msg), res.status);
        }
        return res.blob();
      },
      // Content is sent as base64 over JSON so binary uploads survive
      // the round-trip. mode is the unix permission bit field — 0 lets
      // the server pick 0644.
      write: (id: string, path: string, contentB64: string, mode = 0, host = 'local') => {
        const qs = host && host !== 'local' ? '?host=' + encodeURIComponent(host) : '';
        return request<{ path: string; bytes: number }>(`/containers/${id}/files${qs}`, {
          method: 'POST',
          body: JSON.stringify({ path, content: contentB64, mode })
        });
      },
      delete: (id: string, path: string, host = 'local') => {
        const qs = new URLSearchParams({ path });
        if (host && host !== 'local') qs.set('host', host);
        return request<void>(`/containers/${id}/files?${qs.toString()}`, { method: 'DELETE' });
      }
    }
  },

  images: {
    // Bare array for single-host, FanOutResponse for host='all'.
    list: (all = false, host = 'local') => {
      const params = new URLSearchParams();
      if (all) params.set('all', 'true');
      if (host && host !== 'local') params.set('host', host);
      const qs = params.toString();
      return request<any[] | FanOutResponse<any>>(`/images${qs ? '?' + qs : ''}`);
    },
    pull: (image: string, host = 'local') => pullImage(image, host),
    inspect: (id: string, host = 'local') => {
      const qs = host && host !== 'local' ? '?host=' + encodeURIComponent(host) : '';
      return request<any>(`/images/${encodeURIComponent(id)}${qs}`);
    },
    history: (id: string, host = 'local') => {
      const qs = host && host !== 'local' ? '?host=' + encodeURIComponent(host) : '';
      return request<ImageHistoryEntry[]>(`/images/${encodeURIComponent(id)}/history${qs}`);
    },
    remove: (id: string, force = false, host = 'local') => {
      const qs = new URLSearchParams();
      if (force) qs.set('force', 'true');
      if (host && host !== 'local') qs.set('host', host);
      const suffix = qs.toString() ? `?${qs.toString()}` : '';
      return request<any>(`/images/${encodeURIComponent(id)}${suffix}`, { method: 'DELETE' });
    },
    prune: (host = 'local') =>
      request<{ ImagesDeleted: any[]; SpaceReclaimed: number }>(`/images/prune${hostQs(host)}`, { method: 'POST' }),
    scan: (id: string, host = 'local') =>
      request<ScanReport>(`/images/${encodeURIComponent(id)}/scan${hostQs(host)}`, { method: 'POST' }),
    getScan: (id: string, host = 'local') =>
      request<ScanReport>(`/images/${encodeURIComponent(id)}/scan${hostQs(host)}`),
    // Results of the background update watcher for one host, keyed by
    // image ref. Refreshed server-side every 30 minutes.
    updates: (host = 'local') => request<Record<string, ImageUpdateCheck>>(`/images/updates${hostQs(host)}`),
    // Results of every host and Swarm cluster in the caller's scope.
    updateChecks: () => request<ImageUpdateChecks>('/images/update-checks'),
    // Starts a check of one host, or of everything in scope.
    checkUpdatesNow: (hostId?: string) =>
      request<{ started: boolean }>('/images/update-checks', {
        method: 'POST',
        body: JSON.stringify(hostId ? { host_id: hostId } : {})
      })
  },

  networks: {
    list: (host = 'local') => {
      const qs = host && host !== 'local' ? '?host=' + encodeURIComponent(host) : '';
      return request<any[] | FanOutResponse<any>>(`/networks${qs}`);
    },
    inspect: (id: string, host = 'local') => {
      const qs = host && host !== 'local' ? '?host=' + encodeURIComponent(host) : '';
      return request<any>(`/networks/${id}${qs}`);
    },
    create: (name: string, driver?: string, host = 'local') =>
      request<{ Id: string }>(`/networks${hostQs(host)}`, { method: 'POST', body: JSON.stringify({ name, driver }) }),
    remove: (id: string, host = 'local') =>
      request<void>(`/networks/${encodeURIComponent(id)}${hostQs(host)}`, { method: 'DELETE' }),
    prune: (host = 'local') => request<any>(`/networks/prune${hostQs(host)}`, { method: 'POST' }),
    topology: (host: string) => request<Topology>(`/networks/topology${hostQs(host)}`),
    clusterTopology: (cluster: string) => request<Topology>(`/networks/topology?cluster=${encodeURIComponent(cluster)}`)
  },

  volumes: {
    list: (host = 'local') => {
      const qs = host && host !== 'local' ? '?host=' + encodeURIComponent(host) : '';
      return request<any[] | FanOutResponse<any>>(`/volumes${qs}`);
    },
    inspect: (name: string, host = 'local') => {
      const qs = host && host !== 'local' ? '?host=' + encodeURIComponent(host) : '';
      return request<any>(`/volumes/${encodeURIComponent(name)}${qs}`);
    },
    create: (name: string, driver?: string, host = 'local') => {
      const qs = host && host !== 'local' ? '?host=' + encodeURIComponent(host) : '';
      return request<any>(`/volumes${qs}`, { method: 'POST', body: JSON.stringify({ name, driver }) });
    },
    remove: (name: string, force = false, host = 'local') => {
      const qs = new URLSearchParams();
      if (force) qs.set('force', 'true');
      if (host && host !== 'local') qs.set('host', host);
      const suffix = qs.toString() ? `?${qs.toString()}` : '';
      return request<void>(`/volumes/${encodeURIComponent(name)}${suffix}`, { method: 'DELETE' });
    },
    prune: (host = 'local') => request<any>(`/volumes/prune${hostQs(host)}`, { method: 'POST' }),
    // P.11.8 — volume content browsing. Admin-only; every call is audited.
    browse: (name: string, path = '', host = 'local') => {
      const qs = new URLSearchParams();
      if (path) qs.set('path', path);
      if (host && host !== 'local') qs.set('host', host);
      const suffix = qs.toString() ? `?${qs.toString()}` : '';
      return request<VolumeEntry[]>(`/volumes/${encodeURIComponent(name)}/browse${suffix}`);
    },
    readFile: (name: string, path: string, host = 'local') => {
      const qs = new URLSearchParams({ path });
      if (host && host !== 'local') qs.set('host', host);
      return request<VolumeFileResult>(`/volumes/${encodeURIComponent(name)}/browse/file?${qs.toString()}`);
    },
    downloadFile: (name: string, path: string, host = 'local') => {
      const qs = new URLSearchParams({ path });
      if (host && host !== 'local') qs.set('host', host);
      const filename = path.split('/').filter(Boolean).pop() || 'file';
      return saveDownload(`/volumes/${encodeURIComponent(name)}/browse/download?${qs.toString()}`, filename);
    }
  },

  backups: {
    listTargets: () => request<BackupTarget[]>('/backups/targets'),
    createTarget: (input: { name: string; type: string; config: any }) =>
      request<BackupTarget>('/backups/targets', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(input) }),
    updateTarget: (id: number, input: { name: string; type: string; config: any }) =>
      request<BackupTarget>(`/backups/targets/${id}`, { method: 'PUT', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(input) }),
    localPath: () => request<{ path: string }>('/backups/local-path').then((r) => r.path).catch(() => ''),
    hosts: () => request<BackupHost[]>('/backups/hosts'),
    preview: (input: Pick<BackupJobInput, 'cluster_id' | 'sources' | 'shared_volumes'>) =>
      request<BackupClusterPlan>('/backups/preview', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(input) }),
    deleteTarget: (id: number) => request<void>(`/backups/targets/${id}`, { method: 'DELETE' }),
    testTarget: (id: number) => request<{ status: string; total_bytes: number; used_bytes: number; free_bytes: number; error?: string; read_only?: boolean; warning?: string }>(`/backups/targets/${id}/test`, { method: 'POST' }),
    testTargetConfig: (type: string, config: any, targetId?: number) =>
      request<{ status: string; total_bytes: number; used_bytes: number; free_bytes: number; error?: string; read_only?: boolean; warning?: string }>('/backups/targets/test-config', {
        method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ name: 'test', type, config, target_id: targetId })
      }),
    acceptTargetHostKey: (id: number) =>
      request<void>(`/backups/targets/${id}/accept-host-key`, { method: 'POST' }),
    discoverShares: (host: string, port: number, username: string, password: string) =>
      request<{ shares: string[]; error?: string }>('/backups/targets/discover-shares', {
        method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ host, port: port || 445, username, password })
      }),
    listJobs: () => request<BackupJob[]>('/backups/jobs'),
    getJob: (id: number) => request<BackupJob>(`/backups/jobs/${id}`),
    createJob: (input: BackupJobInput) =>
      request<BackupJob>('/backups/jobs', { method: 'POST', body: JSON.stringify(input) }),
    updateJob: (id: number, input: BackupJobInput) =>
      request<BackupJob>(`/backups/jobs/${id}`, { method: 'PUT', body: JSON.stringify(input) }),
    deleteJob: (id: number) => request<void>(`/backups/jobs/${id}`, { method: 'DELETE' }),
    runJob: (id: number) => request<BackupRun>(`/backups/jobs/${id}/run`, { method: 'POST' }),
    schedule: () =>
      request<{ timezone: string; source: 'setting' | 'server'; server_timezone: string }>('/backups/schedule'),
    acceptHostKey: (id: number) =>
      request<void>(`/backups/jobs/${id}/accept-host-key`, { method: 'POST' }),
    // Clear the needs_review flag on a legacy auto-created
    // job. mode "keep" preserves enabled state; "disable" also flips
    // enabled=0 so the scheduler stops firing it.
    acknowledgeReview: (id: number, mode: 'keep' | 'disable') =>
      request<void>(`/backups/jobs/${id}/review/${mode}`, { method: 'POST' }),
    listRuns: (limit = 100) => request<BackupRun[]>(`/backups/runs?limit=${limit}`),
    getRun: (runId: number) => request<BackupRun>(`/backups/runs/${runId}`),
    removeRun: (runId: number) => request<void>(`/backups/runs/${runId}`, { method: 'DELETE' }),
    // Captured log lines for one run. Empty array until the executor
    // has written at least the "start: ..." narration line.
    runLog: (runId: number) => request<Array<{
      id: number;
      ts: string;
      stream: 'info' | 'warn' | 'error' | 'hook_stdout' | 'hook_stderr';
      line: string;
    }>>(`/backups/runs/${runId}/log`),
    // downloadArchive streams the tar.gz for a successful run. The
    // backend transparently decrypts age-encrypted archives so the
    // user always gets plaintext bytes.
    downloadArchive: (runId: number): Promise<void> =>
      saveDownload(`/backups/runs/${runId}/archive`, `backup-run-${runId}.tar.gz`),
    // Empty fields mean: the backed-up volume/stack, on the host it was
    // backed up on, merged. The server verifies the archive first.
    restore: (runId: number, opts: BackupRestoreOptions) =>
      request<BackupRestoreReport>(`/backups/runs/${runId}/restore`, {
        method: 'POST',
        body: JSON.stringify(opts)
      }),
    restoreStack: (runId: number, opts: BackupRestoreOptions) =>
      request<BackupRestoreReport>(`/backups/runs/${runId}/restore-stack`, {
        method: 'POST',
        body: JSON.stringify(opts)
      }),
    // Cluster runs: the copy and node each volume would be restored with.
    restorePlan: (runId: number, opts: { target_stack?: string; volumes?: BackupClusterVolumeChoice[] }) =>
      request<BackupClusterRestorePlan>(`/backups/runs/${runId}/restore-plan`, {
        method: 'POST',
        body: JSON.stringify(opts)
      }),
    // P.12.4 — verify an uploaded system-backup tarball. Never touches
    // the live install; extracts to a temp dir, runs sanity, deletes.
    verifyUpload: async (file: File): Promise<BackupVerifyResult> => {
      const form = new FormData();
      form.append('file', file);
      const res = await authFetch(`${BASE}/restore/verify`, { method: 'POST', body: form });
      const data = await res.json();
      if (!res.ok && res.status !== 422) throw new ApiError(apiErrorText(data?.code, res.status, data?.error ?? res.statusText), res.status);
      return data as BackupVerifyResult;
    },
    verifyRun: (runId: number) =>
      request<BackupVerifyResult>(`/backups/runs/${runId}/verify`, { method: 'POST' }),
    // System restore: stage (from a run or an upload), then apply, which
    // restarts the server. Nothing live changes before apply.
    stagedSystemRestore: () => request<{ staged: StagedRestore | null; leftovers?: RestoreLeftover[] }>('/restore/system'),
    stageSystemRestoreFromRun: (runId: number, acceptUnverified = false) =>
      request<StageSystemRestoreResult>('/restore/system', { method: 'POST', body: JSON.stringify({ run_id: runId, accept_unverified: acceptUnverified }) }),
    stageSystemRestoreUpload: (file: File, key?: File | null) =>
      uploadSystemBackup(`${BASE}/restore/system`, file, key, auth.accessToken),
    applySystemRestore: () => request<{ restarting: boolean }>('/restore/system/apply', { method: 'POST' }),
    discardSystemRestore: () => request<void>('/restore/system', { method: 'DELETE' }),
    deleteRestoreLeftovers: () => request<void>('/restore/system/leftovers', { method: 'DELETE' })
  },

  users: {
    me: () => request<UserRow & { permissions: string[]; unscoped: boolean; language?: string }>('/me'),
    setLanguage: (language: string) =>
      request<void>('/me/language', { method: 'PUT', body: JSON.stringify({ language }) }),
    list: () => request<UserRow[]>('/users'),
    get: (id: string) => request<UserRow>(`/users/${encodeURIComponent(id)}`),
    sessions: (id: string) => request<Session[]>(`/users/${encodeURIComponent(id)}/sessions`),
    revokeSession: (id: string, familyId: string) =>
      request<void>(`/users/${encodeURIComponent(id)}/sessions/${encodeURIComponent(familyId)}`, { method: 'DELETE' }),
    revokeAllSessions: (id: string) =>
      request<void>(`/users/${encodeURIComponent(id)}/sessions/revoke-all`, { method: 'POST' }),
    create: (input: { username: string; password: string; email?: string; role?: string; scope?: Scope }) =>
      request<UserRow>('/users', { method: 'POST', body: JSON.stringify(input) }),
    // Public preview of an invite (no auth required — used by the
    // accept page to render "Invitation as <role> for <email>").
    previewInvite: (token: string) =>
      request<{
        role: string;
        scopes: Scope[];
        email_hint?: string;
        expires_at: string;
      }>(`/invite/${encodeURIComponent(token)}`),
    // Public redeem of an invite — creates the user + returns a session
    // pair so the recipient lands signed in.
    acceptInvite: (token: string, input: { username: string; email?: string; password: string }) =>
      request<{
        user: { id: string; username: string; permissions?: string[] };
        access_token: string;
        refresh_token: string;
      }>(`/invite/${encodeURIComponent(token)}/accept`, {
        method: 'POST',
        body: JSON.stringify(input)
      }),
    // Invite-link flow (Coolify-style): admin mints a one-time URL,
    // shares manually, recipient redeems on /invite/<token>.
    listInvites: (limit = 100) =>
      request<InviteRow[]>(`/invites?limit=${limit}`),
    createInvite: (input: { role: string; scopes?: Scope[]; email_hint?: string; ttl_hours?: number }) =>
      request<InviteRow & { token: string; accept_url: string }>('/invites', { method: 'POST', body: JSON.stringify(input) }),
    revokeInvite: (id: number) =>
      request<void>(`/invites/${id}`, { method: 'DELETE' }),
    update: (id: string, input: { email?: string; display_name?: string; source?: 'manual' | 'sso' }) =>
      request<UserRow>(`/users/${id}`, { method: 'PUT', body: JSON.stringify(input) }),
    delete: (id: string) => request<void>(`/users/${id}`, { method: 'DELETE' }),
    changePassword: (id: string, password: string, currentPassword?: string) =>
      request<void>(`/users/${id}/password`, {
        method: 'PUT',
        body: JSON.stringify(
          currentPassword
            ? { password, current_password: currentPassword }
            : { password }
        )
      })
  },

  system: {
    // host='local' (default) → bare Metrics object for the central server.
    // host='<id>'            → bare Metrics object for that specific agent.
    // host='all'             → FanOutResponse with one row per online host.
    // The frontend uses isFanOut() to narrow the return type at the caller.
    metrics: (host = 'local') => {
      const qs = host && host !== 'local' ? '?host=' + encodeURIComponent(host) : '';
      return request<SystemMetrics | FanOutResponse<SystemMetrics>>(`/system/metrics${qs}`);
    },
    // Default-system-backup status for the sidebar pill + settings.
    backupStatus: () => request<BackupStatus>('/system/backup-status'),
    // Aggregated health for the HealthDot popover.
    health: () => request<HealthResponse>('/system/health'),
    info: () => request<{ version: string; commit: string; build_date: string; go_version: string; os: string; arch: string; uptime_seconds: number }>('/system/info'),
    settings: () => request<Array<{ key: string; value: string }>>('/settings'),
    updateSettings: (entries: Array<{ key: string; value: string }>) =>
      request<Array<{ key: string; value: string }>>('/settings', {
        method: 'PUT', headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(entries)
      }),
    // Toggle the auto-created daily system backup job.
    setBackupEnabled: (enabled: boolean) =>
      request<BackupStatus>('/backups/system/enabled', {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ enabled })
      }),
    // Self-update check: cached status (24h poll) + manual recheck.
    updateStatus: () => request<UpdateStatus>('/system/update-status'),
    checkUpdateNow: () =>
      request<UpdateStatus>('/system/update-check', { method: 'POST' }),
    updateInstallState: () => request<UpdateInstallState>('/system/update/install'),
    installUpdate: (version: string) =>
      request<UpdateInstallState>('/system/update/install', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ version })
      }),
    unitRewriteState: () => request<UnitRewriteState>('/system/unit-rewrite'),
    startUnitRewrite: () => request<UnitRewriteState>('/system/unit-rewrite', { method: 'POST' })
  },

  audit: {
    list: (limit = 100, action = '', userId = '', category = '') => {
      const params = new URLSearchParams();
      params.set('limit', String(limit));
      if (action) params.set('action', action);
      if (userId) params.set('user_id', userId);
      if (category) params.set('category', category);
      return request<Array<{ id: number; ts: string; user_id?: string; username?: string; action: string; target?: string; details?: string; prev_hash?: string; row_hash?: string }>>(
        `/audit?${params}`
      );
    },
    verify: () =>
      request<{
        verified: number;
        broken: number;
        first_break?: number;
        break_reason?: string;
        genesis: string;
        warnings?: string[];
      }>('/audit/verify'),
    getRetention: () =>
      request<{ config: AuditRetentionConfig; preview: AuditRetentionPreview; default_local_dir?: string }>('/audit/retention'),
    setRetention: (cfg: AuditRetentionConfig) =>
      request<{ config: AuditRetentionConfig; preview: AuditRetentionPreview; default_local_dir?: string }>('/audit/retention', {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(cfg)
      }),
    runRetention: () =>
      request<AuditRetentionResult>('/audit/retention/run', { method: 'POST' }),
    getWebhook: () => request<AuditWebhookConfig>('/audit/webhook'),
    setWebhook: (cfg: AuditWebhookInput) =>
      request<AuditWebhookConfig>('/audit/webhook', {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(cfg)
      }),
    testWebhook: () =>
      request<{ status: string }>('/audit/webhook/test', { method: 'POST' })
  },

  convert: {
    runToCompose: (command: string) =>
      request<{ yaml: string; warnings?: string[] }>('/convert/run-to-compose', {
        method: 'POST',
        body: JSON.stringify({ command })
      })
  },

  alerts: {
    listChannels: () => request<NotificationChannel[]>('/notifications/channels'),
    createChannel: (input: { type: string; name: string; config: any; enabled: boolean }) =>
      request<NotificationChannel>('/notifications/channels', {
        method: 'POST',
        body: JSON.stringify({ ...input, config: typeof input.config === 'string' ? JSON.parse(input.config) : input.config })
      }),
    updateChannel: (id: number, input: { type: string; name: string; config: any; enabled: boolean; mute_schedule?: string }) =>
      request<NotificationChannel>(`/notifications/channels/${id}`, {
        method: 'PUT',
        body: JSON.stringify({ ...input, config: typeof input.config === 'string' ? JSON.parse(input.config) : input.config })
      }),
    deleteChannel: (id: number) =>
      request<void>(`/notifications/channels/${id}`, { method: 'DELETE' }),
    testChannel: (id: number) =>
      request<void>(`/notifications/channels/${id}/test`, { method: 'POST' }),

    listRules: () => request<AlertRule[]>('/alerts/rules'),
    createRule: (input: AlertRuleInput) =>
      request<AlertRule>('/alerts/rules', { method: 'POST', body: JSON.stringify(input) }),
    updateRule: (id: number, input: AlertRuleInput) =>
      request<AlertRule>(`/alerts/rules/${id}`, { method: 'PUT', body: JSON.stringify(input) }),
    deleteRule: (id: number) => request<void>(`/alerts/rules/${id}`, { method: 'DELETE' }),

    history: (limit = 100) => request<AlertHistoryEntry[]>(`/alerts/history?limit=${limit}&lang=${getLocale()}`)
  },

  notifications: {
    list: (opts: { unread?: boolean; limit?: number } = {}) => {
      const qs = new URLSearchParams();
      if (opts.unread) qs.set('unread', 'true');
      if (opts.limit) qs.set('limit', String(opts.limit));
      const tail = qs.toString() ? '?' + qs.toString() : '';
      return request<NotificationItem[]>(`/notifications${tail}`);
    },
    unreadCount: () =>
      request<{ unread: number }>('/notifications/unread-count'),
    markRead: (id: number) =>
      request<void>(`/notifications/${id}/read`, { method: 'POST' }),
    markAllRead: () =>
      request<void>('/notifications/read-all', { method: 'POST' }),
    delete: (id: number) =>
      request<void>(`/notifications/${id}`, { method: 'DELETE' })
  },

  notices: {
    list: () => request<Notice[]>(`/notices?lang=${getLocale()}`),
    dismiss: (id: number) =>
      request<void>(`/notices/${id}/dismiss`, { method: 'POST' })
  },

  oidc: {
    listPublic: () => request<PublicProvider[]>('/auth/oidc/providers'),
    listAdmin: () =>
      request<Array<OIDCProvider>>('/oidc/providers'),
    create: (input: OIDCProviderInput) =>
      request<OIDCProvider>('/oidc/providers', { method: 'POST', body: JSON.stringify(input) }),
    update: (id: number, input: OIDCProviderInput) =>
      request<OIDCProvider>(`/oidc/providers/${id}`, { method: 'PUT', body: JSON.stringify(input) }),
    delete: (id: number) =>
      request<void>(`/oidc/providers/${id}`, { method: 'DELETE' }),
    test: (id: number) =>
      request<{ ok: boolean; error?: string }>(`/oidc/providers/${id}/test`, { method: 'POST' }),
    testDiscovery: (issuerURL: string) =>
      request<{
        ok: boolean;
        error?: string;
        issuer?: string;
        authorization_endpoint?: string;
        token_endpoint?: string;
        userinfo_endpoint?: string;
      }>('/oidc/providers/test-discovery', {
        method: 'POST',
        body: JSON.stringify({ issuer_url: issuerURL })
      })
  },

  saml: {
    listPublic: () => request<PublicProvider[]>('/auth/saml/providers'),
    listAdmin: () => request<SAMLProvider[]>('/saml/providers'),
    get: (id: number) => request<SAMLProvider>(`/saml/providers/${id}`),
    create: (input: SAMLProviderInput) =>
      request<SAMLProvider>('/saml/providers', { method: 'POST', body: JSON.stringify(input) }),
    update: (id: number, input: SAMLProviderInput) =>
      request<SAMLProvider>(`/saml/providers/${id}`, { method: 'PUT', body: JSON.stringify(input) }),
    delete: (id: number) => request<void>(`/saml/providers/${id}`, { method: 'DELETE' }),
    rekeyPending: () => request<{ accounts: string[]; until?: string }>('/saml/rekey'),
    endRekey: () => request<{ ended: number }>('/saml/rekey/end', { method: 'POST' }),
    test: (id: number) =>
      request<{ ok: boolean; error?: string; entity_id?: string; sso_url?: string }>(
        `/saml/providers/${id}/test`,
        { method: 'POST' }
      )
  },

  sso: {
    rekeyPending: () => request<{ accounts: string[]; until?: string }>('/sso/rekey'),
    endRekey: () => request<{ ended: number }>('/sso/rekey/end', { method: 'POST' })
  },

  ldap: {
    listPublic: () => request<PublicProvider[]>('/auth/ldap/providers'),
    login: (slug: string, username: string, password: string) =>
      request<LoginResponse>(`/auth/ldap/${encodeURIComponent(slug)}/login`, {
        method: 'POST',
        body: JSON.stringify({ username, password })
      }),
    listAdmin: () => request<LDAPProvider[]>('/ldap/providers'),
    get: (id: number) => request<LDAPProvider>(`/ldap/providers/${id}`),
    create: (input: LDAPProviderInput) =>
      request<LDAPProvider>('/ldap/providers', { method: 'POST', body: JSON.stringify(input) }),
    update: (id: number, input: LDAPProviderInput) =>
      request<LDAPProvider>(`/ldap/providers/${id}`, { method: 'PUT', body: JSON.stringify(input) }),
    delete: (id: number) => request<void>(`/ldap/providers/${id}`, { method: 'DELETE' }),
    test: (id: number) =>
      request<{ ok: boolean; error?: string }>(`/ldap/providers/${id}/test`, { method: 'POST' })
  },

  oauth2: {
    listPublic: () => request<PublicProvider[]>('/auth/oauth2/providers'),
    listAdmin: () => request<OAuth2Provider[]>('/oauth2/providers'),
    get: (id: number) => request<OAuth2Provider>(`/oauth2/providers/${id}`),
    create: (input: OAuth2ProviderInput) =>
      request<OAuth2Provider>('/oauth2/providers', { method: 'POST', body: JSON.stringify(input) }),
    update: (id: number, input: OAuth2ProviderInput) =>
      request<OAuth2Provider>(`/oauth2/providers/${id}`, {
        method: 'PUT',
        body: JSON.stringify(input)
      }),
    delete: (id: number) => request<void>(`/oauth2/providers/${id}`, { method: 'DELETE' }),
    test: (id: number) =>
      request<{ ok: boolean; error?: string }>(`/oauth2/providers/${id}/test`, { method: 'POST' })
  },

  secrets: {
    exportKey: (): Promise<void> => saveDownload('/system/backup-key/export', 'dockmesh-backup-key.txt'),
    rotate: () =>
      request<{ reencrypted: number; reencrypted_secrets: number; unreadable: string[]; incomplete: boolean; old_recipient: string; new_recipient: string }>(
        '/system/secrets/rotate',
        { method: 'POST' }
      )
  },

  agents: {
    list: () => request<Agent[]>('/agents'),
    get: (id: string) => request<Agent>(`/agents/${id}`),
    // An empty name takes the host's own name at enrollment.
    create: (body: { name?: string; tags?: string[]; stacks_dir?: string }) =>
      request<AgentCreateResult>('/agents', { method: 'POST', body: JSON.stringify(body) }),
    delete: (id: string) => request<void>(`/agents/${id}`, { method: 'DELETE' }),
    upgrade: (id: string) =>
      request<{ status: string; version: string }>(`/agents/${id}/upgrade`, { method: 'POST' }),
    // Re-issue an enrollment token for an existing agent. Old cert
    // stays valid until the new one is presented. Returns the fresh
    // token + the curl-bash install command the operator pastes on
    // the agent host.
    rotateToken: (id: string) =>
      request<AgentCreateResult>(`/agents/${id}/rotate-token`, { method: 'POST' }),
    reachability: () => request<AgentReachability>('/agents/reachability', { method: 'POST' }),
    // P.11.16 upgrade policy
    getUpgradePolicy: () => request<AgentUpgradePolicy>('/agents/upgrade-policy'),
    setUpgradePolicy: (input: AgentUpgradeInput) =>
      request<AgentUpgradePolicy>('/agents/upgrade-policy', {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(input)
      }),
    runUpgradePolicy: () =>
      request<AgentUpgradePolicy>('/agents/upgrade-policy/run', { method: 'POST' })
  },

  proxy: {
    // Services of a cluster the caller may point a site at.
    swarmServices: (clusterId: string) =>
      request<{ services: Array<{ name: string; stack?: string; mode: string; running_tasks: number; desired_tasks: number; ports: number[] }> }>(
        `/proxy/clusters/${encodeURIComponent(clusterId)}/services`
      ),
    status: () =>
      request<{ enabled: boolean; running: boolean; admin_ok: boolean; version?: string; container?: string; foreign_ports?: number[] }>('/proxy/status'),
    enable: () => request<any>('/proxy/enable', { method: 'POST' }),
    disable: () => request<void>('/proxy/disable', { method: 'POST' }),
    // tls_mode is narrowed to its valid values so the proxy page's
    // local ProxyRoute interface can assign the response directly without
    // casting. The backend validates the mode on write anyway.
    listRoutes: () =>
      request<Array<{ id: number; host: string; upstream: string; tls_mode: 'auto' | 'internal' | 'none' | 'dns' | 'own'; enabled: boolean; created_at: string; updated_at: string }>>('/proxy/routes'),
    // options left out keep the stored ones on update and mean Caddy's
    // defaults on create.
    createRoute: (host: string, upstream: string, tls_mode: string, options?: object) =>
      request<any>('/proxy/routes', { method: 'POST', body: JSON.stringify({ host, upstream, tls_mode, ...(options ? { options } : {}) }) }),
    updateRoute: (id: number, upstream: string, tls_mode: string, enabled?: boolean, options?: object, paths?: object[]) =>
      request<any>(`/proxy/routes/${id}`, {
        method: 'PUT',
        body: JSON.stringify({
          upstream,
          tls_mode,
          ...(enabled !== undefined ? { enabled } : {}),
          ...(options ? { options } : {}),
          ...(paths ? { paths } : {})
        })
      }),
    // Row-level toggle — flip just the enabled flag without round-tripping
    // upstream + tls_mode unchanged. Disabling stops traffic but keeps
    // the route definition.
    setRouteEnabled: (id: number, enabled: boolean) =>
      request<void>(`/proxy/routes/${id}/enabled`, {
        method: 'PATCH',
        body: JSON.stringify({ enabled })
      }),
    deleteRoute: (id: number) => request<void>(`/proxy/routes/${id}`, { method: 'DELETE' }),
    routeMetrics: (id: number) =>
      request<{
        host: string;
        requests: number;
        requests_per_second: number;
        status_buckets: Record<string, number>;
        p95_latency_ms: number;
      }>(`/proxy/routes/${id}/metrics`),
    // Per-host rate + p95 + status-code distribution scraped from
    // Caddy's prometheus endpoint. Returns zeros when Caddy hasn't
    // been configured to expose /metrics — UI hides the charts then.
    metrics: () =>
      request<{
        scraped_at: string;
        total_requests: number;
        requests_per_second: number;
        status_buckets: Record<string, number>;
        p95_latency_ms: number;
        per_host: Array<{
          host: string;
          requests: number;
          requests_per_second: number;
          status_buckets: Record<string, number>;
          p95_latency_ms: number;
        }>;
      }>('/proxy/metrics'),
    acmeEvents: () =>
      request<Array<{
        ts: string;
        kind: 'obtain' | 'renew' | 'failure';
        host?: string;
        issuer?: string;
        message: string;
        successful: boolean;
      }>>('/proxy/acme-events'),
    version: () => request<ProxyVersionInfo>('/proxy/version'),
    setVersion: (version: string) =>
      request<ProxyVersionInfo>('/proxy/version', { method: 'PUT', body: JSON.stringify({ version }) }),
    rollbackVersion: () => request<ProxyVersionInfo>('/proxy/version/rollback', { method: 'POST' }),
    // Empty clears the custom image.
    setCustomImage: (image: string) =>
      request<ProxyVersionInfo>('/proxy/custom-image', { method: 'PUT', body: JSON.stringify({ image }) }),
    imageUpdates: () => request<ProxyImageUpdates>('/proxy/image-updates'),
    setImageUpdateMode: (mode: ProxyImageUpdateMode) =>
      request<ProxyImageUpdates>('/proxy/image-updates', { method: 'PUT', body: JSON.stringify({ mode }) }),
    checkImageUpdates: () => request<ProxyImageUpdates>('/proxy/image-updates/check', { method: 'POST' }),
    applyImageUpdate: (digest: string) =>
      request<ProxyImageUpdates>('/proxy/image-updates/apply', { method: 'POST', body: JSON.stringify({ digest }) }),
    settings: () => request<ProxySettings>('/proxy/settings'),
    updateSettings: (input: ProxySettings) =>
      request<ProxySettings>('/proxy/settings', { method: 'PUT', body: JSON.stringify(input) }),
    importCaddyfile: (caddyfile: string, dryRun: boolean) =>
      request<ProxyImportResult>('/proxy/import', { method: 'POST', body: JSON.stringify({ caddyfile, dry_run: dryRun }) }),
    routeConfig: (id: number) => request<{ blocked: boolean; config: unknown }>(`/proxy/routes/${id}/config`),
    dnsProviders: () => request<{ providers: ProxyDNSProvider[]; kinds: ProxyDNSProviderKind[] }>('/proxy/dns-providers'),
    createDNSProvider: (input: ProxyDNSProviderInput) =>
      request<ProxyDNSProvider>('/proxy/dns-providers', { method: 'POST', body: JSON.stringify(input) }),
    updateDNSProvider: (id: number, input: ProxyDNSProviderInput) =>
      request<ProxyDNSProvider>(`/proxy/dns-providers/${id}`, { method: 'PUT', body: JSON.stringify(input) }),
    deleteDNSProvider: (id: number) => request<void>(`/proxy/dns-providers/${id}`, { method: 'DELETE' }),
    // With id, secret fields left empty are tested with the stored values.
    testDNSProvider: (input: ProxyDNSProviderInput, id?: number) =>
      request<ProxyDNSTestResult>('/proxy/dns-providers/test', { method: 'POST', body: JSON.stringify(id ? { ...input, id } : input) }),
    certificates: () => request<{ certificates: ProxyCertificate[] }>('/proxy/certificates'),
    createCertificate: (input: ProxyCertificateInput) =>
      request<ProxyCertificate>('/proxy/certificates', { method: 'POST', body: JSON.stringify(input) }),
    updateCertificate: (id: number, input: ProxyCertificateInput) =>
      request<ProxyCertificate>(`/proxy/certificates/${id}`, { method: 'PUT', body: JSON.stringify(input) }),
    deleteCertificate: (id: number) => request<void>(`/proxy/certificates/${id}`, { method: 'DELETE' })
  },

  attention: {
    list: () => request<AttentionItem[]>(`/attention?lang=${getLocale()}`)
  },

  operations: {
    list: (f: { kind?: string; ref?: string; group?: string; active?: boolean; limit?: number } = {}) => {
      const p = new URLSearchParams();
      if (f.kind) p.set('kind', f.kind);
      if (f.ref) p.set('ref', f.ref);
      if (f.group) p.set('group', f.group);
      if (f.active) p.set('active', '1');
      if (f.limit) p.set('limit', String(f.limit));
      const qs = p.toString();
      return request<Operation[]>(`/operations${qs ? '?' + qs : ''}`);
    },
    get: (id: string) => request<Operation>(`/operations/${encodeURIComponent(id)}`),
    cancel: (id: string) => request<Operation>(`/operations/${encodeURIComponent(id)}/cancel`, { method: 'POST' })
  },

  ws: {
    // Mint a WS ticket bound to a single permission. Each endpoint
    // requires a specific perm (logs → containers.logs, stats →
    // containers.view, exec → containers.exec, events → system.view) —
    // pass the matching one. The server verifies the caller's role
    // before issuing the ticket.
    ticket: (forPerm: 'containers.view' | 'containers.logs' | 'containers.exec' | 'system.view') =>
      request<{ ticket: string }>(`/ws/ticket?for=${encodeURIComponent(forPerm)}`, { method: 'POST' })
  }
};
