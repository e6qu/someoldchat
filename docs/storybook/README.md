# SameOldChat Storybook

[Open the design catalog](https://e6qu.github.io/someoldchat/storybook/).
GitHub Pages serves the repository under `/someoldchat/`. Its root points to
`./storybook/`, so the catalog also works when the site is served at a domain root.
The [interactive workspace demo](../demo/README.md) lives alongside it at `./demo/`.

Use the toolbar to change the theme or viewport. The catalog covers the
workspace palette, type, spacing, SVG symbols, buttons, fields, avatars, menus,
message states, composers, dialogs, navigation, huddles, tools and settings.
Use the Controls panel in Buttons and Channel States to vary their examples.

## Run locally

Use the Go version in `go.mod`, Node.js 24.7.0 or a compatible version, npm
and Python 3. From this directory run the following commands.

```sh
npm ci --ignore-scripts
./node_modules/.bin/playwright install chromium
npm run dev
```

Open [local Storybook](http://localhost:6006/). Run `npm run capture` after
editing Go templates or styles. Storybook watches the story modules.

## How examples are made

The capture test starts a new loopback-only server on port 18286 with an
in-memory store, synthetic people and messages, and simulated media devices.
Playwright renders the actual Go templates and collects their HTML, shared
styles, icon sprite and theme variables. It removes scripts, request
destinations, session data and hidden form fields. The build rejects known
fixture credentials in the export. Generated files stay out of version control.

The previews support local editing, keyboard focus, tabs and disclosures.
Sending messages, changing an account and making calls require a real workspace.
The [browser qualification suite](../../tests/browser/README.md) tests those journeys.

To add a view, register its fixture path in `capture.spec.js`, then use
`screen` or `part` in the relevant file under `stories/`. A missing selector fails
the published-site test. Register any new story group in `.storybook/main.js`
and `smoke.spec.js`. Keep credentials and production exports out of fixtures.

## Build and deployment

```sh
npm run build
npm test
```

The test serves `dist/pages/` from the repository root on port 18287. It checks
the project redirect, the Storybook manager, every preview, phone widths, the
theme switch and keyboard navigation. It also checks the demo's scripted launch,
reset, offline messaging, group DMs, membership, app access, editing, search,
drafts and phone navigation. The chat server
has stopped by this point.

[The Storybook workflow](../../.github/workflows/storybook.yml) runs the build
and tests on pull requests. A push to `main` publishes the tested
`dist/pages/someoldchat/` directory through the `github-pages` environment.
To republish, run the Storybook workflow from `main` in GitHub Actions.
Only the deploy job has Pages write and OIDC permissions. No deployment token
or additional branch is needed.
