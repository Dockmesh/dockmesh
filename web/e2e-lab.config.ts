import { defineConfig, devices } from '@playwright/test';
import { lab } from './e2e-lab/lab';

// User journeys against a real server, agent machine and identity
// providers. See e2e-lab/README.md for the machines and the config file.
export default defineConfig({
  testDir: './e2e-lab',
  fullyParallel: false,
  workers: 1,
  retries: 0,
  timeout: 5 * 60_000,
  expect: { timeout: 20_000 },
  reporter: process.env.PLAYWRIGHT_JSON_OUTPUT_FILE ? [['list'], ['json']] : 'list',
  use: {
    ...devices['Desktop Chrome'],
    baseURL: lab.baseURL,
    ignoreHTTPSErrors: true,
    viewport: { width: 1440, height: 900 },
    locale: 'en-US',
    actionTimeout: 20_000,
    navigationTimeout: 30_000,
    screenshot: 'only-on-failure',
    trace: 'retain-on-failure'
  }
});
