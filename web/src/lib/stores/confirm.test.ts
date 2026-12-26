import { describe, expect, it } from 'vitest';
import { confirm } from './confirm.svelte';

const ask = (title: string) => confirm.ask({ title, message: '' });

describe('confirm.leave', () => {
  it('cancels the open dialog and the ones waiting behind it', async () => {
    const open = ask('open');
    const waiting = ask('waiting');
    confirm.leave();
    expect(await open).toBe(false);
    expect(await waiting).toBe(false);
    expect(confirm.current).toBeNull();
  });

  it('leaves dialogs of the next page alone', async () => {
    confirm.leave();
    const next = ask('next');
    expect(confirm.current?.title).toBe('next');
    confirm.accept();
    expect(await next).toBe(true);
  });
});
