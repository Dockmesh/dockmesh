import { execFileSync } from 'node:child_process';
import { mkdtempSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { expect, test, type Page } from '@playwright/test';

// One never set up server for the whole file, so the flows run in order:
// code screen, the new-installation path, and the install itself last.
test.describe.configure({ mode: 'serial' });

const container = process.env.DOCKMESH_SETUP_CONTAINER ?? '';
let code = process.env.DOCKMESH_SETUP_CODE ?? '';
let adminPassword = '';

function newCode(): string {
  const out = execFileSync('docker', ['exec', container, 'dockmesh', 'setup', 'new-code', '--porcelain'], { encoding: 'utf8' });
  return /^code=(.+)$/m.exec(out)?.[1] ?? '';
}

function inContainer(script: string): string {
  return execFileSync('docker', ['exec', container, 'sh', '-c', script], { encoding: 'utf8' }).trim();
}

async function openAddressStep(page: Page) {
  await enterWithLink(page);
  await page.getByText('New installation', { exact: true }).click();
  await page.getByRole('button', { name: 'Continue' }).click();
  await page.locator('#admin-user').fill('admin');
  await page.getByRole('button', { name: 'Generate' }).click();
  await page.getByRole('button', { name: 'Next' }).click();
  await expect(page.getByText(/Free space .* · empty/)).toBeVisible();
  await page.getByRole('button', { name: 'Next' }).click();
  await expect(page.getByText('Step 5 of 9 · Address and TLS')).toBeVisible();
}

async function enterWithLink(page: Page) {
  await page.goto(`/setup#${code}`);
  await expect(page.locator('#setup-code')).toHaveValue(code);
  await page.getByRole('button', { name: 'Continue' }).click();
  await expect(page.getByRole('heading', { name: 'How do you want to start?' })).toBeVisible();
}

test('the link fills the code, clears the fragment and waits for Continue', async ({ page }) => {
  const codePosts: string[] = [];
  page.on('request', (r) => {
    if (r.url().endsWith('/api/v1/setup/code')) codePosts.push(r.method());
  });
  await page.goto(`/setup#${code}`);
  await expect(page.locator('#setup-code')).toHaveValue(code);
  expect(new URL(page.url()).hash).toBe('');
  expect(new URL(page.url()).pathname).toBe('/setup');
  await expect(page.getByText('Filled in from the link the installer printed.')).toBeVisible();
  await expect(page.getByText('Step 1 · Setup code')).toBeVisible();
  await expect(page.getByRole('link', { name: 'Docs ↗' })).toHaveAttribute('href', 'https://dockmesh.dev/docs/install/setup#setup-code');
  await page.waitForTimeout(1500);
  expect(codePosts).toEqual([]);
});

test('a crafted fragment never reaches the field', async ({ page }) => {
  await page.goto('/setup#%3Cimg%20src%3Dx%20onerror%3Dalert(1)%3E');
  await expect(page.locator('#setup-code')).toHaveValue('');
  expect(new URL(page.url()).hash).toBe('');

});

test('a link pasted into an open setup tab fills the code too', async ({ page }) => {
  await page.goto('/setup');
  await page.evaluate((c) => (window.location.hash = c), code);
  await expect(page.locator('#setup-code')).toHaveValue(code);
  await expect.poll(() => new URL(page.url()).hash).toBe('');
});

test('wrong and malformed codes', async ({ page }) => {
  await page.goto('/setup');
  await page.locator('#setup-code').fill('abc');
  await page.getByRole('button', { name: 'Continue' }).click();
  await expect(page.getByText('A setup code has 12 letters and digits.')).toBeVisible();
  const wrong = code.replace(/^./, (c) => (c === 'A' ? 'B' : 'A'));
  await page.locator('#setup-code').fill(wrong.toLowerCase().replaceAll('-', ' '));
  await page.getByRole('button', { name: 'Continue' }).click();
  await expect(page.getByText(/That code is not right\. \d+ attempts left/)).toBeVisible();
  await page.getByRole('button', { name: 'Lost the code?' }).click();
  await expect(page.getByText('sudo dockmesh setup new-code')).toBeVisible();
});

test('another browser that enters a new code takes the setup over', async ({ page, browser }) => {
  await enterWithLink(page);
  code = newCode();
  const other = await browser.newContext({ ignoreHTTPSErrors: true });
  const second = await other.newPage();
  await enterWithLink(second);
  await page.reload();
  await expect(page.getByRole('heading', { name: 'Setup continued in another browser' })).toBeVisible();
  await page.getByRole('button', { name: 'Enter a new code' }).click();
  await expect(page.locator('#setup-code')).toBeVisible();
  await other.close();
});

test('a port the service may not open stops the address step', async ({ page }) => {
  await openAddressStep(page);
  await page.locator('#web-port').fill('443');
  await page.getByRole('button', { name: 'Next' }).click();
  await expect(page.getByText('The Dockmesh service may not open port 443. Use a port from 1024 up. For 443,')).toBeVisible();
  await page.locator('#web-port').fill('8080');
  await page.locator('#agent-port').fill('444');
  await page.locator('#agent-port').blur();
  await expect(page.getByText('The Dockmesh service may not open port 444.')).toBeVisible();
  await expect(page.getByText('Step 5 of 9 · Address and TLS')).toBeVisible();
  await page.locator('#agent-port').fill('8443');
  await page.getByRole('button', { name: 'Next' }).click();
  await expect(page.getByText('Step 6 of 9 · Reverse proxy')).toBeVisible();
});

test('a certificate below a directory others can write to stops the address step', async ({ page }) => {
  // The check follows root's setup-apply, which only a systemd install has.
  const unit = '/etc/systemd/system/dockmesh-update.path';
  inContainer(`mkdir -p /etc/systemd/system && touch ${unit}
    pki=$(dirname "$(find /var/lib /data -name ui-server.crt 2>/dev/null | head -1)")
    for d in open safe; do mkdir -p /srv/$d && cp "$pki/ui-server.crt" "$pki/ui-server.key" /srv/$d/; done
    chmod 777 /srv/open`);
  try {
    await openAddressStep(page);
    await page.getByRole('radio', { name: /My own certificate/ }).check();
    await page.locator('#cert-file').fill('/srv/open/ui-server.crt');
    await page.locator('#key-file').fill('/srv/open/ui-server.key');
    await page.getByRole('button', { name: 'Next' }).click();
    await expect(page.getByText('/srv/open must belong to root, be writable only by root')).toBeVisible();
    await expect(page.getByText('Step 5 of 9 · Address and TLS')).toBeVisible();
    await page.locator('#cert-file').fill('/srv/safe/ui-server.crt');
    await page.locator('#key-file').fill('/srv/safe/ui-server.key');
    await page.getByRole('button', { name: 'Next' }).click();
    await expect(page.getByText('Step 6 of 9 · Reverse proxy')).toBeVisible();
  } finally {
    inContainer(`rm -rf ${unit} /srv/open /srv/safe`);
  }
});

test('Test connection trusts the Dockmesh certificate', async ({ page }) => {
  const ip = inContainer('hostname -i').split(' ')[0];
  inContainer(`echo "${ip} other.example.org" >> /etc/hosts`);
  await openAddressStep(page);
  await expect(page.getByText(/compare the fingerprint your browser shows with the one the installer printed/)).toBeVisible();
  await page.locator('#base-url').fill(`https://${ip}:8080`);
  await page.getByRole('button', { name: 'Test connection' }).click();
  await expect(page.getByText(/Reached this server in \d+ ms/)).toBeVisible();
  await expect(page.getByText('The Dockmesh certificate does not cover')).toHaveCount(0);

  await page.locator('#base-url').fill('https://other.example.org:8080');
  await page.getByRole('button', { name: 'Test connection' }).click();
  await expect(page.getByText(/Reached this server in \d+ ms/)).toBeVisible();
  await expect(page.getByText('The Dockmesh certificate does not cover other.example.org.')).toBeVisible();

  await page.locator('#web-port').fill('9090');
  await page.locator('#base-url').fill(`https://${ip}:9090`);
  await page.getByRole('button', { name: 'Test connection' }).click();
  await expect(page.getByText('Port 9090 opens when you install')).toBeVisible();
});

test('new installation: every step, then install and sign in', async ({ page }) => {
  await enterWithLink(page);
  const rail = page.getByRole('complementary', { name: 'Setup steps' });
  await expect(rail.getByRole('listitem')).toHaveCount(2);
  await expect(rail.getByText('Next steps depend on your choice')).toBeVisible();
  await expect(page.getByText('Step 2 · Start')).toBeVisible();

  await page.getByText('New installation', { exact: true }).click();
  await page.getByRole('button', { name: 'Continue' }).click();

  // N1
  await expect(page.getByText('Step 3 of 9 · Admin')).toBeVisible();
  await expect(rail.getByRole('listitem')).toHaveCount(9);
  await page.locator('#admin-pw').fill('short');
  await page.getByRole('button', { name: 'Next' }).click();
  await expect(page.getByText('Use at least 12 characters.')).toBeVisible();
  await expect(page.getByText('The passwords do not match.')).toBeVisible();
  await page.locator('#admin-user').fill('Ad');
  await page.locator('#admin-user').blur();
  await expect(page.getByText('Use 3 to 32 characters')).toBeVisible();
  await page.locator('#admin-user').fill('admin');
  await page.getByRole('button', { name: 'Generate' }).click();
  await expect(page.getByText('This password is not shown again. Store it now.')).toBeVisible();
  const password = await page.locator('#admin-pw').inputValue();
  expect(password).toHaveLength(20);
  await expect(page.locator('#admin-pw2')).toHaveValue(password);
  await page.getByRole('button', { name: 'Next' }).click();

  // N2
  await expect(page.getByText('Step 4 of 9 · Data directory')).toBeVisible();
  await expect(page.getByText(/Free space .* · empty/)).toBeVisible();
  await expect(page.getByText('Disks on this server')).toBeVisible();
  await page.locator('#data-dir').fill('/etc');
  await page.locator('#data-dir').blur();
  await expect(page.getByText('/etc is a system directory.')).toBeVisible();
  await page.locator('#data-dir').fill('/var/lib/docker/x');
  await page.getByRole('button', { name: 'Next' }).click();
  await expect(page.getByText('Choose a directory outside /var/lib/docker.')).toBeVisible();
  await page.locator('#data-dir').fill('/var/lib/dockmesh');
  await page.locator('#data-dir').blur();
  await expect(page.getByText(/Free space .* · empty/)).toBeVisible();
  await page.getByRole('button', { name: 'Next' }).click();

  // N3
  await expect(page.getByText('Step 5 of 9 · Address and TLS')).toBeVisible();
  const origin = new URL(page.url()).origin;
  await expect(page.locator('#base-url')).toHaveValue(origin);
  await page.locator('#base-url').fill(origin.replace('https:', 'http:'));
  await page.getByRole('button', { name: 'Next' }).click();
  await expect(page.getByText('The base URL must start with https://.')).toBeVisible();
  await page.locator('#base-url').fill(origin);
  await page.getByRole('button', { name: 'Test connection' }).click();
  // Behind the container's port mapping the server cannot reach itself
  // under the browser's port, so either answer is fine here.
  await expect(page.getByText(/Reached this server in \d+ ms|Could not reach/)).toBeVisible();
  await expect(page.getByText('Certificate fingerprint (SHA-256)')).toBeVisible();
  await expect(page.getByRole('radio', { name: /Let Caddy get a certificate/ })).toBeEnabled();
  await page.getByRole('button', { name: 'Next' }).click();

  // N4, N5
  await expect(page.getByText('Step 6 of 9 · Reverse proxy')).toBeVisible();
  await page.getByRole('button', { name: 'Next' }).click();
  await expect(page.getByText('Step 7 of 9 · Notifications')).toBeVisible();
  await page.getByRole('button', { name: 'Next' }).click();

  // N6, with the rail back to a done step; later steps never link
  await expect(page.getByText('Step 8 of 9 · Review')).toBeVisible();
  await expect(rail.getByRole('button', { name: /Setup code/ })).toHaveCount(0);
  await rail.getByRole('button', { name: /Admin/ }).click();
  await expect(page.getByText('Step 3 of 9 · Admin')).toBeVisible();
  await expect(rail.getByRole('button', { name: /Review/ })).toHaveCount(0);
  await page.getByRole('button', { name: 'Next' }).click();
  await page.getByRole('button', { name: 'Next' }).click();
  await page.getByRole('button', { name: 'Next' }).click();
  await page.getByRole('button', { name: 'Next' }).click();
  await page.getByRole('button', { name: 'Next' }).click();
  await expect(page.getByText('Step 8 of 9 · Review')).toBeVisible();
  await expect(page.getByText('••••')).toBeVisible();
  await page.getByRole('button', { name: 'Install' }).click();

  // N7
  await expect(page.getByText('Step 9 of 9 · Apply')).toBeVisible();
  await expect(rail.getByRole('button')).toHaveCount(0);
  await expect(page.getByRole('heading', { name: 'Dockmesh is ready' })).toBeVisible({ timeout: 120_000 });
  await page.waitForURL('**/login', { timeout: 15_000 });

  adminPassword = password;
  await page.getByLabel(/username/i).fill('admin');
  await page.getByLabel(/password/i).first().fill(password);
  await page.getByRole('button', { name: /sign in/i }).click();
  await page.waitForURL((u) => !u.pathname.startsWith('/login'), { timeout: 15_000 });
});

test('after setup /setup leads to the sign-in page', async ({ page }) => {
  await page.goto('/setup');
  await page.waitForURL('**/login');
});

test('restore from backup: data directory, upload, restart, sign in with the backup account', async ({ page, request, browser }) => {
  test.setTimeout(240_000);
  // A system backup of the server set up above, and its key file.
  const login = await request.post('/api/v1/auth/login', { data: { username: 'admin', password: adminPassword } });
  expect(login.ok()).toBeTruthy();
  const auth = { Authorization: `Bearer ${(await login.json()).access_token}` };
  await request.put('/api/v1/backups/system/enabled', { headers: auth, data: { enabled: true } });
  const jobs = await (await request.get('/api/v1/backups/jobs', { headers: auth })).json();
  const job = (Array.isArray(jobs) ? jobs : jobs.jobs).find((j: { sources: { type: string }[] }) => j.sources.some((s) => s.type === 'system'));
  expect((await request.post(`/api/v1/backups/jobs/${job.id}/run`, { headers: auth })).ok()).toBeTruthy();
  let run: { id: number; status: string; encrypted: boolean } | undefined;
  await expect.poll(async () => {
    const runs = await (await request.get('/api/v1/backups/runs?limit=5', { headers: auth })).json();
    run = (Array.isArray(runs) ? runs : runs.runs).find((r: { job_id: number }) => r.job_id === job.id);
    return run?.status;
  }, { timeout: 60_000 }).toBe('success');
  const dir = mkdtempSync(join(tmpdir(), 'dm-setup-e2e-'));
  const archive = join(dir, run!.encrypted ? 'system.tar.gz.age' : 'system.tar.gz');
  writeFileSync(archive, await (await request.get(`/api/v1/backups/runs/${run!.id}/archive`, { headers: auth })).body());
  const key = join(dir, 'backup-key.txt');
  writeFileSync(key, await (await request.get('/api/v1/system/backup-key/export', { headers: auth })).body());

  // A second never set up server.
  const name = `${container}-restore`;
  const port = Number(new URL(process.env.DOCKMESH_SETUP_URL ?? '').port) + 1;
  const bin = execFileSync('docker', ['inspect', '-f', '{{range .Mounts}}{{if eq .Destination "/usr/local/bin/dockmesh"}}{{.Source}}{{end}}{{end}}', container], { encoding: 'utf8' }).trim();
  execFileSync('docker', ['run', '-d', '--name', name, '--restart', 'unless-stopped', '-e', 'DOCKMESH_TLS_MODE=internal',
    '-p', `127.0.0.1:${port}:8080`, '-v', `${bin}:/usr/local/bin/dockmesh:ro`, process.env.DOCKMESH_SETUP_IMAGE ?? 'debian:12-slim', 'dockmesh', 'serve']);
  try {
    const base = `https://127.0.0.1:${port}`;
    await expect.poll(async () => (await request.get(`${base}/api/v1/health`).catch(() => null))?.status(), { timeout: 60_000 }).toBe(200);
    const out = execFileSync('docker', ['exec', name, 'dockmesh', 'setup', 'new-code', '--porcelain'], { encoding: 'utf8' });
    const code2 = /^code=(.+)$/m.exec(out)![1];
    const ctx = await browser.newContext({ ignoreHTTPSErrors: true });
    const p = await ctx.newPage();
    await p.goto(`${base}/setup#${code2}`);
    await p.getByRole('button', { name: 'Continue' }).click();
    await p.getByText('Restore from backup', { exact: true }).click();
    await p.getByRole('button', { name: 'Continue' }).click();
    const rail = p.getByRole('complementary', { name: 'Setup steps' });
    await expect(rail.getByRole('listitem')).toHaveCount(5);
    await expect(p.getByText('Step 3 of 5 · Data directory')).toBeVisible();
    await expect(p.getByText('The backup is restored into this directory.')).toBeVisible();
    await expect(p.getByText(/Free space .* · empty/)).toBeVisible();
    await p.getByRole('button', { name: 'Next' }).click();
    await expect(p.getByText('Step 4 of 5 · Backup')).toBeVisible();
    await p.locator('#backup-file').setInputFiles(archive);
    if (run!.encrypted) await p.locator('#backup-key').setInputFiles(key);
    await p.getByRole('button', { name: 'Restore' }).click();
    await expect(p.getByText('Step 5 of 5 · Apply')).toBeVisible();
    await expect(p.getByText(/Backup checks passed/)).toBeVisible({ timeout: 60_000 });
    await expect(p.getByRole('heading', { name: 'Dockmesh is ready' })).toBeVisible({ timeout: 120_000 });
    await expect(p.getByText('Sign in with an account from the backup.')).toBeVisible();
    const signIn = await request.post(`${base}/api/v1/auth/login`, { data: { username: 'admin', password: adminPassword } });
    expect(signIn.ok()).toBeTruthy();
    await ctx.close();
  } finally {
    execFileSync('docker', ['rm', '-f', name]);
  }
});
