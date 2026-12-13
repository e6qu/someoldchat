# Composer, drafts, and scheduled messages

## COMP-01 — Compose and send a message

**Preconditions:** The member can view and post to the selected conversation.

**Target behavior:**

1. The composer names its destination and thread context. Disabled posting
   states explain why the member cannot send.
2. The member can enter multi-line text; apply Slack formatting; insert
   standard/custom emoji; mention eligible people, user groups, and channels;
   attach files; record supported audio/video clips; and open Slack's shortcuts
   browser without losing text.
3. `Enter` sends and `Shift+Enter` inserts a line break under Slack's default
   preference. Any configurable send preference MUST change both behavior and
   help text.
4. A send with content valid under Slack's rules commits exactly once, appears
   in the timeline, clears only the committed draft/attachments, emits the
   corresponding event, and is returned by Web API history.
5. Empty, over-limit, disconnected, permission-changed, archived, rate-limited,
   duplicate, and server-rejected sends retain recoverable input and present a
   specific non-500 result. `Enter` on an empty composer does nothing. An
   over-limit message shows how far over it is and cannot be sent until it is
   shortened; it is never silently truncated. A send that fails in transit or
   on a transient server failure stays in the conversation marked as not sent
   with Retry and Delete, and a retry cannot post a second copy. A send that
   committed is never reported as not sent: when the server cannot render the
   stored message back (the conversation read after the commit fails), it
   still answers the composer's success and the view refreshes to show it.
6. The composer draws Slack's controls in Slack's order: a formatting bar above
   the text (Bold, Italic, Strikethrough, Link, Ordered list, Bulleted list,
   Blockquote, Code, Code block) that the "Aa" control shows and hides, and a
   bottom row of attach (`+`), formatting, emoji, mention, video clip, audio
   clip and shortcuts, ending in Send and a separate schedule chevron. The
   `+` menu offers uploading from the computer, a canvas, a list, a workflow,
   a text snippet and the shortcuts browser, then the member's own five most
   recent files; choosing one shares it into the conversation, or into the
   thread a reply composer belongs to, as its own message. "Shift + Return to add a new
   line" is shown only while there is text to send, and the composer grows
   with its content up to a maximum height.
7. With a thread open, the conversation keeps its own composer and the thread
   pane has a separate "Reply…" composer with an "Also send to #channel"
   ("Also send as direct message" in a DM) choice; each keeps its own draft.
8. `Up` in an empty composer opens the member's own most recent message for
   editing.
9. Mentioning a workspace member who is not in the channel is allowed; after
   the message is sent Slack says the person is not in the channel and offers
   to add them or do nothing. `@channel`, `@here` and `@everyone` are offered
   with their descriptions, and using one in a channel of at least six members
   asks for confirmation before notifying everyone, the default Slack's
   [Manage who can notify a channel or workspace](https://slack.com/help/articles/115004855143-Manage-who-can-notify-a-channel-or-workspace)
   publishes. Workspace owners and admins may turn the confirmation off from
   the workspace settings, as that article describes; the composer then sends
   the mention without asking.

A channel may restrict who posts. Slack's manage-posting-permissions surface
offers everyone, everyone except guests, admins only, and a named allowlist, and
lets a channel keep threads open while restricting new messages; all four are
enforced. A member the channel does not admit is refused before the message is
written and told so specifically — a non-500 result they can act on, not an
outage or a silent drop — which is the "permission-changed" and disabled-posting
case above made real. A top-level message is judged against who-may-post and a
threaded reply against who-may-reply, so a channel can close new conversation
while its threads stay open. The client applies the same rule before the member
types: a member who-may-post excludes sees why in place of the channel
composer, and one who-may-reply excludes gets no thread composer. Workspace admins and owners are never restricted,
Slack's channel-management invariant, and direct or group messages carry no such
policy. The permission is set through `admin.conversations.setConversationPrefs`
over a closed member-class vocabulary, and an unknown class is refused rather
than stored. Across the Slack API this refusal is `restricted_action`.

Audio and video clip controls request only the required browser devices, show
recording and permission-failure state, stop at Slack's five-minute limit, and
stage the resulting media without sending it. The member may add text, remove
the clip, or send it through the same exactly-once file-share transaction as
other staged attachments. Cancelling or closing the recorder stops every media
track and adds no file. The video dialog previews a camera or a shared screen
before recording. Device selectors follow browser permissions. Screen capture
requires browser support and never requests camera access. The microphone can
be muted before or during a video. Source changes during recording, background
effects, thumbnail selection and transcripts remain open.

## COMP-02 — Format with keyboard and controls

Formatting controls and keyboard shortcuts MUST produce Slack-compatible
message markup and selection behavior. At minimum the current Slack mappings
for bold (`Command/Control+B`), italic (`Command/Control+I`), strikethrough
(`Command/Control+Shift+X`), code (`Command/Control+Shift+C`), code block
(`Command/Control+Alt+Shift+C`), link (`Command/Control+Shift+U`), ordered
list (`Command/Control+Shift+7`), bulleted list (`Command/Control+Shift+8`)
and block quote (`Command/Control+Shift+9`) must work where Slack supports
them, and applying a format to text that already has it removes it. The
visible pressed/active state and accessible description follow the selection.
Link opens a dialog with the link's text (the selection) and address, and
pasting an address over selected text makes that text a link.

Slack's composer formats as the member types (WYSIWYG): formatted text,
mentions and channels appear formatted rather than as markup, and the sent
message carries Slack's markup and entity syntax. The "Format messages with
markup" preference writes markup instead. Preferences also choose whether
`Enter` sends or starts a new line; the help text follows the choice.

Formatting MUST not inject unsafe HTML, corrupt Slack entity syntax, or move
focus unexpectedly. Pasted rich text and plain text follow the member's Slack
composer mode and preserve an undo path.

## COMP-03 — Resolve mentions and emoji

Typing Slack's trigger characters opens a contextual, keyboard-operable
suggestion list anchored to the caret:

- `@` resolves visible members and user groups with identity-disambiguating
  details — avatar, name and display name; a workspace member outside the
  conversation labelled "Not in channel", an app labelled as one — and
  Slack's broadcast mentions with their descriptions;
- `#` resolves channels the member may reference without leaking private
  channels;
- `:` followed by two characters resolves standard and workspace custom emoji;
- `/` at the start of an otherwise empty composer opens the shortcuts/command
  browser described by `APP-05`.

Arrow keys move the active option, `Enter`/`Tab` accepts according to Slack,
`Escape` closes, and continued typing/filtering is announced without stealing
the composer. Literal trigger characters remain possible.

**Observable states and boundaries:**

1. Before a trigger, no listbox is exposed and the composer reports
   `aria-expanded=false`.
2. A recognized trigger filters only objects the member may reference. The
   first match is active; an empty result closes the list without modifying
   text. A private channel lookup MUST resolve to an unavailable/private label
   rather than reveal its name.
3. Accepting a person stores `<@USER>`, accepting a channel stores
   `<#CHANNEL>`, and accepting emoji stores `:name:`. The first-party renderer
   resolves these to the current visible label or image while history and API
   responses retain Slack's transport representation.
4. The emoji toolbar opens a modal picker with search over Slack's standard
   catalog plus durable workspace custom emoji and aliases. Choosing from the
   picker inserts at the current selection and restores focus to the composer.
   Custom image URLs are restricted to HTTP(S) and rendered with the emoji name
   as alternative text.
5. Standard codes, aliases, custom emoji, and custom aliases share one lookup
   model across composer suggestions, message rendering, reactions, and
   `emoji.list`; unknown codes remain literal message text and cannot be added
   as a reaction.

Slack publishes a default skin-tone preference
([Manage your emoji preferences](https://slack.com/help/articles/4406393601683-Manage-your-emoji-preferences)),
kept for the member's account with the other preferences. Slack does not
publish how recent emoji are ordered or how suggestions are ranked, so both are
product choices: Frequently used lists the member's last 24 distinct emoji in
this browser, most recent first, and suggestions rank an exact name, then an
exact alias, then a name prefix, an alias prefix, a name substring, an alias
substring, and finally the description, shorter names first within a rank.

## COMP-04 — See who is composing

1. While a member composes in a conversation, the other members of that
   conversation are shown that someone is typing. The indicator names the person
   where there is room to name them and becomes a count when there is not.
2. The signal is ephemeral. It is not a message, does not enter conversation
   history, search, or unread counts, and no Events API subscription delivers
   it. Slack publishes it as the RTM `user_typing` event only.
3. There is no retraction. The indicator stops because the signal it was drawn
   from expired, so a client that disconnects mid-word stops appearing without
   having to announce it.
4. Visibility follows conversation membership. A member who cannot read a
   conversation MUST NOT learn that composition is happening in it, and a member
   is never shown their own signal.

## DRAFT-01 — Preserve a conversation or thread draft

Leaving a non-empty composer preserves text, formatting, and staged attachments
as a draft associated with the exact conversation/thread. The sidebar and
Drafts & sent surface expose the draft indicator. Returning restores the draft
without mixing main-conversation and thread content. Sending or explicitly
deleting the draft removes it across clients according to Slack's sync
behavior.

Refresh, session expiry, reconnect, navigation race, and a failed send MUST NOT
silently discard the draft. Sensitive drafts MUST remain scoped to the signed-in
member and workspace.

## DRAFT-02 — Manage Drafts & sent

**Preconditions:** The member is signed in. Drafts and scheduled work are
private to that member and workspace; Sent contains messages authored by that
member.

**Target sequence and states:**

1. `Drafts & sent` at the top of the workspace navigation opens one surface
   with Slack's current Drafts, Scheduled, and Sent tabs. The selected tab is
   named and exposed as current to assistive technology, survives pagination,
   and has a distinct meaningful empty state.
2. Drafts show their exact channel/DM/thread destination, text preview, and last
   update. Continue returns to that destination with the draft restored; delete
   removes only the selected draft. A destination the member can no longer
   access is not reopened or leaked.
3. Scheduled items show the destination, exact local delivery time, text, file
   count, and delivery/failure state. Edit preserves the original text, staged
   files, and time until a valid replacement commits. Reschedule, send now,
   cancel and delete address the exact item and reconcile a concurrent worker
   outcome instead of reporting a second success.
4. Sent items are newest first and open the exact authorized conversation,
   thread and message. Deletion or later permission loss produces an
   unavailable/redacted result rather than exposing retained content.
5. Every action returns focus to the affected list/tab or navigated composer,
   announces its committed outcome, and is usable at narrow width and with a
   keyboard. Refresh and another signed-in client see the same committed
   drafts, pending work, failures and sent messages.

The public Slack Web API does not provide a scheduled-message update or
send-now method. App-authored updates are the documented
`chat.deleteScheduledMessage` plus `chat.scheduleMessage` sequence. A
first-party atomic edit/send-now operation MUST remain an internal typed
service and MUST NOT be advertised as a Slack Web API method.

## SCHED-01 — Schedule a message

The send-arrow menu, headed "Schedule message", exposes Slack's suggested
times ("Tomorrow at 9:00 AM", "Monday at 9:00 AM") and a "Custom time"
date/time dialog in the member's time zone. In a one-to-one DM whose recipient
reported a time zone, each suggested time and the chosen custom time also say
what that is for the recipient when it differs ("Monday 2:00 AM for Bob"). The
confirmation identifies the destination and exact local time. Slack's supported time window, per-channel quota,
content/attachment restrictions, thread rules, permissions, and invalid-time
errors are enforced by the backend and match `chat.scheduleMessage`.

Scheduling creates a durable pending message, clears only the scheduled draft,
shows it in Drafts & sent, and does not insert an ordinary history message or
`message` event before delivery.

The first-party composer can schedule the same zero-to-ten staged files that it
can send immediately, with or without comment text. The pending schedule owns
the private upload after its short-lived upload ticket and draft expire.
Cancelling releases that ownership for blob reconciliation. Delivery completes
the uploads, every file share, the one message, Activity/outbox effects, and
the scheduled-message idempotency key in one transaction. A worker crash
before or after that commit boundary is retryable without a duplicate message,
an early file share, or a collectable pending blob.

This is a first-party Slack UI contract, not a new `chat.scheduleMessage`
parameter. Slack's current help sequence explicitly permits adding attachments
before choosing the schedule action. The published Web API `attachments`
argument means legacy structured message attachments; it does not accept
hosted file IDs. SameOldChat therefore carries staged file references only on
its authenticated internal service/gRPC seam.

## SCHED-02 — Deliver, reschedule, send now, or cancel

At the due instant, one worker delivers the message once with the scheduling
member/app attribution and thread context. Delivery survives process restart,
workspace hibernation, clock boundaries, and multi-worker races. Terminal
permission/content failures remain visible with a recoverable explanation;
they do not become successful history.

Before delivery, authorized members can reschedule or cancel the exact pending
item, and Slack-supported clients can send it now. A cancellation racing
delivery has one observable outcome. Pagination and ownership follow the
scheduling identity (the bot, or the member and app) rather than one token, so
a rotated token keeps its schedules, and are workspace isolated.

Editing a failed item clears its terminal failure only when the replacement
commits. Send now uses the scheduled item ID as the post idempotency key: a
process failure after posting and before acknowledgement cannot create a
duplicate on retry. A failed edit retains the previous item; a failed send-now
retains a recoverable scheduled/failed record. Handled permission, archive,
invalid-thread, quota, past-time, too-far, lease-conflict and already-delivered
outcomes are not HTTP 500 responses.

## Evidence

- A file staged on a draft is announced as saved only once the draft that
  names it has been written. It used to be announced immediately while the
  write sat on a 450 ms debounce, so a member who saw "One file is saved with
  this draft" and closed the tab within half a second lost the attachment. The
  debounce is there so typing does not post per keystroke; attaching or
  removing a file is a discrete deliberate act and writes at once.
- Typing: a real RTM client announces composition and the browser client shows
  it, which is both halves of the journey over the transport Slack uses. The
  signal is stored as a short-lived row rather than journalled, and a service
  test asserts the outbox does not grow; cross-profile qualification asserts
  memory and SQL agree on expiry, on renewal replacing rather than
  accumulating, and on a non-member seeing nothing.
- Composer layout and behavior (2026-09-27): the rich editor serialises to the
  same form field the no-JavaScript textarea is, so the server contract did
  not change; both composers on a thread page, the broadcast checkbox,
  suggestion anchoring, Up-to-edit, the not-sent outbox with an idempotent
  retry and the non-member prompt are covered by the browser suite. The
  broadcast confirmation asks in a channel of at least six members, the
  threshold Slack publishes. The administrator's setting that turns it off is
  stored with the workspace policy and reaches the composer as its form's
  `data-broadcast-warning-off`; a web test asserts the server sets it exactly
  when the workspace turned the warning off, and the `[ADMIN-02 COMP-01 DM-05]`
  browser journey changes the setting and finds it on the composer. The
  dialog itself is driven by the `[COMP-01 A11Y-01]` broadcast journey: the
  browser servers cannot add people, so it serves the page with a twelve-member
  count, and Cancel keeps the message unsent in the composer while Send now
  sends it. `TestComposerCarriesTheChannelsMemberCount` holds the server to the
  channel's real membership as it grows past six.
- A committed send whose conversation cannot be read back answers 204 with
  `X-SameOldChat-Sent-View: pending`, which the composer treats as sent
  before its catch-up refresh draws the message
  (`TestPostMessageReportsACommittedSendAsSentWhenTheReadBackFails`). It used
  to answer an error, so the composer filed a delivered message under "Not
  sent".
- Browser: rich/plain composition, all suggestion types, keyboard formatting,
  pasted/dropped/selected file staging, permission-denied/cancelled/completed
  audio and video clip recording, draft switching/reload, all Drafts & sent
  tabs, schedule picker, edit/cancel/send-now, and delivery/failure updates.
- Backend: current official SDK qualification for `chat.postMessage`,
  `chat.scheduleMessage`, `chat.scheduledMessages.list`, and
  `chat.deleteScheduledMessage`; Node, Python, and Java also request
  `emoji.list(include_categories=true)` through their typed current SDK
  surfaces. Scheduler tests use deterministic clocks and real persistence in
  every worker composition.
- Catalog: standard emoji come from the exact iamcal/emoji-data revision named
  by Slack's formatting guide, with source and license checksums enforced by
  the repository updater. Workspace custom emoji remain durable store data and
  are tested through browser, memory, SQL, and Slack API paths.
- User groups: the composer combines enabled workspace user groups with
  visible people under the `@` trigger, filters by handle/name/description,
  exposes identity-disambiguating type and member-count detail, and accepts
  the same keyboard controls as person mentions. Selection stores Slack's
  `<!subteam^ID>` transport form;
- Boundary: the first-party Drafts & sent RPCs are covered by local-versus-
  gRPC differential and converter-property tests, while the official Node,
  Python, and Java SDKs continue to exercise only Slack's published
  schedule/list/delete Web API surface.
- Draft attachment persistence: selected, pasted, dropped, and recorded files
  are uploaded into a private draft-owned reference without posting a message;
  memory and portable SQL preserve the exact conversation/thread coordinate
  and blob reference across reopen; the generated gRPC converter carries every
  attachment field;
- Scheduled attachment persistence: browser, memory, SQLite/PostgreSQL,
  generated-gRPC differential, and worker tests cover file-only and text-plus-
  file schedules, Drafts & sent projection, ticket expiry, draft cleanup, blob
  retention, reschedule, cancellation, send now, due delivery, and retry after
  the file/message commit.
- Published source: the schedule window (120 days, `time_too_far`) and quota
  (30 messages per channel in five minutes, `restricted_too_many`) follow
  [`chat.scheduleMessage`](https://docs.slack.dev/reference/methods/chat.scheduleMessage/);
  suggestion, draft, thread, and failure behavior follow the help articles in
  the source map below.
## Journey-source map

| Journey | Official source | Behavior established |
| --- | --- | --- |
| COMP-01 | [Send and read messages](https://slack.com/help/articles/201457107-Send-and-read-messages) | Slack's composer sends text, formatting, files, emoji, mentions, and clips; recordings are at most five minutes and may carry an optional message; a message that fails to send can be retried or deleted. |
| COMP-02 | [Format your messages](https://slack.com/help/articles/202288908-Format-your-messages) | Slack publishes formatting controls, markup, and keyboard behavior. |
| COMP-03 | [Create and edit user groups](https://slack.com/help/articles/212906697-Create-and-edit-user-groups) | A user group's unique handle notifies its members; the emoji and developer transport sources checked below establish the other completion representations. |
| COMP-04 | [user_typing](https://docs.slack.dev/reference/events/user_typing/) | Slack publishes composition as an ephemeral RTM event addressed to channel members, with no Events API delivery and no retraction. |
| DRAFT-01 | [Send and read messages](https://slack.com/help/articles/201457107-Send-and-read-messages) | Slack automatically saves unfinished composer work and the same composer accepts attachments; the separately checked file journey establishes the ten-file staging limit. Drafts are durable server state, so every client of the member reads the same draft; reload and restart persistence is executable. |
| DRAFT-02 | [Send and read messages](https://slack.com/help/articles/201457107-Send-and-read-messages) | Drafts and sent contains Drafts, Scheduled, and Sent tabs with item actions. |
| SCHED-01 | [Send and read messages](https://slack.com/help/articles/201457107-Send-and-read-messages-in-Slack-Send-and-read-messages-in-Slack) | Slack's current first-party sequence says to add attachments, emoji, mentions, or formatting and then choose the send-arrow schedule action; the separately checked dedicated schedule guide establishes suggested/custom local times. |
| SCHED-02 | [Send and read messages](https://slack.com/help/articles/201457107-Send-and-read-messages) | First-party scheduled items can be edited, rescheduled, sent, cancelled, or deleted; Slack's developer scheduling guide separately establishes the app-facing delete-plus-schedule update boundary below. |

Sources checked 2026-07-31:

- [Send and read messages](https://slack.com/help/articles/201457107-Send-and-read-messages)
- [Record audio and video clips](https://slack.com/help/articles/4406235165587-Record-audio-and-video-clips-in-Slack)
- [Format your messages](https://slack.com/help/articles/202288908-Format-your-messages)
- [Use emoji and reactions](https://slack.com/help/articles/202931348-Use-emoji-and-reactions)
- [Use mentions in Slack](https://slack.com/help/articles/205240127-Use-mentions-in-Slack)
- [Create and edit user groups](https://slack.com/help/articles/212906697-Create-and-edit-user-groups)
- [Usergroup object](https://docs.slack.dev/reference/objects/usergroup-object)
- [Formatting message text](https://docs.slack.dev/messaging/formatting-message-text/)
- [Send or schedule messages](https://slack.com/help/articles/1500012915082-Send-or-schedule-messages)
- [Send and read messages: manage draft, scheduled, and sent messages](https://slack.com/help/articles/201457107-Send-and-read-messages)
- [Slack developer guide: sending and scheduling messages](https://docs.slack.dev/messaging/sending-and-scheduling-messages/)
