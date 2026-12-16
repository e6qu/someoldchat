package service

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/sameoldchat/sameoldchat/internal/auth"
	"github.com/sameoldchat/sameoldchat/internal/domain"
	"github.com/sameoldchat/sameoldchat/internal/events"
	"github.com/sameoldchat/sameoldchat/internal/slackobject"
	"github.com/sameoldchat/sameoldchat/internal/store"
)

// AppEventProjectionStore is the minimum state required to filter every
// channel-scoped record by each installed bot/user authorization and to turn
// identifier-only journal records into Slack event bodies. Keeping content out
// of the workspace journal avoids leaking private messages to unrelated users
// and apps; projecting it here avoids shipping the content-free fake events
// that forced message callbacks to be withheld entirely.
type AppEventProjectionStore interface {
	GetMessage(context.Context, domain.MessageID) (domain.Message, error)
	GetFile(context.Context, domain.FileID) (domain.File, error)
	GetBotByApp(context.Context, domain.WorkspaceID, domain.AppID) (domain.Bot, error)
	GetConversation(context.Context, domain.ConversationID) (domain.Conversation, error)
	ListAppAuthorizations(context.Context, domain.AppID, domain.WorkspaceID) ([]domain.AppAuthorization, error)
	IsConversationMember(context.Context, domain.ConversationID, domain.UserID) (bool, error)
	// GetApp reads the receiving app's current manifest: a link.shared record
	// reaches the app only for the links its unfurl domains claim.
	GetApp(context.Context, domain.AppID) (domain.App, domain.AppManifestRevision, error)
	// IssueFunctionExecutionToken mints (once) the execution-scoped token a
	// function_executed dispatch hands the receiving app.
	IssueFunctionExecutionToken(context.Context, domain.FunctionExecutionToken, string) (domain.FunctionExecutionToken, error)
	// GetAppPermission and GetUserGroup decide the app's access control: a
	// member it does not admit, or a channel it restricts, does not reach the
	// app by mentioning it.
	AppAccess(context.Context, domain.AppID) (domain.AppAccess, error)
	GetAppPermission(context.Context, domain.WorkspaceID, domain.AppID) (domain.AppPermission, error)
	GetUserGroup(context.Context, domain.WorkspaceID, domain.UserGroupID) (domain.UserGroup, error)
}

type UserEventProjectionStore interface {
	GetMessage(context.Context, domain.MessageID) (domain.Message, error)
	IsConversationMember(context.Context, domain.ConversationID, domain.UserID) (bool, error)
	// GetCanvasAccess and GetListAccess decide who sees a canvas's or a
	// list's records: the people who can read it, and nobody else.
	GetCanvasAccess(context.Context, domain.CanvasID, domain.UserID) (domain.CanvasAccess, error)
	GetListAccess(context.Context, domain.ListID, domain.UserID) (domain.ListAccess, error)
}

// messageEventSnapshot freezes the state an app callback describes. App
// delivery is intentionally asynchronous: re-reading the message when a worker
// eventually handles message.created would otherwise publish a later edit, and
// a message.changed/message.deleted callback could never recover the required
// previous_message after the repository committed the mutation.
//
// The snapshot lives in events.Event.PrivatePayload. It therefore persists and
// crosses the internal gRPC seam, but Event's JSON encoder excludes it from
// browser SSE and generic record delivery.
type messageEventSnapshot struct {
	Current  domain.Message  `json:"current"`
	Previous *domain.Message `json:"previous,omitempty"`
}

type fileEventSnapshot struct {
	File      domain.File           `json:"file"`
	ChannelID domain.ConversationID `json:"channel_id,omitempty"`
	UserID    domain.UserID         `json:"user_id,omitempty"`
}

func encodeFileEventSnapshot(file domain.File, channelID domain.ConversationID, userID domain.UserID) (string, error) {
	file.BlobKey = ""
	file.PublicToken = ""
	file.SharedChannels = append([]domain.ConversationID(nil), file.SharedChannels...)
	encoded, err := json.Marshal(fileEventSnapshot{File: file, ChannelID: channelID, UserID: userID})
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

func decodeFileEventSnapshot(event events.Event) (fileEventSnapshot, bool, error) {
	if strings.TrimSpace(event.PrivatePayload) == "" {
		return fileEventSnapshot{}, false, nil
	}
	var value fileEventSnapshot
	if err := json.Unmarshal([]byte(event.PrivatePayload), &value); err != nil {
		return fileEventSnapshot{}, false, err
	}
	if value.File.ID == "" || value.File.WorkspaceID == "" || value.File.CreatedAt.IsZero() {
		return fileEventSnapshot{}, false, events.ErrPayloadFieldInvalid
	}
	return value, true, nil
}

func encodeMessageEventSnapshot(current domain.Message, previous *domain.Message) (string, error) {
	current = eventSafeMessage(current)
	value := messageEventSnapshot{Current: current}
	if previous != nil {
		copy := eventSafeMessage(*previous)
		value.Previous = &copy
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

func decodeMessageEventSnapshot(event events.Event) (messageEventSnapshot, bool, error) {
	if strings.TrimSpace(event.PrivatePayload) == "" {
		return messageEventSnapshot{}, false, nil
	}
	var value messageEventSnapshot
	if err := json.Unmarshal([]byte(event.PrivatePayload), &value); err != nil {
		return messageEventSnapshot{}, false, err
	}
	if value.Current.ID == "" || value.Current.WorkspaceID == "" || value.Current.Conversation == "" || value.Current.CreatedAt.IsZero() {
		return messageEventSnapshot{}, false, events.ErrPayloadFieldInvalid
	}
	return value, true, nil
}

func eventSafeMessage(value domain.Message) domain.Message {
	value.Unfurls = cloneStringMap(value.Unfurls)
	value.Files = append([]domain.File(nil), value.Files...)
	for index := range value.Files {
		// Object-storage keys and public bearer URLs are not part of a Slack
		// event and must not become delivery-worker diagnostics.
		value.Files[index].BlobKey = ""
		value.Files[index].PublicToken = ""
		value.Files[index].SharedChannels = append([]domain.ConversationID(nil), value.Files[index].SharedChannels...)
	}
	return value
}

func cloneStringMap(value map[string]string) map[string]string {
	if value == nil {
		return nil
	}
	copy := make(map[string]string, len(value))
	for key, item := range value {
		copy[key] = item
	}
	return copy
}

// PrepareUserEvent hydrates content-bearing RTM records only after proving the
// connected user belongs to the conversation. The journal itself deliberately
// carries identifiers, not private message text.
func PrepareUserEvent(ctx context.Context, state UserEventProjectionStore, origin string, workspaceID domain.WorkspaceID, userID domain.UserID, record events.Record) (events.Record, bool, error) {
	prepared, visible, err := prepareUserEvent(ctx, state, origin, workspaceID, userID, record)
	if err != nil || !visible {
		return prepared, visible, err
	}
	prepared, err = absoluteEventUser(origin, prepared)
	if err != nil {
		return prepared, false, err
	}
	prepared, err = absoluteEventEmoji(origin, prepared)
	return prepared, err == nil, err
}

func prepareUserEvent(ctx context.Context, state UserEventProjectionStore, origin string, workspaceID domain.WorkspaceID, userID domain.UserID, record events.Record) (events.Record, bool, error) {
	if state == nil || workspaceID == "" || userID == "" {
		return events.Record{}, false, store.InvalidArgument("user event projection requires a store, workspace, and user")
	}
	if record.Event.WorkspaceID != workspaceID {
		return record, false, nil
	}
	if documentEventTopic(record.Event.Topic) {
		return prepareDocumentEvent(ctx, state, userID, record)
	}
	if !messageEventTopic(record.Event.Topic) {
		visible, err := userCanSeeChannelEvent(ctx, state, userID, record.Event)
		return record, visible, err
	}
	snapshot, snapshotted, err := decodeMessageEventSnapshot(record.Event)
	if err != nil {
		return events.Record{}, false, err
	}
	if snapshotted {
		if snapshot.Current.WorkspaceID != workspaceID {
			return record, false, nil
		}
		member, err := state.IsConversationMember(ctx, snapshot.Current.Conversation, userID)
		if errors.Is(err, store.ErrNotFound) {
			return record, false, nil
		}
		if err != nil || !member {
			return record, member, err
		}
		return projectMessageSnapshot(ctx, state, origin, record, snapshot)
	}
	delivered, err := events.Deliverable(record.Event)
	if err != nil {
		return record, true, nil
	}
	messageID, err := deliveredString(delivered, "message_id")
	if err != nil {
		return record, true, nil
	}
	message, err := state.GetMessage(ctx, domain.MessageID(messageID))
	if errors.Is(err, store.ErrNotFound) {
		return record, false, nil
	}
	if err != nil {
		return events.Record{}, false, err
	}
	if message.WorkspaceID != workspaceID {
		return record, false, nil
	}
	member, err := state.IsConversationMember(ctx, message.Conversation, userID)
	if errors.Is(err, store.ErrNotFound) {
		return record, false, nil
	}
	if err != nil || !member {
		return record, member, err
	}
	return projectMessageSnapshot(ctx, state, origin, record, messageEventSnapshot{Current: message})
}

// PrepareAppEvent returns a Slack-shaped copy of a content-bearing app event
// and whether this app may receive it. Identifier-only records for other topics
// pass through unchanged to the central events translator. The credential key
// seals the execution-scoped token a function_executed dispatch includes, so
// the token is never persisted in plaintext.
//
// origin is the deployment's public URL (slackobject.Origin). Every URL the
// projected event carries — a file's url_private, a user's image_* — is built
// on it; with no public URL configured they stay origin-relative, which
// docs/operations.md records.
func PrepareAppEvent(ctx context.Context, state AppEventProjectionStore, credentialKey []byte, origin string, appID domain.AppID, record events.Record) (events.Record, bool, error) {
	prepared, visible, err := prepareAppEvent(ctx, state, credentialKey, origin, appID, record)
	if err != nil || !visible {
		return prepared, visible, err
	}
	prepared, err = absoluteEventUser(origin, prepared)
	if err != nil {
		return prepared, false, err
	}
	prepared, err = absoluteEventEmoji(origin, prepared)
	return prepared, err == nil, err
}

// absoluteEventEmoji resolves the image URL an emoji.added record carries. An
// uploaded custom emoji's image is stored origin-relative (customEmojiImageURL),
// so a client told of the new emoji is given a URL it can fetch; an image URL
// an administrator supplied is absolute already and passes through.
func absoluteEventEmoji(origin string, record events.Record) (events.Record, error) {
	if origin == "" || record.Event.Topic != "emoji.added" {
		return record, nil
	}
	delivered, err := events.Deliverable(record.Event)
	if err != nil {
		return record, nil
	}
	value, ok := delivered.Field("value")
	if !ok || slackobject.Absolute(origin, value) == value {
		return record, nil
	}
	encoded, err := json.Marshal(slackobject.Absolute(origin, value))
	if err != nil {
		return events.Record{}, err
	}
	delivered.Object["value"] = encoded
	payload, err := delivered.Encode()
	if err != nil {
		return events.Record{}, err
	}
	record.Event.Payload = payload
	return record, nil
}

// absoluteEventUser resolves the image URLs of the user object a user.* record
// snapshots (events.UserChangePayload stores them origin-relative). A record
// without one passes through untouched.
func absoluteEventUser(origin string, record events.Record) (events.Record, error) {
	if origin == "" || !strings.HasPrefix(record.Event.Topic, "user.") {
		return record, nil
	}
	delivered, err := events.Deliverable(record.Event)
	if err != nil {
		// The transports own the malformed-record policy and its diagnostics.
		return record, nil
	}
	user, exists := delivered.Object["user"]
	if !exists {
		return record, nil
	}
	resolved, err := slackobject.AbsoluteUser(origin, user)
	if err != nil {
		return record, nil
	}
	delivered.Object["user"] = resolved
	encoded, err := delivered.Encode()
	if err != nil {
		return events.Record{}, err
	}
	record.Event.Payload = encoded
	return record, nil
}

func prepareAppEvent(ctx context.Context, state AppEventProjectionStore, credentialKey []byte, origin string, appID domain.AppID, record events.Record) (events.Record, bool, error) {
	if state == nil || appID == "" {
		return events.Record{}, false, store.InvalidArgument("app event projection requires a store and app")
	}
	authorizations, err := state.ListAppAuthorizations(ctx, appID, record.Event.WorkspaceID)
	if err != nil {
		return events.Record{}, false, err
	}
	if record.Event.Topic == "message.created" {
		return prepareNewAppMessage(ctx, state, origin, authorizations, record)
	}
	authorizations, err = scopedAppAuthorizations(ctx, state, record.Event, authorizations)
	if err != nil {
		return events.Record{}, false, err
	}
	if events.RecipientScoped(record.Event.Topic) {
		delivered, err := events.Deliverable(record.Event)
		if err != nil {
			return events.Record{}, false, err
		}
		recipient, err := deliveredString(delivered, "user_id")
		if err != nil {
			return events.Record{}, false, err
		}
		authorizations = filterAppAuthorizations(authorizations, func(value domain.AppAuthorization) bool {
			return value.TokenType == "user" && value.UserID == domain.UserID(recipient)
		})
		if channelID, scoped := eventChannelID(record.Event); scoped {
			authorizations, err = visibleAppAuthorizations(ctx, state, authorizations, channelID)
			if err != nil {
				return events.Record{}, false, err
			}
		}
		return withEventAuthorizations(record, authorizations)
	}
	switch record.Event.Topic {
	case "app.uninstalled":
		// The uninstall revoked every authorization the app had, and Slack
		// still delivers the announcement: zero authorizations are the fact
		// the event reports, not a reason to withhold it. Target routing in
		// the payload keeps it addressed to the uninstalled app alone.
		return record, true, nil
	case "message.created", "message.changed", "message.unfurled", "message.deleted":
		return prepareAppMessageEvent(ctx, state, origin, authorizations, record)
	case "file.created", "file.shared", "file.unshared":
		return prepareAppFileEvent(ctx, state, origin, authorizations, record)
	case "function_executed":
		return prepareFunctionExecutedEvent(ctx, state, credentialKey, appID, authorizations, record)
	case linkSharedTopic:
		return prepareAppLinkSharedEvent(ctx, state, appID, authorizations, record)
	default:
		if channelID, scoped := eventChannelID(record.Event); scoped && !publicConversationLifecycleEvent(record.Event) {
			authorizations, err = visibleAppAuthorizations(ctx, state, authorizations, channelID)
			if err != nil {
				return events.Record{}, false, err
			}
		}
		return withEventAuthorizations(record, authorizations)
	}
}

// publicConversationLifecycleEvent reports a lifecycle record about a public
// channel. Slack addresses channel_created, channel_rename, channel_archive
// and their kin to the workspace — a freshly created channel has no members
// at all — so the membership filter that guards content-adjacent events must
// not run for them. Private lifecycle records keep the filter: group_rename
// to a non-member would leak the room's existence and name.
func publicConversationLifecycleEvent(event events.Event) bool {
	switch event.Topic {
	case "conversation.created", "conversation.renamed", "conversation.archived", "conversation.unarchived", "conversation.deleted":
	default:
		return false
	}
	delivered, err := events.Deliverable(event)
	if err != nil {
		return false
	}
	isPrivate, ok := delivered.Bool("is_private")
	return ok && !isPrivate
}

func prepareFunctionExecutedEvent(ctx context.Context, state AppEventProjectionStore, credentialKey []byte, appID domain.AppID, authorizations []domain.AppAuthorization, record events.Record) (events.Record, bool, error) {
	var snapshot functionExecutionSnapshot
	if strings.TrimSpace(record.Event.PrivatePayload) == "" ||
		json.Unmarshal([]byte(record.Event.PrivatePayload), &snapshot) != nil ||
		snapshot.AppID == "" || snapshot.FunctionExecutionID == "" || snapshot.WorkflowRunID == "" ||
		len(snapshot.Function) == 0 || len(snapshot.Inputs) == 0 {
		return events.Record{}, false, events.ErrPayloadFieldInvalid
	}
	if snapshot.AppID != appID {
		return record, false, nil
	}
	fields := []events.Field{
		events.String("target_app_id", string(snapshot.AppID)),
		events.JSON("function", string(snapshot.Function)),
		events.JSON("inputs", string(snapshot.Inputs)),
		events.String("function_execution_id", string(snapshot.FunctionExecutionID)),
		events.String("workflow_execution_id", string(snapshot.WorkflowRunID)),
	}
	// Slack sends every function_executed callback an execution-scoped bot
	// token (xwfp-) as bot_access_token: the app calls back with it, and what
	// it posts or opens with it belongs to this execution. It acts as the
	// app's bot, so an app without a bot installation receives none. The
	// credential key is generated at startup whenever it is not configured, so
	// only a unit test that never delivers lacks one.
	if bot, exists := botAuthorization(authorizations); exists && len(credentialKey) == 32 {
		token, err := issueFunctionExecutionToken(ctx, state, credentialKey, bot, snapshot.FunctionExecutionID, functionCallbackID(snapshot.Function), record.Event.CreatedAt)
		if err != nil {
			return events.Record{}, false, err
		}
		fields = append(fields, events.String("bot_access_token", token))
	}
	projected, err := events.New(record.Event.ID, record.Event.WorkspaceID, record.Event.ActorID,
		events.NewPayload("function_executed", fields...), record.Event.CreatedAt)
	if err != nil {
		return events.Record{}, false, err
	}
	projected.Authorizations = record.Event.Authorizations
	record.Event = projected
	return withEventAuthorizations(record, authorizations)
}

// botAuthorization is the app's bot installation among its authorizations.
func botAuthorization(authorizations []domain.AppAuthorization) (domain.AppAuthorization, bool) {
	for _, value := range authorizations {
		if value.TokenType.IsBot() && value.UserID != "" {
			return value, true
		}
	}
	return domain.AppAuthorization{}, false
}

func scopedAppAuthorizations(ctx context.Context, state AppEventProjectionStore, event events.Event, authorizations []domain.AppAuthorization) ([]domain.AppAuthorization, error) {
	required, err := appEventRequiredScopes(ctx, state, event)
	if err != nil {
		return nil, err
	}
	if len(required) == 0 {
		return authorizations, nil
	}
	return filterAppAuthorizations(authorizations, func(value domain.AppAuthorization) bool {
		for _, granted := range value.Scopes {
			for _, wanted := range required {
				if granted == wanted {
					return true
				}
			}
		}
		return false
	}), nil
}

// appEventRequiredScopes is grounded in the pinned Events AsyncAPI
// x-scopes-required entries. Conversation-dependent events select the one
// history/read scope for the actual channel kind rather than accepting a token
// that can read a different class of conversation.
func appEventRequiredScopes(ctx context.Context, state AppEventProjectionStore, event events.Event) ([]string, error) {
	switch {
	case strings.HasPrefix(event.Topic, "file."):
		return []string{"files:read"}, nil
	case strings.HasPrefix(event.Topic, "reaction."):
		return []string{"reactions:read"}, nil
	case strings.HasPrefix(event.Topic, "pin."):
		return []string{"pins:read"}, nil
	case strings.HasPrefix(event.Topic, "star."):
		return []string{"stars:read"}, nil
	case strings.HasPrefix(event.Topic, "emoji."):
		return []string{"emoji:read"}, nil
	case strings.HasPrefix(event.Topic, "usergroup."):
		return []string{"usergroups:read"}, nil
	// The DND check precedes the generic user. prefix: the durable topics are
	// user.dnd_snoozed and friends, and a "dnd." case here matched nothing, so
	// dnd_updated was deliverable on a users:read grant the AsyncAPI does not
	// accept for it.
	case strings.HasPrefix(event.Topic, "user.dnd_"):
		return []string{"dnd:read"}, nil
	case strings.HasPrefix(event.Topic, "user."):
		return []string{"users:read"}, nil
	// team_rename's durable topic is workspace.name_changed; a "team." case
	// here matched nothing, so the event would have required no scope at all.
	case strings.HasPrefix(event.Topic, "workspace."):
		return []string{"team:read"}, nil
	case strings.HasPrefix(event.Topic, "link."):
		return []string{string(auth.ScopeLinksRead)}, nil
	// agent_session_stopped and agent_session_title_changed: the current
	// reference pages require chat:write.
	case strings.HasPrefix(event.Topic, "agent_session."):
		return []string{string(auth.ScopeChatWrite)}, nil
	}
	channelID, scoped := eventChannelID(event)
	if !scoped {
		return nil, nil
	}
	conversation, err := state.GetConversation(ctx, channelID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	switch {
	case strings.HasPrefix(event.Topic, "message."):
		return []string{messageHistoryScope(conversation)}, nil
	case strings.HasPrefix(event.Topic, "conversation."):
		if conversation.Kind.OrPublic() != domain.ConversationTypePublic {
			return []string{"groups:read"}, nil
		}
		return []string{"channels:read"}, nil
	default:
		return nil, nil
	}
}

func messageHistoryScope(conversation domain.Conversation) string {
	switch {
	case conversation.Kind == domain.ConversationTypeIM:
		return "im:history"
	case conversation.Kind == domain.ConversationTypeMPIM:
		return "mpim:history"
	case conversation.Kind == domain.ConversationTypePrivate:
		return "groups:history"
	default:
		return "channels:history"
	}
}

func documentEventTopic(topic string) bool {
	return strings.HasPrefix(topic, "canvas.") || strings.HasPrefix(topic, "list.")
}

// prepareDocumentEvent delivers a canvas's or a list's record only to someone
// who can read it. These records name the document rather than a channel, so
// the channel rule admitted every one of them to every member of the
// workspace: who shared a private canvas with whom, and when anyone edited
// it. A record that names no document (a comment removed by its ID alone) or
// one that no longer exists reaches nobody: it cannot be shown to be
// readable. A canvas edit also carries the ops that made it, which an open
// editor applies so it shows the edit as it happens.
func prepareDocumentEvent(ctx context.Context, state UserEventProjectionStore, userID domain.UserID, record events.Record) (events.Record, bool, error) {
	delivered, err := events.Deliverable(record.Event)
	if err != nil {
		return record, false, nil
	}
	var access domain.AccessLevel
	if strings.HasPrefix(record.Event.Topic, "canvas.") {
		canvasID, idErr := deliveredString(delivered, "canvas_id")
		if idErr != nil {
			return record, false, nil
		}
		grant, accessErr := state.GetCanvasAccess(ctx, domain.CanvasID(canvasID), userID)
		access, err = grant.Access, accessErr
	} else {
		listID, idErr := deliveredString(delivered, "list_id")
		if idErr != nil {
			return record, false, nil
		}
		grant, accessErr := state.GetListAccess(ctx, domain.ListID(listID), userID)
		access, err = grant.Access, accessErr
	}
	if errors.Is(err, store.ErrNotFound) {
		return record, false, nil
	}
	if err != nil {
		return events.Record{}, false, err
	}
	if access.Rank() < domain.AccessRead.Rank() {
		return record, false, nil
	}
	if record.Event.PrivatePayload == "" {
		return record, true, nil
	}
	var change canvasTextChange
	if err := json.Unmarshal([]byte(record.Event.PrivatePayload), &change); err != nil {
		// The text is a convenience for an open editor, which fetches it
		// when a record does not carry it; the record itself still goes.
		change = canvasTextChange{Resync: true}
	}
	body := make(map[string]any, len(delivered.Object)+1)
	for name, value := range delivered.Object {
		body[name] = value
	}
	body["canvas_text"] = change
	return encodeProjectedEvent(record, body)
}

func userCanSeeChannelEvent(ctx context.Context, state UserEventProjectionStore, userID domain.UserID, event events.Event) (bool, error) {
	channelID, scoped := eventChannelID(event)
	if !scoped {
		return true, nil
	}
	if publicConversationLifecycleEvent(event) {
		return true, nil
	}
	member, err := state.IsConversationMember(ctx, channelID, userID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	return member, err
}

// eventChannelID recognizes the common durable channel_id routing field. A
// malformed or legacy payload is left to the established transport policy,
// which logs and consumes it; projection must not turn that diagnostic path
// into a transient storage failure.
func eventChannelID(event events.Event) (domain.ConversationID, bool) {
	delivered, err := events.Deliverable(event)
	if err != nil {
		return "", false
	}
	value, ok := delivered.Field("channel_id")
	value = strings.TrimSpace(value)
	return domain.ConversationID(value), ok && value != ""
}

// A mention is independent of channel history. Resolve the real message and
// membership first. A bot with only app_mentions:read must never acquire a
// message callback, even when a user of the same app has a history grant.
func prepareNewAppMessage(ctx context.Context, state AppEventProjectionStore, origin string, authorizations []domain.AppAuthorization, record events.Record) (events.Record, bool, error) {
	snapshot, found, err := decodeMessageEventSnapshot(record.Event)
	if err != nil {
		return events.Record{}, false, err
	}
	message := snapshot.Current
	if !found {
		delivered, err := events.Deliverable(record.Event)
		if err != nil {
			// The transport classifies malformed journal entries as permanent.
			// Retrying projection here would stall the cursor indefinitely.
			return record, true, nil
		}
		id, err := deliveredString(delivered, "message_id")
		if err != nil {
			// A Slack-shaped payload alone cannot prove channel membership.
			return record, false, nil
		}
		message, err = state.GetMessage(ctx, domain.MessageID(id))
		if errors.Is(err, store.ErrNotFound) {
			return record, false, nil
		}
		if err != nil {
			return events.Record{}, false, err
		}
	}
	if message.WorkspaceID != record.Event.WorkspaceID {
		return record, false, nil
	}
	conversation, err := state.GetConversation(ctx, message.Conversation)
	if errors.Is(err, store.ErrNotFound) {
		return record, false, nil
	}
	if err != nil {
		return events.Record{}, false, err
	}
	history := messageHistoryScope(conversation)
	eligible := make([]domain.AppAuthorization, 0, len(authorizations))
	mentioned, botHistory, anyHistory := false, false, false
	for _, grant := range authorizations {
		reads := slices.Contains(grant.Scopes, history)
		mention := grant.TokenType.IsBot() && conversation.Kind != domain.ConversationTypeIM &&
			slices.Contains(grant.Scopes, string(auth.ScopeAppMentionsRead)) &&
			strings.Contains(message.Text, "<@"+string(grant.UserID)+">")
		if (!reads && !mention) || grant.UserID == "" {
			continue
		}
		member, err := state.IsConversationMember(ctx, message.Conversation, grant.UserID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return events.Record{}, false, err
		}
		if !member {
			continue
		}
		if mention {
			err = requireAppUse(ctx, state, message.WorkspaceID, message.AuthorID, grant.AppID, message.Conversation)
			if errors.Is(err, domain.ErrAppUseRestricted) {
				mention = false
			} else if err != nil {
				return events.Record{}, false, err
			}
		}
		if reads || mention {
			eligible = append(eligible, grant)
			mentioned = mentioned || mention
			anyHistory = anyHistory || reads
			botHistory = botHistory || reads && grant.TokenType.IsBot()
		}
	}
	if len(eligible) == 0 {
		return record, false, nil
	}
	record, _, _ = withEventAuthorizations(record, eligible)
	body, err := appEventMessage(ctx, state, origin, message)
	if err != nil {
		return events.Record{}, false, err
	}
	if !anyHistory {
		body["type"] = "app_mention"
	} else {
		body["channel_type"] = conversation.SlackChannelType()
		if mentioned {
			body["app_mentioned"] = true
			body["exclude_bot_history"] = !botHistory
		}
	}
	return encodeProjectedEvent(record, body)
}

func prepareAppMessageEvent(ctx context.Context, state AppEventProjectionStore, origin string, authorizations []domain.AppAuthorization, record events.Record) (events.Record, bool, error) {
	snapshot, found, err := decodeMessageEventSnapshot(record.Event)
	if err != nil {
		return events.Record{}, false, err
	}
	if !found {
		return record, false, nil
	}
	if snapshot.Current.WorkspaceID != record.Event.WorkspaceID {
		return record, false, nil
	}
	visible, err := visibleAppAuthorizations(ctx, state, authorizations, snapshot.Current.Conversation)
	if err != nil || len(visible) == 0 {
		return record, false, err
	}
	record, _, _ = withEventAuthorizations(record, visible)
	return projectMessageSnapshot(ctx, state, origin, record, snapshot)
}

// messageEventTopic names the records that carry a message snapshot and are
// projected as Slack message events.
func messageEventTopic(topic string) bool {
	switch topic {
	case "message.created", "message.changed", "message.unfurled", "message.deleted":
		return true
	}
	return false
}

func projectMessageSnapshot(ctx context.Context, state any, origin string, record events.Record, snapshot messageEventSnapshot) (events.Record, bool, error) {
	switch record.Event.Topic {
	case "message.changed", "message.unfurled":
		if snapshot.Previous == nil {
			return events.Record{}, false, events.ErrPayloadFieldInvalid
		}
		current, err := appEventMessage(ctx, state, origin, snapshot.Current)
		if err != nil {
			return events.Record{}, false, err
		}
		previous, err := appEventMessage(ctx, state, origin, *snapshot.Previous)
		if err != nil {
			return events.Record{}, false, err
		}
		delete(current, "event_ts")
		delete(previous, "event_ts")
		// event_ts is when the change was journalled; the `edited` sub-object
		// is what the message itself records. They used to be the same
		// derived value, so a replayed event reported its replay instant as
		// the edit time. appEventMessage now carries `edited` from the
		// message; this only supplies the envelope's own timestamp.
		editedAt := string(domain.NewMessageTimestamp(record.Event.CreatedAt))
		// An attached unfurl changes the message without editing it, so it
		// gains no edited stamp.
		if _, recorded := current["edited"]; !recorded && record.Event.Topic == "message.changed" {
			current["edited"] = map[string]any{"user": record.Event.ActorID, "ts": editedAt}
		}
		// The outer ts is the change's own timestamp, as Slack sends it; the
		// edited message's ts is inside `message`.
		body := map[string]any{
			"type": "message", "subtype": "message_changed", "hidden": true,
			"channel": snapshot.Current.Conversation, "ts": editedAt,
			"event_ts": editedAt, "message": current, "previous_message": previous,
		}
		if err := setChannelType(ctx, state, body, snapshot.Current.Conversation); err != nil {
			return events.Record{}, false, err
		}
		return encodeProjectedEvent(record, body)
	case "message.deleted":
		if snapshot.Previous == nil {
			return events.Record{}, false, events.ErrPayloadFieldInvalid
		}
		previous, err := appEventMessage(ctx, state, origin, *snapshot.Previous)
		if err != nil {
			return events.Record{}, false, err
		}
		delete(previous, "event_ts")
		deletedAt := string(domain.NewMessageTimestamp(record.Event.CreatedAt))
		body := map[string]any{
			"type": "message", "subtype": "message_deleted", "hidden": true,
			"channel":    snapshot.Previous.Conversation,
			"deleted_ts": string(domain.NewMessageTimestamp(snapshot.Previous.CreatedAt)),
			"ts":         deletedAt, "event_ts": deletedAt, "previous_message": previous,
		}
		if err := setChannelType(ctx, state, body, snapshot.Previous.Conversation); err != nil {
			return events.Record{}, false, err
		}
		return encodeProjectedEvent(record, body)
	default:
		body, err := appEventMessage(ctx, state, origin, snapshot.Current)
		if err != nil {
			return events.Record{}, false, err
		}
		if err := setChannelType(ctx, state, body, snapshot.Current.Conversation); err != nil {
			return events.Record{}, false, err
		}
		return encodeProjectedEvent(record, body)
	}
}

type conversationReader interface {
	GetConversation(context.Context, domain.ConversationID) (domain.Conversation, error)
}

// setChannelType adds the Events API channel_type to an outer message event.
// AppEventProjectionStore always reads conversations; a narrower projection
// store that cannot leaves the field out. A conversation that has since
// disappeared leaves it out too rather than failing delivery.
func setChannelType(ctx context.Context, state any, body map[string]any, conversationID domain.ConversationID) error {
	conversations, ok := state.(conversationReader)
	if !ok {
		return nil
	}
	conversation, err := conversations.GetConversation(ctx, conversationID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	body["channel_type"] = conversation.SlackChannelType()
	return nil
}

func appEventMessage(ctx context.Context, state any, origin string, message domain.Message) (map[string]any, error) {
	timestamp := string(domain.NewMessageTimestamp(message.CreatedAt))
	body := map[string]any{
		"type": "message", "channel": message.Conversation, "user": message.AuthorID,
		"text": message.Text, "ts": timestamp, "event_ts": timestamp,
	}
	if !message.EditedAt.IsZero() {
		body["edited"] = map[string]any{"user": message.EditedBy, "ts": string(domain.NewMessageTimestamp(message.EditedAt))}
	}
	if message.Subtype != "" {
		body["subtype"] = string(message.Subtype)
	}
	if message.ThreadTimestamp != "" {
		body["thread_ts"] = message.ThreadTimestamp
	}
	if message.AppID != "" {
		body["app_id"] = message.AppID
	}
	if bot := message.PostingBot(); bot != "" {
		body["bot_id"] = bot
	}
	if message.Blocks != "" {
		body["blocks"] = json.RawMessage(message.Blocks)
	}
	if message.Attachments != "" && message.Attachments != "[]" {
		body["attachments"] = json.RawMessage(message.Attachments)
	}
	if message.Metadata != "" {
		body["metadata"] = json.RawMessage(message.Metadata)
	}
	if len(message.Files) > 0 {
		files := make([]map[string]any, 0, len(message.Files))
		for _, file := range message.Files {
			files = append(files, appEventFile(origin, file))
		}
		body["subtype"] = "file_share"
		body["upload"] = true
		body["files"] = files
	}
	return body, nil
}

func encodeProjectedEvent(record events.Record, body map[string]any) (events.Record, bool, error) {
	encoded, err := json.Marshal(body)
	if err != nil {
		return events.Record{}, false, err
	}
	record.Event.Payload = string(encoded)
	return record, true, nil
}

func prepareAppFileEvent(ctx context.Context, state AppEventProjectionStore, origin string, authorizations []domain.AppAuthorization, record events.Record) (events.Record, bool, error) {
	snapshot, snapshotted, err := decodeFileEventSnapshot(record.Event)
	if err != nil {
		return events.Record{}, false, err
	}
	if snapshotted {
		if snapshot.File.WorkspaceID != record.Event.WorkspaceID {
			return record, false, nil
		}
		authorizations, err = visibleFileAuthorizations(ctx, state, authorizations, snapshot)
		if err != nil || len(authorizations) == 0 {
			return record, false, err
		}
		record, _, _ = withEventAuthorizations(record, authorizations)
		body := map[string]any{"file_id": snapshot.File.ID, "file": map[string]any{"id": snapshot.File.ID}}
		switch record.Event.Topic {
		case "file.shared":
			body["type"] = "file_shared"
			body["channel_id"] = snapshot.ChannelID
			body["user_id"] = snapshot.UserID
			body["event_ts"] = string(domain.NewMessageTimestamp(record.Event.CreatedAt))
		case "file.unshared":
			body["type"] = "file_unshared"
		default:
			body = map[string]any{"type": "file_created", "file": appEventFile(origin, snapshot.File), "event_ts": string(domain.NewMessageTimestamp(record.Event.CreatedAt))}
		}
		return encodeProjectedEvent(record, body)
	}
	delivered, err := events.Deliverable(record.Event)
	if err != nil {
		return record, true, nil
	}
	fileID, err := deliveredString(delivered, "file_id")
	if err != nil {
		return record, true, nil
	}
	file, err := state.GetFile(ctx, domain.FileID(fileID))
	if errors.Is(err, store.ErrNotFound) {
		return record, false, nil
	}
	if err != nil {
		return events.Record{}, false, err
	}
	if file.WorkspaceID != record.Event.WorkspaceID {
		return record, false, nil
	}
	authorizations, err = visibleFileAuthorizations(ctx, state, authorizations, fileEventSnapshot{File: file})
	if err != nil {
		return events.Record{}, false, err
	}
	if len(authorizations) == 0 {
		return record, false, nil
	}
	record, _, _ = withEventAuthorizations(record, authorizations)
	body := map[string]any{"type": "file_created", "file": appEventFile(origin, file), "event_ts": string(domain.NewMessageTimestamp(record.Event.CreatedAt))}
	encoded, err := json.Marshal(body)
	if err != nil {
		return events.Record{}, false, err
	}
	record.Event.Payload = string(encoded)
	return record, true, nil
}

func visibleFileAuthorizations(ctx context.Context, state AppEventProjectionStore, authorizations []domain.AppAuthorization, snapshot fileEventSnapshot) ([]domain.AppAuthorization, error) {
	channels := snapshot.File.SharedChannels
	if snapshot.ChannelID != "" {
		channels = append(append([]domain.ConversationID(nil), channels...), snapshot.ChannelID)
	}
	result := make([]domain.AppAuthorization, 0, len(authorizations))
	for _, authorization := range authorizations {
		if authorization.UserID == "" {
			continue
		}
		if snapshot.File.Uploader == authorization.UserID {
			result = append(result, authorization)
			continue
		}
		for _, conversationID := range channels {
			member, err := state.IsConversationMember(ctx, conversationID, authorization.UserID)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return nil, err
			}
			if member {
				result = append(result, authorization)
				break
			}
		}
	}
	return result, nil
}

func visibleAppAuthorizations(ctx context.Context, state AppEventProjectionStore, authorizations []domain.AppAuthorization, conversationID domain.ConversationID) ([]domain.AppAuthorization, error) {
	result := make([]domain.AppAuthorization, 0, len(authorizations))
	for _, authorization := range authorizations {
		if authorization.UserID == "" {
			continue
		}
		member, err := state.IsConversationMember(ctx, conversationID, authorization.UserID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		if member {
			result = append(result, authorization)
		}
	}
	return result, nil
}

func filterAppAuthorizations(authorizations []domain.AppAuthorization, keep func(domain.AppAuthorization) bool) []domain.AppAuthorization {
	result := make([]domain.AppAuthorization, 0, len(authorizations))
	for _, authorization := range authorizations {
		if keep(authorization) {
			result = append(result, authorization)
		}
	}
	return result
}

func withEventAuthorizations(record events.Record, authorizations []domain.AppAuthorization) (events.Record, bool, error) {
	if len(authorizations) == 0 {
		return record, false, nil
	}
	record.Event.Authorizations = make([]events.Authorization, 0, len(authorizations))
	for _, authorization := range authorizations {
		record.Event.Authorizations = append(record.Event.Authorizations, events.Authorization{
			TeamID: authorization.WorkspaceID,
			UserID: authorization.UserID,
			IsBot:  authorization.TokenType == "bot",
		})
	}
	return record, true, nil
}

func deliveredString(delivered events.Delivered, name string) (string, error) {
	var value string
	if err := json.Unmarshal(delivered.Object[name], &value); err != nil || strings.TrimSpace(value) == "" {
		return "", events.ErrPayloadFieldInvalid
	}
	return value, nil
}

// appEventFile is the file object an event carries: files.info's own, on the
// deployment's origin, so an app downloads url_private exactly as it would
// from a Web API read.
func appEventFile(origin string, file domain.File) map[string]any {
	return slackobject.File(origin, file)
}
