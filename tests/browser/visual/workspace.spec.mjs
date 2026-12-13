import { test, expect } from '@playwright/test';
import { expectAccessible } from '../accessibility.mjs';

// A separate in-memory workspace keeps ordering, unread state and preferences
// independent of which functional journeys ran before this comparison.
test('[NAV-01 SEARCH-01 THREAD-01 A11Y-01] workspace visual baselines', async ({ browser, context, page, request, baseURL }) => {
  test.setTimeout(120_000);
  async function post(method, data) {
    const response = await request.post('/api/' + method, { headers: { authorization: 'Bearer xoxb-visual' }, data });
    const result = await response.json();
    expect(result.ok, JSON.stringify(result)).toBe(true);
    return result;
  }
  await context.addCookies([{ name: 'sameoldchat_session', value: 'visual-session', url: baseURL }]);
  let project;
  for (const name of ['design-team', 'feedback', 'hiring', 'project-launch', 'random', 'team-updates']) {
    const result = await post('conversations.create', { name, is_private: name === 'hiring' });
    if (name === 'project-launch') project = result.channel.id;
  }
  const channel = 'Cdev';
  await post('stars.add', { channel });
  await post('conversations.open', { users: 'Upeer' });
  const root = await post('chat.postMessage', { channel, text: 'Can we move the *design review* to Thursday?' });
  await post('chat.postMessage', { channel, thread_ts: root.ts, text: 'Thursday afternoon works for me.' });
  await post('reactions.add', { channel, timestamp: root.ts, name: 'thumbsup' });
  await post('chat.postMessage', { channel, text: 'The latest agenda is in the <https://example.com/agenda|project folder>.' });

  // Fill a second channel past one screen so the sticky date, grouped
  // messages and reply summaries compete for space with the compact editor.
  await post('conversations.invite', { channel: project, users: 'Upeer' });
  const peer = await browser.newContext({ baseURL });
  try {
    await peer.addCookies([{ name: 'sameoldchat_session', value: 'visual-peer', url: baseURL }]);
    const otherPage = await peer.newPage();
    await otherPage.goto('/app?channel=' + project);
    const csrf = await otherPage.locator('#composer input[name=_csrf]').inputValue();
    async function peerPost(text, thread_ts = '') {
      const response = await peer.request.post('/app/message?channel=' + project, {
        form: { _csrf: csrf, text, thread_ts }, maxRedirects: 0,
      });
      expect(response.status()).toBe(303);
    }
    async function send(text, emoji) {
      const sent = await post('chat.postMessage', { channel: project, text });
      if (emoji) await post('reactions.add', { channel: project, timestamp: sent.ts, name: emoji });
      return sent.ts;
    }
    await send('I’ve put the notes from our planning session in the project folder.');
    await peerPost('Thanks! I’ll pull together the open questions.');
    await send('The signup page is ready for another look. Could you try it on a phone?', 'eyes');
    await peerPost('I can take that. I have an older phone here too.');
    await peerPost('The layout holds up at 320 pixels. The long title wraps to a second line.');
    await send('Great. The new illustrations are in the <https://example.com/art|design folder>.', 'thumbsup');
    const registration = await send('Are we still planning to open registration on Friday?');
    await peerPost('Yes, at noon.', registration);
    await peerPost('I’ll schedule the announcement as soon as the copy is final.');
    await send('The last round of checks is done. Both signup and confirmation work well on mobile.', 'white_check_mark');
    await peerPost('Can we use the shorter headline in the email? It will fit on one line in the preview.');
    await send('I’ve updated the draft. The *final review* is tomorrow at 10.');
  } finally {
    await peer.close();
  }

  for (const [layout, width, height] of [['desktop', 1196, 800], ['phone', 320, 640]]) {
    await page.setViewportSize({ width, height });
    for (const [view, path] of [
      ['channel', '/app?channel=Cdev'],
      ['thread', '/app?channel=Cdev&thread=' + root.ts],
      ['search', '/app/search?type=messages&scope=channel&channel=Cdev&q=design'],
      ['history', '/app?channel=' + project],
    ]) {
      await page.goto(path);
      if (view === 'search') await expect(page.locator('.result').first()).toBeVisible();
      if (view === 'thread') await expect(page.locator('#thread-heading')).toBeVisible();
      if (view === 'history') {
        await page.getByRole('button', { name: 'Hide formatting' }).click();
        await page.mouse.move(0, 0);
        await page.locator('#text-editor').focus();
        await expect(page.locator('#timeline .message').last()).toContainText('final review');
      }
      // The server timestamps messages at insertion. Give these labels fixed
      // fixture values, leaving the application layout and fonts untouched.
      await page.locator('time[datetime]').evaluateAll(nodes => {
        for (const node of nodes) {
          const values = { day: 'Today', time: '10:24 AM', clock: '10:24', relative: 'just now' };
          node.textContent = values[node.dataset.format] || 'Feb 11, 10:24 AM';
        }
      });
      for (const colorScheme of ['light', 'dark']) {
        await page.emulateMedia({ colorScheme });
        await expectAccessible(page);
        expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBe(width);
        await expect(page).toHaveScreenshot([layout, view, colorScheme].join('-') + '.png', {
          animations: 'disabled', caret: 'hide', scale: 'css',
        });
      }
      if (view === 'history') await page.getByRole('button', { name: 'Show formatting' }).click();
    }
  }
});
