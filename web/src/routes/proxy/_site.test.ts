import { describe, expect, it } from 'vitest';
import { MAX_LABEL_PORTS, labelPorts, swarmUpstream, upstreamLabel } from './_site';

describe('labelPorts', () => {
  it.each([
    [undefined, []],
    ['8080', [8080]],
    ['8080, 9000', [8080, 9000]],
    ['', []],
    ['8080,', []],
    ['8080,ssh', []],
    ['0', []],
    ['65536', []],
    ['8000-8010', []],
    ['1e3', []],
    ['+8080', []],
    [Array(MAX_LABEL_PORTS + 1).fill('1').join(','), []]
  ])('%s', (v, want) => {
    expect(labelPorts(v)).toEqual(want);
  });
});

describe('swarm targets', () => {
  const t = { cluster_id: '5ykb2x7rq4ylzts0yfd1bmcop', service: 'app_web', port: 8080 };
  it('writes the upstream form the server parses', () => {
    expect(swarmUpstream(t)).toBe('swarm:5ykb2x7rq4ylzts0yfd1bmcop/app_web:8080');
  });
  it('labels the target by service and cluster', () => {
    const s = { upstream: swarmUpstream(t), swarm_target: t };
    expect(upstreamLabel(s, undefined, 'prod')).toContain('app_web:8080');
    expect(upstreamLabel(s, undefined, 'prod')).toContain('prod');
    expect(upstreamLabel(s)).toContain('5ykb2x7rq4yl');
  });
});
