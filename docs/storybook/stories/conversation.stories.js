import { fragment, overlays, part } from './workspace';

export default { title: 'Conversation' };

export const Welcome = part('.channel-start');
export const Timeline = part('#timeline');
export const Compact = { ...part('#timeline'), parameters: { compact: true } };
export const Message = part('#timeline .message:has(.reactions)');
export const GroupedMessages = part('#timeline .message:not(.system-message)');
export const SystemMessages = part('#timeline .system-message');
export const Reactions = part('#timeline .reactions');
export const ReplySummary = part('#timeline .thread-summary');
export const Thread = part('.thread', 'thread');
export const Composer = part('.channel-composer-wrap');
export const ReplyComposer = part('.thread-composer-wrap', 'thread');
export const Formatting = part('.channel-composer-wrap .composer-format');
export const Highlights = {
  render: () => ['mentions-me', 'is-pinned', 'is-arrival'].map((state, index) => {
    const row = document.createElement('template');
    row.innerHTML = fragment('#timeline .message:has(.reactions)');
    const message = row.content.firstElementChild;
    message.classList.add(state);
    message.querySelector('.message-text').textContent = ['A message mentioning you', 'A pinned message', 'A search result you jumped to'][index];
    message.querySelectorAll('form,.message-actions,.thread-summary,.reactions,.message-editor').forEach(el => el.remove());
    message.removeAttribute('id');
    return message.outerHTML;
  }).join(''),
};
export const Huddle = { render: () => overlays.huddle };
export const MessageActions = part('#timeline .message:has(.reactions) .message-actions');
