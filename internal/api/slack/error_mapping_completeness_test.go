package slack

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// exportedSentinels reports every exported error sentinel declared in a package
// whose name matches one of the prefixes. The list is derived from source rather
// than hand-maintained so that a newly declared sentinel cannot silently bypass
// the transport mapping below.
func exportedSentinels(t *testing.T, dir string, prefixes ...string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	names := make([]string, 0)
	fileSet := token.NewFileSet()
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(fileSet, filepath.Join(dir, entry.Name()), nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", entry.Name(), err)
		}
		for _, declaration := range parsed.Decls {
			general, ok := declaration.(*ast.GenDecl)
			if !ok || (general.Tok != token.VAR && general.Tok != token.CONST) {
				continue
			}
			for _, spec := range general.Specs {
				value, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for _, name := range value.Names {
					if !name.IsExported() {
						continue
					}
					for _, prefix := range prefixes {
						if strings.HasPrefix(name.Name, prefix) {
							names = append(names, name.Name)
							break
						}
					}
				}
			}
		}
	}
	if len(names) == 0 {
		t.Fatalf("no sentinels discovered under %s; the source scan is broken", dir)
	}
	sort.Strings(names)
	return names
}

// A handled error must be named. Routing one to the unclassified fallback tells the
// caller nothing about what to fix, so every transport-relevant sentinel has to be
// named by mapServiceErrorNamed. Reading handler.go keeps the check honest even
// when a sentinel is reachable only through a route this package does not
// exercise.
//
// This used to scan service.ErrInvalid* only, so every store.Err* sentinel — and
// every non-ErrInvalid service sentinel such as ErrMessageNotOwned,
// ErrEmojiAlreadyExists and ErrBlobUnavailable — escaped the net entirely. The
// service sentinels now live in internal/domain, so scanning domain also covers
// the domain package's own sentinels.
func TestMapServiceErrorNamesEveryTransportRelevantSentinel(t *testing.T) {
	body := handlerSource(t)
	// Sentinels that describe storage-engine internals rather than a client-visible
	// outcome. Each entry states why the transport cannot name it.
	exempt := map[string]string{
		"ErrLeaseHeld":     "outbox lease contention is retried by the worker, never returned to an API caller",
		"ErrLeaseExpired":  "outbox lease expiry is retried by the worker, never returned to an API caller",
		"ErrLeaseConflict": "outbox lease conflict is retried by the worker, never returned to an API caller",
		// response_url is a web route, not a Web API method: these reach only
		// the web handler's appResponseFailure, which names each of them.
		"ErrAppResponsePayloadInvalid": "returned only by HandleAppResponse, answered by the web /app-response route",
		"ErrAppResponseNoText":         "returned only by HandleAppResponse, answered by the web /app-response route",
		"ErrAppResponseURLUsed":        "returned only by HandleAppResponse, answered by the web /app-response route",
		"ErrAppResponseURLExpired":     "returned only by HandleAppResponse, answered by the web /app-response route",
		"ErrCapabilityExpired":         "UseAppResponseURL's refusal, translated by HandleAppResponse to ErrAppResponseURLExpired",
		// file_input values come only from the first-party modal submit and
		// block action, whose web handler names it (modalInteractionError).
		"ErrViewFilesInvalid":    "returned only for a first-party modal's file_input, answered by the web /app/view routes",
		"ErrCapabilityExhausted": "UseAppResponseURL's refusal, translated by HandleAppResponse to ErrAppResponseURLUsed",
		// A member's stop control on a session is a web route, not a Web API
		// method: only the web handler's agent session stop answers it.
		"ErrAgentSessionNotStoppable": "returned only by StopAgentSession, answered by the web /app/agent-session/stop route",
		// A row this system wrote and can no longer decode is a fault, not a
		// caller mistake, so the unclassified fallback is the right answer.
		"ErrInvalidStoredTimestamp": "stored state that cannot be decoded, which no request can correct",
	}
	missing := make([]string, 0)
	for _, pkg := range []struct {
		name string
		dir  string
	}{
		{"domain", filepath.Join("..", "..", "domain")},
		{"store", filepath.Join("..", "..", "store")},
	} {
		for _, name := range exportedSentinels(t, pkg.dir, "Err") {
			if _, ok := exempt[name]; ok {
				continue
			}
			if !strings.Contains(body, pkg.name+"."+name+")") {
				missing = append(missing, pkg.name+"."+name)
			}
		}
	}
	if len(missing) > 0 {
		t.Fatalf("mapServiceError does not name %v; an unnamed sentinel falls through to the unclassified fallback", missing)
	}
}

// emittedErrorCodes collects every error code handler.go can put on the wire.
//
// This used to be eight regular expressions over the file text, which had to be
// edited every time a naming function changed shape — and silently stopped
// matching when one did. It reads the same parsed source the per-route gate
// reads, so the two cannot disagree about what the handler emits.
func emittedErrorCodes(t *testing.T) []string {
	t.Helper()
	seen := make(map[string]struct{})
	for _, entry := range handlerFacts(t) {
		for code := range entry.codes {
			seen[code] = struct{}{}
		}
	}
	if len(seen) < 50 {
		t.Fatalf("only %d codes discovered; the source scan is broken", len(seen))
	}
	return sortedKeys(seen)
}

// pinnedContract is the shape of the pinned snapshot this package reads.
type pinnedContract struct {
	Paths map[string]map[string]struct {
		Responses map[string]struct {
			Schema struct {
				Properties struct {
					Error struct {
						Enum []string `json:"enum"`
					} `json:"error"`
				} `json:"properties"`
			} `json:"schema"`
		} `json:"responses"`
	} `json:"paths"`
}

func pinnedDocument(t *testing.T) pinnedContract {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "specs", "upstream", "slack-api-specs", "web-api", "slack_web_openapi_v2.json"))
	if err != nil {
		t.Skipf("pinned contract unavailable: %v", err)
	}
	var document pinnedContract
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatalf("parse pinned contract: %v", err)
	}
	return document
}

// pinnedOperationCodes is the `error` enum of every operation in the pinned
// contract, keyed by path. An operation absent from the map is absent from the
// snapshot; an operation present with an empty set declares no enum.
func pinnedOperationCodes(t *testing.T) map[string]map[string]struct{} {
	t.Helper()
	document := pinnedDocument(t)
	operations := make(map[string]map[string]struct{}, len(document.Paths))
	for path, verbs := range document.Paths {
		codes := make(map[string]struct{})
		for _, operation := range verbs {
			for _, value := range operation.Responses["default"].Schema.Properties.Error.Enum {
				codes[value] = struct{}{}
			}
		}
		operations[path] = codes
	}
	if len(operations) == 0 {
		t.Fatal("no operations found in the pinned contract; the scan is broken")
	}
	return operations
}

// pinnedErrorCodes is the union of every `error` enum in the pinned contract.
func pinnedErrorCodes(t *testing.T) map[string]struct{} {
	t.Helper()
	document := pinnedDocument(t)
	codes := make(map[string]struct{})
	for _, operations := range document.Paths {
		for _, operation := range operations {
			for _, value := range operation.Responses["default"].Schema.Properties.Error.Enum {
				codes[value] = struct{}{}
			}
		}
	}
	if len(codes) == 0 {
		t.Fatal("no error codes found in the pinned contract; the scan is broken")
	}
	return codes
}

// recordedNonPinnedCodes lists every emitted code that the pinned Slack snapshot
// does not declare, together with the reason. Before this check existed the handler
// emitted names such as `service_unavailable`, `stars_not_found`,
// `usergroups_unavailable`, `access_logs_unavailable` and `upload_failed`, none of
// which appears in any of the 174 pinned error enums, so no SDK could match them.
func recordedNonPinnedCodes() map[string]string {
	return map[string]string{
		// Surfaces the pinned snapshot does not describe, or that declare no enum.
		"ratelimited":                    "Slack's 429 code for a method's rate-limit tier, which the pinned snapshot does not enumerate per method; python-slack-sdk retries apps.connections.open and rtm.connect only on it (see rate-limit-codes in specs/compatibility.yaml)",
		"cannot_modify_primary_owner":    "current admin.users.remove, setAdmin and setRegular code for a change to the primary owner; absent from the pinned snapshot",
		"not_canvas_owner":               "slackbot.skills.create requires ownership of an existing canvas",
		"canvas_not_found":               "canvases.* is absent from the pinned snapshot",
		"channel_canvas_already_exists":  "current conversations.canvases.create singular-resource conflict; absent from the legacy OpenAPI snapshot",
		"channel_canvas_creation_failed": "current conversations.canvases.create storage failure; absent from the legacy OpenAPI snapshot",
		"list_not_found":                 "slackLists.* is absent from the pinned snapshot",
		"workflow_not_found":             "admin.workflows.* is absent from the pinned snapshot, which predates the workflow admin methods",
		"app_request_not_found":          "admin.apps.requests.cancel is absent from the pinned snapshot",
		"call_not_found":                 "calls.* declares no error enum",
		"bookmark_not_found":             "bookmarks.* is absent from the pinned snapshot",
		"too_many_bookmarks":             "bookmarks.* is absent from the pinned snapshot",
		"remote_file_not_found":          "files.remote.* declares no error enum",
		"remote_files_unavailable":       "files.remote.list declares no error enum",
		"remote_file_already_exists":     "files.remote.add declares no error enum",
		"emoji_not_found":                "admin.emoji.* declares no error enum",
		"emoji_already_exists":           "admin.emoji.add declares no error enum",
		"invite_request_not_found":       "admin.inviteRequests.* declares no error enum",
		"invalid_duration":               "admin.conversations.setCustomRetention declares no error enum in the pinned snapshot; the current reference names this code for a duration outside 0 < days < 36500",
		"invite_not_found":               "conversations.acceptSharedInvite and its siblings declare no error enum; an invitation that does not exist is neither a channel nor a user",
		"already_resolved":               "conversations.approveSharedInvite and its siblings declare no error enum; an invitation somebody else already decided is neither malformed nor missing",
		"too_many_teams":                 "conversations.acceptSharedInvite declares no error enum; the 250-organization capacity is a documented hard limit rather than a temporary failure",
		"invitation_expired":             "admin.inviteRequests.* declares no error enum; an invitation that has aged out is a distinct outcome from a malformed one and the remedy differs",
		"barrier_not_found":              "admin.barriers.* is absent from the pinned snapshot; a barrier that does not exist is neither a channel nor a user group",
		"barriered_from_member":          "the refusal an information barrier makes; admin.barriers.* is absent from the pinned snapshot and no enum declares a code for being separated from somebody",
		"token_not_found":                "apps.auth.external.* is absent from the pinned snapshot; an external credential that does not exist is neither an app nor a user",
		"app_not_found":                  "admin.apps.* declares no error enum",
		"usergroup_not_found":            "no pinned enum declares a subteam-not-found code, not even no_such_subteam",
		"invalid_view":                   "views.* declares no error enum",
		"invalid_blocks":                 "current chat.postMessage, chat.postEphemeral, chat.update, chat.scheduleMessage, and incoming-webhook references name it for blocks that are not valid Block Kit; absent from the legacy method enums",
		"hash_conflict":                  "views.* declares no error enum",
		"invalid_trigger_id":             "views.* declares no error enum; current views.open and views.push references name it for an unknown trigger",
		"exchanged_trigger_id":           "views.* declares no error enum; current views.open and views.push references name it for a trigger already used",
		"expired_trigger_id":             "views.* declares no error enum; current views.open and views.push references name it for a trigger older than three seconds",
		"push_limit_reached":             "views.* declares no error enum; current views.push reference names it for a stack already holding three views",
		"duplicate_external_id":          "views.* declares no error enum; current views.open, views.push and views.update references name it for a reused external_id",
		"file_storage_unavailable":       "blob-store outage; no pinned enum declares a storage-outage code",
		// OAuth 2.0 / OpenID Connect codes, governed by RFC 6749 rather than the
		// Slack snapshot. oauth.* and openid.connect.* declare no error enum.
		"invalid_client":         "RFC 6749 §5.2 token-endpoint error",
		"invalid_code":           "oauth.access legacy code rejection; the operation declares no enum",
		"invalid_request":        "RFC 6749 §5.2 token-endpoint error",
		"invalid_grant":          "RFC 6749 §5.2 token-endpoint error",
		"invalid_grant_type":     "oauth.access legacy grant rejection; the operation declares no enum",
		"invalid_refresh_token":  "oauth.access legacy refresh rejection; the operation declares no enum",
		"unsupported_grant_type": "RFC 6749 §5.2 token-endpoint error",
		"token_expired":          "Slack authentication error for an access token whose explicit lifetime has elapsed",
		// The immutable legacy OpenAPI snapshot predates the App Manifest APIs.
		// These codes are declared by the current first-party method references
		// pinned in specs/compatibility.yaml.
		"invalid_app_id":                 "current apps.manifest.* method references; absent from the legacy OpenAPI snapshot",
		"invalid_manifest":               "current apps.manifest.* method references; absent from the legacy OpenAPI snapshot",
		"invalid_team_id":                "current apps.manifest.create method reference; absent from the legacy OpenAPI snapshot",
		"not_enabled":                    "current views.publish method reference; returned when the app's Home tab is not enabled and absent from the legacy OpenAPI snapshot",
		"app_not_hosted":                 "current apps.datastore.* method references; absent from the legacy OpenAPI snapshot",
		"datastore_error":                "current apps.datastore.* structured validation error; absent from the legacy OpenAPI snapshot",
		"markdown_text_conflict":         "current message methods reject simultaneous text and markdown_text; absent from the legacy method enum",
		"metadata_must_be_sent_from_app": "current Slack metadata contract requires an app identity; absent from the legacy method enum",
		// Incoming webhooks answer plain text on hooks.slack.com, not a Web API method.
		"no_team":             "incoming-webhook plain-text contract, not a Web API method",
		"invalid_payload":     "incoming-webhook plain-text contract, not a Web API method",
		"channel_is_archived": "incoming-webhook plain-text contract; current Slack documentation requires HTTP 410",
		// files.completeUploadExternal is a current-reference method absent from
		// the immutable legacy OpenAPI snapshot.
		"posting_to_channel_denied": "current files.completeUploadExternal method reference; archived channels cannot accept the generated file-share message",
		"restricted_too_many":       "current chat.scheduleMessage method reference; the immutable legacy OpenAPI snapshot predates the documented 30-messages-per-five-minute restriction",
		"no_query":                  "current search.* method references require query; the immutable legacy OpenAPI snapshot omits the Web API error enum",
		"auth_mismatch":             "current apps.event.authorizations.list method reference; the supplied app token belongs to a different app than event_context",
		"thread_ts_required":        "current agents.sessions.setStatus and agents.sessions.rename method references; a thread-based session named without its thread root",
		"thread_ts_not_allowed":     "current agents.sessions.setStatus and agents.sessions.rename method references; a session channel's session named with a thread",
		"content_too_large":         "agents.conversations.setView as @slack/web-api 8.2.0 declares it; html or diff content over the 1,000,000-byte cap",
		"invalid_status":            "current agents.sessions.setStatus method reference; a status outside active, processing, suspended and closed",
		"session_not_found":         "current agents.sessions.rename method reference; no agent session exists for the channel and thread",
		"invalid_event_context":     "current apps.event.authorizations.list method reference; event_context does not resolve to an event visible to the authenticated app",
		// The immutable legacy OpenAPI snapshot predates current custom
		// functions and Workflow Builder management methods. These names come
		// from the first-party method references pinned in
		// specs/compatibility.yaml.
		"access_denied":                  "current functions.complete*, functions.distributions.permissions.*, workflows.featured.*, and workflows.triggers.permissions.* method references",
		"execution_not_in_running_state": "current functions.completeError and functions.completeSuccess method references",
		"function_execution_not_found":   "current functions.completeError and functions.completeSuccess method references",
		"function_not_found":             "current functions.distributions.permissions.* and functions.workflows.steps.list method references",
		"invalid_named_entities":         "current functions.distributions.permissions.set method reference",
		"invalid_permission_type":        "current functions.distributions.permissions.* and workflows.triggers.permissions.* method references",
		"named_entities_cannot_be_empty": "current workflows.triggers.permissions.set method reference",
		"org_not_found":                  "current workflows.triggers.permissions.set method reference",
		"permission_type_required":       "current functions.distributions.permissions.set method reference",
		"trigger_not_found":              "current workflows.triggers.permissions.* and workflows.featured.* method references",
		"error_invalid_channels":         "current workflows.featured.list method reference",
		"error_modifying_workflows":      "current workflows.featured.add, remove, and set method references",
		"unknown_workflow_id":            "current functions.workflows.steps.list method reference",
		// Slack answers a usergroups.create/update that takes a name or handle
		// another group already uses with these codes; the pinned snapshot's
		// enums declare only permission_denied and user_is_restricted, and the
		// alternative - succeeding with a duplicate - is what this used to do.
		"name_already_exists":                   "usergroups.create and usergroups.update: the name is taken by another group",
		"handle_already_exists":                 "usergroups.create and usergroups.update: the handle is taken by another group",
		"single_channel_guests_cannot_be_added": "usergroups.users.update documents a distinct refusal for single-channel guests in its method notes",
		"invalid_users":                         "usergroups.users.update: a named member is not in the workspace; the snapshot's enum declares no code for it, and usergroup_not_found named the wrong missing thing",
		// admin.usergroups.* organization methods are absent from the pinned
		// snapshot; each code is in its current method reference.
		"invalid_channels_limit":     "admin.usergroups.addChannels documents a limit of 100 channel IDs",
		"invalid_usergroup":          "current admin.usergroups.addUsers, fetch, removeUsers, update and uploadUsers references: no group has the ID",
		"invalid_team_ids":           "current admin.usergroups.removeTeams reference: a team_ids entry is not a workspace of the organization",
		"no_team_ids_given":          "current admin.usergroups.removeTeams reference: team_ids is empty",
		"unable_to_parse_csv":        "current admin.usergroups.uploadUsers reference: the file is not a member id, email CSV",
		"no_valid_users":             "current admin.usergroups.uploadUsers reference: the CSV names no user who can join",
		"visible_group_needs_handle": "current admin.usergroups.update reference: a visible group's handle was removed",
		// admin.apps.permissions.*, admin.apps.mcp.servers.* and
		// apps.managed.permissions.set are absent from the pinned snapshot; each
		// code below is declared by those methods' current Slack references.
		"app_acl_not_found":                       "current admin.apps.permissions.add and .remove references",
		"already_saved":                           "todos.*",
		"date_snoozed_until_required":             "todos.*",
		"invalid_todo_id":                         "todos.*",
		"no_fields_to_update":                     "todos.*",
		"title_not_editable":                      "todos.*",
		"title_required":                          "todos.*",
		"cannot_abandon_app":                      "apps.collaborators.*",
		"user_already_collaborator":               "apps.collaborators.*",
		"user_not_collaborator":                   "apps.collaborators.*",
		"app_managed_by_other_manager_app":        "apps.connectManager",
		"cannot_deactivate_self":                  "admin.users.deactivate local self-removal guard",
		"private_channel_access_denied":           "admin.analytics.channels.* workspace boundary",
		"team_access_not_granted":                 "admin.analytics.channels.* workspace boundary",
		"missing_argument":                        "required Web API arguments",
		"failed_for_all_users":                    "admin.conversations.kick",
		"user_scopes_not_permitted":               "apps.managedInstall bot-only scope restriction",
		"already_a_skill":                         "slackbot.skills.create duplicate canvas",
		"failed_for_some_skills":                  "admin.slackbot.skills.publish and slackbot.skillSets.items batch failures",
		"skill_not_found":                         "slackbot.skills.info and slackbot.skillSets.items.add",
		"skill_set_full":                          "slackbot.skillSets.items.add per-item capacity failure",
		"skill_set_not_found":                     "slackbot.skillSets.info and items mutations",
		"invalid_category":                        "slackbot.skills.list built-in category filter",
		"invalid_filter":                          "slackbot.skills.list filter",
		"app_not_managed":                         "current apps.managed.permissions.set reference",
		"channel_ids_required":                    "current admin.apps.permissions.set reference",
		"channel_restriction_requires_app_access": "current admin.apps.permissions.set reference",
		"invalid_channel_restriction_mode":        "current admin.apps.permissions.add, .remove and .set references",
		"invalid_entities":                        "current admin.apps.permissions.add reference",
		"no_valid_named_entities":                 "current admin.apps.permissions.add and .set and admin.apps.mcp.servers.permissions.set references",
		"server_acl_entities_not_in_scope":        "current admin.apps.mcp.servers.permissions.set reference",
		"server_acl_type_broader_than_app":        "current admin.apps.mcp.servers.permissions.set reference",
		"server_not_found":                        "current admin.apps.mcp.servers.permissions.set reference",
		"too_many_named_entities":                 "current admin.apps.permissions.* and admin.apps.mcp.servers.permissions.set references",
		// Recorded deviation: Socket Mode is optional in this deployment.
		"socket_mode_unavailable": "recorded deviation, and the only remaining non-200 JSON error status",
		// Recorded deviation: the snapshot describes no routing failure at all, so
		// there is no pinned code for an unknown method name or a verb no route
		// declares. net/http.ServeMux answered both with text/plain at a non-200
		// status, which no SDK can parse. `unknown_method` is the name Slack itself
		// uses for the case.
		"unknown_method":    "the pinned snapshot declares no routing error code; this is the name Slack uses for an unrecognised method",
		"no_valid_channels": "current admin.conversations.bulkSetProperties method reference: all input channels are invalid",
	}
}

// Every error code this transport emits must either appear in the pinned contract
// or be recorded above with the reason it cannot.
func TestEveryEmittedErrorCodeIsPinnedOrRecorded(t *testing.T) {
	pinned := pinnedErrorCodes(t)
	recorded := recordedNonPinnedCodes()
	emitted := emittedErrorCodes(t)
	unknown := make([]string, 0)
	for _, code := range emitted {
		if _, ok := pinned[code]; ok {
			continue
		}
		if _, ok := recorded[code]; ok {
			continue
		}
		unknown = append(unknown, code)
	}
	if len(unknown) > 0 {
		t.Errorf("these error codes are in no pinned enum and are not recorded: %v", unknown)
	}
	// A recorded entry that is no longer emitted is stale and must be removed, so the
	// list cannot drift into a permanent excuse.
	live := make(map[string]struct{}, len(emitted))
	for _, code := range emitted {
		live[code] = struct{}{}
	}
	stale := make([]string, 0)
	for code := range recorded {
		if _, ok := live[code]; !ok {
			stale = append(stale, code)
		}
	}
	sort.Strings(stale)
	if len(stale) > 0 {
		t.Errorf("recorded deviations no longer emitted: %v", stale)
	}
	// A recorded entry claiming a code is absent from the snapshot, when the
	// snapshot declares it, is simply false. The staleness check above cannot see
	// such an entry because it only looks at what is still emitted, which is how
	// `comment_not_found`, `invalid_client_id` and `invalid_team` sat here while
	// /files.comments.delete, /apps.uninstall and /admin.conversations.create
	// declared all three.
	false_ := make([]string, 0)
	for code := range recorded {
		if _, ok := pinned[code]; ok {
			false_ = append(false_, code)
		}
	}
	sort.Strings(false_)
	if len(false_) > 0 {
		t.Errorf("these codes are recorded as unpinned but the snapshot declares them; delete the entries: %v", false_)
	}
}

// service_unavailable was the fallback for every unclassified handled failure and
// appears in none of the pinned enums. Nothing may reintroduce it, and no handled
// path may answer with a non-200 status other than the one recorded deviation.
// The text is every source file of the package, not handler.go alone, so moving a
// writer into a new file does not move it out of this check.
func TestTheHandlerNeitherEmitsServiceUnavailableNorNon200Errors(t *testing.T) {
	body := handlerSource(t)
	if strings.Contains(body, `"service_unavailable"`) {
		t.Error(`handler.go emits "service_unavailable", which is in none of the 174 pinned error enums`)
	}
	pattern := regexp.MustCompile(`writeJSON\(w, http\.Status(?:BadRequest|NotFound|Forbidden|Conflict|ServiceUnavailable|Unauthorized|InternalServerError), map\[string\]any\{"ok": false`)
	for _, match := range pattern.FindAllString(body, -1) {
		if strings.Contains(match, "ServiceUnavailable") && strings.Contains(body, "socket_mode_unavailable") {
			continue
		}
		t.Errorf("handled error written with a non-200 status: %s", match)
	}
	// Exactly one non-200 JSON error remains, and it is the recorded Socket Mode
	// deviation.
	if count := strings.Count(body, `writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false`); count != 1 {
		t.Errorf("found %d non-200 JSON error writers, want exactly the recorded socket_mode_unavailable one", count)
	}
}

// TestEveryRouteEmitsOnlyCodesItsOwnOperationDeclares is the per-operation gate.
//
// TestEveryEmittedErrorCodeIsPinnedOrRecorded above checks the *union* of all 99
// pinned enums, so a code declared anywhere passed everywhere. That is why a
// duplicate pin answered `already_reacted`, chat.unfurl answered
// `message_not_found`, dnd.setSnooze answered `invalid_arguments` and
// conversations.replies answered `invalid_ts_latest` — every one of those codes
// is a member of the union and none is a member of the operation's own enum.
//
// This walks Register, resolves each route to its handler function, follows the
// helpers that function calls, and compares the resulting code set with that one
// operation's enum.
func TestEveryRouteEmitsOnlyCodesItsOwnOperationDeclares(t *testing.T) {
	operations := pinnedOperationCodes(t)
	facts := handlerFacts(t)
	recorded := recordedNonPinnedCodes()
	global := globallyExemptCodes()
	perRoute := perOperationExemptions()
	covered := make(map[string]map[string]struct{})
	for _, route := range registeredRoutes(t) {
		declared, described := operations[route.operation()]
		if !described || len(declared) == 0 {
			// The operation is absent from the snapshot or declares no enum, so
			// there is nothing to compare against.
			continue
		}
		exempt := perRoute[route.operation()]
		for _, code := range sortedKeys(reachableCodes(facts, route.handler)) {
			if _, ok := declared[code]; ok {
				continue
			}
			if _, ok := global[code]; ok {
				continue
			}
			if _, ok := recorded[code]; ok {
				continue
			}
			if _, ok := exempt[code]; ok {
				if covered[route.operation()] == nil {
					covered[route.operation()] = make(map[string]struct{})
				}
				covered[route.operation()][code] = struct{}{}
				continue
			}
			t.Errorf("%s emits %q, which its own pinned enum does not declare", route.operation(), code)
		}
	}
	// An exemption that is no longer reachable is stale and must be deleted, so
	// the table cannot become a permanent excuse the way the union check was.
	for operation, codes := range perRoute {
		for code := range codes {
			if _, ok := covered[operation][code]; !ok {
				t.Errorf("exemption %s/%s is no longer emitted; delete it", operation, code)
			}
		}
	}
}

// globallyExemptCodes are the request-decoding codes. One decoder reads every
// request before any operation-specific code runs — charset, content type, JSON
// shape, duplicate form field, list argument, limit, cursor — so these codes are
// reachable from every route by construction. The snapshot omits them from a
// minority of operations while declaring their immediate siblings, and in three
// places misspells them outright (`/pins.remove` declares `invalid_post_typ`,
// `missing_post_typ` and `request_timeou`), which is a snapshot defect rather
// than a transport one. Exempting them here keeps the gate pointed at the codes a
// route actually chooses.
func globallyExemptCodes() map[string]struct{} {
	return map[string]struct{}{
		"invalid_charset":   {},
		"invalid_form_data": {},
		"invalid_post_type": {},
		"missing_post_type": {},
		"invalid_json":      {},
		"json_not_object":   {},
		"invalid_array_arg": {},
		"invalid_arg_name":  {},
		"request_timeout":   {},
	}
}

// perOperationExemptions records, per pinned operation path, a code that route
// emits which the operation's own enum omits, together with the reason. Each one
// is a place where the snapshot declares no code for a failure the transport can
// genuinely reach; the alternative is answering with a declared code that names
// the wrong cause.
func perOperationExemptions() map[string]map[string]string {
	workspaceUnreadable := "the operation's enum declares no code for `the workspace behind an authenticated principal could not be read`; team_not_found names the real cause"
	return map[string]map[string]string{
		"/auth.test":   {"team_not_found": workspaceUnreadable},
		"/team.info":   {"team_not_found": workspaceUnreadable},
		"/rtm.connect": {"team_not_found": workspaceUnreadable, "user_not_found": "rtm.connect resolves the connecting user and its enum declares no missing-user code"},
		"/chat.postMessage": {
			"invalid_arguments": "current mutually exclusive rich-message arguments have no precise legacy error",
			"missing_scope":     "customized authorship requires chat:write.customize in addition to chat:write",
		},
		"/chat.postEphemeral": {
			"missing_scope": "customized authorship requires chat:write.customize in addition to chat:write, as on chat.postMessage",
		},
		"/chat.meMessage": {
			"invalid_arguments": "the shared modern posting decoder validates mutually exclusive fields",
			"missing_scope":     "the shared modern posting decoder enforces customized-authorship scope",
		},
		"/chat.scheduleMessage": {
			"internal_error": "the method has no declared durable scheduling storage-failure code",
		},
		"/conversations.list":         {"team_not_found": workspaceUnreadable},
		"/users.conversations":        {"team_not_found": workspaceUnreadable},
		"/users.deletePhoto":          {"user_not_found": "the enum declares no missing-user code, though the operation is defined entirely in terms of a user"},
		"/users.profile.set":          {"user_not_found": "the enum declares reserved_name, invalid_profile and profile_set_failed but no missing-user code"},
		"/stars.add":                  {"user_is_bot": "stars.* serve user tokens only; stars.list declares user_is_bot for a bot token and the snapshot's stars.add enum omits it"},
		"/stars.remove":               {"user_is_bot": "stars.* serve user tokens only; stars.list declares user_is_bot for a bot token and the snapshot's stars.remove enum omits it"},
		"/files.upload":               {"fatal_error": "the enum declares no server-side failure code; /users.setPhoto, which shares this spool, declares fatal_error", "file_not_found": "the enum declares no not-found code for the workspace the upload is written to"},
		"/admin.conversations.search": {"fatal_error": "this enum is one of the short admin.* lists and declares no server-side failure code"},
	}
}
