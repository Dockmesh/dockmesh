import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { createAuthStore, leaseLock, type AuthEnv, type SignOutReason } from './auth.svelte';

const LIFETIME_S = 15 * 60;

function b64url(v: unknown) {
  return btoa(JSON.stringify(v)).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '');
}

function jwt(serial: number, nowMs: number) {
  const iat = Math.floor(nowMs / 1000);
  return `${b64url({ alg: 'HS256' })}.${b64url({ iat, exp: iat + LIFETIME_S, n: serial })}.sig`;
}

const user = { id: 'u1', username: 'admin' };

function memStorage() {
  const data = new Map<string, string>();
  const storage = {
    getItem: (k: string) => data.get(k) ?? null,
    setItem: (k: string, v: string) => void data.set(k, v),
    removeItem: (k: string) => void data.delete(k)
  };
  return { data, storage };
}

// Rotating refresh tokens like the backend: each token is single use, the
// one of the last rotation returns its successor again for 30 s, and any
// other spent token revokes the session.
class FakeServer {
  serial = 0;
  valid = new Set<string>();
  last: { spent: string; at: number; pair: ReturnType<FakeServer['issue']> } | null = null;
  revoked = false;
  calls = 0;
  mode: 'ok' | 'down' | 'lost' | 'error' | 'outdated' = 'ok';

  issue() {
    this.serial++;
    const refresh = `r${this.serial}`;
    this.valid.add(refresh);
    return { access_token: jwt(this.serial, Date.now()), refresh_token: refresh, user };
  }

  fetch: typeof fetch = async (_url, init) => {
    this.calls++;
    if (this.mode === 'down') throw new TypeError('Failed to fetch');
    if (this.mode === 'error') return new Response('{"error":"refresh failed"}', { status: 500 });
    if (this.mode === 'outdated') {
      return new Response('{"error":"signed out","code":"session_outdated"}', { status: 401 });
    }
    const token = JSON.parse(String(init?.body)).refresh_token;
    if (!this.revoked && this.last?.spent === token && Date.now() - this.last.at <= 30_000) {
      return new Response(JSON.stringify(this.last.pair), { status: 200 });
    }
    if (this.revoked || !this.valid.has(token)) {
      this.revoked = true;
      return new Response('{"error":"token reuse detected"}', { status: 401 });
    }
    this.valid.delete(token);
    this.last = { spent: token, at: Date.now(), pair: this.issue() };
    if (this.mode === 'lost') throw new TypeError('Failed to fetch');
    return new Response(JSON.stringify(this.last.pair), { status: 200 });
  };
}

// One browser profile: shared localStorage, broadcast bus and lock.
class Browser {
  mem = memStorage();
  data = this.mem.data;
  storage = this.mem.storage;
  subscribers: Array<{ tab: number; fn: (msg: any) => void }> = [];
  lockTail: Promise<unknown> = Promise.resolve();
  reasons: Array<{ tab: number; reason: SignOutReason }> = [];

  constructor(readonly server: FakeServer) {}

  env(tab: number): AuthEnv {
    return {
      storage: this.storage,
      fetch: this.server.fetch,
      now: () => Date.now(),
      random: () => 0,
      setTimeout: (fn, ms) => setTimeout(fn, ms),
      clearTimeout: (id) => clearTimeout(id as ReturnType<typeof setTimeout>),
      channel: {
        post: (msg) => {
          for (const s of this.subscribers) if (s.tab !== tab) queueMicrotask(() => s.fn(msg));
        },
        subscribe: (fn) => void this.subscribers.push({ tab, fn })
      },
      lock: <T>(fn: () => Promise<T>) => {
        const run = this.lockTail.then(fn, fn);
        this.lockTail = run.catch(() => undefined);
        return run;
      },
      rememberSignOutReason: (reason) => void this.reasons.push({ tab, reason })
    };
  }

  tab(n: number) {
    return createAuthStore(this.env(n));
  }

  signIn(store: ReturnType<typeof createAuthStore>) {
    const t = this.server.issue();
    store.setSession(t.user, t.access_token, t.refresh_token);
  }
}

describe('auth store', () => {
  let server: FakeServer;
  let browser: Browser;

  beforeEach(() => {
    vi.useFakeTimers({ now: new Date('2026-10-29T08:00:00Z') });
    server = new FakeServer();
    browser = new Browser(server);
  });
  afterEach(() => {
    vi.useRealTimers();
  });

  it('shares one refresh between concurrent callers', async () => {
    const tab = browser.tab(1);
    browser.signIn(tab);
    const results = await Promise.all([tab.refresh(), tab.refresh(), tab.refresh(), tab.refresh()]);
    expect(results).toEqual([true, true, true, true]);
    expect(server.calls).toBe(1);
    expect(server.revoked).toBe(false);
    expect(tab.refreshToken).toBe('r2');
  });

  it('lets only one tab refresh and the other adopts its tokens', async () => {
    const a = browser.tab(1);
    const b = browser.tab(2);
    browser.signIn(a);
    await vi.advanceTimersByTimeAsync(0);
    expect(b.refreshToken).toBe('r1');

    const [ra, rb] = await Promise.all([a.refresh(), b.refresh()]);
    expect([ra, rb]).toEqual([true, true]);
    expect(server.calls).toBe(1);
    expect(server.revoked).toBe(false);
    expect(a.refreshToken).toBe('r2');
    expect(b.refreshToken).toBe('r2');
    expect(b.accessToken).toBe(a.accessToken);
  });

  it('schedules the refresh from the token expiry, not a fixed interval', async () => {
    const tab = browser.tab(1);
    browser.signIn(tab);
    await vi.advanceTimersByTimeAsync((LIFETIME_S - 61) * 1000);
    expect(server.calls).toBe(0);
    await vi.advanceTimersByTimeAsync(2_000);
    expect(server.calls).toBe(1);
    expect(tab.refreshToken).toBe('r2');
  });

  it('only one of several open tabs refreshes on schedule', async () => {
    const tabs = [browser.tab(1), browser.tab(2), browser.tab(3)];
    browser.signIn(tabs[0]);
    await vi.advanceTimersByTimeAsync(LIFETIME_S * 1000);
    expect(server.calls).toBe(1);
    expect(server.revoked).toBe(false);
    for (const t of tabs) {
      expect(t.isAuthenticated).toBe(true);
      expect(t.refreshToken).toBe('r2');
    }
  });

  const transient: Array<{ name: string; mode: FakeServer['mode'] }> = [
    { name: 'network error', mode: 'down' },
    { name: 'server error', mode: 'error' }
  ];
  for (const tc of transient) {
    it(`keeps the session on ${tc.name} and recovers in the background`, async () => {
      const tab = browser.tab(1);
      browser.signIn(tab);
      server.mode = tc.mode;
      const pending = tab.refresh();
      await vi.advanceTimersByTimeAsync(10_000);
      expect(await pending).toBe(false);
      expect(server.calls).toBe(4);
      expect(tab.isAuthenticated).toBe(true);
      expect(tab.refreshToken).toBe('r1');

      server.mode = 'ok';
      await vi.advanceTimersByTimeAsync(30_000);
      expect(tab.refreshToken).toBe('r2');
      expect(tab.isAuthenticated).toBe(true);
    });
  }

  it('signs every tab out with the reason when the session is outdated', async () => {
    const a = browser.tab(1);
    const b = browser.tab(2);
    browser.signIn(a);
    await vi.advanceTimersByTimeAsync(0);
    server.mode = 'outdated';
    expect(await a.refresh()).toBe(false);
    await vi.advanceTimersByTimeAsync(0);
    expect(a.isAuthenticated).toBe(false);
    expect(b.isAuthenticated).toBe(false);
    expect(browser.data.has('dockmesh_auth')).toBe(false);
    expect(browser.reasons).toEqual([
      { tab: 1, reason: 'session_outdated' },
      { tab: 2, reason: 'session_outdated' }
    ]);
  });

  it('signs out on a rejected refresh token as expired', async () => {
    const tab = browser.tab(1);
    browser.signIn(tab);
    server.valid.clear();
    expect(await tab.refresh()).toBe(false);
    expect(tab.isAuthenticated).toBe(false);
    expect(browser.reasons).toEqual([{ tab: 1, reason: 'expired' }]);
  });

  it('propagates sign-in and sign-out to other tabs', async () => {
    const a = browser.tab(1);
    const b = browser.tab(2);
    browser.signIn(a);
    await vi.advanceTimersByTimeAsync(0);
    expect(b.user?.username).toBe('admin');
    b.clear();
    await vi.advanceTimersByTimeAsync(0);
    expect(a.isAuthenticated).toBe(false);
  });

  it('refreshes soon after load when the stored token is about to expire', async () => {
    const t = server.issue();
    browser.storage.setItem('dockmesh_auth', JSON.stringify({ user, accessToken: t.access_token, refreshToken: t.refresh_token }));
    vi.setSystemTime(Date.now() + (LIFETIME_S - 30) * 1000);
    const tab = browser.tab(1);
    await vi.advanceTimersByTimeAsync(1_500);
    expect(server.calls).toBe(1);
    expect(tab.refreshToken).toBe('r2');
  });

  it('signs out instead of switching to another user signed in elsewhere', async () => {
    const a = browser.tab(1);
    const b = browser.tab(2);
    browser.signIn(a);
    await vi.advanceTimersByTimeAsync(0);
    const t = server.issue();
    a.setSession({ id: 'u2', username: 'other' }, t.access_token, t.refresh_token);
    await vi.advanceTimersByTimeAsync(0);
    expect(b.isAuthenticated).toBe(false);
  });

  it('restores the session from storage on load', () => {
    const a = browser.tab(1);
    browser.signIn(a);
    const b = browser.tab(2);
    expect(b.refreshToken).toBe('r1');
    expect(b.isAuthenticated).toBe(true);
  });
});

describe('lost refresh answers', () => {
  beforeEach(() => {
    vi.useFakeTimers({ now: new Date('2026-10-29T08:00:00Z') });
  });
  afterEach(() => {
    vi.useRealTimers();
  });

  it('stays signed in when the answer of a rotation is lost', async () => {
    const server = new FakeServer();
    const browser = new Browser(server);
    const tab = browser.tab(1);
    browser.signIn(tab);
    server.mode = 'lost';
    const done = tab.refresh();
    await vi.advanceTimersByTimeAsync(500);
    server.mode = 'ok';
    await vi.advanceTimersByTimeAsync(1_000);
    expect(await done).toBe(true);
    expect(tab.refreshToken).toBe('r2');
    expect(server.revoked).toBe(false);
  });

  it('stays signed in when the network is back after 20 s', async () => {
    const server = new FakeServer();
    const browser = new Browser(server);
    const tab = browser.tab(1);
    browser.signIn(tab);
    server.mode = 'lost';
    void tab.refresh();
    await vi.advanceTimersByTimeAsync(500);
    server.mode = 'down';
    await vi.advanceTimersByTimeAsync(19_500);
    server.mode = 'ok';
    await vi.advanceTimersByTimeAsync(10_000);
    expect(tab.refreshToken).toBe('r2');
    expect(server.revoked).toBe(false);
  });

  it('stays signed in when the answer is lost late in a long outage', async () => {
    const server = new FakeServer();
    const browser = new Browser(server);
    const tab = browser.tab(1);
    browser.signIn(tab);
    server.mode = 'down';
    void tab.refresh();
    while (server.calls < 8) await vi.advanceTimersByTimeAsync(100);
    server.mode = 'lost';
    while (server.serial < 2) await vi.advanceTimersByTimeAsync(100);
    server.mode = 'ok';
    await vi.advanceTimersByTimeAsync(20_000);
    expect(tab.refreshToken).toBe('r2');
    expect(server.revoked).toBe(false);
  });

  it('keeps the newer session another tab stored while this one waited', async () => {
    const server = new FakeServer();
    const browser = new Browser(server);
    const silent = { post: () => {}, subscribe: () => {} };
    const slow = createAuthStore({
      ...browser.env(1),
      channel: silent,
      fetch: async (...args) => {
        const res = await server.fetch(...args);
        await new Promise((r) => setTimeout(r, 5_000));
        return res;
      }
    });
    browser.signIn(slow);
    const done = slow.refresh();
    await vi.advanceTimersByTimeAsync(1_000);
    const t = server.issue();
    browser.storage.setItem('dockmesh_auth', JSON.stringify({ user: t.user, accessToken: t.access_token, refreshToken: t.refresh_token }));
    await vi.advanceTimersByTimeAsync(5_000);
    expect(await done).toBe(true);
    expect(slow.refreshToken).toBe('r3');
    expect(browser.data.get('dockmesh_auth')).toContain('r3');
  });

  // Plain-HTTP installs have no navigator.locks. A suspended tab keeps its
  // lease only for 20 s, so the next tab sends the token it already spent.
  it('shares one session when a second tab takes over an expired lease', async () => {
    const server = new FakeServer();
    const browser = new Browser(server);
    const tab = (n: number, fetch: AuthEnv['fetch']) => {
      const env = { ...browser.env(n), fetch };
      return createAuthStore({ ...env, lock: leaseLock({ ...env, storage: browser.storage }, `tab${n}`) });
    };
    const suspended = tab(1, async (...args) => {
      const res = await server.fetch(...args);
      await new Promise((r) => setTimeout(r, 25_000));
      return res;
    });
    browser.signIn(suspended);
    const other = tab(2, server.fetch);

    const first = suspended.refresh();
    await vi.advanceTimersByTimeAsync(1_000);
    const second = other.refresh();
    await vi.advanceTimersByTimeAsync(40_000);
    expect(await first).toBe(true);
    expect(await second).toBe(true);
    expect(server.calls).toBe(2);
    expect(server.revoked).toBe(false);
    expect(suspended.refreshToken).toBe('r2');
    expect(other.refreshToken).toBe('r2');
  });
});

describe('leaseLock', () => {
  beforeEach(() => {
    vi.useFakeTimers({ now: new Date('2026-10-29T08:00:00Z') });
  });
  afterEach(() => {
    vi.useRealTimers();
  });

  it('runs one holder at a time across owners', async () => {
    const { data, storage } = memStorage();
    const env = { storage, now: () => Date.now(), setTimeout: (fn: () => void, ms: number) => setTimeout(fn, ms) };
    const lockA = leaseLock(env, 'a');
    const lockB = leaseLock(env, 'b');
    let active = 0;
    let maxActive = 0;
    const work = async () => {
      active++;
      maxActive = Math.max(maxActive, active);
      await new Promise((r) => setTimeout(r, 500));
      active--;
    };
    const done = Promise.all([lockA(work), lockB(work)]);
    await vi.advanceTimersByTimeAsync(5_000);
    await done;
    expect(maxActive).toBe(1);
    expect(data.has('dockmesh_auth_refresh_lease')).toBe(false);
  });
});
