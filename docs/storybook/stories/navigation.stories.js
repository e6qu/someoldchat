import { fragment, part } from './workspace';

export default { title: 'Navigation' };

export const SearchAndHistory = part('.topbar');
export const WorkspaceRail = part('.rail');
export const Sidebar = part('#workspace-sidebar');
export const DirectMessages = part('#workspace-sidebar', 'direct');
export const ChannelHeader = part('.channel-header');
export const ChannelStates = {
  args: { mentions: 3, muted: true },
  argTypes: { mentions: { control: { type: 'range', min: 0, max: 99 } } },
  render: ({ mentions, muted }) => {
    const pane = document.createElement('template');
    pane.innerHTML = fragment('#workspace-sidebar');
    const links = pane.content.querySelectorAll('.side-row a.side-link:not([aria-current])');
    if (mentions > 0) {
      links[0].classList.add('is-unread');
      const badge = document.createElement('span');
      badge.className = 'badge';
      badge.textContent = mentions;
      links[0].append(badge);
    }
    links[1].classList.toggle('is-muted', muted);
    links[2].querySelector('.side-text').textContent = 'product-reviews-and-support-with-an-extra-long-name';
    return pane.innerHTML;
  },
};
