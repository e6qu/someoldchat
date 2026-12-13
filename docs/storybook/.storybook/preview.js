import { mount } from '../stories/workspace.js';
import './preview.css';

export default {
  parameters: {
    layout: 'fullscreen',
  },
  globalTypes: {
    theme: {
      description: 'Workspace color scheme',
      toolbar: { title: 'Theme', icon: 'paintbrush', items: ['light', 'dark'], dynamicTitle: true },
    },
  },
  initialGlobals: { theme: 'light' },
  decorators: [(story, context) => mount(story(), context.globals.theme, context.parameters)],
};
