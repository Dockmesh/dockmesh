// Sign-in page with one enabled provider of every kind, all with the same
// slug: the lists and the LDAP endpoint are mocked, the session the LDAP
// mock hands out is a real one of the admin.
import { test, expect, type Page } from '@playwright/test';
import { ADMIN, password } from './env';

const lab = (name: string) => [{ slug: 'lab', display_name: name }];

async function mockProviders(page: Page) {
  await page.route('**/api/v1/auth/oidc/providers', (r) => r.fulfill({ json: lab('Lab') }));
  await page.route('**/api/v1/auth/oauth2/providers', (r) => r.fulfill({ json: lab('Lab Git') }));
  await page.route('**/api/v1/auth/saml/providers', (r) => r.fulfill({ json: lab('Lab') }));
  await page.route('**/api/v1/auth/ldap/providers', (r) => r.fulfill({ json: lab('Lab directory') }));
}

test('every provider kind shows, keyed by kind and slug', async ({ page }) => {
  await mockProviders(page);
  await page.goto('/login');
  await expect(page.locator('[data-provider]')).toHaveCount(3);
  // OIDC and SAML share the display name, so the kind tells them apart.
  await expect(page.locator('[data-provider="oidc:lab"]')).toContainText('Lab (OIDC)');
  await expect(page.locator('[data-provider="saml:lab"]')).toContainText('Lab (SAML)');
  await expect(page.locator('[data-provider="oauth2:lab"]')).toContainText('Lab Git');
  await expect(page.locator('#login-method option')).toHaveCount(2);
  await expect(page.locator('#login-method option[value="ldap:lab"]')).toHaveText('Lab directory');
});

for (const kind of ['saml', 'oauth2', 'oidc']) {
  test(`${kind} button starts that provider's sign-in`, async ({ page }) => {
    await mockProviders(page);
    await page.route(`**/api/v1/auth/${kind}/lab/login`, (r) => r.fulfill({ body: 'redirected', contentType: 'text/plain' }));
    await page.goto('/login');
    await page.locator(`[data-provider="${kind}:lab"]`).click();
    await page.waitForURL(`**/api/v1/auth/${kind}/lab/login`);
  });
}

test('LDAP sign-in posts to the directory and opens the app', async ({ page, request }) => {
  const login = await request.post('/api/v1/auth/login', { data: { username: ADMIN, password: password() } });
  expect(login.ok()).toBeTruthy();
  const session = await login.json();

  await mockProviders(page);
  const sent: { username: string; password: string }[] = [];
  await page.route('**/api/v1/auth/ldap/lab/login', async (r) => {
    const body = r.request().postDataJSON();
    sent.push(body);
    if (body.password !== 'right') return r.fulfill({ status: 401, json: { error: 'invalid credentials', code: 'invalid_credentials' } });
    return r.fulfill({ json: session });
  });
  let localLogins = 0;
  await page.route('**/api/v1/auth/login', (r) => {
    localLogins++;
    return r.continue();
  });

  await page.goto('/login');
  await page.locator('#login-method').selectOption('ldap:lab');
  await page.locator('#login-username').fill('  ann ');
  await page.locator('#login-password').fill('wrong');
  await page.locator('form button[type="submit"]').click();
  await expect(page.locator('.auth-error')).toBeVisible();

  await page.locator('#login-password').fill('right');
  await page.locator('form button[type="submit"]').click();
  await page.waitForURL((u) => !u.pathname.startsWith('/login'));

  expect(sent).toEqual([
    { username: 'ann', password: 'wrong' },
    { username: 'ann', password: 'right' }
  ]);
  expect(localLogins).toBe(0);
});

test('LDAP sign-in with a second factor asks for the code', async ({ page, request }) => {
  const login = await request.post('/api/v1/auth/login', { data: { username: ADMIN, password: password() } });
  expect(login.ok()).toBeTruthy();
  const session = await login.json();

  await mockProviders(page);
  await page.route('**/api/v1/auth/ldap/lab/login', (r) => r.fulfill({ json: { mfa_required: true, mfa_token: 'challenge' } }));
  const sent: unknown[] = [];
  await page.route('**/api/v1/auth/mfa', (r) => {
    sent.push(r.request().postDataJSON());
    return r.fulfill({ json: session });
  });

  await page.goto('/login');
  await page.locator('#login-method').selectOption('ldap:lab');
  await page.locator('#login-username').fill('ann');
  await page.locator('#login-password').fill('right');
  await page.locator('form button[type="submit"]').click();
  await page.locator('#login-code').fill('123456');
  await page.locator('form button[type="submit"]').click();
  await page.waitForURL((u) => !u.pathname.startsWith('/login'));
  expect(sent).toEqual([{ mfa_token: 'challenge', code: '123456' }]);
});

test('a refused directory shows the translated reason', async ({ page }) => {
  await mockProviders(page);
  await page.route('**/api/v1/auth/ldap/lab/login', (r) =>
    r.fulfill({ status: 502, json: { error: 'directory sign-in failed', code: 'ldap_signin_failed' } })
  );
  await page.goto('/login');
  await page.locator('#login-method').selectOption('ldap:lab');
  await page.locator('#login-username').fill('ann');
  await page.locator('#login-password').fill('pw');
  await page.locator('form button[type="submit"]').click();
  await expect(page.locator('.auth-error')).toBeVisible();
  await expect(page.locator('.auth-error')).not.toContainText('directory sign-in failed');
  await expect(page.locator('.auth-error')).toContainText(/server log|Server-Log/);
});

test('the directory choice is remembered and local sign-in stays available', async ({ page }) => {
  await mockProviders(page);
  await page.goto('/login');
  await page.locator('#login-method').selectOption('ldap:lab');
  await page.reload();
  await expect(page.locator('#login-method')).toHaveValue('ldap:lab');
  await page.locator('#login-method').selectOption('local');
  await page.reload();
  await expect(page.locator('#login-method')).toHaveValue('local');
});
