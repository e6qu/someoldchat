import base64
import hashlib
import http.client
import io
import json
import os
import tempfile
import time
import urllib.parse
import urllib.request

from slack_sdk import WebClient
from slack_sdk.errors import SlackApiError
from slack_sdk.oauth import AuthorizeUrlGenerator, OpenIDConnectAuthorizeUrlGenerator
from slack_sdk.oauth.installation_store import FileInstallationStore, Installation
from slack_sdk.oauth.state_store import FileOAuthStateStore

# The fixture enforces Slack's rate-limiting contract, as production does, so
# these clients retry a 429 after its Retry-After the way a real app is
# configured to. Without the handler the pinned client surfaces the first 429.
from slack_sdk.http_retry.builtin_handlers import RateLimitErrorRetryHandler
from slack_sdk.http_retry import default_retry_handlers


class WebClient(WebClient):
    def __init__(self, *args, **kwargs):
        kwargs.setdefault("retry_handlers", default_retry_handlers() + [RateLimitErrorRetryHandler(max_retry_count=10)])
        super().__init__(*args, **kwargs)


client = WebClient(
    token=os.environ.get("SAMEOLDCHAT_API_TOKEN", "xoxb-test"),
    base_url=os.environ.get("SAMEOLDCHAT_API_URL", "http://127.0.0.1:18080/api/"),
)
# Slack grants admin scopes to user tokens only and refuses a bot on every
# admin method, so those calls carry the workspace owner's user token.
admin_client = WebClient(
    token=os.environ.get("SAMEOLDCHAT_ADMIN_TOKEN", "xoxp-admin-qualification"),
    base_url=os.environ.get("SAMEOLDCHAT_API_URL", "http://127.0.0.1:18080/api/"),
)
# Keep reminder recipients separate from the owner who also backs the bots.
user_client = WebClient(
    token="xoxp-user-qualification",
    base_url=os.environ.get("SAMEOLDCHAT_API_URL", "http://127.0.0.1:18080/api/"),
)
reminder_client = WebClient(
    token="xoxp-reminder-qualification",
    base_url=os.environ.get("SAMEOLDCHAT_API_URL", "http://127.0.0.1:18080/api/"),
)
workflow_client = WebClient(
    token="xoxb-workflow-qualification",
    base_url=os.environ.get("SAMEOLDCHAT_API_URL", "http://127.0.0.1:18080/api/"),
)
app_client = WebClient(
    token=os.environ.get("SAMEOLDCHAT_APP_TOKEN", "xapp-test"),
    base_url=os.environ.get("SAMEOLDCHAT_API_URL", "http://127.0.0.1:18080/api/"),
)

assert client.api_test()["ok"] is True
identity = client.auth_test()
assert identity["team_id"] == "T1"
assert identity["user_id"] == "U1"
assert identity["bot_id"] == "B1"
assert identity["is_enterprise_install"] is False
assert client.api_call(
    "entity.presentDetails",
    params={
        "trigger_id": "entity-details-trigger",
        "metadata": json.dumps({"entity_type": "slack#/entities/file"}),
        "user_auth_required": "true",
        "user_auth_url": "https://example.com/login",
    },
)["ok"] is True
assert client.api_call(
    "entity.presentComments",
    params={
        "trigger_id": "entity-comments-trigger",
        "comments": json.dumps([{"id": "comment-1", "can_delete": True}]),
        "delete_action_id": "delete-comment",
    },
)["ok"] is True
assert client.api_call(
    "entity.acknowledgeCommentAction",
    params={"trigger_id": "entity-ack-trigger", "comment": json.dumps({"id": "comment-1", "value": "saved"})},
)["ok"] is True
created_list = client.api_call(
    "slackLists.create",
    params={
        "name": "SDK qualification list",
        "description_blocks": json.dumps([{"type": "rich_text", "elements": []}]),
        "schema": json.dumps([{"key": "title", "name": "Title", "type": "text", "is_primary_column": True}]),
    },
)
assert created_list["ok"] is True
assert created_list["list"]["id"].startswith("F")
created_list_item = client.api_call(
    "slackLists.items.create",
    params={
        "list_id": created_list["list"]["id"],
        "initial_fields": json.dumps([{"column_id": "title", "value": "first row"}]),
    },
)
assert created_list_item["ok"] is True
assert created_list_item["item"]["id"].startswith("Rec")
listed_items = client.api_call("slackLists.items.list", params={"list_id": created_list["list"]["id"], "limit": 10})
assert listed_items["ok"] is True
assert len(listed_items["items"]) == 1
assert client.api_call(
    "slackLists.items.update",
    params={
        "list_id": created_list["list"]["id"],
        "cells": json.dumps([{"row_id": created_list_item["item"]["id"], "column_id": "title", "value": "updated row"}]),
    },
)["ok"] is True
assert client.api_call(
    "slackLists.access.set",
    params={"list_id": created_list["list"]["id"], "access_level": "read", "channel_ids": json.dumps(["C1"])},
)["ok"] is True
started_list_download = client.api_call("slackLists.download.start", params={"list_id": created_list["list"]["id"], "include_archived": "true"})
assert started_list_download["ok"] is True
list_download = client.api_call(
    "slackLists.download.get",
    params={"list_id": created_list["list"]["id"], "job_id": started_list_download["job_id"]},
)
assert list_download["ok"] is True
assert list_download["status"] == "COMPLETED"
assert "/internal/slack-lists/download.csv" in list_download["download_url"]
assert client.api_call(
    "slackLists.items.delete",
    params={"list_id": created_list["list"]["id"], "id": created_list_item["item"]["id"]},
)["ok"] is True
bot = client.bots_info(bot="B1")
assert bot["ok"] is True
assert bot["bot"]["id"] == "B1"
access_logs = admin_client.team_accessLogs(count=1)
assert access_logs["ok"] is True
assert isinstance(access_logs["logins"], list)
billable_info = admin_client.team_billableInfo(user="U1")
assert billable_info["ok"] is True
assert billable_info["billable_info"]["U1"]["billing_active"] is True
integration_logs = admin_client.team_integrationLogs(count=1)
assert integration_logs["ok"] is True
migration = client.migration_exchange(users=["U1"])
assert migration["ok"] is True
assert migration["user_id_map"]["U1"] == "W1"
reverse_migration = client.migration_exchange(users=["W1"], to_old=True)
assert reverse_migration["ok"] is True
assert reverse_migration["user_id_map"]["W1"] == "U1"
oauth = client.oauth_access(
    client_id="qualification-client",
    client_secret="qualification-secret",
    code="qualification-code",
    redirect_uri="https://example.com/oauth",
)
assert oauth["ok"] is True
assert isinstance(oauth["access_token"], str)
oauth_v2 = client.oauth_v2_access(
    client_id="qualification-client",
    client_secret="qualification-secret",
    code="qualification-v2-code",
    redirect_uri="https://example.com/oauth",
)
assert oauth_v2["ok"] is True
assert oauth_v2["authed_user"]["id"] == "U1"
assert oauth_v2["token_type"] == "bot"
assert oauth_v2["bot_user_id"] == "U1"
assert oauth_v2["access_token"].startswith("xoxe.xoxb-")
assert oauth_v2["refresh_token"].startswith("xoxe-")
assert oauth_v2["expires_in"] == 43200
assert oauth_v2["authed_user"]["access_token"].startswith("xoxe.xoxp-")
assert oauth_v2["authed_user"]["refresh_token"].startswith("xoxe-")
assert oauth_v2["authed_user"]["expires_in"] == 43200
oauth_v2_refreshed = client.oauth_v2_access(
    client_id="qualification-client",
    client_secret="qualification-secret",
    grant_type="refresh_token",
    refresh_token=oauth_v2["refresh_token"],
)
assert oauth_v2_refreshed["ok"] is True
assert oauth_v2_refreshed["token_type"] == "bot"
assert oauth_v2_refreshed["access_token"].startswith("xoxe.xoxb-")
assert oauth_v2_refreshed["refresh_token"].startswith("xoxe-")
assert oauth_v2_refreshed["refresh_token"] != oauth_v2["refresh_token"]
assert oauth_v2_refreshed["expires_in"] == 43200
oauth_v2_user = client.api_call(
    "oauth.v2.user.access",
    params={
        "client_id": "qualification-client",
        "client_secret": "qualification-secret",
        "code": "qualification-v2-user-code",
        "redirect_uri": "https://example.com/oauth",
    },
)
assert oauth_v2_user["ok"] is True
assert "access_token" not in oauth_v2_user
assert oauth_v2_user["authed_user"]["id"] == "U1"
assert oauth_v2_user["authed_user"]["token_type"] == "user"
assert oauth_v2_user["authed_user"]["access_token"].startswith("xoxe.xoxp-")
assert oauth_v2_user["authed_user"]["refresh_token"].startswith("xoxe-")
assert oauth_v2_user["authed_user"]["expires_in"] == 43200
oauth_token = client.api_call(
    "oauth.token",
    params={
        "client_id": "qualification-client",
        "client_secret": "qualification-secret",
        "code": "qualification-token-code",
        "redirect_uri": "https://example.com/oauth",
    },
)
assert oauth_token["ok"] is True
assert isinstance(oauth_token["access_token"], str)
openid_token = client.api_call(
    "openid.connect.token",
    params={
        "client_id": "qualification-client",
        "client_secret": "qualification-secret",
        "code": "qualification-openid-code",
        "redirect_uri": "https://example.com/oauth",
        "grant_type": "authorization_code",
    },
)
assert openid_token["ok"] is True
assert openid_token["token_type"] == "Bearer"
assert isinstance(openid_token["id_token"], str)
assert isinstance(openid_token["refresh_token"], str)
openid_info = client.api_call("openid.connect.userInfo", params={"token": openid_token["access_token"]})
assert openid_info["ok"] is True
assert openid_info["sub"] == "U1"
assert openid_info["https://slack.com/team_id"] == "T1"
refreshed_openid_token = client.api_call(
    "openid.connect.token",
    params={
        "client_id": "qualification-client",
        "client_secret": "qualification-secret",
        "grant_type": "refresh_token",
        "refresh_token": openid_token["refresh_token"],
    },
)
assert refreshed_openid_token["ok"] is True
assert refreshed_openid_token["access_token"] != openid_token["access_token"]
api_url = os.environ.get("SAMEOLDCHAT_API_URL", "http://127.0.0.1:18080/api/")
event_context_url = api_url.rsplit("/api/", 1)[0] + "/qualification/event-context"
with urllib.request.urlopen(event_context_url) as response:
    event_context = response.read().decode("utf-8")
authorizations = app_client.apps_event_authorizations_list(event_context=event_context)
assert authorizations["ok"] is True
assert authorizations["authorizations"][0]["team_id"] == "T1"
assert authorizations["authorizations"][0]["is_bot"] is True
admin_users = admin_client.admin_users_list(team_id="T1", is_active=True, limit=10)
assert admin_users["ok"] is True
assert any(user["id"] == "U1" for user in admin_users["users"])
assert all(user["is_active"] is True for user in admin_users["users"])
admin_emoji = admin_client.admin_emoji_list()
assert admin_emoji["ok"] is True
admin_teams = admin_client.admin_teams_list(limit=10)
assert admin_teams["ok"] is True
assert any(team["id"] == "T1" for team in admin_teams["teams"])
assert admin_client.admin_emoji_add(name="qualified", url="https://example.com/qualified.png")["ok"] is True
assert admin_client.admin_emoji_addAlias(name="qualified-alias", alias_for="qualified")["ok"] is True
assert admin_client.admin_emoji_rename(name="qualified", new_name="qualified-renamed")["ok"] is True
assert admin_client.admin_emoji_remove(name="qualified-alias")["ok"] is True
assert admin_client.admin_emoji_remove(name="qualified-renamed")["ok"] is True
assert admin_client.admin_conversations_rename(channel_id="C2", name="renamed-lifecycle")["ok"] is True
assert admin_client.admin_conversations_archive(channel_id="C2")["ok"] is True
assert admin_client.admin_conversations_unarchive(channel_id="C2")["ok"] is True
admin_team_admins = admin_client.admin_teams_admins_list(team_id="T1", limit=10)
assert admin_team_admins["ok"] is True
assert "U2" in admin_team_admins["admin_ids"]
admin_team_owners = admin_client.admin_teams_owners_list(team_id="T1", limit=10)
assert admin_team_owners["ok"] is True
assert "U1" in admin_team_owners["owner_ids"]
created_admin_team = admin_client.admin_teams_create(
    team_domain="sdk-created-workspace",
    team_name="SDK Created Workspace",
    team_description="created by SDK qualification",
    team_discoverability="closed",
)
assert created_admin_team["ok"] is True
assert isinstance(created_admin_team["team"], str)
admin_team_settings = admin_client.admin_teams_settings_info(team_id="T1")
assert admin_team_settings["ok"] is True
assert admin_team_settings["team"]["id"] == "T1"
assert admin_team_settings["team"]["name"] == "test"
assert admin_client.admin_users_setAdmin(team_id="T1", user_id="U2")["ok"] is True
assert admin_client.admin_users_setOwner(team_id="T1", user_id="U2")["ok"] is True
assert admin_client.admin_users_setRegular(team_id="T1", user_id="U2")["ok"] is True
assert admin_client.admin_teams_settings_setName(team_id="T1", name="qualified-test")["ok"] is True
assert admin_client.admin_teams_settings_setDescription(team_id="T1", description="qualified description")["ok"] is True
assert admin_client.admin_teams_settings_setDiscoverability(team_id="T1", discoverability="closed")["ok"] is True
assert admin_client.admin_teams_settings_setIcon(team_id="T1", image_url="https://example.com/qualified.png")["ok"] is True
assert admin_client.admin_teams_settings_setDefaultChannels(team_id="T1", channel_ids=["C1"])["ok"] is True
invite_requests = admin_client.admin_inviteRequests_list(team_id="T1", limit=10)
assert invite_requests["ok"] is True
assert isinstance(invite_requests["invite_requests"], list)
approved_invite_requests = admin_client.admin_inviteRequests_approved_list(team_id="T1", limit=10)
assert approved_invite_requests["ok"] is True
assert isinstance(approved_invite_requests["approved_requests"], list)
denied_invite_requests = admin_client.admin_inviteRequests_denied_list(team_id="T1", limit=10)
assert denied_invite_requests["ok"] is True
assert isinstance(denied_invite_requests["denied_requests"], list)
assert admin_client.admin_users_invite(
    team_id="T1", email="sdk-approve@example.com", channel_ids=["C1"], is_restricted=False, is_ultra_restricted=False
)["ok"] is True
assert admin_client.admin_users_invite(
    team_id="T1", email="sdk-deny@example.com", channel_ids=["C1"], is_restricted=False, is_ultra_restricted=False
)["ok"] is True
pending_invite_requests = admin_client.admin_inviteRequests_list(team_id="T1", limit=10)
approval_request = next(request for request in pending_invite_requests["invite_requests"] if request["email"] == "sdk-approve@example.com")
denial_request = next(request for request in pending_invite_requests["invite_requests"] if request["email"] == "sdk-deny@example.com")
assert admin_client.admin_inviteRequests_approve(team_id="T1", invite_request_id=approval_request["id"])["ok"] is True
assert admin_client.admin_inviteRequests_deny(team_id="T1", invite_request_id=denial_request["id"])["ok"] is True
approved_apps = admin_client.admin_apps_approved_list(team_id="T1", limit=10)
assert approved_apps["ok"] is True
assert isinstance(approved_apps["approved_apps"], list)
app_requests = admin_client.admin_apps_requests_list(team_id="T1", limit=10)
assert app_requests["ok"] is True
assert isinstance(app_requests["app_requests"], list)
restricted_apps = admin_client.admin_apps_restricted_list(team_id="T1", limit=10)
assert restricted_apps["ok"] is True
assert isinstance(restricted_apps["restricted_apps"], list)
assert client.api_call("apps.permissions.info")["ok"] is True
assert client.api_call("apps.permissions.scopes.list")["ok"] is True
assert client.api_call("apps.permissions.resources.list", params={"limit": 10})["ok"] is True
assert client.api_call("apps.permissions.users.list", params={"limit": 10})["ok"] is True
assert client.api_call(
    "apps.permissions.request", params={"scopes": "channels:read", "trigger_id": "permission-trigger"}
)["ok"] is True
assert client.api_call(
    "apps.permissions.users.request",
    params={"scopes": "channels:read", "trigger_id": "permission-user-trigger", "user": "U1"},
)["ok"] is True
assert admin_client.admin_apps_approve(app_id="A1", team_id="T1")["ok"] is True
# Restriction targets another app on purpose: it uninstalls the app and revokes
# its credentials, so restricting A1 would revoke this walk's own token.
assert admin_client.admin_apps_restrict(app_id="ARESTRICT", team_id="T1")["ok"] is True
assert admin_client.admin_conversations_invite(channel_id="C2", user_ids="U2")["ok"] is True
searched_conversations = admin_client.admin_conversations_search(query="general", limit=10)
assert searched_conversations["ok"] is True
assert any(conversation["id"] == "C1" for conversation in searched_conversations["conversations"])
# No query is every channel; sort, sort_dir and search_channel_types apply.
every_channel = admin_client.admin_conversations_search(
    sort="name", sort_dir="desc", search_channel_types=["exclude_archived"], limit=20
)
assert every_channel["ok"] is True
channel_names = [conversation["name"] for conversation in every_channel["conversations"]]
assert channel_names and channel_names == sorted(channel_names, reverse=True)
assert all(conversation["is_archived"] is False for conversation in every_channel["conversations"])
# The arguments each typed method sends are the ones the handlers read.
contacts = client.users_discoverableContacts_lookup(email="alice@example.com")
assert contacts["ok"] is True
assert isinstance(contacts["is_discoverable"], bool)
try:
    admin_client.admin_apps_uninstall(app_id="A-not-here", team_ids=["T1"])
    raise AssertionError("an app nobody installed was uninstalled")
except SlackApiError as error:
    assert error.response["error"] == "app_not_found"
assert admin_client.admin_conversations_linkObjects(channel="C1", record_id="a01", salesforce_org_id="00D000")["ok"] is True
# new_name is the channel's own name, so the walk keeps the channel it relies on.
assert admin_client.admin_conversations_unlinkObjects(channel="C1", new_name="general")["ok"] is True
record_channel = admin_client.admin_conversations_createForObjects(object_id="a02", salesforce_org_id="00D000", invite_object_team=False)
assert record_channel["ok"] is True
assert isinstance(record_channel["channel_id"], str)
assert admin_client.admin_conversations_setConversationPrefs(
    channel_id="C1", prefs={"can_thread": {"type": ["everyone"]}, "who_can_post": {"type": ["everyone"]}}
)["ok"] is True
conversation_prefs = admin_client.admin_conversations_getConversationPrefs(channel_id="C1")
assert conversation_prefs["ok"] is True
assert isinstance(conversation_prefs["prefs"], dict)
conversation_teams = admin_client.admin_conversations_getTeams(channel_id="C1", limit=10)
assert conversation_teams["ok"] is True
assert "T1" in conversation_teams["team_ids"]
completed_step = client.workflows_stepCompleted(
    workflow_step_execute_id="qualification-execute", outputs={"answer": "ok"}
)
assert completed_step["ok"] is True
failed_step = client.workflows_stepFailed(
    workflow_step_execute_id="qualification-failed", error={"message": "qualification failure"}
)
assert failed_step["ok"] is True
updated_step = client.workflows_updateStep(
    workflow_step_edit_id="qualification-edit",
    inputs={"input": {"value": "qualification"}},
    outputs=[{"type": "text", "name": "answer", "label": "Answer"}],
)
assert updated_step["ok"] is True
function_permission = workflow_client.api_call(
    "functions.distributions.permissions.set",
    params={
        "function_callback_id": "triage",
        "function_app_id": "A3",
        "permission_type": "named_entities",
        "user_ids": json.dumps(["U1", "U2"]),
    },
)
assert function_permission["ok"] is True
assert [user["user_id"] for user in function_permission["users"]] == ["U1", "U2"]
assert workflow_client.api_call(
    "functions.distributions.permissions.add",
    params={"function_id": "FnB4D6AFBF12045549", "user_ids": json.dumps(["U3"])},
)["ok"] is True
assert workflow_client.api_call(
    "functions.distributions.permissions.remove",
    params={"function_id": "FnB4D6AFBF12045549", "user_ids": json.dumps(["U3"])},
)["ok"] is True
listed_function_permission = workflow_client.api_call(
    "functions.distributions.permissions.list", params={"function_id": "FnB4D6AFBF12045549"}
)
assert [user["user_id"] for user in listed_function_permission["users"]] == ["U1", "U2"]
trigger_permission = workflow_client.api_call(
    "workflows.triggers.permissions.set",
    params={
        "trigger_id": "FtQualification",
        "permission_type": "named_entities",
        "user_ids": json.dumps(["U1", "U2"]),
    },
)
assert trigger_permission["ok"] is True
assert workflow_client.api_call(
    "workflows.triggers.permissions.add",
    params={"trigger_id": "FtQualification", "user_ids": json.dumps(["U3"])},
)["ok"] is True
assert workflow_client.api_call(
    "workflows.triggers.permissions.remove",
    params={"trigger_id": "FtQualification", "user_ids": json.dumps(["U3"])},
)["ok"] is True
assert workflow_client.api_call(
    "workflows.triggers.permissions.set",
    params={"trigger_id": "FtQualification", "permission_type": "everyone"},
)["ok"] is True
assert workflow_client.api_call(
    "workflows.triggers.permissions.list", params={"trigger_id": "FtQualification"}
)["permission_type"] == "everyone"
assert workflow_client.api_call(
    "workflows.featured.set",
    params={"channel_id": "C1", "trigger_ids": json.dumps(["FtQualification"])},
)["ok"] is True
featured_workflows = workflow_client.api_call(
    "workflows.featured.list", params={"channel_ids": json.dumps(["C1"])}
)
assert featured_workflows["featured_workflows"][0]["triggers"][0]["id"] == "FtQualification"
assert workflow_client.api_call(
    "workflows.featured.remove",
    params={"channel_id": "C1", "trigger_ids": json.dumps(["FtQualification"])},
)["ok"] is True
assert workflow_client.api_call(
    "workflows.featured.add",
    params={"channel_id": "C1", "trigger_ids": json.dumps(["FtQualification"])},
)["ok"] is True
function_steps = workflow_client.api_call(
    "functions.workflows.steps.list",
    params={"function_id": "FnB4D6AFBF12045549", "workflow_id": "WfQualification"},
)
assert function_steps["steps_versions"][0]["title"] == "Triage"
assert workflow_client.api_call(
    "functions.completeSuccess",
    params={"function_execution_id": "FxQualification", "outputs": json.dumps({"result": "qualified by Python"})},
)["ok"] is True
assert workflow_client.api_call(
    "functions.completeError",
    params={"function_execution_id": "FxQualificationError", "error": "qualified failure from Python"},
)["ok"] is True
opened_dialog = client.dialog_open(
    trigger_id="qualification-dialog-trigger",
    dialog={
        "callback_id": "qualification-dialog",
        "title": "Qualification",
        "submit_label": "Submit",
        "elements": [{"type": "text", "name": "answer", "label": "Answer"}],
    },
)
assert opened_dialog["ok"] is True
opened_view = client.views_open(
    trigger_id="qualification-open-trigger",
    view={
        "type": "modal",
        "callback_id": "qualification",
        "title": {"type": "plain_text", "text": "Qualification"},
        "blocks": [],
    },
)
assert opened_view["ok"] is True
assert isinstance(opened_view["view"]["id"], str)
published_view = client.views_publish(user_id="U1", view={"type": "home", "blocks": []})
assert published_view["ok"] is True
pushed_view = client.views_push(
    trigger_id="qualification-push-trigger",
    view={
        "type": "modal",
        "callback_id": "qualification-pushed",
        "title": {"type": "plain_text", "text": "Pushed qualification"},
        "blocks": [],
    },
)
assert pushed_view["ok"] is True
updated_view = client.views_update(
    view_id=opened_view["view"]["id"],
    view={**opened_view["view"], "callback_id": "qualification-updated"},
)
assert updated_view["ok"] is True
added_call = client.calls_add(
    external_unique_id="qualification-call",
    external_display_id="qualification",
    join_url="https://example.com/call",
    desktop_app_join_url="https://example.com/call-desktop",
    title="Qualification call",
    date_start=int(time.time()),
    created_by="U1",
    users=[
        {"slack_id": "U1"},
        {"external_id": "qualification-guest", "display_name": "Qualification Guest", "avatar_url": "https://example.com/guest.png"},
    ],
)
assert added_call["ok"] is True
call_id = added_call["call"]["id"]
call_info = client.calls_info(id=call_id)
assert call_info["ok"] is True
assert {"slack_id": "U1"} in call_info["call"]["users"], call_info
assert {
    "external_id": "qualification-guest",
    "display_name": "Qualification Guest",
    "avatar_url": "https://example.com/guest.png",
} in call_info["call"]["users"], call_info
updated_call = client.calls_update(id=call_id, title="Updated qualification call")
assert updated_call["ok"] is True
added_call_participant = client.calls_participants_add(id=call_id, users=[{"slack_id": "U2"}])
assert added_call_participant["ok"] is True
removed_call_participant = client.calls_participants_remove(id=call_id, users=[{"slack_id": "U2"}])
assert removed_call_participant["ok"] is True
ended_call = client.calls_end(id=call_id, duration=30)
assert ended_call["ok"] is True

posted = client.chat_postMessage(channel="C1", text="python sdk qualification")
assert posted["ok"] is True
assert posted["channel"] == "C1"

updated = client.chat_update(channel="C1", ts=posted["ts"], text="python sdk qualification updated")
assert updated["ok"] is True
deleted = client.chat_delete(channel="C1", ts=posted["ts"])
assert deleted["ok"] is True

rich_for_update = client.chat_postMessage(
    channel="C1",
    text="python rich update fallback",
    blocks=[{"type": "section", "text": {"type": "plain_text", "text": "retained block"}}],
    attachments=[{"text": "retained attachment"}],
)
attachments_only = client.chat_update(
    channel="C1",
    ts=rich_for_update["ts"],
    attachments=[{"text": "changed attachment"}],
)
assert attachments_only["message"]["text"] == "python rich update fallback"
assert attachments_only["message"]["blocks"][0]["text"]["text"] == "retained block"
assert attachments_only["message"]["attachments"][0]["text"] == "changed attachment"
removed_blocks = client.chat_update(channel="C1", ts=rich_for_update["ts"], blocks=[])
assert removed_blocks["message"].get("blocks", []) == []
assert removed_blocks["message"]["attachments"][0]["text"] == "changed attachment"
removed_attachments = client.chat_update(channel="C1", ts=rich_for_update["ts"], attachments=[])
assert removed_attachments["message"].get("attachments", []) == []
assert removed_attachments["message"]["text"] == "python rich update fallback"
assert client.chat_delete(channel="C1", ts=rich_for_update["ts"])["ok"] is True

conversation = client.conversations_info(channel="C1", include_num_members=True)
assert conversation["ok"] is True
assert conversation["channel"]["id"] == "C1"
assert conversation["channel"]["is_member"] is True
assert conversation["channel"]["is_general"] is True
assert isinstance(conversation["channel"]["num_members"], int)
assert isinstance(conversation["channel"]["topic"]["last_set"], int)
members = client.conversations_members(channel="C1", limit=1)
assert members["ok"] is True
assert members["members"] == ["U1"]
conversations = client.conversations_list(limit=1)
assert conversations["ok"] is True
assert len(conversations["channels"]) == 1
joined = client.conversations_join(channel="C2")
assert joined["ok"] is True
assert joined["channel"]["id"] == "C2"
invited = client.conversations_invite(channel="C1", users="U2")
assert invited["ok"] is True
force_invited = client.conversations_invite(channel="C1", users="U-missing,U3", force=True)
assert force_invited["ok"] is True
# C1 is the workspace's required channel (set above), which nobody can be
# removed from, exactly as Slack refuses a kick from #general.
try:
    client.conversations_kick(channel="C1", user="U2")
    raise AssertionError("a member was removed from the required channel")
except SlackApiError as error:
    assert error.response["error"] == "cant_kick_from_general"
private_invitation_channel = client.conversations_create(name="sdk-private-invitation", is_private=True)
assert private_invitation_channel["ok"] is True
private_invited = client.conversations_invite(channel=private_invitation_channel["channel"]["id"], users="U2")
assert private_invited["ok"] is True
kicked = client.conversations_kick(channel=private_invitation_channel["channel"]["id"], user="U2")
assert kicked["ok"] is True
left = client.conversations_leave(channel="C2")
assert left["ok"] is True
assert admin_client.admin_conversations_convertToPrivate(channel_id="C2")["ok"] is True
assert admin_client.admin_conversations_delete(channel_id="C2")["ok"] is True
created_admin_conversation = admin_client.admin_conversations_create(name="sdk-admin-created", is_private=True, team_id="T1")
assert created_admin_conversation["ok"] is True
assert isinstance(created_admin_conversation["channel_id"], str)
assert admin_client.admin_conversations_delete(channel_id=created_admin_conversation["channel_id"])["ok"] is True
connected_channel_info = admin_client.admin_conversations_ekm_listOriginalConnectedChannelInfo(channel_ids=["C1"], limit=10)
assert connected_channel_info["ok"] is True
assert isinstance(connected_channel_info["channels"], list)
assert admin_client.admin_conversations_disconnectShared(channel_id="C1", leaving_team_ids=["T1"])["ok"] is True
assert admin_client.admin_conversations_setTeams(channel_id="C1", org_channel=False, target_team_ids=["T1"])["ok"] is True
restricted_conversation = admin_client.admin_conversations_create(name="sdk-restricted-private", is_private=True, team_id="T1")
assert restricted_conversation["ok"] is True
access_group = client.usergroups_create(name="SDK Access Group", handle="sdk-access-group", team_id="T1")
assert access_group["ok"] is True
access_group_id = access_group["usergroup"]["id"]
assert isinstance(access_group_id, str)
assert admin_client.admin_conversations_restrictAccess_addGroup(
    channel_id=restricted_conversation["channel_id"], group_id=access_group_id, team_id="T1"
)["ok"] is True
access_groups = admin_client.admin_conversations_restrictAccess_listGroups(
    channel_id=restricted_conversation["channel_id"], team_id="T1"
)
assert access_groups["ok"] is True
assert access_groups["group_ids"] == [access_group_id]
assert admin_client.admin_conversations_restrictAccess_removeGroup(
    channel_id=restricted_conversation["channel_id"], group_id=access_group_id, team_id="T1"
)["ok"] is True
assert admin_client.admin_conversations_delete(channel_id=restricted_conversation["channel_id"])["ok"] is True
assert client.usergroups_disable(usergroup=access_group_id, team_id="T1")["ok"] is True
uploaded_file = client.files_upload(content="sdk upload", filename="sdk-upload.txt", title="SDK upload")
assert uploaded_file["ok"] is True
assert isinstance(uploaded_file["file"]["id"], str)
files = client.files_list(count=10)
assert files["ok"] is True
assert len(files["files"]) == 2
file_id = uploaded_file["file"]["id"]
qualification_file = next(file for file in files["files"] if file["name"] == "qualification.txt")
deleted_comment = client.api_call("files.comments.delete", params={"file": qualification_file["id"], "id": "FC1"})
assert deleted_comment["ok"] is True
file_info = client.files_info(file=file_id)
assert file_info["ok"] is True
assert file_info["file"]["id"] == file_id
public_file = client.files_sharedPublicURL(file=file_id)
assert public_file["ok"] is True
assert isinstance(public_file["permalink_public"], str)
revoked_public_file = client.files_revokePublicURL(file=file_id)
assert revoked_public_file["ok"] is True
deleted_file = client.files_delete(file=file_id)
assert deleted_file["ok"] is True

# files_upload_v2 is the SDK's current upload path: getUploadURLExternal, a
# POST of the bytes to the returned upload_url, then completeUploadExternal.
# Every URL it hands back is fetched verbatim, so each must be absolute on the
# origin the client reached, and url_private must serve the bytes.
api_origin = "{0.scheme}://{0.netloc}".format(urllib.parse.urlparse(client.base_url))
uploaded_v2 = client.files_upload_v2(content="sdk upload v2", filename="sdk-upload-v2.txt", title="SDK upload v2")
assert uploaded_v2["ok"] is True
uploaded_v2_file = uploaded_v2["files"][0]
for field in ("url_private", "url_private_download", "permalink"):
    assert uploaded_v2_file[field].startswith(api_origin + "/"), (field, uploaded_v2_file[field])
assert uploaded_v2_file["mimetype"] == "text/plain"
download_request = urllib.request.Request(uploaded_v2_file["url_private"], headers={"Authorization": "Bearer " + client.token})
with urllib.request.urlopen(download_request) as downloaded:
    assert downloaded.status == 200
    assert downloaded.read() == b"sdk upload v2"
assert client.files_info(file=uploaded_v2_file["id"])["comments"] == []
assert client.files_delete(file=uploaded_v2_file["id"])["ok"] is True
remote_file = client.files_remote_add(
    external_id="remote-qualification",
    title="Remote qualification",
    filetype="text",
    external_url="https://example.com/qualification",
)
assert remote_file["ok"] is True
assert remote_file["file"]["external_id"] == "remote-qualification"
remote_info = client.files_remote_info(external_id="remote-qualification")
assert remote_info["ok"] is True
remote_list = client.files_remote_list(limit=1)
assert remote_list["ok"] is True
assert len(remote_list["files"]) == 1
remote_update = client.files_remote_update(external_id="remote-qualification", title="Updated remote qualification")
assert remote_update["ok"] is True
remote_share = client.files_remote_share(external_id="remote-qualification", channels="C1")
assert remote_share["ok"] is True
assert remote_share["file"]["channels"] == ["C1"]
remote_remove = client.files_remote_remove(external_id="remote-qualification")
assert remote_remove["ok"] is True
bookmark = client.bookmarks_add(channel_id="C1", title="SDK bookmark", type="link", link="https://example.com/bookmark", emoji=":link:")
assert bookmark["ok"] is True
assert isinstance(bookmark["bookmark"]["id"], str)
bookmarks = client.bookmarks_list(channel_id="C1")
assert bookmarks["ok"] is True
assert len(bookmarks["bookmarks"]) == 1
edited_bookmark = client.bookmarks_edit(channel_id="C1", bookmark_id=bookmark["bookmark"]["id"], title="Updated SDK bookmark")
assert edited_bookmark["ok"] is True
assert edited_bookmark["bookmark"]["title"] == "Updated SDK bookmark"
removed_bookmark = client.bookmarks_remove(channel_id="C1", bookmark_id=bookmark["bookmark"]["id"])
assert removed_bookmark["ok"] is True
scheduled_root = client.chat_postMessage(channel="C1", text="scheduled thread root")
scheduled_post_at = int(time.time()) + 60
scheduled = client.chat_scheduleMessage(
    channel="C1",
    text="scheduled qualification",
    post_at=scheduled_post_at,
    thread_ts=scheduled_root["ts"],
)
assert scheduled["ok"] is True
assert isinstance(scheduled["scheduled_message_id"], str)
scheduled_list = client.chat_scheduledMessages_list(
    channel="C1", limit=10, oldest=str(scheduled_post_at - 1), latest=str(scheduled_post_at + 1)
)
assert scheduled_list["ok"] is True
assert len(scheduled_list["scheduled_messages"]) == 1
assert scheduled_list["scheduled_messages"][0]["thread_ts"] == scheduled_root["ts"]
deleted_scheduled = client.chat_deleteScheduledMessage(
    channel="C1", scheduled_message_id=scheduled["scheduled_message_id"]
)
assert deleted_scheduled["ok"] is True
assert client.chat_delete(channel="C1", ts=scheduled_root["ts"])["ok"] is True
dnd_info = client.dnd_info()
assert dnd_info["ok"] is True
assert dnd_info["dnd_enabled"] is False
dnd_snooze = user_client.dnd_setSnooze(num_minutes=5)
assert dnd_snooze["ok"] is True
assert dnd_snooze["snooze_enabled"] is True
dnd_end_snooze = user_client.dnd_endSnooze()
assert dnd_end_snooze["ok"] is True
assert dnd_end_snooze["snooze_enabled"] is False
dnd_end = user_client.dnd_endDnd()
assert dnd_end["ok"] is True
dnd_team = client.dnd_teamInfo(users="U1")
assert dnd_team["ok"] is True
rtm = client.rtm_connect()
assert rtm["ok"] is True
assert isinstance(rtm["url"], str)
assert rtm["team"]["id"] == "T1"
assert rtm["self"]["id"] == "U1"
reminder = reminder_client.reminders_add(text="reminder qualification", time=int(time.time()) + 3600)
assert reminder["ok"] is True
assert isinstance(reminder["reminder"]["id"], str)
assert reminder["reminder"]["creator"] == "U3"
assert reminder["reminder"]["user"] == "U3"
assert reminder["reminder"]["recurring"] is False
assert reminder["reminder"]["complete_ts"] == 0
try:
    reminder_client.reminders_add(text="not another user's reminder", time=300, user="U2")
    raise AssertionError("reminders.add accepted another user for a user token")
except SlackApiError as error:
    assert error.response["error"] == "cannot_add_others"
# Slack's documented natural-language forms are read; a recurring one is
# reported as recurring, and an undocumented phrasing is cannot_parse.
phrased = reminder_client.reminders_add(text="documented natural language", time="in 15 minutes")
assert phrased["ok"] is True
assert phrased["reminder"]["time"] > time.time() + 14 * 60
recurring_reminder = reminder_client.reminders_add(text="weekly sync", time="every Thursday at 9am")
assert recurring_reminder["ok"] is True
assert recurring_reminder["reminder"]["recurring"] is True
try:
    reminder_client.reminders_add(text="undocumented phrasing", time="whenever")
    raise AssertionError("reminders.add accepted a phrase it cannot read")
except SlackApiError as error:
    assert error.response["error"] == "cannot_parse"
reminders = reminder_client.reminders_list()
assert reminders["ok"] is True
assert len(reminders["reminders"]) == 3
reminder_info = reminder_client.reminders_info(reminder=reminder["reminder"]["id"])
assert reminder_info["ok"] is True
assert reminder_info["reminder"]["id"] == reminder["reminder"]["id"]
completed_reminder = reminder_client.reminders_complete(reminder=reminder["reminder"]["id"])
assert completed_reminder["ok"] is True
deleted_reminder = reminder_client.reminders_delete(reminder=reminder["reminder"]["id"])
assert deleted_reminder["ok"] is True
created_canvas = client.canvases_create(
    title="SDK qualification canvas",
    document_content={"type": "h1", "markdown": "SDK canvas"},
    channel_id="C1",
)
assert created_canvas["ok"] is True
assert isinstance(created_canvas["canvas_id"], str)
edited_canvas = client.canvases_edit(
    canvas_id=created_canvas["canvas_id"],
    changes=[{"operation": "insert_at_end", "document_content": {"type": "paragraph", "markdown": "SDK details"}}],
)
assert edited_canvas["ok"] is True
canvas_sections = client.canvases_sections_lookup(
    canvas_id=created_canvas["canvas_id"], criteria={"contains_text": "SDK details"}
)
assert canvas_sections["ok"] is True
assert len(canvas_sections["sections"]) == 1
assert client.canvases_access_set(canvas_id=created_canvas["canvas_id"], access_level="write", user_ids=["U1"])["ok"] is True
assert client.canvases_access_delete(canvas_id=created_canvas["canvas_id"], user_ids=["U1"])["ok"] is True
assert client.canvases_delete(canvas_id=created_canvas["canvas_id"])["ok"] is True
created_usergroup = client.usergroups_create(
    name="Qualification group", handle="qualification-group", description="SDK qualification"
)
assert created_usergroup["ok"] is True
assert created_usergroup["usergroup"]["is_subteam"] is True
usergroup_id = created_usergroup["usergroup"]["id"]
assert admin_client.admin_usergroups_addChannels(usergroup_id=usergroup_id, channel_ids=["C1"])["ok"] is True
assert admin_client.admin_usergroups_addTeams(usergroup_id=usergroup_id, team_ids=["T1"])["ok"] is True
admin_usergroup_channels = admin_client.admin_usergroups_listChannels(usergroup_id=usergroup_id, team_id="T1")
assert admin_usergroup_channels["ok"] is True
assert len(admin_usergroup_channels["channels"]) == 1
assert admin_usergroup_channels["channels"][0]["id"] == "C1"
assert admin_client.admin_usergroups_removeChannels(usergroup_id=usergroup_id, channel_ids=["C1"])["ok"] is True
updated_usergroup = client.usergroups_update(usergroup=usergroup_id, name="Updated qualification group", channels="C1")
assert updated_usergroup["ok"] is True
assert updated_usergroup["usergroup"]["prefs"]["channels"] == ["C1"]
updated_usergroup_users = client.usergroups_users_update(usergroup=usergroup_id, users="U1")
assert updated_usergroup_users["ok"] is True
usergroup_users = client.usergroups_users_list(usergroup=usergroup_id)
assert usergroup_users["ok"] is True
assert usergroup_users["users"] == ["U1"]
usergroups = client.usergroups_list(include_users=True)
assert usergroups["ok"] is True
assert len(usergroups["usergroups"]) == 1
disabled_usergroup = client.usergroups_disable(usergroup=usergroup_id)
assert disabled_usergroup["ok"] is True
enabled_usergroup = client.usergroups_enable(usergroup=usergroup_id)
assert enabled_usergroup["ok"] is True

user = client.users_info(user="U1")
assert user["ok"] is True
assert user["user"]["id"] == "U1"
assert isinstance(user["user"]["is_bot"], bool)
assert user["user"]["profile"]["image_48"].startswith("http://127.0.0.1:18080/")
profile = client.users_profile_get(user="U1")
assert profile["ok"] is True
assert profile["profile"]["display_name"] == "alice"
# A real one-pixel PNG; see the note in the Node suite. The product reads the
# bytes and refuses a stream that is not the image it claims to be.
image = io.BytesIO(base64.b64decode("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR4nGP4z8DwHwAFAAH/iZk9HQAAAABJRU5ErkJggg=="))
image.name = "qualification.png"
photo = user_client.users_setPhoto(image=image)
assert photo["ok"] is True
deleted_photo = user_client.users_deletePhoto()
assert deleted_photo["ok"] is True

root = client.chat_postMessage(channel="C1", text="thread root <https://example.com/qualification>")
assert root["ok"] is True
unfurled = client.chat_unfurl(
    channel="C1",
    ts=root["ts"],
    unfurls={"https://example.com/qualification": {"text": "unfurled"}},
)
assert unfurled["ok"] is True
reply = client.chat_postMessage(channel="C1", text="thread reply", thread_ts=root["ts"])
assert reply["ok"] is True
replies = client.conversations_replies(channel="C1", ts=root["ts"], limit=2)
assert replies["ok"] is True
assert len(replies["messages"]) == 2

# agents.sessions.*: a thread session is created by its first setStatus,
# keeps the title it was created with, and is renamed by the agent.
agent_session = client.agents_sessions_setStatus(
    channel_id="C1", thread_ts=root["ts"], status="processing", title="Trip research", initiator_user_id="U1"
)
assert agent_session["ok"] is True
assert agent_session["status"] == "processing"
assert agent_session["title"] == "Trip research"
agent_session_again = client.agents_sessions_setStatus(
    channel_id="C1", thread_ts=root["ts"], status="active", title="Ignored once the session exists"
)
assert agent_session_again["status"] == "active"
assert agent_session_again["title"] == "Trip research"
renamed_session = client.agents_sessions_rename(channel_id="C1", thread_ts=root["ts"], title="Scuba trip")
assert renamed_session["ok"] is True
try:
    client.agents_sessions_rename(channel_id="C1", title="No thread")
    raise AssertionError("agents.sessions.rename without thread_ts succeeded")
except SlackApiError as error:
    assert error.response["error"] == "thread_ts_required", error.response

# assistant.threads.setStatus with the identity override this SDK sends since
# 3.45 (icon_emoji, icon_url, username). The fixture bot holds
# chat:write.customize; a bot with chat:write alone may set a bare status but
# is answered missing_scope for the override, as on agents.sessions.setStatus.
assistant_status = client.assistant_threads_setStatus(
    channel_id="C1",
    thread_ts=root["ts"],
    status="is thinking...",
    loading_messages=["Reading the thread"],
    icon_emoji=":robot_face:",
    icon_url="https://example.com/assistant.png",
    username="SDK assistant",
)
assert assistant_status["ok"] is True
chat_write_only = WebClient(
    token="xoxb-qualification-legacy",
    base_url=os.environ.get("SAMEOLDCHAT_API_URL", "http://127.0.0.1:18080/api/"),
)
try:
    chat_write_only.assistant_threads_setStatus(channel_id="C1", thread_ts=root["ts"], status="is thinking...", username="Uncustomized")
    raise AssertionError("assistant.threads.setStatus customized without chat:write.customize")
except SlackApiError as error:
    assert error.response["error"] == "missing_scope", error.response
    assert error.response["needed"] == "chat:write.customize", error.response
cleared_status = chat_write_only.assistant_threads_setStatus(channel_id="C1", thread_ts=root["ts"], status="")
assert cleared_status["ok"] is True

reaction = client.reactions_add(channel="C1", timestamp=root["ts"], name="thumbsup")
assert reaction["ok"] is True
reactions = client.reactions_get(channel="C1", timestamp=root["ts"])
assert reactions["ok"] is True
assert len(reactions["message"]["reactions"]) == 1
pins_added = client.pins_add(channel="C1", timestamp=root["ts"])
assert pins_added["ok"] is True
pins = client.pins_list(channel="C1")
assert pins["ok"] is True
assert len(pins["items"]) == 1
pins_removed = client.pins_remove(channel="C1", timestamp=root["ts"])
assert pins_removed["ok"] is True
reaction_removed = client.reactions_remove(channel="C1", timestamp=root["ts"], name="thumbsup")
assert reaction_removed["ok"] is True

created_conversation = client.conversations_create(name="qualification-tranche")
assert created_conversation["ok"] is True
lifecycle_channel = created_conversation["channel"]["id"]
renamed_conversation = client.conversations_rename(channel=lifecycle_channel, name="qualification-renamed")
assert renamed_conversation["ok"] is True
topic = client.conversations_setTopic(channel=lifecycle_channel, topic="qualification topic")
assert topic["ok"] is True
purpose = client.conversations_setPurpose(channel=lifecycle_channel, purpose="qualification purpose")
assert purpose["ok"] is True
archived = client.conversations_archive(channel=lifecycle_channel)
assert archived["ok"] is True
unarchived = client.conversations_unarchive(channel=lifecycle_channel)
assert unarchived["ok"] is True
lifecycle_info = client.conversations_info(channel=lifecycle_channel)
assert lifecycle_info["ok"] is True
assert lifecycle_info["channel"]["name"] == "qualification-renamed"
assert lifecycle_info["channel"]["topic"]["value"] == "qualification topic"
assert lifecycle_info["channel"]["purpose"]["value"] == "qualification purpose"
assert lifecycle_info["channel"]["creator"] == "U1"
assert lifecycle_info["channel"]["created"] > 0
assert lifecycle_info["channel"]["topic"]["creator"] == "U1"
assert lifecycle_info["channel"]["topic"]["last_set"] > 0

me_message = client.chat_meMessage(channel="C1", text="qualification me message")
assert me_message["ok"] is True
ephemeral = client.chat_postEphemeral(channel="C1", user="U1", text="ephemeral qualification")
assert ephemeral["ok"] is True
assert isinstance(ephemeral["message_ts"], str)
starred = user_client.stars_add(channel="C1", timestamp=root["ts"])
assert starred["ok"] is True
stars = user_client.stars_list(limit=10)
assert stars["ok"] is True
assert len(stars["items"]) == 1
unstarred = user_client.stars_remove(channel="C1", timestamp=root["ts"])
assert unstarred["ok"] is True
permalink = client.chat_getPermalink(channel="C1", message_ts=root["ts"])
assert permalink["ok"] is True
assert isinstance(permalink["permalink"], str)
user_reactions = client.reactions_list(limit=1)
assert user_reactions["ok"] is True
team = client.team_info()
assert team["ok"] is True
assert team["team"]["id"] == "T1"
assert team["team"]["domain"] != ""
assert team["team"]["icon"]["image_34"].startswith("http")
assert client.team_info(team="T1")["team"]["id"] == "T1"
try:
    client.team_info(team="T-not-here")
    raise AssertionError("team.info answered for a workspace it does not hold")
except SlackApiError as error:
    assert error.response["error"] == "team_not_found"

team_profile = client.team_profile_get()
assert team_profile["ok"] is True
assert team_profile["profile"]["fields"] == []
emoji = client.emoji_list(include_categories=True)
assert emoji["ok"] is True
assert emoji["categories_version"] == "097705020bcf82331c9ef10df3425aad15f5043c"
assert any(category["name"] == "Smileys & Emotion" and "grinning" in category["emoji_names"] for category in emoji["categories"])
identity_result = user_client.users_identity()
assert identity_result["ok"] is True
assert identity_result["user"]["id"] == "U1"
by_email = client.users_lookupByEmail(email="alice@example.com")
assert by_email["ok"] is True
assert by_email["user"]["id"] == "U1"
presence = client.users_getPresence(user="U1")
assert presence["ok"] is True
assert isinstance(presence["manual_away"], bool)
set_presence = client.users_setPresence(presence="away")
assert set_presence["ok"] is True
profile_set = client.users_profile_set(profile={"status_text": "qualification", "status_emoji": ":wave:", "status_expiration": 4102444800})
assert profile_set["ok"] is True
assert profile_set["profile"]["status_text"] == "qualification"
assert profile_set["profile"]["status_expiration"] == 4102444800
user_conversations = client.users_conversations(user="U1", limit=1)
assert user_conversations["ok"] is True
assert len(user_conversations["channels"]) == 1
direct = client.conversations_open(users="U2")
assert direct["ok"] is True
closed = client.conversations_close(channel=direct["channel"]["id"])
assert closed["ok"] is True
already_closed = client.conversations_close(channel=direct["channel"]["id"])
assert already_closed["ok"] is True
assert already_closed["no_op"] is True
assert already_closed["already_closed"] is True
reopened_direct = client.conversations_open(users="U2")
assert reopened_direct["ok"] is True
assert reopened_direct["channel"]["id"] == direct["channel"]["id"]
assert direct["channel"]["id"].startswith("D")
already_open_direct = client.conversations_open(users="U2", return_im=True)
assert already_open_direct["already_open"] is True
assert already_open_direct["channel"]["user"] == "U2"
group_direct = client.conversations_open(users="U2,U3")
assert group_direct["ok"] is True
canonical_group_direct = client.conversations_open(users="U3,U2")
assert canonical_group_direct["ok"] is True
assert canonical_group_direct["channel"]["id"] == group_direct["channel"]["id"]
marked = client.conversations_mark(channel="C1", ts=root["ts"])
assert marked["ok"] is True

history = client.conversations_history(channel="C1", limit=10)
assert history["ok"] is True
assert len(history["messages"]) >= 3
assert all(message["ts"] != posted["ts"] for message in history["messages"])
assert history["has_more"] is False
search = user_client.search_messages(query="thread", count=999, cursor="*")
assert search["ok"] is True
assert len(search["messages"]["matches"]) >= 2
assert search["messages"]["total"] >= 2
assert search["messages"]["pagination"]["per_page"] == 100
assert search["messages"]["paging"]["count"] == 100
assert search["messages"]["matches"][0]["channel"]["id"] == "C1"
assert search["messages"]["matches"][0]["channel"]["name"] == "general"
assert search["messages"]["matches"][0]["team"] == "T1"
assert search["messages"]["matches"][0]["username"] == "alice"
assert isinstance(search["messages"]["matches"][0]["permalink"], str)
file_search = user_client.search_files(query="qualification", count=10, page=1)
assert file_search["ok"] is True
assert any(file["name"] == "qualification.txt" for file in file_search["files"]["matches"])
all_search = user_client.search_all(query="thread", count=10, page=1)
assert all_search["ok"] is True
assert len(all_search["messages"]["matches"]) >= 2
assert isinstance(all_search["files"]["matches"], list)

users = client.users_list(limit=10)
assert users["ok"] is True
# Slackbot ends the directory, as USLACKBOT in every Slack workspace.
assert len(users["members"]) == 4
assert users["members"][3]["id"] == "USLACKBOT"
assert client.api_call("users.setActive")["ok"] is True
assert admin_client.admin_users_assign(
    team_id="T1", user_id="U2", channel_ids=["C1"], is_restricted=False, is_ultra_restricted=False
)["ok"] is True
assert admin_client.admin_users_setExpiration(
    team_id="T1", user_id="U2", expiration_ts=int(time.time()) + 3600
)["ok"] is True
assert admin_client.api_call(
    "admin.users.session.invalidate", params={"team_id": "T1", "session_id": "qualification-session"}
)["ok"] is True
assert admin_client.admin_users_session_reset(user_id="U2", web_only=True)["ok"] is True
assert admin_client.admin_users_session_resetBulk(user_ids=["U2"], mobile_only=True)["ok"] is True
# An administrator edits another member's profile through user.
edited_profile = admin_client.users_profile_set(user="U2", name="title", value="Qualified")
assert edited_profile["ok"] is True
assert edited_profile["profile"]["title"] == "Qualified"
assert admin_client.admin_roles_addAssignments(role_id="Rl0A", entity_ids=["C1", "C2"], user_ids=["U2"])["ok"] is True
role_assignments = admin_client.admin_roles_listAssignments(role_ids=["Rl0A"], entity_ids=["C1"], sort_dir="desc", limit=10)
assert role_assignments["ok"] is True
assert [(value["user_id"], value["entity_id"]) for value in role_assignments["role_assignments"]] == [("U2", "C1")]
assert admin_client.admin_roles_removeAssignments(role_id="Rl0A", entity_ids=["C1", "C2"], user_ids=["U2"])["ok"] is True
assert admin_client.admin_users_remove(team_id="T1", user_id="U2")["ok"] is True

# The message object as history, replies, pins and reactions return it,
# read through the official client exactly as an app written against Slack
# reads it. Every absolute URL is on the origin the client was pointed at.
api_origin = os.environ.get("SAMEOLDCHAT_API_URL", "http://127.0.0.1:18080/api/").rstrip("/")
api_origin = api_origin[: -len("/api")] if api_origin.endswith("/api") else api_origin
assert identity["url"] == api_origin + "/"
contract_blocks = [{"type": "section", "text": {"type": "plain_text", "text": "contract block"}}]
contract_root = client.chat_postMessage(channel="#general", text="contract root", blocks=contract_blocks)
assert contract_root["channel"] == "C1"
bot_message = contract_root["message"]
assert bot_message["bot_id"] == "B1" and bot_message["team"] == "T1"
assert bot_message["bot_profile"]["id"] == "B1" and bot_message["bot_profile"]["app_id"] == "A1"
quiet = client.chat_postMessage(channel="C1", text="contract quiet reply", thread_ts=contract_root["ts"])
loud = client.chat_postMessage(channel="C1", text="contract loud reply", thread_ts=contract_root["ts"], reply_broadcast=True)
nested = client.chat_postMessage(channel="C1", text="contract reply to a reply", thread_ts=quiet["ts"])
assert nested["message"]["thread_ts"] == contract_root["ts"]
assert client.reactions_add(channel="C1", timestamp=contract_root["ts"], name="eyes")["ok"] is True
assert client.pins_add(channel="C1", timestamp=contract_root["ts"])["ok"] is True
window = client.conversations_history(channel="C1", latest=contract_root["ts"], inclusive=True, limit=1)
assert [message["ts"] for message in window["messages"]] == [contract_root["ts"]]
parent = window["messages"][0]
assert parent["thread_ts"] == contract_root["ts"]
assert parent["reply_count"] == 3 and parent["reply_users"] == ["U1"] and parent["reply_users_count"] == 1
assert parent["latest_reply"] == nested["ts"]
assert parent["reactions"] == [{"name": "eyes", "users": ["U1"], "count": 1}]
assert parent["pinned_to"] == ["C1"]
assert parent["blocks"][0]["text"]["text"] == "contract block"
recent = [message["text"] for message in client.conversations_history(channel="C1", oldest=contract_root["ts"])["messages"]]
assert recent == ["contract loud reply"], recent
whole_thread = client.conversations_replies(channel="C1", ts=quiet["ts"])
assert [message["ts"] for message in whole_thread["messages"]] == [contract_root["ts"], quiet["ts"], loud["ts"], nested["ts"]]
pinned_items = [item for item in client.pins_list(channel="C1")["items"] if item["message"]["ts"] == contract_root["ts"]]
assert len(pinned_items) == 1 and pinned_items[0]["message"]["text"] == "contract root"
assert pinned_items[0]["message"]["permalink"].startswith(api_origin + "/archives/C1/p")
reacted = client.reactions_get(channel="C1", timestamp=contract_root["ts"])
assert reacted["type"] == "message" and reacted["channel"] == "C1" and reacted["message"]["text"] == "contract root"
assert client.chat_getPermalink(channel="C1", message_ts=contract_root["ts"])["permalink"].startswith(api_origin + "/archives/C1/p")
kept = client.chat_update(channel="C1", ts=contract_root["ts"], text="contract root edited")
assert kept["message"]["blocks"][0]["text"]["text"] == "contract block"
try:
    client.chat_update(channel="C1", ts=quiet["ts"], text="")
except SlackApiError as error:
    assert error.response["error"] == "no_text"
else:
    raise AssertionError("an update that empties a text-only message was accepted")
assert client.users_list(limit=0)["ok"] is True
assert client.conversations_history(channel="C1", limit=0)["ok"] is True
assert client.pins_remove(channel="C1", timestamp=contract_root["ts"])["ok"] is True

try:
    client.api_test(error="synthetic")
except SlackApiError as error:
    assert error.response["ok"] is False
    assert error.response["error"] == "synthetic"
else:
    raise AssertionError("api.test error was not raised")

revoked = client.auth_revoke(test=True)
assert revoked["ok"] is True
assert revoked["revoked"] is False
uninstall_client = WebClient(token="xoxp-uninstall-python", base_url=os.environ.get("SAMEOLDCHAT_API_URL", "http://127.0.0.1:18080/api/"))
uninstalled = uninstall_client.apps_uninstall(client_id="uninstall-python", client_secret="uninstall-secret")
assert uninstalled["ok"] is True



# An app installed from nothing through slack_sdk.oauth, the pieces a Bolt
# OAuth flow is built from: the state store and URL generator start the
# install, the fixture approves the authorize URL as U1 through the service
# call the consent page makes, and oauth.v2.access redeems the code into an
# Installation the installation store keeps.
oauth_directory = tempfile.mkdtemp()
state_store = FileOAuthStateStore(expiration_seconds=300, base_dir=oauth_directory)
installation_store = FileInstallationStore(base_dir=oauth_directory)
oauth_client = WebClient(base_url=client.base_url)


def install(scopes, user_scopes, redirect_uri=None):
    generator = AuthorizeUrlGenerator(
        client_id="install-client",
        scopes=scopes,
        user_scopes=user_scopes,
        redirect_uri=redirect_uri,
        authorization_url=api_origin + "/qualification/authorize",
    )
    state = state_store.issue()
    authorize_url = urllib.parse.urlparse(generator.generate(state))
    connection = http.client.HTTPConnection(authorize_url.hostname, authorize_url.port)
    connection.request("GET", authorize_url.path + "?" + authorize_url.query)
    approved = connection.getresponse()
    approved.read()
    assert approved.status == 302, approved.status
    callback = urllib.parse.parse_qs(urllib.parse.urlparse(approved.getheader("Location")).query)
    assert state_store.consume(callback["state"][0]) is True
    arguments = {"client_id": "install-client", "client_secret": "install-secret", "code": callback["code"][0]}
    if redirect_uri is not None:
        arguments["redirect_uri"] = redirect_uri
    response = oauth_client.oauth_v2_access(**arguments)
    assert response["ok"] is True
    installer = response.get("authed_user") or {}
    bot_token = response.get("access_token")
    installation = Installation(
        app_id=response["app_id"],
        enterprise_id=(response.get("enterprise") or {}).get("id"),
        team_id=response["team"]["id"],
        team_name=response["team"]["name"],
        bot_token=bot_token,
        bot_id=WebClient(token=bot_token, base_url=client.base_url).auth_test()["bot_id"] if bot_token else None,
        bot_user_id=response.get("bot_user_id"),
        bot_scopes=response.get("scope"),
        user_id=installer["id"],
        user_token=installer.get("access_token"),
        user_scopes=installer.get("scope"),
        is_enterprise_install=response.get("is_enterprise_install"),
        token_type=response.get("token_type"),
    )
    installation_store.save(installation)
    return installation


first_install = install(["chat:write"], ["search:read"], "https://example.com/install")
assert first_install.team_id == "T1"
assert first_install.team_name
assert first_install.user_id == "U1"
assert first_install.user_token.startswith("xoxp-")
assert first_install.bot_token.startswith("xoxb-")
stored_bot = installation_store.find_bot(enterprise_id=None, team_id="T1")
assert stored_bot.bot_token == first_install.bot_token
assert WebClient(token=stored_bot.bot_token, base_url=client.base_url).auth_test()["user_id"] == first_install.bot_user_id
# A reinstall that leaves the redirect implied keeps the same bot user.
reinstall = install(["chat:write"], [])
assert reinstall.bot_user_id == first_install.bot_user_id
assert reinstall.bot_id == first_install.bot_id
# A user-scope-only install is redeemable and carries no bot.
user_install = install([], ["search:read"])
assert user_install.bot_token is None
assert user_install.user_id == "U1"
assert WebClient(token=user_install.user_token, base_url=client.base_url).auth_test()["user_id"] == "U1"
try:
    oauth_client.oauth_v2_access(client_id="install-client", client_secret="wrong", code="unused")
    raise AssertionError("a wrong client secret was accepted")
except SlackApiError as error:
    assert error.response["error"] == "bad_client_secret"

# Sign in with Slack, as a relying party that only changed Slack's URLs walks
# it: discover the endpoints, send the member to authorize with a nonce, redeem
# the code, and verify the ID token against the published keys. The RS256 check
# is RSASSA-PKCS1-v1_5 written out with the standard library, so no JWT
# library's leniency stands between the token and the verdict.
def base64url(value):
    return base64.urlsafe_b64decode(value + "=" * (-len(value) % 4))


def verify_rs256(token, key):
    signed, _, signature = token.rpartition(".")
    modulus = int.from_bytes(base64url(key["n"]), "big")
    exponent = int.from_bytes(base64url(key["e"]), "big")
    length = (modulus.bit_length() + 7) // 8
    recovered = pow(int.from_bytes(base64url(signature), "big"), exponent, modulus).to_bytes(length, "big")
    digest_info = bytes.fromhex("3031300d060960864801650304020105000420") + hashlib.sha256(signed.encode()).digest()
    assert recovered == b"\x00\x01" + b"\xff" * (length - len(digest_info) - 3) + b"\x00" + digest_info, "the ID token signature does not verify"


discovery = json.load(urllib.request.urlopen(api_origin + "/.well-known/openid-configuration"))
assert discovery["issuer"] == api_origin, discovery
assert discovery["authorization_endpoint"] == api_origin + "/openid/connect/authorize", discovery
assert discovery["token_endpoint"] == api_origin + "/api/openid.connect.token", discovery
assert discovery["id_token_signing_alg_values_supported"] == ["RS256"], discovery
key_set = json.load(urllib.request.urlopen(discovery["jwks_uri"]))
sign_in = OpenIDConnectAuthorizeUrlGenerator(
    client_id="install-client",
    scopes=["openid", "email", "profile"],
    redirect_uri="https://example.com/install",
    authorization_url=api_origin + "/qualification/openid/authorize",
)
sign_in_state = state_store.issue()
sign_in_url = urllib.parse.urlparse(sign_in.generate(sign_in_state, nonce="python-nonce"))
connection = http.client.HTTPConnection(sign_in_url.hostname, sign_in_url.port)
connection.request("GET", sign_in_url.path + "?" + sign_in_url.query)
signed_in = connection.getresponse()
signed_in.read()
assert signed_in.status == 302, signed_in.status
sign_in_callback = urllib.parse.parse_qs(urllib.parse.urlparse(signed_in.getheader("Location")).query)
assert state_store.consume(sign_in_callback["state"][0]) is True
identity = oauth_client.openid_connect_token(
    client_id="install-client",
    client_secret="install-secret",
    code=sign_in_callback["code"][0],
    redirect_uri="https://example.com/install",
)
assert identity["ok"] is True
id_token = identity["id_token"]
id_header = json.loads(base64url(id_token.split(".")[0]))
id_claims = json.loads(base64url(id_token.split(".")[1]))
assert id_header["alg"] == "RS256", id_header
signing_key = next(key for key in key_set["keys"] if key["kid"] == id_header["kid"])
verify_rs256(id_token, signing_key)
assert id_claims["iss"] == discovery["issuer"], id_claims
assert id_claims["aud"] == "install-client", id_claims
assert id_claims["nonce"] == "python-nonce", id_claims
assert id_claims["sub"] == "U1" and id_claims["https://slack.com/team_id"] == "T1", id_claims
assert id_claims["exp"] > time.time() >= id_claims["iat"] - 60, id_claims

# agents.conversations.* (Slack Code): a code channel created from a message
# is described with a context bar and an agent resource, and archived with its
# summary shared back on the message the work began from. slack_sdk makes
# name a required keyword, so this channel is named rather than named after
# its origin.
code_origin = client.chat_postMessage(channel="C1", text="Python code channel task")
code_channel = client.agents_conversations_create(
    name="Python code channel", origin_channel_id="C1", origin_message_ts=code_origin["ts"], session_id="python-session"
)
assert code_channel["ok"] is True
code_channel_again = client.agents_conversations_create(name="Ignored", session_id="python-session")
assert code_channel_again["channel_id"] == code_channel["channel_id"]
code_properties = client.agents_conversations_setProperties(
    channel_id=code_channel["channel_id"],
    code_channel={"context_bar_items": [{"key": "branch", "label": "agent/fix", "icon": "branch"}]},
    agent_resource={"title": "Fix", "provider": "github"},
)
assert code_properties["ok"] is True
code_info = client.conversations_info(channel=code_channel["channel_id"])
assert code_info["channel"]["name"] == "python-code-channel", code_info
assert code_info["channel"]["properties"]["code_channel"]["context_bar_items"][0]["key"] == "branch"
# A code channel's views are tabs keyed by the agent: setting a key again
# updates the same view one version on, and removing it by key drops the tab.
code_view = client.agents_conversations_setView(
    channel_id=code_channel["channel_id"], view_key="reports/coverage.html", content="<!doctype html><p>81%</p>",
    csp={"resource_domains": ["https://cdn.jsdelivr.net"]},
)
assert code_view["ok"] is True and code_view["content_version"] == 1, code_view
code_view_again = client.agents_conversations_setView(
    channel_id=code_channel["channel_id"], view_key="reports/coverage.html", content="<!doctype html><p>84%</p>"
)
assert code_view_again["view_id"] == code_view["view_id"] and code_view_again["content_version"] == 2, code_view_again
client.agents_conversations_setView(
    channel_id=code_channel["channel_id"], type="diff", content="--- a/x\n+++ b/x\n@@ -1 +1 @@\n-a\n+b\n", base_branch="main", head_branch="fix"
)
code_views = client.agents_conversations_listViews(channel_id=code_channel["channel_id"])
assert [view["label"] for view in code_views["views"]] == ["coverage", "Diff"], code_views
code_view_removed = client.agents_conversations_removeView(channel_id=code_channel["channel_id"], view_id=code_view["view_id"])
assert code_view_removed["ok"] is True
assert len(client.agents_conversations_listViews(channel_id=code_channel["channel_id"])["views"]) == 1
# The agent registers its commands, shows a canvas in the channel, reads it
# and rewrites it, and only the section it changed is counted.
code_commands = client.agents_conversations_setCommands(
    channel_id=code_channel["channel_id"],
    commands=[{"name": "review", "description": "Review the diff", "argument_hint": "[path]", "should_escape": True}],
)
assert code_commands["ok"] is True and code_commands["command_count"] == 1, code_commands
code_canvas = client.canvases_create(title="Python plan", document_content={"type": "markdown", "markdown": "# Plan\n\nPort the cron."})
client.agents_conversations_setView(channel_id=code_channel["channel_id"], type="canvas", view_key="plan", canvas_id=code_canvas["canvas_id"])
code_canvas_read = client.agents_conversations_getCanvas(channel=code_channel["channel_id"], canvas_id=code_canvas["canvas_id"])
assert code_canvas_read["title"] == "Python plan" and code_canvas_read["content"] == "# Plan\n\nPort the cron.\n", code_canvas_read
code_canvas_set = client.agents_conversations_setCanvasContent(
    channel=code_channel["channel_id"], canvas_id=code_canvas["canvas_id"], content="# Plan\n\nShip it."
)
assert code_canvas_set["sections_changed_count"] == 1, code_canvas_set
code_summary = client.chat_postMessage(channel=code_channel["channel_id"], text="Python summary")
code_archived = client.agents_conversations_archive(channel_id=code_channel["channel_id"], summary_message_ts=code_summary["ts"])
assert code_archived["ok"] is True
code_shared = client.conversations_replies(channel="C1", ts=code_origin["ts"])
assert any(message["text"] == "Python summary" for message in code_shared["messages"])

print("python-slack-sdk qualification passed")
