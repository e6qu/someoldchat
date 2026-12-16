import { test, expect } from '@playwright/test';
import { expectAccessible } from '../accessibility.mjs';

test.beforeEach(async ({ baseURL, page, context }) => {
  await context.addCookies([{ name: 'sameoldchat_session', value: 'browser-session', url: baseURL }]);
  await page.goto('/app?channel=Cdev');
});

test('[COMP-01 FILE-01 A11Y-01] preview, mute, cancel and stage a video without sending', async ({ browserName, page }) => {
  test.skip(browserName === 'webkit', 'Playwright WebKit has no synthetic camera');
  const dialog = page.getByRole('dialog', { name: 'Record a video clip' });
  const button = page.getByRole('button', { name: 'Record video clip' });
  const record = dialog.getByRole('button', { name: 'Record', exact: true });
  const attachments = page.locator('#upload-preview .staged-file');
  await button.click();
  await expect(record).toBeDisabled();
  await dialog.getByRole('button', { name: 'Camera' }).click();
  await expect(record).toBeEnabled();
  await expectAccessible(page, '#clip-recorder');
  await dialog.locator('video').evaluate(video => { window.previewStream = video.srcObject; });
  await dialog.getByRole('button', { name: 'Mute microphone', exact: true }).click();
  expect(await page.evaluate(() => window.previewStream.getAudioTracks()[0].enabled)).toBe(false);
  await page.keyboard.press('Escape');
  await expect(button).toBeFocused();
  expect(await page.evaluate(() => window.previewStream.active)).toBe(false);
  await expect(attachments).toHaveCount(0);

  await page.getByRole('button', { name: 'Attach', exact: true }).click();
  await page.getByRole('menuitem', { name: 'Record video clip' }).click();
  await dialog.getByRole('button', { name: 'Camera' }).click();
  await record.click();
  // The recorder can advance several seconds between Playwright samples.
  // Wait for positive elapsed time in the five-minute recording window.
  await expect(dialog.getByRole('timer')).toHaveText(/^(?:0:(?:0[1-9]|[1-5]\d)|[1-4]:[0-5]\d) \/ 5:00$/);
  await dialog.getByRole('button', { name: 'Stop recording' }).click();
  await expect(page.locator('#live-status')).toContainText('saved with this draft');
  await expect(attachments).toHaveCount(1);
  await expect(attachments).toContainText('video-clip-');
  await expect(page.locator('#timeline')).not.toContainText('video-clip-');
  await attachments.getByRole('button', { name: /^Remove / }).click();
  await expect(attachments).toHaveCount(0);
});

test('[COMP-01 A11Y-01] a browser without a recorder offers a file attachment instead', async ({ page }) => {
  await page.evaluate(() => {
    Object.defineProperty(window, 'MediaRecorder', { value: undefined, configurable: true });
  });
  await page.getByRole('button', { name: 'Record video clip' }).click();
  const alert = page.locator('#composer').getByRole('alert');
  await expect(alert).toHaveText('This browser cannot record clips. Attach an audio or video file instead.');
  await expect(alert).toBeFocused();
  await expect(page.locator('#clip-recorder')).toBeHidden();
  await page.getByRole('button', { name: 'Attach', exact: true }).click();
  await Promise.all([
    page.waitForEvent('filechooser'),
    page.getByRole('menuitem', { name: 'Upload from your computer' }).click(),
  ]);
});

test('[COMP-01] closing a screen preview releases capture even when microphone permission arrives late', async ({ page }) => {
  await page.evaluate(() => {
    // Linux WebKit can capture a canvas without exposing MediaRecorder.
    // This journey stops at preview. Starting a recording would be a bug.
    window.recordersCreated = 0;
    Object.defineProperty(window, 'MediaRecorder', {
      configurable: true,
      value: class { constructor() { window.recordersCreated++; } },
    });
    const canvas = document.createElement('canvas');
    const capture = canvas.captureStream();
    window.capture = capture;
    Object.defineProperty(navigator, 'mediaDevices', {
      value: { getDisplayMedia: async () => capture }, configurable: true,
    });
    navigator.mediaDevices.getUserMedia = constraints => new Promise(resolve => {
      window.requested = constraints;
      window.grant = () => {
        window.lateStream = canvas.captureStream();
        resolve(window.lateStream);
      };
    });
  });
  await page.getByRole('button', { name: 'Record video clip' }).click();
  const dialog = page.getByRole('dialog', { name: 'Record a video clip' });
  await expect(dialog).toBeVisible();
  await dialog.getByRole('button', { name: 'Share screen', exact: true }).click();
  await expect.poll(() => page.evaluate(() => window.requested)).toEqual({ audio: true, video: false });
  expect(await page.evaluate(() => window.capture.active)).toBe(true);
  await page.locator('#clip-recorder-cancel').click();
  expect(await page.evaluate(() => window.capture.active)).toBe(false);
  await page.evaluate(() => window.grant());
  await expect.poll(() => page.evaluate(() => window.lateStream.active)).toBe(false);
  expect(await page.evaluate(() => window.recordersCreated)).toBe(0);
  await expect(page.locator('#upload-preview .staged-file')).toHaveCount(0);
});
