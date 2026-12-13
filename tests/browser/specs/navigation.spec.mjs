import { test, expect } from '@playwright/test';
import { expectAccessible } from '../accessibility.mjs';

test.beforeEach(async ({ baseURL, page, context }) => {
  await context.addCookies([{ name: 'sameoldchat_session', value: 'browser-session', url: baseURL }]);
  await page.goto('/app?channel=Cdev');
});

test('[A11Y-03 A11Y-01] forced colors preserve selection and keyboard focus', async ({ page }) => {
  await page.emulateMedia({ forcedColors: 'active', reducedMotion: 'reduce' });
  const selected = page.locator('.side-link[aria-current=page]');
  const currentTab = page.locator('.channel-tabs [aria-current=page]');
  await expect(selected).toContainText('general');
  await expect(currentTab).toHaveAccessibleName('Messages');
  await page.locator('#workspace-search').focus();
  await expect(page.locator('#workspace-search')).toBeFocused();
  const duration = await page.locator('.section-toggle .icon').first().evaluate(icon => getComputedStyle(icon).transitionDuration);
  expect(parseFloat(duration)).toBeLessThan(0.001);
  if (await page.evaluate(() => matchMedia('(forced-colors: active)').matches)) {
    await expect(selected).toHaveCSS('text-decoration-line', 'underline');
    await expect(currentTab).toHaveCSS('border-bottom-width', '3px');
    await expect(page.locator('.rail-item[aria-current=page] > .icon')).toHaveCSS('outline-style', 'solid');
    await expect(page.locator('.top-search')).toHaveCSS('outline-width', '2px');
    await page.locator('#composer .composer-editor').focus();
    await expect(page.locator('#composer')).toHaveCSS('outline-width', '2px');
  }
});

test('[NAV-01 NAV-03 A11Y-01] the workspace header preserves navigation and keyboard focus', async ({ page }) => {
  const sidebar = page.locator('#workspace-sidebar');
  const toggle = page.locator('#nav-toggle');
  await expect(toggle).toHaveAttribute('aria-expanded', 'true');
  await expect(sidebar.locator('.side-row[data-conversation="Cdev"] ~ .add-channels')).toBeVisible();
  await toggle.click();
  await expect(sidebar).toBeHidden();
  await expect(toggle).toHaveAccessibleName('Show sidebar');
  await page.reload();
  await expect(sidebar).toBeHidden();
  await toggle.click();
  await expect(sidebar).toBeVisible();
  const recent = page.getByRole('button', { name: 'Recent conversations' });
  await recent.press('Enter');
  const jump = page.getByRole('dialog', { name: 'Jump to a conversation' });
  await expect(jump).toBeVisible();
  await page.keyboard.press('Escape');
  await expect(recent).toBeFocused();
  const notifications = page.getByRole('button', { name: 'Conversation notifications' });
  await notifications.press('Enter');
  await expect(page.locator('#channel-notifications')).toBeVisible();
  await expectAccessible(page, '#channel-notifications');
  await page.keyboard.press('Escape');
  await expect(notifications).toBeFocused();
  const star = page.locator('.header-star button');
  await star.click();
  await expect(star).toHaveAttribute('aria-pressed', 'true');
  await star.click();
  await expect(star).toHaveAttribute('aria-pressed', 'false');
  await page.getByRole('link', { name: 'Search this conversation' }).click();
  await expect(page).toHaveURL(/scope=channel/);
  await expect(page.locator('#workspace-search')).toBeFocused();
  await expect(page.locator('input[type=search][name=q]')).toHaveCount(1);
  await page.getByRole('button', { name: 'Back', exact: true }).click();
  await expect(page.locator('#timeline')).toBeVisible();
  await page.getByRole('button', { name: 'Forward', exact: true }).click();
  await expect(page.locator('.scope-chip')).toContainText('#general');
});

test('[NAV-01 SEARCH-01 A11Y-01] narrow screens keep scoped search and Files reachable', async ({ page }) => {
  await page.emulateMedia({ colorScheme: 'dark', reducedMotion: 'reduce' });
  await page.setViewportSize({ width: 320, height: 640 });
  const rail = page.getByRole('navigation', { name: 'Workspace' });
  await rail.getByRole('button', { name: 'More', exact: true }).click();
  await expect(rail.getByRole('menuitem', { name: 'Files', exact: true })).toBeVisible();
  await page.keyboard.press('Escape');
  await page.getByRole('button', { name: 'More actions for this conversation' }).click();
  await page.getByRole('menuitem', { name: 'Search this conversation' }).click();
  const query = page.locator('#workspace-search');
  await expect(query).toBeFocused();
  await query.fill('general');
  await query.press('Enter');
  await expect(page).toHaveURL(/scope=channel/);
  await expect(page.locator('.scope-chip')).toContainText('#general');
  await expectAccessible(page);
  await page.getByRole('link', { name: /Remove in: #general/ }).click();
  await expect(page).not.toHaveURL(/scope=channel/);
  await expect(query).toHaveValue('general');
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBe(320);
});

test('[CONV-03 RESPONSIVE-01] conversation menus fit narrow and short viewports', async ({ page }) => {
  for (const [width, height] of [[320, 640], [640, 400], [1024, 500]]) {
    await page.setViewportSize({ width, height });
    for (const [trigger, panel] of [
      ['.bookmark-add summary', '.bookmark-form'],
      ['.channel-overflow summary', '.channel-overflow-menu'],
      ['.rail-more > summary', '.rail-more > .menu-list'],
    ]) {
      await page.locator(trigger).click();
      const popup = page.locator(panel);
      await expect(popup).toBeVisible();
      const box = await popup.boundingBox();
      expect(box.x).toBeGreaterThanOrEqual(0);
      expect(box.y).toBeGreaterThanOrEqual(0);
      expect(box.x + box.width).toBeLessThanOrEqual(width);
      expect(box.y + box.height).toBeLessThanOrEqual(height);
      await page.locator(trigger).click();
      await expect(popup).toBeHidden();
    }
  }
});

test('[NAV-01 NAV-04 RESPONSIVE-01 A11Y-01] long channel names leave sidebar actions reachable', async ({ page, request }) => {
  const name = `product-reviews-and-support-with-an-extra-long-channel-name-${Date.now()}`;
  const created = await request.post('/api/conversations.create', {
    headers: { authorization: 'Bearer xoxb-browser' },
    data: { name },
  });
  const result = await created.json();
  expect(result.ok, result.error).toBe(true);
  await page.reload();
  const pane = page.locator('#workspace-sidebar .sidebar-scroll');
  const row = pane.locator(`[data-conversation="${result.channel.id}"]`);
  const options = row.getByRole('button', { name: `Options for ${name}` });
  const menu = row.getByRole('menu', { name, exact: true });
  for (const width of [1196, 320]) {
    await page.setViewportSize({ width, height: 550 });
    if (width === 320) await page.locator('#nav-toggle').click();
    const link = row.getByRole('link');
    await expect(link).toHaveAttribute('title', name);
    await link.evaluate(node => node.scrollIntoView({ block: 'end' }));
    await expect(link).toBeInViewport({ ratio: 0.99 });
    expect(await pane.evaluate(node => node.scrollWidth - node.clientWidth)).toBe(0);
    await link.focus();
    await page.keyboard.press('Tab');
    await expect(options).toBeFocused();
    await options.press('ArrowDown');
    await expect(menu).toBeInViewport({ ratio: 0.99 });
    await page.keyboard.press('End');
    await expect(menu.locator(':focus')).toBeInViewport({ ratio: 0.99 });
    await page.keyboard.press('Escape');
    await expect(menu).toBeHidden();
    await expect(options).toBeFocused();
  }
});

test('[RESPONSIVE-01 NAV-06 A11Y-01] narrow secondary views use the full screen and keep filters reachable', async ({ page }) => {
  await page.setViewportSize({ width: 320, height: 640 });
  for (const view of ['activity', 'files', 'members', 'threads', 'lists', 'status', 'channels/new', 'preferences']) {
    await page.goto(`/app/${view}`);
    const main = page.locator('#content');
    await expect(main).toBeVisible();
    expect(await main.evaluate(node => [node.getBoundingClientRect().left, node.clientWidth, node.scrollWidth]), view)
      .toEqual([0, 320, 320]);
    for (const tabs of await main.locator('.v-tabs').all()) {
      expect(await tabs.evaluate(node => node.scrollWidth - node.clientWidth), view).toBe(0);
    }
  }
  const tabs = page.locator('#content .preferences-tabs');
  await expect(tabs).toHaveAttribute('aria-orientation', 'horizontal');
  const first = tabs.getByRole('tab').first();
  await first.press('ArrowLeft');
  const last = tabs.getByRole('tab').last();
  await expect(last).toBeFocused();
  await expect(last).toBeInViewport({ ratio: 0.99 });
  await expect(page.locator('#content [role=tabpanel]:visible')).toBeInViewport();
  await page.setViewportSize({ width: 1196, height: 800 });
  await expect(tabs).toHaveAttribute('aria-orientation', 'vertical');
});
