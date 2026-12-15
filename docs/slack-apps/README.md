# Test a Slack app against SameOldChat

This walkthrough runs [Relay](relay.mjs), a small Node 24.7+ app, against a
local server. It needs no npm packages, Slack account, tunnel or public endpoint.
The static browser demo cannot run external integrations.

## Install Relay

1. Start a disposable workspace from the repository root. This command binds
   to loopback and uses an in-memory store. Restarting it clears installations.

   ```sh
   go run ./cmd/server -addr 127.0.0.1:8080 -chat-mode local -store memory \
     -blob-dir .cache/dev-blobs -api-token xoxb-dev -session-token dev-session
   ```

2. Open [the local server](http://127.0.0.1:8080/). In the browser's storage
   inspector, add a cookie named `sameoldchat_session` with value `dev-session`
   and path `/` on `127.0.0.1`. Use these development credentials only on
   loopback. On a configured server, sign in with your own account instead.
3. Open [Developer apps](http://127.0.0.1:8080/app/developer/apps), replace
   **App manifest (JSON)** with [manifest.json](manifest.json) and select
   **Create app**. Save the client credentials if you plan to exercise external
   OAuth or signed requests. Relay doesn't need them.
4. Choose **Install to Workspace**, review the four bot scopes, select a
   channel you belong to and choose **Allow**. The webhook binds to that
   channel and the bot joins it. Copy the bot token and webhook URL now.
5. Return to app settings. Under **App-Level Tokens**, generate a token with
   `connections:write`. Copy the `xapp-` token. All three secrets are shown
   once. Keep them out of source control, shell history and test logs.

## Send three real messages

In a second terminal at the repository root, enter the credentials at the
prompts. The following uses Bash.

```bash
read -rsp 'Bot User OAuth Token: ' SLACK_BOT_TOKEN && echo
read -rsp 'Webhook URL: ' SLACK_WEBHOOK_URL && echo
read -rsp 'App-level token: ' SLACK_APP_TOKEN && echo
export SLACK_BOT_TOKEN SLACK_WEBHOOK_URL SLACK_APP_TOKEN
export SAMEOLDCHAT_API_URL=http://127.0.0.1:8080/api/
node docs/slack-apps/relay.mjs
```

| Action | Expected result |
| --- | --- |
| Start Relay | The incoming webhook posts a connection message in the chosen channel. |
| Mention the bot using the member picker in that channel | An `app_mention` arrives over Socket Mode. Relay acknowledges it and uses `chat.postMessage` to reply in the thread. Ordinary posts don't trigger a reply. |
| Type `/relay-check` and send | The command acknowledgement says “Relay is listening.” Only the person who ran the command sees it. |

The browser suite runs this manifest and script against the real workspace.
Relay keeps a short in-memory duplicate cache and uses a single connection.
Restart it after a disconnect. For a long-running integration use an SDK
with reconnect handling and persist processed event IDs.

## Point an existing integration at this server

- Use the displayed Web API base URL, including `/api/` and its trailing
  slash. Set `slackApiUrl` on Node's `WebClient` and
  `clientOptions.slackApiUrl` on `SocketModeClient`. Python's `WebClient`
  accepts `base_url`. [SDK tests](../../tests/official-sdk-qualification/README.md)
  show the versions and the tested flows.
- For [OAuth](https://docs.slack.dev/authentication/installing-with-oauth/),
  register your redirect URL, send the browser to `/oauth/v2/authorize`,
  validate `state` and exchange the one-use code at `/api/oauth.v2.access`.
  Use this deployment's client ID and secret. Repeat the exact `redirect_uri`
  if you supplied one. The owner install button skips the external callback.
- For [Socket Mode](https://docs.slack.dev/apis/events-api/using-socket-mode/),
  use an app-level token for `apps.connections.open` and the returned socket
  URL. Request `authorizations:read` separately for `apps.event.authorizations.list`.
  Use a bot or user token for ordinary Web API calls.
- For [HTTP events](https://docs.slack.dev/apis/events-api/using-http-request-urls/),
  disable Socket Mode and configure the HTTPS Request URL. Answer the URL
  verification challenge. Configure slash-command and interactivity URLs
  separately. [Verify signatures](https://docs.slack.dev/authentication/verifying-requests-from-slack/)
  against the original request body with this app's signing secret. Inspect
  **View event delivery health** when a callback is late.
- On a durable deployment use `-app-credential-key-hex` and configure
  `-auth-public-url` to the externally reachable origin. See
  [operations](../operations.md) and [incoming webhooks](../incoming-webhooks.md).

## Backfill existing app connections

Use [`apps.user.connection.bulkUpdate`](https://docs.slack.dev/reference/methods/apps.user.connection.bulkUpdate/)
with a workspace token issued to the app. Send up to 1,000 user IDs across
`connected_user_ids` and `disconnected_user_ids`. Check `failures` even on
success. A repeat report omits unchanged members from `changed_user_ids`.
The single-user `apps.user.connection.update` method shares the same state.

Schema 222 adds the `app_user_connections` table. Upgraded installations
start without stored reports, so send a fresh backfill after upgrading.
Reporting status does not create external credentials or open a connection
dialog. The standardized `requestAuth` modal is still unimplemented.

## Change access and clean up

Save the manifest and reinstall to approve additional permissions. Live v2
grants are additive for the same workspace, app, token kind and identity.
Removing a requested scope from the manifest does not revoke previous grants.
Uninstall before testing a smaller grant from scratch. A missing scope can
be tested with `conversations.history` using Relay's bot token. Expect
`missing_scope` because Relay has no history permission.

Stop Relay with Ctrl+C. Disable the webhook to test a rejected POST, revoke the
app-level token to prevent new connections and stop existing sockets at their
next ten-second lease renewal, then use **Remove from workspace**
to uninstall. Uninstall revokes installation credentials and removes hosted
datastore items. The developer definition and app-level tokens are separate.
Delete the definition when finished and unset the three secret variables.

See the [app platform matrix](../../specs/slack-app-platform.md) for SDK evidence
and boundaries, including Enterprise and Marketplace features.
