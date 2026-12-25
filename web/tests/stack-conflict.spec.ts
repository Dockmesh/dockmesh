// A save over a compose.yaml that changed on disk is refused and offers a
// diff. Needs DOCKMESH_STACKS_ROOT of the instance on this machine.
import { test, expect, type Page } from '@playwright/test';
import { readFileSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
import { ADMIN, holdAnswer, password, signIn } from './env';

const root = process.env.DOCKMESH_STACKS_ROOT;
const original = 'services:\n  web:\n    image: busybox:1\n';
const onDisk = 'services:\n  web:\n    image: busybox:disk\n';
const mine = 'services:\n  web:\n    image: busybox:mine\n';

async function createStack(page: Page, name: string) {
  const login = await page.request.post('/api/v1/auth/login', { data: { username: ADMIN, password: password() } });
  const { access_token: token } = await login.json();
  const res = await page.request.post('/api/v1/stacks', {
    headers: { Authorization: `Bearer ${token}` },
    data: { name, compose: original }
  });
  expect(res.ok(), await res.text()).toBeTruthy();
}

async function editAndSave(page: Page, file: string) {
  await page.getByRole('tab', { name: 'Compose' }).click();
  await page.locator('.stk-toolbar').getByRole('button', { name: /^(Edit|Bearbeiten)$/ }).click();
  await page.getByLabel('compose.yaml').fill(mine);
  writeFileSync(file, onDisk);
  await page.locator('.stk-toolbar').getByRole('button', { name: /^(Save|Speichern)$/ }).click();
  const dialog = page.getByTestId('save-conflict');
  await expect(dialog).toBeVisible();
  await expect(page.getByTestId('diff-view')).toContainText('busybox:disk');
  await expect(page.getByTestId('diff-view')).toContainText('busybox:mine');
  expect(readFileSync(file, 'utf8')).toBe(onDisk);
}

test('a save over a file changed on disk shows a diff and both choices work', async ({ page }, info) => {
  test.skip(!root, 'needs DOCKMESH_STACKS_ROOT');
  const name = `conflict-${info.project.name}-${Date.now()}`;
  await signIn(page, ADMIN);
  await createStack(page, name);
  const file = join(root!, name, 'compose.yaml');

  await page.goto(`/stacks/${name}`);
  await editAndSave(page, file);
  await page.getByTestId('save-conflict-use-disk').click();
  await expect(page.getByTestId('save-conflict')).toBeHidden();
  await page.getByRole('tab', { name: 'Compose' }).click();
  await expect(page.locator('.stk-yaml-view')).toContainText('busybox:disk');
  expect(readFileSync(file, 'utf8')).toBe(onDisk);

  writeFileSync(file, original);
  await page.goto(`/stacks/${name}`);
  await editAndSave(page, file);
  await page.getByTestId('save-conflict-force').click();
  await expect(page.getByTestId('save-conflict')).toBeHidden();
  await expect.poll(() => readFileSync(file, 'utf8')).toBe(mine);

  writeFileSync(file, original);
  await page.goto(`/stacks/${name}`);
  await editAndSave(page, file);
  await page.getByTestId('save-conflict-cancel').click();
  await expect(page.getByTestId('save-conflict')).toBeHidden();
  await expect(page.getByLabel('compose.yaml')).toHaveValue(mine);
  expect(readFileSync(file, 'utf8')).toBe(onDisk);
});

// The answers replace what the editor holds or mark it as saved, so typing
// before they arrive would lose the text, or save over a newer file.
test('compose.yaml takes no edits while it is loaded or saved', async ({ page }, info) => {
  const name = `held-${info.project.name}-${Date.now()}`;
  await signIn(page, ADMIN);
  await createStack(page, name);
  const toolbar = page.locator('.stk-toolbar');
  const editor = page.getByLabel('compose.yaml');

  let release = await holdAnswer(page, `**/api/v1/stacks/${name}`, 'GET');
  await page.goto(`/stacks/${name}`);
  await page.getByRole('tab', { name: 'Compose' }).click();
  const edit = toolbar.getByRole('button', { name: /^(Edit|Bearbeiten)$/ });
  await expect(edit).toBeDisabled();
  release();
  await edit.click();
  await expect(editor).toHaveValue(original);
  await editor.fill(mine);

  release = await holdAnswer(page, `**/api/v1/stacks/${name}`, 'PUT');
  await toolbar.getByRole('button', { name: /^(Save|Speichern)$/ }).click();
  await expect(editor).not.toBeEditable();
  release();
  await expect(page.locator('.stk-yaml-view')).toContainText('busybox:mine');
});
