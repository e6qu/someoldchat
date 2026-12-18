#!/bin/sh

set -eu
# Byte-oriented normalization must not produce locale decoding warnings.
export LC_ALL=C

work=$(mktemp -d "${TMPDIR:-/tmp}/sameoldchat-external-contracts.XXXXXX")
cleanup() {
	rm -rf "$work"
}
trap cleanup EXIT HUP INT TERM

# fetch saves a page as plain text. A page Slack removed or moved is reported
# by URL and counted as a failure, and the run continues with an empty page so
# every assertion against it is reported too: a dropped source is a contract
# change to adopt, not a reason to stop looking at the rest.
fetch() {
	raw="$2.raw"
	if ! curl --fail --silent --show-error --location --compressed \
		--retry 4 --retry-all-errors --connect-timeout 15 --max-time 45 \
		--user-agent 'sameoldchat-contract-qualification/1.0' --output "$raw" "$1"; then
		echo "official Slack source unavailable: $1" >&2
		failures=$((failures + 1))
		: >"$2"
		rm -f "$raw"
		return 0
	fi
	# Empty HTML comments can split a label from its punctuation.
	sed -e 's/<!--[[:space:]]*-->//g' -e 's/<[^>]*>/ /g' -e 's/&nbsp;/ /g' -e 's/&#160;/ /g' -e "s/&#39;/'/g" -e 's/&amp;/\\&/g' "$raw" |
		tr '\n\r\t\302\240' '     ' |
		sed -e 's/  */ /g' >"$2"
	mv "$raw" "$2.page"
}

# closest_sentences prints the three sentences of a fetched page that share the
# most words with the expected text, so a reworded source shows its current
# wording in the CI log instead of only reporting that the old one is gone.
closest_sentences() {
	awk -v expected="$2" '
		function words(text, set,    count, list, i, word) {
			count = split(tolower(text), list, /[^a-z0-9]+/)
			for (i = 1; i <= count; i++) {
				word = list[i]
				if (length(word) > 3) {
					set[word] = 1
				}
			}
		}
		BEGIN { RS = "[.!?] " ; words(expected, wanted) }
		{
			delete seen
			words($0, seen)
			score = 0
			for (word in seen) {
				if (word in wanted) {
					score++
				}
			}
			if (score > 0) {
				printf "%d\t%s\n", score, substr($0, 1, 300)
			}
		}
	' "$1" | sort -rn | head -3 | cut -f2- | sed 's/^/  closest: /' >&2
}

assert_contains() {
	if ! grep -F "$2" "$1" >/dev/null; then
		echo "official Slack source no longer supports contract assertion: $3" >&2
		echo "source: $4" >&2
		echo "expected: $2" >&2
		closest_sentences "$1" "$2"
		keep_changed_page "$1"
		failures=$((failures + 1))
		return 0
	fi
	assertions=$((assertions + 1))
}

# keep_changed_page saves the page an assertion no longer finds its text in,
# so the change is adopted from Slack's current wording, printed by the CI job
# as article text, rather than from the three closest sentences alone. A page
# is saved once however many of its assertions fail.
keep_changed_page() {
	[ -n "${SAMEOLDCHAT_REFERENCE_CAPTURE:-}" ] && [ -f "$1.page" ] || return 0
	mkdir -p "$SAMEOLDCHAT_REFERENCE_CAPTURE/help"
	kept="$SAMEOLDCHAT_REFERENCE_CAPTURE/help/$(basename "$1")"
	[ -f "$kept" ] || cp "$1.page" "$kept"
}

assertions=0
failures=0
sign_in_url='https://slack.com/help/articles/212681477-Sign-in-to-Slack'
threads_url='https://slack.com/help/articles/115000769927-Use-threads-to-organize-discussions'
edit_message_url='https://slack.com/help/articles/202395258-Edit-or-delete-messages'
keyboard_url='https://slack.com/help/articles/201374536-Slack-keyboard-shortcuts-and-commands'
keyboard_navigation_url='https://slack.com/help/articles/115003340723-Navigate-Slack-with-your-keyboard'
dm_url='https://slack.com/help/articles/212281468-Understand-direct-messages'
add_dm_url='https://slack.com/help/articles/1500002969782-Add-people-to-a-direct-message'
convert_dm_url='https://slack.com/help/articles/217555437-Convert-a-group-direct-message-to-a-private-channel'
close_dm_api_url='https://docs.slack.dev/reference/methods/conversations.close/'
message_url='https://slack.com/help/articles/201457107-Send-and-read-messages'
clip_url='https://slack.com/help/articles/4406235165587-Record-audio-and-video-clips-in-Slack'
mention_url='https://slack.com/help/articles/205240127-Use-mentions-in-Slack'
notify_permissions_url='https://slack.com/help/articles/115004855143-Manage-who-can-notify-a-channel-or-workspace'
apps_guide_url='https://slack.com/help/articles/360001537467'
user_group_url='https://slack.com/help/articles/212906697-Create-and-edit-user-groups'
user_group_object_url='https://docs.slack.dev/reference/objects/usergroup-object'
emoji_help_url='https://slack.com/help/articles/202931348-Use-emoji-and-reactions'
emoji_list_url='https://docs.slack.dev/reference/methods/emoji.list/'
message_formatting_url='https://docs.slack.dev/messaging/formatting-message-text/'
search_url='https://slack.com/help/articles/202528808-Search-in-Slack'
slack_updates_url='https://slack.com/help/articles/115004846068-Slack-updates-and-changes/'
search_messages_url='https://docs.slack.dev/reference/methods/search.messages/'
search_files_url='https://docs.slack.dev/reference/methods/search.files/'
search_all_url='https://docs.slack.dev/reference/methods/search.all/'
file_url='https://slack.com/help/articles/201330736-Add-files-to-Slack'
slash_url='https://docs.slack.dev/interactivity/implementing-slash-commands/'
manifest_url='https://docs.slack.dev/reference/app-manifest/'
oauth_url='https://docs.slack.dev/authentication/installing-with-oauth/'
status_url='https://slack.com/help/articles/201864558-Set-your-Slack-status-and-availability'
profile_set_url='https://docs.slack.dev/reference/methods/users.profile.set/'
presence_url='https://docs.slack.dev/reference/methods/users.setPresence/'
get_presence_url='https://docs.slack.dev/reference/methods/users.getPresence/'
notification_url='https://slack.com/help/articles/201355156-Configure-your-Slack-notifications'
conversation_notification_url='https://slack.com/help/articles/360056534254-Manage-notifications-for-specific-channels-and-direct-messages'
dnd_url='https://slack.com/help/articles/214908388-Pause-notifications-with-Do-Not-Disturb'
huddle_url='https://slack.com/help/articles/4402059015315-Use-huddles-in-Slack'
canvas_url='https://slack.com/help/articles/203950418-Use-a-canvas-in-Slack'
conversation_canvas_api_url='https://docs.slack.dev/reference/methods/conversations.canvases.create/'
datastore_query_url='https://docs.slack.dev/tools/deno-slack-sdk/guides/retrieving-items-from-a-datastore/'
events_api_url='https://docs.slack.dev/apis/events-api/'
list_url='https://slack.com/help/articles/27452748828179-Use-lists-in-Slack'
workflow_url='https://slack.com/help/articles/17542172840595-Build-a-workflow--Create-a-workflow-in-Slack/'
workflow_manage_url='https://slack.com/help/articles/15363614064275-Manage-workflows-in-Slack'
function_executed_url='https://docs.slack.dev/reference/events/function_executed/'
workflow_steps_url='https://docs.slack.dev/reference/methods/functions.workflows.steps.list/'
workflow_responses_export_url='https://docs.slack.dev/reference/methods/functions.workflows.steps.responses.export/'
roles_url='https://slack.com/help/articles/360018112273-Roles-in-Slack'
connect_url='https://slack.com/help/articles/360035092414-What-is-Slack-Connect'
accessibility_url='https://slack.com/help/articles/4455747966739-Accessibility-in-Slack'
screen_reader_url='https://slack.com/help/articles/360000411963-Use-Slack-with-a-screen-reader'
reminder_help_url='https://slack.com/help/articles/208423427-Set-a-reminder'
later_help_url='https://slack.com/help/articles/360042650274-Save-messages-and-files-for-later'
activity_help_url='https://slack.com/help/articles/19693583638803-Get-your-work-done-from-the-Activity-view'
activity_work_url='https://slack.com/help/articles/19693583638803-Get-your-work-done-from-the-Activity-view'
app_home_url='https://docs.slack.dev/surfaces/app-home/'
shortcuts_url='https://docs.slack.dev/interactivity/implementing-shortcuts/'
interactions_url='https://docs.slack.dev/interactivity/handling-user-interaction/'
request_auth_url='https://docs.slack.dev/reference/methods/apps.user.connection.requestAuth/'
manager_url='https://docs.slack.dev/reference/methods/apps.disconnectManager/'
todos_url='https://docs.slack.dev/reference/methods/todos.list/'
channel_report_url='https://docs.slack.dev/reference/methods/admin.analytics.channels.metadata/'
reminder_api_url='https://docs.slack.dev/reference/methods/reminders.add/'
reminder_list_api_url='https://docs.slack.dev/reference/methods/reminders.list/'
later_api_url='https://docs.slack.dev/changelog/2023-07-its-later-already-for-stars-and-reminders/'
conversation_join_url='https://docs.slack.dev/reference/methods/conversations.join/'
conversation_invite_url='https://docs.slack.dev/reference/methods/conversations.invite/'
schedule_api_url='https://docs.slack.dev/messaging/sending-and-scheduling-messages/'
rtm_start_url='https://docs.slack.dev/reference/methods/rtm.start/'
team_preferences_url='https://docs.slack.dev/reference/methods/team.preferences.list/'
auth_teams_url='https://docs.slack.dev/reference/methods/auth.teams.list/'

fetch "$sign_in_url" "$work/sign-in.html"
fetch "$threads_url" "$work/threads.html"
fetch "$edit_message_url" "$work/edit-message.html"
fetch "$keyboard_url" "$work/keyboard.html"
fetch "$keyboard_navigation_url" "$work/keyboard-navigation.html"
fetch "$dm_url" "$work/dm.html"
fetch "$add_dm_url" "$work/add-dm.html"
fetch "$convert_dm_url" "$work/convert-dm.html"
fetch "$close_dm_api_url" "$work/conversations-close.html"
fetch "$message_url" "$work/messages.html"
fetch "$clip_url" "$work/clips.html"
fetch "$mention_url" "$work/mentions.html"
fetch "$notify_permissions_url" "$work/notify-permissions.html"
fetch "$apps_guide_url" "$work/apps-guide.html"
fetch "$user_group_url" "$work/user-groups.html"
fetch "$user_group_object_url" "$work/user-group-object.html"
fetch "$emoji_help_url" "$work/emoji-help.html"
fetch "$emoji_list_url" "$work/emoji-list.html"
fetch "$message_formatting_url" "$work/message-formatting.html"
fetch "$search_url" "$work/search.html"
fetch "$slack_updates_url" "$work/slack-updates.html"
fetch "$search_messages_url" "$work/search-messages.html"
fetch "$search_files_url" "$work/search-files.html"
fetch "$search_all_url" "$work/search-all.html"
fetch "$file_url" "$work/files.html"
fetch "$slash_url" "$work/slash.html"
fetch "$manifest_url" "$work/manifest.html"
fetch "$oauth_url" "$work/oauth.html"
fetch "$status_url" "$work/status.html"
fetch "$profile_set_url" "$work/users-profile-set.html"
fetch "$presence_url" "$work/user-presence.html"
fetch "$get_presence_url" "$work/get-presence.html"
fetch "$notification_url" "$work/notifications.html"
fetch "$conversation_notification_url" "$work/conversation-notifications.html"
fetch "$dnd_url" "$work/dnd.html"
fetch "$huddle_url" "$work/huddles.html"
fetch "$canvas_url" "$work/canvas.html"
fetch "$conversation_canvas_api_url" "$work/conversation-canvas-api.html"
fetch "$datastore_query_url" "$work/datastore-query.html"
fetch "$events_api_url" "$work/events-api.html"
fetch "$list_url" "$work/list.html"
fetch "$workflow_url" "$work/workflow.html"
fetch "$workflow_manage_url" "$work/workflow-manage.html"
fetch "$function_executed_url" "$work/function-executed.html"
fetch "$workflow_steps_url" "$work/workflow-steps.html"
fetch "$workflow_responses_export_url" "$work/workflow-responses-export.html"
fetch "$roles_url" "$work/roles.html"
fetch "$connect_url" "$work/connect.html"
fetch "$accessibility_url" "$work/accessibility.html"
fetch "$screen_reader_url" "$work/screen-reader.html"
fetch "$reminder_help_url" "$work/reminders.html"
fetch "$later_help_url" "$work/later.html"
fetch "$activity_help_url" "$work/activity.html"
fetch "$activity_work_url" "$work/activity-work.html"
fetch "$app_home_url" "$work/app_home.html"
fetch "$shortcuts_url" "$work/shortcuts.html"
fetch "$interactions_url" "$work/interactions.html"
fetch "$request_auth_url" "$work/request_auth.html"
fetch "$manager_url" "$work/manager.html"
fetch "$todos_url" "$work/todos.html"
fetch "$channel_report_url" "$work/channel_report.html"
fetch "$reminder_api_url" "$work/reminders-add.html"
fetch "$reminder_list_api_url" "$work/reminders-list.html"
fetch "$later_api_url" "$work/later-api.html"
fetch "$conversation_join_url" "$work/conversations-join.html"
fetch "$conversation_invite_url" "$work/conversations-invite.html"
fetch "$schedule_api_url" "$work/scheduling-api.html"
fetch "$rtm_start_url" "$work/rtm-start.html"
fetch "$team_preferences_url" "$work/team-preferences.html"
fetch "$auth_teams_url" "$work/auth-teams.html"

assert_contains "$work/sign-in.html" 'Sign in to your workspace' \
	'[AUTH-01] workspace sign-in is an explicit first-party journey' "$sign_in_url"
assert_contains "$work/keyboard.html" 'Mark a message as unread' \
	'[MSG-02] a modifier click marks a message unread' "$keyboard_url"
assert_contains "$work/keyboard-navigation.html" 'to move focus to the first unread message' \
	'[MSG-02] a shortcut focuses the first unread message' "$keyboard_navigation_url"
assert_contains "$work/keyboard-navigation.html" 'To open the Message Actions menu' \
	'[ACT-01] keyboard users can open message actions' "$keyboard_navigation_url"
assert_contains "$work/edit-message.html" 'any member can edit their messages' \
	'[MSG-03] authors can edit by default' "$edit_message_url"
assert_contains "$work/edit-message.html" 'Delete a message' \
	'[MSG-04] Slack supports deleting messages' "$edit_message_url"
assert_contains "$work/threads.html" 'Threads with unread replies will appear at the top' \
	'[THREAD-01] unread threads come first' "$threads_url"
assert_contains "$work/threads.html" 'Send reply to this channel' \
	'[THREAD-02] a reply can be sent to the channel after posting' "$threads_url"
assert_contains "$work/keyboard.html" 'Start a search' \
	'[SEARCH-01] global search has an official keyboard shortcut' "$keyboard_url"
assert_contains "$work/keyboard.html" 'Search in the current conversation' \
	'[SEARCH-03] current-conversation search has a distinct shortcut' "$keyboard_url"
assert_contains "$work/keyboard-navigation.html" 'Type the name of a channel or person into the search field' \
	'[NAV-03] the conversation switcher searches both channels and people' "$keyboard_navigation_url"
assert_contains "$work/dm.html" 'up to nine people' \
	'[DM-02] group DM participant limit' "$dm_url"
assert_contains "$work/dm.html" 'give group DMs a name' \
	'[DM-02] group DMs have a naming journey' "$dm_url"
assert_contains "$work/dm.html" 'see a list of your direct messages' \
	'[DM-01] DMs have a dedicated first-party surface' "$dm_url"
assert_contains "$work/dm.html" 'search for a specific conversation' \
	'[DM-01 DM-04] direct conversations remain searchable' "$dm_url"
assert_contains "$work/add-dm.html" 'conversation history you choose to include is moved to a new group DM' \
	'[DM-03] adding DM participants creates a new conversation with selected history' "$add_dm_url"
assert_contains "$work/add-dm.html" 'Members of the DM will be notified automatically with a message posted to the relevant conversations' \
	'[DM-03] adding DM participants posts notices to both relevant conversations' "$add_dm_url"
assert_contains "$work/add-dm.html" 'select them from the list and click Next' \
	'[DM-03] desktop participant selection precedes the history step' "$add_dm_url"
assert_contains "$work/add-dm.html" 'Select an option to Include conversation history' \
	'[DM-03] desktop history selection is a distinct step' "$add_dm_url"
assert_contains "$work/add-dm.html" 'Click Done and select Confirm' \
	'[DM-03] desktop history selection is reviewed before confirmation' "$add_dm_url"
assert_contains "$work/convert-dm.html" 'messages and files from the DM will be visible to any new members' \
	'[DM-05] converting a group DM preserves its content for future members' "$convert_dm_url"
assert_contains "$work/convert-dm.html" 'Members of the group DM will be notified about the move in a message posted to the new channel' \
	'[DM-05] converting a group DM posts the move notice in the resulting channel' "$convert_dm_url"
assert_contains "$work/convert-dm.html" 'By default, all members and Multi-Channel Guests' \
	'[DM-05] full members and multi-channel guests may convert by default' "$convert_dm_url"
assert_contains "$work/convert-dm.html" 'Select the Settings tab' \
	'[DM-05] conversion begins in group DM settings' "$convert_dm_url"
assert_contains "$work/convert-dm.html" 'Click Change to a private channel' \
	'[DM-05] conversion uses Slack current action label' "$convert_dm_url"
assert_contains "$work/convert-dm.html" 'Enter a name for the new channel' \
	'[DM-05] conversion requires a channel name' "$convert_dm_url"
assert_contains "$work/convert-dm.html" 'Click Change to Private' \
	'[DM-05] conversion uses Slack current confirmation label' "$convert_dm_url"
assert_contains "$work/conversations-close.html" 'channel was already closed the response will include' \
	'[DM-04] a repeated conversations.close is an explicit no-op' "$close_dm_api_url"
assert_contains "$work/conversations-close.html" 'already_closed properties' \
	'[DM-04] a repeated conversations.close reports already_closed' "$close_dm_api_url"
assert_contains "$work/messages.html" 'automatically save as a draft' \
	'[DRAFT-01] unfinished composer text is saved as a draft' "$message_url"
assert_contains "$work/messages.html" 'add any attachments, emoji, mentions, or formatting' \
	'[DRAFT-01 COMP-01] the draft-capable composer includes attachments' "$message_url"
assert_contains "$work/messages.html" 'to schedule it for later' \
	'[SCHED-01] the attachment-capable first-party composer proceeds to the schedule action' "$message_url"
assert_contains "$work/files.html" 'Drag and drop up to 10 files into the Slack message field' \
	'[DRAFT-01 FILE-01] Slack stages up to ten files in the message field before send' "$file_url"
assert_contains "$work/messages.html" 'Manage draft, scheduled, and sent messages' \
	'[DRAFT-02] Drafts and sent is the current aggregate work surface' "$message_url"
assert_contains "$work/messages.html" 'edit, reschedule, send, cancel, or delete it' \
	'[SCHED-02] scheduled items expose the current management actions' "$message_url"
assert_contains "$work/clips.html" 'up to five minutes long' \
	'[COMP-01] audio and video clips have a five-minute limit' "$clip_url"
assert_contains "$work/clips.html" "add a message if you'd like" \
	'[COMP-01] a recorded clip may be staged with composer text before send' "$clip_url"
assert_contains "$work/clips.html" 'same retention policy as other files' \
	'[COMP-01] clips use the ordinary durable file lifecycle' "$clip_url"
assert_contains "$work/apps-guide.html" 'added to individual channels' \
	'[APP-10] channel integrations control app membership' "$apps_guide_url"
assert_contains "$work/user-groups.html" 'add multiple people to channels at once' \
	'[GROUP-01 CONV-03] user groups can be selected in channel invitations' "$user_group_url"
assert_contains "$work/user-groups.html" "you'll notify everyone in the group" \
	'[COMP-03 ACTIVITY-01] a user-group handle notifies every eligible member' "$user_group_url"
assert_contains "$work/user-groups.html" 'unable to mention its handle' \
	'[COMP-03] a deactivated user group is not mentionable' "$user_group_url"
assert_contains "$work/message-formatting.html" '!subteam^' \
	'[COMP-03] app-published user-group mentions use Slack subteam transport syntax' "$message_formatting_url"
assert_contains "$work/mentions.html" 'receive a notification in their Activity feed' \
	'[COMP-03 ACTIVITY-01] public-channel mentions can notify members before they join' "$mention_url"
assert_contains "$work/notify-permissions.html" 'at least six members' \
	'[COMP-01] @channel, @here and @everyone ask for confirmation in a channel of at least six members' "$notify_permissions_url"
assert_contains "$work/user-group-object.html" 'value used to notify group members via a mention' \
	'[COMP-03] the usergroup handle is the mentionable value' "$user_group_object_url"
assert_contains "$work/user-group-object.html" 'is_subteam' \
	'[COMP-03] current usergroup objects identify their subteam shape' "$user_group_object_url"
assert_contains "$work/emoji-help.html" 'using a : colon followed by the code or emoji alias' \
	'[COMP-03] colon codes are a documented Slack composer entry point' "$emoji_help_url"
assert_contains "$work/emoji-help.html" 'browse categories' \
	'[COMP-03 ACT-02] the emoji picker supports category browsing' "$emoji_help_url"
assert_contains "$work/emoji-help.html" 'Click the Add reaction icon and select an option.' \
	'[ACT-02] Slack exposes reactions from a message action' "$emoji_help_url"
assert_contains "$work/emoji-list.html" 'include_categories' \
	'[COMP-03 ACT-02] emoji.list accepts the current category projection argument' "$emoji_list_url"
assert_contains "$work/emoji-list.html" 'Include a list of categories for Unicode emoji' \
	'[COMP-03 ACT-02] emoji.list category projection is Unicode emoji metadata' "$emoji_list_url"
assert_contains "$work/message-formatting.html" 'The list of supported emoji are taken from' \
	'[COMP-03 ACT-02] Slack names the upstream standard emoji dataset' "$message_formatting_url"
assert_contains "$work/scheduling-api.html" 'delete the old message and then' \
	'[SCHED-02] the public Web API updates by delete plus schedule rather than an invented update method' "$schedule_api_url"
assert_contains "$work/scheduling-api.html" 'Messages can only be scheduled up to 120 days in advance' \
	'[SCHED-01] the public scheduling window is 120 days' "$schedule_api_url"
assert_contains "$work/rtm-start.html" 'after September 27, 2022 now get the response from that method instead' \
	'[API] current rtm.start is the deprecated rtm.connect-compatible alias' "$rtm_start_url"
assert_contains "$work/team-preferences.html" 'display_real_names' \
	'[API] team.preferences.list returns workspace policy fields' "$team_preferences_url"
assert_contains "$work/team-preferences.html" 'disable_file_uploads' \
	'[API] team.preferences.list exposes the file-upload policy' "$team_preferences_url"
assert_contains "$work/auth-teams.html" 'full list of workspaces your org-wide app has been approved for' \
	'[API] auth.teams.list is scoped to the authenticated app approvals' "$auth_teams_url"
assert_contains "$work/auth-teams.html" 'positive integer no larger than 1000' \
	'[API] auth.teams.list enforces the published page bound' "$auth_teams_url"
assert_contains "$work/auth-teams.html" 'include_icon' \
	'[API] auth.teams.list can project persisted workspace icons' "$auth_teams_url"
assert_contains "$work/search.html" 'switch between result types' \
	'[SEARCH-01] desktop search result types' "$search_url"
assert_contains "$work/search.html" 'select a recent search if you' \
	'[SEARCH-01] search exposes recent-query suggestions' "$search_url"
assert_contains "$work/slack-updates.html" 'Slack will show you related channels, members, and file matches' \
	'[SEARCH-01] typed suggestions resolve to real channels, members, and files' "$slack_updates_url"
assert_contains "$work/search.html" 'in:#team-marketing from:@Sara' \
	'[SEARCH-02] search modifiers can be combined' "$search_url"
assert_contains "$work/search.html" 'using hasmy::eyes:' \
	'[SEARCH-02] search distinguishes reactions added by the current member' "$search_url"
assert_contains "$work/search.html" 'partial word with at least three characters' \
	'[SEARCH-02] search supports documented prefix matching' "$search_url"
assert_contains "$work/search.html" 'Messages , Files , People , Channels , or Canvases' \
	'[SEARCH-01 SEARCH-02] search switches among current result types' "$search_url"
assert_contains "$work/search.html" 'typing ⌘ F on a Mac' \
	'[SEARCH-03] macOS current-conversation search shortcut' "$search_url"
assert_contains "$work/search.html" 'Ctrl F on Windows or Linux' \
	'[SEARCH-03] Windows and Linux current-conversation search shortcut' "$search_url"
assert_contains "$work/search-messages.html" 'User token: search:read' \
	'[SEARCH-01] search.messages requires search:read for user tokens' "$search_messages_url"
assert_contains "$work/search-messages.html" 'Maximum of 100' \
	'[SEARCH-02] search.messages page size is bounded at 100' "$search_messages_url"
assert_contains "$work/search-files.html" 'max count value is 100' \
	'[SEARCH-02 FILE-04] search.files count and page bounds' "$search_files_url"
assert_contains "$work/search-all.html" 'search both messages and files in a single call' \
	'[SEARCH-01 FILE-04] search.all combines the two legacy result collections' "$search_all_url"
assert_contains "$work/files.html" 'files up to 1GB in size' \
	'[FILE-03] current hosted file size limit' "$file_url"
assert_contains "$work/files.html" 'Drag and drop up to 10 files' \
	'[FILE-01] current composer file count and drag entry point' "$file_url"
assert_contains "$work/slash.html" '3000 milliseconds' \
	'[APP-05] slash commands require a three-second acknowledgement' "$slash_url"
assert_contains "$work/manifest.html" 'features.slash_commands[].should_escape' \
	'[APP-05] slash command entity escaping is manifest-controlled' "$manifest_url"
assert_contains "$work/oauth.html" 'requesting scopes, waiting for a user to give their approval, and exchanging a temporary authorization code' \
	'[APP-02] Slack OAuth installation sequence' "$oauth_url"
assert_contains "$work/oauth.html" 'token rotation' \
	'[APP-02] Slack OAuth supports expiring access and refresh token rotation' "$oauth_url"
assert_contains "$work/conversations-join.html" 'channels:join' \
	'[APP-02 CONV-01] installed bot tokens join public channels with channels:join' "$conversation_join_url"
assert_contains "$work/status.html" 'Remove status after...' \
	'[STATUS-01] status supports an explicit clear time' "$status_url"
assert_contains "$work/status.html" 'away after 30 minutes of desktop inactivity' \
	'[STATUS-02] desktop automatic availability transition' "$status_url"
assert_contains "$work/get-presence.html" "auto_away will be true if our servers haven't detected any activity from the user in the last 10 minutes" \
	'[STATUS-02] users.getPresence auto_away interval' "$get_presence_url"
assert_contains "$work/status.html" 'schedule up to five statuses at a time' \
	'[STATUS-03] future statuses have a five-item first-party limit' "$status_url"
assert_contains "$work/status.html" 'Choose a start and end time' \
	'[STATUS-03] scheduled status duration has explicit start and end instants' "$status_url"
assert_contains "$work/status.html" 'view, edit, or cancel a status before it starts' \
	'[STATUS-03] scheduled statuses remain manageable before their start' "$status_url"
assert_contains "$work/users-profile-set.html" 'status_expiration' \
	'[STATUS-01] users.profile.set carries the Unix status expiration' "$profile_set_url"
assert_contains "$work/user-presence.html" 'Either auto or away' \
	'[STATUS-02] users.setPresence stores manual auto or away rather than active' "$presence_url"
assert_contains "$work/notifications.html" 'Everything or Mentions and direct messages' \
	'[NOTIFY-01] workspace notification trigger choices' "$notification_url"
assert_contains "$work/notifications.html" 'only exact matches will trigger notifications' \
	'[NOTIFY-01] channel keywords use exact case-insensitive matching' "$notification_url"
assert_contains "$work/notifications.html" "Keywords in messages sent in threads you're not following won't trigger a notification" \
	'[NOTIFY-01] channel keywords trigger only from threads the member follows' "$notification_url"
assert_contains "$work/notifications.html" 'Channels with notifications set to “All new posts”' \
	'[NOTIFY-01 ACTIVITY-01] all-post channels can be included in Activity' "$notification_url"
assert_contains "$work/conversation-notifications.html" 'All new posts' \
	'[NOTIFY-02] channels and group DMs expose all-post conversation overrides' "$conversation_notification_url"
assert_contains "$work/conversation-notifications.html" 'Just mentions' \
	'[NOTIFY-02] channels and group DMs expose mention-only conversation overrides' "$conversation_notification_url"
assert_contains "$work/conversation-notifications.html" 'Follow every thread' \
	'[NOTIFY-02 ACTIVITY-01] conversation settings support following every thread' "$conversation_notification_url"
assert_contains "$work/conversation-notifications.html" 'Exceptions to the defaults' \
	'[NOTIFY-02] preference UI lists conversation exceptions' "$conversation_notification_url"
assert_contains "$work/dnd.html" 'set a notification schedule' \
	'[NOTIFY-03] notification pause schedules are first-party behavior' "$dnd_url"
assert_contains "$work/dnd.html" 'override this setting to notify you about an urgent message once per day' \
	'[NOTIFY-03] urgent DM notification override is bounded' "$dnd_url"
assert_contains "$work/huddles.html" 'maximum of two participants' \
	'[HUDDLE-03] free-plan huddle participant limit' "$huddle_url"
assert_contains "$work/huddles.html" 'up to 50 participants' \
	'[HUDDLE-03] paid-plan huddle participant limit' "$huddle_url"
assert_contains "$work/huddles.html" 'Google Chrome' \
	'[HUDDLE-01] huddle browser support is explicitly bounded' "$huddle_url"
assert_contains "$work/canvas.html" 'Add a canvas as a tab' \
	'[CANVAS-01] conversations add an existing or newly created canvas as a tab' "$canvas_url"
assert_contains "$work/conversation-canvas-api.html" 'channel.properties.canvas' \
	'[CANVAS-01] a singular channel canvas is projected by conversations.info' "$conversation_canvas_api_url"
assert_contains "$work/conversation-canvas-api.html" 'Access is tied to channel access.' \
	'[CANVAS-01] channel-canvas access inherits channel access' "$conversation_canvas_api_url"
assert_contains "$work/datastore-query.html" 'maximum number of entries to return, 1-1000' \
	'[WORKFLOW-02] hosted datastore query evaluates bounded pages' "$datastore_query_url"
assert_contains "$work/datastore-query.html" 'filters are applied post-hoc' \
	'[WORKFLOW-02] hosted datastore query filters after scan evaluation' "$datastore_query_url"
assert_contains "$work/datastore-query.html" 'BETWEEN ... AND' \
	'[WORKFLOW-02] hosted datastore query supports the documented comparison grammar' "$datastore_query_url"
assert_contains "$work/datastore-query.html" 'paginate through your datastore and sum up the count' \
	'[WORKFLOW-02] hosted datastore count spans every scan page' "$datastore_query_url"
assert_contains "$work/datastore-query.html" 'filters are applied post-hoc' \
	'[ADMIN-04] app administration exposes persisted hosted data without changing Slack query semantics' "$datastore_query_url"
assert_contains "$work/events-api.html" 'retrying a failed request up to 3 times' \
	'[APP-08] Events API delivery has a bounded retry lifecycle' "$events_api_url"
assert_contains "$work/events-api.html" 'second retry will be attempted after 1 minute' \
	'[APP-08] Events API retry state records the one-minute backoff' "$events_api_url"
assert_contains "$work/events-api.html" 'third and final retry will be sent after 5 minutes' \
	'[APP-08] Events API retry state records the five-minute final backoff' "$events_api_url"
assert_contains "$work/list.html" 'create a list' \
	'[LIST-01] lists have a current first-party creation journey' "$list_url"
assert_contains "$work/workflow.html" 'Workflow Builder' \
	'[WORKFLOW-03] workflow creation is a current first-party surface' "$workflow_url"
assert_contains "$work/workflow.html" 'From a link' \
	'[WORKFLOW-01] a shared link is a current workflow trigger' "$workflow_url"
assert_contains "$work/workflow.html" 'From a webhook' \
	'[WORKFLOW-01] an external webhook is a current workflow trigger' "$workflow_url"
assert_contains "$work/workflow.html" 'On a schedule' \
	'[WORKFLOW-01] a recurring schedule is a current workflow trigger' "$workflow_url"
assert_contains "$work/workflow.html" 'When a message is posted' \
	'[WORKFLOW-01] message keywords are a current workflow trigger' "$workflow_url"
assert_contains "$work/workflow.html" 'When an emoji reaction is used' \
	'[WORKFLOW-01] emoji reactions are a current workflow trigger' "$workflow_url"
assert_contains "$work/workflow.html" 'will occur in the order you specify' \
	'[WORKFLOW-02] workflow steps execute in configured order' "$workflow_url"
assert_contains "$work/workflow.html" 'Variables allow the workflow to use information from previous steps' \
	'[WORKFLOW-02] workflow variables carry prior information' "$workflow_url"
assert_contains "$work/workflow.html" 'add others as workflow managers' \
	'[WORKFLOW-03] workflow ownership is not restricted to one creator' "$workflow_url"
assert_contains "$work/workflow.html" 'Who can find and use this workflow?' \
	'[WORKFLOW-03] workflow discovery and execution have configurable access' "$workflow_url"
assert_contains "$work/workflow-manage.html" 'you can unpublish it' \
	'[WORKFLOW-03] unpublishing makes a workflow unavailable' "$workflow_manage_url"
assert_contains "$work/workflow-manage.html" 'generate a .CSV file' \
	'[WORKFLOW-03] workflow administration can export published workflows' "$workflow_manage_url"
assert_contains "$work/function-executed.html" 'bot_access_token' \
	'[WORKFLOW-02] function execution supplies its scoped bot credential' "$function_executed_url"
assert_contains "$work/function-executed.html" 'No scopes required!' \
	'[WORKFLOW-02] function execution delivery does not require an event scope' "$function_executed_url"
assert_contains "$work/function-executed.html" 'event will be dispatched for any function which belongs to your app' \
	'[WORKFLOW-02] app-owned functions receive execution callbacks without a manifest event subscription' "$function_executed_url"
assert_contains "$work/function-executed.html" 'Fx' \
	'[WORKFLOW-02] function execution uses an Fx identity' "$function_executed_url"
assert_contains "$work/function-executed.html" 'Wx' \
	'[WORKFLOW-02] workflow execution uses a Wx identity' "$function_executed_url"
assert_contains "$work/workflow-steps.html" 'steps_versions' \
	'[WORKFLOW-02] function workflow-step listing returns versioned step usage' "$workflow_steps_url"
assert_contains "$work/workflow-responses-export.html" 'step_id' \
	'[WORKFLOW-03] form response export identifies the workflow step' "$workflow_responses_export_url"
assert_contains "$work/roles.html" 'Workspace Primary Owner' \
	'[ADMIN-01] workspace roles have distinct administrative authority' "$roles_url"
assert_contains "$work/connect.html" 'work alongside people from other companies' \
	'[CONNECT-01] Slack Connect is an external-organization journey' "$connect_url"
assert_contains "$work/connect.html" 'up to 250 organizations, including your own' \
	'[CONNECT-01] current Slack Connect channel organization capacity' "$connect_url"
assert_contains "$work/accessibility.html" 'keyboard' \
	'[A11Y-01] Slack documents keyboard accessibility as a product contract' "$accessibility_url"
assert_contains "$work/screen-reader.html" 'screen reader' \
	'[A11Y-02] Slack documents a dedicated screen-reader journey' "$screen_reader_url"

assert_contains "$work/reminders.html" 'Click the To-dos tab in your sidebar.' \
	'[REMIND-02] personal reminder creation starts in the To-dos tab' "$reminder_help_url"
assert_contains "$work/reminders.html" 'Remind me about this' \
	'[REMIND-01] message and file reminders use the message action' "$reminder_help_url"
assert_contains "$work/reminders.html" '/remind [#channel] [what] [when]' \
	'[REMIND-03] channel reminder slash-command grammar' "$reminder_help_url"
assert_contains "$work/reminders.html" "Reminders in channels can’t be edited, but you can delete and recreate them" \
	'[REMIND-03] channel reminders are delete-and-recreate' "$reminder_help_url"
assert_contains "$work/reminders.html" 'A message that is only visible to you will appear' \
	'[REMIND-03] /remind list is private to the caller' "$reminder_help_url"
assert_contains "$work/reminders.html" '9 a.m. in your time zone' \
	'[REMIND-02] date-only reminder default is local 9 AM' "$reminder_help_url"
assert_contains "$work/reminders.html" 'Set a default time for reminder notifications' \
	'[REMIND-02] the default reminder time is a member preference' "$reminder_help_url"
assert_contains "$work/reminders.html" "Guests can't create channel reminders" \
	'[REMIND-02] guest reminder boundary' "$reminder_help_url"
assert_contains "$work/reminders.html" 'see a badge on the' \
	'[REMIND-04] due personal reminders badge To-dos and Activity' "$reminder_help_url"
assert_contains "$work/reminders.html" 'every Monday' \
	'[REMIND-03] channel reminders accept named weekday recurrence' "$reminder_help_url"
assert_contains "$work/activity.html" 'All of your personal reminders' \
	'[ACTIVITY-01 REMIND-04] current Activity includes personal reminders' "$activity_help_url"
assert_contains "$work/activity.html" 'select and clear or mark all notifications as read' \
	'[ACTIVITY-03] current Activity supports bulk read acknowledgement' "$activity_help_url"
assert_contains "$work/activity.html" 'Detailed layout gives you more context for each notification' \
	'[ACTIVITY-01] detailed and dense layouts are one feed presentation' "$activity_help_url"
assert_contains "$work/activity.html" 'any unread notifications you clear will also be marked as read' \
	'[ACTIVITY-03] clear hides and marks read atomically' "$activity_help_url"
assert_contains "$work/activity.html" "there’ll always be a record in the Cleared notifications filter" \
	'[ACTIVITY-03] cleared notifications remain recoverable' "$activity_help_url"
for activity_filter in \
	'DMs Any direct messages you receive' \
	'Mentions Messages where' \
	'Threads Replies to threads' \
	'Channels Messages in channels' \
	'Reactions Messages people reacted to' \
	'Invitations Notifications about channels' \
	'Apps Notifications from apps' \
	'Reminders All of your personal reminders' \
	'VIP Notifications from your VIPs'; do
	assert_contains "$work/activity.html" "$activity_filter" \
		'[ACTIVITY-02] current Activity notification-type filters' "$activity_help_url"
done
assert_contains "$work/activity-work.html" "Notifications about channels you’re added to and new Slack Connect invitations" \
	'[ACTIVITY-01 ACTIVITY-02 CONV-03] channel additions belong in the Invitations Activity filter' "$activity_work_url"
assert_contains "$work/conversations-invite.html" 'public or private channel' \
	'[CONV-03] conversations.invite supports public and private channels' "$conversation_invite_url"
assert_contains "$work/conversations-invite.html" 'already_in_channel' \
	'[CONV-03] duplicate conversations.invite has a named Slack error' "$conversation_invite_url"
assert_contains "$work/conversations-invite.html" 'channels:manage channels:write.invites groups:write groups:write.invites im:write mpim:write' \
	'[CONV-03] conversations.invite bot scope alternatives match the current contract' "$conversation_invite_url"
assert_contains "$work/conversations-invite.html" 'channels:write channels:write.invites groups:write groups:write.invites im:write mpim:write' \
	'[CONV-03] conversations.invite user scope alternatives match the current contract' "$conversation_invite_url"
assert_contains "$work/conversations-invite.html" 'Up to 1000 users may be listed' \
	'[CONV-03] conversations.invite enforces the formal current user limit' "$conversation_invite_url"
assert_contains "$work/conversations-invite.html" 'continue inviting the valid ones while disregarding invalid IDs' \
	'[CONV-03] conversations.invite force supports partial success' "$conversation_invite_url"
assert_contains "$work/conversations-invite.html" 'users cannot be invited for differing reasons' \
	'[CONV-03] conversations.invite reports per-user failures' "$conversation_invite_url"
assert_contains "$work/keyboard-navigation.html" 'Enter to reply to a message' \
	'[ACTIVITY-03] Activity Enter replies rather than merely opening an item' "$keyboard_navigation_url"
assert_contains "$work/keyboard-navigation.html" 'X to select or un-select an item' \
	'[ACTIVITY-03] Activity keyboard selection participates in bulk triage' "$keyboard_navigation_url"
assert_contains "$work/keyboard-navigation.html" 'Ctrl 3' \
	'[ACTIVITY-01] Slack web on macOS opens Activity with the third navigation-tab shortcut' "$keyboard_navigation_url"
assert_contains "$work/keyboard-navigation.html" 'Ctrl Shift 3' \
	'[ACTIVITY-01] Slack web on Windows and Linux opens Activity with the third navigation-tab shortcut' "$keyboard_navigation_url"

# Slack replaced Later with a To-dos tab and a Saved section of Home, and the
# product follows (specs/journeys/06-saved-todos-and-reminders.md). These hold
# that model to Slack's current wording, so the journey is revisited when
# Slack's articles change again.
assert_contains "$work/later.html" 'move specific items to To-dos' \
	'[LATER-02] Saved items can move to To-dos' "$later_help_url"
assert_contains "$work/later.html" 'access them from the Saved section of Home' \
	'[LATER-01] saved items live in the Saved section of Home' "$later_help_url"
assert_contains "$work/reminders.html" 'Overdue to-dos with reminders in the past' \
	'[LATER-02] To-dos filter reminders by overdue, upcoming and none' "$reminder_help_url"

assert_contains "$work/reminders-add.html" 'natural language description (Ex. "in 15 minutes," or "every Thursday")' \
	'[REMIND-API-01] reminders.add natural-language argument' "$reminder_api_url"
assert_contains "$work/reminders-add.html" 'No longer supported - reminders cannot be set for other users.' \
	'[REMIND-API-01] reminders.add user-token targeting retirement' "$reminder_api_url"
assert_contains "$work/reminders-add.html" 'Available options: daily , weekly , monthly , or yearly .' \
	'[REMIND-API-01] reminders.add recurrence object' "$reminder_api_url"
assert_contains "$work/reminders-add.html" 'Reminder methods are degraded or non-functional.' \
	'[REMIND-API-01] reminders API retirement state' "$reminder_api_url"
assert_contains "$work/reminders-list.html" 'non-recurring reminders' \
	'[REMIND-API-01] only non-recurring reminders carry time and complete_ts' "$reminder_list_api_url"
assert_contains "$work/later-api.html" 'There are no direct APIs for Save it for Later to integrate with.' \
	'[LATER-01 REMIND-API-01] Save it for Later did not expose a direct API' "$later_api_url"

assert_contains "$work/app_home.html" 'a private, one-to-one space in Slack' \
	'[APP-03] App Home is private to the member' "$app_home_url"
assert_contains "$work/shortcuts.html" 'retain the context of the source message' \
	'[APP-04] message shortcuts preserve the source' "$shortcuts_url"
assert_contains "$work/interactions.html" 'up to 5 times within 30 minutes' \
	'[APP-06] response URL lifetime and use limit' "$interactions_url"
assert_contains "$work/request_auth.html" 'Opens or updates a standardized authentication modal' \
	'[APP-07] authenticate in a modal' "$request_auth_url"
assert_contains "$work/manager.html" 'it keeps working, but your manager app no longer controls it' \
	'[APP-09] disconnect preserves the installation' "$manager_url"
assert_contains "$work/todos.html" 'returns the to-dos of the user who authorized the token' \
	'[LATER-02] the to-do list belongs to the user who authorized the token' "$todos_url"
assert_contains "$work/channel_report.html" 'need permission to view private channel analytics' \
	'[ADMIN-03] private analytics require permission' "$channel_report_url"
assert_contains "$work/apps-guide.html" 'apps installed to your workspaces by other members' \
	'[APP-01] members can browse apps installed by others' "$apps_guide_url"
# Slack's current reference is the API this project implements, so a method
# or event Slack adds or retires is a change to adopt. The pinned catalogs in
# specs/upstream/slack-reference are compared with the reference sitemap, and
# every difference is reported by name.
sitemap_url='https://docs.slack.dev/sitemap.xml'
sitemap_locations() {
	if ! curl --fail --silent --show-error --location --compressed \
		--retry 4 --retry-all-errors --connect-timeout 15 --max-time 45 \
		--user-agent 'sameoldchat-contract-qualification/1.0' "$1"; then
		echo "official Slack source unavailable: $1" >&2
		return 1
	fi
}
: >"$work/reference-urls"
if sitemap_locations "$sitemap_url" >"$work/sitemap.xml"; then
	grep -o '<loc>[^<]*</loc>' "$work/sitemap.xml" | sed -e 's/<loc>//' -e 's/<\/loc>//' >"$work/sitemap-locations"
	grep -v '\.xml$' "$work/sitemap-locations" >>"$work/reference-urls" || true
	grep '\.xml$' "$work/sitemap-locations" >"$work/child-sitemaps" || true
	while IFS= read -r child; do
		if sitemap_locations "$child" >"$work/child-sitemap.xml"; then
			grep -o '<loc>[^<]*</loc>' "$work/child-sitemap.xml" | sed -e 's/<loc>//' -e 's/<\/loc>//' >>"$work/reference-urls"
		else
			failures=$((failures + 1))
		fi
	done <"$work/child-sitemaps"
else
	failures=$((failures + 1))
fi
compare_catalog() {
	kind=$1
	pinned=$2
	minimum=$3
	sed -n "s#^https://docs\.slack\.dev/reference/$kind/\([A-Za-z0-9_./]*[A-Za-z0-9_.]\)/*\$#\1#p" "$work/reference-urls" |
		tr '[:upper:]' '[:lower:]' | sort -u >"$work/live-$kind"
	if [ "$(wc -l <"$work/live-$kind")" -lt "$minimum" ]; then
		echo "official Slack reference sitemap lists too few $kind to compare; the source or its format changed: $sitemap_url" >&2
		failures=$((failures + 1))
		return 0
	fi
	sort -u "$pinned" >"$work/pinned-$kind"
	comm -13 "$work/pinned-$kind" "$work/live-$kind" >"$work/added-$kind"
	comm -23 "$work/pinned-$kind" "$work/live-$kind" >"$work/removed-$kind"
	if [ -s "$work/added-$kind" ] && [ -n "${SAMEOLDCHAT_REFERENCE_CAPTURE:-}" ]; then
		# Keep the reference page of every addition, so the change can be
		# adopted from Slack's own definition rather than from memory.
		mkdir -p "$SAMEOLDCHAT_REFERENCE_CAPTURE/$kind"
		while read -r name; do
			page=$(grep -i "^https://docs\.slack\.dev/reference/$kind/$name/*\$" "$work/reference-urls" | head -1)
			[ -n "$page" ] || continue
			curl --fail --silent --show-error --location --compressed \
				--retry 4 --retry-all-errors --connect-timeout 15 --max-time 45 \
				--user-agent 'sameoldchat-contract-qualification/1.0' \
				--output "$SAMEOLDCHAT_REFERENCE_CAPTURE/$kind/$(echo "$name" | tr '/' '_').html" "$page" ||
				echo "official Slack source unavailable: $page" >&2
		done <"$work/added-$kind"
	fi
	if [ -s "$work/added-$kind" ] || [ -s "$work/removed-$kind" ]; then
		echo "official Slack reference $kind differ from $pinned:" >&2
		sed 's/^/  added by Slack: /' "$work/added-$kind" >&2
		sed 's/^/  retired by Slack: /' "$work/removed-$kind" >&2
		failures=$((failures + 1))
	else
		assertions=$((assertions + 1))
	fi
}
compare_catalog methods specs/upstream/slack-reference/current-methods.txt 250
compare_catalog events specs/upstream/slack-reference/current-events.txt 100

if [ "$failures" -ne 0 ]; then
	echo "external Slack journey contract qualification failed ($failures of $((assertions + failures)) assertions)" >&2
	exit 1
fi
echo "external Slack journey contract qualification passed ($assertions assertions)"
