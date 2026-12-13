export default {
  framework: '@storybook/html-vite',
  stories: ['foundations', 'controls', 'navigation', 'conversation', 'dialogs', 'workspace', 'tools', 'settings']
    .map(name => '../stories/' + name + '.stories.js'),
  core: { disableTelemetry: true },
  async viteFinal(config) {
    // All manager and preview assets must travel with the project Pages site.
    return { ...config, base: './' };
  },
};
