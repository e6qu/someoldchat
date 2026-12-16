import assert from "node:assert/strict";
import { createPublicKey, verify } from "node:crypto";
import http from "node:http";
import { InstallProvider } from "@slack/oauth";
import { LogLevel, WebClient } from "@slack/web-api";

const apiUrl = process.env.SAMEOLDCHAT_API_URL ?? "http://127.0.0.1:18080/api/";
const token = process.env.SAMEOLDCHAT_API_TOKEN ?? "xoxb-test";
const clientOptions = {
	slackApiUrl: apiUrl,
	...(process.env.SAMEOLDCHAT_SDK_DEBUG === "1" ? { logLevel: LogLevel.DEBUG } : {}),
};
const client = new WebClient(token, clientOptions);
// Slack grants admin scopes to user tokens only and refuses a bot on every
// admin method, so those calls, and app configuration calls,
// carry the workspace owner's user token.
const adminClient = new WebClient(process.env.SAMEOLDCHAT_ADMIN_TOKEN ?? "xoxp-admin-qualification", clientOptions);
const apiOrigin = new URL(apiUrl).origin;
const userClient = new WebClient("xoxp-user-qualification", clientOptions);
const reminderClient = new WebClient("xoxp-reminder-qualification", clientOptions);
const workflowClient = new WebClient("xoxb-workflow-qualification", clientOptions);
// The invited organization's own credential; see the Slack Connect walk below.
const externalClient = new WebClient("xoxb-external-org", clientOptions);
const thirdOrgClient = new WebClient("xoxb-third-org", clientOptions);
const appClient = new WebClient(process.env.SAMEOLDCHAT_APP_TOKEN ?? "xapp-test", clientOptions);
const configurationClient = new WebClient(process.env.SAMEOLDCHAT_CONFIGURATION_TOKEN ?? "xoxe.xoxp-qualification", clientOptions);

const socketMode = await appClient.apiCall("apps.connections.open");
assert.equal(socketMode.ok, true);
assert.equal(socketMode.url.startsWith("ws://127.0.0.1:18080/socket-mode?connection_id="), true);

const success = await client.api.test();
assert.equal(success.ok, true);
// blocks.validate is newer than the SDK's generated convenience namespace,
// so exercise it through the official client's supported raw-method path. This
// still qualifies the SDK's argument serialization and response decoding.
const validBlocks = await client.apiCall("blocks.validate", {
	blocks: [{ type: "section", text: { type: "plain_text", text: "SDK validated" } }],
});
assert.equal(validBlocks.ok, true);
const validMessageBlocks = await client.apiCall("blocks.validate", {
	message: { text: "fallback", blocks: [{ type: "divider" }] },
});
assert.equal(validMessageBlocks.ok, true);
const validViewBlocks = await client.apiCall("blocks.validate", {
	view: {
		type: "modal",
		title: { type: "plain_text", text: "SDK view" },
		blocks: [{ type: "section", text: { type: "mrkdwn", text: "*Valid*" } }],
	},
});
assert.equal(validViewBlocks.ok, true);

// @slack/web-api 8.2.0 does not currently generate convenience methods for
// apps.datastore.*, so qualify the documented methods through WebClient's
// supported raw-method path. This still exercises the official SDK's JSON
// argument serialization, bearer authentication, error handling, and response
// decoding against the current Slack wire contract.
const datastorePut = await client.apiCall("apps.datastore.put", {
	datastore: "incidents",
	item: { id: "SDK-1", title: "Investigate", priority: 1 },
});
assert.equal(datastorePut.ok, true);
assert.deepEqual(datastorePut.item, { id: "SDK-1", priority: 1, title: "Investigate" });
const datastoreGet = await client.apiCall("apps.datastore.get", {
	datastore: "incidents",
	id: "SDK-1",
});
assert.equal(datastoreGet.ok, true);
assert.equal(datastoreGet.item.title, "Investigate");
const datastoreUpdate = await client.apiCall("apps.datastore.update", {
	datastore: "incidents",
	item: { id: "SDK-1", priority: 2 },
});
assert.equal(datastoreUpdate.ok, true);
assert.equal(datastoreUpdate.item.title, "Investigate");
assert.equal(datastoreUpdate.item.priority, 2);
const datastoreBulkPut = await client.apiCall("apps.datastore.bulkPut", {
	datastore: "incidents",
	items: [
		{ id: "SDK-2", title: "Mitigate" },
		{ id: "SDK-3", title: "Recover", priority: 3 },
	],
});
assert.equal(datastoreBulkPut.ok, true);
assert.deepEqual(datastoreBulkPut.failed_items, []);
const datastoreBulkGet = await client.apiCall("apps.datastore.bulkGet", {
	datastore: "incidents",
	ids: ["SDK-3", "missing", "SDK-1"],
});
assert.equal(datastoreBulkGet.ok, true);
assert.deepEqual(datastoreBulkGet.items.map((item) => item.id), ["SDK-3", "SDK-1"]);
const datastoreQueryPageOne = await client.apiCall("apps.datastore.query", {
	datastore: "incidents",
	expression: "#priority >= :minimum",
	expression_attributes: { "#priority": "priority" },
	expression_values: { ":minimum": 3 },
	limit: 1,
});
assert.equal(datastoreQueryPageOne.ok, true);
assert.deepEqual(datastoreQueryPageOne.items, []);
assert.equal(typeof datastoreQueryPageOne.response_metadata.next_cursor, "string");
assert.notEqual(datastoreQueryPageOne.response_metadata.next_cursor, "");
const datastoreCount = await client.apiCall("apps.datastore.count", {
	datastore: "incidents",
	expression: "contains (#title, :term)",
	expression_attributes: { "#title": "title" },
	expression_values: { ":term": "i" },
});
assert.equal(datastoreCount.ok, true);
assert.equal(datastoreCount.count, 2);
const datastoreBulkDelete = await client.apiCall("apps.datastore.bulkDelete", {
	datastore: "incidents",
	ids: ["SDK-2", "SDK-3"],
});
assert.equal(datastoreBulkDelete.ok, true);
assert.deepEqual(datastoreBulkDelete.failed_items, []);
assert.equal((await client.apiCall("apps.datastore.delete", {
	datastore: "incidents",
	id: "SDK-1",
})).ok, true);
const missingDatastoreItem = await client.apiCall("apps.datastore.get", {
	datastore: "incidents",
	id: "SDK-1",
});
assert.equal(missingDatastoreItem.ok, true);
assert.deepEqual(missingDatastoreItem.item, {});

// Exercise the current typed App Manifest surface, not only SameOldChat's raw
// HTTP handlers. This catches argument serialization and response-shape drift
// in @slack/web-api itself.
const qualificationManifest = {
	display_information: { name: "SDK Manifest Qualification", description: "created by the official SDK" },
	oauth_config: {
		redirect_urls: ["https://example.com/oauth"],
		scopes: { bot: ["chat:write"] },
	},
	settings: { socket_mode_enabled: true },
};
const manifestValidation = await configurationClient.apps.manifest.validate({ manifest: qualificationManifest });
assert.equal(manifestValidation.ok, true);
assert.deepEqual(manifestValidation.errors, []);
const manifestCreation = await configurationClient.apps.manifest.create({ manifest: qualificationManifest });
assert.equal(manifestCreation.ok, true);
assert.match(manifestCreation.app_id, /^A/);
assert.equal(typeof manifestCreation.credentials.client_secret, "string");
assert.equal(typeof manifestCreation.credentials.signing_secret, "string");
assert.equal(typeof manifestCreation.oauth_authorize_url, "string");
const manifestExport = await configurationClient.apps.manifest.export({ app_id: manifestCreation.app_id });
assert.equal(manifestExport.ok, true);
assert.equal(manifestExport.manifest.display_information.name, "SDK Manifest Qualification");
const updatedQualificationManifest = structuredClone(qualificationManifest);
updatedQualificationManifest.display_information.name = "SDK Manifest Updated";
updatedQualificationManifest.oauth_config.scopes.bot.push("commands");
const manifestUpdate = await configurationClient.apps.manifest.update({
	app_id: manifestCreation.app_id,
	manifest: updatedQualificationManifest,
});
assert.equal(manifestUpdate.ok, true);
assert.equal(manifestUpdate.permissions_updated, true);
const rotatedConfiguration = await configurationClient.tooling.tokens.rotate({ refresh_token: "xoxe-qualification" });
assert.equal(rotatedConfiguration.ok, true);
assert.match(rotatedConfiguration.token, /^xoxe\.xoxp-/);
assert.match(rotatedConfiguration.refresh_token, /^xoxe-/);
assert.equal(rotatedConfiguration.team_id, "T1");
assert.equal(rotatedConfiguration.user_id, "U1");
const rotatedConfigurationClient = new WebClient(rotatedConfiguration.token, clientOptions);
const manifestDeletion = await rotatedConfigurationClient.apps.manifest.delete({ app_id: manifestCreation.app_id });
assert.equal(manifestDeletion.ok, true);

const identity = await client.auth.test();
assert.equal(identity.ok, true);
assert.equal(identity.team_id, "T1");
assert.equal(identity.user_id, "U1");
assert.equal(identity.bot_id, "B1");
assert.equal(identity.is_enterprise_install, false);
assert.equal((await client.apiCall("entity.presentDetails", {
	trigger_id: "entity-details-trigger",
	metadata: { entity_type: "slack#/entities/file" },
	user_auth_required: true,
	user_auth_url: "https://example.com/login",
})).ok, true);
assert.equal((await client.apiCall("entity.presentComments", {
	trigger_id: "entity-comments-trigger",
	comments: [{ id: "comment-1", can_delete: true }],
	delete_action_id: "delete-comment",
})).ok, true);
assert.equal((await client.apiCall("entity.acknowledgeCommentAction", {
	trigger_id: "entity-ack-trigger",
	comment: { id: "comment-1", value: "saved" },
})).ok, true);
const createdList = await client.apiCall("slackLists.create", {
	name: "SDK qualification list",
	description_blocks: [{ type: "rich_text", elements: [] }],
	schema: [{ key: "title", name: "Title", type: "text", is_primary_column: true }],
});
assert.equal(createdList.ok, true);
assert.match(createdList.list.id, /^F/);
const createdListItem = await client.apiCall("slackLists.items.create", {
	list_id: createdList.list.id,
	initial_fields: [{ column_id: "title", value: "first row" }],
});
assert.equal(createdListItem.ok, true);
assert.match(createdListItem.item.id, /^Rec/);
const listItemInfo = await client.apiCall("slackLists.items.info", {
	list_id: createdList.list.id,
	id: createdListItem.item.id,
});
assert.equal(listItemInfo.ok, true);
assert.equal(listItemInfo.item.id, createdListItem.item.id);
const updatedList = await client.apiCall("slackLists.update", {
	id: createdList.list.id,
	name: "SDK qualification list updated",
	todo_mode: true,
});
assert.equal(updatedList.ok, true);
assert.equal(updatedList.list.name, "SDK qualification list updated");
const listedItems = await client.apiCall("slackLists.items.list", { list_id: createdList.list.id, limit: 10 });
assert.equal(listedItems.ok, true);
assert.equal(listedItems.items.length, 1);
assert.equal((await client.apiCall("slackLists.items.update", {
	list_id: createdList.list.id,
	cells: [{ row_id: createdListItem.item.id, column_id: "title", value: "updated row" }],
})).ok, true);
assert.equal((await client.apiCall("slackLists.access.set", {
	list_id: createdList.list.id,
	access_level: "read",
	channel_ids: ["C1"],
})).ok, true);
assert.equal((await client.apiCall("slackLists.access.delete", {
	list_id: createdList.list.id,
	channel_ids: ["C1"],
})).ok, true);
const listItemTwo = await client.apiCall("slackLists.items.create", {
	list_id: createdList.list.id,
	initial_fields: [{ column_id: "title", value: "second row" }],
});
const listItemThree = await client.apiCall("slackLists.items.create", {
	list_id: createdList.list.id,
	initial_fields: [{ column_id: "title", value: "third row" }],
});
assert.equal(listItemTwo.ok, true);
assert.equal(listItemThree.ok, true);
assert.equal((await client.apiCall("slackLists.items.deleteMultiple", {
	list_id: createdList.list.id,
	ids: [listItemTwo.item.id, listItemThree.item.id],
})).ok, true);
const startedListDownload = await client.apiCall("slackLists.download.start", { list_id: createdList.list.id, include_archived: true });
assert.equal(startedListDownload.ok, true);
const listDownload = await client.apiCall("slackLists.download.get", {
	list_id: createdList.list.id,
	job_id: startedListDownload.job_id,
});
assert.equal(listDownload.ok, true);
assert.equal(listDownload.status, "COMPLETED");
assert.equal(listDownload.download_url.includes("/internal/slack-lists/download.csv"), true);
assert.equal((await client.apiCall("slackLists.items.delete", {
	list_id: createdList.list.id,
	id: createdListItem.item.id,
})).ok, true);
const bot = await client.bots.info({ bot: "B1" });
assert.equal(bot.ok, true);
assert.equal(bot.bot.id, "B1");
const accessLogs = await adminClient.team.accessLogs({ count: 1 });
assert.equal(accessLogs.ok, true);
assert.equal(Array.isArray(accessLogs.logins), true);
const billableInfo = await adminClient.team.billableInfo({ user: "U1" });
assert.equal(billableInfo.ok, true);
assert.equal(billableInfo.billable_info.U1.billing_active, true);
const integrationLogs = await adminClient.team.integrationLogs({ count: 1 });
assert.equal(integrationLogs.ok, true);
// admin.workflows.*: an administrator finds workflows across the workspace and
// takes one out of service. The walk asserts the shape of the search and the
// refusal for a workflow that is not there, which is the case the fixture can
// reach without authoring one.
const workflowSearch = await adminClient.admin.workflows.search({ query: "", limit: 10 });
assert.equal(workflowSearch.ok, true);
assert.equal(Array.isArray(workflowSearch.workflows), true);
await assert.rejects(
  () => adminClient.admin.workflows.unpublish({ workflow_ids: ["Wf-not-here"] }),
  (error) => String(error).includes("workflow_not_found"),
);

// The pinned client exposes no typed method for this one, so the walk issues
// it through apiCall. A genuine client still sends the request.
const expiration = await adminClient.apiCall("admin.users.getExpiration", { user_id: "U1" });
assert.equal(expiration.ok, true);
assert.equal(typeof expiration.expiration_ts, "number");

const contacts = await client.users.discoverableContacts.lookup({ email: "alice@example.com" });
assert.equal(contacts.ok, true);
assert.equal(typeof contacts.is_discoverable, "boolean");

// app_ids is required; A3's manifest declares the triage function.
const adminFunctions = await adminClient.admin.functions.list({ app_ids: ["A3"] });
assert.equal(adminFunctions.ok, true);
assert.deepEqual(adminFunctions.functions.map((fn) => fn.callback_id), ["triage"]);

const cancelled = await adminClient.apiCall("admin.apps.requests.cancel", { request_id: "Rq-sdk" });
assert.equal(cancelled.ok, true);

// Bulk channel administration. The walk pins the refusal for a channel that is
// not here; archiving the fixture's channels would take the rest of the walk
// with them.
await assert.rejects(
  () => adminClient.admin.conversations.bulkArchive({ channel_ids: ["C-not-here"] }),
  (error) => String(error).includes("channel_not_found"),
);
await assert.rejects(
  () => adminClient.admin.conversations.bulkDelete({ channel_ids: ["C-not-here"] }),
  (error) => String(error).includes("channel_not_found"),
);

// An administrator removes an app without holding its client secret. The walk
// pins the refusal for an app nobody has heard of; uninstalling the fixture's
// own app would take the rest of the walk's app calls with it.
await assert.rejects(
  () => adminClient.admin.apps.uninstall({ app_id: "A-not-here", team_ids: ["T1"] }),
  (error) => String(error).includes("app_not_found"),
);

await assert.rejects(
  () => adminClient.admin.workflows.collaborators.add({ workflow_ids: ["Wf-not-here"], collaborator_ids: ["U1"] }),
  (error) => String(error).includes("workflow_not_found"),
);
await assert.rejects(
  () => adminClient.admin.workflows.collaborators.remove({ workflow_ids: ["Wf-not-here"], collaborator_ids: ["U1"] }),
  (error) => String(error).includes("workflow_not_found"),
);

// Session administration: the list must describe sessions without carrying the
// credential it describes, so the walk asserts the token is absent rather than
// merely that the call succeeded.
const sessions = await adminClient.admin.users.session.list({ user_id: "U1" });
assert.equal(sessions.ok, true);
assert.equal(Array.isArray(sessions.active_sessions), true);
assert.equal(JSON.stringify(sessions).includes("token-"), false);
const bulkReset = await adminClient.admin.users.session.resetBulk({ user_ids: ["U1"], mobile_only: true });
assert.equal(bulkReset.ok, true);

// team.externalTeams.* is the whole-organization half of Slack Connect. The
// walk exercises the read and the refusal: this fixture shares no channels with
// another organization, so disconnecting one is the "no such connection" answer
// rather than a success, which is the case worth pinning — reporting success
// would tell an administrator they had ended a connection that never existed.
const externalTeams = await client.team.externalTeams.list({ limit: 10 });
assert.equal(externalTeams.ok, true);
assert.equal(Array.isArray(externalTeams.organizations), true);
await assert.rejects(
  () => client.team.externalTeams.disconnect({ target_team: "T-not-connected" }),
  (error) => String(error).includes("team_not_found"),
);
const migration = await client.migration.exchange({ users: "U1" });
assert.equal(migration.ok, true);
assert.equal(migration.user_id_map.U1, "W1");
const reverseMigration = await client.migration.exchange({ users: "W1", to_old: true });
assert.equal(reverseMigration.ok, true);
assert.equal(reverseMigration.user_id_map.W1, "U1");
const oauth = await client.oauth.access({
  client_id: "qualification-client",
  client_secret: "qualification-secret",
  code: "qualification-code",
  redirect_uri: "https://example.com/oauth",
});
assert.equal(oauth.ok, true);
assert.equal(typeof oauth.access_token, "string");
const oauthV2 = await client.oauth.v2.access({
  client_id: "qualification-client",
  client_secret: "qualification-secret",
  code: "qualification-v2-code",
  redirect_uri: "https://example.com/oauth",
});
assert.equal(oauthV2.ok, true);
assert.equal(oauthV2.authed_user.id, "U1");
assert.equal(oauthV2.token_type, "bot");
assert.equal(oauthV2.bot_user_id, "U1");
assert.equal(oauthV2.access_token.startsWith("xoxe.xoxb-"), true);
assert.equal(oauthV2.refresh_token.startsWith("xoxe-"), true);
assert.equal(oauthV2.expires_in, 43200);
assert.equal(oauthV2.authed_user.access_token.startsWith("xoxe.xoxp-"), true);
assert.equal(oauthV2.authed_user.refresh_token.startsWith("xoxe-"), true);
assert.equal(oauthV2.authed_user.expires_in, 43200);
assert.equal(oauthV2.authed_user.token_type, "user");
assert.equal(typeof oauthV2.authed_user.scope, "string");
const oauthV2Refreshed = await client.oauth.v2.access({
  client_id: "qualification-client",
  client_secret: "qualification-secret",
  grant_type: "refresh_token",
  refresh_token: oauthV2.refresh_token,
});
assert.equal(oauthV2Refreshed.ok, true);
assert.equal(oauthV2Refreshed.token_type, "bot");
assert.equal(oauthV2Refreshed.access_token.startsWith("xoxe.xoxb-"), true);
assert.equal(oauthV2Refreshed.refresh_token.startsWith("xoxe-"), true);
assert.notEqual(oauthV2Refreshed.refresh_token, oauthV2.refresh_token);
assert.equal(oauthV2Refreshed.expires_in, 43200);
const oauthV2User = await client.apiCall("oauth.v2.user.access", {
  client_id: "qualification-client",
  client_secret: "qualification-secret",
  code: "qualification-v2-user-code",
  redirect_uri: "https://example.com/oauth",
});
assert.equal(oauthV2User.ok, true);
assert.equal(oauthV2User.access_token, undefined);
assert.equal(oauthV2User.authed_user.id, "U1");
assert.equal(oauthV2User.authed_user.token_type, "user");
assert.equal(oauthV2User.authed_user.access_token.startsWith("xoxe.xoxp-"), true);
assert.equal(oauthV2User.authed_user.refresh_token.startsWith("xoxe-"), true);
assert.equal(oauthV2User.authed_user.expires_in, 43200);
const oauthV2Exchanged = await client.oauth.v2.exchange({
  client_id: "qualification-client",
  client_secret: "qualification-secret",
  token: "xoxb-qualification-legacy",
});
assert.equal(oauthV2Exchanged.ok, true);
assert.equal(oauthV2Exchanged.token_type, "bot");
assert.equal(oauthV2Exchanged.access_token.startsWith("xoxe.xoxb-"), true);
assert.equal(oauthV2Exchanged.refresh_token.startsWith("xoxe-"), true);
assert.equal(oauthV2Exchanged.expires_in, 43200);
const oauthToken = await client.apiCall("oauth.token", {
	client_id: "qualification-client",
	client_secret: "qualification-secret",
	code: "qualification-token-code",
	redirect_uri: "https://example.com/oauth",
});
assert.equal(oauthToken.ok, true);
assert.equal(typeof oauthToken.access_token, "string");
const openidToken = await client.apiCall("openid.connect.token", {
	client_id: "qualification-client",
	client_secret: "qualification-secret",
	code: "qualification-openid-code",
	redirect_uri: "https://example.com/oauth",
	grant_type: "authorization_code",
});
assert.equal(openidToken.ok, true);
assert.equal(openidToken.token_type, "Bearer");
assert.equal(typeof openidToken.id_token, "string");
assert.equal(typeof openidToken.refresh_token, "string");
// A relying party that only changed Slack's URLs discovers this deployment's
// issuer and key set and verifies the ID token with Node's own JWK and RS256
// support, the way it verifies Slack's.
const discovery = await (await fetch(`${apiOrigin}/.well-known/openid-configuration`)).json();
assert.equal(discovery.issuer, apiOrigin);
assert.equal(discovery.jwks_uri, `${apiOrigin}/openid/connect/keys`);
assert.deepEqual(discovery.id_token_signing_alg_values_supported, ["RS256"]);
const keySet = await (await fetch(discovery.jwks_uri)).json();
const [idHeader, idPayload, idSignature] = openidToken.id_token.split(".");
const idTokenHeader = JSON.parse(Buffer.from(idHeader, "base64url").toString());
const idTokenClaims = JSON.parse(Buffer.from(idPayload, "base64url").toString());
assert.equal(idTokenHeader.alg, "RS256");
const signingJWK = keySet.keys.find((key) => key.kid === idTokenHeader.kid);
assert.ok(signingJWK, `no published key named ${idTokenHeader.kid}`);
assert.equal(
	verify("RSA-SHA256", Buffer.from(`${idHeader}.${idPayload}`), createPublicKey({ key: signingJWK, format: "jwk" }), Buffer.from(idSignature, "base64url")),
	true,
);
assert.equal(idTokenClaims.iss, discovery.issuer);
assert.equal(idTokenClaims.aud, "qualification-client");
assert.equal(idTokenClaims.sub, "U1");
const openidInfo = await client.apiCall("openid.connect.userInfo", { token: openidToken.access_token });
assert.equal(openidInfo.ok, true);
assert.equal(openidInfo.sub, "U1");
assert.equal(openidInfo["https://slack.com/team_id"], "T1");
const refreshedOpenIDToken = await client.apiCall("openid.connect.token", {
	client_id: "qualification-client",
	client_secret: "qualification-secret",
	grant_type: "refresh_token",
	refresh_token: openidToken.refresh_token,
});
assert.equal(refreshedOpenIDToken.ok, true);
assert.notEqual(refreshedOpenIDToken.access_token, openidToken.access_token);
const eventContextResponse = await fetch(new URL("../qualification/event-context", process.env.SAMEOLDCHAT_API_URL ?? "http://127.0.0.1:18080/api/"));
assert.equal(eventContextResponse.ok, true);
const eventContext = await eventContextResponse.text();
const authorizations = await appClient.apps.event.authorizations.list({ event_context: eventContext });
assert.equal(authorizations.ok, true);
assert.equal(authorizations.authorizations[0].team_id, "T1");
assert.equal(authorizations.authorizations[0].is_bot, true);
const adminUsers = await adminClient.admin.users.list({ team_id: "T1", is_active: true, limit: 10 });
assert.equal(adminUsers.ok, true);
assert.equal(adminUsers.users.some((user) => user.id === "U1"), true);
assert.equal(adminUsers.users.every((user) => user.is_active === true), true);
const adminEmoji = await adminClient.admin.emoji.list();
assert.equal(adminEmoji.ok, true);
const adminTeams = await adminClient.admin.teams.list({ limit: 10 });
assert.equal(adminTeams.ok, true);
assert.equal(adminTeams.teams.some((team) => team.id === "T1"), true);
assert.equal((await adminClient.admin.emoji.add({ name: "qualified", url: "https://example.com/qualified.png" })).ok, true);
assert.equal((await adminClient.admin.emoji.addAlias({ name: "qualified-alias", alias_for: "qualified" })).ok, true);
assert.equal((await adminClient.admin.emoji.rename({ name: "qualified", new_name: "qualified-renamed" })).ok, true);
assert.equal((await adminClient.admin.emoji.remove({ name: "qualified-alias" })).ok, true);
assert.equal((await adminClient.admin.emoji.remove({ name: "qualified-renamed" })).ok, true);
assert.equal((await adminClient.admin.conversations.rename({ channel_id: "C2", name: "renamed-lifecycle" })).ok, true);
assert.equal((await adminClient.admin.conversations.archive({ channel_id: "C2" })).ok, true);
assert.equal((await adminClient.admin.conversations.unarchive({ channel_id: "C2" })).ok, true);
const adminTeamAdmins = await adminClient.admin.teams.admins.list({ team_id: "T1", limit: 10 });
assert.equal(adminTeamAdmins.ok, true);
assert.equal(adminTeamAdmins.admin_ids.includes("U2"), true);
const adminTeamOwners = await adminClient.admin.teams.owners.list({ team_id: "T1", limit: 10 });
assert.equal(adminTeamOwners.ok, true);
assert.equal(adminTeamOwners.owner_ids.includes("U1"), true);
const createdAdminTeam = await adminClient.admin.teams.create({
	team_domain: "sdk-created-workspace",
	team_name: "SDK Created Workspace",
	team_description: "created by SDK qualification",
	team_discoverability: "closed",
});
assert.equal(createdAdminTeam.ok, true);
assert.equal(typeof createdAdminTeam.team, "string");
const adminTeamSettings = await adminClient.admin.teams.settings.info({ team_id: "T1" });
assert.equal(adminTeamSettings.ok, true);
assert.equal(adminTeamSettings.team.id, "T1");
assert.equal(adminTeamSettings.team.name, "test");
assert.equal((await adminClient.admin.users.setAdmin({ team_id: "T1", user_id: "U2" })).ok, true);
assert.equal((await adminClient.admin.users.setOwner({ team_id: "T1", user_id: "U2" })).ok, true);
assert.equal((await adminClient.admin.users.setRegular({ team_id: "T1", user_id: "U2" })).ok, true);
assert.equal((await adminClient.admin.teams.settings.setName({ team_id: "T1", name: "qualified-test" })).ok, true);
assert.equal((await adminClient.admin.teams.settings.setDescription({ team_id: "T1", description: "qualified description" })).ok, true);
assert.equal((await adminClient.admin.teams.settings.setDiscoverability({ team_id: "T1", discoverability: "closed" })).ok, true);
assert.equal((await adminClient.admin.teams.settings.setIcon({ team_id: "T1", image_url: "https://example.com/qualified.png" })).ok, true);
assert.equal((await adminClient.admin.teams.settings.setDefaultChannels({ team_id: "T1", channel_ids: ["C1"] })).ok, true);
const inviteRequests = await adminClient.admin.inviteRequests.list({ team_id: "T1", limit: 10 });
assert.equal(inviteRequests.ok, true);
assert.equal(Array.isArray(inviteRequests.invite_requests), true);
const approvedInviteRequests = await adminClient.admin.inviteRequests.approved.list({ team_id: "T1", limit: 10 });
assert.equal(approvedInviteRequests.ok, true);
assert.equal(Array.isArray(approvedInviteRequests.approved_requests), true);
const deniedInviteRequests = await adminClient.admin.inviteRequests.denied.list({ team_id: "T1", limit: 10 });
assert.equal(deniedInviteRequests.ok, true);
assert.equal(Array.isArray(deniedInviteRequests.denied_requests), true);
assert.equal((await adminClient.admin.users.invite({
	team_id: "T1",
	email: "sdk-approve@example.com",
	channel_ids: ["C1"],
	is_restricted: false,
	is_ultra_restricted: false,
})).ok, true);
assert.equal((await adminClient.admin.users.invite({
	team_id: "T1",
	email: "sdk-deny@example.com",
	channel_ids: ["C1"],
	is_restricted: false,
	is_ultra_restricted: false,
})).ok, true);
const pendingInviteRequests = await adminClient.admin.inviteRequests.list({ team_id: "T1", limit: 10 });
const approvalRequest = pendingInviteRequests.invite_requests.find((request) => request.email === "sdk-approve@example.com");
const denialRequest = pendingInviteRequests.invite_requests.find((request) => request.email === "sdk-deny@example.com");
assert.equal(typeof approvalRequest?.id, "string");
assert.equal(typeof denialRequest?.id, "string");
assert.equal((await adminClient.admin.inviteRequests.approve({ team_id: "T1", invite_request_id: approvalRequest.id })).ok, true);
assert.equal((await adminClient.admin.inviteRequests.deny({ team_id: "T1", invite_request_id: denialRequest.id })).ok, true);
const approvedApps = await adminClient.admin.apps.approved.list({ team_id: "T1", limit: 10 });
assert.equal(approvedApps.ok, true);
assert.equal(Array.isArray(approvedApps.approved_apps), true);
const appRequests = await adminClient.admin.apps.requests.list({ team_id: "T1", limit: 10 });
assert.equal(appRequests.ok, true);
assert.equal(Array.isArray(appRequests.app_requests), true);
const restrictedApps = await adminClient.admin.apps.restricted.list({ team_id: "T1", limit: 10 });
assert.equal(restrictedApps.ok, true);
assert.equal(Array.isArray(restrictedApps.restricted_apps), true);
assert.equal((await client.apiCall("apps.permissions.info")).ok, true);
assert.equal((await client.apiCall("apps.permissions.scopes.list")).ok, true);
assert.equal((await client.apiCall("apps.permissions.resources.list", { limit: 10 })).ok, true);
assert.equal((await client.apiCall("apps.permissions.users.list", { limit: 10 })).ok, true);
assert.equal((await client.apiCall("apps.permissions.request", {
	scopes: "channels:read",
	trigger_id: "permission-trigger",
})).ok, true);
assert.equal((await client.apiCall("apps.permissions.users.request", {
	scopes: "channels:read",
	trigger_id: "permission-user-trigger",
	user: "U1",
})).ok, true);
assert.equal((await adminClient.admin.apps.approve({ app_id: "A1", team_id: "T1" })).ok, true);
// Restriction is restricted to another app on purpose: it uninstalls the app
// and revokes its credentials, so restricting A1 would revoke this walk's own
// token. The app is checked to have actually stopped rather than merely to
// appear in a list, which is what the restricted.list assertion above covers.
const restrictedClient = new WebClient("xoxb-restricted-app", clientOptions);
assert.equal((await restrictedClient.auth.test()).ok, true);
assert.equal((await adminClient.admin.apps.restrict({ app_id: "ARESTRICT", team_id: "T1" })).ok, true);
await assert.rejects(
	() => restrictedClient.auth.test(),
	(error) => error.data?.error === "token_revoked",
	"a restricted app kept a usable token",
);
const adminInvite = await adminClient.admin.conversations.invite({ channel_id: "C2", users: "U2" });
assert.equal(adminInvite.ok, true);
const searchedConversations = await adminClient.admin.conversations.search({ query: "general", limit: 10 });
assert.equal(searchedConversations.ok, true);
assert.equal(searchedConversations.conversations.some((conversation) => conversation.id === "C1"), true);
const setConversationPrefs = await adminClient.admin.conversations.setConversationPrefs({
  channel_id: "C1",
  prefs: { can_thread: { type: ["everyone"] }, who_can_post: { type: ["everyone"] } },
});
assert.equal(setConversationPrefs.ok, true);
const conversationPrefs = await adminClient.admin.conversations.getConversationPrefs({ channel_id: "C1" });
assert.equal(conversationPrefs.ok, true);
assert.equal(typeof conversationPrefs.prefs, "object");
const conversationTeams = await adminClient.admin.conversations.getTeams({ channel_id: "C1", limit: 10 });
assert.equal(conversationTeams.ok, true);
assert.equal(conversationTeams.team_ids.includes("T1"), true);
// Web API 8 removed the typed Workflow Steps from Apps helpers after Slack
// retired that platform. SameOldChat deliberately preserves the legacy HTTP
// methods, so qualify them through WebClient.apiCall instead of pinning an old
// SDK merely to retain removed convenience functions.
const completedStep = await client.apiCall("workflows.stepCompleted", {
  workflow_step_execute_id: "qualification-execute",
  outputs: { answer: "ok" },
});
assert.equal(completedStep.ok, true);
const failedStep = await client.apiCall("workflows.stepFailed", {
  workflow_step_execute_id: "qualification-failed",
  error: { message: "qualification failure" },
});
assert.equal(failedStep.ok, true);
const updatedStep = await client.apiCall("workflows.updateStep", {
  workflow_step_edit_id: "qualification-edit",
  inputs: { input: { value: "qualification" } },
  outputs: [{ type: "text", name: "answer", label: "Answer" }],
});
assert.equal(updatedStep.ok, true);
const functionPermission = await workflowClient.apiCall("functions.distributions.permissions.set", {
  function_callback_id: "triage",
  function_app_id: "A3",
  permission_type: "named_entities",
  user_ids: ["U1", "U2"],
});
assert.equal(functionPermission.ok, true);
assert.equal(functionPermission.permission_type, "named_entities");
assert.deepEqual(functionPermission.users.map((user) => user.user_id), ["U1", "U2"]);
assert.equal((await workflowClient.apiCall("functions.distributions.permissions.add", {
  function_id: "FnB4D6AFBF12045549",
  user_ids: ["U3"],
})).ok, true);
assert.equal((await workflowClient.apiCall("functions.distributions.permissions.remove", {
  function_id: "FnB4D6AFBF12045549",
  user_ids: ["U3"],
})).ok, true);
const listedFunctionPermission = await workflowClient.apiCall("functions.distributions.permissions.list", {
  function_id: "FnB4D6AFBF12045549",
});
assert.equal(listedFunctionPermission.ok, true);
assert.deepEqual(listedFunctionPermission.users.map((user) => user.user_id), ["U1", "U2"]);
const triggerPermission = await workflowClient.apiCall("workflows.triggers.permissions.set", {
  trigger_id: "FtQualification",
  permission_type: "named_entities",
  user_ids: ["U1", "U2"],
});
assert.equal(triggerPermission.ok, true);
assert.equal((await workflowClient.apiCall("workflows.triggers.permissions.add", {
  trigger_id: "FtQualification",
  user_ids: ["U3"],
})).ok, true);
assert.equal((await workflowClient.apiCall("workflows.triggers.permissions.remove", {
  trigger_id: "FtQualification",
  user_ids: ["U3"],
})).ok, true);
assert.equal((await workflowClient.apiCall("workflows.triggers.permissions.set", {
  trigger_id: "FtQualification",
  permission_type: "everyone",
})).ok, true);
assert.equal((await workflowClient.apiCall("workflows.triggers.permissions.list", {
  trigger_id: "FtQualification",
})).permission_type, "everyone");
assert.equal((await workflowClient.apiCall("workflows.featured.set", {
  channel_id: "C1",
  trigger_ids: ["FtQualification"],
})).ok, true);
const featuredWorkflows = await workflowClient.apiCall("workflows.featured.list", { channel_ids: ["C1"] });
assert.equal(featuredWorkflows.ok, true);
assert.equal(featuredWorkflows.featured_workflows[0].triggers[0].id, "FtQualification");
assert.equal((await workflowClient.apiCall("workflows.featured.remove", {
  channel_id: "C1",
  trigger_ids: ["FtQualification"],
})).ok, true);
assert.equal((await workflowClient.apiCall("workflows.featured.add", {
  channel_id: "C1",
  trigger_ids: ["FtQualification"],
})).ok, true);
const functionSteps = await workflowClient.apiCall("functions.workflows.steps.list", {
  function_id: "FnB4D6AFBF12045549",
  workflow_id: "WfQualification",
});
assert.equal(functionSteps.ok, true);
assert.equal(functionSteps.steps_versions[0].title, "Triage");
assert.equal((await workflowClient.apiCall("functions.workflows.steps.responses.export", {
  workflow_id: "WfQualification",
  step_id: functionSteps.steps_versions[0].step_id ?? "triage",
})).ok, true);
assert.equal((await workflowClient.apiCall("functions.completeSuccess", {
  function_execution_id: "FxQualification",
  outputs: { result: "qualified by Node" },
})).ok, true);
assert.equal((await workflowClient.apiCall("functions.completeError", {
  function_execution_id: "FxQualificationError",
  error: "qualified failure from Node",
})).ok, true);
const openedDialog = await client.dialog.open({
  trigger_id: "qualification-dialog-trigger",
  dialog: {
    callback_id: "qualification-dialog",
    title: "Qualification",
    submit_label: "Submit",
    elements: [{ type: "text", name: "answer", label: "Answer" }],
  },
});
assert.equal(openedDialog.ok, true);
const openedView = await client.views.open({
  trigger_id: "qualification-open-trigger",
  view: {
    type: "modal",
    callback_id: "qualification",
    title: { type: "plain_text", text: "Qualification" },
    blocks: [],
  },
});
assert.equal(openedView.ok, true);
assert.equal(typeof openedView.view.id, "string");
const publishedView = await client.views.publish({ user_id: "U1", view: { type: "home", blocks: [] } });
assert.equal(publishedView.ok, true);
const pushedView = await client.views.push({
  trigger_id: "qualification-push-trigger",
  view: {
    type: "modal",
    callback_id: "qualification-pushed",
    title: { type: "plain_text", text: "Pushed qualification" },
    blocks: [],
  },
});
assert.equal(pushedView.ok, true);
const updatedView = await client.views.update({
  view_id: openedView.view.id,
  view: { ...openedView.view, callback_id: "qualification-updated" },
});
assert.equal(updatedView.ok, true);
const addedCall = await client.calls.add({
  external_unique_id: "qualification-call",
  external_display_id: "qualification",
  join_url: "https://example.com/call",
  desktop_app_join_url: "https://example.com/call-desktop",
  title: "Qualification call",
  date_start: Math.floor(Date.now() / 1000),
  // A bot token must name who started the call.
  created_by: "U1",
});
assert.equal(addedCall.ok, true);
const callId = addedCall.call.id;
const callInfo = await client.calls.info({ id: callId });
assert.equal(callInfo.ok, true);
const updatedCall = await client.calls.update({ id: callId, title: "Updated qualification call" });
assert.equal(updatedCall.ok, true);
const addedCallParticipant = await client.calls.participants.add({ id: callId, users: [{ slack_id: "U2" }] });
assert.equal(addedCallParticipant.ok, true);
const removedCallParticipant = await client.calls.participants.remove({ id: callId, users: [{ slack_id: "U2" }] });
assert.equal(removedCallParticipant.ok, true);
const endedCall = await client.calls.end({ id: callId, duration: 30 });
assert.equal(endedCall.ok, true);

const posted = await client.chat.postMessage({ channel: "C1", text: "node sdk qualification" });
assert.equal(posted.ok, true);
assert.equal(posted.channel, "C1");
assert.equal(typeof posted.ts, "string");

const updated = await client.chat.update({ channel: "C1", ts: posted.ts, text: "node sdk qualification updated" });
assert.equal(updated.ok, true);
const deleted = await client.chat.delete({ channel: "C1", ts: posted.ts });
assert.equal(deleted.ok, true);

// Slack's chat.update contract is presence-sensitive. These calls go through
// the official client's real array serialization so the suite catches a
// server that treats an omitted field like [] and silently erases rich content.
const richForUpdate = await client.chat.postMessage({
	channel: "C1",
	text: "rich update fallback",
	blocks: [{ type: "section", text: { type: "plain_text", text: "retained block" } }],
	attachments: [{ text: "retained attachment" }],
});
const attachmentsOnly = await client.chat.update({
	channel: "C1",
	ts: richForUpdate.ts,
	attachments: [{ text: "changed attachment" }],
});
assert.equal(attachmentsOnly.message.text, "rich update fallback");
assert.equal(attachmentsOnly.message.blocks[0].text.text, "retained block");
assert.equal(attachmentsOnly.message.attachments[0].text, "changed attachment");
const removeBlocks = await client.chat.update({ channel: "C1", ts: richForUpdate.ts, blocks: [] });
assert.deepEqual(removeBlocks.message.blocks ?? [], []);
assert.equal(removeBlocks.message.attachments[0].text, "changed attachment");
const removeAttachments = await client.chat.update({ channel: "C1", ts: richForUpdate.ts, attachments: [] });
assert.deepEqual(removeAttachments.message.attachments ?? [], []);
assert.equal(removeAttachments.message.text, "rich update fallback");
assert.equal((await client.chat.delete({ channel: "C1", ts: richForUpdate.ts })).ok, true);

const conversation = await client.conversations.info({ channel: "C1", include_num_members: true });
assert.equal(conversation.ok, true);
assert.equal(conversation.channel.id, "C1");
assert.equal(conversation.channel.is_member, true);
assert.equal(conversation.channel.is_general, true);
assert.equal(typeof conversation.channel.num_members, "number");
const channelCanvas = await client.apiCall("conversations.canvases.create", {
	channel_id: "C1",
	title: "Channel canvas qualification",
	document_content: { type: "markdown", markdown: "# Qualification" },
});
assert.equal(channelCanvas.ok, true);
assert.match(channelCanvas.canvas_id, /^F/);
const conversationWithCanvas = await client.conversations.info({ channel: "C1" });
assert.equal(conversationWithCanvas.channel.properties.canvas.file_id, channelCanvas.canvas_id);
assert.equal(conversationWithCanvas.channel.properties.canvas.is_empty, false);
const members = await client.conversations.members({ channel: "C1", limit: 1 });
assert.equal(members.ok, true);
assert.deepEqual(members.members, ["U1"]);
const conversations = await client.conversations.list({ limit: 1 });
assert.equal(conversations.ok, true);
assert.equal(conversations.channels.length, 1);
const joined = await client.conversations.join({ channel: "C2" });
assert.equal(joined.ok, true);
assert.equal(joined.channel.id, "C2");
const invited = await client.conversations.invite({ channel: "C1", users: "U2" });
assert.equal(invited.ok, true);
const forceInvited = await client.conversations.invite({
	channel: "C1",
	users: "U-missing,U3",
	force: true,
});
assert.equal(forceInvited.ok, true);
// C1 is the workspace's required channel (set above), which nobody can be
// removed from, exactly as Slack refuses a kick from #general.
await assert.rejects(
	() => client.conversations.kick({ channel: "C1", user: "U2" }),
	(error) => String(error).includes("cant_kick_from_general"),
);
const privateInvitationChannel = await client.conversations.create({
	name: "sdk-private-invitation",
	is_private: true,
});
assert.equal(privateInvitationChannel.ok, true);
const privateInvited = await client.conversations.invite({
	channel: privateInvitationChannel.channel.id,
	users: "U2",
});
assert.equal(privateInvited.ok, true);
const kicked = await client.conversations.kick({ channel: privateInvitationChannel.channel.id, user: "U2" });
assert.equal(kicked.ok, true);
const left = await client.conversations.leave({ channel: "C2" });
assert.equal(left.ok, true);
assert.equal((await adminClient.admin.conversations.convertToPrivate({ channel_id: "C2" })).ok, true);
// The reverse converts it back, and converting a channel that is already public
// is refused rather than reported as a change nobody made.
assert.equal((await adminClient.admin.conversations.convertToPublic({ channel_id: "C2" })).ok, true);
await assert.rejects(
  () => adminClient.admin.conversations.convertToPublic({ channel_id: "C2" }),
  // invalid_arg_name rather than channel_not_found: the channel is plainly
  // there, it is the conversion that does not apply to it.
  (error) => String(error).includes("invalid_arg_name"),
);
assert.equal((await adminClient.admin.conversations.delete({ channel_id: "C2" })).ok, true);
const createdAdminConversation = await adminClient.admin.conversations.create({
	name: "sdk-admin-created",
	is_private: true,
	team_id: "T1",
});
assert.equal(createdAdminConversation.ok, true);
assert.equal(typeof createdAdminConversation.channel_id, "string");
assert.equal((await adminClient.admin.conversations.delete({ channel_id: createdAdminConversation.channel_id })).ok, true);
const connectedChannelInfo = await adminClient.admin.conversations.ekm.listOriginalConnectedChannelInfo({
	channel_ids: ["C1"],
	limit: 10,
});
assert.equal(connectedChannelInfo.ok, true);
assert.equal(Array.isArray(connectedChannelInfo.channels), true);
assert.equal((await adminClient.admin.conversations.disconnectShared({ channel_id: "C1", leaving_team_ids: ["T1"] })).ok, true);

// Retention. The workspace default governs a channel with no override; the
// per-channel API sets and removes one; getCustomRetention reports the duration
// that actually applies either way.
const noRetention = await adminClient.admin.conversations.getCustomRetention({ channel_id: "C-retention" });
assert.equal(noRetention.ok, true);
assert.equal(noRetention.is_policy_enabled, false);

assert.equal((await adminClient.admin.conversations.setCustomRetention({ channel_id: "C-retention", duration_days: 30 })).ok, true);
const withRetention = await adminClient.admin.conversations.getCustomRetention({ channel_id: "C-retention" });
assert.equal(withRetention.is_policy_enabled, true);
assert.equal(withRetention.duration_days, 30);

// Slack's bound is greater than zero and below 36500; both ends are refused.
for (const duration of [0, 36500]) {
	await assert.rejects(
		adminClient.admin.conversations.setCustomRetention({ channel_id: "C-retention", duration_days: duration }),
		(error) => error.data.error === "invalid_duration",
	);
}

assert.equal((await adminClient.admin.conversations.removeCustomRetention({ channel_id: "C-retention" })).ok, true);
assert.equal((await adminClient.admin.conversations.getCustomRetention({ channel_id: "C-retention" })).is_policy_enabled, false);

// Slack Connect, walked across the boundary it exists for. The host sends and
// approves; the invited organization accepts, through its own credential —
// doing it all with one token would prove the opposite of what CONNECT-02
// asks for.
// The invitation names a person in the other organization; external_limited
// is the boolean restriction the SDK types declare, not an organization.
const sharedInvite = await client.conversations.inviteShared({ channel: "C1", user_ids: ["U-external"], external_limited: false });
assert.equal(sharedInvite.ok, true);
assert.equal(typeof sharedInvite.invite.id, "string");
assert.equal(sharedInvite.invite.status, "pending");

const requested = await client.conversations.requestSharedInvite.list({});
assert.equal(requested.ok, true);
assert.equal(requested.invites.some((invite) => invite.id === sharedInvite.invite.id), true);

assert.equal((await client.conversations.approveSharedInvite({ invite_id: sharedInvite.invite.id })).ok, true);
const issued = await client.conversations.listConnectInvites({});
assert.equal(issued.ok, true);
assert.equal(issued.invites.some((invite) => invite.id === sharedInvite.invite.id), true);

const accepted = await externalClient.conversations.acceptSharedInvite({ invite_id: sharedInvite.invite.id, channel_name: "sdk-shared" });
assert.equal(accepted.channel_id, "C1");
assert.equal(accepted.ok, true);
assert.equal(accepted.is_ext_shared, true);

// conversations.info reports the connection, and no longer reports it pending.
const connectedInfo = await client.conversations.info({ channel: "C1" });
assert.equal(connectedInfo.channel.is_ext_shared, true);
assert.equal(connectedInfo.channel.is_pending_ext_shared, false);

assert.equal((await client.conversations.externalInvitePermissions.set({
	channel: "C1",
	target_team: "T2",
	action: "downgrade",
})).ok, true);

// Denying and declining are different outcomes, so both are exercised.
const denied = await client.conversations.inviteShared({ channel: "C1", user_ids: ["U-third"] });
assert.equal(denied.invite_id, denied.invite.id);
assert.equal(denied.invite.is_external_limited, true);
assert.equal((await client.conversations.requestSharedInvite.deny({ invite_id: denied.invite.id, message: "Not this quarter" })).ok, true);
const deniedRequests = await client.conversations.requestSharedInvite.list({ include_denied: true, invite_ids: [denied.invite.id] });
assert.equal(deniedRequests.invite_requests.length, 1);

const toDecline = await client.conversations.inviteShared({ channel: "C1", user_ids: ["U-third"] });
// Slack publishes the same host approval under a request-oriented name too, so
// both reach the same decision here.
assert.equal((await client.conversations.requestSharedInvite.approve({
	invite_id: toDecline.invite.id,
	is_external_limited: true,
	message: { is_override: false, text: "Welcome" },
})).ok, true);
// Declined by the organization it was actually sent to: an invitation names
// one organization, and only that one may answer it.
assert.equal((await thirdOrgClient.conversations.declineSharedInvite({ invite_id: toDecline.invite.id })).ok, true);
assert.equal((await adminClient.admin.conversations.setTeams({
	channel_id: "C1",
	org_channel: false,
	target_team_ids: ["T1"],
})).ok, true);
const restrictedConversation = await adminClient.admin.conversations.create({
	name: "sdk-restricted-private",
	is_private: true,
	team_id: "T1",
});
assert.equal(restrictedConversation.ok, true);
const accessGroup = await client.usergroups.create({
	name: "SDK Access Group",
	handle: "sdk-access-group",
	team_id: "T1",
});
assert.equal(accessGroup.ok, true);
assert.equal(typeof accessGroup.usergroup.id, "string");
const accessGroupID = accessGroup.usergroup.id;
assert.equal((await adminClient.admin.conversations.restrictAccess.addGroup({
	channel_id: restrictedConversation.channel_id,
	group_id: accessGroupID,
	team_id: "T1",
})).ok, true);
const accessGroups = await adminClient.admin.conversations.restrictAccess.listGroups({
	channel_id: restrictedConversation.channel_id,
	team_id: "T1",
});
assert.equal(accessGroups.ok, true);
assert.deepEqual(accessGroups.group_ids, [accessGroupID]);
assert.equal((await adminClient.admin.conversations.restrictAccess.removeGroup({
	channel_id: restrictedConversation.channel_id,
	group_id: accessGroupID,
	team_id: "T1",
})).ok, true);
assert.equal((await adminClient.admin.conversations.delete({ channel_id: restrictedConversation.channel_id })).ok, true);
assert.equal((await client.usergroups.disable({ usergroup: accessGroupID, team_id: "T1" })).ok, true);
// Web API 8 removed the retired files.upload helper. filesUploadV2 exercises
// the current three-step upload protocol through the SDK's public convenience
// method and therefore qualifies both the method pair and the byte upload URL.
const uploadedFile = await client.filesUploadV2({
	filename: "sdk-upload.txt",
	content: "sdk upload",
	title: "SDK upload",
});
assert.equal(uploadedFile.ok, true);
const uploadedFileMetadata = uploadedFile.files[0].files[0];
assert.equal(typeof uploadedFileMetadata.id, "string");
// A file's URLs are fetched verbatim, so they must be absolute on the origin
// the client reached, and url_private must serve the bytes to the bearer.
for (const field of ["url_private", "url_private_download", "permalink"]) {
	assert.equal(uploadedFileMetadata[field].startsWith(`${apiOrigin}/`), true, `${field}=${uploadedFileMetadata[field]}`);
}
assert.equal(uploadedFileMetadata.mimetype, "text/plain");
const privateDownload = await fetch(uploadedFileMetadata.url_private, { headers: { Authorization: `Bearer ${token}` } });
assert.equal(privateDownload.status, 200);
assert.equal(await privateDownload.text(), "sdk upload");
const files = await client.files.list({ count: 10 });
assert.equal(files.ok, true);
assert.equal(files.files.length, 2);
const fileId = uploadedFileMetadata.id;
const qualificationFile = files.files.find((file) => file.name === "qualification.txt");
assert.notEqual(qualificationFile, undefined);
const deletedComment = await client.files.comments.delete({ file: qualificationFile.id, id: "FC1" });
assert.equal(deletedComment.ok, true);
const fileInfo = await client.files.info({ file: fileId });
assert.equal(fileInfo.ok, true);
assert.equal(fileInfo.file.id, fileId);
assert.equal(fileInfo.file.url_private, uploadedFileMetadata.url_private);
assert.deepEqual(fileInfo.comments, []);
const publicFile = await client.files.sharedPublicURL({ file: fileId });
assert.equal(publicFile.ok, true);
assert.equal(publicFile.permalink_public.startsWith(`${apiOrigin}/files/public/`), true);
const publicDownload = await fetch(publicFile.permalink_public);
assert.equal(publicDownload.status, 200);
assert.equal(await publicDownload.text(), "sdk upload");
const revokedPublicFile = await client.files.revokePublicURL({ file: fileId });
assert.equal(revokedPublicFile.ok, true);
const deletedFile = await client.files.delete({ file: fileId });
assert.equal(deletedFile.ok, true);
const remoteFile = await client.files.remote.add({
  external_id: "remote-qualification",
  title: "Remote qualification",
  filetype: "text",
  external_url: "https://example.com/qualification",
});
assert.equal(remoteFile.ok, true);
assert.equal(remoteFile.file.external_id, "remote-qualification");
const remoteInfo = await client.files.remote.info({ external_id: "remote-qualification" });
assert.equal(remoteInfo.ok, true);
const remoteList = await client.files.remote.list({ limit: 1 });
assert.equal(remoteList.ok, true);
assert.equal(remoteList.files.length, 1);
const remoteUpdate = await client.files.remote.update({ external_id: "remote-qualification", title: "Updated remote qualification" });
assert.equal(remoteUpdate.ok, true);
const remoteShare = await client.files.remote.share({ external_id: "remote-qualification", channels: "C1" });
assert.equal(remoteShare.ok, true);
assert.deepEqual(remoteShare.file.channels, ["C1"]);
const remoteRemove = await client.files.remote.remove({ external_id: "remote-qualification" });
assert.equal(remoteRemove.ok, true);
const bookmark = await client.bookmarks.add({ channel_id: "C1", title: "SDK bookmark", type: "link", link: "https://example.com/bookmark", emoji: ":link:" });
assert.equal(bookmark.ok, true);
assert.equal(typeof bookmark.bookmark.id, "string");
const bookmarks = await client.bookmarks.list({ channel_id: "C1" });
assert.equal(bookmarks.ok, true);
assert.equal(bookmarks.bookmarks.length, 1);
const editedBookmark = await client.bookmarks.edit({ channel_id: "C1", bookmark_id: bookmark.bookmark.id, title: "Updated SDK bookmark" });
assert.equal(editedBookmark.ok, true);
assert.equal(editedBookmark.bookmark.title, "Updated SDK bookmark");
const removedBookmark = await client.bookmarks.remove({ channel_id: "C1", bookmark_id: bookmark.bookmark.id });
assert.equal(removedBookmark.ok, true);
const scheduledRoot = await client.chat.postMessage({ channel: "C1", text: "scheduled thread root" });
const scheduledPostAt = Math.floor(Date.now() / 1000) + 60;
const scheduled = await client.chat.scheduleMessage({
	channel: "C1",
	text: "scheduled qualification",
	post_at: scheduledPostAt,
	thread_ts: scheduledRoot.ts,
});
assert.equal(scheduled.ok, true);
assert.equal(typeof scheduled.scheduled_message_id, "string");
const scheduledList = await client.chat.scheduledMessages.list({
	channel: "C1",
	limit: 10,
	oldest: String(scheduledPostAt - 1),
	latest: String(scheduledPostAt + 1),
});
assert.equal(scheduledList.ok, true);
assert.equal(scheduledList.scheduled_messages.length, 1);
assert.equal(scheduledList.scheduled_messages[0].thread_ts, scheduledRoot.ts);
const deletedScheduled = await client.chat.deleteScheduledMessage({
	channel: "C1",
	scheduled_message_id: scheduled.scheduled_message_id,
});
assert.equal(deletedScheduled.ok, true);
assert.equal((await client.chat.delete({ channel: "C1", ts: scheduledRoot.ts })).ok, true);
const dndInfo = await client.dnd.info();
assert.equal(dndInfo.ok, true);
assert.equal(dndInfo.dnd_enabled, false);
const dndSnooze = await userClient.dnd.setSnooze({ num_minutes: 5 });
assert.equal(dndSnooze.ok, true);
assert.equal(dndSnooze.snooze_enabled, true);
const dndEndSnooze = await userClient.dnd.endSnooze();
assert.equal(dndEndSnooze.ok, true);
assert.equal(dndEndSnooze.snooze_enabled, false);
const dndEnd = await userClient.dnd.endDnd();
assert.equal(dndEnd.ok, true);
const dndTeam = await client.dnd.teamInfo();
assert.equal(dndTeam.ok, true);
const rtm = await client.rtm.connect();
assert.equal(rtm.ok, true);
assert.equal(typeof rtm.url, "string");
assert.equal(rtm.team.id, "T1");
assert.equal(rtm.self.id, "U1");
const legacyRtm = await client.apiCall("rtm.start", { no_latest: true, no_unreads: true });
assert.equal(legacyRtm.ok, true);
assert.equal(typeof legacyRtm.url, "string");
assert.equal(legacyRtm.team.id, "T1");
const authorizedTeams = await client.apiCall("auth.teams.list", { limit: 100, include_icon: true });
assert.equal(authorizedTeams.ok, true);
assert.deepEqual(authorizedTeams.teams.map((team) => team.id), ["T1"]);
const teamPreferences = await client.apiCall("team.preferences.list");
assert.equal(teamPreferences.ok, true);
assert.equal(teamPreferences.disable_file_uploads, "allow_all");
assert.equal(teamPreferences.who_can_post_general, "everyone");
// reminders.* is a deprecated user-token surface. Exercise the official
// client's real request and response types with that identity rather than the
// suite's broad bot token, and keep known behavioral gaps executable.
const reminder = await reminderClient.reminders.add({
	text: "reminder qualification",
	time: Math.floor(Date.now() / 1000) + 3600,
});
assert.equal(reminder.ok, true);
assert.equal(typeof reminder.reminder.id, "string");
assert.equal(reminder.reminder.creator, "U3");
assert.equal(reminder.reminder.user, "U3");
assert.equal(reminder.reminder.recurring, false);
assert.equal(reminder.reminder.complete_ts, 0);
await assert.rejects(
	reminderClient.reminders.add({ text: "not another user's reminder", time: 300, user: "U2" }),
	(error) => error?.data?.error === "cannot_add_others",
);
// Slack's documented natural-language forms are read; a recurring one is
// reported as recurring.
const phrased = await reminderClient.reminders.add({ text: "documented natural language", time: "in 15 minutes" });
assert.equal(phrased.ok, true);
assert.ok(phrased.reminder.time > Date.now() / 1000 + 14 * 60);
const recurringReminder = await reminderClient.reminders.add({ text: "weekly sync", time: "every Thursday at 9am" });
assert.equal(recurringReminder.ok, true);
assert.equal(recurringReminder.reminder.recurring, true);
await assert.rejects(
	reminderClient.reminders.add({ text: "undocumented phrasing", time: "whenever" }),
	(error) => error?.data?.error === "cannot_parse",
);
const reminders = await reminderClient.reminders.list();
assert.equal(reminders.ok, true);
assert.equal(reminders.reminders.length, 3);
const reminderInfo = await reminderClient.reminders.info({ reminder: reminder.reminder.id });
assert.equal(reminderInfo.ok, true);
assert.equal(reminderInfo.reminder.id, reminder.reminder.id);
const completedReminder = await reminderClient.reminders.complete({ reminder: reminder.reminder.id });
assert.equal(completedReminder.ok, true);
const deletedReminder = await reminderClient.reminders.delete({ reminder: reminder.reminder.id });
assert.equal(deletedReminder.ok, true);
const createdCanvas = await client.canvases.create({
	title: "SDK qualification canvas",
	document_content: { type: "h1", markdown: "SDK canvas" },
	channel_id: "C1",
});
assert.equal(createdCanvas.ok, true);
assert.equal(typeof createdCanvas.canvas_id, "string");
const editedCanvas = await client.canvases.edit({
	canvas_id: createdCanvas.canvas_id,
	changes: [{ operation: "insert_at_end", document_content: { type: "paragraph", markdown: "SDK details" } }],
});
assert.equal(editedCanvas.ok, true);
const canvasSections = await client.canvases.sections.lookup({
	canvas_id: createdCanvas.canvas_id,
	criteria: { contains_text: "SDK details" },
});
assert.equal(canvasSections.ok, true);
assert.equal(canvasSections.sections.length, 1);
assert.equal((await client.canvases.access.set({ canvas_id: createdCanvas.canvas_id, access_level: "write", user_ids: ["U1"] })).ok, true);
assert.equal((await client.canvases.access.delete({ canvas_id: createdCanvas.canvas_id, user_ids: ["U1"] })).ok, true);
assert.equal((await client.canvases.delete({ canvas_id: createdCanvas.canvas_id })).ok, true);
const createdUsergroup = await client.usergroups.create({
	name: "Qualification group",
	handle: "qualification-group",
	description: "SDK qualification",
});
assert.equal(createdUsergroup.ok, true);
assert.equal(createdUsergroup.usergroup.is_subteam, true);
const usergroupId = createdUsergroup.usergroup.id;
assert.equal((await adminClient.admin.usergroups.addChannels({ usergroup_id: usergroupId, channel_ids: ["C1"] })).ok, true);
assert.equal((await adminClient.admin.usergroups.addTeams({ usergroup_id: usergroupId, team_ids: ["T1"] })).ok, true);
const adminUsergroupChannels = await adminClient.admin.usergroups.listChannels({ usergroup_id: usergroupId, team_id: "T1" });
assert.equal(adminUsergroupChannels.ok, true);
assert.equal(adminUsergroupChannels.channels.length, 1);
assert.equal(adminUsergroupChannels.channels[0].id, "C1");
assert.equal((await adminClient.admin.usergroups.removeChannels({ usergroup_id: usergroupId, channel_ids: ["C1"] })).ok, true);
const updatedUsergroup = await client.usergroups.update({
	usergroup: usergroupId,
	name: "Updated qualification group",
	channels: "C1",
});
assert.equal(updatedUsergroup.ok, true);
assert.deepEqual(updatedUsergroup.usergroup.prefs.channels, ["C1"]);
const updatedUsergroupUsers = await client.usergroups.users.update({ usergroup: usergroupId, users: "U1" });
assert.equal(updatedUsergroupUsers.ok, true);
const usergroupUsers = await client.usergroups.users.list({ usergroup: usergroupId });
assert.equal(usergroupUsers.ok, true);
assert.deepEqual(usergroupUsers.users, ["U1"]);
const usergroups = await client.usergroups.list({ include_users: true });
assert.equal(usergroups.ok, true);
assert.equal(usergroups.usergroups.length, 1);
const disabledUsergroup = await client.usergroups.disable({ usergroup: usergroupId });
assert.equal(disabledUsergroup.ok, true);
const enabledUsergroup = await client.usergroups.enable({ usergroup: usergroupId });
assert.equal(enabledUsergroup.ok, true);

const user = await client.users.info({ user: "U1" });
assert.equal(user.ok, true);
assert.equal(user.user.id, "U1");
assert.equal(typeof user.user.is_bot, "boolean");
assert.ok(user.user.profile.image_48.startsWith("http://127.0.0.1:18080/"));
const profile = await client.users.profile.get({ user: "U1" });
assert.equal(profile.ok, true);
assert.equal(profile.profile.display_name, "alice");
// A real one-pixel PNG. The fixture used to send the ASCII string
// "qualification-photo" named .png; the product now reads the bytes and refuses
// a stream that is not the image it claims to be, which is what stops an
// uploaded document being served back from this origin. A fixture that sends a
// lie asserts the product accepts one.
const image = Buffer.from("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR4nGP4z8DwHwAFAAH/iZk9HQAAAABJRU5ErkJggg==", "base64");
const photo = await userClient.users.setPhoto({ image });
assert.equal(photo.ok, true);
const deletedPhoto = await userClient.users.deletePhoto();
assert.equal(deletedPhoto.ok, true);

const root = await client.chat.postMessage({ channel: "C1", text: "thread root <https://example.com/qualification>" });
assert.equal(root.ok, true);
// Exercise Slack's current high-level ChatStreamer, not only raw method names.
// It buffers fragments, starts on the first flush, appends against the returned
// timestamp, and finalizes with blocks and metadata.
const streamer = client.chatStream({
	channel: "C1",
	thread_ts: root.ts,
	recipient_team_id: "T1",
	recipient_user_id: "U1",
	buffer_size: 1,
	task_display_mode: "dense",
	username: "SDK assistant",
	icon_emoji: ":robot_face:",
});
const firstStreamFlush = await streamer.append({ markdown_text: "**streamed " });
assert.equal(firstStreamFlush?.ok, true);
assert.equal(typeof streamer.ts, "string");
const secondStreamFlush = await streamer.append({
	chunks: [
		{ type: "markdown_text", text: "answer**" },
		{ type: "plan_update", title: "SDK plan" },
		{ type: "task_update", id: "sdk-task", title: "Qualify stream", status: "complete", output: "green" },
	],
});
assert.equal(secondStreamFlush?.ok, true);
const stoppedStream = await streamer.stop({
	markdown_text: " Done.",
	blocks: [{ type: "context", elements: [{ type: "plain_text", text: "Final SDK block" }] }],
	metadata: { event_type: "qualification", event_payload: { sdk: "node" } },
});
assert.equal(stoppedStream.ok, true);
assert.equal(stoppedStream.ts, streamer.ts);
assert.equal(stoppedStream.message.text, "**streamed answer** Done.");
assert.equal(stoppedStream.message.bot_id, "B1");
assert.equal(stoppedStream.message.username, "SDK assistant");
assert.equal(stoppedStream.message.icons.emoji, ":robot_face:");
assert.equal(stoppedStream.message.metadata.event_type, "qualification");
const unfurled = await client.chat.unfurl({
  channel: "C1",
  ts: root.ts,
  unfurls: { "https://example.com/qualification": { text: "unfurled" } },
});
assert.equal(unfurled.ok, true);
// The SDK encodes the authentication prompt's blocks as a JSON array beside
// the other user_auth_* arguments, and the server reads them.
const unfurlAuthPrompt = await client.chat.unfurl({
  channel: "C1",
  ts: root.ts,
  unfurls: {},
  user_auth_message: "Connect to preview",
  user_auth_url: "https://example.com/connect",
  user_auth_blocks: [{ type: "section", text: { type: "mrkdwn", text: "Connect your account" } }],
});
assert.equal(unfurlAuthPrompt.ok, true);
const reply = await client.chat.postMessage({ channel: "C1", text: "thread reply", thread_ts: root.ts });
assert.equal(reply.ok, true);
const replies = await client.conversations.replies({ channel: "C1", ts: root.ts, limit: 2 });
assert.equal(replies.ok, true);
assert.equal(replies.messages.length, 2);

const reaction = await client.reactions.add({ channel: "C1", timestamp: root.ts, name: "thumbsup" });
assert.equal(reaction.ok, true);
const reactions = await client.reactions.get({ channel: "C1", timestamp: root.ts });
assert.equal(reactions.ok, true);
assert.equal(reactions.message.reactions.length, 1);
const pinsAdded = await client.pins.add({ channel: "C1", timestamp: root.ts });
assert.equal(pinsAdded.ok, true);
const pins = await client.pins.list({ channel: "C1" });
assert.equal(pins.ok, true);
assert.equal(pins.items.length, 1);
const pinsRemoved = await client.pins.remove({ channel: "C1", timestamp: root.ts });
assert.equal(pinsRemoved.ok, true);
const reactionRemoved = await client.reactions.remove({ channel: "C1", timestamp: root.ts, name: "thumbsup" });
assert.equal(reactionRemoved.ok, true);

const createdConversation = await client.conversations.create({ name: "qualification-tranche" });
assert.equal(createdConversation.ok, true);
const lifecycleChannel = createdConversation.channel.id;
const renamedConversation = await client.conversations.rename({ channel: lifecycleChannel, name: "qualification-renamed" });
assert.equal(renamedConversation.ok, true);
const topic = await client.conversations.setTopic({ channel: lifecycleChannel, topic: "qualification topic" });
assert.equal(topic.ok, true);
const purpose = await client.conversations.setPurpose({ channel: lifecycleChannel, purpose: "qualification purpose" });
assert.equal(purpose.ok, true);
const archived = await client.conversations.archive({ channel: lifecycleChannel });
assert.equal(archived.ok, true);
const unarchived = await client.conversations.unarchive({ channel: lifecycleChannel });
assert.equal(unarchived.ok, true);
const lifecycleInfo = await client.conversations.info({ channel: lifecycleChannel });
assert.equal(lifecycleInfo.ok, true);
assert.equal(lifecycleInfo.channel.name, "qualification-renamed");
assert.equal(lifecycleInfo.channel.topic.value, "qualification topic");
assert.equal(lifecycleInfo.channel.purpose.value, "qualification purpose");
assert.equal(lifecycleInfo.channel.creator, "U1");
assert.equal(lifecycleInfo.channel.topic.creator, "U1");
assert.ok(lifecycleInfo.channel.created > 0 && lifecycleInfo.channel.topic.last_set > 0);

const meMessage = await client.chat.meMessage({ channel: "C1", text: "qualification me message" });
assert.equal(meMessage.ok, true);
const ephemeral = await client.chat.postEphemeral({ channel: "C1", user: "U1", text: "ephemeral qualification" });
assert.equal(ephemeral.ok, true);
assert.equal(typeof ephemeral.message_ts, "string");
const starred = await userClient.stars.add({ channel: "C1", timestamp: root.ts });
assert.equal(starred.ok, true);
const stars = await userClient.stars.list({ limit: 10 });
assert.equal(stars.ok, true);
assert.equal(stars.items.length, 1);
const unstarred = await userClient.stars.remove({ channel: "C1", timestamp: root.ts });
assert.equal(unstarred.ok, true);
const permalink = await client.chat.getPermalink({ channel: "C1", message_ts: root.ts });
assert.equal(permalink.ok, true);
assert.equal(typeof permalink.permalink, "string");
const userReactions = await client.reactions.list({ limit: 1 });
assert.equal(userReactions.ok, true);
const team = await client.team.info();
assert.equal(team.ok, true);
assert.equal(team.team.id, "T1");
assert.notEqual(team.team.domain, "");
assert.ok(team.team.icon.image_34.startsWith("http"));
assert.equal((await client.team.info({ team: "T1" })).team.id, "T1");
assert.equal((await client.team.info({ domain: team.team.domain })).team.id, "T1");
await assert.rejects(
  () => client.team.info({ team: "T-not-here" }),
  (error) => String(error).includes("team_not_found"),
);
const teamProfile = await client.team.profile.get();
assert.equal(teamProfile.ok, true);
assert.deepEqual(teamProfile.profile.fields, []);
const emoji = await client.emoji.list({ include_categories: true });
assert.equal(emoji.ok, true);
assert.equal(emoji.categories_version, "097705020bcf82331c9ef10df3425aad15f5043c");
assert.equal(emoji.categories.some((category) => category.name === "Smileys & Emotion" && category.emoji_names.includes("grinning")), true);
const identityResult = await userClient.users.identity();
assert.equal(identityResult.ok, true);
assert.equal(identityResult.user.id, "U1");
const byEmail = await client.users.lookupByEmail({ email: "alice@example.com" });
assert.equal(byEmail.ok, true);
assert.equal(byEmail.user.id, "U1");
const presence = await client.users.getPresence({ user: "U1" });
assert.equal(presence.ok, true);
assert.equal(typeof presence.manual_away, "boolean");
const setPresence = await client.users.setPresence({ presence: "away" });
assert.equal(setPresence.ok, true);
const profileSet = await client.users.profile.set({ profile: { status_text: "qualification", status_emoji: ":wave:", status_expiration: 4102444800 } });
assert.equal(profileSet.ok, true);
assert.equal(profileSet.profile.status_text, "qualification");
assert.equal(profileSet.profile.status_expiration, 4102444800);
const userConversations = await client.users.conversations({ user: "U1", limit: 1 });
assert.equal(userConversations.ok, true);
assert.equal(userConversations.channels.length, 1);
const direct = await client.conversations.open({ users: "U2" });
assert.equal(direct.ok, true);
const closed = await client.conversations.close({ channel: direct.channel.id });
assert.equal(closed.ok, true);
const alreadyClosed = await client.conversations.close({ channel: direct.channel.id });
assert.equal(alreadyClosed.ok, true);
assert.equal(alreadyClosed.no_op, true);
assert.equal(alreadyClosed.already_closed, true);
const reopenedDirect = await client.conversations.open({ users: "U2" });
assert.equal(reopenedDirect.ok, true);
assert.equal(reopenedDirect.channel.id, direct.channel.id);
assert.ok(direct.channel.id.startsWith("D"));
const alreadyOpenDirect = await client.conversations.open({ users: "U2", return_im: true });
assert.equal(alreadyOpenDirect.already_open, true);
assert.equal(alreadyOpenDirect.channel.user, "U2");
const groupDirect = await client.conversations.open({ users: "U2,U3" });
assert.equal(groupDirect.ok, true);
const canonicalGroupDirect = await client.conversations.open({ users: "U3,U2" });
assert.equal(canonicalGroupDirect.ok, true);
assert.equal(canonicalGroupDirect.channel.id, groupDirect.channel.id);
const marked = await client.conversations.mark({ channel: "C1", ts: root.ts });
assert.equal(marked.ok, true);

// assistant.threads.*: the argument names come from this SDK's own types
// (channel_id, thread_ts, and title/status/prompts), so a mismatch fails to
// compile against them rather than being discovered by a reader.
const assistantTitle = await client.assistant.threads.setTitle({
  channel_id: "C1", thread_ts: root.ts, title: "Deploy help",
});
assert.equal(assistantTitle.ok, true);
const assistantStatus = await client.assistant.threads.setStatus({
  channel_id: "C1", thread_ts: root.ts, status: "is thinking...",
});
assert.equal(assistantStatus.ok, true);
const assistantPrompts = await client.assistant.threads.setSuggestedPrompts({
  channel_id: "C1", thread_ts: root.ts, title: "Try one",
  prompts: [{ title: "Roll back", message: "How do I roll back?" }],
});
assert.equal(assistantPrompts.ok, true);

// agents.sessions.*: a thread session is created by its first setStatus,
// keeps the title it was created with, and is renamed by the agent. The
// argument names come from this SDK's AgentsSessions*Arguments types.
const agentSession = await client.agents.sessions.setStatus({
  channel_id: "C1", thread_ts: root.ts, status: "processing", title: "Trip research", initiator_user_id: "U1",
});
assert.equal(agentSession.ok, true);
assert.equal(agentSession.status, "processing");
assert.equal(agentSession.title, "Trip research");
const agentSessionAgain = await client.agents.sessions.setStatus({
  channel_id: "C1", thread_ts: root.ts, status: "active", title: "Ignored once the session exists",
});
assert.equal(agentSessionAgain.ok, true);
assert.equal(agentSessionAgain.status, "active");
assert.equal(agentSessionAgain.title, "Trip research");
const renamedSession = await client.agents.sessions.rename({ channel_id: "C1", thread_ts: root.ts, title: "Scuba trip" });
assert.equal(renamedSession.ok, true);
await assert.rejects(
  client.agents.sessions.rename({ channel_id: "C1", title: "No thread" }),
  (error) => error.data?.error === "thread_ts_required",
);

const history = await client.conversations.history({ channel: "C1", limit: 10 });
assert.equal(history.ok, true);
assert.equal(history.messages.length >= 3, true);
assert.equal(history.messages.some((message) => message.ts === posted.ts), false);
assert.equal(history.has_more, false);
const search = await userClient.search.messages({ query: "thread", count: 999, cursor: "*" });
assert.equal(search.ok, true);
assert.equal(search.messages.matches.length >= 2, true);
assert.equal(search.messages.total >= 2, true);
assert.equal(search.messages.pagination.per_page, 100);
assert.equal(search.messages.paging.count, 100);
assert.equal(search.messages.matches[0].channel.id, "C1");
assert.equal(search.messages.matches[0].channel.name, "general");
assert.equal(search.messages.matches[0].team, "T1");
assert.equal(search.messages.matches[0].username, "alice");
assert.equal(typeof search.messages.matches[0].permalink, "string");
const fileSearch = await userClient.search.files({ query: "qualification", count: 10, page: 1 });
assert.equal(fileSearch.ok, true);
assert.equal(fileSearch.files.matches.some((file) => file.name === "qualification.txt"), true);
const allSearch = await userClient.search.all({ query: "thread", count: 10, page: 1 });
assert.equal(allSearch.ok, true);
assert.equal(allSearch.messages.matches.length >= 2, true);
assert.equal(Array.isArray(allSearch.files.matches), true);

const users = await client.users.list({ limit: 10 });
assert.equal(users.ok, true);
// Slackbot ends the directory, as USLACKBOT in every Slack workspace.
assert.equal(users.members.length, 4);
assert.equal(users.members[3].id, "USLACKBOT");
assert.equal(users.members[3].profile.always_active, true);
assert.equal(users.response_metadata?.next_cursor ?? "", "");
assert.equal((await client.apiCall("users.setActive")).ok, true);
assert.equal((await adminClient.admin.users.assign({
	team_id: "T1",
	user_id: "U2",
	channel_ids: ["C1"],
	is_restricted: false,
	is_ultra_restricted: false,
})).ok, true);
assert.equal((await adminClient.admin.users.setExpiration({
	team_id: "T1",
	user_id: "U2",
	expiration_ts: Math.floor(Date.now() / 1000) + 3600,
})).ok, true);
assert.equal((await adminClient.apiCall("admin.users.session.invalidate", {
	team_id: "T1",
	session_id: "qualification-session",
})).ok, true);
assert.equal((await adminClient.admin.users.session.reset({ user_id: "U2", web_only: true })).ok, true);
const externalCredential = await client.apiCall("apps.auth.external.get", {
	external_token_id: "Et-qualification",
});
assert.equal(externalCredential.ok, true);
assert.equal(externalCredential.external_token.provider_name, "example");
assert.equal(JSON.stringify(externalCredential.external_token).includes("sealed"), false);
assert.equal((await client.apiCall("apps.auth.external.delete", {
	external_token_id: "Et-qualification",
})).ok, true);

// apps.icon.set wants app_configurations:write.
assert.equal((await adminClient.apiCall("apps.icon.set", {
	app_id: "A1",
	image_url: "https://example.invalid/icon.png",
})).ok, true);
assert.equal((await client.apps.user.connection.update({ user_id: "U1", status: "connected" })).ok, true);
const backfill = await client.apiCall("apps.user.connection.bulkUpdate", {
	connected_user_ids: ["U1", "U-missing"],
	disconnected_user_ids: ["U2"],
});
assert.deepEqual(backfill.changed_user_ids, ["U2"]);
assert.deepEqual(backfill.failures, [{ user_id: "U-missing", error: "user_not_found" }]);
const repeat = await client.apiCall("apps.user.connection.bulkUpdate", { disconnected_user_ids: ["U2"] });
assert.deepEqual(repeat.changed_user_ids, []);
const assistantInfo = await client.apiCall("assistant.search.info");
assert.equal(assistantInfo.ok, true);
assert.equal(assistantInfo.enabled, true);
const assistantContext = await client.apiCall("assistant.search.context", { query: "hello" });
assert.equal(assistantContext.ok, true);
assert.ok(Array.isArray(assistantContext.results.messages));

const anomalyAllowList = await adminClient.apiCall("admin.audit.anomaly.allow.getItem");
assert.equal(anomalyAllowList.ok, true);
assert.equal(anomalyAllowList.anomaly_allow_updated_item.ips.length, 0);
assert.equal((await adminClient.apiCall("admin.audit.anomaly.allow.updateItem", {
	ip_addresses: "198.51.100.7",
	reasons: "office",
})).anomaly_allow_updated_item.ips.length, 1);
assert.equal((await client.apiCall("team.billing.info")).ok, true);
assert.equal((await adminClient.apiCall("admin.users.unsupportedVersions.export", {
	date_end_of_support: 1700000000,
})).ok, true);

const analyticsMetadata = await adminClient.apiCall("admin.analytics.getFile", {
	type: "public_channel",
	metadata_only: true,
});
assert.equal(analyticsMetadata.ok, true);
assert.ok(analyticsMetadata.fields.length > 0);
assert.equal((await adminClient.apiCall("admin.analytics.messages.activity", { date: "2023-11-14" })).ok, true);
assert.equal((await adminClient.apiCall("admin.analytics.messages.metadata")).ok, true);

const adminActivities = await adminClient.apiCall("admin.apps.activities.list", { app_id: "A1", limit: 10 });
assert.equal(adminActivities.ok, true);
assert.ok(Array.isArray(adminActivities.activities));
assert.equal((await userClient.apiCall("apps.activities.list", { app_id: "A1", limit: 10 })).ok, true);

const channelLookup = await adminClient.apiCall("admin.conversations.lookup", { limit: 100 });
assert.equal(channelLookup.ok, true);
assert.ok(channelLookup.channels.length > 0);
assert.equal((await adminClient.apiCall("admin.conversations.bulkSetExcludeFromSlackAi", {
	channel_ids: "C1",
	exclude_from_slack_ai_value: true,
})).ok, true);
assert.equal((await adminClient.apiCall("admin.conversations.linkObjects", {
	channel: "C1",
	salesforce_org_id: "00D000",
	record_id: "a01",
})).ok, true);
// The pinned client has no typed method for these two; the arguments are the
// ones slack_sdk 3.45.0 sends. new_name is the channel's own name, so the walk
// keeps the general channel it relies on.
assert.equal((await adminClient.apiCall("admin.conversations.unlinkObjects", { channel: "C1", new_name: "general" })).ok, true);
const recordChannel = await adminClient.apiCall("admin.conversations.createForObjects", {
	salesforce_org_id: "00D000",
	object_id: "a02",
	invite_object_team: false,
});
assert.equal(recordChannel.ok, true);
assert.equal(typeof recordChannel.channel_id, "string");
assert.equal((await adminClient.apiCall("admin.conversations.bulkMove", {
	channel_ids: recordChannel.channel_id,
	target_team_id: "T1",
})).ok, true);

const appConfigs = await adminClient.apiCall("admin.apps.config.lookup", { app_ids: "A1" });
assert.equal(appConfigs.ok, true);
assert.equal(appConfigs.configs[0].workflow_auth_strategy, "builder_choice");
assert.equal((await adminClient.apiCall("admin.apps.config.set", {
	app_id: "A1",
	workflow_auth_strategy: "end_user_only",
	domain_restrictions: JSON.stringify({ urls: ["https://example.invalid"], emails: [] }),
})).config.workflow_auth_strategy, "end_user_only");
assert.equal((await adminClient.apiCall("admin.apps.clearResolution", { app_id: "A1" })).ok, true);

const functionPermissions = await adminClient.apiCall("admin.functions.permissions.lookup", { function_ids: "Fn1" });
assert.equal(functionPermissions.ok, true);
assert.equal(functionPermissions.permissions.Fn1.permission_type, "everyone");
assert.equal((await adminClient.apiCall("admin.functions.permissions.set", {
	function_id: "Fn1",
	visibility: "named_entities",
	user_ids: "U1",
})).permission_type, "named_entities");
assert.equal((await adminClient.apiCall("admin.workflows.permissions.lookup", { workflow_ids: "Wf1" })).ok, true);
assert.equal((await adminClient.apiCall("admin.workflows.triggers.types.permissions.set", {
	trigger_type_id: "scheduled",
	visibility: "app_collaborators",
})).permission_type, "app_collaborators");
assert.equal((await adminClient.apiCall("admin.workflows.triggers.types.permissions.lookup", {
	trigger_type_id: "scheduled",
})).permission_type, "app_collaborators");

const barrier = await adminClient.apiCall("admin.barriers.create", {
	primary_usergroup_id: usergroupId,
	barriered_from_usergroup_ids: accessGroup.usergroup.id,
	restricted_subjects: "im,mpim,call",
});
assert.equal(barrier.ok, true);
assert.equal(barrier.barrier.restricted_subjects.length, 3);
assert.equal((await adminClient.apiCall("admin.barriers.update", {
	barrier_id: barrier.barrier.id,
	primary_usergroup_id: accessGroup.usergroup.id,
	barriered_from_usergroup_ids: usergroupId,
	restricted_subjects: "im,mpim,call",
})).ok, true);
assert.equal((await adminClient.apiCall("admin.barriers.list")).barriers.length, 1);
assert.equal((await adminClient.apiCall("admin.barriers.delete", { barrier_id: barrier.barrier.id })).ok, true);

assert.equal((await adminClient.apiCall("admin.users.session.setSettings", {
	user_ids: "U2",
	duration: 43200,
	mobile_device_check: true,
})).ok, true);
const sessionSettings = await adminClient.apiCall("admin.users.session.getSettings", { user_ids: "U2" });
assert.equal(sessionSettings.ok, true);
assert.equal(sessionSettings.session_settings.length, 1);
assert.equal(sessionSettings.session_settings[0].duration, 43200);
assert.equal(sessionSettings.no_settings_applied.length, 0);
assert.equal((await adminClient.apiCall("admin.users.session.clearSettings", { user_ids: "U2" })).ok, true);

assert.equal((await adminClient.apiCall("admin.auth.policy.assignEntities", {
	policy_name: "email_password",
	entity_type: "USER",
	entity_ids: "U2",
})).ok, true);
const policyEntities = await adminClient.apiCall("admin.auth.policy.getEntities", {
	policy_name: "email_password",
	entity_type: "USER",
});
assert.equal(policyEntities.ok, true);
assert.equal(policyEntities.entity_total_count, 1);
assert.equal(policyEntities.entities[0].entity_id, "U2");
assert.equal((await adminClient.apiCall("admin.auth.policy.removeEntities", {
	policy_name: "email_password",
	entity_type: "USER",
	entity_ids: "U2",
})).ok, true);

// admin.roles.* runs before the member leaves: a role assignment names a
// member, so removing U2 first would make the walk unreachable.
assert.equal((await adminClient.apiCall("admin.roles.addAssignments", {
	role_id: "Rl0A",
	entity_ids: "C1,C2",
	user_ids: "U2",
})).ok, true);
const roleAssignments = await adminClient.admin.roles.listAssignments({ role_ids: ["Rl0A"], sort_dir: "asc", limit: 10 });
assert.equal(roleAssignments.ok, true);
assert.equal(roleAssignments.role_assignments.length, 2);
assert.equal(roleAssignments.role_assignments[0].user_id, "U2");
assert.equal((await adminClient.apiCall("admin.roles.removeAssignments", {
	role_id: "Rl0A",
	entity_ids: "C1,C2",
	user_ids: "U2",
})).ok, true);
assert.equal((await adminClient.admin.roles.listAssignments({ role_ids: ["Rl0A"] })).role_assignments.length, 0);

assert.equal((await adminClient.admin.users.remove({ team_id: "T1", user_id: "U2" })).ok, true);

// files.getUploadURLExternal hands back a file_id before any bytes exist, and
// the documented flow references the file by that same identifier once
// files.completeUploadExternal returns. Exercising all three steps through the
// official client is what distinguishes a registered handler from a working
// upload.
const externalUpload = await client.files.getUploadURLExternal({
	filename: "external-qualification.txt",
	length: 11,
});
assert.equal(externalUpload.ok, true);
assert.equal(typeof externalUpload.upload_url, "string");
assert.equal(typeof externalUpload.file_id, "string");

const externalUploadResponse = await fetch(`${externalUpload.upload_url}?token=${token}`, {
	method: "POST",
	body: "hello world",
});
assert.equal(externalUploadResponse.ok, true);

const completedExternal = await client.files.completeUploadExternal({
	files: [{ id: externalUpload.file_id, title: "External qualification" }],
	channel_id: "C1",
	initial_comment: "external upload",
});
assert.equal(completedExternal.ok, true);
assert.equal(completedExternal.files.length, 1);
assert.equal(completedExternal.files[0].id, externalUpload.file_id);

const externalInfo = await client.files.info({ file: externalUpload.file_id });
assert.equal(externalInfo.ok, true);
assert.equal(externalInfo.file.id, externalUpload.file_id);
assert.equal(externalInfo.file.title, "External qualification");
assert.equal(externalInfo.file.size, 11);
const externalHistory = await client.conversations.history({ channel: "C1", limit: 100 });
const externalMessages = externalHistory.messages.filter((message) =>
	message.subtype === "file_share" &&
	message.files?.some((file) => file.id === externalUpload.file_id)
);
assert.equal(externalMessages.length, 1);
assert.equal(externalMessages[0].text, "external upload");
assert.equal(externalMessages[0].files[0].mode, "hosted");
// A file URL is absolute on the origin the client was pointed at; a
// server-relative path is not something the SDK can download.
assert.equal(externalMessages[0].files[0].url_private, `${apiOrigin}/api/files/${externalUpload.file_id}`);

// The upload is single-use: completing it again must not mint a second file.
const repeatedExternal = await client.files.completeUploadExternal({
	files: [{ id: externalUpload.file_id, title: "External qualification" }],
	channel_id: "C1",
});
assert.equal(repeatedExternal.ok, true);
assert.equal(repeatedExternal.files[0].id, externalUpload.file_id);
const repeatedHistory = await client.conversations.history({ channel: "C1", limit: 100 });
assert.equal(repeatedHistory.messages.filter((message) =>
	message.files?.some((file) => file.id === externalUpload.file_id)
).length, 1);

// The message object as history, replies, pins and reactions return it,
// read through the official client exactly as an app written against Slack
// reads it.
assert.equal(identity.url, `${apiOrigin}/`);
const contractBlocks = [{ type: "section", text: { type: "plain_text", text: "node contract block" } }];
const contractRoot = await client.chat.postMessage({ channel: "#general", text: "node contract root", blocks: contractBlocks });
assert.equal(contractRoot.channel, "C1");
assert.equal(contractRoot.message.bot_id, "B1");
assert.equal(contractRoot.message.team, "T1");
assert.equal(contractRoot.message.bot_profile.id, "B1");
assert.equal(contractRoot.message.bot_profile.app_id, "A1");
const contractQuiet = await client.chat.postMessage({ channel: "C1", text: "node quiet reply", thread_ts: contractRoot.ts });
const contractLoud = await client.chat.postMessage({ channel: "C1", text: "node loud reply", thread_ts: contractRoot.ts, reply_broadcast: true });
const contractNested = await client.chat.postMessage({ channel: "C1", text: "node reply to a reply", thread_ts: contractQuiet.ts });
assert.equal(contractNested.message.thread_ts, contractRoot.ts);
await client.reactions.add({ channel: "C1", timestamp: contractRoot.ts, name: "eyes" });
await client.pins.add({ channel: "C1", timestamp: contractRoot.ts });
const contractWindow = await client.conversations.history({ channel: "C1", latest: contractRoot.ts, inclusive: true, limit: 1 });
assert.deepEqual(contractWindow.messages.map((message) => message.ts), [contractRoot.ts]);
const contractParent = contractWindow.messages[0];
assert.equal(contractParent.thread_ts, contractRoot.ts);
assert.equal(contractParent.reply_count, 3);
assert.deepEqual(contractParent.reply_users, ["U1"]);
assert.equal(contractParent.reply_users_count, 1);
assert.equal(contractParent.latest_reply, contractNested.ts);
assert.deepEqual(contractParent.reactions, [{ name: "eyes", users: ["U1"], count: 1 }]);
assert.deepEqual(contractParent.pinned_to, ["C1"]);
const contractRecent = await client.conversations.history({ channel: "C1", oldest: contractRoot.ts });
assert.deepEqual(contractRecent.messages.map((message) => message.text), ["node loud reply"]);
assert.equal(contractRecent.messages[0].subtype, "thread_broadcast");
const contractThread = await client.conversations.replies({ channel: "C1", ts: contractQuiet.ts });
assert.deepEqual(contractThread.messages.map((message) => message.ts), [contractRoot.ts, contractQuiet.ts, contractLoud.ts, contractNested.ts]);
const contractPins = (await client.pins.list({ channel: "C1" })).items.filter((item) => item.message?.ts === contractRoot.ts);
assert.equal(contractPins.length, 1);
assert.equal(contractPins[0].message.text, "node contract root");
assert.equal(contractPins[0].message.permalink.startsWith(`${apiOrigin}/archives/C1/p`), true);
const contractReactions = await client.reactions.get({ channel: "C1", timestamp: contractRoot.ts });
assert.equal(contractReactions.type, "message");
assert.equal(contractReactions.channel, "C1");
assert.equal(contractReactions.message.text, "node contract root");
const contractLink = await client.chat.getPermalink({ channel: "C1", message_ts: contractRoot.ts });
assert.equal(contractLink.permalink.startsWith(`${apiOrigin}/archives/C1/p`), true);
const contractEdited = await client.chat.update({ channel: "C1", ts: contractRoot.ts, text: "node contract root edited" });
assert.equal(contractEdited.message.blocks[0].text.text, "node contract block");
await assert.rejects(
	client.chat.update({ channel: "C1", ts: contractQuiet.ts, text: "" }),
	(error) => error?.data?.error === "no_text",
);
assert.equal((await client.users.list({ limit: 0 })).ok, true);
assert.equal((await client.conversations.history({ channel: "C1", limit: 0 })).ok, true);
await client.pins.remove({ channel: "C1", timestamp: contractRoot.ts });

await assert.rejects(
	client.api.test({ error: "synthetic" }),
	(error) => error?.data?.ok === false && error.data.error === "synthetic",
);
// Exercise methods through WebClient.apiCall even when the pinned SDK
// does not ship a typed wrapper for the method.
{
	const source = { channel_id: "C1", message_ts: contractRoot.ts };
	const { todo } = await userClient.apiCall("todos.create", source);
	assert.equal(todo.status, "pending");
	await assert.rejects(
		userClient.apiCall("todos.create", source),
		(error) => error?.data?.error === "already_saved",
	);
	await userClient.apiCall("todos.update", { todo_id: todo.id, status: "completed" });
	const { todos } = await userClient.apiCall("todos.list", { status: "completed" });
	assert.ok(todos.some((item) => item.id === todo.id && item.date_completed > 0));
}
{
	const { skill } = await userClient.apiCall("slackbot.skills.create", {
		display_name: "Release checklist",
		instructions: "Read the release notes",
	});
	const ref = { skill_id: skill.id };
	await userClient.apiCall("slackbot.skills.update", { ...ref, instructions: "Review the changelog" });
	const detail = await userClient.apiCall("slackbot.skills.info", ref);
	assert.equal(detail.skill.instructions.trim(), "Review the changelog");
	await userClient.apiCall("slackbot.skills.library.remove", ref);
	const library = () => userClient.apiCall("slackbot.skills.list", {});
	assert.ok(!(await library()).skills.some((item) => item.id === skill.id));
	await userClient.apiCall("slackbot.skills.library.add", ref);
	assert.ok((await library()).skills.some((item) => item.id === skill.id));
	await userClient.apiCall("slackbot.skills.delete", ref);
	assert.ok(!(await library()).skills.some((item) => item.id === skill.id));
}
const revoked = await client.auth.revoke({ test: true });
assert.equal(revoked.ok, true);
assert.equal(revoked.revoked, false);
const uninstallClient = new WebClient("xoxp-uninstall-node", { slackApiUrl: apiUrl });
const uninstalled = await uninstallClient.apps.uninstall({ client_id: "uninstall-node", client_secret: "uninstall-secret" });
assert.equal(uninstalled.ok, true);


// An app installed from nothing through @slack/oauth's InstallProvider, as a
// Bolt app's /slack/install and /slack/oauth_redirect do: the provider builds
// the authorize URL, the fixture approves it as U1 through the service call
// the consent page makes, and the provider redeems the code with
// oauth.v2.access and stores the installation it decodes.
const installations = new Map();
const installer = new InstallProvider({
	clientId: "install-client",
	clientSecret: "install-secret",
	stateSecret: "sdk-qualification-state",
	authorizationUrl: `${apiOrigin}/qualification/authorize`,
	clientOptions,
	installationStore: {
		storeInstallation: async (installation) => {
			installations.set(installation.team.id, installation);
		},
		fetchInstallation: async (query) => installations.get(query.teamId),
		deleteInstallation: async (query) => {
			installations.delete(query.teamId);
		},
	},
});
async function install(options) {
	let outcome;
	const server = http.createServer((request, response) => {
		if (request.url.startsWith("/slack/install")) {
			installer.handleInstallPath(request, response, {}, options);
			return;
		}
		installer.handleCallback(request, response, {
			success: (installation) => {
				outcome = { installation };
				response.writeHead(200);
				response.end();
			},
			failure: (error) => {
				outcome = { error };
				response.writeHead(500);
				response.end();
			},
		});
	});
	await new Promise((resolve) => server.listen(0, "127.0.0.1", resolve));
	const local = `http://127.0.0.1:${server.address().port}`;
	try {
		const started = await fetch(`${local}/slack/install`, { redirect: "manual" });
		const stateCookie = started.headers.get("set-cookie").split(";")[0];
		const page = await started.text();
		const authorizeUrl = started.headers.get("location") ?? page.match(/href="([^"]*qualification\/authorize[^"]*)"/)[1].replaceAll("&amp;", "&");
		assert.equal(authorizeUrl.startsWith(`${apiOrigin}/qualification/authorize?`), true, authorizeUrl);
		const approved = await fetch(authorizeUrl, { redirect: "manual" });
		assert.equal(approved.status, 302);
		const callback = new URL(approved.headers.get("location"));
		const finished = await fetch(`${local}/slack/oauth_redirect${callback.search}`, { headers: { cookie: stateCookie } });
		assert.equal(finished.status, 200, String(outcome?.error));
		return outcome.installation;
	} finally {
		server.close();
	}
}
const firstInstall = await install({ scopes: ["chat:write"], userScopes: ["search:read"], redirectUri: "https://example.com/install" });
assert.equal(firstInstall.team.id, "T1");
assert.equal(typeof firstInstall.team.name, "string");
assert.notEqual(firstInstall.team.name, "");
assert.equal(firstInstall.user.id, "U1");
assert.equal(firstInstall.user.token.startsWith("xoxp-"), true);
assert.equal(firstInstall.bot.token.startsWith("xoxb-"), true);
const installedBot = await new WebClient(firstInstall.bot.token, clientOptions).auth.test();
assert.equal(installedBot.user_id, firstInstall.bot.userId);
assert.equal(installedBot.bot_id, firstInstall.bot.id);
const authorized = await installer.authorize({ teamId: "T1", isEnterpriseInstall: false });
assert.equal(authorized.botToken, firstInstall.bot.token);
// A reinstall that leaves the redirect implied keeps the same bot user.
const reinstall = await install({ scopes: ["incoming-webhook"], userScopes: [] });
assert.equal(reinstall.bot.userId, firstInstall.bot.userId);
assert.equal(reinstall.bot.id, firstInstall.bot.id);
// A second approval keeps the first bot grant. The SDK should be able
// to use the returned webhook directly against the local fixture.
assert.deepEqual([...reinstall.bot.scopes].sort(), ["chat:write", "incoming-webhook"]);
assert.equal(reinstall.incomingWebhook.channelId, "C1");
assert.equal(new URL(reinstall.incomingWebhook.url).origin, apiOrigin);
const hookPost = await fetch(reinstall.incomingWebhook.url, {
	method: "POST",
	headers: { "content-type": "application/json" },
	body: JSON.stringify({ text: "Webhook from the OAuth SDK" }),
});
assert.equal(hookPost.status, 200);
assert.equal(await hookPost.text(), "ok");
// A user-scope-only install carries the installer's token and no bot.
const userInstall = await install({ scopes: [], userScopes: ["search:read"] });
assert.equal(userInstall.bot, undefined);
assert.equal(userInstall.user.id, "U1");
assert.equal(userInstall.user.token.startsWith("xoxp-"), true);
assert.equal((await new WebClient(userInstall.user.token, clientOptions).auth.test()).user_id, "U1");
// The provider surfaces a refused exchange: the wrong secret is named.
const wrongSecret = await client.oauth.v2.access({ client_id: "install-client", client_secret: "wrong", code: "unused" }).catch((error) => error.data);
assert.equal(wrongSecret.error, "bad_client_secret");

// agents.conversations.* (Slack Code): a code channel created from a message
// is named after it, described with a context bar and an agent resource, and
// archived with its summary shared back on the message the work began from.
const codeOrigin = await client.chat.postMessage({ channel: "C1", text: "Node code channel task" });
const codeChannel = await client.agents.conversations.create({
  origin_channel_id: "C1", origin_message_ts: codeOrigin.ts, session_id: "node-session",
});
assert.equal(codeChannel.ok, true);
assert.equal(typeof codeChannel.channel_id, "string");
const codeChannelAgain = await client.agents.conversations.create({ name: "Ignored", session_id: "node-session" });
assert.equal(codeChannelAgain.channel_id, codeChannel.channel_id);
const codeProperties = await client.agents.conversations.setProperties({
  channel_id: codeChannel.channel_id,
  code_channel: { context_bar_items: [{ key: "repo", label: "borant/billing", icon: "folder", url: "https://github.com/borant/billing" }] },
  agent_resource: { url: "https://github.com/borant/billing/pull/42", resource_type: "pull_request", title: "Fix", provider: "github" },
});
assert.equal(codeProperties.ok, true);
assert.equal(codeProperties.channel_id, codeChannel.channel_id);
const codeInfo = await client.conversations.info({ channel: codeChannel.channel_id });
assert.equal(codeInfo.channel.name, "node-code-channel-task");
assert.equal(codeInfo.channel.properties.code_channel.context_bar_items[0].key, "repo");
assert.equal(codeInfo.channel.properties.agent_session.origin_link.channel_id, "C1");
// A code channel's views are tabs keyed by the agent: setting a key again
// updates the same view one version on, and removing it by key drops the tab.
const codeView = await client.agents.conversations.setView({
  channel_id: codeChannel.channel_id, view_key: "reports/coverage.html", content: "<!doctype html><p>81%</p>",
  csp: { resource_domains: ["https://cdn.jsdelivr.net"] },
});
assert.equal(codeView.ok, true);
assert.equal(codeView.content_version, 1);
const codeViewAgain = await client.agents.conversations.setView({
  channel_id: codeChannel.channel_id, view_key: "reports/coverage.html", content: "<!doctype html><p>84%</p>",
});
assert.equal(codeViewAgain.view_id, codeView.view_id);
assert.equal(codeViewAgain.content_version, 2);
await client.agents.conversations.setView({
  channel_id: codeChannel.channel_id, type: "block_kit", view_key: "status", name: "Status",
  blocks: [{ type: "section", text: { type: "mrkdwn", text: "*Green*" } }],
});
const codeViews = await client.agents.conversations.listViews({ channel_id: codeChannel.channel_id });
assert.deepEqual(codeViews.views.map((view) => view.label), ["coverage", "Status"]);
const codeViewRemoved = await client.agents.conversations.removeView({ channel_id: codeChannel.channel_id, view_key: "status" });
assert.equal(codeViewRemoved.ok, true);
assert.equal((await client.agents.conversations.listViews({ channel_id: codeChannel.channel_id })).views.length, 1);
// The agent registers its commands, shows a canvas in the channel, reads it
// and rewrites it, and only the section it changed is counted.
const codeCommands = await client.agents.conversations.setCommands({
  channel_id: codeChannel.channel_id,
  commands: [{ name: "review", description: "Review the diff", argument_hint: "[path]", should_escape: true }, { name: "ship" }],
});
assert.equal(codeCommands.ok, true);
assert.equal(codeCommands.command_count, 2);
const codeCanvas = await client.canvases.create({ title: "Node plan", document_content: { type: "markdown", markdown: "# Plan\n\nPort the cron." } });
await client.agents.conversations.setView({ channel_id: codeChannel.channel_id, type: "canvas", view_key: "plan", canvas_id: codeCanvas.canvas_id });
const codeCanvasRead = await client.agents.conversations.getCanvas({ channel: codeChannel.channel_id, canvas_id: codeCanvas.canvas_id });
assert.equal(codeCanvasRead.title, "Node plan");
assert.equal(codeCanvasRead.content, "# Plan\n\nPort the cron.\n");
assert.deepEqual(codeCanvasRead.comments, []);
const codeCanvasSet = await client.agents.conversations.setCanvasContent({
  channel: codeChannel.channel_id, canvas_id: codeCanvas.canvas_id, content: "# Plan\n\nPort the cron.\n\nShip it.",
});
assert.equal(codeCanvasSet.sections_changed_count, 1);
const codeSummary = await client.chat.postMessage({ channel: codeChannel.channel_id, text: "Node summary" });
const codeArchived = await client.agents.conversations.archive({ channel_id: codeChannel.channel_id, summary_message_ts: codeSummary.ts });
assert.equal(codeArchived.ok, true);
const codeShared = await client.conversations.replies({ channel: "C1", ts: codeOrigin.ts });
assert.equal(codeShared.messages.some((message) => message.text === "Node summary"), true);

console.log("node-web-api qualification passed");
