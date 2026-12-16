import { test, expect } from '@playwright/test';
import { App, composeFile, imageReady } from './app';
import { effect, saw, signIn, uniqueName } from './lab';

test.describe.configure({ mode: 'serial' });

const app = new App(uniqueName('e2e-app'), 18471);
const NOTE = `written before the redeploy ${app.stack}`;

test.afterAll(() => app.remove());

test('stack create and deploy', async ({ page }) => {
  await imageReady();
  await signIn(page);
  await page.goto('/stacks');
  await page.getByRole('button', { name: 'New stack' }).first().click();
  const dialog = page.getByRole('dialog');
  await dialog.getByPlaceholder('my-stack').fill(app.stack);
  const host = dialog.locator('#new-host');
  if (await host.count()) await host.selectOption('local');
  await dialog.locator('#compose').fill(composeFile(app.port, 'first version'));
  await dialog.getByRole('button', { name: 'Create & deploy' }).click();
  await expect(dialog).toBeHidden({ timeout: 180_000 });

  await page.goto(`/stacks/${app.stack}`);
  for (const service of ['web', 'notes']) {
    await expect(page.locator('.dm-tr').filter({ has: page.getByRole('link', { name: service, exact: true }) })).toContainText(/running/i);
  }
  saw('both services running');
  await app.greets('first version');
  expect(await app.containers('{{.Label "com.docker.compose.service"}} {{.State}}')).toBe('notes running\nweb running');
  effect('the app answers over HTTP; web started after notes was healthy');
});

test('stack ignored settings listed', async ({ page }) => {
  await signIn(page);
  await page.goto(`/stacks/${app.stack}`);
  const notice = page.getByTestId('compose-warnings');
  await expect(notice).toContainText('Compose settings without effect');
  await notice.locator('summary').click();
  await expect(notice).toContainText('deploy.placement');
  saw(await notice.locator('summary').innerText());
  expect(await app.containers('{{.State}}')).toBe('running\nrunning');
  effect('the stack runs although its placement asks for a worker node');
});

test('stack edit and redeploy keeps the volume', async ({ page }) => {
  await app.write(NOTE);
  expect(await app.notes()).toBe(NOTE);
  const before = await app.containers('{{.Label "com.docker.compose.service"}} {{.ID}}');

  await signIn(page);
  await page.goto(`/stacks/${app.stack}`);
  await page.getByRole('tab', { name: 'Compose' }).click();
  await page.getByRole('button', { name: 'Edit', exact: true }).click();
  await page.getByRole('textbox', { name: 'compose.yaml' }).fill(composeFile(app.port, 'second version'));
  await page.getByRole('button', { name: 'Save & deploy' }).click();
  await expect(page.getByText('Deployed', { exact: true })).toBeVisible({ timeout: 180_000 });
  saw('"Deployed" after Save & deploy');

  await app.greets('second version');
  expect(await app.containers('{{.Label "com.docker.compose.service"}} {{.ID}}')).not.toBe(before);
  expect(await app.notes()).toBe(NOTE);
  expect(await app.noteFile()).toBe(NOTE);
  effect('the new version answers and the note in the volume is unchanged');
});
