import { test, expect } from '@playwright/test';

test('project root opens the Storybook manager and a rendered preview', async ({ page }) => {
  await page.goto('./');
  await expect(page).toHaveURL(/\/someoldchat\/storybook\//);
  await expect(page.frameLocator('#storybook-preview-iframe').getByRole('heading', { name: 'SameOldChat' })).toBeVisible();
});

test('the published catalog renders every story without a workspace server', async ({ page, request, baseURL }) => {
  const { entries } = await (await request.get('storybook/index.json')).json();
  const problems = [];
  page.on('pageerror', error => problems.push(error.message));
  page.on('request', request => {
    if (!request.url().startsWith(baseURL) && /^https?:/.test(request.url())) problems.push(request.url());
  });
  page.on('response', response => {
    if (response.status() >= 400) problems.push(response.url());
  });
  const stories = Object.values(entries).filter(entry => entry.type === 'story');
  expect(new Set(stories.map(entry => entry.title))).toEqual(new Set([
    'Foundations', 'Controls', 'Navigation', 'Conversation', 'Dialogs', 'Workspace', 'Tools', 'Settings',
  ]));
  for (const { id } of stories) {
    await page.setViewportSize({ width: 1196, height: 800 });
    await test.step(id, async () => {
      await page.goto('storybook/iframe.html?viewMode=story&id=' + id);
      await expect(page.locator('.soc-sample')).toBeVisible();
      await expect(page.locator('.soc-sample script,.soc-sample [action],.soc-sample [name=_csrf],.soc-sample a:not([href="#"])')).toHaveCount(0);
      expect(await page.locator('.soc-sample').evaluate(el =>
        [...el.querySelectorAll('h1,h2,p,button,a,summary,input,section,figure,article,svg,span,div')].some(item => {
          const box = item.getBoundingClientRect();
          return box.height > 4 && box.width > 4 && (item.matches('button[aria-label],input[aria-label]') || item.childElementCount === 0 && item.textContent.trim());
        })), id).toBe(true);
      if (id === 'dialogs--emoji-picker') await expect(page.getByRole('option').first()).toBeVisible();
      if (id === 'conversation--huddle') {
        await expect(page.getByRole('button', { name: 'Unmute microphone' })).toBeVisible();
        await expect(page.locator('.huddle-media')).toContainText('Your microphone is muted.');
      }
      await page.setViewportSize({ width: 320, height: 640 });
      expect.soft(await page.evaluate(() => document.documentElement.scrollWidth), id).toBe(320);
      expect(problems, id).toEqual([]);
    });
  }
});

test('theme, keyboard navigation and the mobile sidebar work in the static preview', async ({ page }) => {
  await page.goto('storybook/iframe.html?viewMode=story&id=settings--preferences&globals=theme:dark');
  await expect(page.locator('html')).toHaveAttribute('data-theme', 'dark');
  const tabs = page.locator('.preferences-tabs');
  await tabs.getByRole('tab').first().press('End');
  await expect(tabs.getByRole('tab').last()).toHaveAttribute('aria-selected', 'true');
  await page.setViewportSize({ width: 320, height: 640 });
  await page.goto('storybook/iframe.html?viewMode=story&id=workspace--channel');
  await page.locator('#nav-toggle').click();
  await expect(page.locator('#workspace-sidebar')).toBeInViewport();
  await page.getByRole('button', { name: 'Channels', exact: true }).click();
  await expect(page.locator('.sidebar').getByText('design-team', { exact: true })).toBeHidden();
});
