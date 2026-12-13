import { people, teammates, apps, participants, launch } from './team.js';

const channelName = /^[a-z][a-z0-9-]{0,59}$/;
const validKey = id => channelName.test(id) && !(id in people) && !(id in apps);
const dmKey = ids => 'dm_' + ids.filter(id => id !== 'me').sort().join('_');

export function validDirectory(state) {
  const validTeam = ids => Array.isArray(ids) && ids.every(id => Object.hasOwn(people, id)) && new Set(ids).size === ids.length;
  const room = id => Object.hasOwn(state.channels, id);
  return Object.keys(state.channels).every(id => validKey(id) && validTeam(state.members[id]) && state.members[id].includes('me')) &&
    Object.entries(state.groups).every(([key, ids]) => validKey(key) && validTeam(ids)) &&
    Object.entries(state.groupDMs).every(([key, ids]) => validTeam(ids) && ids.includes('me') && ids.length > 2 && key === dmKey(ids)) &&
    Object.entries(state.dmNames).every(([id, title]) => Object.hasOwn(state.groupDMs, id) && typeof title === 'string' && title.length <= 80) &&
    state.closed.every(id => teammates.includes(id) || Object.hasOwn(state.groupDMs, id)) &&
    state.privateRooms.every(room) && Object.entries(state.installations).every(([id, rooms]) => Object.hasOwn(apps, id) && rooms.every(room));
}

// Everything is local. The picker edits a copy and commits only on submit.
export function directoryUI({ state, dialog, modal, choice, icon, avatar, escape, name, navigate, save, say, sendCommand }) {
  const current = state.active;
  const channel = Object.hasOwn(state.channels, current);
  const roster = participants(state, current);
  const row = (action, title, caption, glyph = 'people', extra = '') => choice(action, title, caption, icon(glyph), extra);
  const submit = label => `<button type="submit" class="button primary">${label}</button>`;

  function pick(title, ids, selected, label, onSave, { before = '', after = '', optional = false, groups = true } = {}) {
    const shortcuts = groups ? Object.entries(state.groups).filter(([, team]) => team.some(id => ids.includes(id))) : [];
    modal(title, `<form id="select-people">
      ${before}
      <input type="search" aria-label="Find people" placeholder="Find people${shortcuts.length ? ' or @groups' : ''}" autocomplete="off">
      <div class="roster">
        ${shortcuts.map(([key]) => `<button type="button" class="group-pick" data-team="${key}">${icon('people')} Select @${key}</button>`).join('')}
        ${ids.map(id => `<label><input type="checkbox" name="person" value="${id}" ${selected.includes(id) ? 'checked' : ''}>
          ${avatar(id)}<span>${name(id)}<small>${people[id].role}</small></span></label>`).join('')}
      </div>
      <p class="no-matches" hidden>No matches. Try a different name.</p>
      ${after}
      <div class="roster-actions"><span role="status"></span>${submit(label)}</div>
    </form>`);
    const form = dialog.querySelector('form');
    const query = form.querySelector('[type=search]');
    const chosen = () => new FormData(form).getAll('person');
    function update() {
      const term = query.value.trim().toLowerCase();
      const items = [...form.querySelectorAll('.roster > *')];
      for (const item of items) item.hidden = !item.textContent.toLowerCase().includes(term);
      form.querySelector('.no-matches').hidden = items.some(item => !item.hidden);
      const n = chosen().length;
      form.querySelector('[role=status]').textContent = n + ' selected';
      form.querySelector('[type=submit]').disabled = !optional && !n;
    }
    form.oninput = update;
    form.onclick = event => {
      const key = event.target.closest('[data-team]')?.dataset.team;
      if (!key) return;
      for (const box of form.querySelectorAll('[name=person]')) {
        if (state.groups[key].includes(box.value)) box.checked = true;
      }
      query.value = '';
      update();
    };
    form.onsubmit = event => {
      event.preventDefault();
      onSave(chosen(), form);
    };
    update();
  }

  function detail() {
    const starred = state.stars.includes(current);
    const description = channel ? state.channels[current] : people[current]?.role || 'Group direct message';
    modal(name(current), `<p>${state.privateRooms.includes(current) ? 'Private channel · ' : ''}${escape(description)}</p>` +
      row('members', 'Members (' + roster.length + ')', 'View members and add people') +
      (channel ? row('integrations', 'Agents & apps', 'Manage apps in this channel', 'apps') :
        row('close-dm', 'Close conversation', 'Hide from the sidebar. Reopen from DMs.', 'close')) +
      (state.groupDMs[current] ? row('rename-dm', 'Name group DM', 'Choose a name for this conversation.', 'compose') +
        row('convert-dm', 'Change to a private channel', 'Keep members and conversation history.', 'lock') : '') +
      row('star', starred ? 'Remove from starred' : 'Star conversation', 'Organize your sidebar', 'star'));
  }

  function members() {
    const available = teammates.filter(id => !roster.includes(id));
    const add = available.length ? row('add-people', 'Add people', channel ? 'Select teammates or user groups' : 'Start a new group DM', 'plus') :
      '<p>Everyone in Northstar is here.</p>';
    modal('Members (' + roster.length + ')', add + roster.map(id =>
      `<div class="roster-row">${choice('member', name(id), people[id].role, avatar(id), `data-member="${id}"`)}
        ${channel && current !== 'general' && id !== 'me' ? `<button class="button" data-action="remove-person" data-member="${id}" aria-label="Remove ${name(id)}">Remove</button>` : ''}</div>`
    ).join('') + (current === 'general' ? '<p>Everyone belongs to #general.</p>' : ''));
  }

  function addPeople() {
    if (!channel) return direct(true);
    pick('Add people to ' + name(current), teammates.filter(id => !roster.includes(id)), [], 'Add', ids => {
      roster.push(...ids);
      navigate(current);
      say('Added ' + ids.map(name).join(', ') + ' to ' + name(current));
      members();
    });
  }

  function removePerson(id) {
    if (!channel || current === 'general' || id === 'me' || !roster.includes(id)) return;
    modal('Remove ' + name(id) + '?', `<p>They’ll lose access to ${name(current)}. Previous messages stay here.</p>
      <button class="button primary" id="remove-confirm">Remove from channel</button>`);
    dialog.querySelector('#remove-confirm').onclick = () => {
      state.members[current] = roster.filter(person => person !== id);
      state.pending = state.pending.filter(m => m.room !== current || m.author !== id);
      navigate(current);
      say(name(id) + ' removed from ' + name(current));
    };
  }

  function createChannel() {
    pick('Create a channel', teammates, [], 'Create channel', (ids, form) => {
      const input = form.elements.channel;
      const id = input.value;
      if (!validKey(id) || id in state.channels) {
        input.setCustomValidity(!channelName.test(id) ? 'Start with a letter. Use lowercase letters, numbers and hyphens.' : 'That name is taken. Please choose another one.');
        input.reportValidity();
        return;
      }
      state.channels[id] = form.elements.purpose.value.trim() || 'Created in your demo workspace';
      state.members[id] = ['me', ...ids];
      if (form.elements.private.checked) state.privateRooms.push(id);
      navigate(id);
      document.querySelector('.composer textarea').focus();
    }, { optional: true, before: `<label>Channel name<input name="channel" id="channel-name" placeholder="weekend-plans" required type="text" maxlength="60"></label>
      <label>Description (optional)<input name="purpose" maxlength="140" type="text"></label>
      <label class="picker-option"><input name="private" type="checkbox"> Make private</label>
      <strong>Add people (optional)</strong>` });
    dialog.querySelector('#channel-name').oninput = event => event.target.setCustomValidity('');
  }

  function direct(expand = false) {
    const original = expand ? roster : ['me'];
    pick(expand ? 'Add people to a DM' : 'New message', teammates.filter(id => !original.includes(id)), [],
      expand ? 'Review' : 'Start conversation', (ids, form) => {
        const team = [...original, ...ids];
        const id = team.length === 2 ? ids[0] : dmKey(team);
        const exists = !!state.groupDMs[id];
        const copy = expand && !exists && form.elements.history.checked;
        function open() {
          if (team.length > 2 && !exists) state.groupDMs[id] = team;
          if (copy) {
            const parents = new Map();
            for (const m of state.messages.filter(m => m.room === current)) {
              const next = String(state.messages.length);
              parents.set(m.id, next);
              state.messages.push({ id: next, author: m.author, text: m.text, time: m.time, room: id, parent: parents.get(m.parent) });
            }
          }
          navigate(id);
          document.querySelector('.composer textarea').focus();
        }
        if (!expand) return open();
        modal('Review group DM', `<p>${team.map(name).join(', ')}</p><p>${exists ? 'Open the existing group DM. No messages will be copied.' :
          copy ? 'Everyone will see a copy of the message history.' : 'Start without sharing prior messages.'} The original DM stays unchanged.</p>
          <button type="button" class="button primary" id="dm-confirm">${exists ? 'Open group DM' : 'Create group DM'}</button>`);
        dialog.querySelector('#dm-confirm').onclick = open;
      }, { before: expand ? `<p>Already here · ${original.map(name).join(', ')}</p>` : '',
        after: expand ? '<label class="picker-option"><input name="history" type="checkbox"> Include message history</label>' : '' });
  }

  function changeDM(convert) {
    if (!state.groupDMs[current]) return;
    modal(convert ? 'Change to a private channel' : 'Name group DM', `<form id="dm-settings">
      ${convert ? '<p>People added to the channel later will also see earlier messages.</p>' : ''}
      <label>${convert ? 'Private channel name' : 'Group DM name'}<input name="title" type="text" required
        maxlength="${convert ? 60 : 80}" value="${convert ? '' : escape(state.dmNames[current] || '')}"></label>
      ${submit(convert ? 'Change to private' : 'Save name')}
    </form>`);
    const form = dialog.querySelector('form');
    const input = form.elements.title;
    input.oninput = () => input.setCustomValidity('');
    form.onsubmit = event => {
      event.preventDefault();
      const title = input.value.trim();
      if (!title || (convert && (!validKey(title) || title in state.channels))) {
        input.setCustomValidity(convert ? 'Choose a unique channel name with lowercase letters, digits and hyphens.' : 'Enter a name.');
        input.reportValidity();
        return;
      }
      if (!convert) {
        state.dmNames[current] = title;
        navigate(current);
        return;
      }
      state.channels[title] = 'Converted from a group direct message';
      state.members[title] = roster;
      state.privateRooms.push(title);
      for (const m of [...state.messages, ...state.pending]) if (m.room === current) m.room = title;
      if (state.drafts['room:' + current]) state.drafts['room:' + title] = state.drafts['room:' + current];
      delete state.drafts['room:' + current];
      state.stars = state.stars.map(id => id === current ? title : id);
      delete state.groupDMs[current];
      delete state.dmNames[current];
      navigate(title);
    };
  }

  function groups() {
    modal('User groups', row('new-group', 'Create user group', 'Choose a handle and add people', 'plus') +
      Object.entries(state.groups).map(([key, ids]) =>
        row('edit-group', '@' + key, ids.map(name).join(', '), 'people', `data-group="${key}"`)).join(''));
  }

  function editGroup(key) {
    pick(key ? 'Edit @' + key : 'Create user group', Object.keys(people), state.groups[key] || [], 'Save group', (ids, form) => {
      const input = form.elements.handle;
      const handle = key || input.value.replace(/^@/, '');
      if (!key && (!validKey(handle) || handle in state.groups)) {
        input.setCustomValidity('Choose a unique handle using lowercase letters, digits and hyphens.');
        input.reportValidity();
        return;
      }
      state.groups[handle] = ids;
      save();
      groups();
    }, { groups: false, before: key ? '<p>Editing this group keeps existing channel memberships unchanged.</p>' :
      '<label>Group handle<input name="handle" type="text" required maxlength="60" placeholder="writers"></label>' });
    if (!key) dialog.querySelector('[name=handle]').oninput = event => event.target.setCustomValidity('');
  }

  function appList(inChannel) {
    modal(inChannel ? 'Agents & apps · ' + name(current) : 'Apps',
      '<p>These demo apps run locally and use sample data.</p>' +
      Object.entries(apps).map(([id, app]) => {
        const rooms = state.installations[id];
        const status = !rooms ? 'Available' : rooms.includes(current) ? 'In this channel' : 'Installed';
        return row('app', app.name + ' · ' + status, app.command + ' · ' + app.description, 'apps', `data-app="${id}"`);
      }).join(''));
  }

  function appHome(id) {
    const app = apps[id];
    const rooms = state.installations[id];
    const action = (key, title, note, glyph = 'apps') => row(key, title, note, glyph, `data-app="${id}"`);
    let controls = '';
    if (!rooms) controls = action('install', 'Install ' + app.name, 'Enable this demo app in Northstar.', 'plus');
    else {
      if (channel) {
        controls += rooms.includes(current) ?
          action('run', 'Post ' + app.command, 'Share the update in ' + name(current), 'send') +
          action('detach', 'Remove from channel', 'Keep the app installed in Northstar.') :
          action('attach', 'Add to ' + name(current), 'Allow the app to post in this channel.', 'plus');
      }
      controls += rooms.map(room => row('room', name(room), 'Open channel', 'hash', `data-room="${room}"`)).join('');
      controls += action('uninstall', 'Uninstall app', 'Remove from all channels.');
    }
    modal(app.name, `<p>${app.description} Use <strong>${app.command}</strong> in a connected channel.</p>` + controls);
  }

  return function handle(action, { member, group, app }) {
    switch (action) {
      case 'create': createChannel(); break;
      case 'details': detail(); break;
      case 'members': members(); break;
      case 'add-people': addPeople(); break;
      case 'remove-person': removePerson(member); break;
      case 'new-dm': direct(); break;
      case 'rename-dm': changeDM(false); break;
      case 'convert-dm': changeDM(true); break;
      case 'close-dm':
        if (channel) return true;
        state.closed.push(current);
        state.stars = state.stars.filter(id => id !== current);
        navigate(launch);
        break;
      case 'groups': groups(); break;
      case 'new-group': editGroup(); break;
      case 'edit-group': editGroup(group); break;
      case 'apps': case 'integrations': appList(action === 'integrations'); break;
      case 'app': appHome(app); break;
      case 'install': state.installations[app] = []; save(); appHome(app); break;
      case 'attach': case 'detach':
        if (!channel || !state.installations[app]) return true;
        state.installations[app] = state.installations[app].filter(room => room !== current);
        if (action === 'attach') state.installations[app].push(current);
        save();
        appHome(app);
        break;
      case 'run': dialog.close(); sendCommand(app); break;
      case 'uninstall':
        modal('Uninstall ' + apps[app].name + '?', '<p>Existing posts will stay in the workspace.</p><button class="button primary" id="uninstall-confirm">Uninstall</button>');
        dialog.querySelector('#uninstall-confirm').onclick = () => {
          delete state.installations[app];
          save();
          appList(false);
        };
        break;
      default: return false;
    }
    return true;
  };
}
