import '../storybook/generated/workspace.css';
import './demo.css';
import cover from './alpine.svg';
import { directoryUI, validDirectory } from './directory.js';
import { people, apps, teammates, participants, directory, portrait, launch, freshWorkspace, queueLaunch, respond } from './team.js';

const $ = selector => document.querySelector(selector);
const dialog = $('dialog');
const mobile = matchMedia('(max-width: 800px)');
const key = 'sameoldchat-demo-v1';
const emojis = ['🚀', '❤️', '👍', '🙌', '🎉', '🔥', '👀', '✅', '😂', '👏', '💡', '😊'];
const clock = new Intl.DateTimeFormat('en-US', { hour: 'numeric', minute: '2-digit' });
const calendar = new Intl.DateTimeFormat('en-US', { dateStyle: 'long' });
const icon = name => `<svg class="icon" aria-hidden="true"><use href="#i-${name}"/></svg>`;
const escape = text => String(text).replaceAll('&', '&amp;').replaceAll('<', '&lt;').replaceAll('>', '&gt;').replaceAll('"', '&quot;');
const name = id => state.dmNames[id] || people[id]?.name || apps[id]?.name || state.groupDMs[id]?.filter(i => i !== 'me').map(i => people[i].name).join(', ') || '#' + id;
const directs = () => [...Object.keys(state.groupDMs), ...teammates];
const kind = id => state.groupDMs[id] ? 'people' : state.privateRooms.includes(id) ? 'lock' : 'hash';
const find = id => state.messages.find(m => m.id === id);
const replies = id => state.messages.filter(m => m.parent === id);
const draftKey = parent => parent ? 'thread:' + parent : 'room:' + state.active;
const say = text => { $('#announcements').textContent = text; };
const button = (action, label, content, cls = 'header-button', extra = '') =>
  `<button type="button" class="${cls}" data-action="${action}" title="${escape(label)}" aria-label="${escape(label)}" ${extra}>${content}</button>`;

// Ignore stale or malformed tab data before using identifiers in markup.
function validWorkspace(saved) {
  const room = id => Object.hasOwn(saved.channels, id) || Object.hasOwn(saved.groupDMs, id) || teammates.includes(id);
  const message = m => room(m.room) && (Object.hasOwn(people, m.author) || Object.hasOwn(apps, m.author)) &&
    typeof m.text === 'string' && Number.isFinite(m.time) &&
    Object.entries(m.reactions || {}).every(([emoji, count]) => emojis.includes(emoji) && Number.isInteger(count)) &&
    (!m.mine || m.mine.every(emoji => emojis.includes(emoji)));
  const ids = new Set(saved.messages.map(m => m.id));
  return Object.hasOwn(saved.channels, launch) &&
    validDirectory(saved) &&
    room(saved.active) && saved.stars.every(room) && saved.unread.every(id => ids.has(id)) &&
    saved.messages.every(m => /^(?:cover|go|\d+)$/.test(m.id) && message(m) && (!m.parent || ids.has(m.parent))) &&
    saved.pending.every(m => message(m) && (!m.parent || ids.has(m.parent))) &&
    Object.entries(saved.drafts).every(([key, text]) => typeof text === 'string' && (
      (key.startsWith('room:') && room(key.slice(5))) || (key.startsWith('thread:') && ids.has(key.slice(7)))
    ));
}

function restore() {
  try {
    const saved = JSON.parse(sessionStorage.getItem(key));
    if (saved && !saved.members) {
      Object.assign(saved, directory());
      for (const id of Object.keys(saved.channels)) saved.members[id] ??= ['me', 'maya'];
    }
    if (saved && Date.now() - saved.updated < 86400000 && validWorkspace(saved)) return saved;
  } catch { /* Storage is optional in private windows. */ }
  return freshWorkspace();
}

let state = restore();
let thread = '';
let paneHidden = false;
let drawer = false;
let pendingTimer;
const collapsed = new Set();

function save() {
  try {
    state.updated = Date.now();
    sessionStorage.setItem(key, JSON.stringify(state));
  } catch {
    say('Browser storage is unavailable. Changes may be lost on refresh.');
  }
}

function avatar(id, cls = 'avatar') {
  if (apps[id]) return `<span class="${cls} app-avatar">${icon('apps')}</span>`;
  return `<span class="${cls}">${portrait(id)}${cls.includes('side-avatar') || cls === 'self-avatar' ? '<span class="presence-dot"></span>' : ''}</span>`;
}

function renderTop() {
  document.documentElement.dataset.theme = state.theme;
  $('.topbar').innerHTML = `
    ${button('sidebar', 'Toggle sidebar', icon('sidebar'), 'nav-toggle', 'aria-controls="workspace-sidebar"')}
    <div class="top-history">${button('recent', 'Recent conversations', icon('history'), 'top-button')}</div>
    <button class="top-search" data-action="search" aria-keyshortcuts="Control+k Meta+k">${icon('search')}<span>Search Northstar</span><kbd>${navigator.platform.includes('Mac') ? '⌘ K' : 'Ctrl K'}</kbd></button>
    <div class="top-actions">
      <button class="demo-guide" data-action="guide">${icon('help')}<span>Demo guide</span></button>
      ${button('theme', 'Switch to ' + (state.theme === 'dark' ? 'light' : 'dark') + ' mode', icon('gear'), 'top-button')}
    </div>`;
  $('.rail').innerHTML = `
    ${button('guide', 'Northstar demo', '<span class="team-icon">N</span>', 'rail-team')}
    ${[['home', 'Home'], ['dms', 'DMs'], ['activity', 'Activity'], ['files', 'Files'], ['saved', 'Saved']].map(([id, label]) =>
      button(id, label, icon(id) + `<span class="rail-label">${label}</span>`, 'rail-item', id === 'home' ? 'aria-current="page"' : '')).join('')}
    <div class="rail-end">${button('create', 'Create channel', icon('plus'), 'rail-create-button')}
    ${button('profile', 'Your profile', avatar('me', 'self-avatar'), 'rail-me')}</div>`;
}

function section(label, rooms) {
  if (!rooms.length && label !== 'Channels') return '';
  const open = !collapsed.has(label);
  return `<section class="side-section">
    <div class="side-section-head"><button class="section-toggle" data-action="collapse" data-label="${label}" aria-expanded="${open}">${icon('caret')}<span>${label}</span></button></div>
    <div class="side-section-list" ${open ? '' : 'hidden'}>
      ${rooms.map(id => {
        const count = state.unread.filter(mid => find(mid)?.room === id).length;
        return `<div class="side-row">
          <button type="button" class="side-link${count ? ' is-unread' : ''}" data-action="room" data-room="${id}" ${id === state.active ? 'aria-current="page"' : ''}>
            ${people[id] ? avatar(id, 'side-avatar') : `<span class="side-icon">${icon(kind(id))}</span>`}
            <span class="side-text">${state.groupDMs[id] ? escape(name(id)) : people[id]?.name || id}</span>${count ? `<span class="badge">${count}</span>` : ''}
          </button></div>`;
      }).join('')}
      ${label === 'Channels' ? `<button class="side-add" data-action="create"><span class="side-icon">${icon('plus')}</span>Add channels</button>` : ''}
    </div></section>`;
}

function renderSidebar() {
  const focused = document.activeElement.closest('.sidebar button');
  const offset = $('.sidebar-scroll')?.scrollTop || 0;
  $('.sidebar').innerHTML = `
    <div class="sidebar-head"><button class="workspace-button" data-action="guide">Northstar ${icon('chevron')}</button>
      ${button('new-dm', 'New message', icon('compose'), 'compose-button')}</div>
    <div class="sidebar-scroll">
      <div class="sidebar-top">${[['threads','Threads'],['send','Drafts'],['people','Directories'],['apps','Apps'],['saved','Saved']].map(([id, label]) =>
        `<button class="side-link" data-action="${id}"><span class="side-icon">${icon(id)}</span>${label}</button>`).join('')}</div>
      ${section('Starred', state.stars)}
      ${section('Channels', Object.keys(state.channels).filter(id => !state.stars.includes(id)))}
      ${section('Direct messages', directs().filter(id => !state.stars.includes(id) && !state.closed.includes(id)))}
    </div>`;
  $('.sidebar-scroll').scrollTop = offset;
  $('.rail .rail-dot')?.remove();
  const inbox = $('.rail [data-action=dms]');
  const unread = state.unread.filter(id => directs().includes(find(id)?.room)).length;
  inbox.setAttribute('aria-label', unread ? 'DMs, ' + unread + ' unread' : 'DMs');
  if (unread) inbox.insertAdjacentHTML('beforeend', '<span class="rail-dot"></span>');
  layout();
  if (focused) {
    const { action, room, label } = focused.dataset;
    const selector = room ? `[data-room="${room}"]` : label ? `[data-label="${label}"]` : `[data-action="${action}"]`;
    $('.sidebar').querySelector(selector)?.focus({ preventScroll: true });
  }
}

function layout() {
  const hidden = mobile.matches ? !drawer : paneHidden;
  $('.workspace').classList.toggle('without-pane', !mobile.matches && hidden);
  $('.sidebar').hidden = !mobile.matches && hidden;
  $('.sidebar').inert = hidden;
  $('.sidebar').classList.toggle('is-open', drawer);
  $('.nav-scrim').classList.toggle('is-open', drawer);
  $('.content').inert = drawer;
  $('.rail').inert = drawer;
  $('.nav-toggle').setAttribute('aria-expanded', String(!hidden));
}

function header() {
  const id = state.active;
  const starred = state.stars.includes(id);
  const members = participants(state, id);
  return `<header class="channel-header"><div class="channel-header-row">
    <div class="channel-identity">
      <div class="header-star">${button('star', starred ? 'Remove from starred' : 'Star conversation', icon('star'), 'header-button', `aria-pressed="${starred}"`)}</div>
      <h1 class="channel-title"><button class="channel-name-button" data-action="details">
        ${people[id] ? avatar(id, 'side-avatar') : `<span class="channel-kind-icon">${icon(kind(id))}</span>`}
        <span class="channel-name-text">${state.groupDMs[id] ? escape(name(id)) : people[id]?.name || id}</span></button></h1>
    </div>
    <div class="channel-actions">
      ${button('members', members.length + ' members', `<span class="faces">${members.slice(-3).map(i => avatar(i)).join('')}</span>${members.length}`, 'facepile')}
      ${button('search-room', 'Search messages', icon('search'))}
      ${button('details', 'Conversation details', icon('kebab'))}
    </div></div>
    <nav class="channel-tabs" aria-label="Conversation">
      ${[['messages','dms','Messages'],['pins','pin','Pins'],['room-files','files','Files']].map(([id, symbol, label]) =>
        `<a href="#timeline" data-action="${id}" ${id === 'messages' ? 'aria-current="page"' : ''}>${icon(symbol)}${label}</a>`).join('')}
    </nav></header>`;
}

function composer(parent = '') {
  const draft = state.drafts[draftKey(parent)] || '';
  const label = parent ? 'Reply in thread' : 'Message ' + name(state.active);
  return `<div class="composer-wrap ${parent ? 'thread' : 'channel'}-composer-wrap">
    <form class="composer${draft.trim() ? '' : ' is-empty'}" data-parent="${parent}">
      <div class="composer-format" role="group" aria-label="Text formatting" ${parent ? 'hidden' : ''}>
        ${[['bold','Bold','<b>B</b>'],['italic','Italic','<em>I</em>'],['strike','Strikethrough','<s>S</s>'],['code','Code','&lt;/&gt;']].map(([id, label, glyph]) =>
          button(id, label, glyph, 'composer-tool')).join('')}
      </div>
      <textarea class="composer-editor" rows="1" maxlength="4000" aria-label="${escape(label)}" placeholder="${escape(label)}"></textarea>
      <div class="composer-footer"><div class="composer-toolbar">
        ${button('format','Aa · Formatting','Aa','composer-tool', `aria-pressed="${!parent}"`)}
        ${button('emoji','Insert emoji','☺','composer-tool')}
        ${button('mention','Mention someone','@','composer-tool')}
      </div><button class="send" type="submit" aria-label="${parent ? 'Send reply' : 'Send message'}" ${draft.trim() ? '' : 'disabled'}>${icon('send')}</button></div>
    </form>
    <div class="composer-below"><span class="typing" role="status"></span>${parent ? '' : '<span class="demo-note">Browser demo · Only you can see your messages</span>'}</div>
  </div>`;
}

function messageText(text) {
  return escape(text)
    .replace(/\*([^*\n]+)\*/g, '<strong>$1</strong>')
    .replace(/_([^_\n]+)_/g, '<em>$1</em>')
    .replace(/~([^~\n]+)~/g, '<s>$1</s>')
    .replace(/\x60([^\x60\n]+)\x60/g, '<code>$1</code>')
    .replace(/@Jamie\b/g, '<mark>@Jamie</mark>')
    .replace(/#([a-z0-9-]+)/g, (match, id) => Object.hasOwn(state.channels, id) ?
      `<button class="inline-link" data-action="room" data-room="${id}">${match}</button>` : match);
}

function article(m, inside = false) {
  const comments = inside ? [] : replies(m.id);
  const reacts = { ...m.reactions };
  for (const emoji of m.mine || []) reacts[emoji] = (reacts[emoji] || 0) + 1;
  return `<article class="message" data-id="${m.id}" tabindex="0" aria-label="Message from ${name(m.author)}">
    <div class="message-gutter">${avatar(m.author)}</div>
    <div class="message-body">
      <div class="message-head"><button class="author" data-action="${apps[m.author] ? 'app' : 'member'}" data-app="${m.author}" data-member="${m.author}">${name(m.author)}</button>${apps[m.author] ? '<small class="app-tag">APP</small>' : ''}
        <time class="time">${clock.format(m.time)}</time>${m.pinned ? icon('pin') : ''}${m.saved ? icon('saved') : ''}</div>
      <p class="message-text">${messageText(m.text)}${m.edited ? ' <small class="time">(edited)</small>' : ''}</p>
      ${m.file ? `<button class="cover" data-action="cover" aria-label="Preview Alpine Lakes cover"><img src="${cover}" width="840" height="336" alt="Alpine Lakes · A weekend in the high country"></button>` : ''}
      ${Object.keys(reacts).length ? `<div class="reactions">
        ${Object.entries(reacts).map(([emoji,count]) => button('react', `React with ${emoji} · ${count}`, `<span>${emoji}</span>${count}`, 'chip', `data-emoji="${emoji}" aria-pressed="${!!m.mine?.includes(emoji)}"`)).join('')}
        ${button('reaction','More reactions','☺＋','chip add-reaction-chip')}</div>` : ''}
      ${comments.length ? `<button class="thread-summary" data-action="thread">
        <span class="thread-avatars">${[...new Set(comments.map(c => c.author))].map(id => avatar(id,'avatar avatar-tiny')).join('')}</span>
        <span class="thread-count">${comments.length} ${comments.length === 1 ? 'reply' : 'replies'}</span>
        <span class="thread-last-reply">Last reply ${clock.format(comments.at(-1).time)}</span>
        <span class="thread-view">View thread</span></button>` : ''}
    </div>
    <div class="message-actions">
      ${m.author === 'me' && !m.deleted ? button('manage-message','Manage message',icon('kebab'),'message-action') : ''}
      ${button('reaction','Add reaction','☺＋','message-action')}
      ${inside ? '' : button('thread','Reply in thread',icon('threads'),'message-action')}
      ${button('pin',m.pinned ? 'Unpin message' : 'Pin message',icon('pin'),'message-action',`aria-pressed="${!!m.pinned}"`)}
      ${button('save',m.saved ? 'Remove from saved' : 'Save message',icon('saved'),'message-action',`aria-pressed="${!!m.saved}"`)}
    </div></article>`;
}
function updateFeed() {
  const events = state.messages.filter(m => m.room === state.active && !m.parent);
  const timeline = $('#timeline');
  const atEnd = node => node.scrollHeight - node.clientHeight - node.scrollTop < 30;
  const follow = atEnd(timeline);
  const position = timeline.scrollTop;
  const focused = document.activeElement.closest('article');
  const target = focused?.closest('#thread-messages') ? '#thread-messages' : '#timeline';
  const { action, emoji } = document.activeElement.dataset;
  const today = calendar.format(Date.now());
  let previous;
  timeline.innerHTML = events.map(m => {
    const date = calendar.format(m.time);
    const separator = date === previous ? '' :
      `<div class="day-separator"><span class="day-pill">${date === today ? 'Today' : date}</span></div>`;
    previous = date;
    return separator + article(m);
  }).join('') || '<p class="empty">Start the conversation with a message below.</p>';
  timeline.scrollTop = follow ? timeline.scrollHeight : position;
  if (thread) {
    const pane = $('#thread-messages');
    const bottom = atEnd(pane);
    const comments = replies(thread);
    pane.innerHTML = article(find(thread), true) + `<div class="thread-replies-divider">${comments.length} ${comments.length === 1 ? 'reply' : 'replies'}</div>` +
      comments.map(m => article(m, true)).join('');
    if (bottom && comments.length > 2) pane.scrollTop = pane.scrollHeight;
  }
  if (focused) {
    const row = $(`${target} [data-id="${focused.dataset.id}"]`);
    (action && row?.querySelector(emoji ? `[data-emoji="${emoji}"]` : `[data-action="${action}"]`) || row)?.focus({ preventScroll: true });
  }
}

function render() {
  document.title = name(state.active) + ' · Northstar · SameOldChat demo';
  renderTop();
  renderSidebar();
  $('#content').innerHTML = header() + `
    <div class="timeline-wrap"><section class="timeline" id="timeline" tabindex="0" aria-label="Messages"></section></div>
    ${composer()}
    ${thread ? `<aside class="thread" aria-label="Thread">
      <div class="thread-heading"><h2>Thread</h2><span class="thread-channel">${escape(name(state.active))}</span>${button('close-thread','Close thread',icon('close'),'thread-close')}</div>
      <div id="thread-messages" tabindex="0" role="region" aria-label="Thread messages"></div>
      ${composer(thread)}</aside>` : ''}`;
  for (const form of document.querySelectorAll('.composer')) {
    form.querySelector('textarea').value = state.drafts[draftKey(form.dataset.parent)] || '';
  }
  updateFeed();
  typing();
  save();
}

function navigate(room, parent = '', id = '') {
  if (dialog.open) dialog.close();
  drawer = false;
  collapsed.delete(state.stars.includes(room) ? 'Starred' : state.channels[room] ? 'Channels' : 'Direct messages');
  state.closed = state.closed.filter(id => id !== room);
  state.active = room;
  thread = parent;
  state.unread = state.unread.filter(mid => find(mid)?.room !== room);
  render();
  const destination = id && $(`${parent ? '#thread-messages' : '#timeline'} [data-id="${id}"]`);
  if (destination) {
    destination.scrollIntoView({ block: 'center' });
    destination.focus({ preventScroll: true });
  } else if (parent) {
    $('.thread textarea').focus();
  } else {
    $('#timeline').focus();
  }
}

function typing() {
  for (const form of document.querySelectorAll('.composer')) {
    const next = state.pending.find(m => m.room === state.active && (m.parent || '') === form.dataset.parent);
    form.parentElement.querySelector('.typing').textContent = next ? name(next.author) + ' is typing…' : '';
  }
}

function schedule() {
  clearTimeout(pendingTimer);
  state.pending.sort((a, b) => a.time - b.time);
  while (state.pending.length && state.pending[0].time <= Date.now()) {
    const message = state.pending.shift();
    message.id = String(state.messages.length);
    message.incoming = true;
    state.messages.push(message);
    if (message.room !== state.active) {
      state.closed = state.closed.filter(id => id !== message.room);
      state.unread.push(message.id);
      renderSidebar();
    } else updateFeed();
    say(name(message.author) + ' in ' + name(message.room) + '. ' + message.text);
  }
  if (state.pending.length) pendingTimer = setTimeout(schedule, Math.max(0, state.pending[0].time - Date.now()));
  typing();
  save();
}

function updateDraft(input) {
  const form = input.form;
  const empty = !input.value.trim();
  form.classList.toggle('is-empty', empty);
  form.querySelector('.send').disabled = empty;
  const id = draftKey(form.dataset.parent);
  if (input.value) state.drafts[id] = input.value;
  else delete state.drafts[id];
  save();
}

function sendCommand(id, parent = '') {
  const app = apps[id];
  if (!state.installations[id]?.includes(state.active)) {
    directoryAction('app', { app: id });
    return false;
  }
  state.messages.push({ id: String(state.messages.length), room: state.active, author: id, text: app.reply, time: Date.now(), parent });
  updateFeed();
  const feed = $(parent ? '#thread-messages' : '#timeline');
  feed.scrollTop = feed.scrollHeight;
  say(app.name + ' · ' + app.reply);
  save();
  return true;
}

function send(form) {
  const input = form.querySelector('textarea');
  const text = input.value.trim();
  if (!text) return;
  const parent = form.dataset.parent;
  const app = Object.keys(apps).find(id => apps[id].command === text);
  if (app) {
    if (sendCommand(app, parent)) {
      input.value = '';
      updateDraft(input);
      input.focus();
    }
    return;
  }
  const message = { text, room: state.active, author: 'me', time: Date.now(), parent, id: String(state.messages.length) };
  state.messages.push(message);
  input.value = '';
  updateDraft(input);
  updateFeed();
  const feed = $(parent ? '#thread-messages' : '#timeline');
  feed.scrollTop = feed.scrollHeight;
  input.focus();
  respond(state, message);
  schedule();
}

function react(message, emoji) {
  message.mine ??= [];
  const index = message.mine.indexOf(emoji);
  if (index >= 0) message.mine.splice(index, 1);
  else {
    message.mine.push(emoji);
    if (emoji === '🚀' && message.room === launch) queueLaunch(state);
  }
  updateFeed();
  schedule();
}

function manageMessage(message, remove) {
  if (message.author !== 'me' || message.deleted) return;
  if (remove) {
    modal('Delete message?', `<p class="message-text">${escape(message.text)}</p>
      <button class="button primary" id="delete-confirm">Delete message</button>`);
    dialog.querySelector('#delete-confirm').onclick = () => {
      // Preserve the ID so replies and pending events never point to a different message.
      message.deleted = true;
      message.text = 'This message was deleted.';
      message.edited = message.saved = message.pinned = false;
      message.mine = [];
      message.reactions = {};
      dialog.close();
      updateFeed();
      save();
      say('Message deleted.');
    };
    return;
  }
  modal('Manage message', `<form id="message-edit"><label>Edit message<textarea required maxlength="4000" rows="4"></textarea></label>
    <div class="roster-actions"><button type="button" class="button" id="delete-message">Delete message</button>
    <button class="button primary" type="submit">Save changes</button></div></form>`);
  const input = dialog.querySelector('textarea');
  input.value = message.text;
  input.focus();
  input.oninput = () => input.setCustomValidity('');
  input.form.onsubmit = event => {
    event.preventDefault();
    if (!input.value.trim()) {
      input.setCustomValidity('Enter a message.');
      input.reportValidity();
      return;
    }
    message.text = input.value.trim();
    message.edited = true;
    dialog.close();
    updateFeed();
    save();
    say('Message updated.');
  };
  dialog.querySelector('#delete-message').onclick = () => manageMessage(message, true);
}

function modal(title, body) {
  dialog.innerHTML = `<div class="dialog-head"><h2 id="modal-title">${escape(title)}</h2>${button('close','Close',icon('close'),'dialog-close')}</div>
    <div class="dialog-body">${body}</div>`;
  if (!dialog.open) dialog.showModal();
  dialog.querySelector('input, textarea, .dialog-body button')?.focus();
  dialog.querySelector('.dialog-body').scrollTop = 0;
}

function choice(action, title, caption, glyph, attributes = '') {
  return `<button type="button" class="choice" data-action="${action}" ${attributes}>${glyph}
    <span><strong>${escape(title)}</strong><small>${escape(caption)}</small></span>${icon('caret')}</button>`;
}

function guide() {
  modal('Explore Northstar', `
    <p class="guide-summary">You're Jamie, the launch coordinator. Try a conversation with your scripted teammates. Everything stays in this browser tab.</p>
    ${choice('launch',state.launched ? 'View the launch' : 'Launch the guide','Watch the team publish Alpine Lakes, then check your DMs.', '🚀')}
    ${choice('jump','Review the artwork','Open the cover thread and leave a reply for Leo.',icon('threads'),'data-message="cover" data-thread="cover"')}
    ${choice('room','Ask Maya for an update','Send “status” in a direct message.',avatar('maya'),'data-room="maya"')}
    ${choice('members','Manage members','Add teammates or a user group to this conversation.',icon('people'))}
    ${choice('apps','Try apps','Connect Skywatch to a channel and post /weather.',icon('apps'))}
    <div class="guide-links"><a href="../storybook/">View Storybook</a><button type="button" class="button" data-action="reset">Reset demo</button></div>`);
}

function roomChoice(id) {
  const recent = state.messages.findLast(m => m.room === id);
  const count = state.unread.filter(mid => find(mid)?.room === id).length;
  return choice('room', name(id) + (count ? ` (${count} new)` : ''), recent?.text || state.channels[id] || 'Start a conversation',
    people[id] ? avatar(id) : icon(kind(id)), `data-room="${id}"`);
}

function messageChoice(m) {
  const parent = m.parent || '';
  return choice('jump', name(m.author) + ' · ' + name(m.room), m.text, avatar(m.author),
    `data-message="${m.id}" data-thread="${parent}"`);
}

function results(title, items, empty) {
  modal(title, items.join('') || `<p>${empty}</p>`);
}

function search(scoped = false) {
  modal(scoped ? 'Search ' + name(state.active) : 'Search Northstar', '<input type="search" aria-label="Search conversations and messages" placeholder="Search channels, people and messages"><div id="results"></div>');
  const input = dialog.querySelector('input');
  function filter() {
    const q = input.value.trim().toLowerCase();
    const rooms = scoped ? [] : [...Object.keys(state.channels), ...directs()].filter(id => name(id).toLowerCase().includes(q));
    const messages = (q || scoped) ? state.messages.filter(m => (!scoped || m.room === state.active) && m.text.toLowerCase().includes(q)).reverse() : [];
    $('#results').innerHTML = rooms.map(roomChoice).join('') + messages.map(messageChoice).join('') || '<p role="status">No matches. Try “cover” or “Maya”.</p>';
  }
  input.addEventListener('input', filter);
  input.addEventListener('keydown', event => {
    if (event.key === 'Enter') $('#results button')?.click();
    if (event.key === 'ArrowDown') $('#results button')?.focus();
  });
  filter();
}

function directoryAction(action, data) {
  return directoryUI({ state, dialog, modal, choice, icon, avatar, escape, name, navigate, save, say, sendCommand })(action, data);
}

function picker(onPick, choices = emojis) {
  modal(choices === emojis ? 'Choose an emoji' : 'Mention someone', `<div class="picker">${choices.map(value =>
    `<button type="button">${value}</button>`).join('')}</div>`);
  dialog.querySelector('.picker').onclick = event => {
    if (!event.target.matches('button')) return;
    dialog.close();
    onPick(event.target.textContent);
  };
}

function insert(input, before, after = '') {
  const start = input.selectionStart;
  const value = input.value.slice(start, input.selectionEnd);
  if (input.value.length + before.length + after.length > input.maxLength) return;
  input.setRangeText(before + value + after, start, input.selectionEnd, 'end');
  input.focus();
  input.setSelectionRange(start + before.length, start + before.length + value.length);
  updateDraft(input);
}
document.addEventListener('submit', event => {
  event.preventDefault();
  if (event.target.matches('.composer')) return send(event.target);
});

document.addEventListener('input', event => {
  if (event.target.matches('.composer-editor')) updateDraft(event.target);
});

function togglePane() {
  if (mobile.matches) drawer = !drawer;
  else paneHidden = !paneHidden;
  layout();
  if (drawer) $('.sidebar button').focus();
  else $('.nav-toggle').focus();
}

document.addEventListener('keydown', event => {
  if (dialog.open || event.isComposing) return;
  if ((event.ctrlKey || event.metaKey) && event.key.toLowerCase() === 'k') {
    event.preventDefault();
    search();
  } else if (event.key === 'Escape') {
    if (drawer) togglePane();
    else if (thread) navigate(state.active, '', thread);
  } else if (event.key === 'Tab' && drawer) {
    const items = [...document.querySelectorAll('.sidebar button')].filter(el => el.getClientRects().length);
    if (event.target === (event.shiftKey ? items[0] : items.at(-1))) {
      event.preventDefault();
      (event.shiftKey ? items.at(-1) : items[0]).focus();
    }
  } else if (event.key === 'Enter' && !event.shiftKey && event.target.matches('.composer-editor')) {
    event.preventDefault();
    send(event.target.form);
  }
});

document.addEventListener('click', event => {
  const target = event.target.closest('[data-action]');
  if (!target) return;
  event.preventDefault();
  const { action, room, member, label } = target.dataset;
  if (directoryAction(action, target.dataset)) return;
  const message = find(target.closest('article')?.dataset.id);
  const input = target.closest('form')?.querySelector('textarea');
  const current = state.active;
  const latest = [...state.messages].reverse();
  const starred = state.stars.includes(current);
  switch (action) {
    case 'guide': guide(); break;
    case 'launch':
      queueLaunch(state);
      navigate(launch);
      schedule();
      break;
    case 'reset':
      modal('Reset this demo?', '<p>This removes messages, drafts, reactions and new channels in this tab.</p><button class="button primary" data-action="confirm-reset">Reset workspace</button>');
      break;
    case 'confirm-reset':
      clearTimeout(pendingTimer);
      collapsed.clear();
      paneHidden = false;
      state = freshWorkspace();
      navigate(launch);
      break;
    case 'theme':
      state.theme = state.theme === 'dark' ? 'light' : 'dark';
      document.documentElement.dataset.theme = state.theme;
      target.title = 'Switch to ' + (state.theme === 'dark' ? 'light' : 'dark') + ' mode';
      target.setAttribute('aria-label', target.title);
      save();
      break;
    case 'sidebar': togglePane(); break;
    case 'home':
      if (mobile.matches) togglePane();
      else navigate(launch);
      break;
    case 'room': navigate(room); break;
    case 'messages': navigate(current); break;
    case 'collapse':
      if (collapsed.has(label)) collapsed.delete(label);
      else collapsed.add(label);
      renderSidebar();
      $(`[data-label="${label}"]`).focus();
      break;
    case 'star':
      if (starred) state.stars = state.stars.filter(id => id !== current);
      else state.stars.push(current);
      renderSidebar();
      $('.channel-header').outerHTML = header();
      dialog.close();
      $('[data-action=star]')?.focus();
      save();
      break;
    case 'thread': navigate(current, message.id); break;
    case 'close-thread': navigate(current, '', thread); break;
    case 'jump': {
      const { message: id, thread: parent } = target.dataset;
      navigate(find(id).room, parent, parent === id ? '' : id);
      break;
    }
    case 'threads':
      results('Threads',latest.filter(m => !m.parent && replies(m.id).length).map(m =>
        choice('jump', name(m.room) + ' · ' + replies(m.id).length + ' replies', m.text, avatar(m.author), `data-message="${m.id}" data-thread="${m.id}"`)), 'No threads yet.');
      break;
    case 'recent': results('Recent conversations', [...new Set(latest.map(m => m.room))].map(roomChoice)); break;
    case 'dms': modal('Direct messages', choice('new-dm', 'New message', 'Choose one or more teammates', icon('compose')) +
      directs().map(roomChoice).join('')); break;
    case 'people': modal('Directories', choice('groups', 'User groups', 'Manage group membership', icon('people')) +
      teammates.map(id => choice('member', name(id), people[id].role, avatar(id), `data-member="${id}"`)).join('')); break;
    case 'profile': case 'member': {
      const id = member || 'me';
      modal(name(id), `<div class="person">${avatar(id)}<strong>${people[id].role}</strong></div>` +
        (id === 'me' ? choice('guide','Demo guide','Try the launch or reset the workspace',icon('help')) :
          choice('room','Send a direct message','Open your conversation',icon('dms'),`data-room="${id}"`)));
      break;
    }
    case 'send':
      results('Drafts',Object.entries(state.drafts).map(([key,text]) => {
        const [kind, id] = key.split(':');
        return kind === 'room' ? choice('room',name(id),text,icon('compose'),`data-room="${id}"`) :
          choice('jump',name(find(id).room),text,icon('threads'),`data-message="${id}" data-thread="${id}"`);
      }), 'Start typing a message and switch conversations to keep a draft here.');
      break;
    case 'files': case 'room-files':
      results('Files',latest.filter(m => m.file && (action === 'files' || m.room === current)).map(m =>
        choice('cover','Alpine Lakes',name(m.room) + ' · ' + name(m.author),`<img class="thumb" src="${cover}" alt="">`)), 'No files in this conversation.');
      break;
    case 'cover': modal('Alpine Lakes',`<img class="full-cover" src="${cover}" alt="Alpine Lakes · A weekend in the high country"><p>Cover artwork by Leo Brooks</p>`); break;
    case 'activity': results('Activity', latest.filter(m => m.incoming || m.id === 'go').map(messageChoice)); break;
    case 'pins': results('Pinned messages',latest.filter(m => m.room === current && m.pinned).map(messageChoice),'Pin a message to keep it here.'); break;
    case 'saved': results('Saved',latest.filter(m => m.saved).map(messageChoice),'Save a message using the bookmark on its toolbar.'); break;
    case 'save': case 'pin': {
      const flag = action === 'save' ? 'saved' : 'pinned';
      message[flag] = !message[flag];
      say(message[flag] ? 'Message ' + flag : 'Message removed from ' + flag);
      updateFeed();
      save();
      break;
    }
    case 'search': search(); break;
    case 'search-room': search(true); break;
    case 'emoji': picker(value => insert(input, value)); break;
    case 'mention': picker(value => insert(input, value + ' '), [...teammates.map(id => '@' + name(id).split(' ')[0]), ...Object.keys(state.groups).map(key => '@' + key)]); break;
    case 'manage-message': manageMessage(message, false); break;
    case 'react': react(message, target.dataset.emoji); break;
    case 'reaction': picker(value => react(message, value)); break;
    case 'format': {
      const bar = input.form.querySelector('.composer-format');
      bar.hidden = !bar.hidden;
      target.setAttribute('aria-pressed', String(!bar.hidden));
      input.focus();
      break;
    }
    case 'bold': case 'italic': case 'strike': case 'code': {
      const token = { bold: '*', italic: '_', strike: '~', code: '\x60' }[action];
      insert(input, token, token);
      break;
    }
    case 'close': dialog.close(); break;
  }
});

mobile.addEventListener('change', () => {
  drawer = false;
  layout();
});
render();
schedule();
