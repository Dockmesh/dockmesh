import { describe, expect, it } from 'vitest';
import { heaviest, servicesByStack, spreadLine, taskProblems, RESTART_WINDOW_MS, drainOutcomeText, drainReasonText, drainDataText, nodeRefusedText, nodePlatform, parseLabels, networkRefusalText, networkOptions, labelText, netErrorText, joinRefusalText, joinCheckText, joinErrorText, nodeRemoveRefusedText, objectOrigin, objectUsers, objectErrorText } from './cluster';
import type { ClusterDistribution, SwarmTask, NodeAvailabilityImpact, SwarmObject } from './api';

const now = Date.parse('2026-11-20T12:00:00Z');
const ago = (min: number) => new Date(now - min * 60_000).toISOString();
let seq = 0;
function task(p: Partial<SwarmTask>): SwarmTask {
  seq++;
  return { id: `t${seq}`, service_id: 'web', desired_state: 'running', state: 'running', updated_at: ago(1), ...p };
}

describe('taskProblems', () => {
  it('marks the newest task of a failed slot', () => {
    const failed = task({ slot: 1, state: 'failed', desired_state: 'running', updated_at: ago(1), error: 'exit 1' });
    const got = taskProblems([task({ slot: 1, state: 'shutdown', desired_state: 'shutdown', updated_at: ago(90) }), failed], now);
    expect([...got.entries()]).toEqual([[failed.id, { kind: 'failed', failures: 1, lastError: 'exit 1' }]]);
  });
  it('marks a slot that failed twice in the window, even while it runs again', () => {
    const running = task({ slot: 2, updated_at: ago(1) });
    const got = taskProblems([running, task({ slot: 2, state: 'failed', updated_at: ago(5), error: 'task: non-zero exit (1)' }), task({ slot: 2, state: 'rejected', updated_at: ago(30) })], now);
    expect(got.get(running.id)).toEqual({ kind: 'restarting', failures: 2, lastError: 'task: non-zero exit (1)' });
  });
  it('ignores failures older than the window and updates that shut tasks down', () => {
    const old = ago(RESTART_WINDOW_MS / 60_000 + 5);
    const tasks = [
      task({ slot: 3, updated_at: ago(1) }),
      task({ slot: 3, state: 'failed', updated_at: ago(10) }),
      task({ slot: 3, state: 'failed', updated_at: old }),
      task({ slot: 4, updated_at: ago(1) }),
      task({ slot: 4, state: 'shutdown', desired_state: 'shutdown', updated_at: ago(2) }),
      task({ slot: 4, state: 'shutdown', desired_state: 'shutdown', updated_at: ago(3) })
    ];
    expect(taskProblems(tasks, now).size).toBe(0);
  });
  it('keys global tasks by node', () => {
    const a = task({ service_id: 'agent', node_id: 'n1', state: 'failed' });
    const b = task({ service_id: 'agent', node_id: 'n2' });
    const got = taskProblems([a, b], now);
    expect([...got.keys()]).toEqual([a.id]);
  });
  it('does not flag a failed task the scheduler already wants shut down', () => {
    expect(taskProblems([task({ slot: 5, state: 'failed', desired_state: 'shutdown' })], now).size).toBe(0);
  });
});

describe('servicesByStack', () => {
  it('groups by stack, stacks by name, loose services last', () => {
    const got = servicesByStack([{ name: 'solo' }, { name: 'shop_web', stack: 'shop' }, { name: 'mon_graf', stack: 'mon' }, { name: 'shop_api', stack: 'shop' }]);
    expect(got.map((g) => [g.stack, g.services.map((s) => s.name)])).toEqual([
      ['mon', ['mon_graf']],
      ['shop', ['shop_api', 'shop_web']],
      ['', ['solo']]
    ]);
  });
});

describe('spread', () => {
  const d = (heavy: boolean[], tasks: number[], stale = false): ClusterDistribution => ({
    nodes: tasks.map((t, i) => ({ id: `n${i}`, hostname: `m${i}`, role: 'manager', tasks: t, counted: true, heavy: heavy[i] })),
    tasks: tasks.reduce((a, b) => a + b, 0),
    counted_nodes: tasks.length,
    fair_share: 0,
    stale
  });
  it('names the busiest heavy node', () => {
    const x = d([true, false, true], [12, 2, 14]);
    expect(heaviest(x)?.id).toBe('n2');
    expect(spreadLine(x)).toEqual({ text: 'Load spread: uneven · m2 runs 14 of 28 tasks', uneven: true });
  });
  it('says even when no node is heavy, nothing for no tasks or a stale list', () => {
    expect(spreadLine(d([false, false], [3, 3]))?.uneven).toBe(false);
    expect(spreadLine(d([false], [0]))).toBeNull();
    expect(spreadLine(d([true, false], [9, 1], true))).toBeNull();
    expect(heaviest(d([true, false], [9, 1], true))).toBeNull();
  });
});

describe('drain preview texts', () => {
  const svc = (o: Partial<NodeAvailabilityImpact>): NodeAvailabilityImpact => ({ id: 's', name: 'app_web', mode: 'replicated', tasks: 1, placeable: 0, outcome: 'no_node', ...o });

  it('names the replicas that can still run', () => {
    expect(drainOutcomeText(svc({ outcome: 'partial', replicas: 3, tasks: 2, placeable: 1 }))).toContain('2 of 3');
    expect(drainOutcomeText(svc({ outcome: 'partial', mode: 'replicated-job', tasks: 2, placeable: 1 }))).toContain('1 of 2');
  });

  it('lists the reason with its nodes', () => {
    expect(drainReasonText({ code: 'constraint', detail: 'node.hostname == w1', nodes: ['m1', 'm2'] })).toContain('node.hostname == w1');
    expect(drainReasonText({ code: 'constraint', detail: 'node.hostname == w1', nodes: ['m1', 'm2'] })).toContain('m1, m2');
    expect(drainReasonText({ code: 'host_port', detail: '8080/tcp', nodes: ['m3'] })).toContain('8080/tcp');
  });

  it('tells volume, anonymous volume and bind mount data apart', () => {
    expect(drainDataText({ service: 'app_db', type: 'volume', source: 'app_data', target: '/data' })).toContain('app_data');
    expect(drainDataText({ service: 'app_db', type: 'volume', target: '/var/lib/x' })).toContain('/var/lib/x');
    expect(drainDataText({ service: 'app_db', type: 'bind', source: '/srv/app', target: '/srv' })).toContain('/srv/app');
  });

  it('maps refusals and leaves other errors alone', () => {
    expect(nodeRefusedText('last_active', 'w1')).toContain('w1');
    expect(nodeRefusedText('no_quorum', 'w1')).toBeTruthy();
    expect(nodeRefusedText(undefined, 'w1')).toBeNull();
    expect(nodeRemoveRefusedText('manager', 'm1')).toContain('docker node demote');
    expect(nodeRemoveRefusedText('node_running', 'w2')).toContain('docker swarm leave');
    expect(nodeRemoveRefusedText('agent_too_old', 'w2')).toContain('too old');
    expect(nodeRemoveRefusedText('last_active', 'w2')).toContain('last active');
  });

  it('shows the platform', () => {
    expect(nodePlatform({ os: 'linux', arch: 'x86_64' })).toBe('linux/x86_64');
    expect(nodePlatform({})).toBe('');
  });
});

describe('parseLabels', () => {
  it('reads key=value lines and bare keys', () => {
    expect(parseLabels('team=web\n\n  tier = a=b \nflag')).toEqual({ labels: { team: 'web', tier: 'a=b', flag: '' }, error: null });
  });
  it('names the first line that is no label', () => {
    expect(parseLabels('ok=1\n=x\nlater=2').error).toBe('=x');
    expect(parseLabels('a b=1').error).toBe('a b=1');
  });
});

describe('networkRefusalText', () => {
  it('has a text for every refusal', () => {
    for (const r of ['ingress', 'stack', 'services', 'external', 'unreadable', 'containers'] as const) {
      expect(networkRefusalText(r)).not.toBe(r);
    }
  });
  it('names the unreadable stacks and the fix', () => {
    const named = networkRefusalText('unreadable', { unreadable_stacks: ['broken'], hidden_unreadable_stacks: 0 });
    expect(named).toContain('broken');
    expect(named).toContain('fix its compose file');
    expect(networkRefusalText('unreadable', { unreadable_stacks: ['a'], hidden_unreadable_stacks: 2 })).toContain('a, 2 you can');
    const hidden = networkRefusalText('unreadable', { unreadable_stacks: [], hidden_unreadable_stacks: 3 });
    expect(hidden).toContain('3 stack(s)');
    expect(hidden).not.toContain('Open the stack');
  });
});

describe('network helpers', () => {
  it('lists the options that are set', () => {
    expect(networkOptions({ id: 'a', name: 'x', driver: 'overlay', created_at: '', attachable: true, encrypted: true })).toBe('encrypted, attachable');
    expect(networkOptions({ id: 'a', name: 'x', driver: 'overlay', created_at: '' })).toBe('');
  });
  it('writes labels as key=value', () => {
    expect(labelText({ a: '1', b: '' })).toEqual(['a=1', 'b']);
    expect(labelText(undefined)).toEqual([]);
  });
  it('names an old agent', () => {
    expect(netErrorText({ body: { code: 'agent_too_old' }, message: 'x' })).not.toBe('x');
    expect(netErrorText({ body: { code: 'other' }, message: 'refused' })).toBe('refused');
  });
});

describe('worker join', () => {
  it('has a text for every refusal', () => {
    for (const code of ['host_offline', 'agent_too_old', 'state_unknown', 'in_swarm', 'not_linux', 'no_managers', 'ports_closed'] as const) {
      expect(joinRefusalText(code)).not.toBe('');
    }
    expect(joinRefusalText(undefined)).toBe('');
  });
  it('names each check outcome', () => {
    const c = { addr: '10.0.0.1', port: 2377 };
    const texts = new Set([
      joinCheckText({ ...c, ok: true }),
      joinCheckText({ ...c, ok: false, error: 'timeout' }),
      joinCheckText({ ...c, ok: false, error: 'refused' }),
      joinCheckText({ ...c, ok: false, error: 'unreachable' }),
      joinCheckText({ ...c, ok: false })
    ]);
    expect(texts.size).toBe(5);
  });
  it('maps error codes and keeps the server text otherwise', () => {
    expect(joinErrorText({ body: { code: 'swarm_join_advertise_addr' }, message: 'x' })).not.toBe('x');
    expect(joinErrorText({ body: { code: 'swarm_join_refused', refused: 'ports_closed' }, message: 'x' })).toBe(joinRefusalText('ports_closed'));
    expect(joinErrorText({ body: { code: 'swarm_join_refused', refused: 'no_quorum' }, message: 'no quorum' })).toBe('no quorum');
    expect(joinErrorText({ body: { code: 'swarm_join_failed' }, message: 'the host could not join' })).toBe('the host could not join');
  });
});

describe('Swarm objects', () => {
  const obj = (p: Partial<SwarmObject>): SwarmObject => ({ id: 'x', name: 'x', kind: 'external', managed: false, created_at: '', updated_at: '', used_by: [], ...p });
  it('names who created an object', () => {
    expect(objectOrigin(obj({ kind: 'stack', stack: 'sec' }))).toContain('sec');
    expect(objectOrigin(obj({ kind: 'stack' }))).toBe('by a stack');
    expect(objectOrigin(obj({}))).toBe('outside Dockmesh');
  });
  it('marks services that use only the previous version', () => {
    const o = obj({ used_by: [
      { service_id: 'a', service: 'sec_api', current: true, previous: true },
      { service_id: 'b', service: 'sec_web', current: false, previous: true }
    ] });
    expect(objectUsers(o)).toBe('sec_api, sec_web (previous version only)');
    expect(objectUsers(obj({ hidden_users: 3 }))).toBe('3 services');
    expect(objectUsers(obj({}))).toBe('');
  });
});

describe('objectErrorText', () => {
  it('explains the codes a write can fail with', () => {
    expect(objectErrorText({ body: { code: 'encryption_off' }, message: 'x' })).toContain('DOCKMESH_SECRETS_ENCRYPT_ENV');
    expect(objectErrorText({ body: { code: 'agent_too_old' }, message: 'x' })).toContain('too old');
    expect(objectErrorText({ body: { code: 'swarm_object_in_use' }, message: 'tok is in use by sec_api' })).toBe('tok is in use by sec_api');
  });
});
