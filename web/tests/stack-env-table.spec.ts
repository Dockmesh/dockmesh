// The Environment table changes only the edited line of a stack's .env.
import { test, expect } from '@playwright/test';
import { ADMIN, password, signIn } from './env';

const env = '# database\nPW="s3cr3t pw"\nDOLLAR=\'a$b\'\n\nTZ=UTC\nCERT="line1\nline2"\n';

test('saving the Environment table keeps quotes, comments and the other lines', async ({ page }, info) => {
  const name = `envtable-${info.project.name}-${Date.now()}`;
  await signIn(page, ADMIN);
  const login = await page.request.post('/api/v1/auth/login', { data: { username: ADMIN, password: password() } });
  const { access_token: token } = await login.json();
  const headers = { Authorization: `Bearer ${token}` };
  const res = await page.request.post('/api/v1/stacks', {
    headers,
    data: { name, compose: 'services:\n  web:\n    image: busybox:1\n', env }
  });
  expect(res.ok(), await res.text()).toBeTruthy();
  const saved = async () => (await (await page.request.get(`/api/v1/stacks/${name}`, { headers })).json()).env;

  await page.goto(`/stacks/${name}`);
  await page.getByRole('tab', { name: /^(Environment|Umgebung)/ }).click();
  const save = page.locator('.stk-toolbar').getByRole('button', { name: /^(Save|Speichern)$/ });

  await page.getByRole('button', { name: /TZ/ }).first().click();
  await page.getByLabel(/^(Value|Wert)$/).fill('CET');
  await save.click();
  await expect(save).toBeHidden();
  expect(await saved()).toBe(env.replace('TZ=UTC', 'TZ=CET'));

  await page.reload();
  await page.getByRole('tab', { name: /^(Environment|Umgebung)/ }).click();
  await page.getByRole('button', { name: /^(Add variable|Variable hinzufügen)$/ }).click();
  await page.getByLabel(/^(Key|Schlüssel)$/).fill('EXTRA');
  await page.getByLabel(/^(Value|Wert)$/).fill('"1"');
  await save.click();
  await expect(save).toBeHidden();
  expect(await saved()).toBe(env.replace('TZ=UTC', 'TZ=CET') + 'EXTRA="1"\n');

  const rest = page.getByTestId('env-stray');
  await expect(rest).toHaveCount(1);
  await expect(rest).not.toContainText('line2');
  await page.getByRole('button', { name: /^(Delete CERT|CERT löschen)$/ }).click();
  await rest.getByRole('button').click();
  await save.click();
  await expect(save).toBeHidden();
  expect(await saved()).toBe(env.replace('TZ=UTC', 'TZ=CET').replace('CERT="line1\nline2"\n', '') + 'EXTRA="1"\n');
});
