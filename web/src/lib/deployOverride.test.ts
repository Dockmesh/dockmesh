import { beforeEach, describe, expect, it, vi } from 'vitest';
import { ApiError, type Confirmations } from '$lib/api';

const answers: boolean[] = [];
vi.mock('$lib/stores/confirm.svelte', () => ({ confirm: { ask: vi.fn(async () => answers.shift() ?? false) } }));

const { changedFiles, retryConfirmed } = await import('./deployOverride');

const outside = (token: string, stack = 'app') =>
  new ApiError('changed', 409, { code: 'modified_outside', stack, files: ['db.env'], confirm_token: token });
const settings = (token: string) => new ApiError('settings', 409, { code: 'settings_now_apply', settings: [], settings_token: token });

// The external OK is asked like the stack page does it, through the same confirm store.
async function askExternal(err: unknown): Promise<string> {
  if (!(err instanceof ApiError) || err.body?.code !== 'modified_outside') return '';
  const { confirm } = await import('$lib/stores/confirm.svelte');
  return (await confirm.ask({ title: '', message: '' })) ? String(err.body.confirm_token) : '';
}

function server(...errors: ApiError[]) {
  const sent: Confirmations[] = [];
  const call = async (c: Confirmations) => {
    sent.push({ external: [...c.external], settings: c.settings });
    const err = errors.shift();
    if (err) throw err;
    return 'ok';
  };
  return { sent, call };
}

describe('retryConfirmed', () => {
  beforeEach(() => {
    answers.length = 0;
  });

  it('sends back the token of each answer the user confirmed', async () => {
    answers.push(true, true, true);
    const s = server(outside('a'), outside('b', 'db'), settings('s'));
    await expect(retryConfirmed('app', askExternal, s.call)).resolves.toBe('ok');
    expect(s.sent.at(-1)).toEqual({ external: ['a', 'b'], settings: 's' });
  });

  it('asks again when the list changed after the confirmation', async () => {
    answers.push(true, true);
    const s = server(outside('a'), outside('a2'));
    await retryConfirmed('app', askExternal, s.call);
    expect(s.sent.map((c) => c.external)).toEqual([[], ['a'], ['a', 'a2']]);
  });

  it('stops when the user refuses', async () => {
    answers.push(true, false);
    const s = server(outside('a'), outside('a2'));
    await expect(retryConfirmed('app', askExternal, s.call)).rejects.toThrow('changed');
    expect(s.sent).toHaveLength(2);
  });

  it('never loops on a token the server already refused', async () => {
    answers.push(true, true);
    const s = server(outside('a'), outside('a'));
    await expect(retryConfirmed('app', askExternal, s.call)).rejects.toThrow('changed');
    expect(s.sent).toHaveLength(2);
  });
});

describe('changedFiles', () => {
  it('names the target of a file that is a link', () => {
    const links = [{ file: '.env', target: '/srv/shared.env' }];
    expect(changedFiles(['compose.yaml', '.env'], links)).toBe('compose.yaml, .env → /srv/shared.env');
    expect(changedFiles(['compose.yaml'])).toBe('compose.yaml');
  });
});
