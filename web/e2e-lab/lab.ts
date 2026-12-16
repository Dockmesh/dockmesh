import { execFile } from 'node:child_process';
import { readFileSync } from 'node:fs';
import { request as playwrightRequest, test, expect, type APIRequestContext, type Page } from '@playwright/test';

export interface Provider {
  kind: 'oidc' | 'saml' | 'ldap';
  slug: string;
  // The display name on the sign-in page.
  name: string;
  username: string;
  password: string;
  // What the account page shows for the role the user's group maps to.
  role: string;
}

interface Lab {
  baseURL: string;
  admin: { username: string; password: string };
  providers: Provider[];
  disabledProviders: { kind: string; slug: string; name: string }[];
  // Command prefixes that run one shell line on a machine, e.g.
  // ["ssh", "root@192.0.2.10"].
  serverShell: string[];
  agentShell: string[];
}

const file = process.env.DOCKMESH_LAB_CONFIG;
if (!file) throw new Error('set DOCKMESH_LAB_CONFIG to the lab description (see e2e-lab/README.md)');
export const lab: Lab = JSON.parse(readFileSync(file, 'utf8'));

export const uniqueName = (prefix: string) => `${prefix}-${Date.now().toString(36)}`;

export function shell(prefix: string[], line: string, timeout = 60_000): Promise<string> {
  return new Promise((resolve, reject) => {
    execFile(prefix[0], [...prefix.slice(1), line], { timeout, maxBuffer: 16 << 20 }, (err, stdout, stderr) => {
      // The line can hold an enrollment token, so it stays out of the message.
      if (err) reject(new Error(`exit ${err.code ?? err.signal}: ${(stderr || stdout).slice(-2000)}`));
      else resolve(stdout.trim());
    });
  });
}

export const onServer = (line: string, timeout?: number) => shell(lab.serverShell, line, timeout);
export const onAgent = (line: string, timeout?: number) => shell(lab.agentShell, line, timeout);

// A test names what the user saw and which effect it had outside the page.
// Whoever reads the JSON report can refuse a pass that shows neither.
export function saw(what: string) {
  test.info().annotations.push({ type: 'saw', description: what });
}
export function effect(what: string) {
  test.info().annotations.push({ type: 'effect', description: what });
}

// The server can't do what the test is about and told the user so.
export function notApplicable(why: string) {
  test.info().annotations.push({ type: 'not-applicable', description: why });
}

// Something the journey needs and Dockmesh is not responsible for, such as
// the identity provider or an image pull: without it the run says nothing
// about Dockmesh.
export async function needs<T>(what: string, check: () => Promise<T>): Promise<T> {
  try {
    return await check();
  } catch (err) {
    test.info().annotations.push({ type: 'inconclusive', description: what });
    throw new Error(`${what}: ${(err as Error).message}`);
  }
}

// Playwright puts the value of a failed fill() into its error message.
export async function fillPassword(page: Page, selector: string, password: string) {
  await page.locator(selector).fill(password).catch(() => {
    throw new Error(`could not fill ${selector}`);
  });
}

export async function submitLogin(page: Page, username: string, password: string) {
  await page.locator('#login-username').fill(username);
  await fillPassword(page, '#login-password', password);
  await page.locator('form button[type="submit"]').click();
}

export const userMenu = (page: Page) => page.getByRole('navigation').locator('.user-btn');

export async function signedInAs(page: Page, username: string) {
  await page.waitForURL((u) => u.origin === new URL(lab.baseURL).origin && !u.pathname.startsWith('/login'));
  await expect(userMenu(page)).toContainText(username);
}

export async function signIn(page: Page) {
  await page.goto('/login');
  const method = page.locator('#login-method');
  if (await method.count()) await method.selectOption('local');
  await submitLogin(page, lab.admin.username, lab.admin.password);
  await signedInAs(page, lab.admin.username);
}

// For preparing, checking and cleaning up; a journey's own steps go through the page.
export async function api(): Promise<APIRequestContext> {
  const ctx = await playwrightRequest.newContext({ baseURL: lab.baseURL, ignoreHTTPSErrors: true });
  const res = await ctx.post('/api/v1/auth/login', { data: lab.admin });
  expect(res.ok(), `API sign-in: ${res.status()}`).toBeTruthy();
  const { access_token: token } = await res.json();
  await ctx.dispose();
  return playwrightRequest.newContext({
    baseURL: lab.baseURL,
    ignoreHTTPSErrors: true,
    extraHTTPHeaders: { Authorization: `Bearer ${token}` }
  });
}

export async function ok(res: Awaited<ReturnType<APIRequestContext['get']>>) {
  expect(res.ok(), `${res.url()}: ${res.status()} ${await res.text()}`).toBeTruthy();
  return res;
}
