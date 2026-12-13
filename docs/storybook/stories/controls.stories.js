import { board, fragment, icon } from './workspace';

export default { title: 'Controls', parameters: { page: 'files' } };

export const Buttons = {
  args: { disabled: false, showIcons: true },
  render: ({ disabled, showIcons }) => board('Buttons', `
    <div class="soc-row"><button class="v-btn primary" ${disabled ? 'disabled' : ''}>Save changes</button><button class="v-btn">Cancel</button><button class="v-btn quiet">Skip</button><button class="v-btn danger">Remove</button></div>
    <div class="soc-row" ${showIcons ? '' : 'hidden'}><button class="v-btn primary">${icon('compose')} New message</button><button class="v-btn" disabled>Send</button>
    ${['search','star','pin','kebab','close'].map(name => `<button class="v-icon" aria-label="${name}">${icon(name)}</button>`).join('')}</div>`),
};

export const Fields = {
  render: () => board('Fields and selection', `
    ${fragment('.v-search', 'files')}
    <div class="soc-row"><label class="v-field">Channel name<input placeholder="project-launch"></label>
    <label class="v-field">Visibility<select><option>Public</option><option>Private</option></select></label></div>
    <label class="v-field">Description<textarea rows="3" placeholder="What’s this channel for?"></textarea></label>
    <div class="soc-row"><label><input type="checkbox" checked> Include replies</label>
    <label><input type="radio" name="scope" checked> All channels</label><label><input type="radio" name="scope"> Current channel</label></div>`),
};

export const Filters = {
  render: () => board('Filters and counts', `${fragment('.v-tabs', 'files')}
    <div class="soc-row"><button class="v-chip" aria-pressed="true">All types</button><button class="v-chip" aria-pressed="false">Documents</button>
    <span class="v-badge">You</span><span class="v-count">12</span><span class="badge">3</span></div>`),
};

export const Feedback = {
  render: () => board('Feedback', `<p class="notice" role="status">Your changes were saved.</p>
    <label class="v-field">Channel name<input value="general" aria-invalid="true" aria-describedby="reason"></label>
    <p id="reason" class="form-error">That name is already in use. Try a different name.</p>${fragment('.v-empty', 'files')}`),
};

export const AvatarsAndPresence = {
  parameters: { page: 'channel' },
  render: () => board('Avatars and presence', `
    <div class="soc-row">${Array.from('SAMJRL', (initial, i) => `<span class="avatar" data-avatar="${i}" data-initial="${initial}"></span>`).join('')}</div>
    <div class="soc-row soc-band"><span class="self-avatar" data-avatar="0" data-initial="A"><span class="presence-dot"></span></span> Active
      <span class="self-avatar" data-avatar="3" data-initial="B"><span class="presence-dot away"></span></span> Away</div>
    ${fragment('.facepile')}`),
};
