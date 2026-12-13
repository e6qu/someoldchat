import { readFile, writeFile } from 'node:fs/promises';
import { build } from 'vite';

// Use only the shared styles and symbols. The interactive demo has its own
// fictional conversations and needs neither Storybook nor an app server.
const { pages, styles, sprite } = JSON.parse(await readFile('generated/catalog.json', 'utf8'));
await writeFile('generated/workspace.css', pages.channel.ids.map(id => styles[id]).join('\n'));
await build({
  root: '../demo',
  base: './',
  plugins: [{
    name: 'workspace-symbols',
    transformIndexHtml: html => html.replace('<!-- workspace symbols -->', () => sprite),
  }],
  build: { outDir: '../../dist/pages/someoldchat/demo', emptyOutDir: true },
});
