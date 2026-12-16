import { test, expect, type Page } from '@playwright/test';
import { api, effect, fillPassword, lab, needs, notApplicable, saw, signedInAs, submitLogin, userMenu, type Provider } from './lab';

function provider(kind: Provider['kind']): Provider {
  const p = lab.providers.find((x) => x.kind === kind);
  if (!p) throw new Error(`the lab config has no ${kind} provider`);
  return p;
}

async function account(username: string) {
  const ctx = await api();
  const users: { username: string; assignments?: { role: string; via?: string }[] }[] = await (await ctx.get('/api/v1/users')).json();
  await ctx.dispose();
  return users.find((u) => u.username === username);
}

async function showsRole(page: Page, p: Provider) {
  await signedInAs(page, p.username);
  await userMenu(page).click();
  await page.getByRole('menuitem', { name: 'My account' }).click();
  const access = page.locator('.acc-aside-pills');
  await expect(access).toContainText(p.role);
  saw(`signed in as ${p.username}, access "${(await access.innerText()).trim()}"`);
  const via = (await account(p.username))?.assignments?.map((a) => a.via ?? '').join(', ') ?? '';
  expect(via, 'the role comes from the group, not from the default').toContain(' group ');
  effect(`the server stores the role with "${via}"`);
}

async function identityProviderForm(page: Page, p: Provider) {
  await page.waitForURL((u) => u.origin !== new URL(lab.baseURL).origin);
  await needs("the identity provider's sign-in form", () => page.locator('#kc-form-login').waitFor());
  await page.locator('#username').fill(p.username);
  await fillPassword(page, '#password', p.password);
  await page.locator('#kc-login').click();
}

test.beforeEach(async ({ page }) => {
  await page.goto('/login');
});

test('sign-in local', async ({ page }) => {
  await submitLogin(page, lab.admin.username, lab.admin.password);
  await signedInAs(page, lab.admin.username);
  saw(`signed in as ${lab.admin.username}`);
  const me = await page.evaluate(async () => {
    const { accessToken } = JSON.parse(localStorage.getItem('dockmesh_auth') ?? '{}');
    const res = await fetch('/api/v1/me', { headers: { Authorization: `Bearer ${accessToken}` } });
    return { status: res.status, body: await res.json() };
  });
  expect(me.status).toBe(200);
  expect(me.body.username).toBe(lab.admin.username);
  effect('the session answers /me');
});

test('sign-in wrong password refused', async ({ page }) => {
  const answer = page.waitForResponse((r) => r.url().endsWith('/api/v1/auth/login'));
  await submitLogin(page, lab.admin.username, `${lab.admin.password}-wrong`);
  expect((await answer).status()).toBe(401);
  await expect(page.getByRole('alert')).toContainText('Wrong username or password');
  saw(await page.getByRole('alert').innerText());
  await page.goto('/stacks');
  await expect(page).toHaveURL(/\/login/);
  expect(await page.evaluate(() => localStorage.getItem('dockmesh_auth'))).toBeNull();
  effect('no session: /stacks leads back to the sign-in page');
});

test('sign-in oidc', async ({ page }) => {
  const p = provider('oidc');
  await page.getByRole('button', { name: `Continue with ${p.name}`, exact: true }).click();
  await identityProviderForm(page, p);
  await showsRole(page, p);
});

test('sign-in saml', async ({ page }) => {
  const p = provider('saml');
  await page.getByRole('button', { name: `Continue with ${p.name}`, exact: true }).click();
  await identityProviderForm(page, p);
  if (new URL(lab.baseURL).protocol === 'http:') {
    // Browsers keep the state cookie back from the provider's cross-site POST.
    const alert = page.getByRole('alert');
    await expect(alert).toContainText('must be reached over HTTPS');
    saw(await alert.innerText());
    expect(await page.evaluate(() => localStorage.getItem('dockmesh_auth'))).toBeNull();
    effect('no session');
    notApplicable('SAML needs HTTPS');
    return;
  }
  await showsRole(page, p);
});

test('sign-in ldap', async ({ page }) => {
  const p = provider('ldap');
  await page.locator('#login-method').selectOption(`ldap:${p.slug}`);
  await submitLogin(page, p.username, `${p.password}-wrong`);
  await expect(page.getByRole('alert')).toContainText('Wrong username or password');
  await submitLogin(page, p.username, p.password);
  await showsRole(page, p);
});

test('sign-in disabled provider not shown', async ({ page }) => {
  const ctx = await api();
  for (const { kind, slug, name } of lab.disabledProviders) {
    const configured: { slug: string; display_name: string; enabled: boolean }[] = await (await ctx.get(`/api/v1/${kind}/providers`)).json();
    expect(configured.find((p) => p.slug === slug), `${kind}:${slug}`).toMatchObject({ display_name: name, enabled: false });
  }
  await ctx.dispose();
  const shown = provider('oidc');
  await expect(page.getByRole('button', { name: `Continue with ${shown.name}`, exact: true })).toBeVisible();
  let refused = 0;
  for (const { kind, slug, name } of lab.disabledProviders) {
    await expect(page.locator('form')).not.toContainText(name);
    if (kind === 'ldap') continue;
    const res = await page.request.get(`/api/v1/auth/${kind}/${slug}/login`, { maxRedirects: 0 });
    expect(res.status(), `${kind}:${slug} starts no sign-in`).toBeGreaterThanOrEqual(400);
    refused++;
  }
  saw(`only enabled providers, without ${lab.disabledProviders.map((p) => `${p.kind}:${p.slug}`).join(', ')}`);
  expect(refused, 'a disabled OIDC or SAML provider to try').toBeGreaterThan(0);
  effect(`${refused} of their sign-in addresses refuse to start`);
});
