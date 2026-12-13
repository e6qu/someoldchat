import { defineConfig } from '@playwright/test';

// Playwright refuses an occupied port so a build cannot capture a running workspace.
const address = '127.0.0.1:18286';
const baseURL = 'http://' + address;
export default defineConfig({
  testMatch: 'capture.spec.js',
  timeout: 120_000,
  use: {
    baseURL, locale: 'en-US', timezoneId: 'UTC', reducedMotion: 'reduce',
    launchOptions: { args: ['--use-fake-device-for-media-stream', '--use-fake-ui-for-media-stream'] },
  },
  webServer: {
    command: 'cd ../.. && go run ./cmd/server -addr ' + address +
      ' -chat-mode local -store memory -blob-dir "$PWD/.cache/storybook-blobs"' +
      ' -bootstrap-admin-email example@localhost.test -api-token xoxb-catalog' +
      ' -session-token catalog-session -peer-session-token catalog-peer -api-rate-limit=false',
    url: baseURL + '/healthz',
    reuseExistingServer: false,
    timeout: 180_000,
  },
});
