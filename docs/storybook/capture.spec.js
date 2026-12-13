import { test, expect } from '@playwright/test';
import { mkdir, writeFile } from 'node:fs/promises';

// Export rendered HTML and CSS from a disposable instance of the Go application.
// No app JavaScript, requests, form destinations or session state belong on Pages.
function extract(selector) {
  const sprite = document.querySelector('.icon-sprite')?.outerHTML || '';
  const styles = [...document.querySelectorAll('style')].map(style => style.textContent);
  const scope = selector ? document.querySelector(selector) : document.querySelector('.shell') || document.body;
  const tokens = [...getComputedStyle(document.documentElement)].filter(key => key.startsWith('--')).sort();
  const allowedData = new Set(['initial', 'avatar', 'rail', 'more-tab', 'unread', 'mention', 'filter',
    'composer', 'format', 'tip', 'tip-key', 'placeholder', 'kind', 'step', 'presence', 'pref-row']);
  function clean(root) {
    const copy = root.cloneNode(true);
    if (copy.matches('dialog')) copy.removeAttribute('open');
    copy.querySelectorAll('script,style,template,iframe,object,embed,link,meta,base,input[type=hidden],input[type=password],.icon-sprite').forEach(el => el.remove());
    for (const el of [copy, ...copy.querySelectorAll('*')]) {
      for (const attr of el.getAttributeNames()) {
        if (attr.startsWith('data-') && !allowedData.has(attr.slice(5)) ||
            /^(on|hx-|src|action|formaction|poster|ping|nonce|integrity|autofocus|target|download)/i.test(attr)) el.removeAttribute(attr);
      }
      if (el.hasAttribute('href') && !el.getAttribute('href').startsWith('#i-')) el.setAttribute('href', '#');
      if (el.matches('button:not([type]),button[type=submit]')) el.type = 'button';
      if (el.matches('time[datetime]')) {
        el.textContent = { day: 'Today', clock: '10:24', relative: 'just now' }[el.dataset.format] || '10:24 AM';
        el.removeAttribute('datetime');
      }
    }
    return copy.tagName === 'BODY' ? copy.innerHTML : copy.outerHTML;
  }
  return { sprite, tokens, styles, html: clean(scope) };
}

test('capture components and journeys from the workspace', async ({ context, page, request, baseURL }) => {
  await context.addCookies([{ name: 'sameoldchat_session', value: 'catalog-session', url: baseURL }]);
  async function post(method, data) {
    const result = await (await request.post('/api/' + method, { headers: { authorization: 'Bearer xoxb-catalog' }, data })).json();
    expect(result.ok, method + ': ' + result.error).toBe(true);
    return result;
  }
  const channel = 'Cdev';
  for (const name of ['design-team', 'feedback', 'hiring', 'project-launch', 'random', 'team-updates']) {
    await post('conversations.create', { name, is_private: name === 'hiring' });
  }
  await post('stars.add', { channel });
  const dm = await post('conversations.open', { users: 'Upeer' });
  const root = await post('chat.postMessage', { channel, text: 'Can we move the *design review* to Thursday?' });
  await post('reactions.add', { channel, timestamp: root.ts, name: 'thumbsup' });
  await post('chat.postMessage', { channel, thread_ts: root.ts, text: 'Thursday afternoon works for me.' });
  await post('chat.postMessage', { channel, text: 'The latest agenda is in the <https://example.com/agenda|project folder>.' });
  await post('chat.postMessage', { channel, text: 'Run `make check` before the review.\n> Please include the mobile layout too.' });
  const pages = {};
  const styles = [];
  const catalog = { pages, styles, overlays: {} };
  for (const [name, path] of Object.entries({
    channel: '?channel=Cdev', thread: '?channel=Cdev&thread=' + root.ts, direct: '?channel=' + dm.channel.id + '&pane=dms',
    search: '/search?q=design', channels: '/channels', people: '/members', dms: '/dms', preferences: '/preferences',
    status: '/status', newChannel: '/channels/new', invites: '/invitations/request', notifications: '/notifications',
    activity: '/activity', todos: '/todos', saved: '/saved', drafts: '/drafts', threads: '/threads', unreads: '/unreads',
    files: '/files', remote: '/remote-files', canvases: '/canvases', lists: '/lists', workflows: '/workflows',
    apps: '/apps', emoji: '/customize/emoji', responses: '/customize/slackbot', developer: '/developer/apps',
  })) {
    const response = await page.goto('/app' + path);
    expect(response.ok(), name).toBe(true);
    const snapshot = await page.evaluate(extract, null);
    if (name === 'channel') {
      for (const id of ['keyboard-help', 'conversation-switcher', 'status-dialog', 'preferences', 'create-channel']) {
        await page.evaluate(id => window.sameoldchatOpenDialog(id, null), id);
        await expect(page.locator('#' + id)).toBeVisible();
        const dialog = await page.evaluate(extract, '#' + id);
        catalog.overlays[id] = dialog.html;
        await page.keyboard.press('Escape');
      }
      async function overlay(name, selector) {
        await expect(page.locator(selector)).toBeVisible();
        const fragment = await page.evaluate(extract, selector);
        catalog.overlays[name] = fragment.html;
      }
      await page.locator('#composer [data-emoji-target="composer"][aria-label="Emoji"]').click();
      await expect(page.locator('#emoji-picker-grid [role=option]').first()).toBeVisible();
      await overlay('emoji-picker', '#emoji-picker');
      await page.keyboard.press('Escape');
      await page.locator('#conversation-name-button').click();
      await overlay('conversation-details', '#conversation-details');
      await page.keyboard.press('Escape');
      await page.locator('#huddle-menu summary').first().click();
      await page.getByRole('menuitem', { name: 'Start a huddle' }).click();
      await expect(page.locator('.huddle-window')).toHaveAttribute('data-huddle-microphone', 'on');
      await page.getByRole('button', { name: 'Mute microphone', exact: true }).click();
      await expect(page.locator('.huddle-window')).toHaveAttribute('data-huddle-microphone', 'off');
      await overlay('huddle', '.huddle-window');
      await page.getByRole('button', { name: 'Leave huddle', exact: true }).click();
      await expect(page.locator('.huddle-window')).toHaveCount(0);
      catalog.sprite = snapshot.sprite;
      catalog.tokens = snapshot.tokens;
      expect(catalog.sprite).toContain('id="i-home"');
      expect(catalog.tokens).toContain('--chrome');
    }
    const ids = snapshot.styles.map(css => {
      if (!styles.includes(css)) styles.push(css);
      return styles.indexOf(css);
    });
    pages[name] = { html: snapshot.html, ids };
  }
  const data = JSON.stringify(catalog);
  expect(data.match(/<script\b|\b_csrf\b|catalog-session|xoxb-catalog|catalog-peer|127\.0\.0\.1|data-preferences|\s(?:hx-|on\w+=)/ig)).toBeNull();
  await mkdir('generated', { recursive: true });
  await writeFile('generated/catalog.json', data);
});
