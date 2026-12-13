import { board, fragment, icon, icons, tokens } from './workspace';

export default { title: 'Foundations' };

export const Overview = {
  render: () => board('SameOldChat', `
    <p>Explore the parts of a workspace, from a single icon to a conversation with replies. Choose light or dark in the toolbar and resize the preview to see how each view adapts.</p>
    <div class="soc-row soc-band">${['home','dms','activity','files','todos','threads','compose','search'].map(icon).join('')}</div>
    <h2>Inside a conversation</h2>
    ${fragment('#timeline .message:has(.reactions)')}
    ${fragment('.channel-composer-wrap')}
    <h2>About the previews</h2>
    <p>These examples use the app’s HTML and styles with sample data. Try editing the composer, focusing a control or opening a menu. Links and account actions stay in this preview. Nothing is sent or saved.</p>`),
};

export const Colors = {
  render: () => board('Colors', `
    <p>Each swatch uses the workspace variable shown below it. Change the theme to inspect its other value.</p>
    <div class="soc-grid">${tokens.filter(key => key !== '--shadow').map(key => `
      <figure><div class="soc-swatch" style="background:var(${key})"></div><figcaption>${key}<br><span data-color="${key}"></span></figcaption></figure>`).join('')}</div>`),
  play: ({ canvasElement }) => {
    const style = getComputedStyle(document.documentElement);
    for (const el of canvasElement.querySelectorAll('[data-color]')) el.textContent = style.getPropertyValue(el.dataset.color);
  },
};

export const Typography = {
  render: () => board('Typography', `
    <div class="soc-demo channel-start"><div><h2>Welcome to #design-team!</h2><p>The beginning of the channel</p></div></div>
    <div class="soc-demo"><h3 class="channel-title">Channel heading</h3></div>
    <div class="soc-demo">${fragment('#timeline .message:has(.reactions) .message-head')}<p class="message-text">A message with <strong>bold</strong>, <em>italics</em>, a <a href="#">link</a> and <code>inline code</code>.</p>
    <div class="message-text"><blockquote>Quoted conversation</blockquote><pre>make check</pre></div></div>
    <div class="soc-demo"><span class="time">Timestamp and metadata · 10:24 AM</span></div>`),
};

export const Spacing = {
  render: () => board('Spacing', `
    <p>Measurements in CSS pixels at the default workspace zoom.</p>
    ${[[4,'Small gap'],[8,'Row inset'],[12,'Section gap'],[16,'Sidebar avatar'],[28,'Conversation row'],[36,'Message avatar'],[40,'Desktop top bar'],[76,'Desktop rail'],[270,'Desktop sidebar']].map(([size,label]) =>
      `<div class="soc-row"><span class="soc-rule" style="width:${size}px"></span>${size} · ${label}</div>`).join('')}
    <h2>Surfaces</h2><div class="soc-row">${[4,6,8,12].map(radius => `<div style="background:var(--panel-strong);padding:20px;box-shadow:var(--shadow);border-radius:${radius}px">${radius} px</div>`).join('')}</div>`),
};

export const Icons = {
  render: () => board('Icons', `<p>${icons.length} workspace symbols. Each follows the foreground color of its control.</p>
    <div class="soc-grid soc-icons">${icons.map(name => `<figure>${icon(name)}<figcaption>${name}</figcaption></figure>`).join('')}</div>`),
};
