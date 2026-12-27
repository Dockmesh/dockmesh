// Loading and saving compose.yaml: no edits while a request runs, and a save
// over a file changed on disk is refused with a diff. Tests that write to disk
// need DOCKMESH_STACKS_ROOT of the instance on this machine.
import { test, expect, type Page } from '@playwright/test';
import { readFileSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
import { ADMIN, holdAnswer, password, signIn } from './env';

const root = process.env.DOCKMESH_STACKS_ROOT;
const original = 'services:\n  web:\n    image: busybox:1\n';
const onDisk = 'services:\n  web:\n    image: busybox:disk\n';
const mine = 'services:\n  web:\n    image: busybox:mine\n';

async function authorization(page: Page) {
  const login = await page.request.post('/api/v1/auth/login', { data: { username: ADMIN, password: password() } });
  return { Authorization: `Bearer ${(await login.json()).access_token}` };
}

async function createStack(page: Page, name: string) {
  const res = await page.request.post('/api/v1/stacks', {
    headers: await authorization(page),
    data: { name, compose: original }
  });
  expect(res.ok(), await res.text()).toBeTruthy();
}

// A dependency gives the first stack's page a link to the second one.
async function dependOn(page: Page, first: string, second: string) {
  const res = await page.request.put(`/api/v1/stacks/${first}/dependencies`, {
    headers: await authorization(page),
    data: { depends_on: [second] }
  });
  expect(res.ok(), await res.text()).toBeTruthy();
}

async function goToStack(page: Page, name: string) {
  await page.getByRole('tab', { name: /^(Overview|Übersicht)/ }).click();
  await page.getByRole('link', { name }).click();
  await page.waitForURL(`**/stacks/${name}`);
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
  // The stack stays locked until the answer, which is later than the write.
  const saved = page.waitForResponse((r) => r.request().method() === 'PUT' && r.ok());
  await page.getByTestId('save-conflict-force').click();
  await saved;
  await expect(page.getByTestId('save-conflict')).toBeHidden();
  expect(readFileSync(file, 'utf8')).toBe(mine);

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

test('a failed reload keeps the files and the edit', async ({ page }, info) => {
  test.skip(!root, 'needs DOCKMESH_STACKS_ROOT');
  const name = `reload-${info.project.name}-${Date.now()}`;
  await signIn(page, ADMIN);
  await createStack(page, name);
  await page.goto(`/stacks/${name}`);
  await page.getByRole('tab', { name: 'Compose' }).click();
  await page.locator('.stk-toolbar').getByRole('button', { name: /^(Edit|Bearbeiten)$/ }).click();
  const editor = page.getByLabel('compose.yaml');
  await editor.fill(mine);

  await page.route(`**/api/v1/stacks/${name}`, (route) => route.fulfill({ status: 502, body: 'bad gateway' }));
  // The server ignores changes to a file for a moment after writing it itself.
  const reload = page.getByRole('button', { name: /^(Reload|Neu laden)$/ });
  await expect(async () => {
    writeFileSync(join(root!, name, 'compose.yaml'), onDisk);
    await expect(reload).toBeVisible({ timeout: 1000 });
  }).toPass();
  const failed = page.waitForResponse((r) => r.url().endsWith(`/stacks/${name}`) && r.status() === 502);
  await reload.click();
  await failed;
  await expect(editor).toBeEditable();
  await expect(editor).toHaveValue(mine);
  await expect(page.locator('.stk-toolbar').getByRole('button', { name: /^(Save|Speichern)$/ })).toBeEnabled();
});

// Overwriting from the second stack's page would write the first stack's files
// into it.
test('a refused save asks nothing on the page of another stack', async ({ page }, info) => {
  test.skip(!root, 'needs DOCKMESH_STACKS_ROOT');
  const first = `first-${info.project.name}-${Date.now()}`;
  const second = `second-${info.project.name}-${Date.now()}`;
  await signIn(page, ADMIN);
  await createStack(page, first);
  await createStack(page, second);
  await dependOn(page, first, second);

  await page.goto(`/stacks/${first}`);
  await page.getByRole('tab', { name: 'Compose' }).click();
  await page.locator('.stk-toolbar').getByRole('button', { name: /^(Edit|Bearbeiten)$/ }).click();
  await page.getByLabel('compose.yaml').fill(mine);
  writeFileSync(join(root!, first, 'compose.yaml'), onDisk);
  const release = await holdAnswer(page, `**/api/v1/stacks/${first}`, 'PUT');
  const refused = page.waitForResponse((r) => r.request().method() === 'PUT' && r.status() === 409);
  await page.locator('.stk-toolbar').getByRole('button', { name: /^(Save|Speichern)$/ }).click();
  await goToStack(page, second);
  release();
  await refused;
  await expect(page.getByText(/^(Save failed|Speichern fehlgeschlagen)$/)).toBeVisible();
  await expect(page.getByTestId('save-conflict')).toBeHidden();
});

test('a failed first load can be retried and shows no other stack', async ({ page }, info) => {
  const [first, second] = ['a', 'b'].map((s) => `retry-${s}-${info.project.name}-${Date.now()}`);
  await signIn(page, ADMIN);
  await createStack(page, first);
  await createStack(page, second);
  await dependOn(page, first, second);
  await page.goto(`/stacks/${first}`);
  await page.getByRole('tab', { name: 'Compose' }).click();
  await expect(page.locator('.stk-yaml-view')).toContainText('busybox:1');

  let fail = true;
  await page.route(`**/api/v1/stacks/${second}`, (route) =>
    fail ? route.fulfill({ status: 500, json: { error: 'no answer' } }) : route.fallback()
  );
  await goToStack(page, second);
  const retry = page.getByRole('button', { name: /^(Retry|Erneut versuchen)$/ });
  await expect(retry).toBeVisible();
  await page.getByRole('tab', { name: 'Compose' }).click();
  await expect(page.locator('.stk-yaml-view')).not.toContainText('busybox:1');
  fail = false;
  await retry.click();
  await expect(page.locator('.stk-yaml-view')).toContainText('busybox:1');
  await expect(retry).toBeHidden();
});

test('save and deploy says that it did not deploy after a change to another stack', async ({ page }, info) => {
  const [first, second] = ['a', 'b'].map((s) => `left-${s}-${info.project.name}-${Date.now()}`);
  await signIn(page, ADMIN);
  await createStack(page, first);
  await createStack(page, second);
  await dependOn(page, first, second);
  await page.goto(`/stacks/${first}`);
  await page.getByRole('tab', { name: 'Compose' }).click();
  await page.locator('.stk-toolbar').getByRole('button', { name: /^(Edit|Bearbeiten)$/ }).click();
  await page.getByLabel('compose.yaml').fill(mine);
  const release = await holdAnswer(page, `**/api/v1/stacks/${first}`, 'PUT');
  const sent = page.waitForRequest((r) => r.method() === 'PUT');
  await page.locator('.stk-toolbar').locator('.dm-btn-primary').click();
  await sent;
  await goToStack(page, second);
  release();
  await expect(page.getByText(new RegExp(`${first} (saved, not deployed|gespeichert, nicht deployt)`))).toBeVisible();
});

test('a reload during a save that is refused keeps the text', async ({ page }, info) => {
  test.skip(!root, 'needs DOCKMESH_STACKS_ROOT');
  const name = `reload-${info.project.name}-${Date.now()}`;
  await signIn(page, ADMIN);
  await createStack(page, name);
  await page.goto(`/stacks/${name}`);
  await page.getByRole('tab', { name: 'Compose' }).click();
  await page.locator('.stk-toolbar').getByRole('button', { name: /^(Edit|Bearbeiten)$/ }).click();
  await page.getByLabel('compose.yaml').fill(mine);
  // The server ignores changes to a file for a moment after writing it itself.
  const reload = page.getByRole('button', { name: /^(Reload|Neu laden)$/ });
  await expect(async () => {
    writeFileSync(join(root!, name, 'compose.yaml'), onDisk);
    await expect(reload).toBeVisible({ timeout: 1000 });
  }).toPass();
  const release = await holdAnswer(page, `**/api/v1/stacks/${name}`, 'PUT');
  const sent = page.waitForRequest((r) => r.method() === 'PUT');
  await page.locator('.stk-toolbar').getByRole('button', { name: /^(Save|Speichern)$/ }).click();
  await sent;
  const reloaded = page.waitForResponse((r) => r.request().method() === 'GET' && r.url().endsWith(`/api/v1/stacks/${name}`));
  await reload.click();
  await reloaded;
  release();
  await expect(page.getByTestId('save-conflict')).toBeVisible();
  await expect(page.getByTestId('diff-view')).toContainText('busybox:mine');
  await page.getByTestId('save-conflict-cancel').click();
  await expect(page.getByLabel('compose.yaml')).toHaveValue(mine);
});
