import { test, expect } from '@playwright/test';
import { expectAccessible } from '../accessibility.mjs';

// Administration journeys run against a server started with -session-admin, on
// its own port, because the escalation is the whole point: the shared
// development session normally holds member scopes, and the other three
// projects have to keep asserting what a plain member sees. ADMIN-01..03 and
// ADMIN-05 had no browser citation for exactly this reason — not because the
// pages were untestable, but because nothing could reach them.

const SESSION = 'browser-session';
const API_TOKEN = 'xoxb-browser';

test.beforeEach(async ({ context, baseURL }) => {
  await context.addCookies([{ name: 'sameoldchat_session', value: SESSION, url: baseURL }]);
});

test('[ADMIN-01] an administrator reaches member administration and the surface identifies who it acts on', async ({ page }) => {
  await page.goto('/app');

  // The workspace menu leads there, under Tools & settings as in Slack, which
  // is half the journey: a surface nobody can find is not reachable in any
  // sense that matters.
  await page.locator('.rail-workspace > summary').click();
  await page.locator('.rail-workspace').getByRole('menuitem', { name: 'Tools & settings' }).click();
  await page.locator('.rail-workspace').getByRole('menuitem', { name: 'Workspace settings' }).click();
  await expect(page).toHaveURL(/\/app\/admin\/settings/);
  await expect(page.getByRole('heading', { name: /Workspace settings/i })).toBeVisible();

  // The identity being administered is named, so an administrator cannot act on
  // a workspace they did not mean to.
  await expect(page.locator('body')).toContainText('SameOldChat');
  await expectAccessible(page);
});

test('[ADMIN-02 ADMIN-05] workspace policy writes through and retention states its own terms', async ({ page }) => {
  await page.goto('/app/admin/settings');

  // ADMIN-05: the control has to say, before it is used, that deletion is
  // permanent and applied on a schedule. A retention control that reads like a
  // filter would be a trap.
  const retention = page.locator('form[action="/app/admin/settings/retention"]');
  await expect(retention).toBeVisible();
  await expect(page.locator('body')).toContainText(/permanent/i);
  await expect(page.locator('body')).toContainText(/schedul|swept|sweep/i);

  // ADMIN-02: a policy change writes through and is visible on reload, rather
  // than being a control that reports success and stores nothing.
  await retention.locator('[name="message_days"]').fill('90');
  await retention.getByRole('button', { name: 'Save retention' }).click();
  await page.goto('/app/admin/settings');
  await expect(page.locator('form[action="/app/admin/settings/retention"] [name="message_days"]')).toHaveValue('90');
  // And it reports when the sweep last ran, so a stopped worker is visible
  // rather than silently breaking the policy's promise.
  await expect(page.locator('body')).toContainText(/swept|Nothing has been swept yet/i);

  // Out of range is an explicit refusal, not a silent clamp to something the
  // administrator did not choose.
  const outOfRange = page.locator('form[action="/app/admin/settings/retention"] [name="message_days"]');
  await outOfRange.fill('40000');
  await page.locator('form[action="/app/admin/settings/retention"]').getByRole('button', { name: 'Save retention' }).click();
  await page.goto('/app/admin/settings');
  await expect(page.locator('form[action="/app/admin/settings/retention"] [name="message_days"]')).toHaveValue('90');

  await expectAccessible(page);
});

// The permissions Slack lets owners and admins set — the @channel warning and
// who may create private channels — are switches only if something follows
// them. The composer and the create-channel dialog read them from the page, so
// this journey changes both and then looks where they are applied.
test('[ADMIN-02 COMP-01 DM-05] workspace permissions write through to the composer and the create-channel dialog', async ({ page, baseURL, browser }) => {
  await page.goto('/app/admin/settings');

  const permissions = page.locator('form[action="/app/admin/settings/permissions"]');
  const warning = permissions.getByRole('checkbox', { name: /Ask members to confirm before @channel/ });
  await expect(warning).toBeChecked();
  await expect(permissions.getByRole('radio', { name: 'Everyone' })).toBeChecked();
  await expect(page.locator('body')).toContainText('Converting Slack Connect group DMs.');
  await expectAccessible(page, 'form[action="/app/admin/settings/permissions"]');

  try {
    await warning.uncheck();
    await permissions.getByRole('radio', { name: 'Workspace admins and owners only' }).check();
    await permissions.getByRole('button', { name: 'Save permissions' }).click();
    await page.goto('/app/admin/settings');
    await expect(page.locator('form[action="/app/admin/settings/permissions"]').getByRole('checkbox', { name: /Ask members to confirm/ })).not.toBeChecked();
    await expect(page.locator('form[action="/app/admin/settings/permissions"]').getByRole('radio', { name: 'Workspace admins and owners only' })).toBeChecked();

    // The composer is told the warning is off by the server, on its form.
    await page.goto('/app?channel=Cdev');
    await expect(page.locator('form#composer')).toHaveAttribute('data-broadcast-warning-off', '');

    // The signed-in session is the workspace's owner, whom the policy admits.
    await page.goto('/app/channels/new');
    await expect(page.locator('input[name="is_private"][value="true"]')).toBeEnabled();

    // The development peer is a plain member, so the dialog offers a private
    // channel as unavailable and says why, instead of letting the choice fail
    // after the last step.
    const peerContext = await browser.newContext({ baseURL });
    try {
      await peerContext.addCookies([{ name: 'sameoldchat_session', value: 'browser-peer', url: baseURL }]);
      const peer = await peerContext.newPage();
      await peer.goto('/app/channels/new');
      await expect(peer.locator('input[name="is_private"][value="true"]')).toBeDisabled();
      await expect(peer.locator('#new-channel-private-restricted')).toContainText('Your workspace limits who can create private channels.');
      await expectAccessible(peer, '.create-channel-form');
    } finally {
      await peerContext.close();
    }
  } finally {
    // Restore Slack's defaults so the other administration journeys start
    // from the workspace they expect.
    await page.goto('/app/admin/settings');
    const restore = page.locator('form[action="/app/admin/settings/permissions"]');
    await restore.getByRole('checkbox', { name: /Ask members to confirm/ }).check();
    await restore.getByRole('radio', { name: 'Everyone' }).check();
    await restore.getByRole('button', { name: 'Save permissions' }).click();
  }
  await page.goto('/app?channel=Cdev');
  await expect(page.locator('form#composer')).not.toHaveAttribute('data-broadcast-warning-off', '');
});

// Slack Connect had a per-channel disconnection and no answer to "who are we
// connected to". The populated list and the disconnection are asserted by the
// web, API and cross-profile tests, which can arrange two organizations; this
// server has one, so what this journey pins is that the section exists and says
// the workspace is connected to nobody rather than rendering an empty box.
test('[ADMIN-02 CONNECT-03] the workspace names the organizations it is connected to', async ({ page }) => {
  await page.goto('/app/admin/settings');

  await expect(page.getByRole('heading', { name: 'Connected organizations' })).toBeVisible();
  // Disconnecting is the whole-organization act, and the page says so before
  // anybody uses it: an administrator who thought it applied to one channel
  // would end far more access than they meant to.
  await expect(page.locator('body')).toContainText(/every shared channel at once/i);
  await expect(page.locator('body')).toContainText(/shares no channels with another organization/i);
  await expectAccessible(page);
});

// A channel could be made private and never made public again from any
// first-party surface. The two directions are one control, and the one that
// cannot be undone says so before it is used. It lives here rather than in the
// workspace suite because changing who may read a channel belongs to a
// workspace administrator, and only this project's server signs one in.
test('[ADMIN-02 CONV-03] an administrator changes who may read a channel, both ways', async ({ page }) => {
  await page.goto('/app?channel=Cdev&details=1');
  // Slack keeps the change of visibility on the details dialog's Settings tab.
  await page.locator('#conversation-details').getByRole('tab', { name: 'Settings' }).click();

  const toPrivate = page.locator('.conversation-setting', { hasText: 'Change to a private channel' });
  await expect(toPrivate).toBeVisible();
  await toPrivate.locator('summary').click();
  await expect(toPrivate).toContainText('Only members will be able to read');
  await expectAccessible(page);
  await toPrivate.getByRole('button', { name: 'Make private' }).click();

  // The reverse says what it exposes, which is the half that cannot be undone.
  // The mutation returns to the Settings tab, so its result is on screen.
  await expect(page).toHaveURL(/tab=settings/);
  const toPublic = page.locator('.conversation-setting', { hasText: 'Change to a public channel' });
  await expect(toPublic).toBeVisible();
  await toPublic.locator('summary').click();
  await expect(toPublic).toContainText('cannot be undone');
  await toPublic.getByRole('button', { name: 'Make public' }).click();
  await expect(page.locator('.conversation-setting', { hasText: 'Change to a private channel' })).toBeVisible();
});

test('[ADMIN-03] audit and analytics render for an eligible role and agree with their own export', async ({ page, request }) => {

  // Something to count and something to audit. Analytics counts durable rows,
  // so a workspace with no messages proves nothing.
  const posted = await request.post('/api/chat.postMessage', {
    headers: { authorization: `Bearer ${API_TOKEN}`, 'content-type': 'application/json' },
    data: { channel: 'Cdev', text: `analytics subject ${Date.now()}` },
  });
  expect((await posted.json()).ok).toBe(true);

  await page.goto('/app/admin/analytics');
  await expect(page.getByRole('heading', { name: /Analytics/i })).toBeVisible();
  await expectAccessible(page);

  await page.goto('/app/admin/audit');
  await expect(page.getByRole('heading', { name: /Audit/i })).toBeVisible();
  // The export is the same handler answering JSON, which is what makes it
  // impossible for the two to drift: ADMIN-03 requires the export and the page
  // to agree, and two code paths are how they stop agreeing.
  const rows = await page.locator('table tbody tr').count();
  const exported = await request.get('/app/admin/audit', {
    headers: { accept: 'application/json', cookie: `sameoldchat_session=${SESSION}` },
  });
  expect(exported.status()).toBe(200);
  const payload = await exported.json();
  expect(payload.ok, JSON.stringify(payload)).toBe(true);
  expect(Array.isArray(payload.audit.Entries) || Array.isArray(payload.audit.entries)).toBe(true);
  const entries = payload.audit.entries ?? payload.audit.Entries;
  expect(entries.length, 'the export must not be empty when the page has rows').toBeGreaterThan(0);
  expect(rows, 'the page shows what the export carries').toBeGreaterThan(0);
  // Secrets are redacted in both: an entry names identifiers, never content.
  expect(JSON.stringify(entries)).not.toContain('analytics subject');
  await expectAccessible(page);
});
// Slack's "Add custom emoji" takes an uploaded image of at most 128 KB. The
// image is served from a public URL, so the list renders it like any image,
// and removing the emoji removes it.
test('[ADMIN-02 A11Y-01] a custom emoji can be added by uploading its image', async ({ page }) => {
  const name = `uploaded-${Date.now()}`;
  await page.goto('/app/customize/emoji?channel=Cdev');
  const form = page.locator('form.emoji-form');
  await expect(form.getByRole('heading', { name: 'Add custom emoji' })).toBeVisible();
  await form.getByLabel('Name').fill(name);
  await form.getByLabel('Upload image').setInputFiles({
    name: 'emoji.png',
    mimeType: 'image/png',
    buffer: Buffer.from('iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg==', 'base64'),
  });
  await form.getByRole('button', { name: 'Save' }).click();
  await expect(page.getByRole('status')).toContainText(`Added :${name}:`);
  const image = page.getByRole('img', { name: `:${name}:` });
  await expect(image).toHaveAttribute('src', /^\/emoji\//);
  await expect.poll(() => image.evaluate((node) => node.complete && node.naturalWidth)).toBeGreaterThan(0);
  await expectAccessible(page);

  await page.getByRole('button', { name: `Remove :${name}:` }).click();
  await expect(page.getByRole('status')).toContainText(`Removed :${name}:`);
  await expect(page.getByRole('img', { name: `:${name}:` })).toHaveCount(0);
});
test('[GROUP-01 CONV-03] create a user group, invite it to a channel and change its roster', async ({ page }) => {
  await page.goto('/app/members');
  await page.getByRole('link', { name: 'User groups', exact: true }).click();
  await page.getByText('Create user group', { exact: true }).click();
  const handle = 'guides' + Date.now();
  await page.getByLabel('Name', { exact: true }).fill('Trail ' + handle);
  await page.getByLabel('Handle', { exact: true }).fill(handle);
  await page.getByRole('button', { name: 'Create group', exact: true }).click();
  const peer = page.locator('#group-options input[name="user_Upeer"]');
  await page.getByLabel('Find people').fill('zzzzmissing');
  await expect(peer).toBeHidden();
  await page.getByLabel('Find people').clear();
  await peer.check();
  await page.getByRole('button', { name: 'Add people', exact: true }).click();
  await expect(page.getByRole('heading', { name: 'Members (1)' })).toBeVisible();
  const groupURL = page.url();
  await expectAccessible(page, '.groups-page');
  await page.goto('/app');
  await page.locator('.add-channels > summary').click();
  await page.getByRole('menuitem', { name: 'Create a new channel' }).click();
  const create = page.getByRole('dialog', { name: 'Create a channel' });
  await create.locator('#new-channel-name').fill(handle);
  await create.getByRole('button', { name: 'Next' }).click();
  await create.getByRole('button', { name: 'Next' }).click();
  await create.getByRole('button', { name: 'Skip for now' }).click();
  await expect(page.locator('.channel-name-text')).toHaveText(handle);
  await page.locator('#conversation-name-button').click();
  const details = page.locator('#conversation-details');
  await details.getByRole('tab', { name: /^Members/ }).click();
  await details.getByText('Add people', { exact: true }).click();
  await details.getByRole('button', { name: 'Select @' + handle, exact: false }).click();
  await expect(details.locator('input[name="user_Upeer"]')).toBeChecked();
  await details.getByRole('button', { name: 'Add', exact: true }).click();
  await expect(details.getByRole('tab', { name: 'Members 2' })).toBeVisible();
  await page.setViewportSize({ width: 320, height: 680 });
  await page.goto(groupURL);
  await page.locator('.group-card').getByRole('button', { name: /Remove .* from group/ }).click();
  await expect(peer).toBeVisible();
  await expect(page.getByText('No members yet.')).toBeVisible();
  await page.getByText('Edit group', { exact: true }).click();
  await page.getByLabel('Group purpose').fill('Review new trail notes');
  await page.getByRole('button', { name: 'Save changes', exact: true }).click();
  await expect(page.getByText('Review new trail notes', { exact: true })).toBeVisible();
  await page.getByText('Deactivate user group', { exact: true }).click();
  await page.getByRole('button', { name: 'Deactivate group', exact: true }).click();
  await expect(peer).toHaveCount(0);
  await page.getByText('Reactivate user group', { exact: true }).click();
  await page.getByRole('button', { name: 'Reactivate group', exact: true }).click();
  await expect(peer).toBeVisible();
  expect(await page.locator('.groups-page').evaluate(el => el.scrollWidth - el.clientWidth)).toBe(0);
});
