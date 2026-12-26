// A confirm dialog is about the page it was opened on. Going back to another
// stack must neither keep it open nor turn its answer on that stack. Needs
// DOCKMESH_STACKS_ROOT of the instance on this machine.
import { test, expect, type Page } from '@playwright/test';
import { ADMIN, signIn } from './env';

const missing = (name: string) => ({
  name, compose: '', env: '', compose_version: '', env_version: '', status: 'needs_recovery'
});

// Two stacks whose compose files are missing, as the server lists them.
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

const discard = /^(Discard record|Eintrag verwerfen)$/;

test('leaving a missing stack closes its discard dialog', async ({ page }) => {
  await signIn(page, ADMIN);
  const discarded = await twoMissingStacks(page, 'gone-a', 'gone-b');
  await page.goto('/stacks/gone-b');
  await expect(page.getByRole('heading', { name: 'gone-b' })).toBeVisible();
  await page.evaluate(() => {
    const a = document.createElement('a');
    a.href = '/stacks/gone-a';
    document.body.append(a);
    a.click();
  });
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
