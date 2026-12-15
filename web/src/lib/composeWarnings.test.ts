import { describe, expect, it } from 'vitest';
import { summarizeKeyWarnings } from './composeWarnings';

const w = (service: string | undefined, key: string) => ({ service, key, message: 'x' });

describe('summarizeKeyWarnings', () => {
  it('groups keys by service', () => {
    expect(summarizeKeyWarnings([w(undefined, 'networks.back.ipam'), w('db', 'shm_size'), w('web', 'init'), w('web', 'ulimits')]))
      .toBe('networks.back.ipam; db: shm_size; web: init, ulimits');
  });
  it('cuts a long list', () => {
    const many = Array.from({ length: 9 }, (_, i) => w('web', `k${i}`));
    expect(summarizeKeyWarnings(many)).toBe('web: k0, k1, k2, k3, k4, k5, k6, k7, …');
  });
});
