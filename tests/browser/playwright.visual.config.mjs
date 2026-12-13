import { defineConfig } from '@playwright/test';

const address = '127.0.0.1:18284';
const baseURL = 'http://' + address;

export default defineConfig({
  testDir: './visual',
  workers: 1,
  reporter: 'list',
  use: { browserName: 'chromium', baseURL, locale: 'en-US', timezoneId: 'UTC', reducedMotion: 'reduce' },
  snapshotPathTemplate: '{testDir}/baselines/{platform}/{arg}{ext}',
  outputDir: './test-results/visual',
  webServer: {
    command: 'cd ../.. && GOCACHE="$PWD/.cache/go-build" go run ./cmd/server ' +
      '-addr ' + address + ' -chat-mode local -store memory -blob-dir "$PWD/.cache/browser-blobs-visual" ' +
      '-bootstrap-admin-email visual@localhost.test -api-token xoxb-visual -session-token visual-session ' +
      '-peer-session-token visual-peer -api-rate-limit=false',
    url: baseURL + '/healthz',
    timeout: 120_000,
  },
});
