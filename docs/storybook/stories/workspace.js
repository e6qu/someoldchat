import catalog from '../generated/catalog.json';

export const { tokens, overlays } = catalog;
export const icons = Array.from(catalog.sprite.matchAll(/<symbol id="i-([^"]+)"/g), match => match[1]);
export const icon = name => `<svg class="icon" aria-hidden="true"><use href="#i-${name}"></use></svg>`;

export function board(title, body) {
  return `<main class="soc-board"><h1>${title}</h1>${body}</main>`;
}

// Reuse the server's markup. A missing selector must break the published-site check.
export function fragment(selector, page = 'channel') {
  const template = document.createElement('template');
  template.innerHTML = catalog.pages[page].html;
  const nodes = template.content.querySelectorAll(selector);
  if (!nodes.length) throw new Error(`Missing ${selector} on ${page}`);
  return [...nodes].map(node => node.outerHTML).join('');
}
export const part = (selector, page = 'channel') => ({
  parameters: { page },
  render: () => fragment(selector, page),
});
export const screen = page => ({
  parameters: { page, fullPage: true },
  render: () => catalog.pages[page].html,
});

function selectTab(tab) {
  const list = tab.closest('[role=tablist]');
  for (const other of list.querySelectorAll('[role=tab]')) {
    const active = tab === other;
    other.setAttribute('aria-selected', String(active));
    other.tabIndex = active ? 0 : -1;
    const panel = document.getElementById(other.getAttribute('aria-controls'));
    if (panel) panel.hidden = !active;
  }
  tab.focus();
}

export function mount(markup, theme, { page = 'channel', fullPage, compact }) {
  const html = document.documentElement;
  html.classList.add('js');
  html.dataset.theme = theme;
  html.setAttribute('data-theme-explicit', '');
  if (compact) html.dataset.prefMessageTheme = 'compact';
  else delete html.dataset.prefMessageTheme;
  const sample = document.createElement('div');
  sample.className = 'soc-sample';
  const css = catalog.pages[page].ids.map(id => catalog.styles[id]).join('\n');
  sample.innerHTML = `<style>${css}</style>${catalog.sprite}` +
    (fullPage ? markup : `<div class="shell soc-isolated">${markup}</div>`);
  // The catalog is local and disposable. Allow native editing, disclosure, tabs
  // and focus, but never submit or follow a workspace action from the preview.
  sample.addEventListener('submit', event => event.preventDefault());
  sample.addEventListener('click', event => {
    if (event.target.closest('a')) event.preventDefault();
    const chip = event.target.closest('button.v-chip[aria-pressed]');
    if (chip) chip.setAttribute('aria-pressed', String(chip.getAttribute('aria-pressed') !== 'true'));
    const tab = event.target.closest('.preferences-tabs [role=tab],.conversation-details [role=tab]');
    if (tab) selectTab(tab);
    const toggle = event.target.closest('.section-toggle');
    if (toggle) {
      const list = toggle.closest('.side-section').querySelector('.side-section-list');
      list.hidden = !list.hidden;
      toggle.setAttribute('aria-expanded', String(!list.hidden));
    }
    const nav = event.target.closest('#nav-toggle,#nav-scrim');
    if (nav) {
      const pane = sample.querySelector('.sidebar');
      if (!pane) return;
      const mobile = matchMedia('(max-width:800px)').matches;
      if (mobile) {
        pane.classList.toggle('is-open');
        pane.toggleAttribute('inert', !pane.classList.contains('is-open'));
        sample.querySelector('#nav-scrim').classList.toggle('is-open');
      } else {
        pane.hidden = !pane.hidden;
        pane.parentElement.classList.toggle('without-pane', pane.hidden);
      }
      sample.querySelector('#nav-toggle').setAttribute('aria-expanded', String(mobile ? pane.classList.contains('is-open') : !pane.hidden));
    }
  });
  sample.addEventListener('keydown', event => {
    if (!event.target.matches('.preferences-tabs [role=tab],.conversation-details [role=tab]')) return;
    const tabs = [...event.target.closest('[role=tablist]').querySelectorAll('[role=tab]')];
    const index = tabs.indexOf(event.target);
    const next = { ArrowRight: index + 1, ArrowDown: index + 1, ArrowLeft: index - 1, ArrowUp: index - 1, Home: 0, End: tabs.length - 1 }[event.key];
    if (next === undefined) return;
    event.preventDefault();
    selectTab(tabs[(next + tabs.length) % tabs.length]);
  });
  if (fullPage && matchMedia('(max-width:800px)').matches) {
    sample.querySelector('#nav-toggle')?.setAttribute('aria-expanded', 'false');
    sample.querySelector('.sidebar')?.setAttribute('inert', '');
  }
  if (!fullPage) sample.querySelector('.sidebar')?.removeAttribute('inert');
  return sample;
}
