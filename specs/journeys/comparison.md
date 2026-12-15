# Slack journey comparison

Review date 2026-12-13. App journeys updated 2026-12-15. Each journey ID links to the Slack reference used for
that row. The section links lead to the detailed behavior and acceptance
criteria. This review compares the documented web journeys with the
[first-party browser scenarios](../../tests/browser/specs), the service and
transport checks referenced by those journeys, and the [scripted demo](../../docs/demo/README.md).
No authenticated Slack workspace or native client was used.

The **Evidence** column distinguishes a browser scenario (**B**) from an
automated check of [Slack's published text](../../tests/external-contract-qualification/qualify.sh)
(**S**). These are citations for part of a journey. Neither establishes
end-to-end parity. A dash means no corresponding citation or demo flow was
identified. Run `make journey-check` for current counts and
`make external-contract-qualification` to recheck the published assertions.

There are 110 mapped journeys across 14 areas, with 104 browser citations and
61 automated source citations. The six browser gaps are workspace switching,
first sign-in after invitation, worker reminder delivery, the legacy reminder
API, app response URLs and cross-organization approvals. The catalog describes
the workspace web client. Native features, paid services and other product
surfaces outside these targets require separate assessment. See the
[gap audit](../product-gap-audit.md) for deployment and API limitations.

## [Authentication and workspace entry](00-authentication-and-workspaces.md)

| Slack reference | First-party behavior or evidence gap | Demo | Evidence |
| --- | --- | --- | --- |
| [AUTH-01](https://slack.com/help/articles/212681477-Sign-in-to-Slack) | Browser session and SSO entry. No local password sign-in. | One fictional signed-in workspace | B + S |
| [AUTH-02](https://slack.com/help/articles/1500002200741-Switch-between-workspaces) | Workspace switching needs a multi-workspace fixture. | Single workspace | — |
| [AUTH-03](https://slack.com/help/articles/214613347-Sign-out-of-Slack) | Sign-out revokes the browser session and protects history. | Reset only | B |
| [AUTH-04](https://slack.com/help/articles/212681477-Sign-in-to-Slack) | Protected routes redirect to login. Mid-edit expiry needs separate evidence. | Tab state expires on next load | B |
| [AUTH-05](https://slack.com/help/articles/212681477-Sign-in-to-Slack) | Admin invitation requests exist. Following an invitation through first sign-in needs identity-provider evidence. | — | — |

## [Workspace navigation](01-workspace-navigation.md)

| Slack reference | First-party behavior or evidence gap | Demo | Evidence |
| --- | --- | --- | --- |
| [NAV-01](https://slack.com/help/articles/115003340723-Navigate-Slack-with-your-keyboard) | Shell, header, rail and focus are exercised. Check role-specific destinations independently. | Rail, drawer, conversation list | B |
| [NAV-02](https://slack.com/help/articles/201374536-Slack-keyboard-shortcuts-and-commands) | Global shortcuts and composer conflicts have coverage. Browsers reserve some keys. | Search, Escape and Tab | B |
| [NAV-03](https://slack.com/help/articles/115003340723-Navigate-Slack-with-your-keyboard) | Switcher covers names and keyboard focus. | Search with Ctrl/⌘ K | B + S |
| [NAV-04](https://slack.com/help/articles/201374536-Slack-keyboard-shortcuts-and-commands) | Selection, long names and section actions have coverage. Custom-section drag still has a WebKit gap. | Collapse, switch and star | B |
| [NAV-05](https://slack.com/help/articles/115003340723-Navigate-Slack-with-your-keyboard) | History and permalink navigation have browser scenarios. An intermittent WebKit failure remains under observation. | Recent conversations only | B |
| [NAV-06](https://slack.com/help/articles/205166337-Change-your-Slack-theme) | Theme and density controls exist. Narrow layouts need independent zoom testing. | Light and dark | B |
| [NAV-07](https://slack.com/help/articles/115000769927-Use-threads-to-organize-discussions) | Followed threads and their newest replies appear in Threads. | All threads | B |
| [NAV-08](https://slack.com/help/articles/226410907-View-all-your-unread-messages) | Section read actions and unread navigation have browser tests. | Conversation counts only | B |

## [Channels and direct messages](02-conversations-and-direct-messages.md)

| Slack reference | First-party behavior or evidence gap | Demo | Evidence |
| --- | --- | --- | --- |
| [CONV-01](https://slack.com/help/articles/205239967-Join-a-channel) | Public preview, join, and posting are exercised. Guest permissions need the authorization suite too. | Joined channels only | B + S |
| [CONV-02](https://slack.com/help/articles/360017938993-What-is-a-channel) | Name, visibility, invitation and skip paths use the creation dialog. | Single form with privacy and optional members | B |
| [CONV-03](https://slack.com/help/articles/201980108-Add-people-to-a-channel) | Members supports multi-selection and group expansion. Pasted names must match uniquely. The details directory is bounded at 1,000 people. | Channel-specific members, add, remove and protected general | B + S |
| [CONV-04](https://slack.com/help/articles/213185307-Archive-or-delete-a-channel) | Leaving and archiving are distinct. Permanent deletion still requires administrator authority. | — | B |
| [DM-01](https://slack.com/help/articles/212281468-Understand-direct-messages) | The DM surface and member search lead to conversations. | Profiles and DMs | B + S |
| [DM-02](https://slack.com/help/articles/212281468-Understand-direct-messages) | Multi-person selection and optional group names are available. | Canonical participant sets and naming | B + S |
| [DM-03](https://slack.com/help/articles/1500002969782-Add-people-to-a-direct-message) | Review includes history choice. Existing conversation and roster remain separate. | Review with optional copied messages | B + S |
| [DM-04](https://slack.com/help/articles/212281468-Understand-direct-messages) | Closing preserves the conversation. Reopening must recover the same history. | Hide and reopen via DMs | B + S |
| [DM-05](https://slack.com/help/articles/217555437-Convert-a-group-direct-message-to-a-private-channel) | Conversion preserves messages in a private channel. External group DMs are absent. | Conversion keeps history, draft and membership | B + S |

## [Composer, drafts, and scheduled messages](03-composer-drafts-and-scheduled.md)

| Slack reference | First-party behavior or evidence gap | Demo | Evidence |
| --- | --- | --- | --- |
| [COMP-01](https://slack.com/help/articles/201457107-Send-and-read-messages) | Message posting and attachment staging are exercised. The upload cap is below Slack’s. | Local text and emoji | B + S |
| [COMP-02](https://slack.com/help/articles/202288908-Format-your-messages) | Formatting and thread editor behavior have browser scenarios. | Four markup shortcuts | B |
| [COMP-03](https://slack.com/help/articles/212906697-Create-and-edit-user-groups) | Mentions, user groups and emoji resolve. A prompt batches invitations to mentioned outsiders. | Local mention and emoji picker | B + S |
| [COMP-04](https://docs.slack.dev/reference/events/user_typing/) | Typing and cessation are covered in a shared conversation. | Scripted typing only | B |
| [DRAFT-01](https://slack.com/help/articles/201457107-Send-and-read-messages) | Server drafts cover channels and threads. | Session drafts by room and parent | B + S |
| [DRAFT-02](https://slack.com/help/articles/201457107-Send-and-read-messages) | Drafts and sent views have browser evidence. | Drafts only | B + S |
| [SCHED-01](https://slack.com/help/articles/201457107-Send-schedule-and-draft-messages) | Scheduled composition has browser coverage. | — | B + S |
| [SCHED-02](https://slack.com/help/articles/201457107-Send-and-read-messages) | Edit, send now and cancel are exercised. Worker delivery needs deployment evidence. | — | B + S |

## [Messages, threads, and actions](04-messages-threads-and-actions.md)

| Slack reference | First-party behavior or evidence gap | Demo | Evidence |
| --- | --- | --- | --- |
| [MSG-01](https://slack.com/help/articles/201457107-Send-and-read-messages) | Message grouping and rich formatting have browser scenarios. | Sample history with local day boundaries | B |
| [MSG-02](https://slack.com/help/articles/201374536-Slack-keyboard-shortcuts-and-commands) | Mark unread from a message and keyboard navigation are exercised. | Opening a conversation clears its count | B + S |
| [MSG-03](https://slack.com/help/articles/202395258-Edit-or-delete-messages) | In-place edit and keyboard submission are exercised. | Edit own posts and replies | B + S |
| [MSG-04](https://slack.com/help/articles/202395258-Edit-or-delete-messages) | Confirmation identifies the post to delete. | Confirmation preserves the thread under a placeholder | B + S |
| [THREAD-01](https://slack.com/help/articles/115000769927-Use-threads-to-organize-discussions) | A thread opens beside its channel and returns focus on close. | Thread panel and phone view | B + S |
| [THREAD-02](https://slack.com/help/articles/115000769927-Use-threads-to-organize-discussions) | Thread reply and broadcast have coverage. | Thread replies only | B + S |
| [ACT-01](https://slack.com/help/articles/360002063088-Understand-your-actions-in-Slack) | Message controls have hover and keyboard paths. | Focus a message to open actions | B + S |
| [ACT-02](https://slack.com/help/articles/202931348-Use-emoji-and-reactions) | Picker and reaction toggling are exercised. | Reaction chips and launch trigger | B + S |
| [ACT-03](https://slack.com/help/articles/360002063088-Understand-your-actions-in-Slack) | Pin and copy paths exist. Clipboard refusal needs a usable fallback. | Pin or unpin | B |

## [Search and Activity](05-search-and-activity.md)

| Slack reference | First-party behavior or evidence gap | Demo | Evidence |
| --- | --- | --- | --- |
| [SEARCH-01](https://slack.com/help/articles/202528808-Search-in-Slack) | Workspace search covers messages, people and files. Ranking is lexical. | Local conversations and message text | B + S |
| [SEARCH-02](https://docs.slack.dev/reference/methods/search.messages/) | Typed filters and result paging have coverage. | Simple text filter | B + S |
| [SEARCH-03](https://slack.com/help/articles/202528808-Search-in-Slack) | Conversation-scoped search is exercised at phone widths. | Header search limits matches to the current room | B + S |
| [ACTIVITY-01](https://slack.com/help/articles/19693583638803-Get-your-work-done-from-the-Activity-view) | Activity includes real app mentions. Older data lacks a historical backfill. | Scripted incoming messages | B + S |
| [ACTIVITY-02](https://slack.com/help/articles/46751260742035-Introducing-the-new-Activity-view-in-Slack) | Filter and organization controls have keyboard scenarios. | Single list | B + S |
| [ACTIVITY-03](https://slack.com/help/articles/115003340723-Navigate-Slack-with-your-keyboard) | Activity triage and navigation have browser evidence. | Jump to a post | B + S |

## [Saved, To-dos and reminders](06-saved-todos-and-reminders.md)

| Slack reference | First-party behavior or evidence gap | Demo | Evidence |
| --- | --- | --- | --- |
| [LATER-01](https://slack.com/help/articles/360042650274-Save-messages-and-files-for-later) | Member-private saves are exercised. | Save or unsave messages | B + S |
| [LATER-02](https://slack.com/help/articles/360042650274-Save-messages-and-files-for-later) | Saved and To-dos have distinct views. | Saved only | B + S |
| [LATER-03](https://slack.com/help/articles/360042650274-Save-messages-and-files-for-later) | Cleanup and completion have scenarios. | Unsave only | B |
| [REMIND-01](https://slack.com/help/articles/208423427-Set-a-reminder) | A message can create a reminder. | — | B + S |
| [REMIND-02](https://slack.com/help/articles/208423427-Set-a-reminder) | To-do creation, filters and reminders have coverage. | — | B + S |
| [REMIND-03](https://slack.com/help/articles/208423427-Set-a-reminder) | Channel reminders are exercised. Some ambiguous date phrases are unsupported. | — | B + S |
| [REMIND-04](https://slack.com/help/articles/46751260742035-Introducing-the-new-Activity-view-in-Slack/) | Reminder delivery needs a running worker and a deterministic time boundary. | — | S |
| [REMIND-API-01](https://docs.slack.dev/changelog/2023-07-its-later-already-for-stars-and-reminders/) | Legacy reminder methods have an API contract separate from first-party To-dos. | — | S |

## [Files and media](07-files-and-media.md)

| Slack reference | First-party behavior or evidence gap | Demo | Evidence |
| --- | --- | --- | --- |
| [FILE-01](https://slack.com/help/articles/201330736-Add-files-to-Slack) | Upload with message is exercised. Current request limit is 100 MiB. | — | B + S |
| [FILE-02](https://docs.slack.dev/messaging/working-with-files/) | The external upload sequence is tested through API requests in the browser fixture. | — | B |
| [FILE-03](https://slack.com/help/articles/201330736-Add-files-to-Slack) | Image viewer, focus return and authenticated download have coverage. | Illustrated cover preview | B + S |
| [FILE-04](https://slack.com/help/articles/201330736-Add-files-to-Slack) | Files supports browsing and filtering. | Workspace and channel file lists | B + S |
| [FILE-05](https://slack.com/help/articles/201330736-Add-files-to-Slack) | Download is exercised. Link sharing and permission changes need separate checks. | — | B |
| [FILE-06](https://slack.com/help/articles/201330736-Add-files-to-Slack) | Remote unsharing is distinct from deleting hosted bytes. Check host deletion separately. | — | B |
| [FILE-07](https://docs.slack.dev/messaging/working-with-files/) | The remote file scenario distinguishes external sources from hosted assets. | — | B |

## [Apps, bots, commands, and interactions](08-apps-bots-and-interactions.md)

| Slack reference | First-party behavior or evidence gap | Demo | Evidence |
| --- | --- | --- | --- |
| [APP-01](https://slack.com/help/articles/360001537467-Guide-to-apps-in-Slack) | Installed apps are reachable from People and the workspace. No hosted Slack Marketplace. | Two fictional apps | B |
| [APP-02](https://docs.slack.dev/authentication/installing-with-oauth/) | Owner installation and OAuth code exchange cover separate bot and user consent, channel-bound webhooks and additive live v2 grants. | Local installation only | B + S |
| [APP-03](https://slack.com/help/articles/360001537467-Guide-to-apps-in-Slack) | App Home updates, bot posts and interactive blocks have coverage. | App details and labeled posts | B |
| [APP-04](https://docs.slack.dev/interactivity/implementing-shortcuts/) | Global and message shortcuts use installed app capabilities. | — | B |
| [APP-05](https://docs.slack.dev/interactivity/implementing-slash-commands/) | Composer discovery and slash invocation have browser evidence. | /trail and /weather | B + S |
| [APP-06](https://docs.slack.dev/interactivity/handling-user-interaction/) | Response URLs are observed at an app endpoint outside the browser. | — | — |
| [APP-07](https://docs.slack.dev/surfaces/modals/) | Modal validation, submission and interactive actions have scenarios. | Local dialogs only | B |
| [APP-08](https://docs.slack.dev/apis/events-api/) | HTTP and Socket Mode filter history and mentions independently. Relay replies to a mention in a thread. | — | B + S |
| [APP-09](https://docs.slack.dev/authentication/installing-with-oauth/) | Guided settings, app-level tokens, webhook disablement, revocation and uninstall are exercised against the API. | Local uninstall preserves prior posts | B + S |
| [APP-10](https://slack.com/help/articles/360001537467-Guide-to-apps-in-Slack) | Channel access is separate from workspace installation. Private-channel add, reload, removal and app opening are exercised. | Attach, post, detach and uninstall | B + S |

## [Profile, presence, and notifications](09-profile-presence-and-notifications.md)

| Slack reference | First-party behavior or evidence gap | Demo | Evidence |
| --- | --- | --- | --- |
| [PROFILE-01](https://slack.com/help/articles/201864558-Set-your-Slack-status-and-availability) | A name or mention opens a profile beside the conversation. | Role and direct message | B |
| [PROFILE-02](https://slack.com/help/articles/201864558-Set-your-Slack-status-and-availability) | Profile settings and image changes have browser coverage. | — | B |
| [STATUS-01](https://slack.com/help/articles/201864558-Set-your-Slack-status-and-availability) | Status editing and expiration are exercised. | — | B + S |
| [STATUS-02](https://slack.com/help/articles/201864558-Set-your-Slack-status-and-availability) | Presence has shared-workspace scenarios. | Static indicators | B + S |
| [STATUS-03](https://slack.com/help/articles/201864558-Set-your-Slack-status-and-availability) | Future status settings persist. | — | B + S |
| [NOTIFY-01](https://slack.com/help/articles/201355156-Configure-your-Slack-notifications) | Workspace preferences and permission disclosures have coverage. | — | B + S |
| [NOTIFY-02](https://slack.com/help/articles/360056534254-Manage-notifications-for-specific-channels-and-direct-messages) | Conversation overrides and thread following are exercised. | — | B + S |
| [NOTIFY-03](https://slack.com/help/articles/214908388-Pause-notifications-with-Do-Not-Disturb) | Pause and resume are exercised from the workspace. | — | B + S |
| [NOTIFY-04](https://slack.com/help/articles/360025446073-Guide-to-Slack-notifications) | Permission states and delivery need separate verification on each OS. | In-page unread indicators only | B |

## [Calls and huddles](10-calls-and-huddles.md)

| Slack reference | First-party behavior or evidence gap | Demo | Evidence |
| --- | --- | --- | --- |
| [HUDDLE-01](https://slack.com/help/articles/4402059015315-Use-huddles-in-Slack) | Start and connection lifecycle use synthetic media in CI. | — | B + S |
| [HUDDLE-02](https://slack.com/help/articles/4402059015315-Use-huddles-in-Slack) | Joining exercises microphone and controls. Captions need a speech service. | — | B |
| [HUDDLE-03](https://slack.com/help/articles/4402059015315-Use-huddles-in-Slack) | A second signed-in member receives an invitation. | — | B + S |
| [HUDDLE-04](https://slack.com/help/articles/4402059015315-Use-huddles-in-Slack) | The second member leaves and observes the end. | — | B |
| [CALL-01](https://docs.slack.dev/apis/web-api/using-the-calls-api/) | An app-registered call produces a joinable card. External media remains provider-owned. | — | B |

## [Canvases, lists, and workflows](11-canvases-lists-and-workflows.md)

| Slack reference | First-party behavior or evidence gap | Demo | Evidence |
| --- | --- | --- | --- |
| [CANVAS-01](https://slack.com/help/articles/203950418-Use-a-canvas-in-Slack) | A persisted canvas can be opened from the workspace and channel. | — | B + S |
| [CANVAS-02](https://slack.com/help/articles/203950418-Use-a-canvas-in-Slack) | Concurrent editing has a two-client test. | — | B |
| [LIST-01](https://slack.com/help/articles/27452748828179-Use-lists-in-Slack) | Creating and reopening a list has browser coverage. | — | B + S |
| [LIST-02](https://slack.com/help/articles/27452748828179-Use-lists-in-Slack) | Item editing is exercised. Verify assignment notifications separately. | — | B |
| [WORKFLOW-01](https://slack.com/help/articles/17542172840595-Build-a-workflow--Create-a-workflow-in-Slack/) | A published trigger can start a durable run. | — | B + S |
| [WORKFLOW-02](https://docs.slack.dev/reference/events/function_executed/) | Execution and app state have tests. Third-party steps require an installed app. | — | B + S |
| [WORKFLOW-03](https://slack.com/help/articles/17542172840595-Build-a-workflow--Create-a-workflow-in-Slack/) | Build, publish, and management paths have scenarios. | — | B + S |
| [WORKFLOW-04](https://slack.com/help/articles/17542172840595-Build-a-workflow--Create-a-workflow-in-Slack/) | Step conditions are exercised with matching and nonmatching inputs. | — | B |
| [WORKFLOW-05](https://slack.com/help/articles/17542172840595-Build-a-workflow--Create-a-workflow-in-Slack/) | Forms pause runs until submission and buttons confirm progress. | — | B |

## [Administration and Slack Connect](12-administration-and-slack-connect.md)

| Slack reference | First-party behavior or evidence gap | Demo | Evidence |
| --- | --- | --- | --- |
| [ADMIN-01](https://slack.com/help/articles/360018112273-Roles-in-Slack) | Invitation requests and admin surfaces use different session roles. | — | B + S |
| [GROUP-01](https://slack.com/help/articles/212906697-Create-and-edit-user-groups) | Admin create, edit, add, remove, deactivate and reactivate are exercised. Automatic default-channel enrollment is still a gap. | Create and edit a roster, mention and invite by handle | B + S |
| [ADMIN-02](https://docs.slack.dev/enterprise/) | Policy updates have browser and service checks. Device enforcement needs a native client. | — | B |
| [ADMIN-05](https://slack.com/help/articles/203457187-Customize-message-and-file-retention-policies) | Retention policy is visible to an eligible administrator. Cleanup needs a worker. | — | B |
| [ADMIN-03](https://docs.slack.dev/enterprise/) | Audit and analytics are exercised as an administrator. | — | B |
| [ADMIN-04](https://slack.com/help/articles/222386767-Manage-app-approval-for-your-workspace) | App administration is role-gated. Test approval policy separately from bot access. | — | B + S |
| [CONNECT-01](https://slack.com/help/articles/115004151203-Slack-Connect-guide--Work-with-external-organizations) | The details panel distinguishes an invitation from a connection. | — | B + S |
| [CONNECT-02](https://slack.com/help/articles/115004151203-Slack-Connect-guide--Work-with-external-organizations) | End-to-end approval needs independently authenticated organizations. | — | — |
| [CONNECT-03](https://slack.com/help/articles/115004151203-Slack-Connect-guide--Work-with-external-organizations) | Connected organizations are named. External group DMs are absent. | — | B |

## [Accessibility, responsive layout, and resilience](13-accessibility-responsive-and-resilience.md)

| Slack reference | First-party behavior or evidence gap | Demo | Evidence |
| --- | --- | --- | --- |
| [A11Y-01](https://slack.com/help/articles/4455747966739-Accessibility-in-Slack) | Keyboard scenarios cover the shell, dialogs, composer and actions. | Keyboard focus, Escape and buttons | B + S |
| [A11Y-02](https://slack.com/help/articles/360000411963-Use-Slack-with-a-screen-reader) | Semantic checks cannot substitute for manual screen-reader testing. | Named controls, dialog focus and status regions | B + S |
| [A11Y-03](https://slack.com/help/articles/4455747966739-Accessibility-in-Slack) | Forced colors and focus have browser checks. Media captioning remains open. | Theme and contrast checks | B |
| [RESPONSIVE-01](https://slack.com/help/articles/4455747966739-Accessibility-in-Slack) | Narrow scenarios cover multiple surfaces. They do not prove every journey at every zoom. | 320px phone scenarios | B |
| [RESILIENCE-01](https://docs.slack.dev/apis/events-api/) | Live updates after submission and reconnect have browser coverage. | Chat works offline after load | B |
| [RESILIENCE-02](https://docs.slack.dev/apis/events-api/) | Repeated submission during a slow request is exercised. Cold wake needs deployment evidence. | — | B |
| [RESILIENCE-03](https://docs.slack.dev/apis/events-api/) | Multi-client tests and process-loss tests exercise different layers. | Reload resumes pending events | B |
| [RESILIENCE-04](https://slack.com/help/articles/4455747966739-Accessibility-in-Slack) | A failed post keeps its content and reports a recoverable error. | Invalid input and unavailable storage feedback | B |
