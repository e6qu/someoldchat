export const people = {
  maya: { name: 'Maya Chen', role: 'Product lead', bg: '#f5ca78', skin: '#f6bc97', hair: '#312136', top: '#c53f53', cut: 'bob' },
  leo: { name: 'Leo Brooks', role: 'Designer', bg: '#86cfd1', skin: '#ab6545', hair: '#261b28', top: '#22478a', cut: 'curls' },
  nora: { name: 'Nora Jensen', role: 'Editor', bg: '#f6b6bd', skin: '#ffcbab', hair: '#9b432f', top: '#245953', cut: 'bun' },
  arun: { name: 'Arun Patel', role: 'Engineer', bg: '#b8b2ea', skin: '#cd885b', hair: '#231e2b', top: '#efab3e', cut: 'short' },
  sam: { name: 'Sam Rivera', role: 'Photographer', bg: '#a6e2ce', skin: '#bd7650', hair: '#512938', top: '#078379', cut: 'curls' },
  zoe: { name: 'Zoe Walker', role: 'Cartographer', bg: '#edaed7', skin: '#74412e', hair: '#20182e', top: '#4d56ab', cut: 'bun' },
  me: { name: 'Jamie Park', role: 'You · Launch coordinator', bg: '#83c3ef', skin: '#edb588', hair: '#392838', top: '#704bb0', cut: 'short' },
};

export function portrait(id) {
  const p = people[id];
  const hair = {
    bob: '<path d="M7 39V24C7-2 42-1 42 23v16z"/>',
    curls: '<circle cx="13" cy="17" r="8"/><circle cx="21" cy="11" r="8"/><circle cx="29" cy="11" r="8"/><circle cx="36" cy="17" r="8"/>',
    bun: '<circle cx="30" cy="9" r="9"/><circle cx="24" cy="20" r="16"/>',
    short: '<path d="M10 24Q4 5 25 7l11-3-1 6q9 3 2 17z"/>',
  };
  return `<svg class="portrait" viewBox="0 0 48 48" aria-hidden="true">
    <path fill="${p.bg}" d="M0 0h48v48H0z"/>
    <g fill="${p.hair}">${hair[p.cut]}</g>
    <path fill="${p.top}" d="M3 48Q6 35 24 35t21 13z"/>
    <g fill="${p.skin}"><path d="M19 30v8q5 6 10 0v-8z"/><ellipse cx="24" cy="23" rx="13" ry="14"/>
      <circle cx="11" cy="24" r="3"/><circle cx="37" cy="24" r="3"/></g>
    <path fill="${p.hair}" d="M10 23Q6 6 25 7q16 0 13 16l-7-8q-8 5-18 4z"/>
    <g fill="#30212a"><circle cx="19" cy="24" r="1.4"/><circle cx="29" cy="24" r="1.4"/></g>
    <path d="M21 30q3 3 6 0" fill="none" stroke="#7f392f" stroke-width="1.4" stroke-linecap="round"/>
    ${['me','leo'].includes(id) ? '<g fill="none" stroke="#292233" stroke-width="1.25"><circle cx="18" cy="24" r="4.3"/><circle cx="30" cy="24" r="4.3"/><path d="M22 24h4"/></g>' : ''}
  </svg>`;
}

export const apps = {
  trail: { name: 'Trail Report', command: '/trail', description: 'Post the latest trail conditions.', reply: '🥾 East trail · Open. Follow the blue markers after the bridge. The lake is 3 km ahead.' },
  weather: { name: 'Skywatch', command: '/weather', description: 'Share the forecast for Alpine Lakes.', reply: '☀️ Alpine Lakes · 19°C and clear. Sunset at 8:26 PM. Pack a layer for the evening.' },
};
export const teammates = Object.keys(people).filter(id => id !== 'me');
export const launch = 'project-atlas';
export const channels = {
  [launch]: 'Release planning for our new field guide',
  general: 'News and announcements',
  'design-team': 'Visual design and feedback',
  'field-notes': 'Stories from the trail',
  random: 'The break room',
};

export function directory() {
  const members = {
    [launch]: ['me', 'maya', 'leo', 'nora', 'arun'],
    general: ['me', ...teammates],
    'design-team': ['me', 'leo', 'nora'],
    'field-notes': ['me', 'arun', 'maya', 'zoe'],
    random: ['me', 'leo', 'nora', 'sam'],
  };
  return {
    members, groups: { creative: ['leo', 'sam', 'zoe'], editors: ['maya', 'nora'] },
    groupDMs: {}, dmNames: {}, closed: [], privateRooms: [], installations: { trail: ['field-notes'] },
  };
}

export function participants(state, room) {
  return state.members[room] || state.groupDMs[room] || ['me', room];
}

export function freshWorkspace() {
  const messages = [];
  function post(room, author, ago, text, extras = {}) {
    messages.push({ room, author, text, time: Date.now() - ago * 60000, id: String(messages.length), ...extras });
  }
  post('general', 'maya', 125, 'Welcome to Northstar! We make trail guides for weekend explorers. Our next one is almost ready in #project-atlas. 🏔️');
  post('general', 'nora', 115, 'We just passed 10,000 readers. Thank you to everyone who tested our routes!', { reactions: { '🎉': 4 } });
  post('design-team', 'leo', 95, 'I tried a warmer sunset on the new cover. How does it feel?', { file: true });
  post('design-team', 'nora', 89, 'I love the little boat. It gives the mountains a sense of scale.');
  post('field-notes', 'arun', 84, 'The east trail is open again. Take the second turn after the footbridge for the best view.');
  post('field-notes', 'maya', 80, 'Added that to the route notes. Thanks!', { reactions: { '🙌': 2 } });
  post('random', 'leo', 76, 'Important question. What’s the best snack for a day hike?');
  post('random', 'nora', 72, 'Dark chocolate and almonds. No contest. 🍫');
  post('maya', 'maya', 65, 'Hey Jamie! Send me “status” anytime for a launch update.');
  post('leo', 'leo', 62, 'The cover art is ready in #project-atlas. You can open the image to see the details.');
  post('arun', 'arun', 51, 'The offline maps are ready for a final check. 🗺️');
  post('sam', 'sam', 44, 'Ask me about the new photo shoot on the east trail.');
  post('zoe', 'zoe', 42, 'The map legend is ready if you need it!');
  post('nora', 'nora', 39, 'I left a couple of notes on the new guide. Let me know what you think.');
  post('general', 'maya', 36, 'Morning team! ☀️ We’re on the home stretch for the *Alpine Lakes* guide. How’s the final check going?');
  post('general', 'arun', 32, 'Offline maps and route previews look good on mobile.', { reactions: { '✅': 3 } });
  post(launch, 'leo', 18, 'Here’s the final cover. I went with the sunset version.', {
    id: 'cover', file: true, pinned: true, reactions: { '🔥': 3, '❤️': 2 },
  });
  post(launch, 'nora', 14, 'The new title reads beautifully on my phone.', { parent: 'cover' });
  post(launch, 'leo', 10, 'Great! I’ll keep this crop for the newsletter too.', { parent: 'cover' });
  post(launch, 'nora', 6, 'The copy is proofread and the newsletter is queued. Ready when you are!');
  post(launch, 'maya', 2, '@Jamie, give this a 🚀 or type *ship it* to launch the guide!', { id: 'go', reactions: { '🚀': 2 } });
  return {
    ...directory(), active: launch, channels: { ...channels }, stars: [launch], messages, unread: [], drafts: {},
    pending: [], launched: false, theme: matchMedia('(prefers-color-scheme: dark)').matches ? 'dark' : 'light',
  };
}

// A timeline of fictional events. Absolute due times allow a refresh during the sequence.
export function queueLaunch(state) {
  if (state.launched) return;
  state.launched = true;
  const now = Date.now();
  const updates = [
    { room: launch, author: 'arun', text: 'Publishing the guide now…', time: now + 1100 },
    { room: launch, author: 'maya', announcement: true, text: 'We’re live! 🎉 *Alpine Lakes* is on the home page. Nice work, everyone!', reactions: { '🎉': 4 }, time: now + 3300 },
    { room: 'maya', author: 'maya', text: 'Thanks for running the launch, Jamie! Our first readers are already downloading the map. 🚀', time: now + 5300 },
  ];
  state.pending.push(...updates.filter(m => participants(state, m.room).includes(m.author)));
}

export function respond(state, message) {
  const { room, parent, text } = message;
  if (room === launch && !state.launched && (/\bship it\b/i.test(text) || text.includes('🚀'))) {
    queueLaunch(state);
    return;
  }
  const members = participants(state, room).filter(id => id !== 'me');
  const preferred = parent === 'cover' || room === 'design-team' ? 'leo' : 'maya';
  const author = members.includes(preferred) ? preferred : members[0];
  if (!author) return;
  let reply;
  if (room === 'maya' && /\bstatus\b/i.test(text)) {
    if (!state.launched) reply = 'Design and copy are approved. Say “ship it” in #project-atlas to publish the guide.';
    else if (state.pending.some(m => m.announcement)) {
      reply = 'We’re publishing now. Watch #project-atlas for the announcement!';
    } else reply = 'The guide is live! I’m tracking reader feedback in #field-notes.';
  } else if (parent) {
    reply = parent === 'cover' ? 'Thanks for looking, Jamie! I’ll keep your note with the artwork.' : 'Thanks for following up, Jamie. I’ll keep updates in this thread.';
  } else if (people[room]) {
    reply = 'Hey Jamie! 👋 Got your message. I’ll catch up with you after the team check-in.';
  } else if (room === launch && !state.launched) {
    reply = 'Thanks, Jamie! When you’re ready, type “ship it” here and we’ll go live.';
  } else {
    reply = 'Thanks, Jamie! I’ll share that with the team. 🙌';
  }
  state.pending.push({ room, parent, author, text: reply, time: Date.now() + 1400 });
}
