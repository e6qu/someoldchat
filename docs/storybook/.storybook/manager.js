import { addons } from 'storybook/manager-api';
import { create } from 'storybook/theming/create';

addons.setConfig({
  theme: create({
    base: 'light',
    brandTitle: 'SameOldChat',
    brandUrl: './',
    brandTarget: '_self',
    colorPrimary: '#611f69',
    colorSecondary: '#611f69',
    barSelectedColor: '#611f69',
    appBg: '#f7f5f8',
  }),
  layout: { showPanel: false, navSize: 248 },
});
