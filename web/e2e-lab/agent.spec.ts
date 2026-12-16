import { test, expect, type Page } from '@playwright/test';
import { IMAGE } from './app';
import { api, effect, needs, onAgent, saw, signIn, uniqueName } from './lab';

const CONTAINER = 'e2e-on-agent';
const LATER = `${CONTAINER}-later`;
const cleanContainers = `sudo docker rm -f ${CONTAINER} ${LATER} >/dev/null 2>&1; true`;

test.describe.configure({ mode: 'serial' });

let host = '';
let hostId = '';
let installed = false;

test.beforeAll(async () => {
  await onAgent(cleanContainers);
});

test.afterAll(async () => {
  if (hostId) {
    const ctx = await api();
    await ctx.delete(`/api/v1/agents/${hostId}`);
    await ctx.dispose();
  }
  await onAgent(cleanContainers);
  if (installed) await onAgent('sudo systemctl disable --now dockmesh-agent');
});

const hostRow = (page: Page) => page.getByRole('row').filter({ has: page.getByRole('link', { name: host, exact: true }) });

test('agent add host with the shown command', async ({ page }) => {
  await needs('a machine with Docker and no running agent', () =>
    onAgent('sudo docker info >/dev/null && ! systemctl is-active --quiet dockmesh-agent')
  );
  await needs('a container on the agent machine', () =>
    onAgent(`sudo docker run -d --name ${CONTAINER} ${IMAGE} sleep 86400`, 180_000)
  );
  host = uniqueName('e2e-host');
  await signIn(page);
  await page.goto('/hosts');
  await page.getByTestId('add-host').click();
  const dialog = page.getByTestId('add-host-dialog');
  await dialog.locator('#add-host-name').fill(host);
  const created = page.waitForResponse((r) => r.url().endsWith('/api/v1/agents') && r.request().method() === 'POST');
  await dialog.getByTestId('add-host-create').click();
  hostId = (await (await created).json()).agent.id;
  await expect(dialog.getByTestId('add-host-waiting')).toBeVisible();

  const command = await dialog.getByTestId('install-command').innerText();
  installed = true;
  await onAgent(command, 240_000);

  await expect(dialog).toHaveAttribute('data-step', 'setup', { timeout: 90_000 });
  await dialog.getByTestId('add-host-setup').click();
  await page.getByTestId('setup-save').click();
  await expect(page.getByTestId('setup-done')).toContainText(host, { timeout: 60_000 });
  await page.goto('/hosts');
  await expect(hostRow(page).getByTitle('online', { exact: true })).toBeVisible();
  saw(`${host} online after running the shown command`);

  await page.goto(`/hosts/${hostId}?tab=containers`);
  await expect(page.getByRole('table').getByText(CONTAINER, { exact: true })).toBeVisible();
  expect(await onAgent('systemctl is-active dockmesh-agent')).toBe('active');
  effect(`the agent service runs and its machine's container ${CONTAINER} is listed`);
});

test('agent disconnect and reconnect', async ({ page }) => {
  await signIn(page);
  await page.goto('/hosts');
  await expect(hostRow(page).getByTitle('online', { exact: true })).toBeVisible();

  await onAgent('sudo systemctl stop dockmesh-agent');
  await expect(hostRow(page)).toContainText('offline · last seen', { timeout: 120_000 });
  saw(`${host}: ${(await hostRow(page).locator('small').innerText()).trim()}`);

  await onAgent('sudo systemctl start dockmesh-agent');
  await expect(hostRow(page).getByTitle('online', { exact: true })).toBeVisible({ timeout: 120_000 });
  await expect(hostRow(page)).not.toContainText('offline');
  saw(`${host} online again`);

  await onAgent(`sudo docker run -d --name ${LATER} ${IMAGE} sleep 86400`);
  await page.goto(`/hosts/${hostId}?tab=containers`);
  await expect(page.getByRole('table').getByText(LATER, { exact: true })).toBeVisible();
  effect(`${LATER}, started on the machine after the reconnect, is listed`);
});
