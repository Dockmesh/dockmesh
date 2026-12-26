// A confirm dialog is about the page it was opened on. Going back to another
// stack must neither keep it open nor turn its answer on that stack.
import { test, expect, type Page } from '@playwright/test';
import { ADMIN, ROLE_USERS, password, signIn } from './env';

const missing = (name: string) => ({
  name, compose: '', env: '', compose_version: '', env_version: '', status: 'needs_recovery'
});

// Mocks two stacks with missing compose files; returns the names that get
// discarded.
async function twoMissingStacks(page: Page, a: string, b: string): Promise<string[]> {
  const discarded: string[] = [];
  for (const name of [a, b]) {
    await page.route(`**/api/v1/stacks/${name}`, (route) => route.fulfill({ json: missing(name) }));
    await page.route(`**/api/v1/stacks/${name}/discard`, (route) => {
      discarded.push(name);
      return route.fulfill({ status: 204 });
    });
  }
  return discarded;
}

// follow goes to path like a link in the app, without reloading it.
async function follow(page: Page, path: string) {
  await page.evaluate((href) => {
    const a = document.createElement('a');
    a.href = href;
    document.body.append(a);
    a.click();
  }, path);
}

const discard = /^(Discard record|Eintrag verwerfen)$/;

test('leaving a missing stack closes its discard dialog', async ({ page }) => {
  await signIn(page, ADMIN);
  const discarded = await twoMissingStacks(page, 'gone-a', 'gone-b');
  await page.goto('/stacks/gone-b');
  await expect(page.getByRole('heading', { name: 'gone-b' })).toBeVisible();
  await follow(page, '/stacks/gone-a');
  await expect(page.getByRole('heading', { name: 'gone-a' })).toBeVisible();
  await page.getByRole('button', { name: discard }).click();
  await expect(page.getByRole('dialog')).toContainText('gone-a');

  await page.goBack();
  await expect(page.getByRole('heading', { name: 'gone-b' })).toBeVisible();
  await expect(page.getByRole('dialog')).toBeHidden();
  expect(discarded).toEqual([]);

  await page.getByRole('button', { name: discard }).click();
  const dialog = page.getByRole('dialog');
  await expect(dialog).toContainText('gone-b');
  await dialog.getByRole('button').last().click();
  await expect.poll(() => discarded).toEqual(['gone-b']);
});

test('leaving a user closes the password dialog', async ({ page }) => {
  await signIn(page, ADMIN);
  const login = await page.request.post('/api/v1/auth/login', { data: { username: ADMIN, password: password() } });
  const res = await page.request.get('/api/v1/users', { headers: { Authorization: `Bearer ${(await login.json()).access_token}` } });
  const users: { id: string; username: string }[] = await res.json();
  const path = (name: string) => `/users/${users.find((u) => u.username === name)!.id}?tab=security`;

  await page.goto(path(ROLE_USERS.viewer));
  await expect(page.getByRole('heading', { name: ROLE_USERS.viewer })).toBeVisible();
  await follow(page, path(ROLE_USERS.operator));
  await expect(page.getByRole('heading', { name: ROLE_USERS.operator })).toBeVisible();
  await page.getByRole('button', { name: /^(Reset password…|Passwort zurücksetzen…)$/ }).click();
  await expect(page.getByRole('dialog')).toContainText(ROLE_USERS.operator);

  await page.goBack();
  await expect(page.getByRole('heading', { name: ROLE_USERS.viewer })).toBeVisible();
  await expect(page.getByRole('dialog')).toBeHidden();
});
