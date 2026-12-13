import { defineConfig } from '@playwright/test';

const baseURL = 'http://127.0.0.1:18287/someoldchat/';
export default defineConfig({
  testMatch: ['smoke.spec.js', 'demo.spec.js'],
  use: { baseURL },
  timeout: 120_000,
  webServer: {
    command: 'python3 -m http.server 18287 --bind 127.0.0.1 --directory ../../dist/pages',
    url: baseURL,
    stderr: 'ignore',
  },
});
