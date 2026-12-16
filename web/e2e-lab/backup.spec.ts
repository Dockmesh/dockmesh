import { test, expect } from '@playwright/test';
import { deployedApp, imageReady, type App } from './app';
import { api, effect, onServer, saw, signIn, uniqueName } from './lab';

const stack = uniqueName('e2e-backup');
const job = `${stack}-job`;
const ORIGINAL = `original ${stack}`;
let app: App | undefined;

test.afterAll(async () => {
  const ctx = await api();
  const jobs: { id: number; name: string }[] = await (await ctx.get('/api/v1/backups/jobs')).json();
  for (const j of jobs.filter((x) => x.name === job)) await ctx.delete(`/api/v1/backups/jobs/${j.id}`);
  await ctx.dispose();
  await app?.remove();
});

test('backup run and restore brings the original back', async ({ page }) => {
  await imageReady();
  app = await deployedApp(stack, 18472, 'backed up');
  await app.write(ORIGINAL);
  expect(await app.noteFile()).toBe(ORIGINAL);

  await signIn(page);
  await page.goto('/backups');
  await page.getByRole('button', { name: 'New backup job' }).first().click();
  const wizard = page.getByRole('dialog');
  await wizard.locator('#job-name').fill(job);
  await wizard.getByRole('button', { name: 'Single stack' }).click();
  await wizard.locator('#src-stack').selectOption(stack);
  await wizard.getByRole('button', { name: 'Next' }).click();
  await wizard.getByRole('button', { name: 'Next' }).click();
  await wizard.getByRole('button', { name: 'New target' }).click();
  await expect(wizard.locator('#t-path')).not.toHaveValue('');
  await wizard.getByRole('button', { name: 'Next' }).click();
  await wizard.getByRole('button', { name: 'Create job' }).click();
  await expect(wizard).toBeHidden();

  await page.getByRole('link', { name: job, exact: true }).click();
  await page.getByRole('button', { name: 'Run now' }).click();
  const run = page.getByRole('table', { name: new RegExp(job) }).getByRole('row').first();
  await expect(run).toContainText(/succeeded/i, { timeout: 120_000 });
  saw('backup run succeeded');

  await app.write('changed after the backup');
  await onServer(`sudo touch "$(sudo docker volume inspect -f '{{.Mountpoint}}' ${stack}_notes)/added-later"`);
  expect(await app.notes()).toBe('changed after the backup');

  // Replacing a volume needs its containers stopped, as the dialog says.
  await page.goto(`/stacks/${stack}`);
  await page.getByRole('button', { name: 'Stop', exact: true }).click();
  await expect.poll(() => app!.containers('{{.State}}'), { timeout: 60_000 }).not.toContain('running');

  await page.goto('/backups?tab=jobs');
  await page.getByRole('link', { name: job, exact: true }).click();
  await run.click();
  await page.getByRole('button', { name: 'Restore…' }).click();
  const restore = page.getByRole('dialog');
  await restore.locator('#rs-target').fill(stack);
  await restore.locator('#rs-confirm').fill(stack);
  await restore.getByRole('button', { name: 'Replace and restore' }).click();
  const progress = page.getByRole('dialog').filter({ hasText: 'Steps' });
  await expect(progress).toContainText(/succeeded/i, { timeout: 120_000 });
  saw('restore succeeded');

  expect(await app.noteFile()).toBe(ORIGINAL);
  const files = await onServer(`sudo ls -A "$(sudo docker volume inspect -f '{{.Mountpoint}}' ${stack}_notes)"`);
  expect(files).toBe('notes.txt');

  await page.goto(`/stacks/${stack}`);
  await page.getByRole('button', { name: /^(Deploy|Redeploy|Start)$/ }).first().click();
  await app.greets('backed up');
  expect(await app.notes()).toBe(ORIGINAL);
  effect('the app shows the original note again and the file added later is gone');
});
