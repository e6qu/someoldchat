# Browser demo

[Open Northstar](https://e6qu.github.io/someoldchat/demo/) as Jamie, a launch
coordinator at a fictional publisher. Open **Demo guide** for shortcuts.

1. Ask Maya Chen for `status` in a direct message.
2. Open the two replies under Leo's cover in `#project-atlas` and leave a note.
3. React to Maya's message with 🚀 or send `ship it` in the channel.
   Watch Arun publish the guide, then check your DMs for Maya's follow-up.

Try creating a channel, saving a message, switching themes or searching with
Ctrl+K or ⌘K. Choose **Demo guide → Reset demo → Reset workspace** to start over.

The demo runs entirely in the browser after the static assets load. Replies
are scripted. Messages and drafts stay in the tab's session storage and survive
a refresh, including queued replies. After 24 hours of inactivity the next load
starts fresh. If storage is unavailable, changes last until the next reload.
The demo has no accounts, real message delivery, uploads or calls.

## People and apps

- Open the channel name, then **Members → Add people**. Select `@creative`
  to add Sam and Zoe to `#project-atlas`. Remove one of them to see how
  channel membership differs from a user group. Everyone belongs to `#general`.
- Choose **Directories → User groups** to create a handle or update a roster.
  On phones, open the sidebar first.
- From **DMs → New message**, choose several people. To expand an existing DM,
  open its member list and review whether to include a copy of the message
  history. Name the new group, hide and reopen it, or convert it to a private
  channel from the conversation title.
- Open **Agents & apps** from a channel. Install Skywatch, add it to the
  channel and send `/weather`. Trail Report starts in `#field-notes` and
  responds to `/trail`. Try removing channel access and then uninstalling.
  Both apps use fictional data. No OAuth, location lookup or external call occurs.

The [journey comparison](../../specs/journeys/comparison.md) identifies which
behaviors are available in the server and in this single-user demo.

## Local preview

Follow the [Storybook prerequisites](../storybook/README.md#run-locally).
From `docs/storybook/` run the following commands.

```sh
npm ci --ignore-scripts
./node_modules/.bin/playwright install chromium
npm run build
npm test
python3 -m http.server 18287 --bind 127.0.0.1 --directory ../../dist/pages
```

Open [the local demo](http://127.0.0.1:18287/someoldchat/demo/).
The [Pages build](../storybook/README.md#build-and-deployment) captures the
workspace styles and icon sprite once for both sites. For changes confined
to this demo, run `node build-demo.js` from `docs/storybook/` after the first
build and refresh the page. Reset the demo to pick up new sample messages.
