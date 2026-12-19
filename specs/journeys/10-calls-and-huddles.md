# Calls and huddles

## HUDDLE-01 — Start a huddle

An eligible member can start a huddle from a channel or DM. The control names
the conversation and whether participants will be notified. Starting creates
one active call/huddle record and visible conversation event/state; concurrent
starts converge on the same active huddle or return Slack's conflict outcome.
Posting permission and huddle permission are checked independently.

Microphone/camera/device permission is requested only when needed. Denial,
missing device, unsupported browser, network failure, plan/policy restriction,
and an already active huddle are explicit and do not fabricate a connected
state.

Preferences' Audio & video chooses the microphone and camera a huddle opens
(a device no longer connected falls back to the system default) and whether
the member joins muted; joining muted is a muted track, reported to the other
participants like any mute.

## HUDDLE-02 — Join and participate

The active-huddle affordance identifies participants and join state. Joining
connects the authenticated eligible member, exposes mute/unmute and Slack's
current audio/video, screen-share, reactions, thread, canvas, and caption
features where supported, and gives continuous accessible state feedback.

Device selection, permission revocation, reconnect, handoff, participant
arrival/departure, moderator action, and degraded media reconcile without
duplicating participants. Muted/video/screen-sharing state MUST match the media
session rather than an optimistic button alone.

Reactions are implemented: a participant sends one of the huddle's quick emoji
and every participant sees it float briefly and fade. The reaction is ephemeral
— broadcast to the huddle and never stored — validated against the same
standard-or-custom emoji rule as a message reaction, and refused to anyone who
is not in the running huddle. It rides the huddle's own live event without
refreshing the media session, alongside the WebRTC signalling the same live
stream carries. Captions require speech-to-text this deployment does not host
and remain a bounded gap rather than a fabricated control.

## HUDDLE-03 — Invite and notify participants

A member already in a huddle can pull in a specific person who has not looked.
The invitee must be a member of the conversation the huddle belongs to — the
same eligibility joining enforces — so an invitation never offers a door the
invitee could not already have opened, and never discloses a private
conversation to somebody outside it. Inviting yourself, somebody already in the
huddle, or a member who is not in the huddle inviting on its behalf are refused
rather than sending a notification about nothing.

The invitation is a notification and not an admission: the invitee still joins
through the ordinary join, so nothing about it bypasses the membership the join
checks. It reaches them two ways from one durable write — the recipient-scoped
event stream, so a client can surface it live, and an Activity invitation item,
so a member who was not looking finds it later. It carries no media; the invitee
opens their own connection when they join.

External participants and DND/notification-policy routing are not implemented and
are named here rather than approximated: this deployment's huddle is inside one
workspace, and the notification policy that would gate an invitation is the same
unimplemented surface recorded under Notifications and presence.

## HUDDLE-04 — Leave and end

Leaving disconnects only the member unless Slack's end-for-everyone action is
authorized and chosen. Ending terminates the shared call exactly once, updates
conversation state and API/event projections, and prevents stale clients from
appearing connected. Unexpected browser/process loss eventually removes stale
presence without ending an active call owned by others.

## CALL-01 — Integrate external calls

Apps using Slack's Calls API can add, update, inspect, and end call metadata,
participants, and join links. SameOldChat renders these as external call
objects and never claims to carry media it does not host. App ownership,
workspace visibility, participant identity, URL safety, and event projection
match the current API contract.

## What this deployment implements, and what it does not

The huddle lifecycle is implemented and durable: one active huddle per
conversation, with concurrent starts converging on it through an atomic upsert
rather than a read-then-create; join and leave as single-participant moves;
the last participant to leave ending it in the same transaction; and ending it
for everyone reserved to the person who started it or a workspace
administrator, because it removes everyone else. Conversation membership is the
authority throughout, checked independently of posting permission — `calls.add`
checks neither, because an app-registered call has no conversation to check
against.

**Media is relayed by an in-process selective forwarding unit.** Joining opens
the member's microphone and connects their browser — with a single
WebRTC connection — to the server itself, which runs the SFU inside the same
binary as one more listener rather than a second service. The browser publishes
its microphone, its camera and its screen — each on its own lane — once; the SFU
forwards each participant's media to everyone else. That is one upload per
participant however large the huddle, not the mesh's one upload per other
participant, and the media flows through a server the browser can always reach
instead of a direct peer path that fails behind NAT. The SFU's forwarded media
is grouped by participant: their microphone and camera share one stream, whose
id is that participant, so they land on that participant's tile, while a screen
share is a second stream the SFU marks with the id the browser declared for it,
so it opens its own presenter tile beside the camera rather than replacing it.
Tiles are labelled with the participant's display name.

Negotiation has two halves. The browser publishes with a single offer POSTed to
the SFU, which answers. The browser queues outgoing and incoming ICE
candidates and any subscription offer until it has applied the initial answer.
Leaving closes the participant's media connection. Ending the huddle closes
every connection in the room. When the set of
tracks a browser should receive changes, the SFU sends it an offer as a
recipient-scoped signal stamped from the SFU, and the browser answers over the
signal endpoint. The SFU answers with host candidates, which reach it on the
same network or host; a deployment behind NAT sets a public address the SFU
advertises as a one-to-one mapping and a single UDP port to expose
(`-huddle-public-ip`, `-huddle-udp-port`), and hands the browser the ICE servers
to use (`-huddle-ice-servers`), so one known port and one address are all an
operator opens.

Presence is live. Each participant broadcasts its microphone, camera and
screen-share state, so every tile carries a muted or camera-off badge, the
loudest speaker's tile is ringed (a Web Audio level meter over each stream), and
a participant sharing their screen opens a dedicated presenter tile — the
screen's own forwarded stream — that fills the grid while their camera keeps
playing in the filmstrip alongside everyone else. Screen sharing is relayed like
any other video, offered where the browser provides `getDisplayMedia`; a sharer
sends their camera and their screen at once, on two lanes, rather than trading
one for the other. Stopping a share tells the SFU explicitly, so it comes off
every other participant's tiles at once rather than freezing on the last frame
until the sharer leaves — a browser that stops only sends nothing, which the SFU
cannot tell from a momentarily static screen. Reactions are
implemented — a participant sends one of the huddle's quick emoji and every
participant sees it float and fade — and the huddle canvas is the channel's own
canvas, offered from the huddle window's header. Captions remain unimplemented
because they need speech-to-text this deployment hosts nowhere.

A joined member's huddle is a small window of its own, as in Slack: it floats
over the bottom of the sidebar on a wide screen and sits above the timeline on
a narrow one, so it never covers the composer. It names the conversation
("Huddle in #design", "Huddle with Ana Lima"), lists who is in it, and can be
minimised to its controls or expanded for a presenter; the choice survives the
live refresh of the huddle fragment. Microphone, camera, screen, reactions and
More are icon buttons whose accessible names follow their state, Leave is the
one red control, and ending for everyone sits behind More rather than beside
Leave. A member who is not in a running huddle sees one quiet line with the
participants' faces and Join huddle.

The huddle's chat is a thread, as in Slack. Starting a huddle posts a
`huddle_thread` message into the conversation in the same commit that creates
the huddle; joining a running huddle posts nothing. The timeline shows it as
"started a huddle." with a link into its thread, the huddle window opens the
same thread, and once someone replies the message counts the replies like any
thread, so what was said stays with the conversation after the huddle ends.
A posted message cannot claim the subtype: system subtypes are written only by
the store call that makes the change they report. Slack's reference does not
document the subtype's `room` object, so it is not projected.

A member's huddle participation is part of their profile, as Slack publishes it
to apps. While a member is in a running huddle, the profile in `users.info`,
`users.list` and `users.profile.get` (and in every event's user object) carries
`huddle_state: "in_a_huddle"` and `huddle_state_call_id` naming the huddle;
otherwise `huddle_state` is `"default_unset"` and there is no call id.
`huddle_state_expiration_ts` is `0`: the state lasts until the member leaves or
the huddle ends, and Slack publishes no rule for an expiry, so none is invented.
Each change — starting or joining a huddle, leaving it, or the huddle ending
around the member — journals one `user_huddle_changed` (the user object as the
change leaves it, with `cache_ts` and `event_ts`) in the transaction that moves
the member, with `user_change` beside it; joining a huddle one is already in
changes nothing. Apps receive both over the Events API, Socket Mode and RTM,
subscribed by name and gated by `users:read` like every `user_*` event. A
member in two huddles at once who leaves one stays `in_a_huddle` in the other.
Deactivating a member takes them out of every huddle they are in, in the same
transaction, as leaving would: `huddle.left` for each, `huddle.ended` for one
they were alone in, and their state cleared.
The calls API (`calls.end`, `calls.update`, `calls.participants.*`) does not
reach a huddle — its ID is `call_not_found` there — because those methods would
move members, or end the huddle, without the membership and ownership checks
and without the state change.

The forwarding path is covered by in-process loopback tests — two real pion peer
connections stand in for browsers over the actual offer/answer/candidate
exchange. They gather candidates before sending the original offer to
exercise the case where signalling lags behind ICE gathering. One proves a published track is forwarded to the other with real RTP
flowing; a second proves a participant's camera and screen are forwarded at once
as two distinct streams, each carrying RTP, so a subscriber can show a screen
share beside the sharer's camera rather than in place of it. Bounded gaps,
recorded rather than hidden: two browsers forwarding to each other end to end is
still not covered by the browser suite. It signs in two members and drives both
through a huddle's invitation, leaving and ending, but asserts no media crossing
between them. What the browser
suite covers is everything one browser decides — the microphone opening, the
connection to the SFU establishing, the track muting, the camera starting,
sharing the screen as a second presenter tile while the camera keeps playing,
and its own presence broadcast returning to badge its tile.

## Evidence

- Real browser/media qualification uses synthetic devices in Chromium,
  Firefox, and WebKit where supported and records explicit unsupported
  boundaries.
- Multi-client tests prove join/leave/reconnect/end state and accessible
  mute/video/share announcements. Inviting a specific member (HUDDLE-03) and
  leaving and ending (HUDDLE-04) run in the browser suite as two signed-in
  members, each in their own browser: one invites, the other finds the
  invitation in Activity named as a huddle invitation, joins, leaves while the
  huddle goes on, and sees the huddle end in the conversation header and the
  huddle window without reloading. The seam parity suite drives the invitation
  across both compositions with every refusal — self, already-joined, an
  outsider to the conversation, and a non-participant inviting — and a service
  test reads the invitation back through the invitee's Activity and confirms
  nobody else is told.
- Official SDKs exercise `calls.*` with app ownership and error variants.
- A member's huddle participation reaches apps as Slack publishes it: the
  profile's `huddle_state`, `huddle_state_expiration_ts` and
  `huddle_state_call_id`, and the
  [`user_huddle_changed`](https://docs.slack.dev/reference/events/user_huddle_changed/)
  event sent alongside `user_change`, in the shape the official SDKs model
  (`UserHuddleChangedEvent` in Node `@slack/types` and Java
  `slack-api-model`). The persistence qualification holds every storage profile
  to one sequence of state changes and records across start, join, a second
  huddle, leave and end, and to the release that deactivating a member in two
  huddles makes; a service test reads the state back through
  `users.info`, counts one record per change, and delivers it only to an app
  holding `users:read`; the Web API test reads it from `users.info`,
  `users.list` and `users.profile.get`; the seam parity suite carries it across
  both compositions. Media quality is not inferred from API success.
## Journey-source map

| Journey | Official source | Behavior established |
| --- | --- | --- |
| HUDDLE-01 | [Use huddles in Slack](https://slack.com/help/articles/4402059015315-Use-huddles-in-Slack) | Eligible members start a huddle from a channel or direct message. |
| HUDDLE-02 | [Use huddles in Slack](https://slack.com/help/articles/4402059015315-Use-huddles-in-Slack) | Huddles provide audio, video, screen sharing, reactions, and a dedicated thread. |
| HUDDLE-03 | [Use huddles in Slack](https://slack.com/help/articles/4402059015315-Use-huddles-in-Slack) | Conversation members and explicitly invited people can join active huddles. |
| HUDDLE-04 | [Use huddles in Slack](https://slack.com/help/articles/4402059015315-Use-huddles-in-Slack) | Leaving and ending a huddle are distinct member and shared actions. |
| CALL-01 | [Calls API](https://docs.slack.dev/apis/web-api/using-the-calls-api/) | Apps register external call metadata and participants without Slack carrying media. |

Sources checked 2026-07-29:

- [Use huddles in Slack](https://slack.com/help/articles/4402059015315-Use-huddles-in-Slack)
- [Calls API](https://docs.slack.dev/apis/web-api/using-the-calls-api/)
