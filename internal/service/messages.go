package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sameoldchat/sameoldchat/internal/appmanifest"
	"github.com/sameoldchat/sameoldchat/internal/blob"
	"github.com/sameoldchat/sameoldchat/internal/blockkit"
	"github.com/sameoldchat/sameoldchat/internal/domain"
	"github.com/sameoldchat/sameoldchat/internal/events"
	chatapi "github.com/sameoldchat/sameoldchat/internal/modules/chat/api"
	"github.com/sameoldchat/sameoldchat/internal/slackemoji"
	"github.com/sameoldchat/sameoldchat/internal/slackobject"
	"github.com/sameoldchat/sameoldchat/internal/store"
)

type Messages struct {
	Store            store.Store
	Blob             blob.Store
	AppCredentialKey []byte
	AppHTTPClient    *http.Client
	// PublicURL is the deployment's public URL (-auth-public-url), the one
	// origin every URL a service-built event carries is resolved against —
	// the same coordinate the Web API and the web client build on. Empty
	// leaves those URLs origin-relative; see docs/operations.md.
	PublicURL string
}

type conversationInviteFailureReason string

const (
	conversationInviteUserNotFound     conversationInviteFailureReason = "user_not_found"
	conversationInviteSelf             conversationInviteFailureReason = "cant_invite_self"
	conversationInviteAlreadyInChannel conversationInviteFailureReason = "already_in_channel"
	conversationInviteBarriered        conversationInviteFailureReason = "restricted_by_barrier"
)

type conversationInviteFailure struct {
	UserID domain.UserID
	Reason conversationInviteFailureReason
}

type conversationInviteResult struct {
	Conversation domain.Conversation
	Failures     []conversationInviteFailure
	InvitedCount int
}

var _ chatapi.Service = Messages{}

func (m Messages) LookupToken(ctx context.Context, token string) (domain.TokenRecord, error) {
	return m.Store.LookupToken(ctx, token)
}

func (m Messages) LookupAppToken(ctx context.Context, token string) (domain.AppTokenRecord, error) {
	return m.Store.LookupAppToken(ctx, token)
}

// TakeRateToken admits or refuses one Web API call against the key's
// allowance, at this process's clock.
func (m Messages) TakeRateToken(ctx context.Context, key string, allowance domain.RateAllowance) (time.Duration, bool, error) {
	return m.Store.TakeRateToken(ctx, key, allowance, time.Now())
}

func (m Messages) CreateAppInstallation(ctx context.Context, value domain.AppInstallation) error {
	return m.Store.CreateAppInstallation(ctx, value)
}

func (m Messages) ListAppInstallations(ctx context.Context, appID domain.AppID) ([]domain.AppInstallation, error) {
	return m.Store.ListAppInstallations(ctx, appID)
}

func (m Messages) ListAppAuthorizations(ctx context.Context, appID domain.AppID, workspaceID domain.WorkspaceID) ([]domain.AppAuthorization, error) {
	return m.Store.ListAppAuthorizations(ctx, appID, workspaceID)
}

func (m Messages) UninstallApp(ctx context.Context, clientID, clientSecret string, workspaceID domain.WorkspaceID, appID domain.AppID) error {
	client, err := m.Store.GetOAuthClient(ctx, strings.TrimSpace(clientID))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return domain.ErrInvalidOAuthClient
		}
		return err
	}
	if !secretDigestsEqual(client.SecretHash, domain.HashToken(strings.TrimSpace(clientSecret))) {
		return domain.ErrBadOAuthClientSecret
	}
	if client.AppID != appID {
		return domain.ErrOAuthAppMismatch
	}
	return m.uninstallApp(ctx, workspaceID, appID)
}

func (m Messages) uninstallApp(ctx context.Context, workspaceID domain.WorkspaceID, appID domain.AppID) error {
	// The announcement commits with the uninstall. It is target-routed and
	// automatic, and the storage reads carve its topic out of the
	// enabled-installation scope so the app can still receive the one event
	// that explains why everything else stopped.
	announcement, err := newEvent(workspaceID, "", events.NewPayload("app.uninstalled",
		events.String("app_id", string(appID)),
		events.String("target_app_id", string(appID)),
	), time.Now().UTC())
	if err != nil {
		return err
	}
	return m.Store.UninstallApp(ctx, workspaceID, appID, announcement)
}

func (m Messages) ListAppEventsAfter(ctx context.Context, appID domain.AppID, after uint64, limit int) ([]events.Record, error) {
	if limit <= 0 {
		return nil, store.InvalidArgument("event limit must be positive")
	}
	result := make([]events.Record, 0, limit)
	cursor := after
	for len(result) < limit {
		records, err := m.Store.ListAppEventsAfter(ctx, appID, cursor, limit)
		if err != nil {
			return nil, err
		}
		if len(records) == 0 {
			return result, nil
		}
		for _, record := range records {
			cursor = record.Sequence
			prepared, visible, prepareErr := PrepareAppEvent(ctx, m.Store, m.AppCredentialKey, slackobject.Origin(m.PublicURL), appID, record)
			if prepareErr != nil {
				return nil, prepareErr
			}
			if visible {
				result = append(result, prepared)
				if len(result) == limit {
					return result, nil
				}
			}
		}
		if len(records) < limit {
			return result, nil
		}
	}
	return result, nil
}

// ListUserEventsAfter is the journal as one member may see it: records about
// conversations the reader is not in are withheld, and content-bearing records
// are hydrated only after membership is proven. It is the only journal read a
// per-user live stream (SSE, RTM) may be wired to.
//
// The page's Through is the last sequence examined, so a reader that was shown
// nothing still moves past the records it may not see.
func (m Messages) ListUserEventsAfter(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, after uint64, limit int) (events.UserEventPage, error) {
	if limit <= 0 {
		return events.UserEventPage{}, store.InvalidArgument("event limit must be positive")
	}
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return events.UserEventPage{}, err
	}
	page := events.UserEventPage{Records: make([]events.Record, 0, limit), Through: after}
	for len(page.Records) < limit {
		records, err := m.Store.ListEventsAfter(ctx, workspaceID, page.Through, limit)
		if err != nil {
			return events.UserEventPage{}, err
		}
		for _, record := range records {
			prepared, visible, prepareErr := PrepareUserEvent(ctx, m.Store, slackobject.Origin(m.PublicURL), workspaceID, userID, record)
			if prepareErr != nil {
				return events.UserEventPage{}, prepareErr
			}
			page.Through = record.Sequence
			if visible {
				page.Records = append(page.Records, prepared)
				if len(page.Records) == limit {
					return page, nil
				}
			}
		}
		if len(records) < limit {
			return page, nil
		}
	}
	return page, nil
}

// internalAppEventRetry is how long a record waits after a failure on this
// side of the delivery. It is not an attempt, so it has no Slack schedule.
const internalAppEventRetry = 5 * time.Second

// deferAppEvent returns a claimed record after a failure on this side of the
// delivery: the attempt count is untouched and the reason is never sent to the
// app. The release is best effort — if it fails the lease lapses and the
// record is claimed again — and the caller reports the original failure.
func (m Messages) deferAppEvent(ctx context.Context, appID domain.AppID, surface, owner string, sequence uint64, reason string) {
	_ = m.Store.ReleaseAppEvent(ctx, appID, surface, owner, sequence, events.AppEventRelease{
		Reason: reason, RetryAt: time.Now().UTC().Add(internalAppEventRetry), Internal: true,
	})
}

func (m Messages) ClaimAppEvent(ctx context.Context, appID domain.AppID, surface, owner string, lease time.Duration) (events.AppEventClaim, bool, error) {
	for {
		claim, found, err := m.Store.ClaimAppEvent(ctx, appID, surface, owner, lease)
		if err != nil || !found || surface != "socket" {
			return claim, found, err
		}
		record := claim.Record
		prepared, visible, err := PrepareAppEvent(ctx, m.Store, m.AppCredentialKey, slackobject.Origin(m.PublicURL), appID, record)
		if err != nil {
			m.deferAppEvent(ctx, appID, surface, owner, record.Sequence, "event_projection_failed")
			return events.AppEventClaim{}, false, err
		}
		if !visible {
			if err := m.Store.AckAppEvent(ctx, appID, surface, owner, record.Sequence); err != nil {
				return events.AppEventClaim{}, false, err
			}
			continue
		}
		record = prepared
		claim.Record = record
		// The uninstall announcement needs no manifest: it is automatic (no
		// subscription can be consulted — the installation is gone) and
		// SlackEventBodies already applies its target routing. Consulting
		// installedApp here would fail on the disabled installation and park
		// the record in retry forever.
		if record.Event.Topic == "app.uninstalled" {
			bodies, err := events.SlackEventBodies(record, string(appID))
			if err != nil || len(bodies) == 0 {
				if err := m.Store.AckAppEvent(ctx, appID, surface, owner, record.Sequence); err != nil {
					return events.AppEventClaim{}, false, err
				}
				continue
			}
			return claim, true, nil
		}
		snapshot, parsed, err := m.installedApp(ctx, record.Event.WorkspaceID, appID)
		if err != nil {
			m.deferAppEvent(ctx, appID, surface, owner, record.Sequence, "app_configuration_unavailable")
			return events.AppEventClaim{}, false, err
		}
		bodies, err := events.SlackEventBodies(record, string(snapshot.App.ID))
		if err != nil {
			// The Socket Mode handler owns the established malformed-record
			// policy and its operator diagnostics.
			return claim, true, nil
		}
		filtered, err := events.FilterSubscribedSlackEventBodies(ctx, bodies, parsed.BotEvents, parsed.UserEvents, m.Store.GetConversation)
		if err != nil {
			m.deferAppEvent(ctx, appID, surface, owner, record.Sequence, "subscription_filter_failed")
			return events.AppEventClaim{}, false, err
		}
		if len(filtered) != 0 {
			if len(bodies) > 1 {
				claim.SocketCallbacks = filtered
			}
			claim.Record.Event.Authorizations, err = events.SlackEventBodyAuthorizations(filtered[0])
			if err != nil {
				m.deferAppEvent(ctx, appID, surface, owner, record.Sequence, "authorization_filter_failed")
				return events.AppEventClaim{}, false, err
			}
			return claim, true, nil
		}
		if err := m.Store.AckAppEvent(ctx, appID, surface, owner, record.Sequence); err != nil {
			return events.AppEventClaim{}, false, err
		}
	}
}

func (m Messages) AckAppEvent(ctx context.Context, appID domain.AppID, surface, owner string, sequence uint64) error {
	return m.Store.AckAppEvent(ctx, appID, surface, owner, sequence)
}

func (m Messages) ReleaseAppEvent(ctx context.Context, appID domain.AppID, surface, owner string, sequence uint64, release events.AppEventRelease) error {
	return m.Store.ReleaseAppEvent(ctx, appID, surface, owner, sequence, release)
}

func (m Messages) GetSocketModeCursor(ctx context.Context, appID domain.AppID) (uint64, error) {
	return m.Store.GetSocketModeCursor(ctx, appID)
}

func (m Messages) SetSocketModeCursor(ctx context.Context, appID domain.AppID, cursor uint64) error {
	return m.Store.SetSocketModeCursor(ctx, appID, cursor)
}

func (m Messages) CreateSocketModeConnection(ctx context.Context, value domain.SocketModeConnection) error {
	return m.Store.CreateSocketModeConnection(ctx, value)
}

func (m Messages) ConsumeSocketModeConnection(ctx context.Context, id string) (domain.SocketModeConnection, error) {
	return m.Store.ConsumeSocketModeConnection(ctx, id)
}

func (m Messages) RenewSocketModeConnection(ctx context.Context, id string, expiresAt time.Time) error {
	return m.Store.RenewSocketModeConnection(ctx, id, expiresAt)
}

func (m Messages) ReleaseSocketModeConnection(ctx context.Context, id string) error {
	return m.Store.ReleaseSocketModeConnection(ctx, id)
}

func (m Messages) CountSocketModeConnections(ctx context.Context, appID domain.AppID) (int, error) {
	return m.Store.CountSocketModeConnections(ctx, appID)
}

func (m Messages) RecordSocketModeResponse(ctx context.Context, value domain.SocketModeResponse) error {
	return m.Store.RecordSocketModeResponse(ctx, value)
}

func (m Messages) ClaimSocketModeResponses(ctx context.Context, appID domain.AppID, owner string, limit int, lease time.Duration) ([]domain.SocketModeResponse, error) {
	return m.Store.ClaimSocketModeResponses(ctx, appID, owner, limit, lease)
}

func (m Messages) RenewSocketModeResponses(ctx context.Context, owner string, values []domain.SocketModeResponse, lease time.Duration) error {
	return m.Store.RenewSocketModeResponses(ctx, owner, values, lease)
}

func (m Messages) AckSocketModeResponses(ctx context.Context, owner string, values []domain.SocketModeResponse) error {
	return m.Store.AckSocketModeResponses(ctx, owner, values)
}

func (m Messages) ReleaseSocketModeResponses(ctx context.Context, owner string, values []domain.SocketModeResponse, retryAt time.Time) error {
	return m.Store.ReleaseSocketModeResponses(ctx, owner, values, retryAt)
}

func (m Messages) ClaimSocketModeInteraction(ctx context.Context, appID domain.AppID, owner string, lease time.Duration) (domain.SocketModeInteraction, bool, error) {
	return m.Store.ClaimSocketModeInteraction(ctx, appID, owner, lease)
}

func (m Messages) AckSocketModeInteraction(ctx context.Context, appID domain.AppID, envelopeID, owner string) error {
	return m.Store.AckSocketModeInteraction(ctx, appID, envelopeID, owner)
}

func (m Messages) ReleaseSocketModeInteraction(ctx context.Context, appID domain.AppID, envelopeID, owner, reason string, retryAt time.Time) error {
	return m.Store.ReleaseSocketModeInteraction(ctx, appID, envelopeID, owner, reason, retryAt)
}

func (m Messages) RevokeToken(ctx context.Context, token string) error {
	if strings.TrimSpace(token) == "" {
		return store.ErrNotFound
	}
	return m.Store.RevokeToken(ctx, token)
}

func (m Messages) RevokeSession(ctx context.Context, token string) error {
	if strings.TrimSpace(token) == "" {
		return store.ErrNotFound
	}
	return m.Store.RevokeSession(ctx, token)
}

// ResetUserSessions signs a member out. clients narrows it to the web or the
// mobile sessions, as admin.users.session.reset's web_only and mobile_only do;
// see domain.SessionClients for what each ends here.
func (m Messages) ResetUserSessions(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, targetID domain.UserID, clients domain.SessionClients) error {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
		return err
	}
	if !clients.Valid() {
		return store.InvalidArgument("invalid session clients")
	}
	target, err := m.Store.GetUser(ctx, targetID)
	if err != nil || target.WorkspaceID != workspaceID || target.Deleted {
		return store.ErrNotFound
	}
	if !clients.EndsWebSessions() {
		return nil
	}
	event, err := newEvent(workspaceID, actorID, events.NewPayload("user.sessions_reset", events.String("user_id", string(targetID))), time.Now().UTC())
	if err != nil {
		return err
	}
	return m.Store.RevokeUserSessions(ctx, workspaceID, targetID, event)
}

// UserSessions reports one member's live sessions to an administrator. It never
// carries a session token: reviewing who is signed in and ending a session both
// work from the stored hash, and answering with the credential would make the
// review itself a way to impersonate the member.
func (m Messages) UserSessions(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, targetID domain.UserID) ([]domain.WorkspaceSession, error) {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
		return nil, err
	}
	target, err := m.Store.GetUser(ctx, targetID)
	if err != nil || target.WorkspaceID != workspaceID || target.Deleted {
		return nil, store.ErrNotFound
	}
	return m.Store.ListUserSessions(ctx, workspaceID, targetID)
}

// ResetUserSessionsBulk signs several members out at once.
//
// It is not the single reset in a loop with the loop hidden: a member named in
// the request who is not a member of this workspace stops the whole thing
// before anything is revoked, so an administrator acting on a list they pasted
// finds out they were wrong instead of signing out an arbitrary prefix of it.
func (m Messages) ResetUserSessionsBulk(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, targets []domain.UserID, clients domain.SessionClients) error {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
		return err
	}
	if len(targets) == 0 {
		return store.InvalidArgument("at least one member is required")
	}
	if !clients.Valid() {
		return store.InvalidArgument("invalid session clients")
	}
	for _, targetID := range targets {
		target, err := m.Store.GetUser(ctx, targetID)
		if err != nil || target.WorkspaceID != workspaceID || target.Deleted {
			return store.ErrNotFound
		}
	}
	if !clients.EndsWebSessions() {
		return nil
	}
	for _, targetID := range targets {
		event, err := newEvent(workspaceID, actorID, events.NewPayload("user.sessions_reset", events.String("user_id", string(targetID))), time.Now().UTC())
		if err != nil {
			return err
		}
		// A member with no live session is not a failure of the request: they
		// are already signed out, which is what was asked for. That rule lives
		// in the store now, so this reads like every other write.
		if err := m.Store.RevokeUserSessions(ctx, workspaceID, targetID, event); err != nil {
			return err
		}
	}
	return nil
}

func (m Messages) LookupSession(ctx context.Context, token string) (domain.SessionRecord, error) {
	return m.Store.LookupSession(ctx, token)
}

func (m Messages) CreateSession(ctx context.Context, token string, record domain.SessionRecord) error {
	return m.Store.CreateSession(ctx, token, record)
}

func (m Messages) GetAuthMethod(ctx context.Context, workspaceID domain.WorkspaceID, provider string) (domain.AuthMethod, error) {
	return m.Store.GetAuthMethod(ctx, workspaceID, strings.ToLower(strings.TrimSpace(provider)))
}

func (m Messages) SetAuthMethod(ctx context.Context, method domain.AuthMethod) error {
	method.Provider = strings.ToLower(strings.TrimSpace(method.Provider))
	if method.WorkspaceID == "" || method.Provider == "" {
		// A bare errors.New here carried no domain class, so the chat gRPC
		// boundary could only answer codes.Unavailable with fixed text: a caller
		// mistake became "retry, the dependency is down" in the split deployment
		// and an HTTP 503 to the operator. Which sign-in providers a workspace
		// accepts is a workspace setting, which is what ErrInvalidWorkspace names.
		return domain.ErrInvalidWorkspace
	}
	return m.Store.SetAuthMethod(ctx, method)
}

func (m Messages) GetExternalIdentity(ctx context.Context, workspaceID domain.WorkspaceID, provider, subject string) (domain.ExternalIdentity, error) {
	return m.Store.GetExternalIdentity(ctx, workspaceID, strings.ToLower(strings.TrimSpace(provider)), strings.TrimSpace(subject))
}

func (m Messages) CreateExternalIdentity(ctx context.Context, identity domain.ExternalIdentity) error {
	identity.Provider = strings.ToLower(strings.TrimSpace(identity.Provider))
	identity.Subject = strings.TrimSpace(identity.Subject)
	if identity.WorkspaceID == "" || identity.Provider == "" || identity.Subject == "" || identity.UserID == "" {
		// store.ErrInvalidArgument for the same reason as SetAuthMethod above: an
		// unclassified error degrades to codes.Unavailable across the transport.
		return store.ErrInvalidArgument
	}
	return m.Store.CreateExternalIdentity(ctx, identity)
}

func (m Messages) RevokeOIDCSessions(ctx context.Context, workspaceID domain.WorkspaceID, provider, subject, sid, tokenID string, expiresAt time.Time) error {
	provider = strings.ToLower(strings.TrimSpace(provider))
	subject = strings.TrimSpace(subject)
	sid = strings.TrimSpace(sid)
	tokenID = strings.TrimSpace(tokenID)
	if workspaceID == "" || provider == "" || (subject == "" && sid == "") || tokenID == "" || !expiresAt.After(time.Now().UTC()) {
		return store.ErrInvalidArgument
	}
	event, err := newEvent(workspaceID, "", events.NewPayload("user.sessions_revoked_by_oidc", events.String("provider", provider)), time.Now().UTC())
	if err != nil {
		return err
	}
	return m.Store.RevokeOIDCSessions(ctx, workspaceID, provider, subject, sid, tokenID, expiresAt, event)
}

func (m Messages) UploadFile(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, name, title, mimeType, fileType string, size int64, source io.Reader) (domain.File, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return domain.File{}, err
	}
	if m.Blob == nil {
		return domain.File{}, domain.ErrBlobUnavailable
	}
	name = strings.TrimSpace(name)
	title = strings.TrimSpace(title)
	mimeType = strings.TrimSpace(mimeType)
	if name == "" || title == "" || mimeType == "" || size < 0 || source == nil {
		return domain.File{}, domain.ErrInvalidFile
	}
	id, err := domain.NewFileID()
	if err != nil {
		return domain.File{}, err
	}
	// The recorded type is published to every API client as mimetype and
	// filetype, and it decides what a viewer does with the bytes. It may not be
	// a client assertion the bytes contradict.
	mimeType, source, err = resolveUploadContentType(mimeType, source)
	if err != nil {
		return domain.File{}, err
	}
	file := domain.File{ID: id, WorkspaceID: workspaceID, Uploader: userID, Name: name, Title: title, MIMEType: mimeType, FileType: strings.TrimSpace(fileType), BlobKey: string(workspaceID) + "/" + string(id), Size: size, CreatedAt: time.Now().UTC()}
	if _, err := m.Blob.Put(ctx, file.BlobKey, size, source); err != nil {
		if errors.Is(err, blob.ErrUnavailable) {
			return domain.File{}, domain.ErrBlobUnavailable
		}
		return domain.File{}, err
	}
	event, err := fileEventAt(workspaceID, userID, "file.created", file, "", file.CreatedAt)
	if err != nil {
		cleanupErr := m.Blob.Delete(context.Background(), file.BlobKey)
		if cleanupErr != nil {
			return domain.File{}, errors.Join(err, fmt.Errorf("blob cleanup: %w", cleanupErr))
		}
		return domain.File{}, err
	}
	if err := m.Store.CreateFile(ctx, file, event); err != nil {
		cleanupErr := m.Blob.Delete(context.Background(), file.BlobKey)
		if cleanupErr != nil {
			return domain.File{}, fmt.Errorf("create file: %w; blob cleanup: %v", err, cleanupErr)
		}
		return domain.File{}, err
	}
	return file, nil
}

func (m Messages) FileInfo(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, fileID domain.FileID) (domain.File, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return domain.File{}, err
	}
	file, err := m.Store.GetFile(ctx, fileID)
	if err != nil || file.WorkspaceID != workspaceID {
		return domain.File{}, store.ErrNotFound
	}
	if err := m.authorizeFileAccess(ctx, userID, file); err != nil {
		return domain.File{}, err
	}
	shares, err := m.Store.ListFileShares(ctx, file.ID)
	if err != nil {
		return domain.File{}, err
	}
	// A share names a message and a conversation, so the reader sees only the
	// shares in public channels and conversations they belong to.
	membership := make(map[domain.ConversationID]bool)
	for _, share := range shares {
		if share.Private {
			member, known := membership[share.Conversation]
			if !known {
				member, err = m.Store.IsConversationMember(ctx, share.Conversation, userID)
				if err != nil && !errors.Is(err, store.ErrNotFound) {
					return domain.File{}, err
				}
				membership[share.Conversation] = member
			}
			if !member {
				continue
			}
		}
		file.Shares = append(file.Shares, share)
	}
	if err := m.summarizeShareThreads(ctx, file.Shares); err != nil {
		return domain.File{}, err
	}
	return file, nil
}

// summarizeShareThreads fills each share's thread summary, as Slack's shares
// entry carries reply_count, reply_users and latest_reply for a sharing
// message that has replies. A reply cannot start a thread, so only
// top-level shares are asked about.
func (m Messages) summarizeShareThreads(ctx context.Context, shares []domain.FileShare) error {
	parents := map[domain.ConversationID][]domain.MessageTimestamp{}
	for _, share := range shares {
		if share.ThreadTimestamp == "" {
			parents[share.Conversation] = append(parents[share.Conversation], share.Timestamp)
		}
	}
	summaries := make(map[domain.ConversationID]map[domain.MessageTimestamp]domain.ThreadSummary, len(parents))
	for conversation, timestamps := range parents {
		found, err := m.Store.ThreadSummaries(ctx, conversation, timestamps)
		if err != nil {
			return err
		}
		summaries[conversation] = found
	}
	for i := range shares {
		if shares[i].ThreadTimestamp != "" {
			continue
		}
		summary := summaries[shares[i].Conversation][shares[i].Timestamp]
		shares[i].ReplyCount, shares[i].ReplyUsers, shares[i].LatestReply = summary.ReplyCount, summary.Participants, summary.LastReplyAt
	}
	return nil
}

func (m Messages) OpenFile(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, fileID domain.FileID) (domain.File, io.ReadCloser, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return domain.File{}, nil, err
	}
	if m.Blob == nil {
		return domain.File{}, nil, domain.ErrBlobUnavailable
	}
	file, err := m.Store.GetFile(ctx, fileID)
	if err != nil || file.WorkspaceID != workspaceID {
		return domain.File{}, nil, store.ErrNotFound
	}
	if err := m.authorizeFileAccess(ctx, userID, file); err != nil {
		return domain.File{}, nil, err
	}
	object, reader, err := m.Blob.Open(ctx, file.BlobKey)
	if err != nil {
		if errors.Is(err, blob.ErrUnavailable) {
			return domain.File{}, nil, domain.ErrBlobUnavailable
		}
		return domain.File{}, nil, err
	}
	if object.Size != file.Size {
		closeErr := reader.Close()
		return domain.File{}, nil, errors.Join(errors.New("blob size does not match file metadata"), closeErr)
	}
	return file, reader, nil
}

func (m Messages) authorizeFileAccess(ctx context.Context, userID domain.UserID, file domain.File) error {
	if file.Uploader == userID {
		return nil
	}
	for _, conversationID := range file.SharedChannels {
		conversation, err := m.Store.GetConversation(ctx, conversationID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			return err
		}
		if conversation.WorkspaceID != file.WorkspaceID {
			continue
		}
		if !conversation.PrivateFlag() {
			return nil
		}
		member, err := m.Store.IsConversationMember(ctx, conversationID, userID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if member {
			return nil
		}
	}
	// A file attached to a list item carries no conversation share, so the loop
	// above never grants it. Its readers are the list's readers: resolve that
	// through the store join rather than duplicating list-grant logic here.
	readable, err := m.Store.FileReadableViaListItem(ctx, file.WorkspaceID, userID, file.ID)
	if err != nil {
		return err
	}
	if readable {
		return nil
	}
	// A file a member attached in an app's modal (file_input) is shared
	// nowhere; the app's bot reads it through the grant it received with the
	// submission.
	readable, err = m.Store.FileReadableViaGrant(ctx, file.WorkspaceID, userID, file.ID)
	if err != nil {
		return err
	}
	if readable {
		return nil
	}
	return store.ErrNotFound
}

func (m Messages) DeleteFile(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, fileID domain.FileID) error {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return err
	}
	file, err := m.Store.GetFile(ctx, fileID)
	if err != nil || file.WorkspaceID != workspaceID || file.Uploader != userID {
		return store.ErrNotFound
	}
	now := time.Now().UTC()
	blobDelete, err := newEvent(workspaceID, userID, events.BlobKey(events.FileBlobDeleteTopic, file.BlobKey), now)
	if err != nil {
		return err
	}
	// file_deleted commits with the deletion, so a subscriber can never see
	// the announcement without the tombstone or the tombstone without it.
	deleted, err := newEvent(workspaceID, userID, events.NewPayload("file.deleted", events.String("file_id", string(fileID))), now)
	if err != nil {
		return err
	}
	return m.Store.DeleteFile(ctx, fileID, blobDelete, deleted)
}

// FileDescriptionLimit bounds a description. It is generous enough for the
// sentence or two a useful alt text is and short enough that the field cannot
// become a second message body, which is the failure mode of an unbounded
// description: readers start putting content there that only some of them see.
const FileDescriptionLimit = 1000

// SetFileDescription records what an image is, in words. Only the uploader may
// write it, matching deletion: the description is presented as the uploader's
// account of their own file, and a description anyone could rewrite would be a
// caption instead.
//
// An empty description is accepted, because removing one is the only way to
// correct a description that was wrong.
func (m Messages) SetFileDescription(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, fileID domain.FileID, description string) error {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return err
	}
	description = strings.TrimSpace(description)
	if fileID == "" || utf8.RuneCountInString(description) > FileDescriptionLimit {
		return domain.ErrInvalidFile
	}
	event, err := newEvent(workspaceID, userID, events.NewPayload("file.description_changed",
		events.String("file_id", string(fileID)),
	), time.Now().UTC())
	if err != nil {
		return err
	}
	return m.Store.SetFileDescription(ctx, workspaceID, fileID, userID, description, event)
}

func (m Messages) DeleteFileComment(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, fileID domain.FileID, commentID domain.FileCommentID) error {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return err
	}
	if fileID == "" || commentID == "" {
		return domain.ErrInvalidFile
	}
	event, err := newEvent(workspaceID, userID, events.NewPayload("file.comment_deleted", events.String("file_id", string(fileID)), events.String("comment_id", string(commentID))), time.Now().UTC())
	if err != nil {
		return err
	}
	return m.Store.DeleteFileComment(ctx, workspaceID, fileID, commentID, event)
}

func (m Messages) ShareFilePublic(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, fileID domain.FileID) (domain.File, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return domain.File{}, err
	}
	file, err := m.Store.GetFile(ctx, fileID)
	if err != nil || file.WorkspaceID != workspaceID {
		return domain.File{}, store.ErrNotFound
	}
	if file.PublicToken == "" {
		token, err := domain.PublicID("pub_")
		if err != nil {
			return domain.File{}, err
		}
		event, err := newEvent(workspaceID, userID, events.NewPayload("file.public_shared", events.String("file_id", string(fileID)), events.String("user_id", string(userID))), time.Now().UTC())
		if err != nil {
			return domain.File{}, err
		}
		if err := m.Store.ShareFilePublic(ctx, workspaceID, fileID, token, event); err != nil {
			return domain.File{}, err
		}
		file.PublicToken = token
	}
	return file, nil
}

func (m Messages) RevokeFilePublic(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, fileID domain.FileID) (domain.File, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return domain.File{}, err
	}
	file, err := m.Store.GetFile(ctx, fileID)
	if err != nil || file.WorkspaceID != workspaceID {
		return domain.File{}, store.ErrNotFound
	}
	if file.PublicToken != "" {
		event, err := newEvent(workspaceID, userID, events.NewPayload("file.public_revoked", events.String("file_id", string(fileID))), time.Now().UTC())
		if err != nil {
			return domain.File{}, err
		}
		if err := m.Store.RevokeFilePublic(ctx, workspaceID, fileID, event); err != nil {
			return domain.File{}, err
		}
		file.PublicToken = ""
	}
	return file, nil
}

func (m Messages) OpenPublicFile(ctx context.Context, token string) (domain.File, io.ReadCloser, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return domain.File{}, nil, store.ErrNotFound
	}
	if m.Blob == nil {
		return domain.File{}, nil, domain.ErrBlobUnavailable
	}
	file, err := m.Store.GetPublicFile(ctx, token)
	if err != nil {
		return domain.File{}, nil, err
	}
	_, reader, err := m.Blob.Open(ctx, file.BlobKey)
	if err != nil {
		if errors.Is(err, blob.ErrUnavailable) {
			return domain.File{}, nil, domain.ErrBlobUnavailable
		}
		return domain.File{}, nil, err
	}
	return file, reader, nil
}

func (m Messages) Files(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, request domain.PageRequest) (domain.FilePage, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return domain.FilePage{}, err
	}
	return m.Store.ListVisibleFiles(ctx, workspaceID, userID, request)
}

func (m Messages) AddRemoteFile(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, value domain.RemoteFile) (domain.RemoteFile, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return domain.RemoteFile{}, err
	}
	value.WorkspaceID = workspaceID
	value.ExternalID = strings.TrimSpace(value.ExternalID)
	value.Title = strings.Join(strings.Fields(strings.TrimSpace(value.Title)), " ")
	value.FileType = strings.TrimSpace(value.FileType)
	value.ExternalURL = strings.TrimSpace(value.ExternalURL)
	value.PreviewImage = strings.TrimSpace(value.PreviewImage)
	if value.ExternalID == "" || value.Title == "" || len(value.ExternalID) > 255 || len(value.Title) > 255 || len(value.FileType) > 100 || len(value.ExternalURL) > 2048 || len(value.PreviewImage) > 2048 || len(value.IndexableContents) > 1<<20 {
		return domain.RemoteFile{}, domain.ErrInvalidRemoteFile
	}
	parsed, err := url.ParseRequestURI(value.ExternalURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return domain.RemoteFile{}, domain.ErrInvalidRemoteFile
	}
	if value.PreviewImage != "" {
		preview, previewErr := url.ParseRequestURI(value.PreviewImage)
		if previewErr != nil || (preview.Scheme != "http" && preview.Scheme != "https") || preview.Host == "" {
			return domain.RemoteFile{}, domain.ErrInvalidRemoteFile
		}
	}
	value.ID, err = domain.NewFileID()
	if err != nil {
		return domain.RemoteFile{}, err
	}
	// A remote file's creation instant is whole seconds: the SQL profiles
	// store it so and the file object reports it so. Keeping the fraction in
	// memory made files.remote.list's inclusive ts_from/ts_to bounds disagree
	// between profiles for a bound inside the creation second.
	value.CreatedAt = time.Now().UTC().Truncate(time.Second)
	event, err := newEvent(workspaceID, userID, events.NewPayload("remote_file.created", events.String("file_id", string(value.ID)), events.String("external_id", value.ExternalID)), value.CreatedAt)
	if err != nil {
		return domain.RemoteFile{}, err
	}
	if err := m.Store.AddRemoteFile(ctx, value, event); err != nil {
		if errors.Is(err, store.ErrAlreadyExists) {
			return domain.RemoteFile{}, store.ErrAlreadyExists
		}
		return domain.RemoteFile{}, err
	}
	return value, nil
}

func (m Messages) RemoteFileInfo(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, lookup domain.RemoteFileLookup) (domain.RemoteFile, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return domain.RemoteFile{}, err
	}
	lookup.ID = domain.FileID(strings.TrimSpace(string(lookup.ID)))
	lookup.ExternalID = strings.TrimSpace(lookup.ExternalID)
	if !lookup.Valid() {
		return domain.RemoteFile{}, domain.ErrInvalidRemoteFile
	}
	return m.Store.GetRemoteFile(ctx, workspaceID, lookup)
}

func (m Messages) RemoteFiles(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, filter domain.RemoteFileFilter, request domain.PageRequest) (domain.RemoteFilePage, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return domain.RemoteFilePage{}, err
	}
	return m.Store.ListRemoteFiles(ctx, workspaceID, filter, request)
}

func (m Messages) RemoveRemoteFile(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, lookup domain.RemoteFileLookup) error {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return err
	}
	lookup.ID = domain.FileID(strings.TrimSpace(string(lookup.ID)))
	lookup.ExternalID = strings.TrimSpace(lookup.ExternalID)
	if !lookup.Valid() {
		return domain.ErrInvalidRemoteFile
	}
	event, err := newEvent(workspaceID, userID, events.NewPayload("remote_file.removed", events.String("file_id", string(lookup.ID)), events.String("external_id", lookup.ExternalID)), time.Now().UTC())
	if err != nil {
		return err
	}
	return m.Store.RemoveRemoteFile(ctx, workspaceID, lookup, event)
}

func (m Messages) ShareRemoteFile(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, lookup domain.RemoteFileLookup, channels []domain.ConversationID) (domain.RemoteFile, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return domain.RemoteFile{}, err
	}
	lookup.ID = domain.FileID(strings.TrimSpace(string(lookup.ID)))
	lookup.ExternalID = strings.TrimSpace(lookup.ExternalID)
	if !lookup.Valid() {
		return domain.RemoteFile{}, domain.ErrInvalidRemoteFile
	}
	channels, err := normalizeRemoteFileChannels(channels)
	if err != nil {
		return domain.RemoteFile{}, err
	}
	event, err := newEvent(workspaceID, userID, events.NewPayload("remote_file.shared", events.String("file_id", string(lookup.ID)), events.String("external_id", lookup.ExternalID), events.Strings("channel_ids", conversationIDStrings(channels))), time.Now().UTC())
	if err != nil {
		return domain.RemoteFile{}, err
	}
	return m.Store.SetRemoteFileShares(ctx, workspaceID, lookup, channels, event)
}

func (m Messages) UpdateRemoteFile(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, update domain.RemoteFileUpdate) (domain.RemoteFile, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return domain.RemoteFile{}, err
	}
	update.Lookup.ID = domain.FileID(strings.TrimSpace(string(update.Lookup.ID)))
	update.Lookup.ExternalID = strings.TrimSpace(update.Lookup.ExternalID)
	if !update.Lookup.Valid() || !(update.SetTitle || update.SetFileType || update.SetExternalURL || update.SetPreviewImage || update.SetIndexableData) {
		return domain.RemoteFile{}, domain.ErrInvalidRemoteFile
	}
	value, err := m.Store.GetRemoteFile(ctx, workspaceID, update.Lookup)
	if err != nil {
		return domain.RemoteFile{}, err
	}
	if update.SetTitle {
		value.Title = strings.Join(strings.Fields(strings.TrimSpace(update.Title)), " ")
		if value.Title == "" || len(value.Title) > 255 {
			return domain.RemoteFile{}, domain.ErrInvalidRemoteFile
		}
	}
	if update.SetFileType {
		value.FileType = strings.TrimSpace(update.FileType)
		if len(value.FileType) > 100 {
			return domain.RemoteFile{}, domain.ErrInvalidRemoteFile
		}
	}
	if update.SetExternalURL {
		value.ExternalURL = strings.TrimSpace(update.ExternalURL)
		if !validRemoteFileURL(value.ExternalURL, 2048) {
			return domain.RemoteFile{}, domain.ErrInvalidRemoteFile
		}
	}
	if update.SetPreviewImage {
		value.PreviewImage = strings.TrimSpace(update.PreviewImage)
		if value.PreviewImage != "" && !validRemoteFileURL(value.PreviewImage, 2048) {
			return domain.RemoteFile{}, domain.ErrInvalidRemoteFile
		}
	}
	if update.SetIndexableData {
		if len(update.IndexableContents) > 1<<20 {
			return domain.RemoteFile{}, domain.ErrInvalidRemoteFile
		}
		value.IndexableContents = update.IndexableContents
	}
	event, err := newEvent(workspaceID, userID, events.NewPayload("remote_file.updated", events.String("file_id", string(value.ID)), events.String("external_id", value.ExternalID)), time.Now().UTC())
	if err != nil {
		return domain.RemoteFile{}, err
	}
	return m.Store.UpdateRemoteFile(ctx, workspaceID, value, event)
}

func validRemoteFileURL(value string, maxLength int) bool {
	if value == "" || len(value) > maxLength {
		return false
	}
	parsed, err := url.ParseRequestURI(value)
	return err == nil && (parsed.Scheme == "http" || parsed.Scheme == "https") && parsed.Host != ""
}

func normalizeRemoteFileChannels(values []domain.ConversationID) ([]domain.ConversationID, error) {
	seen := make(map[domain.ConversationID]struct{}, len(values))
	result := make([]domain.ConversationID, 0, len(values))
	for _, value := range values {
		value = domain.ConversationID(strings.TrimSpace(string(value)))
		if value == "" {
			return nil, domain.ErrInvalidRemoteFile
		}
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	if len(result) == 0 || len(result) > 100 {
		return nil, domain.ErrInvalidRemoteFile
	}
	sort.Slice(result, func(i, j int) bool { return result[i] < result[j] })
	return result, nil
}

func (m Messages) Search(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, query string, request domain.PageRequest) (domain.MessagePage, error) {
	return m.SearchMessages(ctx, workspaceID, userID, domain.MessageSearchRequest{Query: query, Page: request})
}

func (m Messages) SearchMessages(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, request domain.MessageSearchRequest) (domain.MessagePage, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return domain.MessagePage{}, err
	}
	request.Query = strings.TrimSpace(request.Query)
	if request.Query == "" || utf8.RuneCountInString(request.Query) > 500 {
		return domain.MessagePage{}, domain.ErrInvalidSearch
	}
	sortOrder, direction, err := domain.NormalizeSearchOrder(string(request.Sort), string(request.Direction))
	if err != nil {
		return domain.MessagePage{}, domain.ErrInvalidSearch
	}
	parsed, err := parseSearchQuery(request.Query, m.searchClockFor(ctx, workspaceID, userID))
	if err != nil {
		return domain.MessagePage{}, domain.ErrInvalidSearch
	}
	search := domain.MessageSearch{
		Terms: parsed.terms, ExcludedTerms: parsed.excludedTerms,
		After: parsed.after, Before: parsed.before,
		ThreadOnly: parsed.threadOnly, HasFiles: parsed.hasFiles,
		HasPins: parsed.hasPins, HasReactions: parsed.hasReactions, ReactionName: parsed.reactionName, HasLink: parsed.hasLink,
		Sort: sortOrder, Direction: direction, Page: request.Page,
	}
	search.Page.Descending = direction == domain.SearchDirectionDescending
	conversation, match, err := m.searchConversation(ctx, workspaceID, userID, request.Conversation, parsed.conversation)
	if err != nil || !match {
		return domain.MessagePage{}, err
	}
	search.Conversation = conversation
	if parsed.excludedConversation != "" {
		search.ExcludedConversation = m.resolveSearchConversation(ctx, workspaceID, userID, parsed.excludedConversation)
	}
	if parsed.author != "" {
		search.Author = m.resolveSearchUser(ctx, workspaceID, userID, parsed.author)
	}
	if parsed.excludedAuthor != "" {
		search.ExcludedAuthor = m.resolveSearchUser(ctx, workspaceID, userID, parsed.excludedAuthor)
	}
	if parsed.withUser != "" {
		search.WithUser = m.resolveSearchUser(ctx, workspaceID, userID, parsed.withUser)
	}
	if parsed.saved {
		search.SavedBy = userID
	}
	if request.OnlyMyChannels {
		search.MemberOf = userID
	}
	search.ExcludeAutomations = request.ExcludeAutomations
	return m.Store.SearchMessages(ctx, workspaceID, userID, search)
}

func (m Messages) SearchFiles(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, request domain.FileSearchRequest) (domain.FilePage, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return domain.FilePage{}, err
	}
	request.Query = strings.TrimSpace(request.Query)
	if request.Query == "" || utf8.RuneCountInString(request.Query) > 500 || request.Count <= 0 || request.Count > 100 || request.Page <= 0 || request.Page > 100 {
		return domain.FilePage{}, domain.ErrInvalidSearch
	}
	sortOrder, direction, err := domain.NormalizeSearchOrder(string(request.Sort), string(request.Direction))
	if err != nil {
		return domain.FilePage{}, domain.ErrInvalidSearch
	}
	parsed, err := parseSearchQuery(request.Query, m.searchClockFor(ctx, workspaceID, userID))
	if err != nil {
		return domain.FilePage{}, domain.ErrInvalidSearch
	}
	search := domain.FileSearch{
		Terms: parsed.terms, ExcludedTerms: parsed.excludedTerms,
		FileType: parsed.fileType, After: parsed.after, Before: parsed.before,
		Sort: sortOrder, Direction: direction, Count: request.Count, Page: request.Page,
	}
	conversation, match, err := m.searchConversation(ctx, workspaceID, userID, request.Conversation, parsed.conversation)
	if err != nil || !match {
		return domain.FilePage{}, err
	}
	search.Conversation = conversation
	if parsed.author != "" {
		search.Uploader = m.resolveSearchUser(ctx, workspaceID, userID, parsed.author)
	}
	if parsed.excludedAuthor != "" {
		search.ExcludedUploader = m.resolveSearchUser(ctx, workspaceID, userID, parsed.excludedAuthor)
	}
	if parsed.excludedConversation != "" {
		search.ExcludedConversation = m.resolveSearchConversation(ctx, workspaceID, userID, parsed.excludedConversation)
	}
	// Slack finds an app's remote files beside hosted ones, by their title
	// and the indexable contents the app gave. The two are kept apart, so the
	// page is merged here: the first page*count of each, in one order.
	window := search.Page * search.Count
	remote, remoteTotal, err := m.Store.SearchRemoteFiles(ctx, workspaceID, userID, search, window)
	if err != nil {
		return domain.FilePage{}, err
	}
	if remoteTotal == 0 {
		return m.Store.SearchFiles(ctx, workspaceID, userID, search)
	}
	hostedSearch := search
	hostedSearch.Page, hostedSearch.Count = 1, window
	hosted, err := m.Store.SearchFiles(ctx, workspaceID, userID, hostedSearch)
	if err != nil {
		return domain.FilePage{}, err
	}
	merged := append(make([]domain.File, 0, len(hosted.Files)+len(remote)), hosted.Files...)
	for _, file := range remote {
		merged = append(merged, file.AsFile())
	}
	sort.SliceStable(merged, func(left, right int) bool {
		if merged[left].CreatedAt.Equal(merged[right].CreatedAt) {
			if search.Direction == domain.SearchDirectionDescending {
				return merged[left].ID > merged[right].ID
			}
			return merged[left].ID < merged[right].ID
		}
		if search.Direction == domain.SearchDirectionDescending {
			return merged[left].CreatedAt.After(merged[right].CreatedAt)
		}
		return merged[left].CreatedAt.Before(merged[right].CreatedAt)
	})
	total := hosted.Total + remoteTotal
	start := (search.Page - 1) * search.Count
	if start >= len(merged) {
		return domain.FilePage{Files: []domain.File{}, Total: total}, nil
	}
	end := min(start+search.Count, len(merged))
	return domain.FilePage{Files: merged[start:end], HasMore: search.Page*search.Count < total, Total: total}, nil
}

func (m Messages) RecordSearch(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, query string) error {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return err
	}
	query = strings.TrimSpace(query)
	if query == "" || utf8.RuneCountInString(query) > 500 {
		return domain.ErrInvalidSearch
	}
	return m.Store.RecordSearchHistory(ctx, domain.SearchHistoryEntry{
		WorkspaceID: workspaceID,
		UserID:      userID,
		Query:       query,
		SearchedAt:  time.Now().UTC(),
	})
}

func (m Messages) RecentSearches(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, limit int) ([]domain.SearchHistoryEntry, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > store.MaxSearchHistoryEntries {
		return nil, domain.ErrInvalidSearch
	}
	return m.Store.ListSearchHistory(ctx, workspaceID, userID, limit)
}

type parsedSearchQuery struct {
	terms, excludedTerms                 []string
	conversation, excludedConversation   string
	author, excludedAuthor, withUser     string
	fileType                             string
	after, before                        time.Time
	threadOnly, hasFiles, hasPins, saved bool
	hasReactions                         bool
	reactionName                         string
	hasLink                              bool
}

// searchClock is the searcher's "now" and time zone. Slack resolves today,
// yesterday, a bare month and a calendar date against the searcher's own day,
// not the server's: at 01:00 in Tokyo, "on:today" is not the UTC date.
type searchClock struct {
	now      time.Time
	location *time.Location
}

// MemberLocation is the zone a member's day is reckoned in: their profile's
// time zone (Slack's tz, reported by their own browser), else the zone their
// notification schedule was saved in, and UTC when they have neither.
func (m Messages) MemberLocation(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID) *time.Location {
	if user, err := m.Store.GetUser(ctx, userID); err == nil && user.WorkspaceID == workspaceID && user.Profile.Timezone != "" {
		if location, loadErr := time.LoadLocation(user.Profile.Timezone); loadErr == nil {
			return location
		}
	}
	preferences, err := m.Store.GetWorkspaceNotificationPreferences(ctx, workspaceID, userID)
	if err == nil && preferences.Schedule.TimeZone != "" {
		if location, loadErr := time.LoadLocation(preferences.Schedule.TimeZone); loadErr == nil {
			return location
		}
	}
	return time.UTC
}

// searchClockFor is the searcher's clock, in their MemberLocation.
func (m Messages) searchClockFor(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID) searchClock {
	return searchClock{now: time.Now(), location: m.MemberLocation(ctx, workspaceID, userID)}
}

// day parses a search date: an ISO calendar date, today, or yesterday, as the
// start of that day in the searcher's zone.
func (clock searchClock) day(value string) (time.Time, bool) {
	now := clock.now.In(clock.location)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, clock.location)
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "today":
		return today, true
	case "yesterday":
		return today.AddDate(0, 0, -1), true
	}
	if date, err := time.ParseInLocation("2006-01-02", strings.TrimSpace(value), clock.location); err == nil {
		return date, true
	}
	return time.Time{}, false
}

// parseSearchPeriod accepts the forms Slack's search help shows for during:.
// A month alone means that month of the current year, which is what a member
// typing "during:July" in July means; a year alone means the whole year; today
// and yesterday mean that day. The numeric form is kept because it is
// unambiguous and was already accepted. Every period is in the searcher's zone.
func parseSearchPeriod(value string, clock searchClock) (time.Time, time.Time, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}, time.Time{}, false
	}
	if day, ok := clock.day(value); ok && !strings.Contains(value, "-") {
		return day, day.AddDate(0, 0, 1), true
	}
	if month, err := time.ParseInLocation("2006-01", value, clock.location); err == nil {
		return month, month.AddDate(0, 1, 0), true
	}
	if day, err := time.ParseInLocation("2006-01-02", value, clock.location); err == nil {
		return day, day.AddDate(0, 0, 1), true
	}
	for _, layout := range []string{"January 2006", "Jan 2006"} {
		if month, err := time.ParseInLocation(layout, value, clock.location); err == nil {
			return month, month.AddDate(0, 1, 0), true
		}
	}
	if year, err := time.ParseInLocation("2006", value, clock.location); err == nil {
		return year, year.AddDate(1, 0, 0), true
	}
	for _, layout := range []string{"January", "Jan"} {
		if month, err := time.Parse(layout, value); err == nil {
			// A bare month means this year. Reading it as year zero would
			// return nothing and look like "no results" rather than a
			// misunderstanding.
			dated := time.Date(clock.now.In(clock.location).Year(), month.Month(), 1, 0, 0, 0, 0, clock.location)
			return dated, dated.AddDate(0, 1, 0), true
		}
	}
	return time.Time{}, time.Time{}, false
}

// searchTerm is one free-text search word. Slack's `term*` is a prefix
// search; terms already match as substrings of the folded text, so the
// wildcard is removed rather than searched for as a literal asterisk, which
// matched nothing.
func searchTerm(token string) (string, bool) {
	term := strings.TrimRight(token, "*")
	if strings.Trim(term, "\"") == "" {
		return "", false
	}
	return domain.FoldSearchText(term), true
}

func parseSearchQuery(raw string, clock searchClock) (parsedSearchQuery, error) {
	tokens, err := domain.SearchQueryTokens(raw)
	if err != nil {
		return parsedSearchQuery{}, err
	}
	var result parsedSearchQuery
	for _, token := range tokens {
		excluded := strings.HasPrefix(token, "-") && len(token) > 1
		if excluded {
			token = strings.TrimPrefix(token, "-")
		}
		name, value, modifier := strings.Cut(token, ":")
		if modifier {
			name, value = strings.ToLower(name), strings.TrimSpace(value)
			switch name {
			case "in":
				if excluded {
					result.excludedConversation = value
				} else {
					result.conversation = value
				}
				continue
			case "from":
				if excluded {
					result.excludedAuthor = value
				} else {
					result.author = value
				}
				continue
			case "with":
				if !excluded {
					result.withUser = value
					continue
				}
			case "before", "after", "on":
				if excluded {
					break
				}
				date, parsed := clock.day(value)
				if !parsed {
					return parsedSearchQuery{}, errors.New("invalid search date")
				}
				switch name {
				case "before":
					result.before = date
				case "after":
					result.after = date
				case "on":
					result.after, result.before = date, date.AddDate(0, 0, 1)
				}
				continue
			case "during":
				if excluded {
					break
				}
				after, before, parsed := parseSearchPeriod(value, clock)
				if !parsed {
					return parsedSearchQuery{}, errors.New("invalid during: period")
				}
				result.after, result.before = after, before
				continue
			case "is":
				if excluded {
					break
				}
				switch strings.ToLower(value) {
				case "thread":
					result.threadOnly = true
					continue
				case "saved":
					result.saved = true
					continue
				}
			case "has":
				if excluded {
					break
				}
				switch strings.ToLower(value) {
				case "file":
					result.hasFiles = true
					continue
				case "pin":
					result.hasPins = true
					continue
				case "reaction":
					result.hasReactions = true
					continue
				}
				if strings.EqualFold(value, "link") {
					result.hasLink = true
					continue
				}
				if len(value) > 2 && strings.HasPrefix(value, ":") && strings.HasSuffix(value, ":") {
					// The emoji is the question. Treating `has::eyes:` as "has
					// some reaction" returns messages a member can see are
					// wrong, which is worse than returning nothing because it
					// looks like an answer.
					result.hasReactions = true
					result.reactionName = strings.Trim(value, ":")
					continue
				}
			case "type":
				if !excluded {
					result.fileType = value
					continue
				}
			}
		}
		term, ok := searchTerm(token)
		if !ok {
			continue
		}
		if excluded {
			result.excludedTerms = append(result.excludedTerms, term)
		} else {
			result.terms = append(result.terms, term)
		}
	}
	if len(result.terms) == 0 && result.conversation == "" && result.author == "" && result.withUser == "" && result.after.IsZero() && result.before.IsZero() && !result.threadOnly && !result.hasFiles && !result.hasPins && !result.hasReactions && !result.hasLink && !result.saved && result.fileType == "" {
		return parsedSearchQuery{}, domain.ErrInvalidSearch
	}
	return result, nil
}

// A conversation selected in the UI and an in: modifier are simultaneous
// constraints. Disjoint scopes have no hits, even when both are readable.
func (m Messages) searchConversation(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, scope domain.ConversationID, reference string) (domain.ConversationID, bool, error) {
	if scope != "" {
		if _, err := m.ConversationInfo(ctx, workspaceID, userID, scope); err != nil {
			return "", false, err
		}
	}
	if reference == "" || reference == string(scope) {
		return scope, true, nil
	}
	selected := m.resolveSearchConversation(ctx, workspaceID, userID, reference)
	return selected, scope == "" || scope == selected, nil
}

func (m Messages) resolveSearchConversation(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, reference string) domain.ConversationID {
	reference = strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(reference, "#"), "<#"))
	reference = strings.TrimSuffix(strings.SplitN(reference, "|", 2)[0], ">")
	if reference == "" {
		return domain.ConversationID("__no_search_match__")
	}
	if conversation, err := m.ConversationInfo(ctx, workspaceID, userID, domain.ConversationID(reference)); err == nil {
		return conversation.ID
	}
	folded := domain.FoldSearchText(reference)
	request := domain.ConversationListRequest{Limit: 200, IncludeClosedDirects: true}
	for {
		page, err := m.Conversations(ctx, workspaceID, userID, request)
		if err != nil {
			return domain.ConversationID("__no_search_match__")
		}
		for _, conversation := range page.Conversations {
			if domain.FoldSearchText(conversation.Name) == folded {
				return conversation.ID
			}
		}
		if !page.HasMore || page.NextCursor == "" || page.NextCursor == request.Cursor {
			break
		}
		request.Cursor = page.NextCursor
	}
	return domain.ConversationID("__no_search_match__")
}

func (m Messages) resolveSearchUser(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, reference string) domain.UserID {
	reference = strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(reference, "@"), "<@"))
	reference = strings.TrimSuffix(strings.SplitN(reference, "|", 2)[0], ">")
	if reference == "" {
		return domain.UserID("__no_search_match__")
	}
	// Slack's from:me names the searcher. It resolves here rather than in the
	// parser, which does not know who is searching, and a member literally named
	// "me" cannot shadow it — Slack reserves the word the same way. Before this,
	// from:me resolved to no member and the search returned nothing rather than
	// the member's own messages.
	if strings.EqualFold(reference, "me") {
		return userID
	}
	if user, err := m.UserInfo(ctx, workspaceID, userID, domain.UserID(reference)); err == nil {
		return user.ID
	}
	folded := domain.FoldSearchText(reference)
	request := domain.PageRequest{Limit: 200}
	for {
		page, err := m.Users(ctx, workspaceID, userID, request)
		if err != nil {
			return domain.UserID("__no_search_match__")
		}
		for _, user := range page.Users {
			for _, candidate := range []string{user.Name, user.RealName, user.Profile.DisplayName, user.Email} {
				if domain.FoldSearchText(candidate) == folded {
					return user.ID
				}
			}
		}
		if !page.HasMore || page.NextCursor == "" || page.NextCursor == request.Cursor {
			break
		}
		request.Cursor = page.NextCursor
	}
	return domain.UserID("__no_search_match__")
}

// LatestEventSequence is where a member's new live stream opens: the journal
// head now, so the stream carries what happens next rather than replaying the
// workspace's history. An RTM ticket takes the same position at rtm.connect.
func (m Messages) LatestEventSequence(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID) (uint64, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return 0, err
	}
	return m.Store.LatestEventSequence(ctx, workspaceID)
}

// IntegrationLogs answers team.integrationLogs, the administrative record of who
// installed, approved, restricted or removed an app.
//
// Authority: requireWorkspaceAdmin. It gated on workspace membership, although
// the disclosure is administrative and the implementation scans the workspace
// journal from sequence zero with a user read per matching record — a request
// any member could issue in a loop, each one costing the server a full journal
// scan.
//
// The scan itself is still O(journal); it needs a store operation that filters,
// offsets and joins in the backend. See the ListIntegrationLogs signature
// reported with this change.
func (m Messages) IntegrationLogs(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, appID, changeType, serviceID, userFilter string, count, page int) (domain.IntegrationLogPage, error) {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, userID); err != nil {
		return domain.IntegrationLogPage{}, err
	}
	appID = strings.TrimSpace(appID)
	changeType = strings.TrimSpace(changeType)
	serviceID = strings.TrimSpace(serviceID)
	userFilter = strings.TrimSpace(userFilter)
	if count <= 0 || count > 1000 || page <= 0 || page > 100 {
		return domain.IntegrationLogPage{}, domain.ErrInvalidIntegrationLogs
	}
	if changeType != "" {
		validChangeType := changeType == "added" || changeType == "removed" || changeType == "enabled" || changeType == "disabled" || changeType == "expanded" || changeType == "updated"
		if !validChangeType {
			return domain.IntegrationLogPage{}, domain.ErrInvalidIntegrationLogs
		}
	}
	start := (page - 1) * count
	total := 0
	logs := make([]domain.IntegrationLog, 0, count)
	var after uint64
	for {
		records, err := m.Store.ListEventsAfter(ctx, workspaceID, after, 100)
		if err != nil {
			return domain.IntegrationLogPage{}, err
		}
		if len(records) == 0 {
			break
		}
		for _, record := range records {
			after = record.Sequence
			if record.Event.ActorID == "" || !strings.HasPrefix(record.Event.Topic, "app.") {
				continue
			}
			change := strings.TrimPrefix(record.Event.Topic, "app.")
			switch change {
			case "approved":
				change = "added"
			case "restricted":
				change = "disabled"
			case "added", "removed", "enabled", "disabled", "expanded", "updated":
			default:
				continue
			}
			delivered, decodeErr := events.Deliverable(record.Event)
			if decodeErr != nil {
				continue
			}
			appIdentifier, hasApp := delivered.Field("app_id")
			if !hasApp {
				continue
			}
			value := domain.IntegrationLog{AppID: domain.AppID(strings.TrimSpace(appIdentifier)), AppType: "app", ChangeType: change, Date: record.Event.CreatedAt, Scope: "", UserID: record.Event.ActorID}
			if value.AppID == "" || (appID != "" && string(value.AppID) != appID) || (changeType != "" && value.ChangeType != changeType) || (serviceID != "" && value.ServiceID != serviceID) || (userFilter != "" && string(value.UserID) != userFilter) {
				continue
			}
			user, err := m.Store.GetUser(ctx, value.UserID)
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			if err != nil {
				return domain.IntegrationLogPage{}, err
			}
			value.UserName = user.Name
			if total >= start && len(logs) < count {
				logs = append(logs, value)
			}
			total++
		}
		if len(records) < 100 {
			break
		}
	}
	pages := 0
	if total > 0 {
		pages = (total + count - 1) / count
	}
	return domain.IntegrationLogPage{Page: page, Pages: pages, Total: total, Logs: logs}, nil
}

func (m Messages) History(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversation domain.ConversationID, request domain.HistoryRequest) (domain.MessagePage, error) {
	if err := m.authorizeConversation(ctx, workspaceID, userID, conversation); err != nil {
		return domain.MessagePage{}, err
	}
	return m.Store.ListMessages(ctx, conversation, request)
}

// Replies pages the thread a message belongs to. Slack answers the whole
// thread for a reply's ts as well as for the root's, so a reply is resolved to
// its root before the thread is read; a deleted root is still the thread's
// anchor while it has replies, and the read omits the tombstone itself.
func (m Messages) Replies(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversation domain.ConversationID, timestamp domain.MessageTimestamp, request domain.ThreadRequest) (domain.MessagePage, error) {
	if err := m.authorizeConversation(ctx, workspaceID, userID, conversation); err != nil {
		return domain.MessagePage{}, err
	}
	createdAt, err := domain.ParseMessageTimestamp(timestamp)
	if err != nil {
		return domain.MessagePage{}, domain.ErrInvalidTimestamp
	}
	message, err := m.Store.GetMessageByCreatedAt(ctx, conversation, createdAt)
	if err != nil {
		return domain.MessagePage{}, err
	}
	if message.WorkspaceID != workspaceID {
		return domain.MessagePage{}, store.ErrNotFound
	}
	if message.ThreadTimestamp != "" {
		timestamp = message.ThreadTimestamp
	}
	return m.Store.ListThreadMessages(ctx, conversation, timestamp, request)
}

func (m Messages) ConversationInfo(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversationID domain.ConversationID) (domain.Conversation, error) {
	if err := m.authorizeConversation(ctx, workspaceID, userID, conversationID); err != nil {
		return domain.Conversation{}, err
	}
	conversation, err := m.Store.GetConversation(ctx, conversationID)
	if err != nil {
		return domain.Conversation{}, err
	}
	return m.describeConversation(ctx, userID, m.withSharedIdentity(ctx, conversation))
}

// withSharedIdentity fills the Slack Connect fields conversations.info emits.
// They are derived from the teams already attached and the invitations still
// outstanding, rather than stored as flags someone has to remember to clear: a
// decided invitation that left a pending flag set would show a pending badge
// forever, and the derived answer cannot drift from the rows it is read from.
//
// A failure to read either leaves the fields false rather than failing the
// conversation: a channel that will not render because its sharing state could
// not be read is a worse outcome than one whose Connect badge is missing.
func (m Messages) withSharedIdentity(ctx context.Context, conversation domain.Conversation) domain.Conversation {
	if conversation.ID == "" || conversation.IsDirectOrGroup() {
		return conversation
	}
	if teams, _, err := m.Store.ListConversationTeams(ctx, conversation.WorkspaceID, conversation.ID); err == nil {
		for _, team := range teams {
			if team != conversation.WorkspaceID {
				conversation.IsExtShared = true
				break
			}
		}
	}
	// The conversation is part of the query. It used to be filtered from the
	// workspace's first fifty outstanding invitations, so a workspace with more
	// than fifty reported a channel with one of its own as not pending.
	page, err := m.Store.ListSharedInvites(ctx, conversation.WorkspaceID, domain.SharedInviteFilter{
		Statuses:     []domain.SharedInviteStatus{domain.SharedInvitePending, domain.SharedInviteApproved},
		Conversation: conversation.ID,
	}, domain.PageRequest{Limit: 1})
	if err == nil && len(page.Invites) > 0 {
		conversation.IsPendingExtShared = true
	}
	return conversation
}

func (m Messages) UserInfo(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, requestedID domain.UserID) (domain.User, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return domain.User{}, err
	}
	// Slackbot is in every workspace, under the same ID; see
	// domain.SlackbotUserID.
	if requestedID == domain.SlackbotUserID {
		return domain.SlackbotUser(workspaceID), nil
	}
	user, err := m.Store.GetUser(ctx, requestedID)
	if err != nil || user.WorkspaceID != workspaceID {
		return domain.User{}, store.ErrNotFound
	}
	// A deactivated member is still a member of the directory: Slack's
	// users.info answers it with deleted:true, as users.list lists it, and
	// clients rely on that to render the author of an old message. It used to
	// be user_not_found. A caller that needs an active account — sign-in, an
	// invitation — checks Deleted itself.
	return m.describeUser(ctx, user)
}

func (m Messages) RemoveUser(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, targetID domain.UserID) error {
	actor, err := m.requireWorkspaceRole(ctx, workspaceID, actorID)
	if err != nil {
		return err
	}
	target, err := m.Store.GetUser(ctx, targetID)
	if err != nil || target.WorkspaceID != workspaceID {
		return store.ErrNotFound
	}
	// Removal carries the same authority as demotion: it ends the target's
	// participation entirely, so an administrator must not be able to apply it
	// to an owner. The store refuses removing the primary owner.
	membership, err := m.Store.GetWorkspaceMembership(ctx, workspaceID, targetID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if err == nil {
		if membership.Role.Outranks(actor.Role) {
			return domain.ErrNotWorkspaceAdmin
		}
		if membership.PrimaryOwner {
			return domain.ErrPrimaryOwner
		}
	}
	target, getErr := m.Store.GetUser(ctx, targetID)
	if getErr != nil || target.WorkspaceID != workspaceID {
		return store.ErrNotFound
	}
	// The snapshot is Slack's user object, which reports the role and guest
	// tier; the stored row alone left a removed guest reading as a member.
	if target, err = m.describeUser(ctx, target); err != nil {
		return err
	}
	payload, err := events.UserChangePayload("user.removed", target, true, false, time.Now().UTC())
	if err != nil {
		return err
	}
	event, err := newEvent(workspaceID, actorID, payload, time.Now().UTC())
	if err != nil {
		return err
	}
	return m.Store.SetUserDeleted(ctx, workspaceID, targetID, true, event)
}

func (m Messages) SetUserRole(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, targetID domain.UserID, role domain.WorkspaceRole) error {
	actor, err := m.requireWorkspaceRole(ctx, workspaceID, actorID)
	if err != nil {
		return err
	}
	if err := m.authorizeRoleChange(ctx, workspaceID, actor, targetID, role); err != nil {
		return err
	}
	// Slack's setRegular, setAdmin and setOwner each take "an existing
	// guest" to the role they name, so the administrative assignment ends a
	// guest tier; the identity provider's claim below does not.
	return m.setWorkspaceRole(ctx, workspaceID, actorID, targetID, role, true)
}

// authorizeRoleChange enforces the workspace role hierarchy on a role mutation.
//
// Before this, "is the actor an administrator" was the only question asked, and
// Admin and Owner answered it identically. An administrator could therefore
// grant themselves Owner, demote the real owner, and remove them — taking a
// workspace from its owner permanently. Three rules close that:
//
//   - nobody may grant a role at or above their own, so an administrator cannot
//     mint an owner and cannot promote themselves;
//   - nobody may change the role of someone who outranks them, so an
//     administrator cannot demote an owner;
//   - the primary owner cannot be demoted, because a workspace with no owner
//     cannot appoint one and is permanently unadministrable; the primary owner
//     hands the role on with TransferPrimaryOwnership first.
func (m Messages) authorizeRoleChange(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.WorkspaceMembership, targetID domain.UserID, role domain.WorkspaceRole) error {
	// An actor may grant any role up to and including their own, so an
	// administrator can appoint administrators but not owners. Requiring the
	// actor to strictly outrank the granted role would stop an administrator
	// appointing another administrator, which is ordinary workspace management.
	if role.Rank() > actor.Role.Rank() {
		return domain.ErrNotWorkspaceAdmin
	}
	target, err := m.Store.GetWorkspaceMembership(ctx, workspaceID, targetID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return store.ErrNotFound
		}
		return err
	}
	if target.Role.Outranks(actor.Role) {
		return domain.ErrNotWorkspaceAdmin
	}
	if target.PrimaryOwner && role != domain.WorkspaceRoleOwner {
		return domain.ErrPrimaryOwner
	}
	return nil
}

// TransferPrimaryOwnership hands the primary owner's role to another active
// full member, who becomes an owner if not one already; the previous primary
// owner stays an owner. Only the primary owner may do it, as in Slack, where
// it is the one way the primary owner can later be demoted or deactivated.
func (m Messages) TransferPrimaryOwnership(ctx context.Context, workspaceID domain.WorkspaceID, actorID, targetID domain.UserID) error {
	actor, err := m.requireWorkspaceRole(ctx, workspaceID, actorID)
	if err != nil {
		return err
	}
	if !actor.PrimaryOwner {
		return domain.ErrNotWorkspaceAdmin
	}
	target, err := m.Store.GetUser(ctx, targetID)
	if err != nil || target.WorkspaceID != workspaceID || target.Deleted {
		return store.ErrNotFound
	}
	event, err := newEvent(workspaceID, actorID, events.NewPayload("workspace.role_changed", events.String("user_id", string(targetID)), events.String("role", string(domain.WorkspaceRoleOwner))), time.Now().UTC())
	if err != nil {
		return err
	}
	return m.Store.TransferPrimaryOwnership(ctx, workspaceID, actorID, targetID, event)
}

// requireWorkspaceRole is requireWorkspaceAdmin, returning the membership so a
// caller can compare authority rather than re-reading it.
func (m Messages) requireWorkspaceRole(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID) (domain.WorkspaceMembership, error) {
	membership, err := m.activeWorkspaceMembership(ctx, workspaceID, actorID)
	if err != nil {
		return domain.WorkspaceMembership{}, err
	}
	if membership.Role != domain.WorkspaceRoleAdmin && membership.Role != domain.WorkspaceRoleOwner {
		return domain.WorkspaceMembership{}, domain.ErrNotWorkspaceAdmin
	}
	return membership, nil
}

// setWorkspaceRole is the validation and write shared by the administrative
// SetUserRole and the provider-driven SynchronizeExternalUserRole. It performs no
// authority check of its own; every caller must have decided authority first.
//
// endGuestTier selects the administrative assignment, which also makes a guest
// a full member of the role (store.AssignWorkspaceRole, journaling
// user.guest_status_changed in the same transaction); without it a guest
// cannot be promoted at all (store.SetWorkspaceRole).
func (m Messages) setWorkspaceRole(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, targetID domain.UserID, role domain.WorkspaceRole, endGuestTier bool) error {
	if role != domain.WorkspaceRoleMember && role != domain.WorkspaceRoleAdmin && role != domain.WorkspaceRoleOwner {
		// This is reachable from admin.users.setRole AND from the provider-driven
		// SynchronizeExternalUserRole. As a bare errors.New it had no domain class,
		// so the chat gRPC boundary answered codes.Unavailable with fixed text and
		// the caller was told to retry a request that can never succeed.
		return domain.ErrInvalidWorkspace
	}
	target, err := m.Store.GetUser(ctx, targetID)
	if err != nil || target.WorkspaceID != workspaceID {
		return store.ErrNotFound
	}
	event, err := newEvent(workspaceID, actorID, events.NewPayload("workspace.role_changed", events.String("user_id", string(targetID)), events.String("role", string(role))), time.Now().UTC())
	if err != nil {
		return err
	}
	if endGuestTier {
		return m.Store.AssignWorkspaceRole(ctx, workspaceID, targetID, role, event)
	}
	return m.Store.SetWorkspaceRole(ctx, workspaceID, targetID, role, event)
}

// UserExpiration reports when a guest account lapses. A zero time means the
// account does not lapse.
func (m Messages) UserExpiration(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, targetID domain.UserID) (time.Time, error) {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
		return time.Time{}, err
	}
	return m.Store.GetUserExpiration(ctx, workspaceID, targetID)
}

func (m Messages) SetUserExpiration(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, targetID domain.UserID, expiration time.Time) error {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
		return err
	}
	if targetID == "" || (!expiration.IsZero() && expiration.Before(time.Unix(0, 0).UTC())) {
		return domain.ErrInvalidWorkspace
	}
	target, err := m.Store.GetUser(ctx, targetID)
	if err != nil || target.WorkspaceID != workspaceID || target.Deleted {
		return store.ErrNotFound
	}
	event, err := newEvent(workspaceID, actorID, events.NewPayload("user.expiration_changed", events.String("user_id", string(targetID))), time.Now().UTC())
	if err != nil {
		return err
	}
	return m.Store.SetUserExpiration(ctx, workspaceID, targetID, expiration.UTC(), event)
}

func (m Messages) AdminRenameConversation(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, conversationID domain.ConversationID, name string) (domain.Conversation, error) {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
		return domain.Conversation{}, err
	}
	conversation, err := m.Store.GetConversation(ctx, conversationID)
	if err != nil || conversation.WorkspaceID != workspaceID {
		return domain.Conversation{}, store.ErrNotFound
	}
	return m.renameChannelAsAdministrator(ctx, workspaceID, actorID, conversation, name)
}

// renameChannelAsAdministrator is the rename behind admin.conversations.rename
// and admin.conversations.unlinkObjects's new_name, for a caller that has
// already established the actor is an administrator and read the channel.
func (m Messages) renameChannelAsAdministrator(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, conversation domain.Conversation, name string) (domain.Conversation, error) {
	conversationID := conversation.ID
	// admin.conversations.rename renames a channel. It wrote the name exactly as
	// sent, so an administrator could store "Q3 Plans" or a name with a line
	// break that no member-facing rename would accept, and could rename a DM.
	if conversation.IsDirectOrGroup() {
		return domain.Conversation{}, domain.ErrInvalidConversation
	}
	name, err := domain.NormalizeChannelName(name)
	if err != nil {
		return domain.Conversation{}, err
	}
	event, err := newEvent(workspaceID, actorID, conversationPayload("conversation.renamed_by_admin", conversationID), time.Now().UTC())
	if err != nil {
		return domain.Conversation{}, err
	}
	return m.described(ctx, actorID)(m.Store.RenameConversation(ctx, conversationID, name, event))
}

// AdminBulkArchiveConversations archives several channels. The service checks
// every channel before it archives one, so an administrator who names a channel
// that is not here learns it before the request changes anything. A channel that
// is already archived is the state the request asked for.
func (m Messages) AdminBulkArchiveConversations(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, ids []domain.ConversationID) error {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
		return err
	}
	if len(ids) == 0 {
		return domain.ErrInvalidConversation
	}
	pending := make([]domain.Conversation, 0, len(ids))
	for _, id := range ids {
		conversation, err := m.Store.GetConversation(ctx, id)
		if err != nil || conversation.WorkspaceID != workspaceID {
			return store.ErrNotFound
		}
		if conversation.IsDirectOrGroup() {
			return domain.ErrInvalidConversation
		}
		pending = append(pending, conversation)
	}
	for _, conversation := range pending {
		if conversation.Archived {
			continue
		}
		if _, err := m.AdminSetConversationArchived(ctx, workspaceID, actorID, conversation.ID, true); err != nil {
			return err
		}
	}
	return nil
}

// AdminBulkDeleteConversations deletes several channels under the same rule.
func (m Messages) AdminBulkDeleteConversations(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, ids []domain.ConversationID) error {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
		return err
	}
	if len(ids) == 0 {
		return domain.ErrInvalidConversation
	}
	for _, id := range ids {
		conversation, err := m.Store.GetConversation(ctx, id)
		if err != nil || conversation.WorkspaceID != workspaceID {
			return store.ErrNotFound
		}
		if conversation.IsDirectOrGroup() {
			return domain.ErrInvalidConversation
		}
	}
	for _, id := range ids {
		if err := m.AdminDeleteConversation(ctx, workspaceID, actorID, id); err != nil {
			return err
		}
	}
	return nil
}

func (m Messages) AdminSetConversationArchived(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, conversationID domain.ConversationID, archived bool) (domain.Conversation, error) {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
		return domain.Conversation{}, err
	}
	conversation, err := m.Store.GetConversation(ctx, conversationID)
	if err != nil || conversation.WorkspaceID != workspaceID {
		return domain.Conversation{}, store.ErrNotFound
	}
	if conversation.IsDirectOrGroup() {
		return domain.Conversation{}, domain.ErrInvalidConversation
	}
	if archived == conversation.Archived {
		if archived {
			return domain.Conversation{}, domain.ErrConversationAlreadyArchived
		}
		return domain.Conversation{}, domain.ErrConversationNotArchived
	}
	if archived {
		required, err := m.isDefaultConversation(ctx, workspaceID, conversationID)
		if err != nil {
			return domain.Conversation{}, err
		}
		if required {
			return domain.Conversation{}, domain.ErrCannotArchiveDefault
		}
	}
	event, err := newEvent(workspaceID, actorID, events.NewPayload("conversation.archive_changed_by_admin", events.String("channel_id", string(conversationID)), events.Bool("archived", archived)), time.Now().UTC())
	if err != nil {
		return domain.Conversation{}, err
	}
	return m.described(ctx, actorID)(m.Store.SetConversationArchived(ctx, conversationID, archived, event))
}

func (m Messages) AdminDeleteConversation(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, conversationID domain.ConversationID) error {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
		return err
	}
	conversation, err := m.Store.GetConversation(ctx, conversationID)
	if err != nil || conversation.WorkspaceID != workspaceID {
		return store.ErrNotFound
	}
	if conversation.IsDirectOrGroup() {
		return domain.ErrInvalidConversation
	}
	event, err := conversationLifecycleEvent(workspaceID, "conversation.deleted", conversation, actorID)
	if err != nil {
		return err
	}
	return m.Store.DeleteConversation(ctx, workspaceID, conversationID, event)
}

func (m Messages) AdminAddConversationAccessGroup(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, conversationID domain.ConversationID, groupID domain.UserGroupID) error {
	return m.changeConversationAccessGroup(ctx, workspaceID, actorID, conversationID, groupID, true)
}

func (m Messages) AdminRemoveConversationAccessGroup(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, conversationID domain.ConversationID, groupID domain.UserGroupID) error {
	return m.changeConversationAccessGroup(ctx, workspaceID, actorID, conversationID, groupID, false)
}

func (m Messages) changeConversationAccessGroup(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, conversationID domain.ConversationID, groupID domain.UserGroupID, add bool) error {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
		return err
	}
	conversation, err := m.Store.GetConversation(ctx, conversationID)
	if err != nil || conversation.WorkspaceID != workspaceID {
		return store.ErrNotFound
	}
	if conversation.Kind != domain.ConversationTypePrivate || groupID == "" {
		return domain.ErrInvalidConversation
	}
	if _, err := m.Store.GetUserGroup(ctx, workspaceID, groupID); err != nil {
		return err
	}
	groups, err := m.Store.ListConversationAccessGroups(ctx, workspaceID, conversationID)
	if err != nil {
		return err
	}
	set := make(map[domain.UserGroupID]struct{}, len(groups)+1)
	for _, current := range groups {
		set[current] = struct{}{}
	}
	if add {
		if _, exists := set[groupID]; exists {
			return store.ErrAlreadyExists
		}
		set[groupID] = struct{}{}
	} else {
		if _, exists := set[groupID]; !exists {
			return store.ErrNotFound
		}
		delete(set, groupID)
	}
	groups = make([]domain.UserGroupID, 0, len(set))
	for current := range set {
		groups = append(groups, current)
	}
	sort.Slice(groups, func(left, right int) bool { return groups[left] < groups[right] })
	topic := "conversation.access_group_added"
	if !add {
		topic = "conversation.access_group_removed"
	}
	event, err := newEvent(workspaceID, actorID, events.NewPayload(topic, events.String("channel_id", string(conversationID)), events.String("usergroup_id", string(groupID))), time.Now().UTC())
	if err != nil {
		return err
	}
	return m.Store.SetConversationAccessGroups(ctx, workspaceID, conversationID, groups, event)
}

func (m Messages) AdminListConversationAccessGroups(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, conversationID domain.ConversationID) ([]domain.UserGroupID, error) {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
		return nil, err
	}
	conversation, err := m.Store.GetConversation(ctx, conversationID)
	if err != nil || conversation.WorkspaceID != workspaceID {
		return nil, store.ErrNotFound
	}
	if conversation.Kind != domain.ConversationTypePrivate {
		return nil, domain.ErrInvalidConversation
	}
	return m.Store.ListConversationAccessGroups(ctx, workspaceID, conversationID)
}

func (m Messages) AdminApproveInviteRequest(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, id domain.InviteRequestID) error {
	return m.changeInviteRequestStatus(ctx, workspaceID, actorID, id, domain.InviteRequestApproved)
}

// AdminDenyInviteRequest answers a pending request, and withdraws an approved
// invitation nobody has accepted yet. The two are different facts and are
// recorded as different statuses: denied is the answer to a request, revoked is
// the withdrawal of an answer already given.
func (m Messages) AdminDenyInviteRequest(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, id domain.InviteRequestID) error {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
		return err
	}
	if id == "" {
		return domain.ErrInvalidInviteRequest
	}
	request, err := m.Store.GetInviteRequest(ctx, workspaceID, id)
	if err != nil {
		return err
	}
	if request.Status == domain.InviteRequestApproved {
		return m.reviewInviteRequest(ctx, workspaceID, actorID, id, domain.InviteRequestApproved, domain.InviteRequestRevoked)
	}
	return m.changeInviteRequestStatus(ctx, workspaceID, actorID, id, domain.InviteRequestDenied)
}

func (m Messages) changeInviteRequestStatus(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, id domain.InviteRequestID, status domain.InviteRequestStatus) error {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
		return err
	}
	if id == "" {
		return domain.ErrInvalidInviteRequest
	}
	request, err := m.Store.GetInviteRequest(ctx, workspaceID, id)
	if err != nil {
		return err
	}
	if request.Status != domain.InviteRequestPending {
		return domain.ErrInvalidInviteRequest
	}
	// Approving a lapsed request issues an invitation acceptance will refuse on
	// the same deadline. Denying one stays available, because clearing a queue
	// of lapsed requests is the remaining useful action.
	if status == domain.InviteRequestApproved && request.Expired(time.Now().UTC()) {
		return domain.ErrInvitationExpired
	}
	return m.reviewInviteRequest(ctx, workspaceID, actorID, id, domain.InviteRequestPending, status)
}

func (m Messages) reviewInviteRequest(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, id domain.InviteRequestID, from, status domain.InviteRequestStatus) error {
	topic := "invite_request.approved"
	switch status {
	case domain.InviteRequestDenied:
		topic = "invite_request.denied"
	case domain.InviteRequestRevoked:
		topic = "invite_request.revoked"
	}
	event, err := newEvent(workspaceID, actorID, events.NewPayload(topic, events.String("invite_request_id", string(id))), time.Now().UTC())
	if err != nil {
		return err
	}
	return m.Store.SetInviteRequestStatus(ctx, workspaceID, id, from, status, time.Now().UTC(), event)
}

// InvitationLifetime bounds how long an invitation may be accepted for. It runs
// from when the invitation is recorded: an invitation that sat in the queue for
// a month is not made fresh by someone finally approving it.
const InvitationLifetime = 14 * 24 * time.Hour

// InvitationPreview reads one invitation with no authority check, because the
// person it is for has no account and no session yet — that is the whole point
// of the page it feeds. It is safe to read without authority because it grants
// nothing: acceptance is decided against an address the identity provider has
// verified, so knowing an invitation exists does not let anyone redeem it.
func (m Messages) InvitationPreview(ctx context.Context, workspaceID domain.WorkspaceID, id domain.InviteRequestID) (domain.InviteRequest, error) {
	if strings.TrimSpace(string(id)) == "" {
		return domain.InviteRequest{}, domain.ErrInvalidInviteRequest
	}
	return m.Store.GetInviteRequest(ctx, workspaceID, id)
}

// AcceptInvitationForEmail redeems the approved invitation for a
// provider-verified address, creating the member it promised at the recorded
// guest tier and joining every channel it recorded.
//
// The caller MUST have verified the address with the identity provider first.
// The address is the whole authorization: this method has no session and no
// actor behind it, exactly like ProvisionExternalUser, and the invitation is
// the standing decision an administrator already made about that address.
func (m Messages) AcceptInvitationForEmail(ctx context.Context, workspaceID domain.WorkspaceID, email, displayName string) (domain.User, error) {
	email = domain.NormalizeEmail(email)
	if workspaceID == "" || email == "" {
		return domain.User{}, domain.ErrInvalidInviteRequest
	}
	request, err := m.Store.FindInviteRequestByEmail(ctx, workspaceID, email, domain.InviteRequestApproved)
	if err != nil {
		return domain.User{}, err
	}
	now := time.Now().UTC()
	if !request.Acceptable(now) {
		return domain.User{}, domain.ErrInvitationExpired
	}
	name := strings.TrimSpace(displayName)
	if name == "" {
		name = strings.TrimSpace(request.RealName)
	}
	if name == "" {
		name = email
	}
	id, err := domain.NewUserID()
	if err != nil {
		return domain.User{}, err
	}
	user := domain.User{ID: id, WorkspaceID: workspaceID, Email: email, Name: name, RealName: name, Presence: domain.PresenceAuto, Updated: now}
	membership := domain.WorkspaceMembership{
		WorkspaceID: workspaceID, UserID: id, Role: domain.WorkspaceRoleMember, Active: true,
		Restricted: request.Restricted, UltraRestricted: request.UltraRestricted,
	}
	createdPayload, err := events.UserChangePayload("user.created", user, false, false, now)
	if err != nil {
		return domain.User{}, err
	}
	created, err := newEvent(workspaceID, "", createdPayload, now)
	if err != nil {
		return domain.User{}, err
	}
	accepted, err := newEvent(workspaceID, id, events.NewPayload("invite_request.accepted",
		events.String("invite_request_id", string(request.ID)), events.String("user_id", string(id))), now)
	if err != nil {
		return domain.User{}, err
	}
	acceptance := domain.InviteRequestAcceptance{
		WorkspaceID: workspaceID, RequestID: request.ID, User: user, Membership: membership,
		Channels: append([]domain.ConversationID(nil), request.ChannelIDs...), AcceptedAt: now,
	}
	if err := m.Store.AcceptInviteRequest(ctx, acceptance, []events.Event{created, accepted}); err != nil {
		return domain.User{}, err
	}
	return user, nil
}

func (m Messages) AdminListInviteRequests(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, status domain.InviteRequestStatus, request domain.PageRequest) (domain.InviteRequestPage, error) {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
		return domain.InviteRequestPage{}, err
	}
	if status != domain.InviteRequestPending && status != domain.InviteRequestApproved && status != domain.InviteRequestDenied {
		return domain.InviteRequestPage{}, domain.ErrInvalidInviteRequest
	}
	return m.Store.ListInviteRequests(ctx, workspaceID, status, request)
}

func (m Messages) AdminInviteUser(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, email string, channels []domain.ConversationID, customMessage, realName string, resend, restricted, ultraRestricted bool, guestExpirationAt time.Time) error {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
		return err
	}
	if len(channels) == 0 || (!restricted && !ultraRestricted && !guestExpirationAt.IsZero()) || (restricted && ultraRestricted) {
		return domain.ErrInvalidInviteRequest
	}
	return m.recordInviteRequest(ctx, domain.InviteRequest{
		WorkspaceID: workspaceID, Email: email, RequestedBy: actorID, ChannelIDs: channels, CustomMessage: customMessage, RealName: realName,
		Resend: resend, Restricted: restricted, UltraRestricted: ultraRestricted, GuestExpirationAt: guestExpirationAt.UTC(),
	}, func(domain.Conversation) bool { return true })
}

// RequestInvitation is a member's "Add coworkers" in a workspace where
// invitations need an administrator: it records the same pending invite
// request admin.users.invite does, which the administrators' queue
// (admin.inviteRequests.list) shows with the member as its requester, and
// nothing is sent until one of them approves it. Slack does not let a guest
// invite or request one. The channels are optional, since an accepted
// invitation joins the workspace's default channels anyway, and each must be
// one the member is in, so a request cannot reveal or seat a newcomer in a
// conversation the member cannot see.
func (m Messages) RequestInvitation(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, email string, channels []domain.ConversationID, customMessage string) error {
	if err := m.refuseGuest(ctx, workspaceID, actorID); err != nil {
		return err
	}
	return m.recordInviteRequest(ctx, domain.InviteRequest{WorkspaceID: workspaceID, Email: email, RequestedBy: actorID, ChannelIDs: channels, CustomMessage: customMessage}, func(conversation domain.Conversation) bool {
		member, err := m.Store.IsConversationMember(ctx, conversation.ID, actorID)
		return err == nil && member
	})
}

// recordInviteRequest validates and stores a pending invite request; offered
// reports whether its requester may name a channel.
func (m Messages) recordInviteRequest(ctx context.Context, value domain.InviteRequest, offered func(domain.Conversation) bool) error {
	value.Email = strings.ToLower(strings.TrimSpace(value.Email))
	if value.Email == "" || !strings.Contains(value.Email, "@") || strings.TrimSpace(value.CustomMessage) != value.CustomMessage || strings.TrimSpace(value.RealName) != value.RealName {
		return domain.ErrInvalidInviteRequest
	}
	seen := make(map[domain.ConversationID]struct{}, len(value.ChannelIDs))
	normalizedChannels := make([]domain.ConversationID, 0, len(value.ChannelIDs))
	for _, channelID := range value.ChannelIDs {
		channelID = domain.ConversationID(strings.TrimSpace(string(channelID)))
		if channelID == "" {
			return domain.ErrInvalidInviteRequest
		}
		if _, exists := seen[channelID]; exists {
			continue
		}
		conversation, err := m.Store.GetConversation(ctx, channelID)
		if err != nil || conversation.WorkspaceID != value.WorkspaceID || conversation.Kind == domain.ConversationTypeIM || !offered(conversation) {
			return domain.ErrInvalidInviteRequest
		}
		seen[channelID] = struct{}{}
		normalizedChannels = append(normalizedChannels, channelID)
	}
	value.ChannelIDs = normalizedChannels
	id, err := domain.PublicID("IR_")
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	value.ID, value.Status, value.CreatedAt, value.ExpiresAt = domain.InviteRequestID(id), domain.InviteRequestPending, now, now.Add(InvitationLifetime)
	event, err := newEvent(value.WorkspaceID, value.RequestedBy, events.NewPayload("invite_request.created", events.String("invite_request_id", string(value.ID))), now)
	if err != nil {
		return err
	}
	return m.Store.CreateInviteRequest(ctx, value, event)
}

func (m Messages) AdminCreateUser(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, email, realName string, role domain.WorkspaceRole) (domain.User, error) {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
		return domain.User{}, err
	}
	return m.createWorkspaceUser(ctx, workspaceID, actorID, email, realName, role)
}

// createWorkspaceUser is the validation and write shared by the administrative
// AdminCreateUser and the provider-driven ProvisionExternalUser. It performs no
// authority check of its own; every caller must have decided authority first.
func (m Messages) createWorkspaceUser(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, email, realName string, role domain.WorkspaceRole) (domain.User, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	realName = strings.TrimSpace(realName)
	if workspaceID == "" || email == "" || !strings.Contains(email, "@") || len(email) > 320 || realName == "" || len(realName) > 200 {
		return domain.User{}, domain.ErrInvalidInviteRequest
	}
	// The role a user is created with is a workspace role, not an invite-request
	// field; ErrInvalidWorkspace is the sentinel setWorkspaceRole and
	// SynchronizeExternalUserRole already use for exactly this refusal, so the
	// three places that decide "is this a role a caller may confer" now answer
	// alike. Both sentinels map to the same client-visible code.
	if role != domain.WorkspaceRoleMember && role != domain.WorkspaceRoleAdmin {
		return domain.User{}, domain.ErrInvalidWorkspace
	}
	if _, err := m.Store.FindUserByEmail(ctx, workspaceID, email); err == nil {
		return domain.User{}, store.ErrAlreadyExists
	} else if !errors.Is(err, store.ErrNotFound) {
		return domain.User{}, err
	}
	id, err := domain.NewUserID()
	if err != nil {
		return domain.User{}, err
	}
	now := time.Now().UTC()
	user := domain.User{ID: id, WorkspaceID: workspaceID, Email: email, Name: realName, RealName: realName, Presence: domain.PresenceAuto, Updated: now}
	payload, err := events.UserChangePayload("user.created", user, false, false, now)
	if err != nil {
		return domain.User{}, err
	}
	event, err := newEvent(workspaceID, actorID, payload, now)
	if err != nil {
		return domain.User{}, err
	}
	membership := domain.WorkspaceMembership{WorkspaceID: workspaceID, UserID: id, Role: role, Active: true}
	if err := m.Store.CreateUser(ctx, user, membership, event); err != nil {
		return domain.User{}, err
	}
	return user, nil
}

// AdminAssignUser adds a member back to the workspace as admin.users.assign
// does: active, with the guest tier the request names (a full member when it
// names none), and in the channels it lists.
func (m Messages) AdminAssignUser(ctx context.Context, workspaceID domain.WorkspaceID, actorID, targetID domain.UserID, tier domain.GuestTier, channels []domain.ConversationID) error {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
		return err
	}
	if !tier.Valid() {
		return store.InvalidArgument("invalid guest tier")
	}
	target, err := m.Store.GetUser(ctx, targetID)
	if err != nil || target.WorkspaceID != workspaceID {
		return store.ErrNotFound
	}
	seen := make(map[domain.ConversationID]struct{}, len(channels))
	normalized := make([]domain.ConversationID, 0, len(channels))
	for _, channelID := range channels {
		channelID = domain.ConversationID(strings.TrimSpace(string(channelID)))
		if channelID == "" {
			return domain.ErrInvalidInviteRequest
		}
		if _, exists := seen[channelID]; exists {
			continue
		}
		seen[channelID] = struct{}{}
		normalized = append(normalized, channelID)
	}
	event, err := newEvent(workspaceID, actorID, events.NewPayload("user.assigned", events.String("user_id", string(targetID)), events.Strings("channel_ids", conversationIDStrings(normalized))), time.Now().UTC())
	if err != nil {
		return err
	}
	return m.Store.AssignUser(ctx, workspaceID, targetID, tier, normalized, event)
}

// AdminUninstallApps removes apps from the workspace.
//
// UninstallApp already existed and is the app's own: it is proven by the
// client credentials, which is how an app removes itself. An administrator
// holds no app's client secret, so until now the workspace could approve an
// app and never take it back — the one direction a governance surface most
// needs.
//
// Every named app is checked before any is removed, for the reason a bulk
// sign-out is: an administrator acting on a list finds out they were wrong
// rather than discovering later that an arbitrary prefix of it was applied.
// An app that is not installed is not an error — it is the state that was
// asked for.
func (m Messages) AdminUninstallApps(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, appIDs []domain.AppID) error {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
		return err
	}
	if len(appIDs) == 0 {
		return domain.ErrInvalidAppApproval
	}
	installed := make([]domain.AppID, 0, len(appIDs))
	for _, appID := range appIDs {
		if strings.TrimSpace(string(appID)) == "" {
			return domain.ErrInvalidAppApproval
		}
		if _, _, err := m.Store.GetApp(ctx, appID); err != nil {
			return err
		}
		installations, err := m.Store.ListAppInstallations(ctx, appID)
		if err != nil {
			return err
		}
		for _, installation := range installations {
			if installation.WorkspaceID == workspaceID && installation.Enabled {
				installed = append(installed, appID)
				break
			}
		}
	}
	for _, appID := range installed {
		// The same announcement the app's own uninstall commits, for the same
		// reason: the app can still receive the one event that explains why
		// everything else stopped, whoever ended the installation.
		announcement, err := newEvent(workspaceID, actorID, events.NewPayload("app.uninstalled",
			events.String("app_id", string(appID)),
			events.String("target_app_id", string(appID)),
		), time.Now().UTC())
		if err != nil {
			return err
		}
		if err := m.Store.UninstallApp(ctx, workspaceID, appID, announcement); err != nil {
			return err
		}
	}
	return nil
}

func (m Messages) AdminApproveApp(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, appID domain.AppID, requestID domain.AppRequestID) error {
	return m.changeAppApproval(ctx, workspaceID, actorID, appID, requestID, domain.AppApprovalApproved)
}

// AdminRestrictApp records the policy and applies it.
//
// It used to only write the approval row, so restricting an app moved it
// between two administrative lists and changed nothing else: the installation
// stayed enabled, its tokens stayed live, its bot stayed in every conversation,
// and it went on posting, opening modals and answering interactions. An
// administrator shutting down a misbehaving app was told it had worked.
//
// Restriction therefore uninstalls the app from the workspace, which is the
// operation that already revokes its credentials, disables its hooks, clears
// its datastore and removes its bot. Journey 12 states the requirement this
// meets: a disabled app does not remain operational through a stale token.
// Doing it through the existing uninstall keeps one definition of what
// stopping an app means, rather than a second, weaker one for policy.
func (m Messages) AdminRestrictApp(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, appID domain.AppID, requestID domain.AppRequestID) error {
	if err := m.changeAppApproval(ctx, workspaceID, actorID, appID, requestID, domain.AppApprovalRestricted); err != nil {
		return err
	}
	// A restriction may name only a request, in which case the approval lives
	// under a synthesised app id and there is no installation to act on.
	installed := domain.AppID(strings.TrimSpace(string(appID)))
	if installed == "" {
		return nil
	}
	announcement, err := newEvent(workspaceID, actorID, events.NewPayload("app.uninstalled",
		events.String("app_id", string(installed)),
		events.String("target_app_id", string(installed)),
	), time.Now().UTC())
	if err != nil {
		return err
	}
	// Restricting an app the workspace never installed is a legitimate
	// pre-emptive decision, so an absent installation is not a failure.
	if err := m.Store.UninstallApp(ctx, workspaceID, installed, announcement); err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	return nil
}

// AdminCancelAppRequest withdraws an app request. The member who asked or an
// administrator may cancel it, and cancelling records that nobody decided it.
// AdminCancelAppRequest withdraws a request nobody has decided. Cancelling is
// not a decision an administrator may take back: cancelling an approved request
// used to write cancelled straight over the approval, which reads as "the
// request went away" while the app stays installed and approved.
func (m Messages) AdminCancelAppRequest(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, appID domain.AppID, requestID domain.AppRequestID) error {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
		return err
	}
	// The identifier has to be resolved the same way the write resolves it, or
	// the guard reads one row and the write changes another. A request named by
	// its own identifier alone is stored under a synthesised app id.
	current, err := m.Store.GetAppApproval(ctx, workspaceID, appApprovalKey(appID, requestID))
	if err != nil {
		return err
	}
	if current.Status != domain.AppApprovalRequested {
		return domain.ErrInvalidAppApproval
	}
	return m.changeAppApproval(ctx, workspaceID, actorID, appID, requestID, domain.AppApprovalCancelled)
}

// appApprovalKey is where one approval row lives. A request named only by its
// own identifier is stored under a synthesised app id, and every reader and
// writer has to agree on that or they touch different rows.
func appApprovalKey(appID domain.AppID, requestID domain.AppRequestID) domain.AppID {
	appID = domain.AppID(strings.TrimSpace(string(appID)))
	if appID != "" {
		return appID
	}
	return domain.AppID("request:" + strings.TrimSpace(string(requestID)))
}

func (m Messages) changeAppApproval(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, appID domain.AppID, requestID domain.AppRequestID, status domain.AppApprovalStatus) error {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
		return err
	}
	appID = domain.AppID(strings.TrimSpace(string(appID)))
	requestID = domain.AppRequestID(strings.TrimSpace(string(requestID)))
	if appID == "" && requestID == "" {
		return domain.ErrInvalidAppApproval
	}
	appID = appApprovalKey(appID, requestID)
	// Cancelling is final in both directions. AdminCancelAppRequest already
	// refused to cancel a decision an administrator had taken; nothing refused
	// the reverse, so approving or restricting a withdrawn request wrote a live
	// decision over it and the request came back from the dead. Restricting one
	// went further and uninstalled the app, on the strength of a request its
	// author had taken back.
	//
	// The check lives here rather than in the three callers because it is one
	// rule about one row: a caller that forgets it is the defect, and a rule
	// written three times is a rule two of them can drift from.
	//
	// An approval that does not exist yet is not a resurrection: the first
	// decision on a request nobody has recorded is how the row is created.
	current, err := m.Store.GetAppApproval(ctx, workspaceID, appID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if err == nil && current.Status == domain.AppApprovalCancelled && status != domain.AppApprovalCancelled {
		return domain.ErrInvalidAppApproval
	}
	now := time.Now().UTC()
	event, err := newEvent(workspaceID, actorID, events.NewPayload("app."+string(status), events.String("app_id", string(appID)), events.String("app_request_id", string(requestID))), now)
	if err != nil {
		return err
	}
	return m.Store.SetAppApproval(ctx, workspaceID, appID, requestID, status, now, event)
}

func (m Messages) AdminListApps(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, status domain.AppApprovalStatus, request domain.PageRequest) (domain.AppApprovalPage, error) {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
		return domain.AppApprovalPage{}, err
	}
	if status != domain.AppApprovalRequested && status != domain.AppApprovalApproved && status != domain.AppApprovalRestricted && status != domain.AppApprovalCancelled {
		return domain.AppApprovalPage{}, domain.ErrInvalidAppApproval
	}
	return m.Store.ListAppApprovals(ctx, workspaceID, status, request)
}

func (m Messages) RequestAppPermissions(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.UserID, target domain.UserID, scopes []string, triggerID string) error {
	if err := m.authorizeWorkspace(ctx, workspaceID, actor); err != nil {
		return err
	}
	if target == "" {
		target = actor
	}
	user, err := m.Store.GetUser(ctx, target)
	if err != nil || user.WorkspaceID != workspaceID || user.Deleted {
		return store.ErrNotFound
	}
	scopes = domain.NormalizeScopes(scopes)
	triggerID = strings.TrimSpace(triggerID)
	if len(scopes) == 0 || triggerID == "" {
		return domain.ErrInvalidAppApproval
	}
	id, err := domain.NewAppRequestID()
	if err != nil {
		return err
	}
	value := domain.AppPermissionRequest{ID: id, WorkspaceID: workspaceID, RequesterID: actor, TargetUserID: target, Scopes: scopes, TriggerID: triggerID, CreatedAt: time.Now().UTC()}
	event, err := newEvent(workspaceID, actor, events.NewPayload("app.permissions_requested", events.String("app_request_id", string(id)), events.String("user_id", string(target)), events.Strings("scopes", scopes)), value.CreatedAt)
	if err != nil {
		return err
	}
	return m.Store.CreateAppPermissionRequest(ctx, value, event)
}

func viewPayload(payload string) (string, string, error) {
	payload = strings.TrimSpace(payload)
	if payload == "" || len(payload) > 250*1024 {
		return "", "", domain.ErrInvalidView
	}
	var fields map[string]any
	if err := json.Unmarshal([]byte(payload), &fields); err != nil || fields == nil {
		return "", "", domain.ErrInvalidView
	}
	viewType := strings.TrimSpace(stringValue(fields["type"]))
	if viewType != "modal" && viewType != "home" {
		return "", "", domain.ErrInvalidView
	}
	// The same Block Kit invariants blocks.validate reports are enforced on
	// every view write, so an app learns about a malformed view from the
	// method that stored it rather than from a client that cannot render it.
	if problems, err := blockkit.ValidateView(json.RawMessage(payload)); err != nil || len(problems) != 0 {
		return "", "", domain.ErrInvalidView
	}
	externalID, ok := fields["external_id"].(string)
	if fields["external_id"] != nil && !ok {
		return "", "", domain.ErrInvalidView
	}
	externalID = strings.TrimSpace(externalID)
	if utf8.RuneCountInString(externalID) > 255 {
		return "", "", domain.ErrInvalidView
	}
	blocks, ok := fields["blocks"].([]any)
	if !ok || len(blocks) > 100 {
		return "", "", domain.ErrInvalidView
	}
	callback, callbackOK := fields["callback_id"].(string)
	if (!callbackOK && fields["callback_id"] != nil) || utf8.RuneCountInString(callback) > 255 {
		return "", "", domain.ErrInvalidView
	}
	metadata, metadataOK := fields["private_metadata"].(string)
	if (!metadataOK && fields["private_metadata"] != nil) || utf8.RuneCountInString(metadata) > 3000 {
		return "", "", domain.ErrInvalidView
	}
	if viewType == "modal" {
		if !validPlainTextObject(fields["title"], true) || !validPlainTextObject(fields["close"], false) || !validPlainTextObject(fields["submit"], false) {
			return "", "", domain.ErrInvalidView
		}
		hasInput := false
		for _, raw := range blocks {
			block, ok := raw.(map[string]any)
			if !ok {
				return "", "", domain.ErrInvalidView
			}
			blockID, blockIDOK := block["block_id"].(string)
			if (!blockIDOK && block["block_id"] != nil) || utf8.RuneCountInString(blockID) > 255 {
				return "", "", domain.ErrInvalidView
			}
			if stringValue(block["type"]) != "input" {
				continue
			}
			hasInput = true
			if !validPlainTextObject(block["label"], true) || !validPlainTextObject(block["hint"], false) {
				return "", "", domain.ErrInvalidView
			}
			element, ok := block["element"].(map[string]any)
			if !ok {
				return "", "", domain.ErrInvalidView
			}
			// action_id is optional, as in Slack: normalizeViewPayload assigns
			// one to an element that has none.
			actionID, actionIDOK := element["action_id"].(string)
			if (!actionIDOK && element["action_id"] != nil) || utf8.RuneCountInString(actionID) > 255 {
				return "", "", domain.ErrInvalidView
			}
		}
		if hasInput && fields["submit"] == nil {
			return "", "", domain.ErrInvalidView
		}
	}
	return viewType, externalID, nil
}

func validPlainTextObject(value any, required bool) bool {
	if value == nil {
		return !required
	}
	object, ok := value.(map[string]any)
	if !ok || stringValue(object["type"]) != "plain_text" {
		return false
	}
	text, ok := object["text"].(string)
	if !ok {
		return false
	}
	length := utf8.RuneCountInString(text)
	return length > 0 && length <= 24
}

func normalizeViewPayload(id domain.ViewID, payload string) (string, error) {
	var fields map[string]any
	if json.Unmarshal([]byte(payload), &fields) != nil || fields == nil {
		return "", domain.ErrInvalidView
	}
	for _, name := range []string{"id", "team_id", "app_id", "hash", "root_view_id", "previous_view_id", "state", "bot_id"} {
		delete(fields, name)
	}
	blocks, _ := fields["blocks"].([]any)
	seen := make(map[string]struct{}, len(blocks))
	for index, raw := range blocks {
		block, ok := raw.(map[string]any)
		if !ok {
			return "", domain.ErrInvalidView
		}
		blockID := strings.TrimSpace(stringValue(block["block_id"]))
		if blockID == "" {
			blockID = fmt.Sprintf("block_%s_%d", id, index)
			block["block_id"] = blockID
		}
		if _, duplicate := seen[blockID]; duplicate {
			return "", domain.ErrInvalidView
		}
		seen[blockID] = struct{}{}
	}
	// Block IDs above keep the view-scoped shape views have always had; the
	// shared assignment fills in the action_id Slack generates for every
	// interactive element an app left unnamed, as message blocks get too.
	domain.AssignBlockIdentifiers(blocks)
	encoded, err := json.Marshal(fields)
	if err != nil {
		return "", domain.ErrInvalidView
	}
	return string(encoded), nil
}

func viewHash(id domain.ViewID, payload string, now time.Time) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(string(id)+"\x00"+payload+"\x00"+now.UTC().Format(time.RFC3339Nano))))
}

// OpenView opens a modal from a trigger. execution is the function execution
// whose execution-scoped token opened it (empty for any other token): the
// modal then belongs to that execution.
func (m Messages) OpenView(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.UserID, appID domain.AppID, triggerID, payload string, execution domain.WorkflowStepID) (domain.View, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, actor); err != nil {
		return domain.View{}, err
	}
	// A malformed view must not spend the trigger: Slack validates the
	// arguments first, so the app can correct the view and retry within the
	// trigger's lifetime.
	if err := requireModalPayload(payload); err != nil {
		return domain.View{}, err
	}
	trigger, err := m.consumeAppTrigger(ctx, workspaceID, appID, triggerID)
	if err != nil {
		return domain.View{}, err
	}
	return m.createView(ctx, workspaceID, appID, trigger.UserID, payload, "", "", "", "view.opened", execution)
}

// requireModalPayload admits only a well-formed modal: views.open and
// views.push create modals, and a Home tab is published with views.publish.
func requireModalPayload(payload string) error {
	viewType, _, err := viewPayload(payload)
	if err != nil {
		return err
	}
	if viewType != "modal" {
		return domain.ErrInvalidView
	}
	return nil
}

// PublishView replaces the App Home surface a workspace member sees.
//
// Slack defines this as an app-owned surface published for a target user, with
// no method scope required. AppID is therefore the security boundary: an
// authenticated app can publish any workspace member's instance of its own Home
// tab, but cannot read or replace another app's surface.
func (m Messages) PublishView(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.UserID, appID domain.AppID, target domain.UserID, payload, expectedHash string) (domain.View, error) {
	if appID == "" {
		return domain.View{}, domain.ErrInvalidView
	}
	if err := m.authorizeWorkspace(ctx, workspaceID, actor); err != nil {
		return domain.View{}, err
	}
	_, parsed, err := m.installedApp(ctx, workspaceID, appID)
	if err != nil {
		return domain.View{}, err
	}
	if !parsed.HomeTabEnabled {
		return domain.View{}, domain.ErrAppHomeNotEnabled
	}
	user, err := m.Store.GetUser(ctx, target)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return domain.View{}, err
	}
	if err != nil || user.WorkspaceID != workspaceID || user.Deleted {
		// Slack answers an unknown user_id as a rejected argument
		// (invalid_arguments, "invalid `user_id`"), not as a missing view.
		return domain.View{}, store.InvalidArgument("invalid `user_id`")
	}
	viewType, _, err := viewPayload(payload)
	if err != nil || viewType != "home" {
		return domain.View{}, domain.ErrInvalidView
	}
	current, err := m.Store.GetPublishedView(ctx, workspaceID, target, appID)
	if errors.Is(err, store.ErrNotFound) {
		return m.createView(ctx, workspaceID, appID, target, payload, "", "", "", "view.published", "")
	}
	if err != nil {
		return domain.View{}, err
	}
	return m.updateView(ctx, workspaceID, actor, current, payload, expectedHash, "view.published")
}

func (m Messages) PushView(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.UserID, appID domain.AppID, triggerID, payload string, execution domain.WorkflowStepID) (domain.View, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, actor); err != nil {
		return domain.View{}, err
	}
	if err := requireModalPayload(payload); err != nil {
		return domain.View{}, err
	}
	trigger, err := m.consumeAppTrigger(ctx, workspaceID, appID, triggerID)
	if err != nil {
		return domain.View{}, err
	}
	parent, err := m.Store.GetLatestView(ctx, workspaceID, trigger.UserID, appID, "modal")
	if errors.Is(err, store.ErrNotFound) {
		return m.createView(ctx, workspaceID, appID, trigger.UserID, payload, "", "", "", "view.pushed", execution)
	}
	if err != nil {
		return domain.View{}, err
	}
	if depth, err := m.viewStackDepth(ctx, parent); err != nil {
		return domain.View{}, err
	} else if depth >= 3 {
		return domain.View{}, domain.ErrViewPushLimit
	}
	return m.createView(ctx, workspaceID, appID, trigger.UserID, payload, parent.RootViewID, parent.ID, "", "view.pushed", execution)
}

func (m Messages) UpdateView(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.UserID, appID domain.AppID, viewID, externalID, payload, expectedHash string) (domain.View, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, actor); err != nil {
		return domain.View{}, err
	}
	if (strings.TrimSpace(viewID) == "") == (strings.TrimSpace(externalID) == "") {
		return domain.View{}, domain.ErrInvalidView
	}
	var current domain.View
	var err error
	if strings.TrimSpace(viewID) != "" {
		current, err = m.Store.GetView(ctx, workspaceID, domain.ViewID(strings.TrimSpace(viewID)))
	} else {
		current, err = m.Store.GetViewByExternalID(ctx, workspaceID, appID, strings.TrimSpace(externalID))
	}
	if err != nil {
		return domain.View{}, err
	}
	if current.AppID != appID {
		return domain.View{}, store.ErrNotFound
	}
	return m.updateView(ctx, workspaceID, actor, current, payload, expectedHash, "view.updated")
}

func (m Messages) CurrentModalView(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID) (domain.View, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return domain.View{}, err
	}
	return m.Store.GetCurrentView(ctx, workspaceID, userID, "modal")
}

func (m Messages) createView(ctx context.Context, workspaceID domain.WorkspaceID, appID domain.AppID, user domain.UserID, payload string, rootID, previousID domain.ViewID, externalID, topic string, execution domain.WorkflowStepID) (domain.View, error) {
	viewType, payloadExternalID, err := viewPayload(payload)
	if err != nil {
		return domain.View{}, err
	}
	if externalID == "" {
		externalID = payloadExternalID
	}
	id, err := domain.NewViewID()
	if err != nil {
		return domain.View{}, err
	}
	now := time.Now().UTC()
	payload, err = normalizeViewPayload(id, payload)
	if err != nil {
		return domain.View{}, err
	}
	value := domain.View{ID: id, AppID: appID, WorkspaceID: domain.WorkspaceID(workspaceID), UserID: domain.UserID(user), Type: viewType, ExternalID: externalID, Payload: payload, Hash: viewHash(id, payload, now), FunctionExecutionID: execution, CreatedAt: now, UpdatedAt: now}
	if rootID == "" {
		value.RootViewID = id
	} else {
		value.RootViewID = rootID
	}
	value.PreviousViewID = previousID
	event, err := newEvent(value.WorkspaceID, user, events.NewPayload(topic, events.String("view_id", string(value.ID)), events.String("app_id", string(appID)), events.String("user_id", string(user)), viewRevision(value)), now)
	if err != nil {
		return domain.View{}, err
	}
	if err := m.Store.CreateView(ctx, value, event); err != nil {
		return domain.View{}, err
	}
	return value, nil
}

func (m Messages) updateView(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.UserID, current domain.View, payload, expectedHash, topic string) (domain.View, error) {
	viewType, externalID, err := viewPayload(payload)
	if err != nil {
		return domain.View{}, err
	}
	// A view keeps its surface for life: a modal cannot become a Home tab
	// through views.update, or it would leave the modal stack while still
	// being addressed as a modal.
	if viewType != current.Type {
		return domain.View{}, domain.ErrInvalidView
	}
	if externalID == "" {
		externalID = current.ExternalID
	}
	now := time.Now().UTC()
	payload, err = normalizeViewPayload(current.ID, payload)
	if err != nil {
		return domain.View{}, err
	}
	value := current
	value.ExternalID = externalID
	value.Payload = payload
	value.State = carriedViewState(current.State, payload)
	value.Errors = nil
	value.Hash = viewHash(value.ID, value.Payload, now)
	value.UpdatedAt = now
	value.UserID = current.UserID
	event, err := newEvent(workspaceID, actor, events.NewPayload(topic, events.String("view_id", string(value.ID)), events.String("app_id", string(value.AppID)), events.String("user_id", string(value.UserID)), viewRevision(value)), now)
	if err != nil {
		return domain.View{}, err
	}
	return m.Store.UpdateView(ctx, value, expectedHash, event)
}

// carriedViewState keeps the entries of a view's state whose block_id and
// action_id still name an element of the same type in the replacement
// payload. Slack preserves what a user typed across views.update and
// response_action "update" exactly this way, which is why apps are told to
// keep block_id and action_id stable between versions of a view.
func carriedViewState(state, payload string) string {
	if strings.TrimSpace(state) == "" {
		return ""
	}
	var previous struct {
		Values map[string]map[string]map[string]any `json:"values"`
	}
	if json.Unmarshal([]byte(state), &previous) != nil || len(previous.Values) == 0 {
		return ""
	}
	var view struct {
		Blocks []map[string]any `json:"blocks"`
	}
	if json.Unmarshal([]byte(payload), &view) != nil {
		return ""
	}
	elementTypes := make(map[[2]string]string)
	for _, block := range view.Blocks {
		blockID := strings.TrimSpace(stringValue(block["block_id"]))
		var candidates []any
		if elements, ok := block["elements"].([]any); ok {
			candidates = append(candidates, elements...)
		}
		for _, name := range []string{"element", "accessory"} {
			if element, ok := block[name].(map[string]any); ok {
				candidates = append(candidates, element)
			}
		}
		for _, raw := range candidates {
			element, _ := raw.(map[string]any)
			if actionID := strings.TrimSpace(stringValue(element["action_id"])); actionID != "" {
				elementTypes[[2]string{blockID, actionID}] = strings.TrimSpace(stringValue(element["type"]))
			}
		}
	}
	carried := make(map[string]map[string]map[string]any)
	for blockID, actions := range previous.Values {
		for actionID, value := range actions {
			elementType, exists := elementTypes[[2]string{blockID, actionID}]
			if !exists || (stringValue(value["type"]) != "" && stringValue(value["type"]) != elementType) {
				continue
			}
			if carried[blockID] == nil {
				carried[blockID] = make(map[string]map[string]any)
			}
			carried[blockID][actionID] = value
		}
	}
	if len(carried) == 0 {
		return ""
	}
	encoded, err := json.Marshal(map[string]any{"values": carried})
	if err != nil {
		return ""
	}
	return string(encoded)
}

func (m Messages) deleteView(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.UserID, current domain.View, clear bool, topic string) error {
	event, err := newEvent(workspaceID, actor, events.NewPayload(topic,
		events.String("view_id", string(current.ID)),
		events.String("app_id", string(current.AppID)),
		events.String("user_id", string(current.UserID)),
		events.Bool("is_cleared", clear),
	), time.Now().UTC())
	if err != nil {
		return err
	}
	return m.Store.DeleteView(ctx, workspaceID, current.UserID, current.ID, clear, event)
}

func workflowJSON(raw string, allowEmpty bool, array bool) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" && allowEmpty {
		if array {
			return "[]", nil
		}
		return "{}", nil
	}
	if raw == "" {
		return "", domain.ErrInvalidWorkflowStep
	}
	var value any
	if err := json.Unmarshal([]byte(raw), &value); err != nil {
		return "", domain.ErrInvalidWorkflowStep
	}
	if array {
		if _, ok := value.([]any); !ok {
			return "", domain.ErrInvalidWorkflowStep
		}
	} else {
		if _, ok := value.(map[string]any); !ok {
			return "", domain.ErrInvalidWorkflowStep
		}
	}
	return raw, nil
}

func (m Messages) WorkflowStepCompleted(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.UserID, executeID, outputs string) error {
	return m.setWorkflowStep(ctx, workspaceID, actor, executeID, domain.WorkflowStepCompleted, outputs, "")
}

func (m Messages) WorkflowStepFailed(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.UserID, executeID, failure string) error {
	failure, err := workflowJSON(failure, false, false)
	if err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(failure), &fields); err != nil {
		return domain.ErrInvalidWorkflowStep
	}
	var message string
	if raw, ok := fields["message"]; !ok || json.Unmarshal(raw, &message) != nil || strings.TrimSpace(message) == "" {
		return domain.ErrInvalidWorkflowStep
	}
	return m.setWorkflowStep(ctx, workspaceID, actor, executeID, domain.WorkflowStepFailed, "", failure)
}

func (m Messages) WorkflowUpdateStep(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.UserID, editID, inputs, outputs, stepName, imageURL string) error {
	if strings.TrimSpace(editID) == "" {
		return domain.ErrInvalidWorkflowStep
	}
	inputs, err := workflowJSON(inputs, true, false)
	if err != nil {
		return err
	}
	outputs, err = workflowJSON(outputs, true, true)
	if err != nil {
		return err
	}
	return m.setWorkflowStepWithValues(ctx, workspaceID, actor, editID, domain.WorkflowStepConfigured, func(step *domain.WorkflowStep) {
		step.EditID, step.Inputs, step.Outputs = editID, inputs, outputs
		step.StepName, step.ImageURL = strings.TrimSpace(stepName), strings.TrimSpace(imageURL)
	})
}

func (m Messages) setWorkflowStep(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.UserID, executeID string, status domain.WorkflowStepStatus, outputs, failure string) error {
	if strings.TrimSpace(executeID) == "" {
		return domain.ErrInvalidWorkflowStep
	}
	outputsJSON := "{}"
	if status == domain.WorkflowStepCompleted {
		var err error
		outputsJSON, err = workflowJSON(outputs, true, false)
		if err != nil {
			return err
		}
	}
	return m.setWorkflowStepWithValues(ctx, workspaceID, actor, executeID, status, func(step *domain.WorkflowStep) {
		step.Outputs, step.Error = outputsJSON, failure
	})
}

// setWorkflowStepWithValues moves one step to status and lets apply change the
// fields that operation owns. Every other field comes from the stored step, so
// recording an outcome keeps the step's run, app, function and inputs, and the
// step stays in its run's WorkflowRunSteps.
func (m Messages) setWorkflowStepWithValues(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.UserID, id string, status domain.WorkflowStepStatus, apply func(*domain.WorkflowStep)) error {
	if err := m.authorizeWorkspace(ctx, workspaceID, actor); err != nil {
		return err
	}
	// A step that has finished has finished. Nothing here refused a second
	// answer, so an app could report success for a step that had already
	// failed, fail one that had already succeeded, or overwrite one that was
	// cancelled when its workflow was deleted underneath it — and because a
	// run's status is driven by its steps, that rewrote the outcome of a run
	// that was already over.
	//
	// The check is here rather than in WorkflowStepCompleted and
	// WorkflowStepFailed because it is one rule about one row, and a caller
	// that forgets it is the defect. Reading the step first also costs nothing
	// that the write did not already cost.
	current, err := m.Store.GetWorkflowStep(ctx, workspaceID, domain.WorkflowStepID(id))
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if err == nil && current.Status.Terminal() && current.Status != status {
		return domain.ErrInvalidWorkflowStep
	}
	value := current
	if err != nil {
		value = domain.WorkflowStep{ID: domain.WorkflowStepID(id), WorkspaceID: workspaceID, UserID: actor}
	}
	value.Status = status
	apply(&value)
	now := time.Now().UTC()
	value.UpdatedAt = now
	event, err := newEvent(workspaceID, actor, events.NewPayload("workflow.step_"+string(value.Status), events.String("workflow_step_id", id)), now)
	if err != nil {
		return err
	}
	return m.Store.SetWorkflowStep(ctx, value, event)
}

func (m Messages) OpenDialog(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.UserID, appID domain.AppID, triggerID, payload string) error {
	if err := m.authorizeWorkspace(ctx, workspaceID, actor); err != nil {
		return err
	}
	// The dialog is validated before the trigger is spent, as a view is, so
	// an app can correct it and retry within the trigger's lifetime.
	payload = strings.TrimSpace(payload)
	definition, err := domain.ParseDialog(payload)
	if err != nil {
		return err
	}
	// Slack refuses a dialog its app could not receive the submission of
	// (app_missing_action_url). An app that is not installed here has no
	// trigger to spend either, so that is left to the trigger check.
	_, parsed, err := m.installedApp(ctx, workspaceID, appID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if err == nil && (!parsed.InteractivityEnabled || (!parsed.SocketModeEnabled && parsed.InteractivityRequestURL == "")) {
		return domain.ErrAppMissingActionURL
	}
	trigger, err := m.consumeAppTrigger(ctx, workspaceID, appID, triggerID)
	if err != nil {
		return err
	}
	id, err := domain.NewDialogID()
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	value := domain.Dialog{ID: id, WorkspaceID: workspaceID, UserID: trigger.UserID, AppID: appID, Payload: payload, CreatedAt: now}
	event, err := newEvent(workspaceID, actor, events.NewPayload("dialog.opened",
		events.String("dialog_id", string(id)), events.String("callback_id", strings.TrimSpace(definition.CallbackID)),
		events.String("app_id", string(appID)), events.String("user_id", string(trigger.UserID)),
	), now)
	if err != nil {
		return err
	}
	return m.Store.CreateDialog(ctx, value, event)
}

func (m Messages) BotInfo(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.UserID, botID domain.BotID) (domain.Bot, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, actor); err != nil {
		return domain.Bot{}, err
	}
	if strings.TrimSpace(string(botID)) == "" {
		return domain.Bot{}, domain.ErrInvalidBot
	}
	return m.Store.GetBot(ctx, workspaceID, botID)
}

func (m Messages) MigrationExchange(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.UserID, ids []domain.UserID, toOld bool) (domain.MigrationExchange, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, actor); err != nil {
		return domain.MigrationExchange{}, err
	}
	seen := make(map[domain.UserID]struct{}, len(ids))
	values := make([]domain.UserID, 0, len(ids))
	for _, id := range ids {
		id = domain.UserID(strings.TrimSpace(string(id)))
		if id == "" {
			continue
		}
		if _, exists := seen[id]; exists {
			continue
		}
		seen[id] = struct{}{}
		values = append(values, id)
	}
	if len(values) == 0 || len(values) > 400 {
		return domain.MigrationExchange{}, domain.ErrInvalidMigration
	}
	result := domain.MigrationExchange{WorkspaceID: workspaceID, UserIDMap: make(map[domain.UserID]domain.UserID, len(values)), InvalidUserIDs: make([]domain.UserID, 0)}
	for _, id := range values {
		migration, err := m.Store.FindUserMigration(ctx, workspaceID, id)
		if errors.Is(err, store.ErrNotFound) {
			result.InvalidUserIDs = append(result.InvalidUserIDs, id)
			continue
		}
		if err != nil {
			return domain.MigrationExchange{}, err
		}
		if toOld {
			result.UserIDMap[id] = migration.OldID
		} else {
			result.UserIDMap[id] = migration.GlobalID
		}
	}
	return result, nil
}

func (m Messages) OAuthExchange(ctx context.Context, clientID, clientSecret, code, redirectURI string) (domain.OAuthToken, error) {
	return m.oauthExchange(ctx, clientID, clientSecret, code, redirectURI, "", "user", false)
}

func (m Messages) OAuthV2Exchange(ctx context.Context, clientID, clientSecret, code, redirectURI string, userOnly bool) (domain.OAuthToken, error) {
	tokenType := domain.TokenBot
	if userOnly {
		tokenType = domain.TokenUser
	}
	return m.oauthExchange(ctx, clientID, clientSecret, code, redirectURI, "", tokenType, true)
}

const oauthRotatingTokenLifetime = 12 * time.Hour

func (m Messages) oauthExchange(ctx context.Context, clientID, clientSecret, code, redirectURI, codeVerifier string, tokenType domain.TokenType, rotationAllowed bool) (domain.OAuthToken, error) {
	clientID = strings.TrimSpace(clientID)
	clientSecret = strings.TrimSpace(clientSecret)
	code = strings.TrimSpace(code)
	if clientID == "" || clientSecret == "" || code == "" {
		return domain.OAuthToken{}, domain.ErrInvalidOAuth
	}
	client, err := m.Store.GetOAuthClient(ctx, clientID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return domain.OAuthToken{}, domain.ErrInvalidOAuthClient
		}
		return domain.OAuthToken{}, err
	}
	if !secretDigestsEqual(client.SecretHash, domain.HashToken(clientSecret)) {
		return domain.OAuthToken{}, domain.ErrBadOAuthClientSecret
	}
	return m.redeemOAuthGrant(ctx, client, code, redirectURI, codeVerifier, tokenType, rotationAllowed)
}

// redeemOAuthGrant takes a verified client, never a request-supplied digest.
// The repository rechecks it when it atomically consumes the one-time code.
func (m Messages) redeemOAuthGrant(ctx context.Context, client domain.OAuthClient, code, redirectURI, codeVerifier string, tokenType domain.TokenType, rotationAllowed bool) (domain.OAuthToken, error) {
	var err error
	rotating := false
	if rotationAllowed {
		app, _, appErr := m.Store.GetApp(ctx, client.AppID)
		if appErr == nil {
			rotating = app.TokenRotationEnabled
		} else if !errors.Is(appErr, store.ErrNotFound) {
			return domain.OAuthToken{}, appErr
		}
	}
	var accessToken string
	if tokenType == "bot" && rotating {
		accessToken, err = domain.NewRotatingBotToken()
	} else if tokenType == domain.TokenBot {
		accessToken, err = domain.NewBotToken()
	} else if rotating {
		accessToken, err = domain.NewRotatingUserToken()
	} else {
		accessToken, err = domain.NewUserToken()
	}
	if err != nil {
		return domain.OAuthToken{}, err
	}
	exchange := domain.OAuthToken{TokenType: tokenType, CodeVerifier: codeVerifier}
	if tokenType == domain.TokenBot {
		if rotating {
			exchange.AuthedUserAccessToken, err = domain.NewRotatingUserToken()
		} else {
			exchange.AuthedUserAccessToken, err = domain.NewUserToken()
		}
		if err != nil {
			return domain.OAuthToken{}, err
		}
	}
	if rotating {
		exchange.RefreshToken, err = domain.NewRefreshToken()
		if err != nil {
			return domain.OAuthToken{}, err
		}
		exchange.ExpiresAt = time.Now().UTC().Add(oauthRotatingTokenLifetime)
		if tokenType == domain.TokenBot {
			exchange.AuthedUserRefreshToken, err = domain.NewRefreshToken()
			if err != nil {
				return domain.OAuthToken{}, err
			}
			exchange.AuthedUserExpiresAt = exchange.ExpiresAt
		}
	}
	token, err := m.Store.ExchangeOAuthCode(ctx, client, code, strings.TrimSpace(redirectURI), accessToken, exchange)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return domain.OAuthToken{}, domain.ErrInvalidOAuth
		}
		return domain.OAuthToken{}, err
	}
	token.AppID = client.AppID
	// The store decides the issued type: a user-scope-only grant redeems for
	// the installer's user token even when a bot token was asked for.
	if token.TokenType.IsBot() {
		if err := m.announceAppInstalled(ctx, token.AppID, token.WorkspaceID, token.InstallerID); err != nil {
			return domain.OAuthToken{}, err
		}
	}
	token = m.createInstallIncomingWebhook(ctx, token)
	return token, nil
}

// announceAppInstalled journals app_installed for a freshly issued bot token.
// Slack dispatches it to the newly installed app itself, so it is
// target-routed and automatic (no manifest subscription). A re-exchange
// re-announces the install, which is the observable Slack behavior for a
// reinstall.
func (m Messages) announceAppInstalled(ctx context.Context, appID domain.AppID, workspaceID domain.WorkspaceID, installer domain.UserID) error {
	if appID == "" || workspaceID == "" {
		return nil
	}
	installed, err := newEvent(workspaceID, installer, events.NewPayload("app.installed",
		events.String("app_id", string(appID)),
		events.String("target_app_id", string(appID)),
	), time.Now().UTC())
	if err != nil {
		return err
	}
	return m.Store.AppendEvent(ctx, installed)
}

func (m Messages) OAuthV2Refresh(ctx context.Context, clientID, clientSecret, refreshToken string) (domain.OAuthToken, error) {
	clientID = strings.TrimSpace(clientID)
	clientSecret = strings.TrimSpace(clientSecret)
	refreshToken = strings.TrimSpace(refreshToken)
	if clientID == "" || clientSecret == "" || refreshToken == "" {
		return domain.OAuthToken{}, domain.ErrInvalidOAuth
	}
	client, err := m.Store.GetOAuthClient(ctx, clientID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return domain.OAuthToken{}, domain.ErrInvalidOAuthClient
		}
		return domain.OAuthToken{}, err
	}
	if !secretDigestsEqual(client.SecretHash, domain.HashToken(clientSecret)) {
		return domain.OAuthToken{}, domain.ErrBadOAuthClientSecret
	}
	app, _, err := m.Store.GetApp(ctx, client.AppID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return domain.OAuthToken{}, domain.ErrInvalidOAuth
		}
		return domain.OAuthToken{}, err
	}
	if !app.TokenRotationEnabled {
		return domain.OAuthToken{}, domain.ErrInvalidOAuth
	}
	grant, err := m.Store.LookupOAuthRefreshToken(ctx, clientID, refreshToken)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return domain.OAuthToken{}, domain.ErrInvalidOAuth
		}
		return domain.OAuthToken{}, err
	}
	var nextAccessToken string
	if grant.TokenType.IsBot() {
		nextAccessToken, err = domain.NewRotatingBotToken()
	} else {
		nextAccessToken, err = domain.NewRotatingUserToken()
	}
	if err != nil {
		return domain.OAuthToken{}, err
	}
	nextRefreshToken, err := domain.NewRefreshToken()
	if err != nil {
		return domain.OAuthToken{}, err
	}
	expiresAt := time.Now().UTC().Add(oauthRotatingTokenLifetime)
	token, err := m.Store.ExchangeOAuthRefreshToken(ctx, clientID, clientSecret, refreshToken, nextAccessToken, nextRefreshToken, expiresAt)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return domain.OAuthToken{}, domain.ErrInvalidOAuth
		}
		return domain.OAuthToken{}, err
	}
	return token, nil
}

func (m Messages) OAuthV2ExchangeToken(ctx context.Context, clientID, clientSecret, accessToken string) (domain.OAuthToken, error) {
	clientID = strings.TrimSpace(clientID)
	clientSecret = strings.TrimSpace(clientSecret)
	accessToken = strings.TrimSpace(accessToken)
	if clientID == "" || clientSecret == "" || accessToken == "" {
		return domain.OAuthToken{}, domain.ErrInvalidOAuth
	}
	client, err := m.Store.GetOAuthClient(ctx, clientID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return domain.OAuthToken{}, domain.ErrInvalidOAuthClient
		}
		return domain.OAuthToken{}, err
	}
	if !secretDigestsEqual(client.SecretHash, domain.HashToken(clientSecret)) {
		return domain.OAuthToken{}, domain.ErrBadOAuthClientSecret
	}
	app, _, err := m.Store.GetApp(ctx, client.AppID)
	if err != nil || !app.TokenRotationEnabled {
		if errors.Is(err, store.ErrNotFound) || err == nil {
			return domain.OAuthToken{}, domain.ErrInvalidOAuth
		}
		return domain.OAuthToken{}, err
	}
	record, err := m.Store.LookupToken(ctx, accessToken)
	if err != nil || record.Revoked || record.AppID != client.AppID || !record.ExpiresAt.IsZero() || !record.TokenType.Valid() ||
		// An execution-scoped token lives only as long as its execution; it is
		// never exchanged for a long-lived rotating one.
		record.FunctionExecutionID != "" {
		if errors.Is(err, store.ErrNotFound) || err == nil {
			return domain.OAuthToken{}, domain.ErrInvalidOAuth
		}
		return domain.OAuthToken{}, err
	}
	var nextAccessToken string
	if record.TokenType == "bot" {
		nextAccessToken, err = domain.NewRotatingBotToken()
	} else {
		nextAccessToken, err = domain.NewRotatingUserToken()
	}
	if err != nil {
		return domain.OAuthToken{}, err
	}
	nextRefreshToken, err := domain.NewRefreshToken()
	if err != nil {
		return domain.OAuthToken{}, err
	}
	token, err := m.Store.ExchangeOAuthAccessToken(ctx, clientID, clientSecret, accessToken, nextAccessToken, nextRefreshToken, time.Now().UTC().Add(oauthRotatingTokenLifetime))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return domain.OAuthToken{}, domain.ErrInvalidOAuth
		}
		return domain.OAuthToken{}, err
	}
	return token, nil
}

func (m Messages) CreateRTMConnection(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID) (domain.RTMConnection, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return domain.RTMConnection{}, err
	}
	id, err := domain.NewRTMConnectionID()
	if err != nil {
		return domain.RTMConnection{}, err
	}
	// The ticket carries the journal tail as it is at this moment, so the
	// stream opens on what happens next rather than replaying everything that
	// already happened. Taking it here — not when the socket opens — means the
	// dial is not a gap: events posted while the client connects are delivered.
	cursor, err := m.Store.LatestEventSequence(ctx, workspaceID)
	if err != nil {
		return domain.RTMConnection{}, err
	}
	value := domain.RTMConnection{ID: id, WorkspaceID: workspaceID, UserID: userID, ExpiresAt: time.Now().UTC().Add(30 * time.Second), Cursor: cursor}
	if err := m.Store.CreateRTMConnection(ctx, value); err != nil {
		return domain.RTMConnection{}, err
	}
	return value, nil
}

func (m Messages) ConsumeRTMConnection(ctx context.Context, id string) (domain.RTMConnection, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return domain.RTMConnection{}, store.ErrNotFound
	}
	return m.Store.ConsumeRTMConnection(ctx, id)
}

func (m Messages) UserByEmail(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, email string) (domain.User, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return domain.User{}, err
	}
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" || len(email) > 320 {
		return domain.User{}, store.ErrNotFound
	}
	return m.describedUser(ctx)(m.Store.FindUserByEmail(ctx, workspaceID, email))
}

// SetUserProfile replaces targetID's editable profile on behalf of actorID.
// A member edits their own; editing someone else's is the administrator
// editing users.profile.set's user argument describes (authorizeProfileEdit).
func (m Messages) SetUserProfile(ctx context.Context, workspaceID domain.WorkspaceID, actorID, targetID domain.UserID, profile domain.UserProfile) (domain.User, error) {
	if targetID == "" {
		targetID = actorID
	}
	if err := m.authorizeProfileEdit(ctx, workspaceID, actorID, targetID); err != nil {
		return domain.User{}, err
	}
	profile.DisplayName = strings.TrimSpace(profile.DisplayName)
	profile.Title = strings.TrimSpace(profile.Title)
	profile.Pronouns = strings.TrimSpace(profile.Pronouns)
	profile.FirstName = strings.TrimSpace(profile.FirstName)
	profile.LastName = strings.TrimSpace(profile.LastName)
	profile.Phone = strings.TrimSpace(profile.Phone)
	profile.Timezone = strings.TrimSpace(profile.Timezone)
	if profile.Timezone != "" {
		// Only a zone this host can resolve is stored: a profile's local time
		// and the user object's tz_offset are computed from it, and a name
		// nothing can load would make both silently wrong.
		if _, err := time.LoadLocation(profile.Timezone); err != nil || profile.Timezone == "Local" || len(profile.Timezone) > 64 {
			return domain.User{}, domain.ErrInvalidProfile
		}
	}
	profile.StatusText = strings.TrimSpace(profile.StatusText)
	profile.StatusEmoji = strings.TrimSpace(profile.StatusEmoji)
	profile.Image24 = strings.TrimSpace(profile.Image24)
	profile.Image32 = strings.TrimSpace(profile.Image32)
	profile.Image48 = strings.TrimSpace(profile.Image48)
	profile.Image72 = strings.TrimSpace(profile.Image72)
	profile.Image192 = strings.TrimSpace(profile.Image192)
	profile.Image512 = strings.TrimSpace(profile.Image512)
	profile.Image1024 = strings.TrimSpace(profile.Image1024)
	if profile.StatusText == "" && profile.StatusEmoji == "" {
		// Slack clears a custom status only when both fields are empty. Keeping a
		// deadline attached to an already-cleared status would later publish a
		// second, invented profile change.
		profile.StatusExpiration = time.Time{}
	} else if !profile.StatusExpiration.IsZero() {
		profile.StatusExpiration = profile.StatusExpiration.UTC().Truncate(time.Second)
		if !profile.StatusExpiration.After(time.Now().UTC()) {
			return domain.User{}, domain.ErrInvalidProfile
		}
	}
	if len(profile.FirstName) > 80 || len(profile.LastName) > 80 || len(profile.Phone) > 64 ||
		len(profile.DisplayName) > 80 || len(profile.Title) > 150 || len(profile.Pronouns) > 40 || len(profile.StatusText) > 100 || len(profile.StatusEmoji) > 64 || len(profile.Image24) > 2048 || len(profile.Image32) > 2048 || len(profile.Image48) > 2048 || len(profile.Image72) > 2048 || len(profile.Image192) > 2048 || len(profile.Image512) > 2048 || len(profile.Image1024) > 2048 {
		return domain.User{}, domain.ErrInvalidProfile
	}
	if err := m.validateStatusEmoji(ctx, workspaceID, profile.StatusEmoji, domain.ErrInvalidProfile); err != nil {
		return domain.User{}, err
	}
	current, err := m.Store.GetUser(ctx, targetID)
	if err != nil || current.WorkspaceID != workspaceID {
		return domain.User{}, store.ErrNotFound
	}
	if profile.FirstName == "" && profile.LastName == "" {
		// A member's full name is never cleared: a profile that names neither
		// part, as every writer that changes something else sends for a
		// member whose name was never written through the profile, keeps it.
		profile.FirstName, profile.LastName = current.NameParts()
	}
	statusChanged := current.Profile.StatusText != profile.StatusText ||
		current.Profile.StatusEmoji != profile.StatusEmoji ||
		!current.Profile.StatusExpiration.Equal(profile.StatusExpiration)
	updated := current
	updated.Profile = profile
	if realName := domain.JoinRealName(profile.FirstName, profile.LastName); realName != "" {
		updated.RealName = realName
	}
	now := time.Now().UTC()
	payload, err := events.UserChangePayload("user.profile_changed", updated, false, statusChanged, now)
	if err != nil {
		return domain.User{}, err
	}
	event, err := newEvent(workspaceID, actorID, payload, now)
	if err != nil {
		return domain.User{}, err
	}
	return m.Store.UpdateUserProfile(ctx, workspaceID, targetID, profile, event)
}

// authorizeProfileEdit decides whether actorID may change targetID's profile.
// Everyone may change their own. Changing another member's is an
// administrator's act, and an administrator's or owner's profile is changed
// only by the primary owner, so one administrator cannot rewrite another's
// identity.
func (m Messages) authorizeProfileEdit(ctx context.Context, workspaceID domain.WorkspaceID, actorID, targetID domain.UserID) error {
	if err := m.authorizeWorkspace(ctx, workspaceID, actorID); err != nil {
		return err
	}
	if targetID == actorID {
		return nil
	}
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
		return err
	}
	target, err := m.Store.GetWorkspaceMembership(ctx, workspaceID, targetID)
	if err != nil {
		return store.ErrNotFound
	}
	if target.Role == domain.WorkspaceRoleMember {
		return nil
	}
	actor, err := m.Store.GetWorkspaceMembership(ctx, workspaceID, actorID)
	if err != nil {
		return err
	}
	if !actor.PrimaryOwner {
		return domain.ErrCannotUpdateAdminUser
	}
	return nil
}

func (m Messages) validateStatusEmoji(ctx context.Context, workspaceID domain.WorkspaceID, value string, invalid error) error {
	if value == "" {
		return nil
	}
	if !strings.HasPrefix(value, ":") || !strings.HasSuffix(value, ":") {
		return invalid
	}
	name := normalizeEmojiName(value)
	if !validEmojiName(name) {
		return invalid
	}
	if _, _, ok := slackemoji.ParseReactionName(name); ok {
		return nil
	}
	custom, err := m.Store.ListEmojis(ctx, workspaceID)
	if err != nil {
		return err
	}
	for _, candidate := range custom {
		if normalizeEmojiName(candidate.Name) == name {
			return nil
		}
	}
	return invalid
}

func normalizeScheduledStatus(statusText, statusEmoji string, startsAt, endsAt time.Time, now time.Time) (string, string, time.Time, time.Time, error) {
	statusText = strings.TrimSpace(statusText)
	statusEmoji = strings.TrimSpace(statusEmoji)
	startsAt = startsAt.UTC().Truncate(time.Second)
	endsAt = endsAt.UTC().Truncate(time.Second)
	if (statusText == "" && statusEmoji == "") || len(statusText) > 100 || len(statusEmoji) > 64 ||
		!startsAt.After(now.UTC()) || !endsAt.After(startsAt) {
		return "", "", time.Time{}, time.Time{}, domain.ErrInvalidScheduledStatus
	}
	return statusText, statusEmoji, startsAt, endsAt, nil
}

func (m Messages) ScheduleUserStatus(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, statusText, statusEmoji string, startsAt, endsAt time.Time) (domain.ScheduledStatus, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return domain.ScheduledStatus{}, err
	}
	now := time.Now().UTC()
	statusText, statusEmoji, startsAt, endsAt, err := normalizeScheduledStatus(statusText, statusEmoji, startsAt, endsAt, now)
	if err != nil {
		return domain.ScheduledStatus{}, err
	}
	if err := m.validateStatusEmoji(ctx, workspaceID, statusEmoji, domain.ErrInvalidScheduledStatus); err != nil {
		return domain.ScheduledStatus{}, err
	}
	id, err := domain.NewScheduledStatusID()
	if err != nil {
		return domain.ScheduledStatus{}, err
	}
	value := domain.ScheduledStatus{ID: id, WorkspaceID: workspaceID, UserID: userID, StatusText: statusText, StatusEmoji: statusEmoji, StartsAt: startsAt, EndsAt: endsAt, CreatedAt: now, UpdatedAt: now}
	if err := m.Store.CreateScheduledStatus(ctx, value); err != nil {
		if errors.Is(err, store.ErrScheduledStatusLimit) {
			return domain.ScheduledStatus{}, domain.ErrScheduledStatusLimit
		}
		return domain.ScheduledStatus{}, err
	}
	return value, nil
}

func (m Messages) ScheduledUserStatuses(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID) ([]domain.ScheduledStatus, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return nil, err
	}
	return m.Store.ListScheduledStatuses(ctx, workspaceID, userID)
}

func (m Messages) UpdateScheduledUserStatus(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, id domain.ScheduledStatusID, statusText, statusEmoji string, startsAt, endsAt time.Time) (domain.ScheduledStatus, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return domain.ScheduledStatus{}, err
	}
	now := time.Now().UTC()
	statusText, statusEmoji, startsAt, endsAt, err := normalizeScheduledStatus(statusText, statusEmoji, startsAt, endsAt, now)
	if err != nil {
		return domain.ScheduledStatus{}, err
	}
	if err := m.validateStatusEmoji(ctx, workspaceID, statusEmoji, domain.ErrInvalidScheduledStatus); err != nil {
		return domain.ScheduledStatus{}, err
	}
	current, err := m.Store.GetScheduledStatus(ctx, workspaceID, userID, id)
	if err != nil {
		return domain.ScheduledStatus{}, err
	}
	current.StatusText, current.StatusEmoji = statusText, statusEmoji
	current.StartsAt, current.EndsAt, current.UpdatedAt = startsAt, endsAt, now
	if err := m.Store.UpdateScheduledStatus(ctx, current); err != nil {
		return domain.ScheduledStatus{}, err
	}
	return current, nil
}

func (m Messages) DeleteScheduledUserStatus(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, id domain.ScheduledStatusID) error {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return err
	}
	return m.Store.DeleteScheduledStatus(ctx, workspaceID, userID, id)
}

// userPhotoContentTypes is the closed set of types a profile photo may be. It is
// an allow-list rather than an "image/" prefix test because the prefix admits
// image/svg+xml, which is a script container, and because the DECLARED type was
// the only thing ever checked.
//
// A member could upload an HTML document declared as image/png; the public
// capability URL then served it on the application origin, the browser sniffed
// it as a document, and the script in it read the victim's CSRF token. That is a
// session takeover, and it was reproduced end to end. The serving side needs its
// own defences — nosniff, a pinned content type — but the bytes must never reach
// storage in the first place: a stored file that is a lie is a defect wherever
// it is later served from.
var userPhotoContentTypes = map[string]bool{
	"image/png":  true,
	"image/jpeg": true,
	"image/gif":  true,
	"image/webp": true,
}

// userPhotoSniffLength is what http.DetectContentType reads. It is the whole
// algorithm's input, so nothing beyond it needs buffering.
const userPhotoSniffLength = 512

// normalizeImageContentType reduces a declared content type to the bare type,
// lower case, with the one alias clients actually send folded onto its
// registered name.
func normalizeImageContentType(value string) string {
	value = strings.TrimSpace(strings.ToLower(value))
	if index := strings.IndexByte(value, ';'); index >= 0 {
		value = strings.TrimSpace(value[:index])
	}
	if value == "image/jpg" {
		return "image/jpeg"
	}
	return value
}

// scriptableContentTypes are the types a browser will execute or render as a
// document. A byte stream that IS one of these must never be recorded as
// anything else, whatever the uploader called it: the recorded type is what
// every API client is told and what a viewer acts on.
var scriptableContentTypes = map[string]bool{
	"text/html":       true,
	"image/svg+xml":   true,
	"text/xml":        true,
	"application/xml": true,
}

// resolveUploadContentType decides the type a stored file is RECORDED with, and
// returns a reader that still yields every byte.
//
// The declared type used to be recorded verbatim, so files.upload published
// whatever the client said. Two disagreements matter and both are resolved in
// favour of the bytes: a stream that is a scriptable document called something
// harmless, and a declared image that is not that image. Every other
// disagreement keeps the declared type, because http.DetectContentType knows a
// small closed set and reports application/octet-stream for everything else —
// overriding on that would replace good metadata with none.
func resolveUploadContentType(declared string, source io.Reader) (string, io.Reader, error) {
	head := make([]byte, userPhotoSniffLength)
	read, err := io.ReadFull(source, head)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return "", nil, err
	}
	head = head[:read]
	rest := io.MultiReader(bytes.NewReader(head), source)
	sniffed := normalizeImageContentType(http.DetectContentType(head))
	normalized := normalizeImageContentType(declared)
	switch {
	case scriptableContentTypes[sniffed] && sniffed != normalized:
		return sniffed, rest, nil
	case strings.HasPrefix(normalized, "image/") && sniffed != normalized:
		return sniffed, rest, nil
	default:
		return declared, rest, nil
	}
}

// sniffUserPhoto reads enough of the stream to identify it and returns a reader
// that still yields every byte, so the caller streams the original bytes to the
// blob store rather than a copy held in memory.
func sniffUserPhoto(declared string, source io.Reader) (io.Reader, error) {
	head := make([]byte, userPhotoSniffLength)
	read, err := io.ReadFull(source, head)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, err
	}
	head = head[:read]
	sniffed := normalizeImageContentType(http.DetectContentType(head))
	if !userPhotoContentTypes[sniffed] || sniffed != declared {
		return nil, domain.ErrInvalidProfile
	}
	return io.MultiReader(bytes.NewReader(head), source), nil
}

func userPhotoURL(workspaceID domain.WorkspaceID, userID domain.UserID, token string) string {
	return "/users/" + string(workspaceID) + "/" + string(userID) + "/photo/" + token
}

func currentUserPhotoToken(workspaceID domain.WorkspaceID, user domain.User) string {
	prefix := "/users/" + string(workspaceID) + "/" + string(user.ID) + "/photo/"
	if strings.HasPrefix(user.Profile.Image24, prefix) {
		return strings.TrimPrefix(user.Profile.Image24, prefix)
	}
	return ""
}

func (m Messages) SetUserPhoto(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, mimeType string, size int64, source io.Reader) (domain.User, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return domain.User{}, err
	}
	if m.Blob == nil {
		return domain.User{}, domain.ErrBlobUnavailable
	}
	mimeType = normalizeImageContentType(mimeType)
	if !userPhotoContentTypes[mimeType] || size <= 0 || size > domain.MaxUserPhotoBytes || source == nil {
		return domain.User{}, domain.ErrInvalidProfile
	}
	user, err := m.Store.GetUser(ctx, userID)
	if err != nil || user.WorkspaceID != workspaceID || user.Deleted {
		return domain.User{}, store.ErrNotFound
	}
	// The bytes decide, not the label on them.
	source, err = sniffUserPhoto(mimeType, source)
	if err != nil {
		return domain.User{}, err
	}
	token, err := domain.PublicID("photo_")
	if err != nil {
		return domain.User{}, err
	}
	key := string(workspaceID) + "/users/" + string(userID) + "/" + token
	if _, err := m.Blob.Put(ctx, key, size, source); err != nil {
		if errors.Is(err, blob.ErrUnavailable) {
			return domain.User{}, domain.ErrBlobUnavailable
		}
		return domain.User{}, err
	}
	oldToken := currentUserPhotoToken(workspaceID, user)
	photoURL := userPhotoURL(workspaceID, userID, token)
	user.Profile.Image24, user.Profile.Image32, user.Profile.Image48, user.Profile.Image72, user.Profile.Image192, user.Profile.Image512, user.Profile.Image1024 = photoURL, photoURL, photoURL, photoURL, photoURL, photoURL, photoURL
	photoPayload, err := events.UserChangePayload("user.profile_changed", user, false, false, time.Now().UTC())
	if err != nil {
		return domain.User{}, err
	}
	event, err := newEvent(workspaceID, userID, photoPayload, time.Now().UTC())
	if err != nil {
		if cleanupErr := m.Blob.Delete(context.Background(), key); cleanupErr != nil {
			return domain.User{}, errors.Join(err, fmt.Errorf("blob cleanup: %w", cleanupErr))
		}
		return domain.User{}, err
	}
	// The profile change and the instruction to reclaim the replaced photo commit
	// together. They used to be two transactions, so a crash between them left a
	// blob nothing referenced and nothing would ever delete, and a failure of the
	// second reported failure for a profile change that had already succeeded.
	written := []events.Event{event}
	if oldToken != "" {
		cleanup, cleanupErr := newEvent(workspaceID, userID, events.BlobKey(events.UserPhotoBlobDeleteTopic, string(workspaceID)+"/users/"+string(userID)+"/"+oldToken), time.Now().UTC())
		if cleanupErr != nil {
			return domain.User{}, cleanupErr
		}
		written = append(written, cleanup)
	}
	updated, err := m.Store.UpdateUserProfile(ctx, workspaceID, userID, user.Profile, written...)
	if err != nil {
		if cleanupErr := m.Blob.Delete(context.Background(), key); cleanupErr != nil {
			return domain.User{}, errors.Join(err, fmt.Errorf("blob cleanup: %w", cleanupErr))
		}
		return domain.User{}, err
	}
	return updated, nil
}

func (m Messages) OpenUserPhoto(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, token string) (domain.User, io.ReadCloser, error) {
	if m.Blob == nil {
		return domain.User{}, nil, domain.ErrBlobUnavailable
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return domain.User{}, nil, store.ErrNotFound
	}
	user, err := m.Store.GetUser(ctx, userID)
	if err != nil || user.WorkspaceID != workspaceID || user.Deleted || currentUserPhotoToken(workspaceID, user) != token {
		return domain.User{}, nil, store.ErrNotFound
	}
	key := string(workspaceID) + "/users/" + string(userID) + "/" + token
	_, reader, err := m.Blob.Open(ctx, key)
	if errors.Is(err, blob.ErrUnavailable) {
		return domain.User{}, nil, domain.ErrBlobUnavailable
	}
	return user, reader, err
}

func (m Messages) DeleteUserPhoto(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID) error {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return err
	}
	user, err := m.Store.GetUser(ctx, userID)
	if err != nil || user.WorkspaceID != workspaceID || user.Deleted {
		return store.ErrNotFound
	}
	oldToken := currentUserPhotoToken(workspaceID, user)
	user.Profile.Image24, user.Profile.Image32, user.Profile.Image48, user.Profile.Image72, user.Profile.Image192, user.Profile.Image512, user.Profile.Image1024 = "", "", "", "", "", "", ""
	photoPayload, err := events.UserChangePayload("user.profile_changed", user, false, false, time.Now().UTC())
	if err != nil {
		return err
	}
	event, err := newEvent(workspaceID, userID, photoPayload, time.Now().UTC())
	if err != nil {
		return err
	}
	// As in SetUserPhoto: the profile change and the reclamation of the removed
	// photo are one unit, so a crash cannot leave an unreferenced blob behind.
	written := []events.Event{event}
	if oldToken != "" {
		cleanup, cleanupErr := newEvent(workspaceID, userID, events.BlobKey(events.UserPhotoBlobDeleteTopic, string(workspaceID)+"/users/"+string(userID)+"/"+oldToken), time.Now().UTC())
		if cleanupErr != nil {
			return cleanupErr
		}
		written = append(written, cleanup)
	}
	_, err = m.Store.UpdateUserProfile(ctx, workspaceID, userID, user.Profile, written...)
	return err
}

func (m Messages) SetUserPresence(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, presence domain.Presence) (domain.User, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return domain.User{}, err
	}
	if presence != domain.PresenceAuto && presence != domain.PresenceAway {
		return domain.User{}, domain.ErrInvalidPresence
	}
	user, err := m.Store.GetUser(ctx, userID)
	if err != nil {
		return domain.User{}, err
	}
	// The journal carries the presence others see, active or away, as
	// Slack's presence_change does: never the manual setting, whose auto is
	// not a presence.
	now := time.Now().UTC()
	user.Presence = presence
	event, err := newEvent(workspaceID, userID, events.NewPayload("user.presence_changed", events.String("user_id", string(userID)), events.String("presence", user.PresenceAt(now))), now)
	if err != nil {
		return domain.User{}, err
	}
	return m.Store.SetUserPresence(ctx, workspaceID, userID, presence, event)
}

func (m Messages) DoNotDisturbInfo(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, requestedID domain.UserID) (domain.DoNotDisturb, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return domain.DoNotDisturb{}, err
	}
	if requestedID == "" {
		requestedID = userID
	}
	// Slackbot never sets Do Not Disturb.
	if requestedID == domain.SlackbotUserID {
		return domain.DoNotDisturb{WorkspaceID: workspaceID, UserID: requestedID}, nil
	}
	requested, err := m.Store.GetUser(ctx, requestedID)
	if err != nil || requested.WorkspaceID != workspaceID || requested.Deleted {
		return domain.DoNotDisturb{}, store.ErrNotFound
	}
	if _, err := m.Store.GetWorkspaceMembership(ctx, workspaceID, requestedID); err != nil {
		return domain.DoNotDisturb{}, store.ErrNotFound
	}
	return m.Store.GetDoNotDisturb(ctx, workspaceID, requestedID)
}

func (m Messages) SetSnooze(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, minutes int64) (domain.DoNotDisturb, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return domain.DoNotDisturb{}, err
	}
	if minutes < 1 {
		return domain.DoNotDisturb{}, domain.ErrInvalidSnooze
	}
	// Slack's own code for a snooze past a day.
	if minutes > 1440 {
		return domain.DoNotDisturb{}, domain.ErrSnoozeTooLong
	}
	return m.snoozeUntil(ctx, workspaceID, userID, time.Now().UTC().Truncate(time.Second).Add(time.Duration(minutes)*time.Minute))
}

// maxNotificationPause bounds the client's pause. Slack's own client offers
// "until next week" and a custom date; a month is far past either, and a
// bound keeps a mistyped year from silencing a member indefinitely.
const maxNotificationPause = 31 * 24 * time.Hour

// PauseNotificationsUntil is the first-party client's "Pause notifications"
// with an end instant: Slack's menu offers until tomorrow and until next week,
// which dnd.setSnooze's one-day minute count cannot express. It shares the
// snooze state and event with SetSnooze, so the API reports the same pause.
func (m Messages) PauseNotificationsUntil(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, until time.Time) (domain.DoNotDisturb, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return domain.DoNotDisturb{}, err
	}
	now := time.Now().UTC()
	until = until.UTC().Truncate(time.Second)
	if !until.After(now) {
		return domain.DoNotDisturb{}, domain.ErrInvalidSnooze
	}
	if until.Sub(now) > maxNotificationPause {
		return domain.DoNotDisturb{}, domain.ErrSnoozeTooLong
	}
	return m.snoozeUntil(ctx, workspaceID, userID, until)
}

func (m Messages) snoozeUntil(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, until time.Time) (domain.DoNotDisturb, error) {
	value, err := m.Store.GetDoNotDisturb(ctx, workspaceID, userID)
	if err != nil {
		return domain.DoNotDisturb{}, err
	}
	value.SnoozeUntil = until
	event, err := newEvent(workspaceID, userID, dndEventPayload("user.dnd_snoozed", userID, value, time.Now().UTC()), time.Now().UTC())
	if err != nil {
		return domain.DoNotDisturb{}, err
	}
	if err := m.Store.SetDoNotDisturb(ctx, value, event); err != nil {
		return domain.DoNotDisturb{}, err
	}
	return value, nil
}

func (m Messages) EndSnooze(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID) (domain.DoNotDisturb, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return domain.DoNotDisturb{}, err
	}
	value, err := m.Store.GetDoNotDisturb(ctx, workspaceID, userID)
	if err != nil {
		return domain.DoNotDisturb{}, err
	}
	// Ending a snooze that is not running changes nothing, so it is refused
	// with Slack's snooze_not_active rather than announced to every client as
	// a dnd_updated_user that says nothing happened.
	if !value.SnoozeEnabled(time.Now().UTC()) {
		return domain.DoNotDisturb{}, domain.ErrSnoozeNotActive
	}
	value.SnoozeUntil = time.Time{}
	event, err := newEvent(workspaceID, userID, dndEventPayload("user.dnd_snooze_ended", userID, value, time.Now().UTC()), time.Now().UTC())
	if err != nil {
		return domain.DoNotDisturb{}, err
	}
	if err := m.Store.SetDoNotDisturb(ctx, value, event); err != nil {
		return domain.DoNotDisturb{}, err
	}
	return value, nil
}

func (m Messages) EndDND(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID) error {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return err
	}
	value, err := m.Store.GetDoNotDisturb(ctx, workspaceID, userID)
	if err != nil {
		return err
	}
	value.Enabled = false
	value.NextStartAt = time.Time{}
	value.NextEndAt = time.Time{}
	event, err := newEvent(workspaceID, userID, dndEventPayload("user.dnd_ended", userID, value, time.Now().UTC()), time.Now().UTC())
	if err != nil {
		return err
	}
	return m.Store.SetDoNotDisturb(ctx, value, event)
}

func (m Messages) Users(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, request domain.PageRequest) (domain.UserPage, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return domain.UserPage{}, err
	}
	page, err := m.Store.ListUsers(ctx, workspaceID, request)
	page, err = m.describeUsers(ctx, page, err)
	// users.list includes Slackbot, as Slack's does. It ends the directory, so
	// the store's cursor walks the members as before.
	if err == nil && !page.HasMore {
		page.Users = append(page.Users, domain.SlackbotUser(workspaceID))
	}
	return page, err
}

// SearchPeople answers the People search tab. The client used to load every
// member of the workspace and filter them in the browser, which is correct on a
// small workspace and unbounded work per request on any other; this asks the
// store the question instead, and returns a page rather than everything.
func (m Messages) SearchPeople(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, query string, request domain.PageRequest) (domain.UserPage, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return domain.UserPage{}, err
	}
	if strings.TrimSpace(query) == "" {
		return domain.UserPage{}, domain.ErrInvalidSearch
	}
	page, err := m.Store.SearchUsers(ctx, workspaceID, query, request)
	if err != nil {
		return domain.UserPage{}, err
	}
	// A member on the far side of an information barrier is not found here: the
	// two groups a barrier separates do not see each other in search any more than
	// they can message each other. The page may come back shorter than its limit
	// as a result, which is the honest answer — the cursor still walks the store.
	barriered, err := m.barrieredMembers(ctx, workspaceID, userID)
	if err != nil {
		return domain.UserPage{}, err
	}
	if len(barriered) == 0 {
		return page, nil
	}
	filtered := page.Users[:0]
	for _, user := range page.Users {
		if _, out := barriered[user.ID]; out {
			continue
		}
		filtered = append(filtered, user)
	}
	page.Users = filtered
	return page, nil
}

// SearchChannels answers the Channels search tab. It is the member conversation
// listing with a query, so the visibility rule is the one the sidebar uses and a
// search cannot surface a private channel the reader is not in.
func (m Messages) SearchChannels(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, query string, request domain.PageRequest) (domain.ConversationPage, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return domain.ConversationPage{}, err
	}
	if strings.TrimSpace(query) == "" {
		return domain.ConversationPage{}, domain.ErrInvalidSearch
	}
	return m.Store.ListConversations(ctx, workspaceID, userID, domain.ConversationListRequest{
		Limit: request.Limit, Cursor: request.Cursor, Query: query,
		Types: []domain.ConversationType{domain.ConversationTypePublic, domain.ConversationTypePrivate},
	})
}

func (m Messages) AdminListUsers(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.UserID, activity domain.MemberActivity, request domain.PageRequest) (domain.AdminUserPage, error) {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actor); err != nil {
		return domain.AdminUserPage{}, err
	}
	if !activity.Valid() {
		return domain.AdminUserPage{}, store.InvalidArgument("invalid member activity filter")
	}
	return m.Store.ListAdminUsers(ctx, workspaceID, activity, request)
}

// ConversationMemberCount reports how many people are in a conversation the
// caller may read. It exists for the surfaces that print the number without
// paging the list — Slack's channel header shows it beside the topic.
func (m Messages) ConversationMemberCount(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversationID domain.ConversationID) (int, error) {
	if err := m.authorizeConversation(ctx, workspaceID, userID, conversationID); err != nil {
		return 0, err
	}
	return m.Store.CountConversationMembers(ctx, conversationID)
}

func (m Messages) ConversationMembers(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversationID domain.ConversationID, request domain.PageRequest) (domain.UserPage, error) {
	if err := m.authorizeConversation(ctx, workspaceID, userID, conversationID); err != nil {
		return domain.UserPage{}, err
	}
	return m.Store.ListConversationMembers(ctx, conversationID, request)
}

// IsConversationMember reports the mutation authority the current user has in
// a conversation they may read. A public channel deliberately remains readable
// before joining it; callers need this separate fact so they do not advertise
// posting, reactions, pins, or unread state that the service will refuse.
func (m Messages) IsConversationMember(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversationID domain.ConversationID) (bool, error) {
	if err := m.authorizeConversation(ctx, workspaceID, userID, conversationID); err != nil {
		return false, err
	}
	return m.Store.IsConversationMember(ctx, conversationID, userID)
}

func (m Messages) WorkspaceInfo(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID) (domain.Workspace, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return domain.Workspace{}, err
	}
	return m.Store.GetWorkspace(ctx, workspaceID)
}

func (m Messages) AuthorizedAppWorkspaces(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, appID domain.AppID, request domain.PageRequest) (domain.WorkspacePage, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return domain.WorkspacePage{}, err
	}
	if appID == "" || request.Limit < 1 || request.Limit > 1000 || request.Descending {
		return domain.WorkspacePage{}, store.ErrInvalidArgument
	}
	after, err := domain.DecodeListCursor(request.Cursor)
	if err != nil {
		return domain.WorkspacePage{}, err
	}
	installations, err := m.Store.ListAppInstallations(ctx, appID)
	if err != nil {
		return domain.WorkspacePage{}, err
	}
	values := make([]domain.Workspace, 0, min(request.Limit+1, len(installations)))
	for _, installation := range installations {
		if string(installation.WorkspaceID) <= after {
			continue
		}
		value, getErr := m.Store.GetWorkspace(ctx, installation.WorkspaceID)
		if getErr != nil {
			return domain.WorkspacePage{}, getErr
		}
		values = append(values, value)
		if len(values) > request.Limit {
			break
		}
	}
	page := domain.WorkspacePage{Workspaces: values}
	if len(values) > request.Limit {
		page.HasMore = true
		page.Workspaces = values[:request.Limit]
		page.NextCursor, err = domain.NewListCursor(string(page.Workspaces[len(page.Workspaces)-1].ID))
		if err != nil {
			return domain.WorkspacePage{}, err
		}
	}
	return page, nil
}

// SetAppIcon records what a client draws beside an app's messages. The owner
// sets it, because the icon is part of how the app presents itself.
func (m Messages) SetAppIcon(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, appID domain.AppID, iconURL string) error {
	if err := m.authorizeWorkspace(ctx, workspaceID, actorID); err != nil {
		return err
	}
	app, _, err := m.Store.GetApp(ctx, appID)
	if err != nil {
		return err
	}
	if app.DevelopmentWorkspaceID != workspaceID {
		return store.ErrNotFound
	}
	if app.OwnerID != actorID {
		if adminErr := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); adminErr != nil {
			return adminErr
		}
	}
	iconURL = strings.TrimSpace(iconURL)
	if _, err := url.ParseRequestURI(iconURL); err != nil {
		return domain.ErrInvalidWorkspace
	}
	event, err := newEvent(workspaceID, actorID, events.NewPayload("app.icon_set",
		events.String("app_id", string(appID))), time.Now().UTC())
	if err != nil {
		return err
	}
	return m.Store.SetAppIcon(ctx, workspaceID, appID, iconURL, event)
}

// ExternalAuthToken reports one of an app's external credentials without its
// secret. The ciphertext never leaves the store, in the same way an app's
// signing secret does not: a caller needs to know the credential exists and
// when it lapses, not what it is.
func (m Messages) ExternalAuthToken(ctx context.Context, workspaceID domain.WorkspaceID, appID domain.AppID, id string) (domain.ExternalAuthToken, error) {
	if appID == "" || strings.TrimSpace(id) == "" {
		return domain.ExternalAuthToken{}, domain.ErrInvalidWorkspace
	}
	value, err := m.Store.GetExternalAuthToken(ctx, workspaceID, appID, strings.TrimSpace(id))
	if err != nil {
		return domain.ExternalAuthToken{}, err
	}
	value.Ciphertext = ""
	return value, nil
}

// DeleteExternalAuthToken revokes one external credential, or every one the app
// holds when no identifier is named. The caller must be an active member: a
// deactivated account or an identifier belonging to nobody could otherwise
// break an installed app's access to an external service.
func (m Messages) DeleteExternalAuthToken(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, appID domain.AppID, id string) error {
	if err := m.authorizeWorkspace(ctx, workspaceID, actorID); err != nil {
		return err
	}
	if appID == "" {
		return domain.ErrInvalidWorkspace
	}
	event, err := newEvent(workspaceID, actorID, events.NewPayload("app.external_token_deleted",
		events.String("app_id", string(appID))), time.Now().UTC())
	if err != nil {
		return err
	}
	return m.Store.DeleteExternalAuthToken(ctx, workspaceID, appID, strings.TrimSpace(id), event)
}

// UpdateUserAppConnection shares the batch's durable state. The single-user
// method reports a missing member as an error instead of a partial result.
func (m Messages) UpdateUserAppConnection(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, appID domain.AppID, targetID domain.UserID, status domain.AppUserConnection) error {
	var connected, disconnected []domain.UserID
	switch status {
	case domain.AppUserConnected:
		connected = []domain.UserID{targetID}
	case domain.AppUserDisconnected:
		disconnected = []domain.UserID{targetID}
	}
	// An unknown status leaves both lists empty, which the batch rejects
	// after checking the caller's workspace membership.
	result, err := m.BulkUpdateUserAppConnections(ctx, workspaceID, actorID, appID, connected, disconnected)
	if err != nil {
		return err
	}
	if len(result.Missing) > 0 {
		return domain.ErrUserNotFound
	}
	return nil
}

// BulkUpdateUserAppConnections validates the entire report before any writes.
// Keep input order, coalesce duplicates and refuse contradictory reports.
func (m Messages) BulkUpdateUserAppConnections(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, appID domain.AppID, connected, disconnected []domain.UserID) (domain.AppConnectionResult, error) {
	var empty domain.AppConnectionResult
	if err := m.authorizeWorkspace(ctx, workspaceID, actorID); err != nil {
		return empty, err
	}
	size := len(connected) + len(disconnected)
	if appID == "" || size == 0 || size > 1000 {
		return empty, store.InvalidArgument("expected 1 to 1000 app connection reports")
	}
	seen := make(map[domain.UserID]domain.AppUserConnection, size)
	changes := make([]store.AppConnectionChange, 0, size)
	for _, batch := range []struct {
		ids    []domain.UserID
		status domain.AppUserConnection
	}{{connected, domain.AppUserConnected}, {disconnected, domain.AppUserDisconnected}} {
		for _, id := range batch.ids {
			if strings.TrimSpace(string(id)) == "" || (seen[id] != "" && seen[id] != batch.status) {
				return empty, store.InvalidArgument("invalid app connection user")
			}
			if seen[id] != "" {
				continue
			}
			seen[id] = batch.status
			event, err := newEvent(workspaceID, actorID, events.NewPayload("app.user_connection_updated",
				events.String("app_id", string(appID)), events.String("user_id", string(id)), events.String("status", string(batch.status))), time.Now().UTC())
			if err != nil {
				return empty, err
			}
			changes = append(changes, store.AppConnectionChange{UserID: id, Status: batch.status, Event: event})
		}
	}
	return m.Store.ApplyAppConnections(ctx, workspaceID, appID, changes)
}

// AssistantSearchAvailability reports what an assistant may search here.
func (m Messages) AssistantSearchAvailability(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID) (domain.AssistantSearchAvailability, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, actorID); err != nil {
		return domain.AssistantSearchAvailability{}, err
	}
	// Messages are the one source this deployment indexes. Naming a source it
	// cannot search would promise a result it can never return.
	return domain.AssistantSearchAvailability{Enabled: true, SearchableSources: []string{"messages"}}, nil
}

// AssistantSearchContext answers the messages an assistant may quote. It is the
// member's own search, so it can never reach a conversation the member cannot
// read: an assistant answering on somebody's behalf must see what they see and
// no more.
func (m Messages) AssistantSearchContext(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, query string, request domain.PageRequest) (domain.MessagePage, error) {
	if strings.TrimSpace(query) == "" {
		return domain.MessagePage{}, domain.ErrInvalidWorkspace
	}
	page, err := m.SearchMessages(ctx, workspaceID, actorID, domain.MessageSearchRequest{Query: query, Page: request})
	if err != nil || len(page.Messages) == 0 {
		return page, err
	}
	// An assistant may not quote a channel the workspace has kept out of Slack AI,
	// even to a member who can read it themselves — the member's own eyes are not
	// the AI. Drop those messages from the context the assistant is handed.
	seen := make(map[domain.ConversationID]struct{}, len(page.Messages))
	ids := make([]domain.ConversationID, 0, len(page.Messages))
	for _, message := range page.Messages {
		if _, ok := seen[message.Conversation]; ok {
			continue
		}
		seen[message.Conversation] = struct{}{}
		ids = append(ids, message.Conversation)
	}
	excludedIDs, err := m.Store.ConversationsExcludedFromAI(ctx, workspaceID, ids)
	if err != nil {
		return domain.MessagePage{}, err
	}
	if len(excludedIDs) == 0 {
		return page, nil
	}
	excluded := make(map[domain.ConversationID]struct{}, len(excludedIDs))
	for _, id := range excludedIDs {
		excluded[id] = struct{}{}
	}
	kept := page.Messages[:0]
	for _, message := range page.Messages {
		if _, out := excluded[message.Conversation]; out {
			continue
		}
		kept = append(kept, message)
	}
	page.Messages = kept
	return page, nil
}

// AdminRequestExport records a request for a report the workspace will build
// and send. Slack acknowledges the request rather than answering the report, so
// the acknowledgement has to leave a trace: an export nobody can find later is
// the same as one that never ran.
func (m Messages) AdminRequestExport(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, kind string, bounds map[string]int64) error {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
		return err
	}
	fields := []events.Field{events.String("export", kind)}
	for _, name := range slices.Sorted(maps.Keys(bounds)) {
		fields = append(fields, events.Int(name, bounds[name]))
	}
	event, err := newEvent(workspaceID, actorID, events.NewPayload("export.requested", fields...), time.Now().UTC())
	if err != nil {
		return err
	}
	return m.Store.AppendEvent(ctx, event)
}

// RequestWorkflowStepResponsesExport records a request for one step's collected
// responses. Only somebody who may manage the workflow may ask, because the
// responses are what its members submitted.
func (m Messages) RequestWorkflowStepResponsesExport(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, workflowID domain.WorkflowID, stepID string) error {
	if _, err := m.WorkflowStepResponses(ctx, workspaceID, actorID, workflowID, stepID); err != nil {
		return err
	}
	event, err := newEvent(workspaceID, actorID, events.NewPayload("export.requested",
		events.String("export", "workflow_step_responses"),
		events.String("workflow_id", string(workflowID)),
		events.String("step_id", stepID)), time.Now().UTC())
	if err != nil {
		return err
	}
	return m.Store.AppendEvent(ctx, event)
}

// WorkflowStepResponses collects what members submitted to one step across
// every run of the workflow. The export used to acknowledge a request and
// produce nothing; this is the report it acknowledges.
func (m Messages) WorkflowStepResponses(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, workflowID domain.WorkflowID, stepID string) ([]domain.WorkflowStepResponse, error) {
	stepID = strings.TrimSpace(stepID)
	if workflowID == "" || stepID == "" {
		return nil, domain.ErrInvalidWorkflowStep
	}
	workflow, err := m.Store.GetWorkflow(ctx, workspaceID, workflowID)
	if err != nil {
		return nil, err
	}
	if err := m.requireWorkflowManager(ctx, workflow, actorID); err != nil {
		return nil, err
	}
	responses := make([]domain.WorkflowStepResponse, 0)
	cursor := domain.Cursor("")
	for {
		runs, more, next, err := m.Store.ListWorkflowRuns(ctx, workspaceID, workflowID, domain.PageRequest{Limit: 100, Cursor: cursor})
		if err != nil {
			return nil, err
		}
		for _, run := range runs {
			executions, err := m.Store.ListWorkflowRunSteps(ctx, workspaceID, run.ID)
			if err != nil {
				return nil, err
			}
			for _, execution := range executions {
				// EditID carries which step of the definition this execution
				// is, which is how one step's answers are picked out of every
				// run's executions.
				if execution.EditID != stepID {
					continue
				}
				responses = append(responses, domain.WorkflowStepResponse{
					RunID: run.ID, StepID: execution.ID, ActorID: execution.UserID,
					Status: execution.Status, Outputs: execution.Outputs, CompletedAt: execution.UpdatedAt,
				})
			}
		}
		if !more || next == "" {
			break
		}
		cursor = next
	}
	return responses, nil
}

// AdminAnomalyAllowList reports what audit is told not to flag.
func (m Messages) AdminAnomalyAllowList(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID) (domain.AnomalyAllowList, error) {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
		return domain.AnomalyAllowList{}, err
	}
	return m.Store.GetAnomalyAllowList(ctx, workspaceID)
}

// AdminSetAnomalyAllowList replaces the allow list. An address without a reason
// is refused: an exclusion nobody explained is one nobody can review later.
func (m Messages) AdminSetAnomalyAllowList(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, addresses, reasons []string) (domain.AnomalyAllowList, error) {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
		return domain.AnomalyAllowList{}, err
	}
	if len(addresses) > 0 && len(reasons) == 0 {
		return domain.AnomalyAllowList{}, domain.ErrInvalidWorkspace
	}
	for _, address := range addresses {
		if net.ParseIP(strings.TrimSpace(address)) == nil {
			if _, _, err := net.ParseCIDR(strings.TrimSpace(address)); err != nil {
				return domain.AnomalyAllowList{}, domain.ErrInvalidWorkspace
			}
		}
	}
	value := domain.AnomalyAllowList{
		WorkspaceID: workspaceID, IPAddresses: append([]string{}, addresses...),
		Reasons: append([]string{}, reasons...), UpdatedAt: time.Now().UTC(),
	}
	event, err := newEvent(workspaceID, actorID, events.NewPayload("audit.anomaly_allow_list_set",
		events.Int("addresses", int64(len(value.IPAddresses)))), value.UpdatedAt)
	if err != nil {
		return domain.AnomalyAllowList{}, err
	}
	if err := m.Store.SetAnomalyAllowList(ctx, value, event); err != nil {
		return domain.AnomalyAllowList{}, err
	}
	return value, nil
}

// TeamBillingInfo reports which plan the workspace is on.
func (m Messages) TeamBillingInfo(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID) (domain.WorkspacePlan, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, actorID); err != nil {
		return "", err
	}
	workspace, err := m.Store.GetWorkspace(ctx, workspaceID)
	if err != nil {
		return "", err
	}
	return workspace.Plan, nil
}

// AdminAnalytics reports one day of analytics. The rows are computed from the
// messages and reactions the day holds rather than read from a nightly
// aggregate: a stored aggregate is a second copy of the truth, and the two
// disagree the first time a message is deleted.
func (m Messages) AdminAnalytics(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, kind domain.AnalyticsKind, day time.Time) ([]domain.AnalyticsRow, error) {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
		return nil, err
	}
	if !kind.Valid() || day.IsZero() {
		return nil, domain.ErrInvalidWorkspace
	}
	return m.Store.AnalyticsRows(ctx, workspaceID, kind, day)
}

// AppActivities reports one app's activity log to that app. An app reads only
// its own entries, so the caller's identity decides the filter rather than an
// argument it could set to somebody else's.
func (m Messages) AppActivities(ctx context.Context, workspaceID domain.WorkspaceID, appID domain.AppID, filter domain.AppActivityFilter, request domain.PageRequest) (domain.AppActivityPage, error) {
	if appID == "" {
		return domain.AppActivityPage{}, domain.ErrInvalidWorkspace
	}
	filter.AppID = appID
	return m.Store.ListAppActivities(ctx, workspaceID, filter, request)
}

// AdminAppActivities reports any app's activity log to an administrator.
func (m Messages) AdminAppActivities(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, filter domain.AppActivityFilter, request domain.PageRequest) (domain.AppActivityPage, error) {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
		return domain.AppActivityPage{}, err
	}
	return m.Store.ListAppActivities(ctx, workspaceID, filter, request)
}

// AdminLookupConversations finds channels an administrator is looking for. A
// filter left at its zero value is not applied, so a lookup that names nothing
// answers every channel rather than none.
func (m Messages) AdminLookupConversations(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, lookup domain.ConversationLookup, request domain.PageRequest) (domain.ConversationPage, error) {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
		return domain.ConversationPage{}, err
	}
	return m.Store.LookupConversations(ctx, workspaceID, lookup, request)
}

// AdminBulkMoveConversations reassigns channels to another workspace. Every
// channel is checked before one moves, so a request naming a channel that is
// not here moves nothing.
func (m Messages) AdminBulkMoveConversations(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, ids []domain.ConversationID, target domain.WorkspaceID) error {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
		return err
	}
	if len(ids) == 0 || target == "" {
		return domain.ErrInvalidConversation
	}
	event, err := newEvent(workspaceID, actorID, events.NewPayload("channel.bulk_moved",
		events.String("target_team_id", string(target)), events.Int("channels", int64(len(ids)))), time.Now().UTC())
	if err != nil {
		return err
	}
	return m.Store.MoveConversations(ctx, workspaceID, ids, target, event)
}

// AdminSetConversationsExcludedFromAI keeps channels in or out of the
// workspace's generative features.
func (m Messages) AdminSetConversationsExcludedFromAI(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, ids []domain.ConversationID, excluded bool) error {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
		return err
	}
	if len(ids) == 0 {
		return domain.ErrInvalidConversation
	}
	event, err := newEvent(workspaceID, actorID, events.NewPayload("channel.ai_exclusion_set",
		events.Int("channels", int64(len(ids)))), time.Now().UTC())
	if err != nil {
		return err
	}
	return m.Store.SetConversationsExcludedFromAI(ctx, workspaceID, ids, excluded, event)
}

// AdminConversationsExcludedFromAI reports which of the named channels are out.
func (m Messages) AdminConversationsExcludedFromAI(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, ids []domain.ConversationID) ([]domain.ConversationID, error) {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, domain.ErrInvalidConversation
	}
	return m.Store.ConversationsExcludedFromAI(ctx, workspaceID, ids)
}

// AdminLinkConversationObjects links one channel to external records.
func (m Messages) AdminLinkConversationObjects(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, id domain.ConversationID, orgID string, recordIDs []string) error {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
		return err
	}
	orgID = strings.TrimSpace(orgID)
	if id == "" || orgID == "" || len(recordIDs) == 0 {
		return domain.ErrInvalidConversation
	}
	now := time.Now().UTC()
	objects := make([]domain.LinkedObject, 0, len(recordIDs))
	for _, recordID := range recordIDs {
		recordID = strings.TrimSpace(recordID)
		if recordID == "" {
			return domain.ErrInvalidConversation
		}
		objects = append(objects, domain.LinkedObject{
			ConversationID: id, WorkspaceID: workspaceID, OrgID: orgID, RecordID: recordID, CreatedAt: now,
		})
	}
	event, err := newEvent(workspaceID, actorID, events.NewPayload("channel.objects_linked",
		events.String("channel", string(id)), events.Int("records", int64(len(objects)))), now)
	if err != nil {
		return err
	}
	return m.Store.LinkConversationObjects(ctx, objects, event)
}

// AdminUnlinkConversationObjects removes every link one channel holds and
// gives it the name it carries from then on, which is what
// admin.conversations.unlinkObjects takes: a channel and its new_name. The
// rename comes first because it is the step a request can fail (a taken or
// malformed name); a refused name then leaves the links where they were
// instead of half-doing the request.
func (m Messages) AdminUnlinkConversationObjects(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, id domain.ConversationID, newName string) error {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
		return err
	}
	if id == "" {
		return domain.ErrInvalidConversation
	}
	conversation, err := m.Store.GetConversation(ctx, id)
	if err != nil || conversation.WorkspaceID != workspaceID {
		return store.ErrNotFound
	}
	if conversation.IsDirectOrGroup() {
		return domain.ErrInvalidConversation
	}
	name, err := domain.NormalizeChannelName(newName)
	if err != nil {
		return err
	}
	if name != conversation.Name {
		if _, err := m.renameChannelAsAdministrator(ctx, workspaceID, actorID, conversation, name); err != nil {
			return err
		}
	}
	event, err := newEvent(workspaceID, actorID, events.NewPayload("channel.objects_unlinked",
		events.String("channel", string(id))), time.Now().UTC())
	if err != nil {
		return err
	}
	return m.Store.UnlinkConversationObjects(ctx, workspaceID, []domain.ConversationID{id}, event)
}

// AdminConversationObjects reports the records one channel is linked to.
func (m Messages) AdminConversationObjects(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, id domain.ConversationID) ([]domain.LinkedObject, error) {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
		return nil, err
	}
	if id == "" {
		return nil, domain.ErrInvalidConversation
	}
	return m.Store.ListConversationObjects(ctx, workspaceID, id)
}

// AdminCreateConversationForObjects creates a channel and links it to an
// external record in one step. The link is written after the channel exists, so
// a link that cannot be stored leaves no channel behind either.
func (m Messages) AdminCreateConversationForObjects(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, name, orgID, recordID string, private bool) (domain.Conversation, error) {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
		return domain.Conversation{}, err
	}
	orgID, recordID = strings.TrimSpace(orgID), strings.TrimSpace(recordID)
	if orgID == "" || recordID == "" {
		return domain.Conversation{}, domain.ErrInvalidConversation
	}
	conversation, err := m.CreateConversation(ctx, workspaceID, actorID, name, private, "")
	if err != nil {
		return domain.Conversation{}, err
	}
	if err := m.AdminLinkConversationObjects(ctx, workspaceID, actorID, conversation.ID, orgID, []string{recordID}); err != nil {
		if deleteErr := m.Store.DeleteConversation(ctx, workspaceID, conversation.ID, events.Event{
			ID: domain.EventID("evt_unlinked_" + string(conversation.ID)), WorkspaceID: workspaceID, ActorID: actorID,
			Topic: "channel.deleted", Payload: string(conversation.ID), CreatedAt: time.Now().UTC(),
		}); deleteErr != nil {
			return domain.Conversation{}, deleteErr
		}
		return domain.Conversation{}, err
	}
	return conversation, nil
}

// AdminAppConfigs reports the administrative configuration of the named apps.
// An app nobody has configured answers Slack's defaults rather than being left
// out, so the caller learns the effective answer for every app it named.
func (m Messages) AdminAppConfigs(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, appIDs []domain.AppID) ([]domain.AppConfig, error) {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
		return nil, err
	}
	if len(appIDs) == 0 {
		return nil, domain.ErrInvalidWorkspace
	}
	stored, err := m.Store.ListAppConfigs(ctx, workspaceID, appIDs)
	if err != nil {
		return nil, err
	}
	held := make(map[domain.AppID]domain.AppConfig, len(stored))
	for _, config := range stored {
		held[config.AppID] = config
	}
	configs := make([]domain.AppConfig, 0, len(appIDs))
	for _, appID := range appIDs {
		if config, exists := held[appID]; exists {
			configs = append(configs, config)
			continue
		}
		configs = append(configs, domain.AppConfig{
			AppID: appID, WorkspaceID: workspaceID,
			DomainURLs: []string{}, DomainEmails: []string{},
			WorkflowAuthStrategy: domain.WorkflowAuthBuilderChoice,
		})
	}
	return configs, nil
}

// AdminSetAppConfig writes one app's administrative configuration.
func (m Messages) AdminSetAppConfig(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, config domain.AppConfig) (domain.AppConfig, error) {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
		return domain.AppConfig{}, err
	}
	if config.AppID == "" || !config.WorkflowAuthStrategy.Valid() {
		return domain.AppConfig{}, domain.ErrInvalidWorkspace
	}
	if config.DomainURLs == nil {
		config.DomainURLs = []string{}
	}
	if config.DomainEmails == nil {
		config.DomainEmails = []string{}
	}
	config.WorkspaceID, config.UpdatedAt = workspaceID, time.Now().UTC()
	event, err := newEvent(workspaceID, actorID, events.NewPayload("app.config_set",
		events.String("app_id", string(config.AppID)),
		events.String("workflow_auth_strategy", string(config.WorkflowAuthStrategy))), config.UpdatedAt)
	if err != nil {
		return domain.AppConfig{}, err
	}
	if err := m.Store.SetAppConfig(ctx, config, event); err != nil {
		return domain.AppConfig{}, err
	}
	return config, nil
}

// AdminClearAppResolution undoes an approval decision, so the app is undecided
// again rather than approved or restricted.
func (m Messages) AdminClearAppResolution(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, appID domain.AppID) error {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
		return err
	}
	if appID == "" {
		return domain.ErrInvalidWorkspace
	}
	event, err := newEvent(workspaceID, actorID, events.NewPayload("app.resolution_cleared",
		events.String("app_id", string(appID))), time.Now().UTC())
	if err != nil {
		return err
	}
	return m.Store.ClearAppApproval(ctx, workspaceID, appID, event)
}

// AdminFunctionPermissions reports who may run each named function. A function
// with no stored permission answers Slack's default rather than being left out,
// so the caller learns the effective answer for every identifier it named.
func (m Messages) AdminFunctionPermissions(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, functionIDs []string) ([]domain.AutomationPermission, error) {
	return m.adminAutomationPermissions(ctx, workspaceID, actorID, "function", functionIDs, domain.PermissionEveryone)
}

// AdminWorkflowPermissions reports who may run each named workflow.
func (m Messages) AdminWorkflowPermissions(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, workflowIDs []domain.WorkflowID) ([]domain.AutomationPermission, error) {
	ids := make([]string, 0, len(workflowIDs))
	for _, id := range workflowIDs {
		ids = append(ids, string(id))
	}
	return m.adminAutomationPermissions(ctx, workspaceID, actorID, "workflow_use", ids, domain.PermissionEveryone)
}

// AdminTriggerTypePermission reports who may build triggers of one type.
func (m Messages) AdminTriggerTypePermission(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, kind domain.WorkflowTriggerType) (domain.AutomationPermission, error) {
	if !kind.Valid() {
		return domain.AutomationPermission{}, domain.ErrInvalidTriggerConfig
	}
	values, err := m.adminAutomationPermissions(ctx, workspaceID, actorID, "trigger_type", []string{string(kind)}, domain.PermissionEveryone)
	if err != nil {
		return domain.AutomationPermission{}, err
	}
	return values[0], nil
}

// AdminSetFunctionPermission decides who may run one function.
func (m Messages) AdminSetFunctionPermission(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, functionID string, value domain.AutomationPermission) (domain.AutomationPermission, error) {
	return m.adminSetAutomationPermission(ctx, workspaceID, actorID, "function", strings.TrimSpace(functionID), value)
}

// AdminSetTriggerTypePermission decides who may build triggers of one type.
func (m Messages) AdminSetTriggerTypePermission(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, kind domain.WorkflowTriggerType, value domain.AutomationPermission) (domain.AutomationPermission, error) {
	if !kind.Valid() {
		return domain.AutomationPermission{}, domain.ErrInvalidTriggerConfig
	}
	return m.adminSetAutomationPermission(ctx, workspaceID, actorID, "trigger_type", string(kind), value)
}

func (m Messages) adminAutomationPermissions(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, resourceType string, ids []string, fallback domain.PermissionType) ([]domain.AutomationPermission, error) {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, domain.ErrInvalidWorkflowStep
	}
	values := make([]domain.AutomationPermission, 0, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			return nil, domain.ErrInvalidWorkflowStep
		}
		value, err := m.Store.GetAutomationPermission(ctx, workspaceID, resourceType, id)
		if errors.Is(err, store.ErrNotFound) {
			value = domain.AutomationPermission{
				ResourceType: resourceType, ResourceID: id, WorkspaceID: workspaceID, PermissionType: fallback,
			}
		} else if err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, nil
}

func (m Messages) adminSetAutomationPermission(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, resourceType, resourceID string, value domain.AutomationPermission) (domain.AutomationPermission, error) {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
		return domain.AutomationPermission{}, err
	}
	if resourceID == "" || !value.PermissionType.SettableBy() {
		return domain.AutomationPermission{}, domain.ErrInvalidWorkflowStep
	}
	value.ResourceType, value.ResourceID, value.WorkspaceID = resourceType, resourceID, workspaceID
	value.UpdatedAt = time.Now().UTC()
	if err := m.validateAutomationEntities(ctx, &value); err != nil {
		return domain.AutomationPermission{}, err
	}
	event, err := newEvent(workspaceID, actorID, events.NewPayload("automation.permission_set",
		events.String("resource_type", resourceType), events.String("resource_id", resourceID),
		events.String("permission_type", string(value.PermissionType))), value.UpdatedAt)
	if err != nil {
		return domain.AutomationPermission{}, err
	}
	if err := m.Store.SetAutomationPermission(ctx, value, event); err != nil {
		return domain.AutomationPermission{}, err
	}
	return value, nil
}

// AdminCreateBarrier builds an information barrier. Every named group is
// checked before the barrier is stored, so a barrier never names a group that
// does not exist and therefore stops nothing.
func (m Messages) AdminCreateBarrier(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, primary domain.UserGroupID, barrieredFrom []domain.UserGroupID, subjects []domain.BarrierSubject) (domain.InformationBarrier, error) {
	barrier, err := m.barrierValue(ctx, workspaceID, actorID, "", primary, barrieredFrom, subjects)
	if err != nil {
		return domain.InformationBarrier{}, err
	}
	id, err := domain.NewBarrierID()
	if err != nil {
		return domain.InformationBarrier{}, err
	}
	barrier.ID = id
	event, err := newEvent(workspaceID, actorID, events.NewPayload("barrier.created", events.String("barrier_id", string(id))), barrier.UpdatedAt)
	if err != nil {
		return domain.InformationBarrier{}, err
	}
	if err := m.Store.CreateBarrier(ctx, barrier, event); err != nil {
		return domain.InformationBarrier{}, err
	}
	return barrier, nil
}

// AdminUpdateBarrier replaces the groups and subjects one barrier holds.
func (m Messages) AdminUpdateBarrier(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, id domain.BarrierID, primary domain.UserGroupID, barrieredFrom []domain.UserGroupID, subjects []domain.BarrierSubject) (domain.InformationBarrier, error) {
	barrier, err := m.barrierValue(ctx, workspaceID, actorID, id, primary, barrieredFrom, subjects)
	if err != nil {
		return domain.InformationBarrier{}, err
	}
	event, err := newEvent(workspaceID, actorID, events.NewPayload("barrier.updated", events.String("barrier_id", string(id))), barrier.UpdatedAt)
	if err != nil {
		return domain.InformationBarrier{}, err
	}
	if err := m.Store.UpdateBarrier(ctx, barrier, event); err != nil {
		return domain.InformationBarrier{}, err
	}
	return barrier, nil
}

// AdminDeleteBarrier removes one barrier.
func (m Messages) AdminDeleteBarrier(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, id domain.BarrierID) error {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
		return err
	}
	if strings.TrimSpace(string(id)) == "" {
		return domain.ErrInvalidWorkspace
	}
	event, err := newEvent(workspaceID, actorID, events.NewPayload("barrier.deleted", events.String("barrier_id", string(id))), time.Now().UTC())
	if err != nil {
		return err
	}
	return m.Store.DeleteBarrier(ctx, workspaceID, id, event)
}

// AdminBarriers reports the workspace's barriers.
func (m Messages) AdminBarriers(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, request domain.PageRequest) (domain.InformationBarrierPage, error) {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
		return domain.InformationBarrierPage{}, err
	}
	return m.Store.ListBarriers(ctx, workspaceID, request)
}

func (m Messages) barrierValue(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, id domain.BarrierID, primary domain.UserGroupID, barrieredFrom []domain.UserGroupID, subjects []domain.BarrierSubject) (domain.InformationBarrier, error) {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
		return domain.InformationBarrier{}, err
	}
	if primary == "" || len(barrieredFrom) == 0 || !domain.ValidBarrierSubjects(subjects) {
		return domain.InformationBarrier{}, domain.ErrInvalidUserGroup
	}
	if _, err := m.Store.GetUserGroup(ctx, workspaceID, primary); err != nil {
		return domain.InformationBarrier{}, err
	}
	seen := make(map[domain.UserGroupID]struct{}, len(barrieredFrom))
	groups := make([]domain.UserGroupID, 0, len(barrieredFrom))
	for _, group := range barrieredFrom {
		// A group barriered from itself would stop the group reaching itself,
		// which is not a barrier and which no administrator means.
		if group == primary {
			return domain.InformationBarrier{}, domain.ErrInvalidUserGroup
		}
		if _, repeated := seen[group]; repeated {
			continue
		}
		if _, err := m.Store.GetUserGroup(ctx, workspaceID, group); err != nil {
			return domain.InformationBarrier{}, err
		}
		seen[group] = struct{}{}
		groups = append(groups, group)
	}
	if len(groups) == 0 {
		return domain.InformationBarrier{}, domain.ErrInvalidUserGroup
	}
	return domain.InformationBarrier{
		ID: id, WorkspaceID: workspaceID, PrimaryGroupID: primary,
		BarrieredFromIDs: groups, Subjects: domain.BarrierSubjects(), UpdatedAt: time.Now().UTC(),
	}, nil
}

// AdminSetSessionSettings writes session settings for the named members. A
// duration Slack refuses is refused here, so a caller never stores a setting
// that silently becomes something else.
func (m Messages) AdminSetSessionSettings(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, targets []domain.UserID, settings domain.SessionSettings) error {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
		return err
	}
	if len(targets) == 0 || !settings.Duration.Valid() {
		return domain.ErrInvalidWorkspace
	}
	now := time.Now().UTC()
	values := make([]domain.SessionSettings, 0, len(targets))
	for _, target := range targets {
		if _, err := m.activeWorkspaceMembership(ctx, workspaceID, target); err != nil {
			return store.ErrNotFound
		}
		value := settings
		value.UserID, value.WorkspaceID, value.UpdatedAt = target, workspaceID, now
		values = append(values, value)
	}
	event, err := newEvent(workspaceID, actorID, events.NewPayload("user.session_settings_set",
		events.Int("members", int64(len(values)))), now)
	if err != nil {
		return err
	}
	return m.Store.SetSessionSettings(ctx, values, event)
}

// AdminClearSessionSettings puts the named members back on the workspace
// default.
func (m Messages) AdminClearSessionSettings(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, targets []domain.UserID) error {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
		return err
	}
	if len(targets) == 0 {
		return domain.ErrInvalidWorkspace
	}
	event, err := newEvent(workspaceID, actorID, events.NewPayload("user.session_settings_cleared",
		events.Int("members", int64(len(targets)))), time.Now().UTC())
	if err != nil {
		return err
	}
	return m.Store.ClearSessionSettings(ctx, workspaceID, targets, event)
}

// AdminSessionSettings reports the settings the named members hold.
func (m Messages) AdminSessionSettings(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, targets []domain.UserID) ([]domain.SessionSettings, error) {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
		return nil, err
	}
	if len(targets) == 0 {
		return nil, domain.ErrInvalidWorkspace
	}
	return m.Store.ListSessionSettings(ctx, workspaceID, targets)
}

// MemberSessionSettings reports the settings that govern one member's own
// sessions.
//
// This exists because the sign-in paths need the policy and are not
// administrators: a member signing in reads their own setting to decide how
// long the session they are being given lives. AdminSessionSettings cannot
// serve them, so before this method the policy had no reader at all and the
// duration an administrator set decided nothing.
//
// The member reads their own and nobody else's. An administrator reading
// another member's already has AdminSessionSettings, and widening this one to
// take a target would put a second authority rule on the same data.
//
// A member with no setting is not an error: the absence is the workspace
// default, so an empty value is returned and domain.SessionSettings.Lifetime
// resolves it.
func (m Messages) MemberSessionSettings(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID) (domain.SessionSettings, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return domain.SessionSettings{}, err
	}
	settings, err := m.Store.ListSessionSettings(ctx, workspaceID, []domain.UserID{userID})
	if err != nil {
		return domain.SessionSettings{}, err
	}
	if len(settings) == 0 {
		return domain.SessionSettings{WorkspaceID: workspaceID, UserID: userID}, nil
	}
	return settings[0], nil
}

// MemberMustUsePasswordSignIn reports whether the email_password authentication
// policy binds this member. Slack's one auth policy names the members who sign
// in with an email address and password rather than through single sign-on, so
// a member it binds must be refused an SSO sign-in. The sign-in paths consult
// this and are not administrators, which is why it is self-scoped like
// MemberSessionSettings rather than the administrative AdminAuthPolicyEntities.
func (m Messages) MemberMustUsePasswordSignIn(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID) (bool, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return false, err
	}
	return m.Store.IsUnderAuthPolicy(ctx, workspaceID, domain.AuthPolicyEmailPassword, domain.PolicyEntityUser, string(userID))
}

// AdminAssignAuthPolicy puts members under an authentication policy. Every
// named member is checked before one row is written, so a request that names
// somebody outside the workspace leaves nothing behind.
func (m Messages) AdminAssignAuthPolicy(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, policy domain.AuthPolicyName, kind domain.PolicyEntityType, entityIDs []string) error {
	entities, err := m.authPolicyEntities(ctx, workspaceID, actorID, policy, kind, entityIDs)
	if err != nil {
		return err
	}
	event, err := newEvent(workspaceID, actorID, events.NewPayload("auth.policy_entities_assigned",
		events.String("policy_name", string(policy)), events.Int("entities", int64(len(entities)))), time.Now().UTC())
	if err != nil {
		return err
	}
	return m.Store.SetAuthPolicyEntities(ctx, entities, event)
}

// AdminRemoveAuthPolicyEntities takes members back out of the policy.
func (m Messages) AdminRemoveAuthPolicyEntities(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, policy domain.AuthPolicyName, kind domain.PolicyEntityType, entityIDs []string) error {
	entities, err := m.authPolicyEntities(ctx, workspaceID, actorID, policy, kind, entityIDs)
	if err != nil {
		return err
	}
	event, err := newEvent(workspaceID, actorID, events.NewPayload("auth.policy_entities_removed",
		events.String("policy_name", string(policy)), events.Int("entities", int64(len(entities)))), time.Now().UTC())
	if err != nil {
		return err
	}
	return m.Store.DeleteAuthPolicyEntities(ctx, entities, event)
}

// AdminAuthPolicyEntities reports who is under one policy.
func (m Messages) AdminAuthPolicyEntities(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, policy domain.AuthPolicyName, kind domain.PolicyEntityType, request domain.PageRequest) (domain.AuthPolicyEntityPage, error) {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
		return domain.AuthPolicyEntityPage{}, err
	}
	if !policy.Valid() || !kind.Valid() {
		return domain.AuthPolicyEntityPage{}, domain.ErrInvalidWorkspace
	}
	return m.Store.ListAuthPolicyEntities(ctx, workspaceID, policy, kind, request)
}

func (m Messages) authPolicyEntities(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, policy domain.AuthPolicyName, kind domain.PolicyEntityType, entityIDs []string) ([]domain.AuthPolicyEntity, error) {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
		return nil, err
	}
	if !policy.Valid() || !kind.Valid() || len(entityIDs) == 0 {
		return nil, domain.ErrInvalidWorkspace
	}
	now := time.Now().UTC()
	entities := make([]domain.AuthPolicyEntity, 0, len(entityIDs))
	for _, entityID := range entityIDs {
		entityID = strings.TrimSpace(entityID)
		if entityID == "" {
			return nil, domain.ErrInvalidWorkspace
		}
		// The only entity type Slack defines is the member, and the storage
		// carries a foreign key to users, so an unknown identifier is refused
		// here rather than becoming a constraint violation at commit.
		if _, err := m.activeWorkspaceMembership(ctx, workspaceID, domain.UserID(entityID)); err != nil {
			return nil, store.ErrNotFound
		}
		entities = append(entities, domain.AuthPolicyEntity{
			Policy: policy, EntityType: kind, EntityID: entityID, WorkspaceID: workspaceID, CreatedAt: now,
		})
	}
	return entities, nil
}

// AdminAddRoleAssignments gives members a system role over entities. The
// service checks every member before it writes one row, so an administrator who
// names somebody outside the workspace learns it before the request lands.
func (m Messages) AdminAddRoleAssignments(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, roleID string, entityIDs []string, userIDs []domain.UserID) error {
	assignments, err := m.roleAssignments(ctx, workspaceID, actorID, roleID, entityIDs, userIDs)
	if err != nil {
		return err
	}
	event, err := newEvent(workspaceID, actorID, events.NewPayload("role.assignments_added",
		events.String("role_id", roleID), events.Int("assignments", int64(len(assignments)))), time.Now().UTC())
	if err != nil {
		return err
	}
	return m.Store.SetRoleAssignments(ctx, assignments, event)
}

// AdminRemoveRoleAssignments takes the role away again.
func (m Messages) AdminRemoveRoleAssignments(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, roleID string, entityIDs []string, userIDs []domain.UserID) error {
	assignments, err := m.roleAssignments(ctx, workspaceID, actorID, roleID, entityIDs, userIDs)
	if err != nil {
		return err
	}
	event, err := newEvent(workspaceID, actorID, events.NewPayload("role.assignments_removed",
		events.String("role_id", roleID), events.Int("assignments", int64(len(assignments)))), time.Now().UTC())
	if err != nil {
		return err
	}
	return m.Store.DeleteRoleAssignments(ctx, assignments, event)
}

// AdminListRoleAssignments reports the role assignments the query names: any
// combination of roles and entities, or every assignment for an empty query.
func (m Messages) AdminListRoleAssignments(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, query domain.RoleAssignmentQuery, request domain.PageRequest) (domain.RoleAssignmentPage, error) {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
		return domain.RoleAssignmentPage{}, err
	}
	normalized := domain.RoleAssignmentQuery{RoleIDs: trimmedIDs(query.RoleIDs), EntityIDs: trimmedIDs(query.EntityIDs)}
	if len(normalized.RoleIDs) != len(query.RoleIDs) || len(normalized.EntityIDs) != len(query.EntityIDs) {
		return domain.RoleAssignmentPage{}, store.InvalidArgument("a role or entity id is empty")
	}
	return m.Store.ListRoleAssignments(ctx, workspaceID, normalized, request)
}

// trimmedIDs is values with surrounding space removed and empty entries
// dropped, so a caller can tell an empty entry was named by the length.
func trimmedIDs(values []string) []string {
	trimmed := make([]string, 0, len(values))
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			trimmed = append(trimmed, value)
		}
	}
	return trimmed
}

func (m Messages) roleAssignments(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, roleID string, entityIDs []string, userIDs []domain.UserID) ([]domain.RoleAssignment, error) {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
		return nil, err
	}
	roleID = strings.TrimSpace(roleID)
	if roleID == "" || len(entityIDs) == 0 || len(userIDs) == 0 {
		return nil, domain.ErrInvalidWorkspace
	}
	for _, userID := range userIDs {
		if _, err := m.activeWorkspaceMembership(ctx, workspaceID, userID); err != nil {
			return nil, store.ErrNotFound
		}
	}
	now := time.Now().UTC()
	assignments := make([]domain.RoleAssignment, 0, len(entityIDs)*len(userIDs))
	for _, entityID := range entityIDs {
		entityID = strings.TrimSpace(entityID)
		if entityID == "" {
			return nil, domain.ErrInvalidWorkspace
		}
		for _, userID := range userIDs {
			assignments = append(assignments, domain.RoleAssignment{
				RoleID: roleID, EntityID: entityID, UserID: userID, WorkspaceID: workspaceID, CreatedAt: now,
			})
		}
	}
	return assignments, nil
}

// DiscoverableByEmailPreference is the member preference behind Privacy &
// visibility's "Let people outside this workspace find me by email". It is on
// unless the member stored "false".
const DiscoverableByEmailPreference = "discoverable-by-email"

// DiscoverableContacts reports which of the named email addresses belong to a
// member this workspace lets others find. A workspace that is not discoverable
// answers no contacts, whatever the addresses match, and neither does a member
// who opted out.
func (m Messages) DiscoverableContacts(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, emails []string) ([]domain.User, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, actorID); err != nil {
		return nil, err
	}
	if len(emails) == 0 {
		return nil, domain.ErrInvalidWorkspace
	}
	workspace, err := m.Store.GetWorkspace(ctx, workspaceID)
	if err != nil {
		return nil, err
	}
	if workspace.Discoverability != domain.WorkspaceDiscoverabilityOpen {
		return []domain.User{}, nil
	}
	found := make([]domain.User, 0, len(emails))
	for _, email := range emails {
		email = strings.ToLower(strings.TrimSpace(email))
		if email == "" {
			continue
		}
		user, err := m.Store.FindUserByEmail(ctx, workspaceID, email)
		if err != nil {
			continue
		}
		if user.Deleted {
			continue
		}
		// A member who turned off "find me by email" in Privacy & visibility
		// is not found, whatever the workspace allows. A preference read that
		// fails withholds the member too: answering would be the one outcome
		// they may have asked not to have.
		preferences, err := m.Store.MemberPreferences(ctx, workspaceID, user.ID)
		if err != nil || preferences[DiscoverableByEmailPreference] == "false" {
			continue
		}
		found = append(found, user)
	}
	return found, nil
}

func (m Messages) AdminCreateWorkspace(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.UserID, domainName, name, description string, discoverability domain.WorkspaceDiscoverability) (domain.Workspace, error) {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actor); err != nil {
		return domain.Workspace{}, err
	}
	domainName = strings.ToLower(strings.TrimSpace(domainName))
	name = strings.TrimSpace(name)
	description = strings.TrimSpace(description)
	if domainName == "" || name == "" {
		return domain.Workspace{}, domain.ErrInvalidWorkspace
	}
	if discoverability == "" {
		discoverability = domain.WorkspaceDiscoverabilityOpen
	}
	if !discoverability.Valid() {
		return domain.Workspace{}, domain.ErrInvalidWorkspace
	}
	id, err := domain.NewWorkspaceID()
	if err != nil {
		return domain.Workspace{}, err
	}
	value := domain.Workspace{ID: id, Domain: domainName, Name: name, Description: description, Discoverability: discoverability}
	event, err := newEvent(id, actor, events.NewPayload("workspace.created", events.String("workspace_id", string(id)), events.String("domain", domainName)), time.Now().UTC())
	if err != nil {
		return domain.Workspace{}, err
	}
	if err := m.Store.CreateWorkspace(ctx, value, event); err != nil {
		return domain.Workspace{}, err
	}
	return value, nil
}

// TeamBillableInfo answers team.billableInfo, which discloses the full workspace
// roster and each member's billing-active state.
//
// Authority: requireWorkspaceAdmin. It gated on workspace membership, so any
// member could read the whole directory plus a billing fact about every other
// member, and the unbounded form walked the workspace with a membership read per
// user and accumulated the whole result in memory.
func (m Messages) TeamBillableInfo(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, targetID domain.UserID) (domain.BillableInfo, error) {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
		return domain.BillableInfo{}, err
	}
	if targetID != "" {
		user, err := m.Store.GetUser(ctx, targetID)
		if err != nil || user.WorkspaceID != workspaceID {
			return domain.BillableInfo{}, store.ErrNotFound
		}
		membership, err := m.Store.GetWorkspaceMembership(ctx, workspaceID, targetID)
		if err != nil {
			return domain.BillableInfo{}, err
		}
		return domain.BillableInfo{Users: []domain.BillableUser{{UserID: targetID, BillingActive: membership.Active && !user.Deleted}}}, nil
	}
	result := domain.BillableInfo{Users: make([]domain.BillableUser, 0)}
	request := domain.PageRequest{Limit: 200}
	for {
		page, err := m.Store.ListUsers(ctx, workspaceID, request)
		if err != nil {
			return domain.BillableInfo{}, err
		}
		for _, user := range page.Users {
			membership, err := m.Store.GetWorkspaceMembership(ctx, workspaceID, user.ID)
			if err != nil {
				return domain.BillableInfo{}, err
			}
			result.Users = append(result.Users, domain.BillableUser{UserID: user.ID, BillingActive: membership.Active && !user.Deleted})
		}
		if !page.HasMore || page.NextCursor == "" || page.NextCursor == request.Cursor {
			return result, nil
		}
		request.Cursor = page.NextCursor
	}
}

func (m Messages) Conversations(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, request domain.ConversationListRequest) (domain.ConversationPage, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return domain.ConversationPage{}, err
	}
	if err := domain.ValidateConversationTypes(request.Types); err != nil {
		return domain.ConversationPage{}, err
	}
	if request.MemberUserID != "" {
		member, err := m.Store.GetUser(ctx, request.MemberUserID)
		if err != nil || member.WorkspaceID != workspaceID {
			return domain.ConversationPage{}, store.ErrNotFound
		}
	}
	page, err := m.Store.ListConversations(ctx, workspaceID, userID, request)
	if err != nil {
		return domain.ConversationPage{}, err
	}
	if err := m.describeConversations(ctx, userID, page.Conversations); err != nil {
		return domain.ConversationPage{}, err
	}
	return page, nil
}

// barrierSeparates reports whether an information barrier stops any two of the
// named members from reaching each other. A barrier that is stored and never
// consulted is a setting an administrator believes in and the product ignores,
// which is worse than not offering it.
//
// The read is deliberately direct rather than cached: a workspace holds a
// handful of barriers, the groups are small, and a stale cache here would let
// through exactly the contact the barrier exists to stop.
func (m Messages) barrierSeparates(ctx context.Context, workspaceID domain.WorkspaceID, members []domain.UserID, subject domain.BarrierSubject) (bool, error) {
	return m.barrierSeparatesMatching(ctx, workspaceID, members, func(subjects []domain.BarrierSubject) bool {
		return slices.Contains(subjects, subject)
	})
}

// anyBarrierSeparates reports whether any barrier at all, whatever its restricted
// subjects, separates two of the named members. Sharing a channel and appearing
// in each other's search are contact between the groups just as a direct message
// is, but Slack expresses no per-subject toggle for them — a barrier between the
// groups keeps them apart everywhere — so they are gated on the barrier's mere
// existence rather than on the im/mpim/call subject set an administrator picked.
func (m Messages) anyBarrierSeparates(ctx context.Context, workspaceID domain.WorkspaceID, members []domain.UserID) (bool, error) {
	return m.barrierSeparatesMatching(ctx, workspaceID, members, func([]domain.BarrierSubject) bool { return true })
}

// barrieredMembers is every member an information barrier keeps away from actor,
// in either direction: a barrier separates its primary group from each group it
// is barriered from, and the wall stands both ways, so a member of one cannot
// share a channel with or see a member of the other. It reads the workspace's
// barriers directly for the same reason barrierSeparates does — a stale answer
// would let through exactly the contact the barrier exists to stop. It returns an
// empty set when no barrier touches actor, which is the common case.
func (m Messages) barrieredMembers(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.UserID) (map[domain.UserID]struct{}, error) {
	page, err := m.Store.ListBarriers(ctx, workspaceID, domain.PageRequest{Limit: barrierReadCeiling})
	if err != nil {
		return nil, err
	}
	result := make(map[domain.UserID]struct{})
	inGroup := func(groupID domain.UserGroupID) (bool, error) {
		group, err := m.Store.GetUserGroup(ctx, workspaceID, groupID)
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return slices.Contains(group.Users, actor), nil
	}
	addGroup := func(groupID domain.UserGroupID) error {
		group, err := m.Store.GetUserGroup(ctx, workspaceID, groupID)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		for _, member := range group.Users {
			if member != actor {
				result[member] = struct{}{}
			}
		}
		return nil
	}
	for _, barrier := range page.Barriers {
		primary, err := inGroup(barrier.PrimaryGroupID)
		if err != nil {
			return nil, err
		}
		if primary {
			for _, group := range barrier.BarrieredFromIDs {
				if err := addGroup(group); err != nil {
					return nil, err
				}
			}
			continue
		}
		for _, group := range barrier.BarrieredFromIDs {
			member, err := inGroup(group)
			if err != nil {
				return nil, err
			}
			if member {
				if err := addGroup(barrier.PrimaryGroupID); err != nil {
					return nil, err
				}
				break
			}
		}
	}
	return result, nil
}

func (m Messages) barrierSeparatesMatching(ctx context.Context, workspaceID domain.WorkspaceID, members []domain.UserID, matches func([]domain.BarrierSubject) bool) (bool, error) {
	if len(members) < 2 {
		return false, nil
	}
	page, err := m.Store.ListBarriers(ctx, workspaceID, domain.PageRequest{Limit: barrierReadCeiling})
	if err != nil {
		return false, err
	}
	present := make(map[domain.UserID]struct{}, len(members))
	for _, member := range members {
		present[member] = struct{}{}
	}
	for _, barrier := range page.Barriers {
		if !matches(barrier.Subjects) {
			continue
		}
		primary, err := m.groupHolds(ctx, workspaceID, barrier.PrimaryGroupID, present)
		if err != nil {
			return false, err
		}
		if !primary {
			continue
		}
		for _, group := range barrier.BarrieredFromIDs {
			barriered, err := m.groupHolds(ctx, workspaceID, group, present)
			if err != nil {
				return false, err
			}
			if barriered {
				return true, nil
			}
		}
	}
	return false, nil
}

// barrierReadCeiling bounds the barriers one check reads. A workspace with more
// than this many is beyond what this check was designed for, and answering from
// a partial list would silently let contact through.
const barrierReadCeiling = 200

func (m Messages) groupHolds(ctx context.Context, workspaceID domain.WorkspaceID, groupID domain.UserGroupID, members map[domain.UserID]struct{}) (bool, error) {
	group, err := m.Store.GetUserGroup(ctx, workspaceID, groupID)
	if err != nil {
		// A barrier naming a group that has gone is not a reason to allow
		// contact the barrier was built to stop, but it is also not this
		// caller's failure to report. It holds nobody, so it separates nobody.
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	for _, member := range group.Users {
		if _, present := members[member]; present {
			return true, nil
		}
	}
	return false, nil
}

// OpenConversation opens the direct conversation between the caller and users,
// creating it if it does not exist. Naming only the caller opens their self-DM.
// The result reports whether the conversation was already open for the caller,
// which conversations.open answers as already_open.
func (m Messages) OpenConversation(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, users []domain.UserID) (domain.DirectOpening, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return domain.DirectOpening{}, err
	}
	seen := map[domain.UserID]struct{}{userID: {}}
	for _, candidate := range users {
		candidate = domain.UserID(strings.TrimSpace(string(candidate)))
		if candidate == "" {
			return domain.DirectOpening{}, domain.ErrInvalidConversation
		}
		seen[candidate] = struct{}{}
	}
	members := make([]domain.UserID, 0, len(seen))
	for candidate := range seen {
		// Any member may DM Slackbot, which is in every workspace.
		if candidate == domain.SlackbotUserID {
			members = append(members, candidate)
			continue
		}
		member, err := m.Store.GetUser(ctx, candidate)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return domain.DirectOpening{}, err
		}
		if err != nil || member.WorkspaceID != workspaceID || member.Deleted {
			return domain.DirectOpening{}, domain.ErrUserNotFound
		}
		if _, err := m.Store.GetWorkspaceMembership(ctx, workspaceID, candidate); errors.Is(err, store.ErrNotFound) {
			return domain.DirectOpening{}, domain.ErrUserNotFound
		} else if err != nil {
			return domain.DirectOpening{}, err
		}
		members = append(members, candidate)
	}
	sort.Slice(members, func(left, right int) bool { return members[left] < members[right] })
	// Slack's current product contract allows a DM to contain up to nine
	// people total, including the caller. One person is the caller's self-DM.
	if len(users) == 0 || len(members) > 9 {
		return domain.DirectOpening{}, domain.ErrInvalidConversation
	}
	kind := domain.DirectKindFor(len(members))
	// Two people or nine, the barrier subject is the kind of conversation this
	// would be.
	subject := domain.BarrierSubjectDirect
	if kind == domain.ConversationTypeMPIM {
		subject = domain.BarrierSubjectGroupDirect
	}
	separated, err := m.barrierSeparates(ctx, workspaceID, members, subject)
	if err != nil {
		return domain.DirectOpening{}, err
	}
	if separated {
		return domain.DirectOpening{}, domain.ErrBarrieredFromMember
	}
	if existing, err := m.Store.FindDirectConversation(ctx, workspaceID, members); err == nil {
		event, eventErr := newEvent(workspaceID, userID, events.NewPayload("conversation.direct_opened", events.String("channel_id", string(existing.ID))), time.Now().UTC())
		if eventErr != nil {
			return domain.DirectOpening{}, eventErr
		}
		reopened, openErr := m.Store.SetDirectConversationOpen(ctx, workspaceID, userID, existing.ID, true, event)
		if openErr != nil {
			return domain.DirectOpening{}, openErr
		}
		described, err := m.describeConversation(ctx, userID, existing)
		return domain.DirectOpening{Conversation: described, AlreadyOpen: !reopened}, err
	} else if !errors.Is(err, store.ErrNotFound) {
		return domain.DirectOpening{}, err
	}
	id, err := domain.NewDirectConversationID(kind)
	if err != nil {
		return domain.DirectOpening{}, err
	}
	conversation := domain.Conversation{ID: id, WorkspaceID: workspaceID, Name: "direct", Kind: kind, Created: conversationInstant(time.Now()), CreatorID: userID}
	event, err := conversationLifecycleEvent(workspaceID, "conversation.direct_created", conversation, userID)
	if err != nil {
		return domain.DirectOpening{}, err
	}
	if err := m.Store.CreateDirectConversation(ctx, conversation, members, event); err != nil {
		if !errors.Is(err, store.ErrAlreadyExists) {
			return domain.DirectOpening{}, err
		}
		// Another request created it first; it is open for everyone in it.
		existing, err := m.Store.FindDirectConversation(ctx, workspaceID, members)
		if err != nil {
			return domain.DirectOpening{}, err
		}
		described, err := m.describeConversation(ctx, userID, existing)
		return domain.DirectOpening{Conversation: described, AlreadyOpen: true}, err
	}
	described, err := m.describeConversation(ctx, userID, conversation)
	return domain.DirectOpening{Conversation: described}, err
}

// AddPeopleToDirectConversation implements Slack's first-party DM transition.
// It is intentionally not exposed as a conversations.* Web API method: Slack
// documents this as a client journey, while conversations.open only opens the
// canonical exact participant set and has no history-selection argument.
func (m Messages) AddPeopleToDirectConversation(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, sourceID domain.ConversationID, additions []domain.UserID, history domain.DirectHistorySelection) (domain.Conversation, error) {
	if !history.Valid() || len(additions) == 0 {
		return domain.Conversation{}, domain.ErrInvalidConversation
	}
	if err := m.requireConversationMembership(ctx, workspaceID, userID, sourceID); err != nil {
		return domain.Conversation{}, err
	}
	source, err := m.Store.GetConversation(ctx, sourceID)
	if err != nil || source.WorkspaceID != workspaceID {
		return domain.Conversation{}, store.ErrNotFound
	}
	if !source.IsDirectOrGroup() {
		return domain.Conversation{}, domain.ErrInvalidConversation
	}
	page, err := m.Store.ListConversationMembers(ctx, sourceID, domain.PageRequest{Limit: 20})
	if err != nil {
		return domain.Conversation{}, err
	}
	if page.HasMore {
		return domain.Conversation{}, domain.ErrInvalidConversation
	}
	members := make(map[domain.UserID]struct{}, len(page.Users)+len(additions))
	for _, member := range page.Users {
		members[member.ID] = struct{}{}
	}
	added := make([]domain.UserID, 0, len(additions))
	for _, candidate := range additions {
		candidate = domain.UserID(strings.TrimSpace(string(candidate)))
		if candidate == "" {
			return domain.Conversation{}, domain.ErrInvalidConversation
		}
		if _, exists := members[candidate]; exists {
			continue
		}
		user, err := m.Store.GetUser(ctx, candidate)
		if err != nil || user.WorkspaceID != workspaceID || user.Deleted {
			return domain.Conversation{}, store.ErrNotFound
		}
		if _, err := m.activeWorkspaceMembership(ctx, workspaceID, candidate); err != nil {
			return domain.Conversation{}, store.ErrNotFound
		}
		members[candidate] = struct{}{}
		added = append(added, candidate)
	}
	if len(added) == 0 || len(members) > 9 {
		return domain.Conversation{}, domain.ErrInvalidConversation
	}
	memberIDs := make([]domain.UserID, 0, len(members))
	for member := range members {
		memberIDs = append(memberIDs, member)
	}
	sort.Slice(memberIDs, func(left, right int) bool { return memberIDs[left] < memberIDs[right] })
	sort.Slice(added, func(left, right int) bool { return added[left] < added[right] })
	if existing, err := m.Store.FindDirectConversation(ctx, workspaceID, memberIDs); err == nil {
		openEvent, eventErr := newEvent(workspaceID, userID, events.NewPayload("conversation.direct_opened", events.String("channel_id", string(existing.ID))), time.Now().UTC())
		if eventErr != nil {
			return domain.Conversation{}, eventErr
		}
		if _, eventErr = m.Store.SetDirectConversationOpen(ctx, workspaceID, userID, existing.ID, true, openEvent); eventErr != nil {
			return domain.Conversation{}, eventErr
		}
		return m.describeConversation(ctx, userID, existing)
	} else if !errors.Is(err, store.ErrNotFound) {
		return domain.Conversation{}, err
	}
	targetID, err := domain.NewConversationID()
	if err != nil {
		return domain.Conversation{}, err
	}
	target := domain.Conversation{ID: targetID, WorkspaceID: workspaceID, Name: "direct", Kind: domain.ConversationTypeMPIM}
	now := time.Now().UTC()
	sourceNoticeID, err := domain.NewMessageID()
	if err != nil {
		return domain.Conversation{}, err
	}
	targetNoticeID, err := domain.NewMessageID()
	if err != nil {
		return domain.Conversation{}, err
	}
	addedMentions := make([]string, len(added))
	for index, member := range added {
		addedMentions[index] = "<@" + string(member) + ">"
	}
	names := strings.Join(addedMentions, ", ")
	sourceNotice := domain.Message{ID: sourceNoticeID, WorkspaceID: workspaceID, Conversation: sourceID, AuthorID: userID, Text: "<@" + string(userID) + "> added " + names + " to a new conversation.", CreatedAt: now}
	targetNotice := domain.Message{ID: targetNoticeID, WorkspaceID: workspaceID, Conversation: targetID, AuthorID: userID, Text: "<@" + string(userID) + "> added " + names + " to this conversation.", CreatedAt: now}
	createdEvent, err := newEvent(workspaceID, userID, events.NewPayload(
		"conversation.direct_members_added",
		events.String("channel_id", string(targetID)),
		events.String("source_channel_id", string(sourceID)),
	), now)
	if err != nil {
		return domain.Conversation{}, err
	}
	sourceEvent, err := messageEvent(workspaceID, "message.created", sourceNotice)
	if err != nil {
		return domain.Conversation{}, err
	}
	targetEvent, err := messageEvent(workspaceID, "message.created", targetNotice)
	if err != nil {
		return domain.Conversation{}, err
	}
	expansion := domain.DirectConversationExpansion{
		Source:       sourceID,
		Target:       target,
		Members:      memberIDs,
		History:      history,
		SourceNotice: sourceNotice,
		TargetNotice: targetNotice,
	}
	if err := m.Store.ExpandDirectConversation(ctx, expansion, []events.Event{createdEvent, sourceEvent, targetEvent}); err != nil {
		if errors.Is(err, store.ErrAlreadyExists) {
			return m.described(ctx, userID)(m.Store.FindDirectConversation(ctx, workspaceID, memberIDs))
		}
		return domain.Conversation{}, err
	}
	return m.describeConversation(ctx, userID, target)
}

func (m Messages) ConvertGroupDirectToPrivate(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversationID domain.ConversationID, name string) (domain.Conversation, error) {
	if err := m.requireConversationMembership(ctx, workspaceID, userID, conversationID); err != nil {
		return domain.Conversation{}, err
	}
	conversation, err := m.Store.GetConversation(ctx, conversationID)
	if err != nil || conversation.WorkspaceID != workspaceID {
		return domain.Conversation{}, store.ErrNotFound
	}
	// Only a group DM becomes a private channel; a one-to-one DM never does.
	// The store refuses it too, but asking here first keeps a one-to-one DM
	// from being reported as a permission refusal.
	if conversation.Kind != domain.ConversationTypeMPIM {
		return domain.Conversation{}, domain.ErrInvalidConversation
	}
	membership, err := m.activeWorkspaceMembership(ctx, workspaceID, userID)
	if err != nil {
		return domain.Conversation{}, err
	}
	// Slack allows members and multi-channel guests by default, but not
	// single-channel guests.
	if membership.UltraRestricted {
		return domain.Conversation{}, domain.ErrNotWorkspaceAdmin
	}
	// The result is a private channel, so whoever the workspace lets create
	// one is who may convert.
	if err := m.requirePrivateChannelCreator(ctx, workspaceID, userID); err != nil {
		return domain.Conversation{}, err
	}
	name, err = domain.NormalizeChannelName(name)
	if err != nil {
		return domain.Conversation{}, err
	}
	now := time.Now().UTC()
	noticeID, err := domain.NewMessageID()
	if err != nil {
		return domain.Conversation{}, err
	}
	notice := domain.Message{
		ID:           noticeID,
		WorkspaceID:  workspaceID,
		Conversation: conversationID,
		AuthorID:     userID,
		Text:         "<@" + string(userID) + "> changed this group DM to the private channel #" + name + ".",
		CreatedAt:    now,
	}
	convertedEvent, err := newEvent(workspaceID, userID, events.NewPayload(
		"conversation.group_direct_converted",
		events.String("channel_id", string(conversationID)),
		events.String("name", name),
	), now)
	if err != nil {
		return domain.Conversation{}, err
	}
	noticeEvent, err := messageEvent(workspaceID, "message.created", notice)
	if err != nil {
		return domain.Conversation{}, err
	}
	return m.described(ctx, userID)(m.Store.ConvertGroupDirectToPrivate(ctx, domain.GroupDirectConversion{Conversation: conversationID, Name: name, Notice: notice}, []events.Event{convertedEvent, noticeEvent}))
}

// CreateConversation creates a channel the creator joins. purpose is its
// description, which admin.conversations.create takes; it is written with the
// channel, so a channel never exists without the description it was asked for.
func (m Messages) CreateConversation(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, name string, private bool, purpose string) (domain.Conversation, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return domain.Conversation{}, err
	}
	if err := m.refuseGuest(ctx, workspaceID, userID); err != nil {
		return domain.Conversation{}, err
	}
	if private {
		if err := m.requirePrivateChannelCreator(ctx, workspaceID, userID); err != nil {
			return domain.Conversation{}, err
		}
	}
	name, err := domain.NormalizeChannelName(name)
	if err != nil {
		return domain.Conversation{}, err
	}
	id, err := domain.NewConversationID()
	if err != nil {
		return domain.Conversation{}, err
	}
	conversation := domain.Conversation{ID: id, WorkspaceID: workspaceID, Name: name, Kind: domain.ConversationKindFor(private, false, false),
		Created: conversationInstant(time.Now()), CreatorID: userID}
	if purpose = strings.TrimSpace(purpose); purpose != "" {
		if utf8.RuneCountInString(purpose) > domain.MaxConversationTextLength {
			return domain.Conversation{}, domain.ErrConversationTextTooLong
		}
		conversation.Purpose, conversation.PurposeSetBy, conversation.PurposeSetAt = purpose, userID, conversation.Created
	}
	event, err := conversationLifecycleEvent(workspaceID, "conversation.created", conversation, userID)
	if err != nil {
		return domain.Conversation{}, err
	}
	if err := m.Store.CreateConversation(ctx, conversation, userID, event); err != nil {
		return domain.Conversation{}, err
	}
	return m.describeConversation(ctx, userID, conversation)
}

func (m Messages) RenameConversation(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversationID domain.ConversationID, name string) (domain.Conversation, error) {
	if err := m.requireConversationMembership(ctx, workspaceID, userID, conversationID); err != nil {
		return domain.Conversation{}, err
	}
	conversation, err := m.Store.GetConversation(ctx, conversationID)
	if err != nil {
		return domain.Conversation{}, err
	}
	if conversation.Kind == domain.ConversationTypeIM {
		return domain.Conversation{}, domain.ErrInvalidConversation
	}
	if conversation.Kind == domain.ConversationTypeMPIM {
		name = strings.Join(strings.Fields(strings.TrimSpace(name)), " ")
		if name == "" || len(name) > 80 {
			return domain.Conversation{}, domain.ErrInvalidConversation
		}
	} else if name, err = domain.NormalizeChannelName(name); err != nil {
		return domain.Conversation{}, err
	}
	renamed := conversation
	renamed.Name = name
	event, err := conversationLifecycleEvent(workspaceID, "conversation.renamed", renamed, userID)
	if err != nil {
		return domain.Conversation{}, err
	}
	notice, err := conversationNotice(workspaceID, conversationID, userID, domain.MessageSubtypeChannelName, domain.ChannelNotice{Name: name, OldName: conversation.Name})
	if err != nil {
		return domain.Conversation{}, err
	}
	return m.described(ctx, userID)(m.Store.RenameConversation(ctx, conversationID, name, event, notice))
}

func (m Messages) SetConversationTopic(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversationID domain.ConversationID, topic string) (domain.Conversation, error) {
	return m.setConversationText(ctx, workspaceID, userID, conversationID, topic, domain.MessageSubtypeChannelTopic)
}

func (m Messages) SetConversationPurpose(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversationID domain.ConversationID, purpose string) (domain.Conversation, error) {
	return m.setConversationText(ctx, workspaceID, userID, conversationID, purpose, domain.MessageSubtypeChannelPurpose)
}

// setConversationText is conversations.setTopic and conversations.setPurpose,
// which differ only in the field they write. The two were copies, and each
// needed the same archived and length rules.
func (m Messages) setConversationText(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversationID domain.ConversationID, value string, subtype domain.MessageSubtype) (domain.Conversation, error) {
	if err := m.requireConversationMembership(ctx, workspaceID, userID, conversationID); err != nil {
		return domain.Conversation{}, err
	}
	conversation, err := m.Store.GetConversation(ctx, conversationID)
	if err != nil {
		return domain.Conversation{}, err
	}
	if conversation.Archived {
		return domain.Conversation{}, domain.ErrConversationArchived
	}
	value = strings.TrimSpace(value)
	if utf8.RuneCountInString(value) > domain.MaxConversationTextLength {
		return domain.Conversation{}, domain.ErrConversationTextTooLong
	}
	text := domain.ConversationText{Value: value, SetBy: userID, SetAt: conversationInstant(time.Now())}
	topic, detail := "conversation.topic_changed", domain.ChannelNotice{Topic: value}
	if subtype == domain.MessageSubtypeChannelPurpose {
		topic, detail = "conversation.purpose_changed", domain.ChannelNotice{Purpose: value}
	}
	event, err := conversationEvent(workspaceID, topic, conversationID)
	if err != nil {
		return domain.Conversation{}, err
	}
	notice, err := conversationNotice(workspaceID, conversationID, userID, subtype, detail)
	if err != nil {
		return domain.Conversation{}, err
	}
	if subtype == domain.MessageSubtypeChannelPurpose {
		return m.described(ctx, userID)(m.Store.SetConversationPurpose(ctx, conversationID, text, event, notice))
	}
	return m.described(ctx, userID)(m.Store.SetConversationTopic(ctx, conversationID, text, event, notice))
}

// conversationInstant is the resolution a conversation's timestamps are kept
// at: Slack reports them in whole seconds, and the SQL stores keep seconds, so
// the in-memory store must not remember a finer instant than they can.
func conversationInstant(value time.Time) time.Time {
	return value.UTC().Truncate(time.Second)
}

func (m Messages) SetConversationArchived(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversationID domain.ConversationID, archived bool) (domain.Conversation, error) {
	if err := m.requireConversationMembership(ctx, workspaceID, userID, conversationID); err != nil {
		return domain.Conversation{}, err
	}
	conversation, err := m.Store.GetConversation(ctx, conversationID)
	if err != nil {
		return domain.Conversation{}, err
	}
	if conversation.IsDirectOrGroup() {
		return domain.Conversation{}, domain.ErrInvalidConversation
	}
	if archived == conversation.Archived {
		if archived {
			return domain.Conversation{}, domain.ErrConversationAlreadyArchived
		}
		return domain.Conversation{}, domain.ErrConversationNotArchived
	}
	if archived {
		required, err := m.isDefaultConversation(ctx, workspaceID, conversationID)
		if err != nil {
			return domain.Conversation{}, err
		}
		if required {
			return domain.Conversation{}, domain.ErrCannotArchiveDefault
		}
	}
	topic := "conversation.unarchived"
	if archived {
		topic = "conversation.archived"
	}
	event, err := conversationLifecycleEvent(workspaceID, topic, conversation, userID)
	if err != nil {
		return domain.Conversation{}, err
	}
	return m.Store.SetConversationArchived(ctx, conversationID, archived, event)
}

func (m Messages) JoinConversation(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversationID domain.ConversationID) (domain.Conversation, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return domain.Conversation{}, err
	}
	conversation, err := m.Store.GetConversation(ctx, conversationID)
	if err != nil || conversation.WorkspaceID != workspaceID {
		return domain.Conversation{}, store.ErrNotFound
	}
	if conversation.Archived {
		return domain.Conversation{}, domain.ErrInvalidConversation
	}
	// Joining is self-service, which is exactly what a guest does not have: a
	// single-channel guest could otherwise walk into every public channel in
	// the workspace, one identifier at a time.
	if err := m.refuseGuest(ctx, workspaceID, userID); err != nil {
		return domain.Conversation{}, err
	}
	// Joining is self-service, so it is only ever available for an open channel.
	// A private channel is joined by invitation and a direct conversation by
	// opening it, and neither may be entered by naming an identifier. The store
	// refuses this too, inside the write transaction, which is where the race-free
	// enforcement belongs — but every neighbouring method states its own
	// precondition, and this one silently depended on a backend detail.
	if conversation.Kind.OrPublic() != domain.ConversationTypePublic {
		return domain.Conversation{}, store.ErrNotFound
	}
	event, err := newEvent(workspaceID, userID, events.NewPayload(
		"conversation.member_added",
		events.String("channel_id", string(conversationID)),
		events.String("user_id", string(userID)),
	), time.Now().UTC())
	if err != nil {
		return domain.Conversation{}, err
	}
	notice, err := conversationNotice(workspaceID, conversationID, userID, domain.MessageSubtypeChannelJoin, domain.ChannelNotice{})
	if err != nil {
		return domain.Conversation{}, err
	}
	if err := m.Store.AddConversationMember(ctx, conversationID, userID, event, notice); err != nil {
		return domain.Conversation{}, err
	}
	return m.describeConversation(ctx, userID, conversation)
}

func (m Messages) InviteConversationMembers(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversationID domain.ConversationID, users []domain.UserID) (domain.Conversation, error) {
	result, err := m.inviteConversationMembersWithOptions(ctx, workspaceID, userID, conversationID, users, false)
	if err != nil {
		return domain.Conversation{}, err
	}
	if len(result.Failures) == 0 {
		return m.describeConversation(ctx, userID, result.Conversation)
	}
	switch result.Failures[0].Reason {
	case conversationInviteSelf:
		return domain.Conversation{}, domain.ErrCannotInviteSelf
	case conversationInviteAlreadyInChannel:
		return domain.Conversation{}, store.ErrAlreadyExists
	case conversationInviteBarriered:
		return domain.Conversation{}, domain.ErrBarrieredFromMember
	default:
		return domain.Conversation{}, store.ErrNotFound
	}
}

// inviteConversationMembersWithOptions implements ordinary
// conversations.invite. By default every invitee is validated before the store
// is mutated, so one invalid user makes the whole request atomic. force permits
// the valid subset to proceed while retaining rejected invitees for the
// transport's per-user error response.
func (m Messages) inviteConversationMembersWithOptions(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversationID domain.ConversationID, users []domain.UserID, force bool) (conversationInviteResult, error) {
	if err := m.requireConversationMembership(ctx, workspaceID, userID, conversationID); err != nil {
		return conversationInviteResult{}, err
	}
	conversation, err := m.Store.GetConversation(ctx, conversationID)
	if err != nil || conversation.WorkspaceID != workspaceID {
		return conversationInviteResult{}, store.ErrNotFound
	}
	if conversation.IsDirectOrGroup() || conversation.Archived {
		return conversationInviteResult{}, domain.ErrInvalidConversation
	}

	// A barrier keeps its separated groups out of the same channel, so an invitee
	// barriered from anyone already here — or from another invitee admitted in the
	// same request — is refused. The current members are read once; the set grows
	// as invitees are admitted so two barriered people cannot slip in together.
	memberPage, err := m.Store.ListConversationMembers(ctx, conversationID, domain.PageRequest{Limit: barrierReadCeiling})
	if err != nil {
		return conversationInviteResult{}, err
	}
	channelMembers := make(map[domain.UserID]struct{}, len(memberPage.Users)+len(users))
	for _, member := range memberPage.Users {
		channelMembers[member.ID] = struct{}{}
	}

	result := conversationInviteResult{Conversation: conversation}
	seen := make(map[domain.UserID]struct{}, len(users))
	valid := make([]domain.UserID, 0, len(users))
	for _, targetID := range users {
		targetID = domain.UserID(strings.TrimSpace(string(targetID)))
		if targetID == "" {
			result.Failures = append(result.Failures, conversationInviteFailure{UserID: targetID, Reason: conversationInviteUserNotFound})
			continue
		}
		if _, exists := seen[targetID]; exists {
			continue
		}
		seen[targetID] = struct{}{}
		if targetID == userID {
			result.Failures = append(result.Failures, conversationInviteFailure{UserID: targetID, Reason: conversationInviteSelf})
			continue
		}
		target, lookupErr := m.Store.GetUser(ctx, targetID)
		if lookupErr != nil || target.WorkspaceID != workspaceID || target.Deleted {
			result.Failures = append(result.Failures, conversationInviteFailure{UserID: targetID, Reason: conversationInviteUserNotFound})
			continue
		}
		member, membershipErr := m.Store.IsConversationMember(ctx, conversationID, targetID)
		if membershipErr != nil {
			return conversationInviteResult{}, membershipErr
		}
		if member {
			result.Failures = append(result.Failures, conversationInviteFailure{UserID: targetID, Reason: conversationInviteAlreadyInChannel})
			continue
		}
		barriered, barrierErr := m.barrieredMembers(ctx, workspaceID, targetID)
		if barrierErr != nil {
			return conversationInviteResult{}, barrierErr
		}
		separated := false
		for id := range barriered {
			if _, here := channelMembers[id]; here {
				separated = true
				break
			}
		}
		if separated {
			result.Failures = append(result.Failures, conversationInviteFailure{UserID: targetID, Reason: conversationInviteBarriered})
			continue
		}
		channelMembers[targetID] = struct{}{}
		valid = append(valid, targetID)
	}
	if len(valid) == 0 || (!force && len(result.Failures) != 0) {
		return result, nil
	}

	event, err := newEvent(workspaceID, userID, events.NewPayload("conversation.members_invited", events.String("channel_id", string(conversationID)), events.Strings("user_ids", userIDStrings(valid))), time.Now().UTC())
	if err != nil {
		return conversationInviteResult{}, err
	}
	if err := m.Store.InviteConversationMembers(ctx, conversationID, valid, event); err != nil {
		return conversationInviteResult{}, err
	}
	result.InvitedCount = len(valid)
	return result, nil
}

func (m Messages) AdminInviteConversationMembers(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversationID domain.ConversationID, users []domain.UserID) (domain.Conversation, error) {
	return m.described(ctx, userID)(m.adminInviteConversationMembers(ctx, workspaceID, userID, conversationID, users))
}

func (m Messages) AdminConvertConversationToPrivate(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversationID domain.ConversationID) (domain.Conversation, error) {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, userID); err != nil {
		return domain.Conversation{}, err
	}
	conversation, err := m.Store.GetConversation(ctx, conversationID)
	if err != nil || conversation.WorkspaceID != workspaceID {
		return domain.Conversation{}, store.ErrNotFound
	}
	if conversation.Kind.OrPublic() != domain.ConversationTypePublic {
		return domain.Conversation{}, domain.ErrInvalidConversation
	}
	event, err := newEvent(workspaceID, userID, conversationPayload("conversation.converted_to_private", conversationID), time.Now().UTC())
	if err != nil {
		return domain.Conversation{}, err
	}
	return m.described(ctx, userID)(m.Store.SetConversationPrivate(ctx, conversationID, event))
}

// AdminConvertConversationToPublic is the reverse of
// AdminConvertConversationToPrivate, and is deliberately stricter.
//
// Making a channel private hides what was said from people who could already
// read it. Making one public shows what was said to people who never could, and
// nothing in the product can take that back — so the two are not the same
// operation with a flag flipped.
//
// A channel an external organization is in is refused. Those members joined a
// private conversation; making it public would expose it to a workspace they
// never agreed to be visible to, and no administrator of this workspace speaks
// for them.
func (m Messages) AdminConvertConversationToPublic(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversationID domain.ConversationID) (domain.Conversation, error) {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, userID); err != nil {
		return domain.Conversation{}, err
	}
	conversation, err := m.Store.GetConversation(ctx, conversationID)
	if err != nil || conversation.WorkspaceID != workspaceID {
		return domain.Conversation{}, store.ErrNotFound
	}
	if conversation.Kind != domain.ConversationTypePrivate {
		return domain.Conversation{}, domain.ErrInvalidConversation
	}
	teams, _, err := m.Store.ListConversationTeams(ctx, workspaceID, conversationID)
	if err != nil {
		return domain.Conversation{}, err
	}
	for _, team := range teams {
		if team != workspaceID {
			return domain.Conversation{}, domain.ErrInvalidConversation
		}
	}
	event, err := newEvent(workspaceID, userID, conversationPayload("conversation.converted_to_public", conversationID), time.Now().UTC())
	if err != nil {
		return domain.Conversation{}, err
	}
	return m.described(ctx, userID)(m.Store.SetConversationPublic(ctx, conversationID, event))
}

func (m Messages) AdminGetConversationPrefs(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversationID domain.ConversationID) (domain.ConversationPrefs, error) {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, userID); err != nil {
		return domain.ConversationPrefs{}, err
	}
	conversation, err := m.Store.GetConversation(ctx, conversationID)
	if err != nil || conversation.WorkspaceID != workspaceID || conversation.IsDirectOrGroup() {
		return domain.ConversationPrefs{}, store.ErrNotFound
	}
	return m.Store.GetConversationPrefs(ctx, conversationID)
}

func (m Messages) AdminSetConversationPrefs(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversationID domain.ConversationID, value domain.ConversationPrefs) (domain.ConversationPrefs, error) {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, userID); err != nil {
		return domain.ConversationPrefs{}, err
	}
	conversation, err := m.Store.GetConversation(ctx, conversationID)
	if err != nil || conversation.WorkspaceID != workspaceID || conversation.IsDirectOrGroup() {
		return domain.ConversationPrefs{}, store.ErrNotFound
	}
	value, err = normalizeConversationPrefs(value)
	if err != nil {
		return domain.ConversationPrefs{}, err
	}
	for _, target := range append(append([]domain.UserID{}, value.CanThread.Users...), value.WhoCanPost.Users...) {
		member, lookupErr := m.Store.GetUser(ctx, target)
		if lookupErr != nil || member.WorkspaceID != workspaceID || member.Deleted {
			return domain.ConversationPrefs{}, domain.ErrInvalidConversationPrefs
		}
	}
	event, err := newEvent(workspaceID, userID, conversationPayload("conversation.preferences_changed", conversationID), time.Now().UTC())
	if err != nil {
		return domain.ConversationPrefs{}, err
	}
	return m.Store.SetConversationPrefs(ctx, conversationID, value, event)
}

func normalizeConversationPrefs(value domain.ConversationPrefs) (domain.ConversationPrefs, error) {
	var err error
	value.CanThread, err = normalizeConversationPreferenceList(value.CanThread)
	if err != nil {
		return domain.ConversationPrefs{}, err
	}
	value.WhoCanPost, err = normalizeConversationPreferenceList(value.WhoCanPost)
	if err != nil {
		return domain.ConversationPrefs{}, err
	}
	return value, nil
}

func normalizeConversationPreferenceList(value domain.ConversationPreferenceList) (domain.ConversationPreferenceList, error) {
	types := make([]domain.ConversationPreferenceType, 0, len(value.Types))
	typeSeen := make(map[domain.ConversationPreferenceType]struct{}, len(value.Types))
	for _, item := range value.Types {
		item = domain.ConversationPreferenceType(strings.TrimSpace(string(item)))
		if !item.Valid() {
			return domain.ConversationPreferenceList{}, domain.ErrInvalidConversationPrefs
		}
		if _, exists := typeSeen[item]; exists {
			continue
		}
		typeSeen[item] = struct{}{}
		types = append(types, item)
	}
	users := make([]domain.UserID, 0, len(value.Users))
	userSeen := make(map[domain.UserID]struct{}, len(value.Users))
	for _, item := range value.Users {
		item = domain.UserID(strings.TrimSpace(string(item)))
		if item == "" {
			return domain.ConversationPreferenceList{}, domain.ErrInvalidConversationPrefs
		}
		if _, exists := userSeen[item]; exists {
			continue
		}
		userSeen[item] = struct{}{}
		users = append(users, item)
	}
	if len(types) > 20 || len(users) > 100 {
		return domain.ConversationPreferenceList{}, domain.ErrInvalidConversationPrefs
	}
	sort.Slice(types, func(i, j int) bool { return types[i] < types[j] })
	sort.Slice(users, func(i, j int) bool { return users[i] < users[j] })
	return domain.ConversationPreferenceList{Types: types, Users: users}, nil
}

// AdminSearchConversations is admin.conversations.search. An empty query is
// every channel, which is what Slack's method answers when it names none.
func (m Messages) AdminSearchConversations(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, search domain.ConversationSearch, request domain.PageRequest) (domain.ConversationPage, error) {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, userID); err != nil {
		return domain.ConversationPage{}, err
	}
	search.Query = strings.Join(strings.Fields(strings.ToLower(search.Query)), " ")
	if len(search.Query) > 200 || !search.Sort.Valid() {
		return domain.ConversationPage{}, domain.ErrInvalidConversation
	}
	return m.Store.SearchConversations(ctx, workspaceID, search, request)
}

func (m Messages) AdminConversationTeams(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.UserID, conversationID domain.ConversationID, request domain.PageRequest) ([]domain.WorkspaceID, bool, domain.Cursor, error) {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actor); err != nil {
		return nil, false, "", err
	}
	if request.Limit <= 0 {
		return nil, false, "", domain.ErrInvalidConversation
	}
	if _, err := domain.DecodeListCursor(request.Cursor); err != nil {
		return nil, false, "", err
	}
	conversation, err := m.Store.GetConversation(ctx, conversationID)
	if err != nil || conversation.WorkspaceID != workspaceID {
		return nil, false, "", store.ErrNotFound
	}
	teams, _, err := m.Store.ListConversationTeams(ctx, workspaceID, conversationID)
	if err != nil {
		return nil, false, "", err
	}
	after, err := domain.DecodeListCursor(request.Cursor)
	if err != nil {
		return nil, false, "", err
	}
	start := 0
	for start < len(teams) && string(teams[start]) <= after {
		start++
	}
	teams = teams[start:]
	hasMore := len(teams) > request.Limit
	if hasMore {
		teams = teams[:request.Limit]
	}
	var next domain.Cursor
	if hasMore {
		next, err = domain.NewListCursor(string(teams[len(teams)-1]))
		if err != nil {
			return nil, false, "", err
		}
	}
	return teams, hasMore, next, nil
}

func (m Messages) AdminSetConversationTeams(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.UserID, conversationID domain.ConversationID, teams []domain.WorkspaceID, orgChannel bool) error {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actor); err != nil {
		return err
	}
	conversation, err := m.Store.GetConversation(ctx, conversationID)
	if err != nil || conversation.WorkspaceID != workspaceID {
		return store.ErrNotFound
	}
	seen := make(map[domain.WorkspaceID]struct{}, len(teams))
	for _, teamID := range teams {
		teamID = domain.WorkspaceID(strings.TrimSpace(string(teamID)))
		// A conversation may only be associated with a workspace this actor's
		// authority covers. Testing existence instead accepted any workspace id on
		// the deployment, which wrote a cross-tenant row and — because a missing
		// workspace answered differently from a foreign one — turned the operation
		// into an oracle any workspace administrator could use to enumerate every
		// tenant. A foreign id and an absent id are now the same refusal.
		//
		// This process's topology places one workspace behind a conversation, the
		// same fact AdminAddUserGroupTeams asserts. A multi-workspace association
		// needs a persisted organization edge, which does not exist.
		if teamID != workspaceID {
			return domain.ErrInvalidConversation
		}
		seen[teamID] = struct{}{}
	}
	if len(seen) == 0 && !orgChannel {
		return domain.ErrInvalidConversation
	}
	normalized := make([]domain.WorkspaceID, 0, len(seen))
	for teamID := range seen {
		normalized = append(normalized, teamID)
	}
	sort.Slice(normalized, func(i, j int) bool { return normalized[i] < normalized[j] })
	event, err := newEvent(workspaceID, actor, events.NewPayload("conversation.teams_changed", events.String("channel_id", string(conversationID)), events.Strings("team_ids", workspaceIDStrings(normalized)), events.Bool("org_channel", orgChannel)), time.Now().UTC())
	if err != nil {
		return err
	}
	return m.Store.SetConversationTeams(ctx, workspaceID, conversationID, normalized, orgChannel, event)
}

func (m Messages) AdminDisconnectSharedConversation(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.UserID, conversationID domain.ConversationID, leaving []domain.WorkspaceID) error {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actor); err != nil {
		return err
	}
	// Every sibling administrative conversation method proves the conversation
	// belongs to the actor's workspace before minting an event for it. This one
	// relied on the store's own predicate, so it emitted a journal record naming a
	// conversation that may not exist and refused in a different shape from the
	// rest.
	conversation, err := m.Store.GetConversation(ctx, conversationID)
	if err != nil || conversation.WorkspaceID != workspaceID {
		return store.ErrNotFound
	}
	for index, team := range leaving {
		leaving[index] = domain.WorkspaceID(strings.TrimSpace(string(team)))
		if leaving[index] == "" {
			return domain.ErrInvalidConversation
		}
	}
	event, err := newEvent(workspaceID, actor, events.NewPayload("conversation.shared_disconnected", events.String("channel_id", string(conversationID)), events.Strings("team_ids", workspaceIDStrings(leaving))), time.Now().UTC())
	if err != nil {
		return err
	}
	return m.Store.DisconnectConversationTeams(ctx, workspaceID, conversationID, leaving, event)
}

func (m Messages) AdminConnectedChannelInfo(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.UserID, channels []domain.ConversationID, teams []domain.WorkspaceID, request domain.PageRequest) ([]domain.ConnectedChannelInfo, bool, domain.Cursor, error) {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actor); err != nil {
		return nil, false, "", err
	}
	if request.Limit <= 0 {
		return nil, false, "", domain.ErrInvalidConversation
	}
	return m.Store.ListConnectedChannelInfo(ctx, workspaceID, channels, teams, request)
}

func normalizeEmojiName(value string) string {
	return strings.ToLower(strings.Trim(strings.TrimSpace(value), ":"))
}

func validEmojiName(value string) bool {
	if value == "" || len(value) > 255 {
		return false
	}
	for _, character := range value {
		if (character >= 'a' && character <= 'z') ||
			(character >= '0' && character <= '9') ||
			character == '_' || character == '-' || character == '+' {
			continue
		}
		return false
	}
	return true
}

// nameShadowsBuiltInEmoji reports whether a proposed custom-emoji name would
// shadow a built-in one. Slack refuses a custom emoji that takes the name of a
// default emoji, and the default set is the catalog this product already ships
// and renders, so the check enforces a known dataset rather than a guessed
// vocabulary. slackemoji.Lookup matches a primary name or any alias and applies
// the same normalization the callers already did, so the argument is passed
// through as-is.
func nameShadowsBuiltInEmoji(name string) bool {
	_, found := slackemoji.Lookup(name)
	return found
}

func (m Messages) Emojis(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID) ([]domain.CustomEmoji, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return nil, err
	}
	return m.Store.ListEmojis(ctx, workspaceID)
}

// EmojiRevision is when the workspace's custom emoji set last changed, which
// emoji.list reports as cache_ts. It is the zero time for a workspace whose
// custom set never changed.
func (m Messages) EmojiRevision(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID) (time.Time, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return time.Time{}, err
	}
	return m.Store.EmojiRevision(ctx, workspaceID)
}

func (m Messages) AdminAddEmoji(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, name, imageURL string) error {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, userID); err != nil {
		return err
	}
	name, imageURL = normalizeEmojiName(name), strings.TrimSpace(imageURL)
	parsedURL, urlErr := url.Parse(imageURL)
	if !validEmojiName(name) || imageURL == "" || len(imageURL) > 2048 || urlErr != nil ||
		(parsedURL.Scheme != "http" && parsedURL.Scheme != "https") || parsedURL.Host == "" {
		return domain.ErrInvalidEmoji
	}
	if nameShadowsBuiltInEmoji(name) {
		return domain.ErrEmojiAlreadyExists
	}
	now := time.Now().UTC()
	event, err := newEvent(workspaceID, userID, events.NewPayload("emoji.added", events.String("name", name), events.String("value", imageURL)), now)
	if err != nil {
		return err
	}
	err = m.Store.AddEmoji(ctx, domain.CustomEmoji{WorkspaceID: workspaceID, Name: name, URL: imageURL, CreatedAt: now, CreatedBy: userID}, event)
	if errors.Is(err, store.ErrAlreadyExists) {
		return domain.ErrEmojiAlreadyExists
	}
	return err
}

func (m Messages) AdminAddEmojiAlias(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, name, target string) error {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, userID); err != nil {
		return err
	}
	name, target = normalizeEmojiName(name), normalizeEmojiName(target)
	if !validEmojiName(name) || !validEmojiName(target) || name == target {
		return domain.ErrInvalidEmoji
	}
	if nameShadowsBuiltInEmoji(name) {
		return domain.ErrEmojiAlreadyExists
	}
	// Slack lets an alias name either a custom emoji or a built-in one
	// (`:thumbsup_all:` → `:+1:`). An alias of an alias is resolved to its
	// target so a client never has to follow a chain.
	found := false
	if nameShadowsBuiltInEmoji(target) {
		found = true
	} else {
		emojis, err := m.Store.ListEmojis(ctx, workspaceID)
		if err != nil {
			return err
		}
		for _, value := range emojis {
			if value.Name == target {
				found = true
				if value.AliasFor != "" {
					target = value.AliasFor
				}
				break
			}
		}
	}
	if !found {
		return store.ErrNotFound
	}
	if target == name {
		return domain.ErrInvalidEmoji
	}
	now := time.Now().UTC()
	event, err := newEvent(workspaceID, userID, events.NewPayload("emoji.alias_added", events.String("name", name), events.String("alias_for", target)), now)
	if err != nil {
		return err
	}
	err = m.Store.AddEmoji(ctx, domain.CustomEmoji{WorkspaceID: workspaceID, Name: name, AliasFor: target, CreatedAt: now, CreatedBy: userID}, event)
	if errors.Is(err, store.ErrAlreadyExists) {
		return domain.ErrEmojiAlreadyExists
	}
	return err
}

func (m Messages) AdminRemoveEmoji(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, name string) error {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, userID); err != nil {
		return err
	}
	name = normalizeEmojiName(name)
	if name == "" {
		return domain.ErrInvalidEmoji
	}
	// The store removes the aliases that point at the emoji with it, so the
	// emoji_changed event names them too: a client that only drops `name`
	// would keep rendering aliases of an image that is gone.
	emojis, err := m.Store.ListEmojis(ctx, workspaceID)
	if err != nil {
		return err
	}
	names := []string{name}
	blobKey := ""
	for _, value := range emojis {
		if value.AliasFor == name {
			names = append(names, value.Name)
		}
		if value.Name == name && value.AliasFor == "" {
			blobKey, _ = domain.CustomEmojiBlobKey(workspaceID, value.URL)
		}
	}
	now := time.Now().UTC()
	event, err := newEvent(workspaceID, userID, events.NewPayload("emoji.removed", events.String("name", name), events.Strings("names", names)), now)
	if err != nil {
		return err
	}
	written := []events.Event{event}
	// An uploaded image is reclaimed in the same commit that removes the
	// emoji, as a replaced profile photo is, so a crash between the two cannot
	// leave a blob nothing refers to.
	if blobKey != "" {
		cleanup, cleanupErr := newEvent(workspaceID, userID, events.BlobKey(events.CustomEmojiBlobDeleteTopic, blobKey), now)
		if cleanupErr != nil {
			return cleanupErr
		}
		written = append(written, cleanup)
	}
	return m.Store.RemoveEmoji(ctx, workspaceID, name, written...)
}

func (m Messages) AdminRenameEmoji(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, oldName, newName string) error {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, userID); err != nil {
		return err
	}
	oldName, newName = normalizeEmojiName(oldName), normalizeEmojiName(newName)
	if oldName == "" || newName == "" || oldName == newName || len(oldName) > 255 || len(newName) > 255 {
		return domain.ErrInvalidEmoji
	}
	if nameShadowsBuiltInEmoji(newName) {
		return domain.ErrEmojiAlreadyExists
	}
	event, err := newEvent(workspaceID, userID, events.NewPayload("emoji.renamed", events.String("old_name", oldName), events.String("new_name", newName)), time.Now().UTC())
	if err != nil {
		return err
	}
	err = m.Store.RenameEmoji(ctx, workspaceID, oldName, newName, event)
	if errors.Is(err, store.ErrAlreadyExists) {
		return domain.ErrEmojiAlreadyExists
	}
	return err
}

func normalizeUserGroupChannels(values []domain.ConversationID) ([]domain.ConversationID, error) {
	seen := make(map[domain.ConversationID]struct{}, len(values))
	result := make([]domain.ConversationID, 0, len(values))
	for _, value := range values {
		value = domain.ConversationID(strings.TrimSpace(string(value)))
		if value == "" {
			return nil, domain.ErrInvalidUserGroup
		}
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	sort.Slice(result, func(i, j int) bool { return result[i] < result[j] })
	return result, nil
}

func (m Messages) UserGroupChannels(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.UserID, id domain.UserGroupID) ([]domain.ConversationID, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, actor); err != nil {
		return nil, err
	}
	value, err := m.Store.GetUserGroup(ctx, workspaceID, id)
	if err != nil {
		return nil, err
	}
	return append([]domain.ConversationID(nil), value.Channels...), nil
}

func (m Messages) AddUserGroupChannels(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.UserID, id domain.UserGroupID, channels []domain.ConversationID) error {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actor); err != nil {
		return err
	}
	value, err := m.Store.GetUserGroup(ctx, workspaceID, id)
	if err != nil {
		return err
	}
	add, err := normalizeUserGroupChannels(channels)
	if err != nil || len(add) == 0 {
		return domain.ErrInvalidUserGroup
	}
	// A default channel list that names a conversation from another workspace, or
	// none at all, is stored and rendered as though it were real. Every sibling
	// that persists a conversation identifier proves it first.
	for _, channelID := range add {
		conversation, err := m.Store.GetConversation(ctx, channelID)
		if err != nil || conversation.WorkspaceID != workspaceID {
			return store.ErrNotFound
		}
	}
	combined := append(append([]domain.ConversationID(nil), value.Channels...), add...)
	combined, err = normalizeUserGroupChannels(combined)
	if err != nil {
		return err
	}
	snapshot := value
	snapshot.Channels = combined
	snapshot.UpdatedBy = actor
	snapshot.UpdatedAt = time.Now().UTC()
	payload, err := userGroupEventPayload("usergroup.channels_changed", snapshot, events.Strings("channel_ids", conversationIDStrings(combined)))
	if err != nil {
		return err
	}
	event, err := newEvent(workspaceID, actor, payload, snapshot.UpdatedAt)
	if err != nil {
		return err
	}
	return m.Store.SetUserGroupChannels(ctx, workspaceID, id, combined, actor, event)
}

// AdminAddUserGroupTeams assigns a group to workspaces of the organization.
// In this process's single-workspace topology the organization's one
// workspace is the group's own. The assignment used to be validated and then
// discarded, so admin.usergroups.fetch could not report it and
// admin.usergroups.removeTeams had nothing to remove; it is now recorded.
func (m Messages) AdminAddUserGroupTeams(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.UserID, id domain.UserGroupID, teams []domain.WorkspaceID) error {
	return m.changeUserGroupTeams(ctx, workspaceID, actor, id, teams, true)
}

func (m Messages) RemoveUserGroupChannels(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.UserID, id domain.UserGroupID, channels []domain.ConversationID) error {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actor); err != nil {
		return err
	}
	value, err := m.Store.GetUserGroup(ctx, workspaceID, id)
	if err != nil {
		return err
	}
	remove, err := normalizeUserGroupChannels(channels)
	if err != nil || len(remove) == 0 {
		return domain.ErrInvalidUserGroup
	}
	removeSet := make(map[domain.ConversationID]struct{}, len(remove))
	for _, channel := range remove {
		removeSet[channel] = struct{}{}
	}
	remaining := make([]domain.ConversationID, 0, len(value.Channels))
	for _, channel := range value.Channels {
		if _, exists := removeSet[channel]; !exists {
			remaining = append(remaining, channel)
		}
	}
	snapshot := value
	snapshot.Channels = remaining
	snapshot.UpdatedBy = actor
	snapshot.UpdatedAt = time.Now().UTC()
	payload, err := userGroupEventPayload("usergroup.channels_changed", snapshot, events.Strings("channel_ids", conversationIDStrings(remaining)))
	if err != nil {
		return err
	}
	event, err := newEvent(workspaceID, actor, payload, snapshot.UpdatedAt)
	if err != nil {
		return err
	}
	return m.Store.SetUserGroupChannels(ctx, workspaceID, id, remaining, actor, event)
}

func (m Messages) AdminSetWorkspaceName(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.UserID, name string) (domain.Workspace, error) {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actor); err != nil {
		return domain.Workspace{}, err
	}
	name = strings.Join(strings.Fields(strings.TrimSpace(name)), " ")
	if name == "" || len(name) > 255 {
		return domain.Workspace{}, domain.ErrInvalidConversation
	}
	event, err := newEvent(workspaceID, actor, events.NewPayload("workspace.name_changed", events.String("name", name)), time.Now().UTC())
	if err != nil {
		return domain.Workspace{}, err
	}
	return m.Store.SetWorkspaceName(ctx, workspaceID, name, event)
}

func (m Messages) AdminSetWorkspaceDescription(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.UserID, description string) (domain.Workspace, error) {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actor); err != nil {
		return domain.Workspace{}, err
	}
	description = strings.Join(strings.Fields(strings.TrimSpace(description)), " ")
	if len(description) > 255 {
		return domain.Workspace{}, domain.ErrInvalidWorkspace
	}
	event, err := newEvent(workspaceID, actor, events.NewPayload("workspace.description_changed", events.String("description", description)), time.Now().UTC())
	if err != nil {
		return domain.Workspace{}, err
	}
	return m.Store.SetWorkspaceDescription(ctx, workspaceID, description, event)
}

func (m Messages) AdminSetWorkspaceDiscoverability(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.UserID, discoverability domain.WorkspaceDiscoverability) (domain.Workspace, error) {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actor); err != nil {
		return domain.Workspace{}, err
	}
	if !discoverability.Valid() {
		return domain.Workspace{}, domain.ErrInvalidWorkspace
	}
	event, err := newEvent(workspaceID, actor, events.NewPayload("workspace.discoverability_changed", events.String("discoverability", string(discoverability))), time.Now().UTC())
	if err != nil {
		return domain.Workspace{}, err
	}
	return m.Store.SetWorkspaceDiscoverability(ctx, workspaceID, discoverability, event)
}

func (m Messages) AdminSetWorkspaceIcon(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.UserID, iconURL string) (domain.Workspace, error) {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actor); err != nil {
		return domain.Workspace{}, err
	}
	iconURL = strings.TrimSpace(iconURL)
	parsed, err := url.ParseRequestURI(iconURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || len(iconURL) > 2048 {
		return domain.Workspace{}, domain.ErrInvalidWorkspace
	}
	event, err := newEvent(workspaceID, actor, events.NewPayload("workspace.icon_changed", events.String("icon_url", iconURL)), time.Now().UTC())
	if err != nil {
		return domain.Workspace{}, err
	}
	return m.Store.SetWorkspaceIcon(ctx, workspaceID, iconURL, event)
}

func (m Messages) AdminSetWorkspaceDefaultChannels(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.UserID, channels []domain.ConversationID) (domain.Workspace, error) {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actor); err != nil {
		return domain.Workspace{}, err
	}
	channels, err := normalizeWorkspaceDefaultChannels(channels)
	if err != nil {
		return domain.Workspace{}, err
	}
	event, err := newEvent(workspaceID, actor, events.NewPayload("workspace.default_channels_changed", events.Strings("channel_ids", conversationIDStrings(channels))), time.Now().UTC())
	if err != nil {
		return domain.Workspace{}, err
	}
	return m.Store.SetWorkspaceDefaultChannels(ctx, workspaceID, channels, event)
}

func normalizeWorkspaceDefaultChannels(values []domain.ConversationID) ([]domain.ConversationID, error) {
	seen := make(map[domain.ConversationID]struct{}, len(values))
	result := make([]domain.ConversationID, 0, len(values))
	for _, value := range values {
		value = domain.ConversationID(strings.TrimSpace(string(value)))
		if value == "" {
			return nil, domain.ErrInvalidWorkspace
		}
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	if len(result) > 100 {
		return nil, domain.ErrInvalidWorkspace
	}
	sort.Slice(result, func(i, j int) bool { return result[i] < result[j] })
	return result, nil
}

func conversationIDStrings(values []domain.ConversationID) []string {
	result := make([]string, 0, len(values))
	for _, value := range values {
		result = append(result, string(value))
	}
	return result
}

func workspaceIDStrings(values []domain.WorkspaceID) []string {
	result := make([]string, 0, len(values))
	for _, value := range values {
		result = append(result, string(value))
	}
	return result
}

func userIDStrings(values []domain.UserID) []string {
	result := make([]string, 0, len(values))
	for _, value := range values {
		result = append(result, string(value))
	}
	return result
}

func (m Messages) AdminTeamUsers(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.UserID, role domain.WorkspaceRole, request domain.PageRequest) (domain.UserPage, error) {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actor); err != nil {
		return domain.UserPage{}, err
	}
	// Only the two authority roles are listable here, because the two routes
	// that reach this are admin.teams.admins.list and admin.teams.owners.list.
	// The refusal used to be ErrInvalidUserGroup — "user group name, handle,
	// and members are invalid" — which told a caller asking about workspace
	// roles to go and look at user groups.
	if role != domain.WorkspaceRoleAdmin && role != domain.WorkspaceRoleOwner {
		return domain.UserPage{}, domain.ErrInvalidWorkspace
	}
	return m.Store.ListUsersByRole(ctx, workspaceID, role, request)
}

// adminInviteConversationMembers reaches conversations the actor is not in, so
// it requires a workspace administrator instead of ordinary conversation
// membership. Workspace membership alone authorizes neither.
func (m Messages) adminInviteConversationMembers(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversationID domain.ConversationID, users []domain.UserID) (domain.Conversation, error) {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, userID); err != nil {
		return domain.Conversation{}, err
	}
	conversation, err := m.Store.GetConversation(ctx, conversationID)
	if err != nil || conversation.WorkspaceID != workspaceID {
		return domain.Conversation{}, store.ErrNotFound
	}
	if conversation.IsDirectOrGroup() || conversation.Archived {
		return domain.Conversation{}, domain.ErrInvalidConversation
	}
	seen := make(map[domain.UserID]struct{}, len(users))
	normalized := make([]domain.UserID, 0, len(users))
	for _, targetID := range users {
		targetID = domain.UserID(strings.TrimSpace(string(targetID)))
		if targetID == "" {
			return domain.Conversation{}, domain.ErrInvalidConversation
		}
		if _, exists := seen[targetID]; exists {
			continue
		}
		target, lookupErr := m.Store.GetUser(ctx, targetID)
		if lookupErr != nil || target.WorkspaceID != workspaceID || target.Deleted {
			return domain.Conversation{}, store.ErrNotFound
		}
		seen[targetID] = struct{}{}
		normalized = append(normalized, targetID)
	}
	if len(normalized) == 0 {
		return domain.Conversation{}, domain.ErrInvalidConversation
	}
	// An administrator does not get to defeat a barrier: adding a member barriered
	// from anyone already in the channel, or from another member added in the same
	// request, would put the separated groups in one room, which is the contact
	// the barrier exists to stop.
	memberPage, err := m.Store.ListConversationMembers(ctx, conversationID, domain.PageRequest{Limit: barrierReadCeiling})
	if err != nil {
		return domain.Conversation{}, err
	}
	channelMembers := make(map[domain.UserID]struct{}, len(memberPage.Users)+len(normalized))
	for _, member := range memberPage.Users {
		channelMembers[member.ID] = struct{}{}
	}
	for _, targetID := range normalized {
		barriered, err := m.barrieredMembers(ctx, workspaceID, targetID)
		if err != nil {
			return domain.Conversation{}, err
		}
		for id := range barriered {
			if _, here := channelMembers[id]; here {
				return domain.Conversation{}, domain.ErrBarrieredFromMember
			}
		}
		channelMembers[targetID] = struct{}{}
	}
	event, err := newEvent(workspaceID, userID, events.NewPayload("conversation.members_invited", events.String("channel_id", string(conversationID)), events.Strings("user_ids", userIDStrings(normalized))), time.Now().UTC())
	if err != nil {
		return domain.Conversation{}, err
	}
	if err := m.Store.InviteConversationMembers(ctx, conversationID, normalized, event); err != nil {
		// admin.conversations.invite historically treats an already-complete
		// membership set as an idempotent success in our pinned compatibility
		// surface.
		if errors.Is(err, store.ErrAlreadyExists) {
			return conversation, nil
		}
		return domain.Conversation{}, err
	}
	return conversation, nil
}

func (m Messages) LeaveConversation(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversationID domain.ConversationID) error {
	if err := m.requireConversationMembership(ctx, workspaceID, userID, conversationID); err != nil {
		return err
	}
	conversation, err := m.Store.GetConversation(ctx, conversationID)
	if err != nil {
		return err
	}
	if conversation.Archived {
		return domain.ErrConversationArchived
	}
	if conversation.IsDirectOrGroup() {
		event, err := newEvent(workspaceID, userID, events.NewPayload("conversation.direct_closed", events.String("channel_id", string(conversationID))), time.Now().UTC())
		if err != nil {
			return err
		}
		changed, err := m.Store.SetDirectConversationOpen(ctx, workspaceID, userID, conversationID, false, event)
		if err != nil {
			return err
		}
		if !changed {
			return store.ErrAlreadyExists
		}
		return nil
	}
	if !conversation.IsDirectOrGroup() {
		required, err := m.isDefaultConversation(ctx, workspaceID, conversationID)
		if err != nil {
			return err
		}
		if required {
			return domain.ErrCannotLeaveDefault
		}
	}
	event, err := newEvent(workspaceID, userID, events.NewPayload("conversation.member_left", events.String("channel_id", string(conversationID)), events.String("user_id", string(userID))), time.Now().UTC())
	if err != nil {
		return err
	}
	notice, err := conversationNotice(workspaceID, conversationID, userID, domain.MessageSubtypeChannelLeave, domain.ChannelNotice{})
	if err != nil {
		return err
	}
	return m.Store.RemoveConversationMember(ctx, conversationID, userID, event, notice)
}

func (m Messages) isDefaultConversation(ctx context.Context, workspaceID domain.WorkspaceID, conversationID domain.ConversationID) (bool, error) {
	workspace, err := m.Store.GetWorkspace(ctx, workspaceID)
	if err != nil {
		return false, err
	}
	for _, required := range workspace.DefaultChannelIDs {
		if required == conversationID {
			return true, nil
		}
	}
	return false, nil
}

func (m Messages) KickConversationMember(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversationID domain.ConversationID, targetID domain.UserID) error {
	if err := m.requireConversationMembership(ctx, workspaceID, userID, conversationID); err != nil {
		return err
	}
	conversation, err := m.Store.GetConversation(ctx, conversationID)
	if err != nil {
		return err
	}
	// A DM's membership is its identity; nobody is removed from one.
	if conversation.IsDirectOrGroup() {
		return domain.ErrInvalidConversation
	}
	// Removing yourself is leaving, which has its own method and its own
	// rules. Treating it as a kick bypassed the required-channel refusal and
	// posted a kick where Slack would have posted nothing.
	if targetID == userID {
		return domain.ErrCannotKickSelf
	}
	target, err := m.Store.GetUser(ctx, targetID)
	if err != nil || target.WorkspaceID != workspaceID || target.Deleted {
		return domain.ErrUserNotFound
	}
	member, err := m.Store.IsConversationMember(ctx, conversationID, targetID)
	if err != nil {
		return err
	}
	if !member {
		return domain.ErrNotInConversation
	}
	required, err := m.isDefaultConversation(ctx, workspaceID, conversationID)
	if err != nil {
		return err
	}
	if required {
		return domain.ErrCannotKickFromDefault
	}
	event, err := newEvent(workspaceID, userID, events.NewPayload("conversation.member_kicked", events.String("channel_id", string(conversationID)), events.String("user_id", string(targetID))), time.Now().UTC())
	if err != nil {
		return err
	}
	return m.Store.RemoveConversationMember(ctx, conversationID, targetID, event)
}

// MessageAt resolves a message by its public timestamp, which is the
// identifier every Slack permalink, action and API argument names it by. The
// caller must be able to read the conversation; a message that does not exist
// and one in a conversation the caller may not read are the same answer, so
// the lookup cannot be used to probe for either.
func (m Messages) MessageAt(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversation domain.ConversationID, timestamp domain.MessageTimestamp) (domain.Message, error) {
	if err := m.authorizeConversation(ctx, workspaceID, userID, conversation); err != nil {
		return domain.Message{}, err
	}
	createdAt, err := domain.ParseMessageTimestamp(timestamp)
	if err != nil {
		return domain.Message{}, domain.ErrInvalidTimestamp
	}
	message, err := m.Store.GetMessageByCreatedAt(ctx, conversation, createdAt)
	if err != nil || message.WorkspaceID != workspaceID || message.Deleted {
		return domain.Message{}, store.ErrNotFound
	}
	return message, nil
}

// ReadCursor reports where a member has read to in a conversation. MarkRead
// has always been on this seam; the reader was not, so nothing above the
// store could render an unread divider or answer "which message is the first
// unread one" without writing a cursor to find out.
func (m Messages) ReadCursor(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversationID domain.ConversationID) (domain.ReadCursor, error) {
	if err := m.requireConversationMembership(ctx, workspaceID, userID, conversationID); err != nil {
		return domain.ReadCursor{}, err
	}
	cursor, err := m.Store.GetReadCursor(ctx, workspaceID, userID, conversationID)
	if errors.Is(err, store.ErrNotFound) {
		// A member who has never marked anything read has read nothing, which
		// is a cursor at the zero instant rather than a missing record: every
		// caller would otherwise have to translate the same absence.
		return domain.ReadCursor{WorkspaceID: workspaceID, UserID: userID, Conversation: conversationID}, nil
	}
	if err != nil {
		return domain.ReadCursor{}, err
	}
	return cursor, nil
}

// ThreadSummaries reports what each named thread root has accumulated. The
// caller must be able to read the conversation; the summary discloses reply
// counts and participants, which are conversation content.
func (m Messages) ThreadSummaries(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversationID domain.ConversationID, roots []domain.MessageTimestamp) (map[domain.MessageTimestamp]domain.ThreadSummary, error) {
	if err := m.authorizeConversation(ctx, workspaceID, userID, conversationID); err != nil {
		return nil, err
	}
	// A thread summary is reply metadata — a count, the participants and the
	// last reply — which Slack's message object carries as reply_count,
	// reply_users and latest_reply in every channel. It is not an AI summary,
	// so the Slack-AI exclusion does not govern it; applying the exclusion here
	// erased reply counts from both the timeline and conversations.history in
	// any excluded channel.
	summaries, err := m.Store.ThreadSummaries(ctx, conversationID, roots)
	if err != nil || len(summaries) == 0 {
		return summaries, err
	}
	withReplies := make([]domain.MessageTimestamp, 0, len(summaries))
	for root := range summaries {
		withReplies = append(withReplies, root)
	}
	followed, err := m.Store.FollowedThreadRoots(ctx, workspaceID, userID, conversationID, withReplies)
	if err != nil {
		return nil, err
	}
	for root := range followed {
		summary := summaries[root]
		summary.Subscribed = true
		summaries[root] = summary
	}
	return summaries, nil
}

// MessageAnnotations reports the reactions and pin state of messages in one
// conversation the caller can read. Identifiers that name no message of that
// conversation contribute nothing, so a caller cannot learn another channel's
// reactions by naming its messages here.
func (m Messages) MessageAnnotations(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversationID domain.ConversationID, ids []domain.MessageID) (map[domain.MessageID]domain.MessageAnnotation, error) {
	if err := m.authorizeConversation(ctx, workspaceID, userID, conversationID); err != nil {
		return nil, err
	}
	return m.Store.MessageAnnotations(ctx, conversationID, ids)
}

func (m Messages) MarkRead(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversationID domain.ConversationID, timestamp domain.MessageTimestamp) (domain.ReadCursor, error) {
	if err := m.requireConversationMembership(ctx, workspaceID, userID, conversationID); err != nil {
		return domain.ReadCursor{}, err
	}
	if _, err := domain.ParseMessageTimestamp(timestamp); err != nil {
		return domain.ReadCursor{}, domain.ErrInvalidTimestamp
	}
	now := time.Now().UTC()
	cursor := domain.ReadCursor{WorkspaceID: workspaceID, UserID: userID, Conversation: conversationID, LastRead: timestamp, UpdatedAt: now}
	event, err := newEvent(workspaceID, userID, events.NewPayload("conversation.read", events.String("channel_id", string(conversationID)), events.String("user_id", string(userID)), events.String("ts", string(timestamp))), now)
	if err != nil {
		return domain.ReadCursor{}, err
	}
	if err := m.Store.SetReadCursor(ctx, cursor, event); err != nil {
		return domain.ReadCursor{}, err
	}
	return cursor, nil
}

// markAllReadPage is how many conversations one page of the mark-all-read walk
// reads. It matches the largest page the client already asks for elsewhere.
const markAllReadPage = 200

// MarkAllRead is Slack's "mark all messages as read": every conversation the
// member belongs to advances to its newest message, and the count of
// conversations that actually moved is returned.
//
// The read position is the newest message observed now, not "everything
// forever". A message that arrives while this runs stays unread, which is both
// what a member expects and the only answer that does not silently discard
// something they have not seen.
//
// Conversations with nothing unread are skipped rather than rewritten, so the
// journal records the conversations a member actually cleared instead of one
// event per conversation they have ever joined.
func (m Messages) MarkAllRead(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID) (int, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return 0, err
	}
	return m.markReadWhere(ctx, workspaceID, userID, func(domain.ConversationID) bool { return true })
}

// MarkConversationsRead is a sidebar section's "Mark all as read": the named
// conversations advance to their newest message exactly as MarkAllRead moves
// every one, and the count of conversations that moved is returned.
//
// The walk is still MarkAllRead's, over the conversations the member can read,
// so a name the member may not read, or one that does not exist, is passed
// over rather than refused: a section rendered before the member left a
// private channel must not fail for the rows that remain. An empty list marks
// nothing; it never widens to every conversation.
func (m Messages) MarkConversationsRead(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversations []domain.ConversationID) (int, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return 0, err
	}
	if len(conversations) == 0 {
		return 0, nil
	}
	named := make(map[domain.ConversationID]bool, len(conversations))
	for _, conversation := range conversations {
		named[conversation] = true
	}
	return m.markReadWhere(ctx, workspaceID, userID, func(conversation domain.ConversationID) bool { return named[conversation] })
}

// markReadWhere advances the member's unread conversations that include
// accepts. Its caller has authorized the member.
func (m Messages) markReadWhere(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, include func(domain.ConversationID) bool) (int, error) {
	// Every conversation, not the first page of them: "mark all read" that
	// stopped at a page boundary would leave badges up with no way to tell
	// which ones it skipped.
	unread := make([]domain.ConversationID, 0, markAllReadPage)
	request := domain.ConversationListRequest{Limit: markAllReadPage, IncludeClosedDirects: true}
	for {
		page, err := m.Store.ListConversations(ctx, workspaceID, userID, request)
		if err != nil {
			return 0, err
		}
		for _, conversation := range page.Conversations {
			if conversation.UnreadCount > 0 && include(conversation.ID) {
				unread = append(unread, conversation.ID)
			}
		}
		if page.NextCursor == "" || page.NextCursor == request.Cursor {
			// A cursor that does not advance ends the walk. The alternative is
			// a loop whose termination depends on a value the store chose,
			// which is a hang rather than an error and would be reached first
			// by the workspace with the most conversations.
			break
		}
		request.Cursor = page.NextCursor
	}
	if len(unread) == 0 {
		return 0, nil
	}
	latest, err := m.Store.LatestMessageTimestamps(ctx, workspaceID, unread)
	if err != nil {
		return 0, err
	}
	now := time.Now().UTC()
	cursors := make([]store.ReadCursorUpdate, 0, len(unread))
	for _, conversation := range unread {
		timestamp, ok := latest[conversation]
		if !ok {
			// Unread without a message means the count and the messages
			// disagree; skipping is the only safe reading, and inventing a
			// cursor would be worse than leaving the badge up.
			continue
		}
		event, err := newEvent(workspaceID, userID, events.NewPayload("conversation.read",
			events.String("channel_id", string(conversation)), events.String("user_id", string(userID)), events.String("ts", string(timestamp))), now)
		if err != nil {
			return 0, err
		}
		cursors = append(cursors, store.ReadCursorUpdate{
			Cursor: domain.ReadCursor{WorkspaceID: workspaceID, UserID: userID, Conversation: conversation, LastRead: timestamp, UpdatedAt: now},
			Event:  event,
		})
	}
	if len(cursors) == 0 {
		return 0, nil
	}
	if err := m.Store.SetReadCursors(ctx, cursors); err != nil {
		return 0, err
	}
	return len(cursors), nil
}

// RecordActivity is the heartbeat behind automatic presence. It is
// authorization-checked like any other write, and it deliberately reports
// nothing: a client sends it and moves on.
func (m Messages) RecordActivity(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID) error {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return err
	}
	return m.Store.TouchUserActivity(ctx, workspaceID, userID, time.Now().UTC())
}

// FollowedThreads is Slack's Threads view. Authorization is the workspace, and
// the store answers only threads in conversations the member follows — a follow
// can only be created by a member of the conversation, so a follow is itself
// the membership proof.
func (m Messages) FollowedThreads(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, request domain.PageRequest) (domain.FollowedThreadPage, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return domain.FollowedThreadPage{}, err
	}
	return m.Store.ListFollowedThreads(ctx, workspaceID, userID, request)
}

func (m Messages) WorkspaceNotificationPreferences(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID) (domain.WorkspaceNotificationPreferences, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return domain.WorkspaceNotificationPreferences{}, err
	}
	return m.Store.GetWorkspaceNotificationPreferences(ctx, workspaceID, userID)
}

// SetNotificationSchedule writes the window a member allows notifications in.
// It is a call of its own rather than four more arguments on the preferences
// setter, because it is a separate form answering a separate question, and
// because a setter that took everything would let either form silently undo the
// other.
func (m Messages) SetNotificationSchedule(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, schedule domain.NotificationSchedule) (domain.WorkspaceNotificationPreferences, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return domain.WorkspaceNotificationPreferences{}, err
	}
	if !schedule.Valid() {
		return domain.WorkspaceNotificationPreferences{}, store.InvalidArgument("notification schedule is invalid")
	}
	preferences, err := m.Store.GetWorkspaceNotificationPreferences(ctx, workspaceID, userID)
	if err != nil {
		return domain.WorkspaceNotificationPreferences{}, err
	}
	preferences.Schedule = schedule
	now := time.Now().UTC()
	event, err := newEvent(workspaceID, userID, events.NewPayload(
		"notification.preferences_changed",
		events.String("user_id", string(userID)),
	), now)
	if err != nil {
		return domain.WorkspaceNotificationPreferences{}, err
	}
	if err := m.Store.SetWorkspaceNotificationPreferences(ctx, preferences, event); err != nil {
		return domain.WorkspaceNotificationPreferences{}, err
	}
	return preferences, nil
}

func (m Messages) SetWorkspaceNotificationPreferences(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, level domain.NotificationLevel, keywords []string, activityChannels, activityReminders, browserNotifications bool) (domain.WorkspaceNotificationPreferences, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return domain.WorkspaceNotificationPreferences{}, err
	}
	// The schedule is carried forward rather than defaulted. This call builds a
	// whole record from its arguments, and the schedule is not one of them, so
	// saving the notification form would otherwise silently switch off a window
	// the member set on a different form — the same whole-record hazard the
	// assistant thread state was designed around.
	current, err := m.Store.GetWorkspaceNotificationPreferences(ctx, workspaceID, userID)
	if err != nil {
		return domain.WorkspaceNotificationPreferences{}, err
	}
	preferences := domain.WorkspaceNotificationPreferences{
		WorkspaceID: workspaceID, UserID: userID, Level: level,
		Keywords:         domain.NormalizeNotificationKeywords(keywords),
		ActivityChannels: activityChannels, ActivityReminders: activityReminders,
		BrowserNotifications: browserNotifications,
		Schedule:             current.Schedule,
	}
	if !preferences.Valid() {
		return domain.WorkspaceNotificationPreferences{}, store.InvalidArgument("workspace notification preferences are invalid")
	}
	now := time.Now().UTC()
	event, eventErr := newEvent(workspaceID, userID, events.NewPayload(
		"notification.preferences_changed",
		events.String("user_id", string(userID)),
	), now)
	if eventErr != nil {
		return domain.WorkspaceNotificationPreferences{}, eventErr
	}
	if err := m.Store.SetWorkspaceNotificationPreferences(ctx, preferences, event); err != nil {
		return domain.WorkspaceNotificationPreferences{}, err
	}
	return preferences, nil
}

// SetNotificationVIP marks or unmarks another member as one of the caller's
// VIPs — someone whose channel messages always reach them, even in a channel
// they have muted. The target must be a real member of the workspace; marking
// yourself, or someone who is not here, is refused as a missing person is, so
// it cannot be used to probe who exists.
func (m Messages) SetNotificationVIP(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, target domain.UserID, add bool) error {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return err
	}
	if target == "" || target == userID {
		return store.InvalidArgument("a VIP must be another member")
	}
	person, err := m.Store.GetUser(ctx, target)
	if err != nil || person.WorkspaceID != workspaceID || person.Deleted {
		return store.ErrNotFound
	}
	event, err := newEvent(workspaceID, userID, events.NewPayload(
		"notification.vip_changed",
		events.String("user_id", string(userID)),
		events.String("target_id", string(target)),
	), time.Now().UTC())
	if err != nil {
		return err
	}
	return m.Store.SetNotificationVIP(ctx, workspaceID, userID, target, add, event)
}

func (m Messages) ConversationNotificationPreferences(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversationID domain.ConversationID) (domain.ConversationNotificationPreferences, error) {
	if err := m.requireConversationMembership(ctx, workspaceID, userID, conversationID); err != nil {
		return domain.ConversationNotificationPreferences{}, err
	}
	return m.Store.GetConversationNotificationPreferences(ctx, workspaceID, userID, conversationID)
}

func (m Messages) SetConversationNotificationPreferences(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversationID domain.ConversationID, level domain.NotificationLevel, followEveryThread bool) (domain.ConversationNotificationPreferences, error) {
	if err := m.requireConversationMembership(ctx, workspaceID, userID, conversationID); err != nil {
		return domain.ConversationNotificationPreferences{}, err
	}
	preferences := domain.ConversationNotificationPreferences{
		WorkspaceID: workspaceID, UserID: userID, Conversation: conversationID,
		Level: level, FollowEveryThread: followEveryThread,
	}
	if !preferences.Valid() {
		return domain.ConversationNotificationPreferences{}, store.InvalidArgument("conversation notification preferences are invalid")
	}
	now := time.Now().UTC()
	event, err := newEvent(workspaceID, userID, events.NewPayload(
		"conversation.notification_preferences_changed",
		events.String("channel_id", string(conversationID)),
		events.String("user_id", string(userID)),
	), now)
	if err != nil {
		return domain.ConversationNotificationPreferences{}, err
	}
	if err := m.Store.SetConversationNotificationPreferences(ctx, preferences, event); err != nil {
		return domain.ConversationNotificationPreferences{}, err
	}
	return preferences, nil
}

func (m Messages) ThreadFollowed(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversationID domain.ConversationID, root domain.MessageTimestamp) (bool, error) {
	if err := m.requireConversationMembership(ctx, workspaceID, userID, conversationID); err != nil {
		return false, err
	}
	if err := m.requireThreadRoot(ctx, workspaceID, conversationID, root); err != nil {
		return false, err
	}
	return m.Store.IsThreadFollowed(ctx, workspaceID, userID, conversationID, root)
}

func (m Messages) requireThreadRoot(ctx context.Context, workspaceID domain.WorkspaceID, conversationID domain.ConversationID, root domain.MessageTimestamp) error {
	createdAt, err := domain.ParseMessageTimestamp(root)
	if err != nil {
		return domain.ErrInvalidTimestamp
	}
	message, err := m.Store.GetMessageByCreatedAt(ctx, conversationID, createdAt)
	if err != nil {
		return err
	}
	if message.WorkspaceID != workspaceID || message.Deleted || message.ThreadTimestamp != "" {
		return store.ErrNotFound
	}
	return nil
}

func (m Messages) SetThreadFollowed(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversationID domain.ConversationID, root domain.MessageTimestamp, followed bool) error {
	if err := m.requireConversationMembership(ctx, workspaceID, userID, conversationID); err != nil {
		return err
	}
	if err := m.requireThreadRoot(ctx, workspaceID, conversationID, root); err != nil {
		return err
	}
	now := time.Now().UTC()
	event, err := newEvent(workspaceID, userID, events.NewPayload(
		"thread.follow_changed",
		events.String("channel_id", string(conversationID)),
		events.String("user_id", string(userID)),
		events.String("thread_ts", string(root)),
	), now)
	if err != nil {
		return err
	}
	return m.Store.SetThreadFollowed(ctx, workspaceID, userID, conversationID, root, followed, event)
}

func (m Messages) AddReaction(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversationID domain.ConversationID, timestamp domain.MessageTimestamp, name string) error {
	reaction, err := m.reactionFor(ctx, workspaceID, userID, conversationID, timestamp, name)
	if err != nil {
		return err
	}
	if _, _, standard := slackemoji.ParseReactionName(reaction.Name); !standard {
		custom, listErr := m.Store.ListEmojis(ctx, workspaceID)
		if listErr != nil {
			return listErr
		}
		found := false
		for _, value := range custom {
			if normalizeEmojiName(value.Name) == reaction.Name {
				found = true
				break
			}
		}
		if !found {
			return domain.ErrInvalidReaction
		}
	}
	now := time.Now().UTC()
	reaction.CreatedAt = now
	event, err := newEvent(workspaceID, userID, reactionPayload("reaction.added", reaction, userID, conversationID, timestamp), now)
	if err != nil {
		return err
	}
	return m.Store.AddReaction(ctx, reaction, event)
}

func (m Messages) RemoveReaction(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversationID domain.ConversationID, timestamp domain.MessageTimestamp, name string) error {
	reaction, err := m.reactionFor(ctx, workspaceID, userID, conversationID, timestamp, name)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	event, err := newEvent(workspaceID, userID, reactionPayload("reaction.removed", reaction, userID, conversationID, timestamp), now)
	if err != nil {
		return err
	}
	return m.Store.RemoveReaction(ctx, reaction, event)
}

func (m Messages) Reactions(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversationID domain.ConversationID, timestamp domain.MessageTimestamp, request domain.PageRequest) ([]domain.Reaction, domain.Cursor, bool, error) {
	message, err := m.messageForTimestamp(ctx, workspaceID, userID, conversationID, timestamp)
	if err != nil {
		return nil, "", false, err
	}
	return m.Store.ListReactions(ctx, message.ID, request)
}

func (m Messages) UserReactions(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, request domain.PageRequest) (domain.UserReactionPage, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return domain.UserReactionPage{}, err
	}
	return m.Store.ListUserReactions(ctx, workspaceID, userID, request)
}

// recentReactionLimit bounds how many recent reactions one read returns.
const recentReactionLimit = 50

// RecentReactions is the emoji the member reacted with most recently, newest
// first: the reactions Slack offers them in one click, wherever they use
// Slack.
func (m Messages) RecentReactions(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, limit int) ([]string, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > recentReactionLimit {
		return nil, store.InvalidArgument("recent reaction limit must be between 1 and 50")
	}
	return m.Store.RecentReactionNames(ctx, workspaceID, userID, limit)
}

func reactionPayload(topic string, reaction domain.Reaction, userID domain.UserID, conversationID domain.ConversationID, timestamp domain.MessageTimestamp) events.Payload {
	return events.NewPayload(topic,
		events.String("message_id", string(reaction.Message)),
		events.String("channel_id", string(conversationID)),
		events.String("ts", string(timestamp)),
		events.String("reaction", reaction.Name),
		events.String("user_id", string(userID)),
	)
}

func (m Messages) reactionFor(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversationID domain.ConversationID, timestamp domain.MessageTimestamp, name string) (domain.Reaction, error) {
	message, err := m.messageForTimestamp(ctx, workspaceID, userID, conversationID, timestamp)
	if err != nil {
		return domain.Reaction{}, err
	}
	name = normalizeEmojiName(name)
	if _, _, standard := slackemoji.ParseReactionName(name); standard {
		return domain.Reaction{Message: message.ID, Name: name, UserID: userID}, nil
	}
	if !validEmojiName(name) {
		return domain.Reaction{}, domain.ErrInvalidReaction
	}
	return domain.Reaction{Message: message.ID, Name: name, UserID: userID}, nil
}

func (m Messages) AddPin(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversationID domain.ConversationID, timestamp domain.MessageTimestamp) error {
	message, err := m.messageForTimestamp(ctx, workspaceID, userID, conversationID, timestamp)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	event, err := newEvent(workspaceID, userID, messageItemPayload("pin.added", message.ID, conversationID, userID, timestamp), now)
	if err != nil {
		return err
	}
	return m.Store.AddPin(ctx, domain.Pin{Message: message.ID, UserID: userID, CreatedAt: now}, event)
}

func (m Messages) RemovePin(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversationID domain.ConversationID, timestamp domain.MessageTimestamp) error {
	message, err := m.messageForTimestamp(ctx, workspaceID, userID, conversationID, timestamp)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	event, err := newEvent(workspaceID, userID, messageItemPayload("pin.removed", message.ID, conversationID, userID, timestamp), now)
	if err != nil {
		return err
	}
	return m.Store.RemovePin(ctx, domain.Pin{Message: message.ID, UserID: userID}, event)
}

func messageItemPayload(topic string, messageID domain.MessageID, conversationID domain.ConversationID, userID domain.UserID, timestamp domain.MessageTimestamp) events.Payload {
	return events.NewPayload(topic,
		events.String("message_id", string(messageID)),
		events.String("channel_id", string(conversationID)),
		events.String("ts", string(timestamp)),
		events.String("user_id", string(userID)),
	)
}

func (m Messages) Pins(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversationID domain.ConversationID, request domain.PageRequest) ([]domain.Pin, domain.Cursor, bool, error) {
	if err := m.authorizeConversation(ctx, workspaceID, userID, conversationID); err != nil {
		return nil, "", false, err
	}
	return m.Store.ListPins(ctx, conversationID, request)
}

// AddStar stars a message, or - with no timestamp - the channel itself, as
// stars.add does when it is given only a channel.
func (m Messages) AddStar(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversationID domain.ConversationID, timestamp domain.MessageTimestamp) error {
	star, err := m.starTarget(ctx, workspaceID, userID, conversationID, timestamp)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	star.CreatedAt = now
	event, err := newEvent(workspaceID, userID, messageItemPayload("star.added", star.Message.ID, conversationID, userID, timestamp), now)
	if err != nil {
		return err
	}
	return m.Store.AddStar(ctx, star, event)
}

// RemoveStar unstars a message or a channel. Removing a star that is not
// there is Slack's not_starred; it used to be reported as the message itself
// not being found.
func (m Messages) RemoveStar(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversationID domain.ConversationID, timestamp domain.MessageTimestamp) error {
	star, err := m.starTarget(ctx, workspaceID, userID, conversationID, timestamp)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	event, err := newEvent(workspaceID, userID, messageItemPayload("star.removed", star.Message.ID, conversationID, userID, timestamp), now)
	if err != nil {
		return err
	}
	if err := m.Store.RemoveStar(ctx, star, event); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return domain.ErrNotStarred
		}
		return err
	}
	return nil
}

func (m Messages) starTarget(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversationID domain.ConversationID, timestamp domain.MessageTimestamp) (domain.Star, error) {
	if timestamp == "" {
		if err := m.authorizeConversation(ctx, workspaceID, userID, conversationID); err != nil {
			return domain.Star{}, err
		}
		return domain.Star{Conversation: conversationID, UserID: userID}, nil
	}
	message, err := m.messageForTimestamp(ctx, workspaceID, userID, conversationID, timestamp)
	if err != nil {
		return domain.Star{}, err
	}
	return domain.Star{Message: message, Conversation: conversationID, UserID: userID}, nil
}

func (m Messages) Stars(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, request domain.PageRequest) (domain.StarPage, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return domain.StarPage{}, err
	}
	return m.Store.ListStars(ctx, workspaceID, userID, request)
}

func (m Messages) AddBookmark(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversationID domain.ConversationID, title string, bookmarkType domain.BookmarkType, link, emoji, entityID, accessLevel, parentID string) (domain.Bookmark, error) {
	if err := m.authorizeConversation(ctx, workspaceID, userID, conversationID); err != nil {
		return domain.Bookmark{}, err
	}
	title = strings.TrimSpace(title)
	bookmarkType = domain.BookmarkType(strings.TrimSpace(string(bookmarkType)))
	link = strings.TrimSpace(link)
	accessLevel = strings.TrimSpace(accessLevel)
	if title == "" || len(title) > 255 || !bookmarkType.Valid() || link == "" || accessLevel != "" && accessLevel != "read" && accessLevel != "write" {
		return domain.Bookmark{}, domain.ErrInvalidBookmark
	}
	id, err := domain.NewBookmarkID()
	if err != nil {
		return domain.Bookmark{}, err
	}
	now := time.Now().UTC()
	bookmark := domain.Bookmark{ID: id, WorkspaceID: workspaceID, Conversation: conversationID, Title: title, Type: bookmarkType, Link: link, Emoji: strings.TrimSpace(emoji), EntityID: strings.TrimSpace(entityID), AccessLevel: accessLevel, ParentID: domain.BookmarkID(strings.TrimSpace(parentID)), CreatedAt: now, UpdatedAt: now, UpdatedBy: userID}
	event, err := newEvent(workspaceID, userID, bookmarkPayload("bookmark.created", id, conversationID), now)
	if err != nil {
		return domain.Bookmark{}, err
	}
	if err := m.Store.CreateBookmark(ctx, bookmark, event); err != nil {
		return domain.Bookmark{}, err
	}
	return bookmark, nil
}

func (m Messages) EditBookmark(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversationID domain.ConversationID, id domain.BookmarkID, update domain.BookmarkUpdate) (domain.Bookmark, error) {
	if err := m.authorizeConversation(ctx, workspaceID, userID, conversationID); err != nil {
		return domain.Bookmark{}, err
	}
	bookmark, err := m.Store.GetBookmark(ctx, workspaceID, conversationID, id)
	if err != nil {
		return domain.Bookmark{}, err
	}
	if update.SetTitle {
		bookmark.Title = strings.TrimSpace(update.Title)
	}
	if update.SetLink {
		bookmark.Link = strings.TrimSpace(update.Link)
	}
	if update.SetEmoji {
		bookmark.Emoji = strings.TrimSpace(update.Emoji)
	}
	if bookmark.Title == "" || len(bookmark.Title) > 255 || !bookmark.Type.Valid() || bookmark.Link == "" {
		return domain.Bookmark{}, domain.ErrInvalidBookmark
	}
	bookmark.UpdatedAt = time.Now().UTC()
	bookmark.UpdatedBy = userID
	event, err := newEvent(workspaceID, userID, bookmarkPayload("bookmark.updated", id, conversationID), bookmark.UpdatedAt)
	if err != nil {
		return domain.Bookmark{}, err
	}
	return m.Store.UpdateBookmark(ctx, bookmark, event)
}

func (m Messages) Bookmarks(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversationID domain.ConversationID) ([]domain.Bookmark, error) {
	if err := m.authorizeConversation(ctx, workspaceID, userID, conversationID); err != nil {
		return nil, err
	}
	return m.Store.ListBookmarks(ctx, workspaceID, conversationID)
}

func (m Messages) RemoveBookmark(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversationID domain.ConversationID, id domain.BookmarkID) error {
	if err := m.authorizeConversation(ctx, workspaceID, userID, conversationID); err != nil {
		return err
	}
	now := time.Now().UTC()
	event, err := newEvent(workspaceID, userID, bookmarkPayload("bookmark.removed", id, conversationID), now)
	if err != nil {
		return err
	}
	return m.Store.DeleteBookmark(ctx, workspaceID, conversationID, id, event)
}

func bookmarkPayload(topic string, id domain.BookmarkID, conversationID domain.ConversationID) events.Payload {
	return events.NewPayload(topic, events.String("bookmark_id", string(id)), events.String("channel_id", string(conversationID)))
}

func (m Messages) AddReminder(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, targetID domain.UserID, text string, schedule domain.ReminderSchedule) (domain.Reminder, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return domain.Reminder{}, err
	}
	if targetID == "" {
		targetID = userID
	}
	target, err := m.Store.GetUser(ctx, targetID)
	if err != nil || target.WorkspaceID != workspaceID || target.Deleted {
		return domain.Reminder{}, store.ErrNotFound
	}
	if _, err := m.Store.GetWorkspaceMembership(ctx, workspaceID, targetID); err != nil {
		return domain.Reminder{}, store.ErrNotFound
	}
	text = strings.TrimSpace(text)
	if text == "" || len(text) > 3000 || schedule.Due.IsZero() || !schedule.Recurrence.Valid() {
		return domain.Reminder{}, domain.ErrInvalidReminder
	}
	timeZone := strings.TrimSpace(schedule.TimeZone)
	if timeZone == "" {
		timeZone = "UTC"
	}
	location, err := time.LoadLocation(timeZone)
	if err != nil {
		return domain.Reminder{}, domain.ErrInvalidReminder
	}
	// Weekdays belong to a weekly recurrence alone. The first occurrence is
	// the requested time when it falls on one of them, else the next of them
	// at that time of day.
	weekdays := domain.NormalizeReminderWeekdays(schedule.Weekdays)
	if len(weekdays) > 0 && (schedule.Recurrence != domain.ReminderWeekly || !domain.ValidReminderWeekdays(weekdays)) {
		return domain.Reminder{}, domain.ErrInvalidReminder
	}
	due := schedule.Due.UTC()
	anchor, ok := domain.ReminderSeriesAnchor(schedule.Recurrence, nil, schedule.Anchor.UTC(), due, location)
	if !ok {
		return domain.Reminder{}, domain.ErrInvalidReminder
	}
	if len(weekdays) > 0 {
		local := due.In(location)
		if !slices.Contains(weekdays, local.Weekday()) {
			local = domain.AdvanceReminder(domain.ReminderWeekly, weekdays, local, local, location)
			if local.IsZero() {
				return domain.Reminder{}, domain.ErrInvalidReminder
			}
		}
		// The named weekdays position the series, so its first occurrence
		// is its anchor.
		due, anchor = local.UTC(), local.UTC()
	}
	id, err := domain.NewReminderID()
	if err != nil {
		return domain.Reminder{}, err
	}
	reminder := domain.Reminder{WorkspaceID: workspaceID, ID: id, Creator: userID, User: targetID, Text: text, Time: due,
		Recurring: schedule.Recurrence != domain.ReminderOnce, Recurrence: schedule.Recurrence, TimeZone: timeZone, RecurrenceAnchor: anchor, Weekdays: weekdays}
	event, err := newEvent(workspaceID, userID, events.NewPayload("reminder.created", events.String("reminder_id", string(id)), events.String("user_id", string(targetID))), time.Now().UTC())
	if err != nil {
		return domain.Reminder{}, err
	}
	if err := m.Store.CreateReminder(ctx, reminder, event); err != nil {
		return domain.Reminder{}, err
	}
	return reminder, nil
}

func (m Messages) ReminderInfo(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, reminderID domain.ReminderID) (domain.Reminder, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return domain.Reminder{}, err
	}
	return m.Store.GetReminder(ctx, workspaceID, userID, reminderID)
}

func (m Messages) Reminders(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, request domain.PageRequest) (domain.ReminderPage, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return domain.ReminderPage{}, err
	}
	return m.Store.ListReminders(ctx, workspaceID, userID, request)
}

func (m Messages) CompleteReminder(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, reminderID domain.ReminderID) error {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return err
	}
	// Slack distinguishes three refusals the user-scoped store call alone
	// collapses into one not_found: a reminder that belongs to another member
	// (cannot_complete_others) and a recurring reminder (cannot_complete_recurring)
	// are both told apart from a reminder that does not exist. The reminder is
	// resolved workspace-scoped so ownership can be judged rather than hidden.
	reminder, err := m.Store.ReminderInWorkspace(ctx, workspaceID, reminderID)
	if err != nil {
		return err
	}
	// A reminder the caller neither set nor receives is not_found, as
	// reminders.info and reminders.delete answer; cannot_complete_others is
	// for one the caller set for someone else. It used to answer
	// cannot_complete_others for anybody's reminder, confirming that an ID
	// existed to a member who could not otherwise see it.
	if reminder.User != userID && reminder.Creator != userID {
		return store.ErrNotFound
	}
	if reminder.User != userID {
		return domain.ErrReminderOwnedByOther
	}
	if reminder.Recurring {
		return domain.ErrReminderRecurring
	}
	event, err := newEvent(workspaceID, userID, events.NewPayload("reminder.completed", events.String("reminder_id", string(reminderID)), events.String("user_id", string(userID))), time.Now().UTC())
	if err != nil {
		return err
	}
	return m.Store.CompleteReminder(ctx, workspaceID, userID, reminderID, time.Now().UTC(), event)
}

func (m Messages) DeleteReminder(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, reminderID domain.ReminderID) error {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return err
	}
	event, err := newEvent(workspaceID, userID, events.NewPayload("reminder.deleted", events.String("reminder_id", string(reminderID)), events.String("user_id", string(userID))), time.Now().UTC())
	if err != nil {
		return err
	}
	return m.Store.DeleteReminder(ctx, workspaceID, userID, reminderID, event)
}

func (m Messages) Activity(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, query domain.ActivityQuery) (domain.ActivityPage, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return domain.ActivityPage{}, err
	}
	if !query.Valid() {
		return domain.ActivityPage{}, store.InvalidArgument("activity filter is invalid")
	}
	return m.Store.ListActivity(ctx, workspaceID, userID, query)
}

func (m Messages) MutateActivity(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, ids []domain.ActivityID, mutation domain.ActivityMutation) error {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return err
	}
	return m.Store.MutateActivity(ctx, workspaceID, userID, ids, mutation, time.Now().UTC())
}

func (m Messages) ActivityPreferences(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID) (domain.ActivityPreferences, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return domain.ActivityPreferences{}, err
	}
	return m.Store.GetActivityPreferences(ctx, workspaceID, userID)
}

func (m Messages) SetActivityPreferences(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, layout domain.ActivityLayout) (domain.ActivityPreferences, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return domain.ActivityPreferences{}, err
	}
	preferences := domain.ActivityPreferences{WorkspaceID: workspaceID, UserID: userID, Layout: layout}
	if err := m.Store.SetActivityPreferences(ctx, preferences); err != nil {
		return domain.ActivityPreferences{}, err
	}
	return preferences, nil
}

// CreateActivitySavedView records one of a member's named Activity filters. Any
// workspace member may keep their own; the kinds are deduplicated so a view
// asks the store for each kind once.
func (m Messages) CreateActivitySavedView(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, name string, kinds []domain.ActivityKind) (domain.ActivitySavedView, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return domain.ActivitySavedView{}, err
	}
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > domain.ActivitySavedViewNameLimit || len(kinds) == 0 {
		return domain.ActivitySavedView{}, domain.ErrInvalidActivitySavedView
	}
	seen := map[domain.ActivityKind]bool{}
	deduped := make([]domain.ActivityKind, 0, len(kinds))
	for _, kind := range kinds {
		if !kind.Valid() {
			return domain.ActivitySavedView{}, domain.ErrInvalidActivitySavedView
		}
		if !seen[kind] {
			seen[kind] = true
			deduped = append(deduped, kind)
		}
	}
	identifier, err := domain.PublicID("temp:ASV:")
	if err != nil {
		return domain.ActivitySavedView{}, err
	}
	view := domain.ActivitySavedView{
		ID: domain.ActivitySavedViewID(identifier), WorkspaceID: workspaceID, UserID: userID,
		Name: name, Kinds: deduped, CreatedAt: time.Now().UTC(),
	}
	if err := m.Store.CreateActivitySavedView(ctx, view); err != nil {
		return domain.ActivitySavedView{}, err
	}
	return view, nil
}

// DeleteActivitySavedView removes one of the member's saved views. Another
// member's id answers as a missing one, so it cannot probe someone else's views.
func (m Messages) DeleteActivitySavedView(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, id domain.ActivitySavedViewID) error {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return err
	}
	return m.Store.DeleteActivitySavedView(ctx, workspaceID, userID, id)
}

// SidebarSections returns the member's own custom sidebar sections, in order,
// each carrying its assigned channels.
func (m Messages) SidebarSections(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID) ([]domain.SidebarSection, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return nil, err
	}
	return m.Store.SidebarSections(ctx, workspaceID, userID)
}

// CreateSidebarSection adds a new, empty section at the end of the member's
// list, up to a bound so the sidebar stays a sidebar.
func (m Messages) CreateSidebarSection(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, name string) (domain.SidebarSection, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return domain.SidebarSection{}, err
	}
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > domain.SidebarSectionNameLimit {
		return domain.SidebarSection{}, domain.ErrInvalidSidebarSection
	}
	existing, err := m.Store.SidebarSections(ctx, workspaceID, userID)
	if err != nil {
		return domain.SidebarSection{}, err
	}
	if len(existing) >= domain.SidebarSectionLimit {
		return domain.SidebarSection{}, domain.ErrInvalidSidebarSection
	}
	identifier, err := domain.PublicID("temp:SBS:")
	if err != nil {
		return domain.SidebarSection{}, err
	}
	section := domain.SidebarSection{
		ID: domain.SidebarSectionID(identifier), WorkspaceID: workspaceID, UserID: userID,
		Name: name, CreatedAt: time.Now().UTC(),
	}
	if err := m.Store.CreateSidebarSection(ctx, section); err != nil {
		return domain.SidebarSection{}, err
	}
	return section, nil
}

// RenameSidebarSection changes a section's name.
func (m Messages) RenameSidebarSection(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, id domain.SidebarSectionID, name string) error {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return err
	}
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > domain.SidebarSectionNameLimit {
		return domain.ErrInvalidSidebarSection
	}
	return m.Store.RenameSidebarSection(ctx, workspaceID, userID, id, name)
}

// SetSidebarSectionCollapsed records whether a section is shown collapsed.
func (m Messages) SetSidebarSectionCollapsed(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, id domain.SidebarSectionID, collapsed bool) error {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return err
	}
	return m.Store.SetSidebarSectionCollapsed(ctx, workspaceID, userID, id, collapsed)
}

// SetSidebarSectionNotificationLevel sets the level a section's channels notify
// at when they carry no override of their own.
func (m Messages) SetSidebarSectionNotificationLevel(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, id domain.SidebarSectionID, level domain.NotificationLevel) error {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return err
	}
	if !level.ValidConversationOverride() {
		return domain.ErrInvalidSidebarSection
	}
	return m.Store.SetSidebarSectionNotificationLevel(ctx, workspaceID, userID, id, level)
}

// DeleteSidebarSection removes a section; its channels fall back to the default
// group.
func (m Messages) DeleteSidebarSection(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, id domain.SidebarSectionID) error {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return err
	}
	return m.Store.DeleteSidebarSection(ctx, workspaceID, userID, id)
}

// ReorderSidebarSections sets the order of the member's sections; it must name
// each of theirs exactly once.
func (m Messages) ReorderSidebarSections(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, order []domain.SidebarSectionID) error {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return err
	}
	return m.Store.ReorderSidebarSections(ctx, workspaceID, userID, order)
}

// AssignConversationToSidebarSection moves a channel into a section (after an
// anchor channel, or at the end), or out of every section when the section id
// is empty.
func (m Messages) AssignConversationToSidebarSection(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversationID domain.ConversationID, sectionID domain.SidebarSectionID, after domain.ConversationID) error {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return err
	}
	if conversationID == "" {
		return domain.ErrInvalidSidebarSection
	}
	return m.Store.AssignConversationToSidebarSection(ctx, workspaceID, userID, conversationID, sectionID, after)
}

func (m Messages) ScheduleMessage(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, channel domain.ConversationID, text string, postAt time.Time) (domain.ScheduledMessage, error) {
	return m.ScheduleMessageWithBlocksAndAttachments(ctx, workspaceID, userID, channel, text, "", "", postAt)
}

func (m Messages) ScheduledMessages(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, channel domain.ConversationID, request domain.PageRequest) (domain.ScheduledMessagePage, error) {
	return m.ScheduledMessagesForCredential(ctx, workspaceID, userID, domain.ScheduledMessageQuery{
		CredentialHash: domain.InternalScheduledCredential(workspaceID, userID),
		Channel:        channel,
		Page:           request,
	})
}

func (m Messages) ScheduledMessagesForCredential(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, query domain.ScheduledMessageQuery) (domain.ScheduledMessagePage, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return domain.ScheduledMessagePage{}, err
	}
	if query.CredentialHash == "" || (!query.Oldest.IsZero() && !query.Latest.IsZero() && !query.Oldest.Before(query.Latest)) {
		return domain.ScheduledMessagePage{}, store.InvalidArgument("scheduled-message token and time range are invalid")
	}
	if query.Channel != "" {
		if err := m.authorizeConversation(ctx, workspaceID, userID, query.Channel); err != nil {
			return domain.ScheduledMessagePage{}, err
		}
	}
	return m.Store.ListScheduledMessagesForCredential(ctx, workspaceID, query)
}

func (m Messages) ScheduledMessageHistory(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, includeDelivered bool, request domain.PageRequest) (domain.ScheduledMessagePage, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return domain.ScheduledMessagePage{}, err
	}
	return m.Store.ListScheduledMessageHistory(ctx, workspaceID, domain.InternalScheduledCredential(workspaceID, userID), includeDelivered, request)
}

func (m Messages) UpdateScheduledMessage(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, id domain.ScheduledMessageID, channel domain.ConversationID, text string, postAt time.Time) (domain.ScheduledMessage, error) {
	if id == "" || channel == "" {
		return domain.ScheduledMessage{}, store.InvalidArgument("scheduled-message id and channel are required")
	}
	if err := m.requireConversationMembership(ctx, workspaceID, userID, channel); err != nil {
		return domain.ScheduledMessage{}, err
	}
	text = strings.TrimSpace(text)
	if messageTextTooLong(text) || postAt.IsZero() {
		return domain.ScheduledMessage{}, domain.ErrInvalidMessage
	}
	now := time.Now().UTC()
	postAt = time.Unix(postAt.UTC().Unix(), 0).UTC()
	if !postAt.After(now) {
		return domain.ScheduledMessage{}, domain.ErrScheduledTimeInPast
	}
	if postAt.After(now.Add(120 * 24 * time.Hour)) {
		return domain.ScheduledMessage{}, domain.ErrScheduledTimeTooFar
	}
	event, err := newEvent(workspaceID, userID, events.NewPayload(
		"message.schedule_updated",
		events.String("scheduled_message_id", string(id)),
		events.String("channel_id", string(channel)),
		events.String("post_at", string(domain.NewMessageTimestamp(postAt))),
	), now)
	if err != nil {
		return domain.ScheduledMessage{}, err
	}
	value, err := m.Store.UpdateScheduledMessageWithinLimit(ctx, domain.ScheduledMessageUpdate{
		WorkspaceID: workspaceID, ID: id, Channel: channel, Text: text, PostAt: postAt,
		CredentialHash: domain.InternalScheduledCredential(workspaceID, userID),
	}, 5*time.Minute, 30, event)
	if errors.Is(err, store.ErrScheduledMessageLimit) {
		return domain.ScheduledMessage{}, domain.ErrScheduledTooMany
	}
	return value, err
}

func (m Messages) SendScheduledMessageNow(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, id domain.ScheduledMessageID) (domain.Message, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return domain.Message{}, err
	}
	if id == "" {
		return domain.Message{}, store.InvalidArgument("scheduled-message id is required")
	}
	owner := "send-now:" + string(userID) + ":" + string(id)
	item, err := m.Store.ClaimScheduledMessageForCredential(ctx, workspaceID, domain.InternalScheduledCredential(workspaceID, userID), id, owner, time.Minute)
	if err != nil {
		return domain.Message{}, err
	}
	message, postErr := m.PostScheduledMessage(ctx, item.WorkspaceID, item.ID)
	if postErr != nil {
		releaseErr := m.Store.ReleaseScheduledMessage(ctx, owner, item.ID, item.PostAt)
		return domain.Message{}, errors.Join(postErr, releaseErr)
	}
	if err := m.Store.MarkScheduledMessageDelivered(ctx, owner, item.ID); err != nil {
		return domain.Message{}, err
	}
	return message, nil
}

func (m Messages) DeleteScheduledMessage(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, channel domain.ConversationID, id domain.ScheduledMessageID) error {
	return m.DeleteScheduledMessageForCredential(ctx, workspaceID, userID, domain.InternalScheduledCredential(workspaceID, userID), channel, id)
}

func (m Messages) DeleteScheduledMessageForCredential(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, credentialHash string, channel domain.ConversationID, id domain.ScheduledMessageID) error {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return err
	}
	if credentialHash == "" || channel == "" || id == "" {
		return store.InvalidArgument("scheduled-message credential, channel, and id are required")
	}
	// The exact credential coordinate stored with the item is its ownership
	// check. Requiring current conversation visibility here stranded scheduled
	// work after its owner left a private channel, even though the scheduler
	// could still attempt it. The atomic delete below discloses no content.
	event, err := newEvent(workspaceID, userID, events.NewPayload("message.schedule_deleted", events.String("scheduled_message_id", string(id)), events.String("channel_id", string(channel))), time.Now().UTC())
	if err != nil {
		return err
	}
	return m.Store.DeleteScheduledMessageForCredential(ctx, workspaceID, credentialHash, channel, id, event)
}

func (m Messages) SaveDraft(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversation domain.ConversationID, thread domain.MessageTimestamp, text string) (domain.Draft, error) {
	return m.SaveDraftWithAttachments(ctx, workspaceID, userID, conversation, thread, text, nil)
}

func (m Messages) SaveDraftWithAttachments(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversation domain.ConversationID, thread domain.MessageTimestamp, text string, attachments []domain.DraftAttachment) (domain.Draft, error) {
	if err := m.requireConversationMembership(ctx, workspaceID, userID, conversation); err != nil {
		return domain.Draft{}, err
	}
	if (strings.TrimSpace(text) == "" && len(attachments) == 0) || messageTextTooLong(text) || len(attachments) > 10 {
		return domain.Draft{}, domain.ErrInvalidMessage
	}
	normalizedAttachments, err := m.normalizeComposerAttachments(ctx, workspaceID, userID, attachments)
	if err != nil {
		return domain.Draft{}, err
	}
	if thread != "" {
		createdAt, err := domain.ParseMessageTimestamp(thread)
		if err != nil {
			return domain.Draft{}, domain.ErrInvalidTimestamp
		}
		parent, err := m.Store.GetMessageByCreatedAt(ctx, conversation, createdAt)
		if err != nil || parent.WorkspaceID != workspaceID || parent.Deleted || parent.ThreadTimestamp != "" {
			return domain.Draft{}, store.ErrNotFound
		}
	}
	now := time.Now().UTC()
	value := domain.Draft{
		WorkspaceID: workspaceID, UserID: userID, ConversationID: conversation,
		ThreadTimestamp: thread, Text: text, Attachments: normalizedAttachments, UpdatedAt: now,
	}
	event, err := newEvent(workspaceID, userID, events.NewPayload(
		"draft.saved",
		events.String("channel_id", string(conversation)),
		events.String("thread_ts", string(thread)),
	), now)
	if err != nil {
		return domain.Draft{}, err
	}
	return m.Store.UpsertDraft(ctx, value, event)
}

func (m Messages) normalizeComposerAttachments(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, attachments []domain.DraftAttachment) ([]domain.DraftAttachment, error) {
	if len(attachments) > 10 {
		return nil, domain.ErrInvalidMessage
	}
	normalizedAttachments := make([]domain.DraftAttachment, 0, len(attachments))
	seenUploads := make(map[domain.ExternalUploadID]struct{}, len(attachments))
	for _, attachment := range attachments {
		attachment.UploadID = domain.ExternalUploadID(strings.TrimSpace(string(attachment.UploadID)))
		attachment.Title = strings.TrimSpace(attachment.Title)
		if attachment.UploadID == "" || len(attachment.Title) > 255 {
			return nil, domain.ErrInvalidExternalUpload
		}
		if _, duplicate := seenUploads[attachment.UploadID]; duplicate {
			return nil, domain.ErrInvalidExternalUpload
		}
		upload, err := m.Store.GetExternalUpload(ctx, attachment.UploadID)
		if err != nil || upload.WorkspaceID != workspaceID || upload.Uploader != userID ||
			upload.Status != domain.ExternalUploadUploaded {
			return nil, domain.ErrInvalidExternalUpload
		}
		if !upload.ExpiresAt.After(time.Now().UTC()) {
			referenced, referenceErr := m.Store.PendingUploadReferenceExists(ctx, workspaceID, userID, attachment.UploadID)
			if referenceErr != nil {
				return nil, referenceErr
			}
			if !referenced {
				return nil, domain.ErrInvalidExternalUpload
			}
		}
		if attachment.Title == "" {
			attachment.Title = upload.Title
		}
		attachment.Name = upload.Name
		attachment.MIMEType = upload.MIMEType
		attachment.Size = upload.Size
		normalizedAttachments = append(normalizedAttachments, attachment)
		seenUploads[attachment.UploadID] = struct{}{}
	}
	return normalizedAttachments, nil
}

func (m Messages) Draft(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversation domain.ConversationID, thread domain.MessageTimestamp) (domain.Draft, error) {
	if err := m.authorizeConversation(ctx, workspaceID, userID, conversation); err != nil {
		return domain.Draft{}, err
	}
	return m.Store.GetDraft(ctx, workspaceID, userID, conversation, thread)
}

func (m Messages) Drafts(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, request domain.PageRequest) (domain.DraftPage, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return domain.DraftPage{}, err
	}
	return m.Store.ListDrafts(ctx, workspaceID, userID, request)
}

func (m Messages) DeleteDraft(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversation domain.ConversationID, thread domain.MessageTimestamp) error {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return err
	}
	now := time.Now().UTC()
	event, err := newEvent(workspaceID, userID, events.NewPayload(
		"draft.deleted",
		events.String("channel_id", string(conversation)),
		events.String("thread_ts", string(thread)),
	), now)
	if err != nil {
		return err
	}
	err = m.Store.DeleteDraft(ctx, workspaceID, userID, conversation, thread, event)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	return err
}

func (m Messages) SentMessages(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, request domain.PageRequest) (domain.MessagePage, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return domain.MessagePage{}, err
	}
	return m.Store.ListAuthoredMessages(ctx, workspaceID, userID, request)
}

// userGroupHandle validates a handle a caller supplied. Slack handles are
// lowercase letters, digits, hyphens, underscores and periods; a leading @ is
// how the handle is written in a mention and is dropped, and letter case is
// folded. Anything else is refused: the handle used to be silently rewritten
// ("Front End!" became "front-end!"), so the group answered to a mention
// nobody asked for.
func userGroupHandle(value string) (string, bool) {
	value = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(value), "@"))
	if value == "" || len(value) > 255 {
		return "", false
	}
	for _, character := range value {
		if (character < 'a' || character > 'z') && (character < '0' || character > '9') && character != '-' && character != '_' && character != '.' {
			return "", false
		}
	}
	return value, true
}

// userGroupHandleFromName derives the handle a group created without one gets:
// its name lower-cased, with runs of anything a handle cannot hold turned into
// a single hyphen.
func userGroupHandleFromName(name string) string {
	var result strings.Builder
	pendingHyphen := false
	for _, character := range strings.ToLower(name) {
		if (character >= 'a' && character <= 'z') || (character >= '0' && character <= '9') || character == '_' || character == '.' {
			if pendingHyphen && result.Len() > 0 {
				result.WriteByte('-')
			}
			pendingHyphen = false
			result.WriteRune(character)
			continue
		}
		pendingHyphen = true
	}
	return result.String()
}

// requireUniqueUserGroup refuses a name or handle another group in the
// workspace already uses. Names compare without regard to case, as Slack's
// do; the SQL store's unique index backs the handle check against a race.
func (m Messages) requireUniqueUserGroup(ctx context.Context, workspaceID domain.WorkspaceID, self domain.UserGroupID, name, handle string) error {
	request := domain.PageRequest{Limit: 200}
	for {
		page, err := m.Store.ListUserGroups(ctx, workspaceID, true, request)
		if err != nil {
			return err
		}
		for _, group := range page.Groups {
			if group.ID == self {
				continue
			}
			if strings.EqualFold(group.Name, name) {
				return domain.ErrUserGroupNameTaken
			}
			if group.Handle == handle {
				return domain.ErrUserGroupHandleTaken
			}
		}
		if !page.HasMore || page.NextCursor == "" || page.NextCursor == request.Cursor {
			return nil
		}
		request.Cursor = page.NextCursor
	}
}

func normalizeUserGroupUsers(values []domain.UserID) ([]domain.UserID, error) {
	seen := make(map[domain.UserID]struct{}, len(values))
	result := make([]domain.UserID, 0, len(values))
	for _, value := range values {
		value = domain.UserID(strings.TrimSpace(string(value)))
		if value == "" {
			return nil, domain.ErrInvalidUserGroup
		}
		if _, exists := seen[value]; !exists {
			seen[value] = struct{}{}
			result = append(result, value)
		}
	}
	sort.Slice(result, func(left, right int) bool { return result[left] < result[right] })
	return result, nil
}

// User group membership is a private-channel key: a conversation restricted with
// admin.conversations.restrictAccess.addGroup admits exactly the members of the
// named groups, so whoever can rewrite a group's membership can admit themselves
// to every channel restricted to it. The mutations therefore require the same
// authority as the restriction that reads them.
//
// The reads below stay at member authority: a directory of groups and their
// members is ordinary workspace information, and @-mentioning a group needs it.
// userGroupDefaultChannels validates the default channels usergroups.create
// and usergroups.update accept: each must be a conversation of this workspace.
func (m Messages) userGroupDefaultChannels(ctx context.Context, workspaceID domain.WorkspaceID, channels []domain.ConversationID) ([]domain.ConversationID, error) {
	normalized, err := normalizeUserGroupChannels(channels)
	if err != nil {
		return nil, err
	}
	for _, channelID := range normalized {
		conversation, err := m.Store.GetConversation(ctx, channelID)
		if err != nil || conversation.WorkspaceID != workspaceID {
			return nil, store.ErrNotFound
		}
	}
	return normalized, nil
}

// CreateUserGroup creates a group with the given default channels. The
// channels argument used to be accepted by the Web API and dropped here, so a
// group created with defaults reported none.
func (m Messages) CreateUserGroup(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.UserID, name, handle, description string, channels []domain.ConversationID) (domain.UserGroup, error) {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actor); err != nil {
		return domain.UserGroup{}, err
	}
	return m.createUserGroup(ctx, workspaceID, actor, domain.UserGroup{Name: name, Handle: handle, Description: description, Channels: channels})
}

// createUserGroup validates and stores a new group drawn from draft's name,
// handle, description, default channels and organization properties. The
// caller has authorized the actor.
func (m Messages) createUserGroup(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.UserID, draft domain.UserGroup) (domain.UserGroup, error) {
	name, handle, description, channels := draft.Name, draft.Handle, draft.Description, draft.Channels
	name = strings.TrimSpace(name)
	description = strings.TrimSpace(description)
	if name == "" {
		return domain.UserGroup{}, domain.ErrInvalidUserGroup
	}
	if strings.TrimSpace(handle) == "" {
		handle = userGroupHandleFromName(name)
	} else {
		valid := false
		if handle, valid = userGroupHandle(handle); !valid {
			return domain.UserGroup{}, domain.ErrInvalidUserGroup
		}
	}
	if handle == "" || len(name) > 255 || len(handle) > 255 || len(description) > 2000 {
		return domain.UserGroup{}, domain.ErrInvalidUserGroup
	}
	if err := m.requireUniqueUserGroup(ctx, workspaceID, "", name, handle); err != nil {
		return domain.UserGroup{}, err
	}
	defaults, err := m.userGroupDefaultChannels(ctx, workspaceID, channels)
	if err != nil {
		return domain.UserGroup{}, err
	}
	id, err := domain.NewUserGroupID()
	if err != nil {
		return domain.UserGroup{}, err
	}
	now := time.Now().UTC()
	value := domain.UserGroup{WorkspaceID: workspaceID, ID: id, Name: name, Handle: handle, Description: description, Creator: actor, UpdatedBy: actor, CreatedAt: now, UpdatedAt: now, Enabled: true, Channels: defaults, OrgLevel: draft.OrgLevel, Hidden: draft.Hidden}
	payload, err := userGroupEventPayload("usergroup.created", value)
	if err != nil {
		return domain.UserGroup{}, err
	}
	event, err := newEvent(workspaceID, actor, payload, now)
	if err != nil {
		return domain.UserGroup{}, err
	}
	if err := m.Store.CreateUserGroup(ctx, value, event); err != nil {
		if errors.Is(err, store.ErrAlreadyExists) {
			return domain.UserGroup{}, domain.ErrUserGroupHandleTaken
		}
		return domain.UserGroup{}, err
	}
	return value, nil
}

// UpdateUserGroup changes a group's name, handle, description, and — when
// channels names any — its default channels, which it replaces.
func (m Messages) UpdateUserGroup(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.UserID, id domain.UserGroupID, name, handle, description string, channels []domain.ConversationID) (domain.UserGroup, error) {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actor); err != nil {
		return domain.UserGroup{}, err
	}
	value, err := m.Store.GetUserGroup(ctx, workspaceID, id)
	if err != nil {
		return domain.UserGroup{}, err
	}
	if strings.TrimSpace(name) != "" {
		value.Name = strings.TrimSpace(name)
	}
	if strings.TrimSpace(handle) != "" {
		valid := false
		if value.Handle, valid = userGroupHandle(handle); !valid {
			return domain.UserGroup{}, domain.ErrInvalidUserGroup
		}
	}
	if description != "" {
		value.Description = strings.TrimSpace(description)
	}
	if len(channels) > 0 {
		if value.Channels, err = m.userGroupDefaultChannels(ctx, workspaceID, channels); err != nil {
			return domain.UserGroup{}, err
		}
	}
	return m.saveUserGroup(ctx, workspaceID, actor, value)
}

// saveUserGroup validates a changed group and stores it with its
// usergroup.updated event. The caller has authorized the actor.
func (m Messages) saveUserGroup(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.UserID, value domain.UserGroup) (domain.UserGroup, error) {
	id := value.ID
	if value.Name == "" || value.Handle == "" || len(value.Name) > 255 || len(value.Handle) > 255 || len(value.Description) > 2000 {
		return domain.UserGroup{}, domain.ErrInvalidUserGroup
	}
	if err := m.requireUniqueUserGroup(ctx, workspaceID, id, value.Name, value.Handle); err != nil {
		return domain.UserGroup{}, err
	}
	value.UpdatedBy = actor
	value.UpdatedAt = time.Now().UTC()
	payload, err := userGroupEventPayload("usergroup.updated", value)
	if err != nil {
		return domain.UserGroup{}, err
	}
	event, err := newEvent(workspaceID, actor, payload, value.UpdatedAt)
	if err != nil {
		return domain.UserGroup{}, err
	}
	if err := m.Store.UpdateUserGroup(ctx, value, event); err != nil {
		if errors.Is(err, store.ErrAlreadyExists) {
			return domain.UserGroup{}, domain.ErrUserGroupHandleTaken
		}
		return domain.UserGroup{}, err
	}
	return value, nil
}

func (m Messages) SetUserGroupEnabled(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.UserID, id domain.UserGroupID, enabled bool) (domain.UserGroup, error) {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actor); err != nil {
		return domain.UserGroup{}, err
	}
	value, err := m.Store.GetUserGroup(ctx, workspaceID, id)
	if err != nil {
		return domain.UserGroup{}, err
	}
	value.Enabled = enabled
	value.UpdatedBy = actor
	value.UpdatedAt = time.Now().UTC()
	payload, err := userGroupEventPayload("usergroup.enabled_changed", value, events.Bool("enabled", enabled))
	if err != nil {
		return domain.UserGroup{}, err
	}
	event, err := newEvent(workspaceID, actor, payload, value.UpdatedAt)
	if err != nil {
		return domain.UserGroup{}, err
	}
	if err := m.Store.SetUserGroupEnabled(ctx, workspaceID, id, enabled, actor, event); err != nil {
		return domain.UserGroup{}, err
	}
	return m.Store.GetUserGroup(ctx, workspaceID, id)
}

func (m Messages) ListUserGroups(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.UserID, includeDisabled bool, request domain.PageRequest) (domain.UserGroupPage, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, actor); err != nil {
		return domain.UserGroupPage{}, err
	}
	return m.Store.ListUserGroups(ctx, workspaceID, includeDisabled, request)
}

// UserGroupUsers lists a group's members. A disabled group is answered only
// when the caller includes disabled groups, as usergroups.users.list's
// include_disabled asks; otherwise it is not one of the groups the caller is
// asking about, as ListUserGroups leaves it out.
func (m Messages) UserGroupUsers(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.UserID, id domain.UserGroupID, includeDisabled bool) ([]domain.UserID, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, actor); err != nil {
		return nil, err
	}
	value, err := m.Store.GetUserGroup(ctx, workspaceID, id)
	if err != nil {
		return nil, err
	}
	if !value.Enabled && !includeDisabled {
		return nil, store.ErrNotFound
	}
	return append([]domain.UserID(nil), value.Users...), nil
}

func (m Messages) SetUserGroupUsers(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.UserID, id domain.UserGroupID, users []domain.UserID) (domain.UserGroup, error) {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actor); err != nil {
		return domain.UserGroup{}, err
	}
	normalized, err := normalizeUserGroupUsers(users)
	if err != nil {
		return domain.UserGroup{}, err
	}
	previous, err := m.Store.GetUserGroup(ctx, workspaceID, id)
	if err != nil {
		return domain.UserGroup{}, err
	}
	// A member who is not in the workspace is Slack's invalid_users. It was
	// reported as the group not being found, naming the wrong missing thing.
	for _, userID := range normalized {
		user, getErr := m.Store.GetUser(ctx, userID)
		if getErr != nil || user.WorkspaceID != workspaceID || user.Deleted {
			return domain.UserGroup{}, domain.ErrInvalidUserGroupUsers
		}
		if _, getErr = m.Store.GetWorkspaceMembership(ctx, workspaceID, userID); getErr != nil {
			return domain.UserGroup{}, domain.ErrInvalidUserGroupUsers
		}
	}
	snapshot := previous
	snapshot.Users = normalized
	snapshot.UpdatedBy = actor
	snapshot.UpdatedAt = time.Now().UTC()
	added, removed := userIDDeltas(previous.Users, normalized)
	payload, err := userGroupEventPayload("usergroup.users_changed", snapshot,
		events.Strings("added_users", added),
		events.Strings("removed_users", removed),
	)
	if err != nil {
		return domain.UserGroup{}, err
	}
	event, err := newEvent(workspaceID, actor, payload, snapshot.UpdatedAt)
	if err != nil {
		return domain.UserGroup{}, err
	}
	if err := m.Store.SetUserGroupUsers(ctx, workspaceID, id, normalized, actor, event); err != nil {
		return domain.UserGroup{}, err
	}
	return m.Store.GetUserGroup(ctx, workspaceID, id)
}

func normalizeCallUsers(values []domain.UserID) ([]domain.UserID, error) {
	seen := make(map[domain.UserID]struct{}, len(values))
	result := make([]domain.UserID, 0, len(values))
	for _, value := range values {
		value = domain.UserID(strings.TrimSpace(string(value)))
		if value == "" {
			return nil, domain.ErrInvalidCall
		}
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	sort.Slice(result, func(left, right int) bool { return result[left] < result[right] })
	return result, nil
}

// splitCallParticipants separates a calls-API `users` list into the members
// it names and the external participants it names, each deduplicated and in
// a stable order. An entry naming neither, or both, is invalid, as is an
// external participant whose fields exceed what the calls API documents.
func splitCallParticipants(values []domain.CallParticipant) ([]domain.UserID, []domain.ExternalCallParticipant, error) {
	users := make([]domain.UserID, 0, len(values))
	externals := make([]domain.ExternalCallParticipant, 0)
	seen := make(map[string]struct{})
	for _, value := range values {
		slackID := domain.UserID(strings.TrimSpace(string(value.SlackID)))
		external := domain.ExternalCallParticipant{
			ExternalID:  strings.TrimSpace(value.External.ExternalID),
			DisplayName: strings.TrimSpace(value.External.DisplayName),
			AvatarURL:   strings.TrimSpace(value.External.AvatarURL),
		}
		switch {
		case slackID != "" && external.ExternalID == "":
			users = append(users, slackID)
		case slackID == "" && external.ExternalID != "":
			if len(external.ExternalID) > 255 || len(external.DisplayName) > 255 || len(external.AvatarURL) > 2048 {
				return nil, nil, domain.ErrInvalidCall
			}
			if _, duplicate := seen[external.ExternalID]; duplicate {
				continue
			}
			seen[external.ExternalID] = struct{}{}
			externals = append(externals, external)
		default:
			return nil, nil, domain.ErrInvalidCall
		}
	}
	normalized, err := normalizeCallUsers(users)
	if err != nil {
		return nil, nil, err
	}
	sort.Slice(externals, func(left, right int) bool { return externals[left].ExternalID < externals[right].ExternalID })
	return normalized, externals, nil
}

func (m Messages) validateCallUsers(ctx context.Context, workspaceID domain.WorkspaceID, users []domain.UserID) error {
	for _, userID := range users {
		user, err := m.Store.GetUser(ctx, userID)
		if err != nil || user.WorkspaceID != workspaceID || user.Deleted {
			return store.ErrNotFound
		}
		membership, err := m.Store.GetWorkspaceMembership(ctx, workspaceID, userID)
		if err != nil || !membership.Active {
			return store.ErrNotFound
		}
	}
	return nil
}

// StartHuddle starts, or joins, the conversation's huddle.
//
// Membership of the conversation is the authority: a huddle happens inside a
// conversation and is visible to the people in it, so being able to read the
// conversation is exactly the right to be in its huddle. AddCall checks neither
// membership nor posting rights because an app-registered call has no
// conversation to check against — the two operations are deliberately not the
// same check.
func (m Messages) StartHuddle(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.UserID, conversationID domain.ConversationID, title string) (domain.Call, error) {
	if err := m.requireConversationMembership(ctx, workspaceID, actor, conversationID); err != nil {
		return domain.Call{}, err
	}
	id, err := domain.NewCallID()
	if err != nil {
		return domain.Call{}, err
	}
	now := time.Now().UTC()
	value := domain.Call{
		ID: id, WorkspaceID: workspaceID, Kind: domain.CallKindHuddle, ConversationID: conversationID,
		Title: strings.TrimSpace(title), CreatedBy: actor, StartedAt: now,
	}
	started, err := events.HuddleEvent(workspaceID, actor, "huddle.started", id, conversationID, now)
	if err != nil {
		return domain.Call{}, err
	}
	joined, err := events.HuddleEvent(workspaceID, actor, "huddle.joined", id, conversationID, now)
	if err != nil {
		return domain.Call{}, err
	}
	thread, err := huddleThreadMessage(workspaceID, conversationID, actor, now)
	if err != nil {
		return domain.Call{}, err
	}
	call, _, err := m.Store.StartHuddle(ctx, value, started, joined, thread)
	return call, err
}

// huddleThreadMessage is the message a huddle posts into its conversation as
// it starts, as Slack's does: its thread is the huddle's chat. It is written
// by the store call that creates the huddle, so the two commit together, and
// it is not written at all when the caller joins a huddle already running.
//
// Its text is written the way the channel notices are, with the starter as a
// mention, so every surface that previews a message by its text (the DM list,
// Unreads, search, notifications) names it rather than showing a blank row.
func huddleThreadMessage(workspaceID domain.WorkspaceID, conversationID domain.ConversationID, actor domain.UserID, now time.Time) (domain.Message, error) {
	id, err := domain.NewMessageID()
	if err != nil {
		return domain.Message{}, err
	}
	return domain.Message{
		ID: id, WorkspaceID: workspaceID, Conversation: conversationID, AuthorID: actor,
		Text:    "<@" + string(actor) + "> started a huddle",
		Subtype: domain.MessageSubtypeHuddleThread, CreatedAt: domain.MessageInstant(now),
		Attachments: "[]",
	}, nil
}

// JoinHuddle adds the actor to the conversation's running huddle. It is
// separate from StartHuddle so a client can express "join what is there"
// without the risk of starting a second one if it has just ended.
func (m Messages) JoinHuddle(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.UserID, conversationID domain.ConversationID) (domain.Call, error) {
	call, err := m.activeHuddleFor(ctx, workspaceID, actor, conversationID)
	if err != nil {
		return domain.Call{}, err
	}
	joined, err := events.HuddleEvent(workspaceID, actor, "huddle.joined", call.ID, conversationID, time.Now().UTC())
	if err != nil {
		return domain.Call{}, err
	}
	return m.Store.JoinCall(ctx, workspaceID, call.ID, actor, joined)
}

// LeaveHuddle removes the actor. The store ends the huddle when the last person
// leaves, in the same transaction, so a conversation never shows a huddle
// nobody is in.
func (m Messages) LeaveHuddle(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.UserID, conversationID domain.ConversationID) (domain.Call, error) {
	call, err := m.activeHuddleFor(ctx, workspaceID, actor, conversationID)
	if err != nil {
		return domain.Call{}, err
	}
	now := time.Now().UTC()
	left, err := events.HuddleEvent(workspaceID, actor, "huddle.left", call.ID, conversationID, now)
	if err != nil {
		return domain.Call{}, err
	}
	ended, err := events.HuddleEvent(workspaceID, actor, "huddle.ended", call.ID, conversationID, now)
	if err != nil {
		return domain.Call{}, err
	}
	return m.Store.LeaveCall(ctx, workspaceID, call.ID, actor, left, ended)
}

// EndHuddle ends it for everyone. Only the person who started it or a workspace
// administrator may: ending a huddle removes everyone else from it, which is
// not a thing any participant should be able to do to the others.
func (m Messages) EndHuddle(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.UserID, conversationID domain.ConversationID) (domain.Call, error) {
	call, err := m.activeHuddleFor(ctx, workspaceID, actor, conversationID)
	if err != nil {
		return domain.Call{}, err
	}
	if call.CreatedBy != actor {
		if adminErr := m.requireWorkspaceAdmin(ctx, workspaceID, actor); adminErr != nil {
			return domain.Call{}, domain.ErrHuddleNotOwned
		}
	}
	now := time.Now().UTC()
	ended, err := events.HuddleEvent(workspaceID, actor, "huddle.ended", call.ID, conversationID, now)
	if err != nil {
		return domain.Call{}, err
	}
	duration := int64(now.Sub(call.StartedAt).Seconds())
	if duration < 0 {
		duration = 0
	}
	if err := m.Store.EndCall(ctx, workspaceID, call.ID, duration, ended); err != nil {
		return domain.Call{}, err
	}
	return m.Store.GetCall(ctx, workspaceID, call.ID)
}

// ActiveHuddle reports the conversation's running huddle, or ErrNotFound.
func (m Messages) ActiveHuddle(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.UserID, conversationID domain.ConversationID) (domain.Call, error) {
	return m.activeHuddleFor(ctx, workspaceID, actor, conversationID)
}

func (m Messages) activeHuddleFor(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.UserID, conversationID domain.ConversationID) (domain.Call, error) {
	if err := m.requireConversationMembership(ctx, workspaceID, actor, conversationID); err != nil {
		return domain.Call{}, err
	}
	return m.Store.ActiveHuddle(ctx, workspaceID, conversationID)
}

// InviteToHuddle asks a specific member to join a huddle already in progress.
//
// HUDDLE-03. Starting and joining are how a member enters a huddle they can see;
// this is how one already inside pulls somebody in who has not looked. It is a
// notification and not an admission: the invitee still joins through JoinHuddle,
// so nothing here bypasses the membership the join itself checks.
//
// The inviter must be in the huddle right now — inviting into a huddle you are
// not in is either stale or a way to generate a notification about a
// conversation you have left. The invitee must be a member of the conversation
// the huddle belongs to, which is the same eligibility JoinHuddle enforces, so
// an invitation never offers a door the invitee could not already have opened,
// and never discloses a private conversation to somebody outside it. Inviting
// yourself, or somebody already in the huddle, is refused rather than sending a
// notification about nothing.
//
// The event both notifies — through the recipient-scoped stream, so a client
// can surface it and ring — and lands an Activity invitation item, so a member
// who was not looking finds it later. It carries no media: the invitee opens
// their own connection when they join.
func (m Messages) InviteToHuddle(ctx context.Context, workspaceID domain.WorkspaceID, actor, invitee domain.UserID, conversationID domain.ConversationID) error {
	call, err := m.activeHuddleFor(ctx, workspaceID, actor, conversationID)
	if err != nil {
		return err
	}
	if invitee == "" || invitee == actor {
		return domain.ErrInvalidCall
	}
	if !slices.Contains(call.Participants, actor) {
		return domain.ErrInvalidCall
	}
	if slices.Contains(call.Participants, invitee) {
		return domain.ErrInvalidCall
	}
	// The invitee has to be able to reach the huddle themselves, which is
	// conversation membership. activeWorkspaceMembership first, so a
	// deactivated or absent account is "not found" rather than reaching the
	// conversation check with an identity that no longer exists.
	if _, err := m.activeWorkspaceMembership(ctx, workspaceID, invitee); err != nil {
		return store.ErrNotFound
	}
	if err := m.requireConversationMembership(ctx, workspaceID, invitee, conversationID); err != nil {
		return err
	}
	event, err := newEvent(workspaceID, actor, events.NewPayload("huddle.invited",
		events.String("call_id", string(call.ID)),
		events.String("channel_id", string(conversationID)),
		// user_id is the invitee: the stream filters a recipient-scoped topic
		// on it, and the Activity item is theirs.
		events.String("user_id", string(invitee)),
		events.String("from_user_id", string(actor)),
	), time.Now().UTC())
	if err != nil {
		return err
	}
	return m.Store.InviteToHuddle(ctx, event)
}

// SendCallSignal carries one peer's half of the WebRTC handshake to another.
// The server never reads the payload: it is an SDP description or an ICE
// candidate that means something to the two browsers and nothing here.
//
// What the server does decide is who may send one to whom. Both the sender and
// the recipient have to be in the call right now, which is what stops the
// signalling path being a way to reach somebody who is not in the huddle, or to
// keep reaching one who has left.
func (m Messages) SendCallSignal(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.UserID, callID domain.CallID, recipient domain.UserID, kind domain.CallSignalKind, payload string) error {
	if err := m.authorizeWorkspace(ctx, workspaceID, actor); err != nil {
		return err
	}
	if !kind.Valid() || recipient == "" || recipient == actor {
		return domain.ErrInvalidCall
	}
	if payload == "" || len(payload) > domain.CallSignalCeiling {
		return domain.ErrInvalidCall
	}
	call, err := m.Store.GetCall(ctx, workspaceID, callID)
	if err != nil {
		return err
	}
	if !call.EndedAt.IsZero() {
		return domain.ErrInvalidCall
	}
	if !slices.Contains(call.Participants, actor) || !slices.Contains(call.Participants, recipient) {
		return domain.ErrInvalidCall
	}
	event, err := newEvent(workspaceID, actor, events.NewPayload("huddle.signal",
		events.String("call_id", string(callID)),
		// user_id is the recipient, because that is the field the event stream
		// filters a recipient-scoped topic on.
		events.String("user_id", string(recipient)),
		events.String("from_user_id", string(actor)),
		events.String("signal", string(kind)),
		events.String("payload", payload),
	), time.Now().UTC())
	if err != nil {
		return err
	}
	return m.Store.AppendEvent(ctx, event)
}

// SendHuddleReaction broadcasts one participant's ephemeral emoji reaction to
// the others in a running huddle. Like a WebRTC signal it is never stored — it
// is a moment, not a record — but unlike a signal it reaches every participant
// rather than one, so it is scoped to the huddle's conversation the way the
// huddle's own lifecycle events are. Slack's huddle reactions float up and fade;
// the durable side of this is deliberately nothing.
func (m Messages) SendHuddleReaction(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.UserID, callID domain.CallID, name string) error {
	if err := m.authorizeWorkspace(ctx, workspaceID, actor); err != nil {
		return err
	}
	reaction, err := m.huddleReactionEmoji(ctx, workspaceID, name)
	if err != nil {
		return err
	}
	call, err := m.Store.GetCall(ctx, workspaceID, callID)
	if err != nil {
		return err
	}
	// The huddle must be running and the sender in it, which is the same
	// standing SendCallSignal requires: a reaction is not a way to reach a
	// huddle nobody may see, or to keep reaching one after leaving.
	if !call.EndedAt.IsZero() || !slices.Contains(call.Participants, actor) {
		return domain.ErrInvalidCall
	}
	event, err := newEvent(workspaceID, actor, events.NewPayload("huddle.reaction",
		events.String("call_id", string(callID)),
		events.String("channel_id", string(call.ConversationID)),
		events.String("user_id", string(actor)),
		events.String("reaction", reaction),
	), time.Now().UTC())
	if err != nil {
		return err
	}
	return m.Store.AppendEvent(ctx, event)
}

// huddleReactionEmoji validates that name is a standard reaction or a durable
// workspace custom emoji and returns its normalized form — the same rule
// AddReaction applies to a message reaction. A huddle reaction is ephemeral, so
// the name is only validated, never stored.
func (m Messages) huddleReactionEmoji(ctx context.Context, workspaceID domain.WorkspaceID, name string) (string, error) {
	name = normalizeEmojiName(name)
	if _, _, standard := slackemoji.ParseReactionName(name); standard {
		return name, nil
	}
	if !validEmojiName(name) {
		return "", domain.ErrInvalidReaction
	}
	custom, err := m.Store.ListEmojis(ctx, workspaceID)
	if err != nil {
		return "", err
	}
	for _, value := range custom {
		if normalizeEmojiName(value.Name) == name {
			return name, nil
		}
	}
	return "", domain.ErrInvalidReaction
}

// AddCall registers a call from a calls provider. createdBy is the member it
// is attributed to, which defaults to the caller; a bot registers calls on a
// member's behalf, and attributing those to the bot named the wrong person as
// the one who started the call.
func (m Messages) AddCall(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.UserID, externalUniqueID, externalDisplayID, joinURL, desktopAppJoinURL, title string, startedAt time.Time, participants []domain.CallParticipant, createdBy domain.UserID) (domain.Call, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, actor); err != nil {
		return domain.Call{}, err
	}
	if createdBy == "" {
		createdBy = actor
	} else if createdBy != actor {
		creator, err := m.Store.GetUser(ctx, createdBy)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return domain.Call{}, err
		}
		if err != nil || creator.WorkspaceID != workspaceID || creator.Deleted {
			return domain.Call{}, domain.ErrUserNotFound
		}
	}
	externalUniqueID, externalDisplayID, joinURL, desktopAppJoinURL, title = strings.TrimSpace(externalUniqueID), strings.TrimSpace(externalDisplayID), strings.TrimSpace(joinURL), strings.TrimSpace(desktopAppJoinURL), strings.TrimSpace(title)
	if externalUniqueID == "" || joinURL == "" {
		return domain.Call{}, domain.ErrInvalidCall
	}
	if startedAt.IsZero() {
		startedAt = time.Now().UTC()
	} else {
		startedAt = startedAt.UTC()
	}
	normalized, externals, err := splitCallParticipants(participants)
	if err != nil {
		return domain.Call{}, err
	}
	// The people a call would put together must not include two the barrier
	// separates. The member who starts it is one of them: starting a call is
	// joining it.
	separated, err := m.barrierSeparates(ctx, workspaceID, append([]domain.UserID{createdBy}, normalized...), domain.BarrierSubjectCall)
	if err != nil {
		return domain.Call{}, err
	}
	if separated {
		return domain.Call{}, domain.ErrBarrieredFromMember
	}
	if err := m.validateCallUsers(ctx, workspaceID, normalized); err != nil {
		return domain.Call{}, err
	}
	id, err := domain.NewCallID()
	if err != nil {
		return domain.Call{}, err
	}
	value := domain.Call{ID: id, WorkspaceID: workspaceID, Kind: domain.CallKindExternal, ExternalUniqueID: externalUniqueID, ExternalDisplayID: externalDisplayID, JoinURL: joinURL, DesktopAppJoinURL: desktopAppJoinURL, Title: title, CreatedBy: createdBy, Participants: normalized, ExternalParticipants: externals, StartedAt: startedAt}
	event, err := newEvent(workspaceID, actor, events.NewPayload("call.created", events.String("call_id", string(id))), time.Now().UTC())
	if err != nil {
		return domain.Call{}, err
	}
	if err := m.Store.CreateCall(ctx, value, event); err != nil {
		return domain.Call{}, err
	}
	return value, nil
}

func (m Messages) GetCall(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.UserID, id domain.CallID) (domain.Call, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, actor); err != nil {
		return domain.Call{}, err
	}
	return m.Store.GetCall(ctx, workspaceID, id)
}

func (m Messages) UpdateCall(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.UserID, id domain.CallID, title, joinURL, desktopAppJoinURL string) (domain.Call, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, actor); err != nil {
		return domain.Call{}, err
	}
	value, err := m.appCall(ctx, workspaceID, id)
	if err != nil {
		return domain.Call{}, err
	}
	value.Title, value.JoinURL, value.DesktopAppJoinURL = strings.TrimSpace(title), strings.TrimSpace(joinURL), strings.TrimSpace(desktopAppJoinURL)
	if value.Title == "" && value.JoinURL == "" && value.DesktopAppJoinURL == "" {
		return domain.Call{}, domain.ErrInvalidCall
	}
	event, err := newEvent(workspaceID, actor, events.NewPayload("call.updated", events.String("call_id", string(id))), time.Now().UTC())
	if err != nil {
		return domain.Call{}, err
	}
	if err := m.Store.UpdateCall(ctx, value, event); err != nil {
		return domain.Call{}, err
	}
	return m.Store.GetCall(ctx, workspaceID, id)
}

func (m Messages) EndCall(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.UserID, id domain.CallID, duration int64) error {
	if err := m.authorizeWorkspace(ctx, workspaceID, actor); err != nil {
		return err
	}
	if duration < 0 {
		return domain.ErrInvalidCall
	}
	if _, err := m.appCall(ctx, workspaceID, id); err != nil {
		return err
	}
	event, err := newEvent(workspaceID, actor, events.NewPayload("call.ended", events.String("call_id", string(id)), events.Int("duration", duration)), time.Now().UTC())
	if err != nil {
		return err
	}
	return m.Store.EndCall(ctx, workspaceID, id, duration, event)
}

// appCall reads a call the calls API may change. A huddle is not one: it is
// joined, left and ended through the huddle operations, which check
// conversation membership and who may end it, and which keep each member's
// huddle_state with them. calls.end, calls.update and calls.participants.*
// reached a huddle by its ID and bypassed all three, so to them a huddle is a
// call that does not exist (call_not_found), as it is to Slack's calls API.
func (m Messages) appCall(ctx context.Context, workspaceID domain.WorkspaceID, id domain.CallID) (domain.Call, error) {
	value, err := m.Store.GetCall(ctx, workspaceID, id)
	if err != nil {
		return domain.Call{}, err
	}
	if value.Kind == domain.CallKindHuddle {
		return domain.Call{}, store.ErrNotFound
	}
	return value, nil
}

func (m Messages) changeCallParticipants(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.UserID, id domain.CallID, participants []domain.CallParticipant, add bool) error {
	if err := m.authorizeWorkspace(ctx, workspaceID, actor); err != nil {
		return err
	}
	value, err := m.appCall(ctx, workspaceID, id)
	if err != nil {
		return err
	}
	changed, changedExternals, err := splitCallParticipants(participants)
	if err != nil {
		return err
	}
	if err := m.validateCallUsers(ctx, workspaceID, changed); err != nil {
		return err
	}
	if add {
		// A barrier stops a call as surely as it stops a direct message, and
		// the people who must not meet are everybody who would be on the call
		// together - the ones already there as well as the ones joining.
		together := append(append([]domain.UserID{}, value.Participants...), changed...)
		separated, err := m.barrierSeparates(ctx, workspaceID, together, domain.BarrierSubjectCall)
		if err != nil {
			return err
		}
		if separated {
			return domain.ErrBarrieredFromMember
		}
	}
	set := make(map[domain.UserID]struct{}, len(value.Participants)+len(changed))
	for _, userID := range value.Participants {
		set[userID] = struct{}{}
	}
	externals := make(map[string]domain.ExternalCallParticipant, len(value.ExternalParticipants)+len(changedExternals))
	for _, external := range value.ExternalParticipants {
		externals[external.ExternalID] = external
	}
	for _, userID := range changed {
		if add {
			set[userID] = struct{}{}
		} else {
			delete(set, userID)
		}
	}
	for _, external := range changedExternals {
		if add {
			// Adding an external participant again refreshes the name and
			// avatar the provider reports for them.
			externals[external.ExternalID] = external
		} else {
			delete(externals, external.ExternalID)
		}
	}
	result := make([]domain.UserID, 0, len(set))
	for userID := range set {
		result = append(result, userID)
	}
	result, err = normalizeCallUsers(result)
	if err != nil && len(result) != 0 {
		return err
	}
	externalResult := make([]domain.ExternalCallParticipant, 0, len(externals))
	externalIDs := make([]string, 0, len(externals))
	for _, external := range externals {
		externalResult = append(externalResult, external)
		externalIDs = append(externalIDs, external.ExternalID)
	}
	sort.Slice(externalResult, func(left, right int) bool { return externalResult[left].ExternalID < externalResult[right].ExternalID })
	sort.Strings(externalIDs)
	event, err := newEvent(workspaceID, actor, events.NewPayload("call.participants_changed", events.String("call_id", string(id)), events.Strings("user_ids", userIDStrings(result)), events.Strings("external_ids", externalIDs)), time.Now().UTC())
	if err != nil {
		return err
	}
	return m.Store.SetCallParticipants(ctx, workspaceID, id, result, externalResult, event)
}

func (m Messages) AddCallParticipants(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.UserID, id domain.CallID, participants []domain.CallParticipant) error {
	return m.changeCallParticipants(ctx, workspaceID, actor, id, participants, true)
}
func (m Messages) RemoveCallParticipants(ctx context.Context, workspaceID domain.WorkspaceID, actor domain.UserID, id domain.CallID, participants []domain.CallParticipant) error {
	return m.changeCallParticipants(ctx, workspaceID, actor, id, participants, false)
}

func (m Messages) messageForTimestamp(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversationID domain.ConversationID, timestamp domain.MessageTimestamp) (domain.Message, error) {
	if err := m.authorizeConversation(ctx, workspaceID, userID, conversationID); err != nil {
		return domain.Message{}, err
	}
	createdAt, err := domain.ParseMessageTimestamp(timestamp)
	if err != nil {
		return domain.Message{}, domain.ErrInvalidTimestamp
	}
	message, err := m.Store.GetMessageByCreatedAt(ctx, conversationID, createdAt)
	if err != nil {
		return domain.Message{}, err
	}
	if message.WorkspaceID != workspaceID {
		return domain.Message{}, store.ErrNotFound
	}
	return message, nil
}

func (m Messages) Permalink(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversation domain.ConversationID, timestamp domain.MessageTimestamp) (string, error) {
	if err := m.authorizeConversation(ctx, workspaceID, userID, conversation); err != nil {
		return "", err
	}
	createdAt, err := domain.ParseMessageTimestamp(timestamp)
	if err != nil {
		return "", domain.ErrInvalidTimestamp
	}
	message, err := m.Store.GetMessageByCreatedAt(ctx, conversation, createdAt)
	if err != nil || message.WorkspaceID != workspaceID {
		return "", store.ErrNotFound
	}
	// internal/web serves this path, redirecting into the window that
	// contains the message. The service does not know what origin served the
	// request, so it answers the path and each transport resolves it against
	// its own origin: chat.getPermalink returns it absolute, as Slack does.
	return domain.MessagePermalinkPath(conversation, domain.NewMessageTimestamp(message.CreatedAt), message.ThreadTimestamp), nil
}

func (m Messages) PostEphemeral(ctx context.Context, workspaceID domain.WorkspaceID, authorID domain.UserID, conversation domain.ConversationID, recipientID domain.UserID, text string) (domain.EphemeralMessage, error) {
	return m.PostEphemeralWithBlocksAndAttachments(ctx, workspaceID, authorID, conversation, recipientID, text, "", "", "", "", domain.EphemeralPresentation{})
}

func (m Messages) RecordAccess(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, ip, userAgent string) error {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return err
	}
	user, err := m.Store.GetUser(ctx, userID)
	if err != nil || user.WorkspaceID != workspaceID || user.Deleted {
		return store.ErrNotFound
	}
	ip, userAgent = domain.AccessLogIP(ip), strings.TrimSpace(userAgent)
	if len(ip) > 128 || len(userAgent) > 1024 {
		return domain.ErrInvalidAccessLog
	}
	now := time.Now().UTC()
	return m.Store.RecordAccess(ctx, domain.AccessLog{WorkspaceID: workspaceID, UserID: userID, Username: user.Name, FirstAt: now, CreatedAt: now, Count: 1, IP: ip, UserAgent: userAgent})
}

// AnalyticsBusiestChannels bounds the busiest-channel list the dashboard asks
// for. It is a product decision, not a store one, so it lives here.
const AnalyticsBusiestChannels = 10

// WorkspaceAnalytics reports what the workspace holds and what has happened in
// it since an instant the caller chooses. It is administrative: the counts span
// private conversations the actor is not in, which is why it requires the
// workspace administrator role rather than mere membership.
// UserWorkspaces lists the workspaces the actor may switch into. It resolves by
// the actor's own verified address, and it is deliberately readable only about
// oneself: which workspaces a given address belongs to is exactly the fact a
// directory of one deployment must not hand out about other people.
func (m Messages) UserWorkspaces(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID) ([]domain.WorkspaceMembershipSummary, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, actorID); err != nil {
		return nil, err
	}
	user, err := m.Store.GetUser(ctx, actorID)
	if err != nil {
		return nil, err
	}
	if user.WorkspaceID != workspaceID {
		return nil, store.ErrNotFound
	}
	return m.Store.ListWorkspacesForEmail(ctx, user.Email)
}

func (m Messages) WorkspaceAnalytics(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, since time.Time) (domain.WorkspaceAnalytics, error) {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
		return domain.WorkspaceAnalytics{}, err
	}
	return m.Store.WorkspaceAnalytics(ctx, workspaceID, since.UTC(), AnalyticsBusiestChannels)
}

// ListAccessLogs answers team.accessLogs. It discloses every member's IP
// addresses and devices, so it is administrative, like IntegrationLogs; any
// member could read it before.
func (m Messages) ListAccessLogs(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, before time.Time, limit, page int) (domain.AccessLogPage, error) {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, userID); err != nil {
		return domain.AccessLogPage{}, err
	}
	return m.Store.ListAccessLogs(ctx, workspaceID, before, limit, page)
}

func (m Messages) Post(ctx context.Context, workspaceID domain.WorkspaceID, authorID domain.UserID, conversation domain.ConversationID, text string, threadTimestamp domain.MessageTimestamp, idempotencyKey string) (domain.Message, error) {
	return m.PostWithBlocksAndAttachments(ctx, workspaceID, authorID, conversation, text, "", "", threadTimestamp, idempotencyKey, "")
}

// ShareFile publishes an existing upload as durable conversation content.
// The file/share/message/outbox mutation is atomic in every storage profile:
// callers never observe an orphan share when creating the message fails.
func (m Messages) ShareFile(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, fileID domain.FileID, conversationID domain.ConversationID, threadTimestamp domain.MessageTimestamp) (domain.Message, error) {
	if fileID == "" || conversationID == "" {
		return domain.Message{}, domain.ErrInvalidFile
	}
	if err := m.requireConversationMembership(ctx, workspaceID, userID, conversationID); err != nil {
		return domain.Message{}, err
	}
	conversation, err := m.Store.GetConversation(ctx, conversationID)
	if err != nil || conversation.WorkspaceID != workspaceID {
		return domain.Message{}, store.ErrNotFound
	}
	if conversation.Archived {
		return domain.Message{}, domain.ErrConversationAlreadyArchived
	}
	file, err := m.Store.GetFile(ctx, fileID)
	if err != nil || file.WorkspaceID != workspaceID || file.Uploader != userID || file.Deleted {
		return domain.Message{}, store.ErrNotFound
	}
	threadTimestampValue := domain.MessageTimestamp("")
	if threadTimestamp != "" {
		createdAt, parseErr := domain.ParseMessageTimestamp(threadTimestamp)
		if parseErr != nil {
			return domain.Message{}, domain.ErrInvalidTimestamp
		}
		parent, lookupErr := m.Store.GetMessageByCreatedAt(ctx, conversationID, createdAt)
		if lookupErr != nil || parent.WorkspaceID != workspaceID {
			return domain.Message{}, store.ErrNotFound
		}
		threadTimestampValue = threadTimestamp
	}
	return m.createFileShareMessage(ctx, workspaceID, userID, file, conversationID, "", threadTimestampValue)
}

// createFileShareMessage posts one message that shares a file into a
// conversation, carrying optional text (an initial comment) and joining a
// thread when asked. It is the inner mutation ShareFile and the files.upload
// sharing path share, retrying on the one-microsecond clock collision the public
// timestamp can hit.
func (m Messages) createFileShareMessage(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, file domain.File, conversationID domain.ConversationID, text string, threadTimestamp domain.MessageTimestamp) (domain.Message, error) {
	id, err := domain.NewMessageID()
	if err != nil {
		return domain.Message{}, err
	}
	message := domain.Message{
		ID: id, WorkspaceID: workspaceID, Conversation: conversationID, AuthorID: userID,
		Text: text, ThreadTimestamp: threadTimestamp, CreatedAt: domain.MessageInstant(time.Now()),
		Files: []domain.File{file},
	}
	for {
		messageEvent, eventErr := messageEventAt(workspaceID, "message.created", message, nil, message.CreatedAt)
		if eventErr != nil {
			return domain.Message{}, eventErr
		}
		sharedFile := file
		if !slices.Contains(sharedFile.SharedChannels, conversationID) {
			sharedFile.SharedChannels = append(sharedFile.SharedChannels, conversationID)
		}
		shareEvent, eventErr := fileEventAt(workspaceID, userID, "file.shared", sharedFile, conversationID, message.CreatedAt)
		if eventErr != nil {
			return domain.Message{}, eventErr
		}
		if err := m.Store.CreateFileShareMessage(ctx, []domain.FileID{file.ID}, message, []events.Event{messageEvent, shareEvent}); errors.Is(err, store.ErrMessageTimestampTaken) {
			message.CreatedAt = message.CreatedAt.Add(time.Microsecond)
			continue
		} else if err != nil {
			return domain.Message{}, err
		}
		return m.Store.GetMessage(ctx, message.ID)
	}
}

// ShareUploadedFile shares an already-hosted file into one or more channels, the
// way files.upload's channels/initial_comment/thread_ts arguments do. Every
// destination is validated before any share is posted — membership, the
// workspace, that the channel is not archived, and that a threaded reply names a
// real parent — so the request is refused whole rather than sharing into some
// channels and failing on the next. It returns the channels shared into, in
// order, for the file object's share list.
func (m Messages) ShareUploadedFile(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, fileID domain.FileID, channels []domain.ConversationID, initialComment string, threadTimestamp domain.MessageTimestamp) ([]domain.ConversationID, error) {
	// Standing is judged before the arguments, so a caller who is not a member of
	// the workspace is refused for who they are rather than told which argument
	// was malformed.
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return nil, err
	}
	if fileID == "" {
		return nil, domain.ErrInvalidFile
	}
	channels = normalizeFileShareChannels(channels)
	if len(channels) == 0 || len(channels) > 100 || (threadTimestamp != "" && len(channels) != 1) {
		return nil, domain.ErrInvalidFile
	}
	if messagePayloadTooLong("", initialComment) {
		return nil, domain.ErrInvalidMessage
	}
	file, err := m.Store.GetFile(ctx, fileID)
	if err != nil || file.WorkspaceID != workspaceID || file.Uploader != userID || file.Deleted {
		return nil, store.ErrNotFound
	}
	for _, channel := range channels {
		if err := m.requireConversationMembership(ctx, workspaceID, userID, channel); err != nil {
			return nil, err
		}
		conversation, err := m.Store.GetConversation(ctx, channel)
		if err != nil || conversation.WorkspaceID != workspaceID {
			return nil, store.ErrNotFound
		}
		if conversation.Archived {
			return nil, domain.ErrConversationAlreadyArchived
		}
	}
	threadTimestampValue := domain.MessageTimestamp("")
	if threadTimestamp != "" {
		createdAt, parseErr := domain.ParseMessageTimestamp(threadTimestamp)
		if parseErr != nil {
			return nil, domain.ErrInvalidTimestamp
		}
		parent, lookupErr := m.Store.GetMessageByCreatedAt(ctx, channels[0], createdAt)
		if lookupErr != nil || parent.WorkspaceID != workspaceID {
			return nil, store.ErrNotFound
		}
		threadTimestampValue = threadTimestamp
	}
	shared := make([]domain.ConversationID, 0, len(channels))
	for _, channel := range channels {
		if _, err := m.createFileShareMessage(ctx, workspaceID, userID, file, channel, initialComment, threadTimestampValue); err != nil {
			return shared, err
		}
		shared = append(shared, channel)
	}
	return shared, nil
}

func (m Messages) AdminCreateIncomingWebhook(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, appID domain.AppID, conversationID domain.ConversationID, botUserID domain.UserID) (domain.IncomingWebhook, string, error) {
	if strings.TrimSpace(string(appID)) == "" {
		return domain.IncomingWebhook{}, "", domain.ErrInvalidMessage
	}
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
		return domain.IncomingWebhook{}, "", err
	}
	if err := m.authorizeConversation(ctx, workspaceID, actorID, conversationID); err != nil {
		return domain.IncomingWebhook{}, "", err
	}
	installations, err := m.Store.ListAppInstallations(ctx, appID)
	if err != nil {
		return domain.IncomingWebhook{}, "", err
	}
	installed := false
	for _, installation := range installations {
		if installation.WorkspaceID == workspaceID && installation.Enabled {
			installed = true
			break
		}
	}
	if !installed {
		return domain.IncomingWebhook{}, "", store.ErrNotFound
	}
	bot, err := m.Store.GetUser(ctx, botUserID)
	if err != nil || bot.WorkspaceID != workspaceID || bot.Deleted {
		return domain.IncomingWebhook{}, "", store.ErrNotFound
	}
	appBot, err := m.Store.GetBotByApp(ctx, workspaceID, appID)
	if err != nil || appBot.UserID != botUserID || appBot.Deleted {
		return domain.IncomingWebhook{}, "", store.ErrNotFound
	}
	// The generated hook posts as the installed app's bot. Creating a hook that
	// only the administering human can reach produces a URL that can never
	// succeed, and accepting another app's bot user is cross-app impersonation.
	if err := m.requireConversationMembership(ctx, workspaceID, botUserID, conversationID); err != nil {
		return domain.IncomingWebhook{}, "", err
	}
	conversation, err := m.Store.GetConversation(ctx, conversationID)
	if err != nil || conversation.WorkspaceID != workspaceID {
		return domain.IncomingWebhook{}, "", store.ErrNotFound
	}
	if conversation.Archived {
		return domain.IncomingWebhook{}, "", domain.ErrConversationAlreadyArchived
	}
	secret, err := domain.PublicID("whsec_")
	if err != nil {
		return domain.IncomingWebhook{}, "", err
	}
	id, err := domain.NewIncomingWebhookID()
	if err != nil {
		return domain.IncomingWebhook{}, "", err
	}
	value := domain.IncomingWebhook{ID: id, WorkspaceID: workspaceID, AppID: appID, ConversationID: conversationID, UserID: botUserID, SecretHash: domain.HashToken(secret), Enabled: true, CreatedAt: time.Now().UTC()}
	if err := m.Store.CreateIncomingWebhook(ctx, value); err != nil {
		return domain.IncomingWebhook{}, "", err
	}
	return value, secret, nil
}

// IncomingWebhookConfigurationPath is the page where a workspace member
// manages the app that owns a webhook, which is what Slack's
// configuration_url links to.
func IncomingWebhookConfigurationPath(appID domain.AppID) string {
	return "/app/apps/" + url.PathEscape(string(appID))
}

// createInstallIncomingWebhook mints the incoming webhook an install asked for,
// once its code is redeemed. The installer chose the channel at consent and was
// a member of it, so the app's freshly installed bot is added there — the hook
// posts as that bot, and postMessageAs requires the author to be in the channel
// for the post to land. A failure here does not fail the installation: the app
// is installed and the token is valid, so the webhook is simply absent from the
// oauth.v2.access response rather than turning a completed install into an
// error, the same way any post-install step reports a soft failure by its
// absence.
func (m Messages) createInstallIncomingWebhook(ctx context.Context, token domain.OAuthToken) domain.OAuthToken {
	if token.IncomingWebhookChannel == "" || token.AppID == "" || token.WorkspaceID == "" || !slices.Contains(token.Scopes, "incoming-webhook") {
		return token
	}
	// Membership may have been withdrawn after consent but before the
	// callback exchanged the code. A stale grant cannot invite the bot.
	if m.requireConversationMembership(ctx, token.WorkspaceID, token.InstallerID, token.IncomingWebhookChannel) != nil {
		return token
	}
	conversation, err := m.Store.GetConversation(ctx, token.IncomingWebhookChannel)
	if err != nil || conversation.WorkspaceID != token.WorkspaceID || conversation.IsDirectOrGroup() || conversation.Archived {
		return token
	}
	bot, err := m.Store.GetBotByApp(ctx, token.WorkspaceID, token.AppID)
	if err != nil || bot.Deleted || bot.UserID == "" {
		return token
	}
	member, err := m.Store.IsConversationMember(ctx, token.IncomingWebhookChannel, bot.UserID)
	if err != nil {
		return token
	}
	if !member {
		event, eventErr := newEvent(token.WorkspaceID, bot.UserID, events.NewPayload("conversation.member_added",
			events.String("channel_id", string(token.IncomingWebhookChannel)),
			events.String("user_id", string(bot.UserID))), time.Now().UTC())
		if eventErr != nil {
			return token
		}
		if err := m.Store.AddConversationMember(ctx, token.IncomingWebhookChannel, bot.UserID, event); err != nil {
			return token
		}
	}
	secret, err := domain.PublicID("whsec_")
	if err != nil {
		return token
	}
	id, err := domain.NewIncomingWebhookID()
	if err != nil {
		return token
	}
	webhook := domain.IncomingWebhook{ID: id, WorkspaceID: token.WorkspaceID, AppID: token.AppID, ConversationID: token.IncomingWebhookChannel, UserID: bot.UserID, SecretHash: domain.HashToken(secret), Enabled: true, CreatedAt: time.Now().UTC()}
	if err := m.Store.CreateIncomingWebhook(ctx, webhook); err != nil {
		return token
	}
	token.IncomingWebhookID = id
	token.IncomingWebhookChannelName = conversation.Name
	token.IncomingWebhookPath = domain.IncomingWebhookPath(token.WorkspaceID, token.AppID, secret)
	token.IncomingWebhookConfigPath = IncomingWebhookConfigurationPath(token.AppID)
	return token
}

func (m Messages) AdminSetIncomingWebhookEnabled(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, webhookID domain.IncomingWebhookID, enabled bool) error {
	if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
		return err
	}
	return m.setWebhookEnabled(ctx, workspaceID, actorID, webhookID, enabled)
}

func (m Messages) setWebhookEnabled(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, webhookID domain.IncomingWebhookID, enabled bool) error {
	event, err := newEvent(workspaceID, actorID, events.NewPayload("incoming_webhook.enabled", events.String("incoming_webhook_id", string(webhookID)), events.Bool("enabled", enabled)), time.Now().UTC())
	if err != nil {
		return err
	}
	return m.Store.SetIncomingWebhookEnabled(ctx, workspaceID, webhookID, enabled, event)
}

func (m Messages) PostIncomingWebhook(ctx context.Context, workspaceID domain.WorkspaceID, appID domain.AppID, secret, text, blocks string, threadTimestamp domain.MessageTimestamp, idempotencyKey string) (domain.Message, error) {
	return m.PostIncomingWebhookWithAttachments(ctx, workspaceID, appID, secret, domain.IncomingWebhookPost{Text: text, Blocks: blocks, ThreadTimestamp: threadTimestamp, IdempotencyKey: idempotencyKey})
}

// Unfurl attaches link previews to a message.
//
// An app unfurls links in other people's messages, so the authority is
// membership of the conversation (with links:write, which the transport
// checks), not authorship: requiring the author refused every unfurl an app
// was asked to make. Slack also hands an app a link_shared event for a public
// channel its bot has not joined - is_bot_user_member says so - and the app
// answers it with chat.unfurl, so an app that is not a member may unfurl in a
// public channel the links on its own registered unfurl domains, and no
// others. Each key must be a URL the message actually contains - Slack
// answers cannot_unfurl_url otherwise - and a call adds or replaces previews
// per URL, leaving the previews of other URLs in place.
func (m Messages) Unfurl(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, appID domain.AppID, conversation domain.ConversationID, timestamp domain.MessageTimestamp, unfurls map[string]string) (domain.Message, error) {
	if strings.TrimSpace(string(conversation)) == "" {
		return domain.Message{}, domain.ErrInvalidMessage
	}
	claimedDomains, err := m.unfurlAuthority(ctx, workspaceID, userID, appID, conversation)
	if err != nil {
		return domain.Message{}, err
	}
	message, err := m.messageForTimestamp(ctx, workspaceID, userID, conversation, timestamp)
	if err != nil {
		return domain.Message{}, err
	}
	if message.Deleted {
		return domain.Message{}, domain.ErrMessageAlreadyDeleted
	}
	if claimedDomains != nil {
		for link := range unfurls {
			if _, claimed := domain.MatchUnfurlDomain(claimedDomains, strings.TrimSpace(link)); !claimed {
				return domain.Message{}, domain.ErrCannotUnfurlURL
			}
		}
	}
	if messageUnfurlsTooLong(unfurls) {
		return domain.Message{}, domain.ErrInvalidMessage
	}
	normalized, err := domain.NormalizeUnfurls(unfurls)
	if err != nil {
		return domain.Message{}, domain.ErrInvalidMessage
	}
	for link := range normalized {
		if !messageContainsLink(message, link) {
			return domain.Message{}, domain.ErrCannotUnfurlURL
		}
	}
	merged := make(map[string]string, len(message.Unfurls)+len(normalized))
	for link, preview := range message.Unfurls {
		merged[link] = preview
	}
	for link, preview := range normalized {
		merged[link] = preview
	}
	if messageUnfurlsTooLong(merged) {
		return domain.Message{}, domain.ErrInvalidMessage
	}
	previous := message
	message.Unfurls = merged
	// Slack announces an attached unfurl as message_changed, with the message
	// before and after, so the record keeps both bodies as an edit's does.
	event, err := messageMutationEvent(workspaceID, "message.unfurled", message, previous)
	if err != nil {
		return domain.Message{}, err
	}
	if err := m.Store.UpdateMessage(ctx, message, event); err != nil {
		return domain.Message{}, err
	}
	return message, nil
}

// unfurlAuthority decides whether a caller may unfurl links in a
// conversation. A member may unfurl any link the message contains, and the
// result is nil. An app that is not a member may unfurl in a public channel
// only the links on its registered unfurl domains, which are returned; every
// other caller is refused as a non-member.
func (m Messages) unfurlAuthority(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, appID domain.AppID, conversation domain.ConversationID) ([]string, error) {
	refusal := m.requireConversationMembership(ctx, workspaceID, userID, conversation)
	if refusal == nil || !errors.Is(refusal, domain.ErrNotInConversation) || appID == "" {
		return nil, refusal
	}
	target, err := m.Store.GetConversation(ctx, conversation)
	if err != nil {
		return nil, err
	}
	if target.Kind.OrPublic() != domain.ConversationTypePublic {
		return nil, refusal
	}
	domains, err := m.appUnfurlDomains(ctx, appID)
	if err != nil {
		return nil, err
	}
	if len(domains) == 0 {
		return nil, refusal
	}
	return domains, nil
}

// appUnfurlDomains reads the unfurl domains of an app's current manifest.
func (m Messages) appUnfurlDomains(ctx context.Context, appID domain.AppID) ([]string, error) {
	_, revision, err := m.Store.GetApp(ctx, appID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	parsed, problems := appmanifest.Parse(revision.Manifest)
	if len(problems) != 0 {
		return nil, domain.ErrAppInteractionUnavailable
	}
	return parsed.UnfurlDomains, nil
}

// messageContainsLink reports whether a URL appears in a message's text,
// blocks or attachments. Slack's text escapes `&` as `&amp;`, and a JSON
// encoder may escape `/` as `\/`, so both are undone before comparing.
func messageContainsLink(message domain.Message, link string) bool {
	link = strings.TrimSpace(link)
	if link == "" {
		return false
	}
	unescape := strings.NewReplacer("&amp;", "&", `\/`, "/", `\u0026`, "&")
	for _, surface := range []string{message.Text, message.Blocks, message.Attachments} {
		if strings.Contains(unescape.Replace(surface), link) {
			return true
		}
	}
	return false
}

func (m Messages) Update(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversation domain.ConversationID, timestamp domain.MessageTimestamp, text string) (domain.Message, error) {
	return m.UpdateWithBlocksAndAttachments(ctx, workspaceID, userID, conversation, timestamp, text, "", "")
}

func (m Messages) Delete(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversation domain.ConversationID, timestamp domain.MessageTimestamp) (domain.Message, error) {
	message, err := m.messageForMutation(ctx, workspaceID, userID, conversation, timestamp)
	if err != nil {
		return domain.Message{}, err
	}
	if message.Deleted {
		return domain.Message{}, domain.ErrMessageAlreadyDeleted
	}
	previous := message
	message.Deleted = true
	event, err := messageMutationEvent(workspaceID, "message.deleted", message, previous)
	if err != nil {
		return domain.Message{}, err
	}
	// Deleting the message retracts the shares it carried, so every file on it
	// is a candidate for file.unshared. The store journals only the candidates
	// whose share actually ended; see store.Store.DeleteMessage.
	unshares := make([]store.FileUnshare, 0, len(message.Files))
	for _, file := range message.Files {
		unshared := file
		unshared.SharedChannels = slices.DeleteFunc(append([]domain.ConversationID(nil), file.SharedChannels...),
			func(channel domain.ConversationID) bool { return channel == conversation })
		unshareEvent, eventErr := fileEventAt(workspaceID, userID, "file.unshared", unshared, conversation, time.Now().UTC())
		if eventErr != nil {
			return domain.Message{}, eventErr
		}
		unshares = append(unshares, store.FileUnshare{FileID: file.ID, Event: unshareEvent})
	}
	if err := m.Store.DeleteMessage(ctx, message, event, unshares); err != nil {
		return domain.Message{}, err
	}
	return message, nil
}

func (m Messages) messageForMutation(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversation domain.ConversationID, timestamp domain.MessageTimestamp) (domain.Message, error) {
	if strings.TrimSpace(string(conversation)) == "" {
		return domain.Message{}, domain.ErrInvalidMessage
	}
	createdAt, err := domain.ParseMessageTimestamp(timestamp)
	if err != nil {
		return domain.Message{}, domain.ErrInvalidTimestamp
	}
	if err := m.authorizeConversation(ctx, workspaceID, userID, conversation); err != nil {
		return domain.Message{}, err
	}
	message, err := m.Store.GetMessageByCreatedAt(ctx, conversation, createdAt)
	if err != nil || message.WorkspaceID != workspaceID {
		return domain.Message{}, store.ErrNotFound
	}
	if message.AuthorID != userID {
		return domain.Message{}, domain.ErrMessageNotOwned
	}
	return message, nil
}

// newEvent mints an event identifier and builds a durable record from a typed
// payload. Every producer in this package goes through it, so no call site can
// hand a bare identifier to the journal: events.New only accepts an
// events.Payload, which cannot be built from a string.
func newEvent(workspaceID domain.WorkspaceID, actorID domain.UserID, payload events.Payload, createdAt time.Time) (events.Event, error) {
	id, err := domain.NewEventID()
	if err != nil {
		return events.Event{}, err
	}
	return events.New(id, workspaceID, actorID, payload, createdAt)
}

func messageEvent(workspaceID domain.WorkspaceID, topic string, message domain.Message) (events.Event, error) {
	return messageEventAt(workspaceID, topic, message, nil, time.Now().UTC())
}

func messageMutationEvent(workspaceID domain.WorkspaceID, topic string, message, previous domain.Message) (events.Event, error) {
	return messageEventAt(workspaceID, topic, message, &previous, time.Now().UTC())
}

func messageEventAt(workspaceID domain.WorkspaceID, topic string, message domain.Message, previous *domain.Message, createdAt time.Time) (events.Event, error) {
	event, err := newEvent(workspaceID, message.AuthorID, messagePayload(topic, message), createdAt)
	if err != nil {
		return events.Event{}, err
	}
	event.PrivatePayload, err = encodeMessageEventSnapshot(message, previous)
	if err != nil {
		return events.Event{}, err
	}
	return event, nil
}

func fileEventAt(workspaceID domain.WorkspaceID, userID domain.UserID, topic string, file domain.File, channelID domain.ConversationID, createdAt time.Time) (events.Event, error) {
	fields := []events.Field{events.String("file_id", string(file.ID))}
	if channelID != "" {
		fields = append(fields, events.String("channel_id", string(channelID)), events.String("user_id", string(userID)))
	}
	event, err := newEvent(workspaceID, userID, events.NewPayload(topic, fields...), createdAt)
	if err != nil {
		return events.Event{}, err
	}
	event.PrivatePayload, err = encodeFileEventSnapshot(file, channelID, userID)
	if err != nil {
		return events.Event{}, err
	}
	return event, nil
}

// messagePayload deliberately omits the message text. The durable journal is
// read by every workspace member's event stream and by every configured event
// consumer, so the payload carries the identifiers needed to fetch the message
// through an authorized read rather than the content itself.
func messagePayload(topic string, message domain.Message) events.Payload {
	fields := []events.Field{
		events.String("message_id", string(message.ID)),
		events.String("channel_id", string(message.Conversation)),
		events.String("user_id", string(message.AuthorID)),
		events.String("ts", string(domain.NewMessageTimestamp(message.CreatedAt))),
	}
	if message.ThreadTimestamp != "" {
		fields = append(fields, events.String("thread_ts", string(message.ThreadTimestamp)))
	}
	return events.NewPayload(topic, fields...)
}

// userIDDeltas reports which members a new set adds and removes relative to
// the previous one, in the order the sets carry them; Slack's
// subteam_members_changed speaks in deltas, not whole sets.
func userIDDeltas(previous, next []domain.UserID) (added, removed []string) {
	added, removed = []string{}, []string{}
	before := make(map[domain.UserID]struct{}, len(previous))
	for _, id := range previous {
		before[id] = struct{}{}
	}
	after := make(map[domain.UserID]struct{}, len(next))
	for _, id := range next {
		after[id] = struct{}{}
	}
	for _, id := range next {
		if _, existed := before[id]; !existed {
			added = append(added, string(id))
		}
	}
	for _, id := range previous {
		if _, remains := after[id]; !remains {
			removed = append(removed, string(id))
		}
	}
	return added, removed
}

func conversationEvent(workspaceID domain.WorkspaceID, topic string, conversationID domain.ConversationID) (events.Event, error) {
	return newEvent(workspaceID, "", conversationPayload(topic, conversationID), time.Now().UTC())
}

func conversationPayload(topic string, conversationID domain.ConversationID) events.Payload {
	return events.NewPayload(topic, events.String("channel_id", string(conversationID)))
}

// conversationLifecycleEvent snapshots the workspace-visible facts the Slack
// channel lifecycle events carry: the name, the privacy that selects between
// the channel_* and group_* vocabularies, and the acting user. `created` is
// recorded only where the event IS the creation, because the domain
// conversation carries no creation instant of its own.
// conversationNotice builds the message a conversation change posts into the
// conversation — Slack's channel_join, channel_leave, channel_topic,
// channel_purpose and channel_name messages. It is written by the same store
// call as the change it describes, so the two commit together.
//
// The text is the Slack phrasing, with the actor as a mention the client
// resolves like any other: the notice is an ordinary durable message that
// happens to carry a subtype, not a second rendering path.
func conversationNotice(workspaceID domain.WorkspaceID, conversationID domain.ConversationID, actorID domain.UserID, subtype domain.MessageSubtype, notice domain.ChannelNotice) (domain.Message, error) {
	id, err := domain.NewMessageID()
	if err != nil {
		return domain.Message{}, err
	}
	text, ok := domain.ChannelNoticeText(subtype, actorID, notice)
	if !ok {
		return domain.Message{}, domain.ErrInvalidMessage
	}
	return domain.Message{
		ID: id, WorkspaceID: workspaceID, Conversation: conversationID, AuthorID: actorID,
		Text: text, Subtype: subtype, CreatedAt: domain.MessageInstant(time.Now()),
		// Normalized exactly as a composed message is, so the two storage
		// profiles cannot disagree about what an empty attachment list is.
		Attachments: "[]",
	}, nil
}

func conversationLifecycleEvent(workspaceID domain.WorkspaceID, topic string, conversation domain.Conversation, actorID domain.UserID) (events.Event, error) {
	now := time.Now().UTC()
	fields := []events.Field{
		events.String("channel_id", string(conversation.ID)),
		events.String("name", conversation.Name),
		events.Bool("is_private", conversation.PrivateFlag()),
	}
	if conversation.Kind == domain.ConversationTypeMPIM {
		fields = append(fields, events.Bool("is_mpim", true))
	}
	if topic == "conversation.created" || topic == "conversation.direct_created" {
		created := conversation.Created
		if created.IsZero() {
			created = now
		}
		fields = append(fields, events.Int("created", created.Unix()))
	}
	if actorID != "" {
		fields = append(fields, events.String("user_id", string(actorID)))
	}
	return newEvent(workspaceID, actorID, events.NewPayload(topic, fields...), now)
}

// subteamJSON renders the subteam object the subteam_* events carry, in the
// field vocabulary usergroups.* responses already use.
func subteamJSON(group domain.UserGroup) (string, error) {
	object := map[string]any{
		"id":           group.ID,
		"team_id":      group.WorkspaceID,
		"is_usergroup": true,
		"name":         group.Name,
		"handle":       group.Handle,
		"description":  group.Description,
		"date_create":  group.CreatedAt.Unix(),
		"date_update":  group.UpdatedAt.Unix(),
		"created_by":   group.Creator,
		"updated_by":   group.UpdatedBy,
		"user_count":   len(group.Users),
	}
	if !group.DeletedAt.IsZero() {
		object["date_delete"] = group.DeletedAt.Unix()
	}
	encoded, err := json.Marshal(object)
	return string(encoded), err
}

func userGroupEventPayload(topic string, group domain.UserGroup, extra ...events.Field) (events.Payload, error) {
	encoded, err := subteamJSON(group)
	if err != nil {
		return events.Payload{}, err
	}
	fields := append([]events.Field{
		events.String("usergroup_id", string(group.ID)),
		events.String("team_id", string(group.WorkspaceID)),
		events.String("handle", group.Handle),
		events.JSON("subteam", encoded),
	}, extra...)
	return events.NewPayload(topic, fields...), nil
}

// dndEventPayload snapshots the dnd_status fields the dnd_updated event
// carries, mirroring the dnd.info response vocabulary.
func dndEventPayload(topic string, userID domain.UserID, value domain.DoNotDisturb, now time.Time) events.Payload {
	fields := []events.Field{
		events.String("user_id", string(userID)),
		events.Bool("dnd_enabled", value.Enabled),
		events.Bool("snooze_enabled", value.SnoozeEnabled(now)),
	}
	if !value.NextStartAt.IsZero() {
		fields = append(fields, events.Int("next_dnd_start_ts", value.NextStartAt.Unix()))
	}
	if !value.NextEndAt.IsZero() {
		fields = append(fields, events.Int("next_dnd_end_ts", value.NextEndAt.Unix()))
	}
	if value.SnoozeEnabled(now) {
		fields = append(fields, events.Int("snooze_endtime", value.SnoozeUntil.Unix()))
	}
	return events.NewPayload(topic, fields...)
}

func (m Messages) authorizeConversation(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversationID domain.ConversationID) error {
	conversation, err := m.Store.GetConversation(ctx, conversationID)
	if err != nil || conversation.WorkspaceID != workspaceID {
		return store.ErrNotFound
	}
	user, err := m.Store.GetUser(ctx, userID)
	if err != nil || user.WorkspaceID != workspaceID || user.Deleted {
		return store.ErrNotFound
	}
	if conversation.PrivateFlag() {
		member, err := m.Store.IsConversationMember(ctx, conversationID, userID)
		if err != nil || !member {
			return store.ErrNotFound
		}
		if err := m.authorizeConversationAccessGroups(ctx, workspaceID, userID, conversationID); err != nil {
			return err
		}
	}
	return nil
}

// requireConversationMembership is authorizeConversation plus the membership a
// public channel does not require for a read.
//
// It is the check for an operation that acts on a conversation AS one of its
// members: posting into it, renaming it, changing its topic or purpose,
// inviting, kicking, leaving, marking it read. Those are exactly the operations
// whose pinned enums declare `not_in_channel`; see ErrNotInConversation.
// PostingPermissions reports what the member may post in a conversation they
// belong to, by the rule a send is judged against, so a client can withhold a
// composer the send would refuse rather than refuse what was typed.
func (m Messages) PostingPermissions(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversationID domain.ConversationID) (domain.PostingPermissions, error) {
	if err := m.requireConversationMembership(ctx, workspaceID, userID, conversationID); err != nil {
		return domain.PostingPermissions{}, err
	}
	target, err := m.Store.GetConversation(ctx, conversationID)
	if err != nil {
		return domain.PostingPermissions{}, err
	}
	return m.memberPostingPermissions(ctx, workspaceID, userID, target)
}

// A broadcast reaches both the thread and the channel. A member allowed
// to reply in a read-only channel may still only post inside the thread.
func (m Messages) requirePostingPermission(ctx context.Context, workspace domain.WorkspaceID, user domain.UserID, target domain.Conversation, thread domain.MessageTimestamp, broadcast bool) error {
	permissions, err := m.memberPostingPermissions(ctx, workspace, user, target)
	if err != nil {
		return err
	}
	if (thread != "" && !permissions.Replies) || ((thread == "" || broadcast) && !permissions.Messages) {
		return domain.ErrConversationPostingRestricted
	}
	return nil
}

// memberPostingPermissions applies a channel's posting preferences to a
// member. They restrict only a member posting to a channel: direct and group
// messages carry no such preference, and an app posting with its own identity
// is governed by its installation, not by a member class. who-may-post judges
// a new message and who-may-reply a thread reply, so a channel can restrict
// new conversation while leaving its threads open.
func (m Messages) memberPostingPermissions(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, target domain.Conversation) (domain.PostingPermissions, error) {
	if target.IsDirectOrGroup() {
		return domain.PostingPermissions{Messages: true, Replies: true}, nil
	}
	membership, err := m.activeWorkspaceMembership(ctx, workspaceID, userID)
	if err != nil {
		return domain.PostingPermissions{}, err
	}
	prefs, err := m.Store.GetConversationPrefs(ctx, target.ID)
	if err != nil {
		return domain.PostingPermissions{}, err
	}
	return domain.PostingPermissions{Messages: prefs.WhoCanPost.Permits(membership), Replies: prefs.CanThread.Permits(membership)}, nil
}

func (m Messages) requireConversationMembership(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversationID domain.ConversationID) error {
	if err := m.authorizeConversation(ctx, workspaceID, userID, conversationID); err != nil {
		return err
	}
	member, err := m.Store.IsConversationMember(ctx, conversationID, userID)
	if err != nil {
		return err
	}
	if !member {
		return domain.ErrNotInConversation
	}
	return nil
}

// authorizeConversationAccessGroups enforces the restriction
// admin.conversations.restrictAccess.addGroup writes.
//
// The grants had a writer and a lister and no reader: an operator could restrict
// a private channel to a user group, the API answered ok, the restriction read
// back — and nothing consulted it, so membership alone still decided. That is
// the same defect the list and canvas access grants had, left in place one file
// over, and it is worse than an absent feature because the operator believes a
// control exists.
//
// When a private conversation names access groups, a member must additionally
// belong to one of them. An empty set restricts nothing, which is the state
// every conversation starts in.
func (m Messages) authorizeConversationAccessGroups(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversationID domain.ConversationID) error {
	groups, err := m.Store.ListConversationAccessGroups(ctx, workspaceID, conversationID)
	if err != nil {
		return err
	}
	if len(groups) == 0 {
		return nil
	}
	for _, groupID := range groups {
		group, err := m.Store.GetUserGroup(ctx, workspaceID, groupID)
		if err != nil {
			// A restriction naming a group that can no longer be read must not
			// resolve to "unrestricted": a deleted or unreadable group withholds
			// access rather than granting it.
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			return err
		}
		if !group.Enabled {
			continue
		}
		for _, member := range group.Users {
			if member == userID {
				return nil
			}
		}
	}
	return store.ErrNotFound
}

// activeWorkspaceMembership resolves the durable membership an authority
// decision is made from. It is the single place membership is established, so
// authorizeWorkspace, requireWorkspaceAdmin and WorkspaceMembership cannot
// disagree about what "belongs to this workspace" means.
//
// A user who is absent, deleted, in another workspace, or whose membership is
// inactive is indistinguishable from a user who does not exist: the caller has
// proved nothing about this workspace, so it learns nothing about it.
// refuseGuest is the one place that answers "may a guest do this themselves?".
//
// Guests reach channels by being added to them, never by naming one: a
// single-channel guest belongs to the one channel they were invited to, and a
// multi-channel guest to the ones members put them in. Neither browses the
// workspace. Creating and joining both let a guest reach a channel nobody
// invited them to, so both ask here rather than each growing its own rule.
func (m Messages) refuseGuest(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID) error {
	membership, err := m.activeWorkspaceMembership(ctx, workspaceID, userID)
	if err != nil {
		return err
	}
	switch {
	case membership.UltraRestricted:
		return domain.ErrUserIsUltraRestricted
	case membership.Restricted:
		return domain.ErrUserIsRestricted
	}
	return nil
}

func (m Messages) activeWorkspaceMembership(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID) (domain.WorkspaceMembership, error) {
	if _, err := m.Store.GetWorkspace(ctx, workspaceID); err != nil {
		return domain.WorkspaceMembership{}, err
	}
	user, err := m.Store.GetUser(ctx, userID)
	if err != nil || user.WorkspaceID != workspaceID || user.Deleted {
		return domain.WorkspaceMembership{}, store.ErrNotFound
	}
	membership, err := m.Store.GetWorkspaceMembership(ctx, workspaceID, userID)
	if err != nil || !membership.Active {
		return domain.WorkspaceMembership{}, store.ErrNotFound
	}
	return membership, nil
}

// authorizeWorkspace admits any active member of the workspace. It is the check
// for an operation whose authority is "you work here": reading the directory,
// posting, managing your own profile.
//
// It is NOT the check for an operation that acts on the workspace itself or on
// another member. Those use requireWorkspaceAdmin.
func (m Messages) authorizeWorkspace(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID) error {
	_, err := m.activeWorkspaceMembership(ctx, workspaceID, userID)
	return err
}

// requireWorkspaceAdmin admits only an active administrator or owner.
//
// Every administrative method used to call authorizeWorkspace, which verifies
// workspace MEMBERSHIP and not ROLE. A plain member holding admin.users:write —
// which a browser session used to be minted with unconditionally — could
// therefore call SetUserRole on their own user and become an owner. The role, not
// the scope set on a token, is the authority: a scope list is a snapshot taken
// when a credential was minted, and the role is the current state of the
// workspace.
//
// The refusal is ErrNotWorkspaceAdmin for a member and store.ErrNotFound for a
// non-member, so a caller cannot use the distinction to probe a workspace it has
// no membership in.
func (m Messages) requireWorkspaceAdmin(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID) error {
	membership, err := m.activeWorkspaceMembership(ctx, workspaceID, actorID)
	if err != nil {
		return err
	}
	if membership.Role != domain.WorkspaceRoleAdmin && membership.Role != domain.WorkspaceRoleOwner {
		return domain.ErrNotWorkspaceAdmin
	}
	return nil
}

// WorkspaceMembership reads one membership row: the target's role and whether it
// is active.
//
// Authority: an actor may always read their OWN membership, because it is a fact
// about themselves that every signed-in surface needs (the browser shell derives
// its own capability display from it, and the login path derives the scopes of
// the session it is about to mint). Reading SOMEONE ELSE's membership is an
// administrative read and requires requireWorkspaceAdmin.
//
// It replaces a loop that paged the entire workspace through AdminListUsers to
// find one row, which was both an administrative read performed on behalf of a
// plain member and O(workspace) work for an O(1) question.
func (m Messages) WorkspaceMembership(ctx context.Context, workspaceID domain.WorkspaceID, actorID domain.UserID, targetID domain.UserID) (domain.WorkspaceMembership, error) {
	if actorID != targetID {
		if err := m.requireWorkspaceAdmin(ctx, workspaceID, actorID); err != nil {
			return domain.WorkspaceMembership{}, err
		}
	}
	return m.activeWorkspaceMembership(ctx, workspaceID, targetID)
}

// ProvisionExternalUser creates the local user an external identity provider has
// just asserted, during that user's first sign-in.
//
// This method carries NO end-user authority check BY DESIGN, and it must stay
// that way: there is no actor to check. The user being provisioned has no local
// account yet and the signing-in browser holds no session, so passing any actor
// would mean naming an unrelated identity and calling its authority the caller's
// own — which is exactly the defect that let a lookup identity seeded as a plain
// member drive AdminCreateUser.
//
// The authority behind a call is therefore the provider assertion, and the caller
// MUST have verified that assertion before calling: a signature, issuer,
// audience and nonce that all validated, and an email address the provider
// asserts as verified. internal/web/identity.go is the only caller and does both
// before reaching here.
//
// It is not exposed on the Slack HTTP surface and must never be; a caller able to
// name an email address and a role would otherwise mint an administrator. In the
// distributed composition it crosses the chat gRPC boundary, which requires a
// mutually authenticated TLS 1.3 connection (cmd/chatd/main.go configures
// tls.RequireAndVerifyClientCert), so the only reachable callers are peers
// holding a client certificate this deployment issued.
func (m Messages) ProvisionExternalUser(ctx context.Context, workspaceID domain.WorkspaceID, email, realName string, role domain.WorkspaceRole) (domain.User, error) {
	if _, err := m.Store.GetWorkspace(ctx, workspaceID); err != nil {
		return domain.User{}, err
	}
	return m.createWorkspaceUser(ctx, workspaceID, "", email, realName, role)
}

// SynchronizeExternalUserRole writes through the workspace role an external
// identity provider asserts for a user, during that user's sign-in.
//
// This method carries NO end-user authority check BY DESIGN. The provider's role
// claim is authoritative for a federated workspace, and the user it describes is
// signing in with no session yet, so there is no actor whose authority could be
// checked. Running the write as the signing-in member instead would mean letting
// a member change a role, which is the defect ErrNotWorkspaceAdmin exists to
// remove; running it as a seeded "lookup" identity would mean making that
// identity an administrator, which re-opens the same hole through a different
// door.
//
// The caller MUST therefore have verified the provider assertion the role came
// from before calling. internal/web/identity.go is the only caller: it reaches
// here only after the OpenID Connect ID token verified and the userinfo subject
// matched the token subject.
//
// It is not exposed on the Slack HTTP surface and must never be. In the
// distributed composition it crosses the chat gRPC boundary, which requires a
// mutually authenticated TLS 1.3 connection (cmd/chatd/main.go configures
// tls.RequireAndVerifyClientCert).
func (m Messages) SynchronizeExternalUserRole(ctx context.Context, workspaceID domain.WorkspaceID, targetID domain.UserID, role domain.WorkspaceRole) error {
	// An identity provider may describe a member or an administrator. It may not
	// appoint an owner: ownership is the authority that decides who administers
	// the workspace, and it must not be assignable by an external claim or by
	// anyone who can reach the internal boundary. createWorkspaceUser already
	// refused Owner for the same reason; this path did not, so the two
	// provisioning routes disagreed about the same concept.
	if role != domain.WorkspaceRoleMember && role != domain.WorkspaceRoleAdmin {
		return domain.ErrInvalidWorkspace
	}
	if _, err := m.Store.GetWorkspace(ctx, workspaceID); err != nil {
		return err
	}
	// Ownership is a local concept the provider cannot express: its role claim
	// distinguishes a member from an administrator and says nothing about who
	// owns the workspace. Writing the claim through unconditionally therefore
	// DEMOTED an owner every time they signed in, and because only an owner may
	// confer ownership, demoting the last one is unrecoverable — the workspace
	// would be left permanently unadministrable by its own owner logging in.
	//
	// An existing owner keeps their role; the claim still governs the member and
	// administrator distinction for everyone else.
	membership, err := m.Store.GetWorkspaceMembership(ctx, workspaceID, targetID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if err == nil && membership.Role == domain.WorkspaceRoleOwner {
		return nil
	}
	return m.setWorkspaceRole(ctx, workspaceID, "", targetID, role, false)
}

func (m Messages) PostWithBlocks(ctx context.Context, workspaceID domain.WorkspaceID, authorID domain.UserID, conversation domain.ConversationID, text, blocks string, threadTimestamp domain.MessageTimestamp, idempotencyKey string) (domain.Message, error) {
	return m.PostWithBlocksAndAttachments(ctx, workspaceID, authorID, conversation, text, blocks, "", threadTimestamp, idempotencyKey, "")
}

func (m Messages) UpdateWithBlocks(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversation domain.ConversationID, timestamp domain.MessageTimestamp, text, blocks string) (domain.Message, error) {
	return m.UpdateWithBlocksAndAttachments(ctx, workspaceID, userID, conversation, timestamp, text, blocks, "")
}

func (m Messages) ScheduleMessageWithBlocks(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, channel domain.ConversationID, text, blocks string, postAt time.Time) (domain.ScheduledMessage, error) {
	return m.ScheduleMessageWithBlocksAndAttachments(ctx, workspaceID, userID, channel, text, blocks, "", postAt)
}

func (m Messages) PostEphemeralWithBlocks(ctx context.Context, workspaceID domain.WorkspaceID, authorID domain.UserID, conversation domain.ConversationID, recipientID domain.UserID, text, blocks string) (domain.EphemeralMessage, error) {
	return m.PostEphemeralWithBlocksAndAttachments(ctx, workspaceID, authorID, conversation, recipientID, text, blocks, "", "", "", domain.EphemeralPresentation{})
}

func (m Messages) ScheduleMessageWithBlocksAndAttachments(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, channel domain.ConversationID, text, blocks, attachments string, postAt time.Time) (domain.ScheduledMessage, error) {
	return m.ScheduleMessageAs(ctx, workspaceID, userID, domain.ScheduledMessageRequest{
		Channel:        channel,
		Text:           text,
		Blocks:         blocks,
		Attachments:    attachments,
		PostAt:         postAt,
		CredentialHash: domain.InternalScheduledCredential(workspaceID, userID),
	})
}

func (m Messages) ScheduleMessageAs(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, request domain.ScheduledMessageRequest) (domain.ScheduledMessage, error) {
	channel := request.Channel
	if err := m.requireConversationMembership(ctx, workspaceID, userID, channel); err != nil {
		return domain.ScheduledMessage{}, err
	}
	text := strings.TrimSpace(request.Text)
	if request.CredentialHash == "" || messagePayloadTooLong(request.Blocks, request.Attachments) {
		return domain.ScheduledMessage{}, domain.ErrInvalidMessage
	}
	fileAttachments, fileErr := m.normalizeComposerAttachments(ctx, workspaceID, userID, request.FileAttachments)
	if fileErr != nil {
		return domain.ScheduledMessage{}, fileErr
	}
	normalizedBlocks, err := domain.NormalizeBlocks([]byte(request.Blocks))
	normalizedAttachments, attachmentErr := domain.NormalizeAttachments([]byte(request.Attachments))
	if err != nil || attachmentErr != nil || (text == "" && normalizedBlocks == "" && normalizedAttachments == "" && len(fileAttachments) == 0) || messageTextTooLong(text) || request.PostAt.IsZero() {
		return domain.ScheduledMessage{}, domain.ErrInvalidMessage
	}
	if err := validateMessageBlocks(normalizedBlocks); err != nil {
		return domain.ScheduledMessage{}, err
	}
	metadata := ""
	if strings.TrimSpace(request.Metadata) != "" {
		if request.AppID == "" {
			return domain.ScheduledMessage{}, domain.ErrInvalidMessage
		}
		metadata, err = normalizeMessageMetadata(request.Metadata)
		if err != nil {
			return domain.ScheduledMessage{}, domain.ErrInvalidMessage
		}
	}
	streamState, broadcast, err := normalizeScheduledMessageState(request.StreamState, text, normalizedBlocks, request.ThreadTimestamp)
	if err != nil {
		return domain.ScheduledMessage{}, err
	}
	if len(fileAttachments) != 0 && (normalizedAttachments != "" || request.AppID != "" || request.BotID != "" || metadata != "" || (streamState != "" && streamState != scheduledReplyBroadcastState)) {
		// Hosted composer files are a private first-party contract. Slack's
		// published schedule API uses "attachments" for structured message
		// attachments and exposes no hosted file-id parameter, so app-authored
		// payload extensions must not be silently combined with this seam. The
		// composer's own "Also send to" on a thread reply is the one state a
		// reply with files carries.
		return domain.ScheduledMessage{}, domain.ErrInvalidMessage
	}
	now := time.Now().UTC()
	// Slack's post_at contract is whole Unix seconds, and the SQL schema stores
	// that precision. Normalize before quota bucketing and cursor construction so
	// local memory composition cannot order the same request differently.
	postAt := time.Unix(request.PostAt.UTC().Unix(), 0).UTC()
	if !postAt.After(now) {
		return domain.ScheduledMessage{}, domain.ErrScheduledTimeInPast
	}
	if postAt.After(now.Add(120 * 24 * time.Hour)) {
		return domain.ScheduledMessage{}, domain.ErrScheduledTimeTooFar
	}
	target, err := m.Store.GetConversation(ctx, channel)
	if err != nil || target.WorkspaceID != workspaceID {
		return domain.ScheduledMessage{}, store.ErrNotFound
	}
	if target.Archived {
		return domain.ScheduledMessage{}, domain.ErrConversationAlreadyArchived
	}
	if request.AppID == "" {
		if err := m.requirePostingPermission(ctx, workspaceID, userID, target, request.ThreadTimestamp, broadcast); err != nil {
			return domain.ScheduledMessage{}, err
		}
	}
	if request.ThreadTimestamp != "" {
		createdAt, parseErr := domain.ParseMessageTimestamp(request.ThreadTimestamp)
		if parseErr != nil {
			return domain.ScheduledMessage{}, domain.ErrInvalidTimestamp
		}
		parent, parentErr := m.Store.GetMessageByCreatedAt(ctx, channel, createdAt)
		if parentErr != nil || parent.WorkspaceID != workspaceID {
			return domain.ScheduledMessage{}, store.ErrNotFound
		}
	}
	id, err := domain.NewScheduledMessageID()
	if err != nil {
		return domain.ScheduledMessage{}, err
	}
	value := domain.ScheduledMessage{
		WorkspaceID: workspaceID, ID: id, Channel: channel, Author: userID,
		AppID: request.AppID, BotID: request.BotID, CredentialHash: request.CredentialHash,
		Text: text, Blocks: normalizedBlocks, Attachments: normalizedAttachments, Metadata: metadata, StreamState: streamState,
		ThreadTimestamp: request.ThreadTimestamp, PostAt: postAt, CreatedAt: now, FileAttachments: fileAttachments,
	}
	event, err := newEvent(workspaceID, userID, events.NewPayload("message.scheduled", events.String("scheduled_message_id", string(id)), events.String("channel_id", string(channel)), events.String("post_at", string(domain.NewMessageTimestamp(value.PostAt)))), now)
	if err != nil {
		return domain.ScheduledMessage{}, err
	}
	if err := m.Store.CreateScheduledMessageWithinLimit(ctx, value, 5*time.Minute, 30, event); err != nil {
		if errors.Is(err, store.ErrScheduledMessageLimit) {
			return domain.ScheduledMessage{}, domain.ErrScheduledTooMany
		}
		return domain.ScheduledMessage{}, err
	}
	return value, nil
}

// ScheduledMessagePostRequest reconstructs the exact message mutation stored at
// scheduling time. The scheduler and the first-party "send now" path share this
// conversion so options cannot disappear merely because delivery is deferred.
func ScheduledMessagePostRequest(value domain.ScheduledMessage) (domain.MessagePostRequest, error) {
	var state domain.MessageStreamState
	if value.StreamState != "" {
		if err := json.Unmarshal([]byte(value.StreamState), &state); err != nil {
			return domain.MessagePostRequest{}, domain.ErrInvalidMessage
		}
	}
	return domain.MessagePostRequest{
		Conversation: value.Channel, Text: value.Text, Blocks: value.Blocks, Attachments: value.Attachments,
		Metadata: value.Metadata, ThreadTimestamp: value.ThreadTimestamp, IdempotencyKey: string(value.ID),
		AppID: value.AppID, MarkdownText: state.MarkdownText, ReplyBroadcast: state.ReplyBroadcast,
		Parse: state.Parse, MrkdwnDisabled: state.MrkdwnDisabled, LinkNames: state.LinkNames,
		UnfurlLinks: state.UnfurlLinks, UnfurlMedia: state.UnfurlMedia,
		Username: state.Username, IconEmoji: state.IconEmoji, IconURL: state.IconURL,
		// A bot's scheduled message is delivered as that bot, so it carries
		// bot_id like a message the bot posted directly.
		BotID: value.BotID,
	}, nil
}

// PostScheduledMessage is the one deferred-delivery path shared by the worker
// and first-party "Send now". The canonical pending record is loaded from the
// repository rather than trusted from an internal caller. For composer files,
// upload completion, every file share, the message, Activity/outbox effects,
// and the scheduled ID's idempotency record commit in one transaction.
func (m Messages) PostScheduledMessage(ctx context.Context, workspaceID domain.WorkspaceID, id domain.ScheduledMessageID) (domain.Message, error) {
	value, err := m.Store.GetScheduledMessage(ctx, workspaceID, id)
	if err != nil {
		return domain.Message{}, err
	}
	request, err := ScheduledMessagePostRequest(value)
	if err != nil {
		return domain.Message{}, err
	}
	if len(value.FileAttachments) == 0 {
		return m.postMessageAs(ctx, value.WorkspaceID, value.Author, request, value.ID)
	}
	completions := make([]domain.ExternalUploadCompletion, 0, len(value.FileAttachments))
	for _, attachment := range value.FileAttachments {
		completions = append(completions, domain.ExternalUploadCompletion{ID: attachment.UploadID, Title: attachment.Title})
	}
	_, err = m.completeExternalUploads(ctx, value.WorkspaceID, value.Author, completions, []domain.ConversationID{value.Channel}, value.Text, value.Blocks, value.ThreadTimestamp, request.ReplyBroadcast, string(value.ID))
	if err != nil {
		return domain.Message{}, err
	}
	return m.Store.GetIdempotentMessage(ctx, value.WorkspaceID, value.Author, string(value.ID))
}

// scheduledReplyBroadcastState is the normalized state of a scheduled thread
// reply that is also sent to its channel, and nothing else: the same
// encoding normalizeScheduledMessageState produces for it.
var scheduledReplyBroadcastState = func() string {
	encoded, err := json.Marshal(domain.MessageStreamState{ReplyBroadcast: true})
	if err != nil {
		panic(err)
	}
	return string(encoded)
}()

func normalizeScheduledMessageState(raw, text, blocks string, threadTimestamp domain.MessageTimestamp) (string, bool, error) {
	if strings.TrimSpace(raw) == "" {
		return "", false, nil
	}
	var state domain.MessageStreamState
	if err := json.Unmarshal([]byte(raw), &state); err != nil {
		return "", false, domain.ErrInvalidMessage
	}
	if state.Active || state.TaskDisplayMode != "" || state.BotID != "" || state.PlanTitle != "" ||
		len(state.Tasks) != 0 || len(state.ChunkBlocks) != 0 || len(state.Warnings) != 0 ||
		(state.MarkdownText && blocks != "") || (state.MarkdownText && utf8.RuneCountInString(text) > 12000) ||
		(state.ReplyBroadcast && threadTimestamp == "") ||
		(state.Parse != "" && state.Parse != "none" && state.Parse != "full") ||
		utf8.RuneCountInString(state.Username) > 80 ||
		(state.IconURL != "" && !validMessageIconURL(state.IconURL)) ||
		(state.IconEmoji != "" && (!strings.HasPrefix(state.IconEmoji, ":") || !strings.HasSuffix(state.IconEmoji, ":"))) {
		return "", false, domain.ErrInvalidMessage
	}
	encoded, err := json.Marshal(state)
	if err != nil {
		return "", false, err
	}
	if string(encoded) == "{}" {
		return "", false, nil
	}
	return string(encoded), state.ReplyBroadcast, nil
}

// PostEphemeralWithBlocksAndAttachments is chat.postEphemeral. presentation
// is its link_names, markdown_text, parse and custom identity, each applied
// and validated as chat.postMessage applies and validates it.
func (m Messages) PostEphemeralWithBlocksAndAttachments(ctx context.Context, workspaceID domain.WorkspaceID, authorID domain.UserID, conversation domain.ConversationID, recipientID domain.UserID, text, blocks, attachments string, appID domain.AppID, threadTimestamp domain.MessageTimestamp, presentation domain.EphemeralPresentation) (domain.EphemeralMessage, error) {
	return m.postEphemeralWithBlocksAndAttachments(ctx, workspaceID, authorID, conversation, recipientID, text, blocks, attachments, appID, "", threadTimestamp, presentation)
}

func (m Messages) postEphemeralWithBlocksAndAttachments(ctx context.Context, workspaceID domain.WorkspaceID, authorID domain.UserID, conversation domain.ConversationID, recipientID domain.UserID, text, blocks, attachments string, appID domain.AppID, idempotencyKey string, threadTimestamp domain.MessageTimestamp, presentation domain.EphemeralPresentation) (domain.EphemeralMessage, error) {
	if err := m.authorizeConversation(ctx, workspaceID, authorID, conversation); err != nil {
		return domain.EphemeralMessage{}, err
	}
	// A custom identity belongs to an app, as on chat.postMessage, where
	// the handler also requires chat:write.customize.
	if (presentation.MarkdownText && utf8.RuneCountInString(text) > 12000) ||
		(presentation.Parse != "" && presentation.Parse != "none" && presentation.Parse != "full") ||
		((presentation.Username != "" || presentation.IconEmoji != "" || presentation.IconURL != "") && appID == "") ||
		!validMessageAuthorship(presentation.Username, presentation.IconEmoji, presentation.IconURL) {
		return domain.EphemeralMessage{}, domain.ErrInvalidEphemeral
	}
	streamState, err := encodePresentation(domain.MessageStreamState{
		Username: presentation.Username, IconEmoji: presentation.IconEmoji, IconURL: presentation.IconURL,
		MarkdownText: presentation.MarkdownText, Parse: presentation.Parse, LinkNames: presentation.LinkNames,
	})
	if err != nil {
		return domain.EphemeralMessage{}, err
	}
	text = strings.TrimSpace(text)
	// link_names does not apply to markdown_text, which is not Slack markup.
	if presentation.LinkNames && !presentation.MarkdownText {
		linked, err := m.linkMessageNames(ctx, workspaceID, authorID, text)
		if err != nil {
			return domain.EphemeralMessage{}, err
		}
		text = linked
	}
	if messagePayloadTooLong(blocks, attachments) {
		return domain.EphemeralMessage{}, domain.ErrInvalidEphemeral
	}
	normalizedBlocks, err := domain.NormalizeBlocks([]byte(blocks))
	normalizedAttachments, attachmentErr := domain.NormalizeAttachments([]byte(attachments))
	if conversation == "" || recipientID == "" || (text == "" && domain.NoStructuredContent(normalizedBlocks) && domain.NoStructuredContent(normalizedAttachments)) || messageTextTooLong(text) || err != nil || attachmentErr != nil {
		return domain.EphemeralMessage{}, domain.ErrInvalidEphemeral
	}
	if err := validateMessageBlocks(normalizedBlocks); err != nil {
		return domain.EphemeralMessage{}, err
	}
	// Slack names one outcome for a recipient who cannot see the message —
	// user_not_in_channel — whether they are outside the channel or not a
	// member of the workspace at all. Reporting store.ErrNotFound sent the
	// caller looking for a missing channel.
	recipient, err := m.Store.GetUser(ctx, recipientID)
	if err != nil || recipient.WorkspaceID != workspaceID || recipient.Deleted {
		return domain.EphemeralMessage{}, domain.ErrRecipientNotInConversation
	}
	isMember, err := m.Store.IsConversationMember(ctx, conversation, recipientID)
	if err != nil {
		return domain.EphemeralMessage{}, err
	}
	if !isMember {
		return domain.EphemeralMessage{}, domain.ErrRecipientNotInConversation
	}
	if threadTimestamp != "" {
		createdAt, err := domain.ParseMessageTimestamp(threadTimestamp)
		if err != nil {
			return domain.EphemeralMessage{}, domain.ErrInvalidTimestamp
		}
		parent, err := m.Store.GetMessageByCreatedAt(ctx, conversation, createdAt)
		if err != nil || parent.WorkspaceID != workspaceID || parent.Deleted {
			return domain.EphemeralMessage{}, domain.ErrThreadNotFound
		}
		// One level deep, as for a posted reply.
		threadTimestamp = domain.NewMessageTimestamp(parent.CreatedAt)
		if parent.ThreadTimestamp != "" {
			threadTimestamp = parent.ThreadTimestamp
		}
	}
	var id domain.MessageID
	if idempotencyKey == "" {
		id, err = domain.NewMessageID()
		if err != nil {
			return domain.EphemeralMessage{}, err
		}
	} else {
		// Ephemeral messages do not use the ordinary message idempotency table,
		// because they are recipient-scoped and never enter channel history.
		// A stable identifier gives a retried Socket Mode acknowledgement the
		// same atomic insert boundary in both stores.
		id = domain.MessageID("msg_ephemeral_" + domain.HashToken(
			string(workspaceID) + "\x00" + string(authorID) + "\x00" + string(conversation) + "\x00" +
				string(recipientID) + "\x00" + string(appID) + "\x00" + idempotencyKey,
		)[:40])
	}
	now := domain.MessageInstant(time.Now().UTC())
	value := domain.EphemeralMessage{ID: id, WorkspaceID: workspaceID, Conversation: conversation, AuthorID: authorID, AppID: appID, RecipientID: recipientID, Text: text, Blocks: normalizedBlocks, Attachments: normalizedAttachments, Timestamp: domain.NewMessageTimestamp(now), ThreadTimestamp: threadTimestamp, StreamState: streamState, CreatedAt: now}
	if err := m.createEphemeralMessage(ctx, value); err != nil {
		if idempotencyKey != "" && errors.Is(err, store.ErrAlreadyExists) {
			return value, nil
		}
		return domain.EphemeralMessage{}, err
	}
	return value, nil
}

// createEphemeralMessage stores an ephemeral message with the event that
// carries it to its one recipient.
func (m Messages) createEphemeralMessage(ctx context.Context, value domain.EphemeralMessage) error {
	// user_id names the single recipient. Every consumer that fans this record
	// out has to filter on it, which is why it is a first-class payload field.
	payload := events.NewPayload(events.EphemeralMessageTopic,
		events.String("workspace_id", string(value.WorkspaceID)),
		events.String("channel_id", string(value.Conversation)),
		events.String("author_id", string(value.AuthorID)),
		events.String("app_id", string(value.AppID)),
		events.String("user_id", string(value.RecipientID)),
		events.String("text", value.Text),
		events.String("blocks", value.Blocks),
		events.String("attachments", value.Attachments),
		events.String("ts", string(value.Timestamp)),
		events.String("thread_ts", string(value.ThreadTimestamp)),
	)
	event, err := newEvent(value.WorkspaceID, value.AuthorID, payload, value.CreatedAt)
	if err != nil {
		return err
	}
	return m.Store.CreateEphemeralMessage(ctx, value, event)
}

func (m Messages) ListEphemeralMessages(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversationID domain.ConversationID, limit int) ([]domain.EphemeralMessage, error) {
	if err := m.authorizeConversation(ctx, workspaceID, userID, conversationID); err != nil {
		return nil, err
	}
	return m.Store.ListEphemeralMessages(ctx, workspaceID, userID, conversationID, limit)
}

func (m Messages) PostWithBlocksAndAttachments(ctx context.Context, workspaceID domain.WorkspaceID, authorID domain.UserID, conversation domain.ConversationID, text, blocks, attachments string, threadTimestamp domain.MessageTimestamp, idempotencyKey string, appID domain.AppID) (domain.Message, error) {
	return m.PostMessageAs(ctx, workspaceID, authorID, domain.MessagePostRequest{
		Conversation: conversation, Text: text, Blocks: blocks, Attachments: attachments,
		ThreadTimestamp: threadTimestamp, IdempotencyKey: idempotencyKey, AppID: appID,
	})
}

func (m Messages) PostMessageAs(ctx context.Context, workspaceID domain.WorkspaceID, authorID domain.UserID, request domain.MessagePostRequest) (domain.Message, error) {
	return m.postMessageAs(ctx, workspaceID, authorID, request, "")
}

func (m Messages) postMessageAs(ctx context.Context, workspaceID domain.WorkspaceID, authorID domain.UserID, request domain.MessagePostRequest, scheduledID domain.ScheduledMessageID) (domain.Message, error) {
	if scheduledID != "" && request.IdempotencyKey != string(scheduledID) {
		return domain.Message{}, domain.ErrInvalidMessage
	}
	if request.IdempotencyKey != "" {
		cached, err := m.Store.GetIdempotentMessage(ctx, workspaceID, authorID, request.IdempotencyKey)
		if err == nil {
			return cached, nil
		}
		if !errors.Is(err, store.ErrNotFound) {
			return domain.Message{}, err
		}
	}
	if messagePayloadTooLong(request.Blocks, request.Attachments) {
		return domain.Message{}, domain.ErrInvalidMessage
	}
	normalizedBlocks, err := domain.NormalizeBlocks([]byte(request.Blocks))
	if err != nil {
		return domain.Message{}, domain.ErrInvalidBlocks
	}
	normalizedAttachments, attachmentErr := domain.NormalizeAttachments([]byte(request.Attachments))
	if attachmentErr != nil || strings.TrimSpace(string(request.Conversation)) == "" ||
		(strings.TrimSpace(request.Text) == "" && domain.NoStructuredContent(normalizedBlocks) && domain.NoStructuredContent(normalizedAttachments)) ||
		messageTextTooLong(request.Text) || (request.MarkdownText && utf8.RuneCountInString(request.Text) > 12000) ||
		(request.Parse != "" && request.Parse != "none" && request.Parse != "full") ||
		(request.ReplyBroadcast && request.ThreadTimestamp == "") ||
		// A system subtype is written only by the store call that makes the
		// change it reports; a posted message claiming one would be a forged
		// join, rename or huddle.
		!request.Subtype.Valid() || request.Subtype.System() {
		return domain.Message{}, domain.ErrInvalidMessage
	}
	if err := validateMessageBlocks(normalizedBlocks); err != nil {
		return domain.Message{}, err
	}
	metadata := ""
	if strings.TrimSpace(request.Metadata) != "" {
		if request.AppID == "" {
			return domain.Message{}, domain.ErrInvalidMessage
		}
		metadata, err = normalizeMessageMetadata(request.Metadata)
		if err != nil {
			return domain.Message{}, domain.ErrInvalidMessage
		}
	}
	if !validMessageAuthorship(request.Username, request.IconEmoji, request.IconURL) {
		return domain.Message{}, domain.ErrInvalidMessage
	}
	if _, err := m.Store.GetWorkspace(ctx, workspaceID); err != nil {
		return domain.Message{}, err
	}
	target, err := m.Store.GetConversation(ctx, request.Conversation)
	if err != nil || target.WorkspaceID != workspaceID {
		return domain.Message{}, store.ErrNotFound
	}
	// chat:write.public lets an app post to a public channel it has not
	// joined. It is the only exception to membership, and it never reaches a
	// private channel or a conversation between people.
	if !request.WritePublic || request.AppID == "" || target.PrivateFlag() || target.IsDirectOrGroup() {
		if err := m.requireConversationMembership(ctx, workspaceID, authorID, request.Conversation); err != nil {
			return domain.Message{}, err
		}
	}
	if target.Archived {
		return domain.Message{}, domain.ErrConversationAlreadyArchived
	}
	// Channel posting permissions; see memberPostingPermissions.
	if authorID != "" && request.AppID == "" {
		if err := m.requirePostingPermission(ctx, workspaceID, authorID, target, request.ThreadTimestamp, request.ReplyBroadcast); err != nil {
			return domain.Message{}, err
		}
	}
	threadTimestampValue := domain.MessageTimestamp("")
	if request.ThreadTimestamp != "" {
		createdAt, err := domain.ParseMessageTimestamp(request.ThreadTimestamp)
		if err != nil {
			return domain.Message{}, domain.ErrInvalidTimestamp
		}
		parent, err := m.Store.GetMessageByCreatedAt(ctx, request.Conversation, createdAt)
		if err != nil || parent.WorkspaceID != workspaceID || parent.Deleted {
			return domain.Message{}, domain.ErrThreadNotFound
		}
		// Slack threads are one level deep: replying to a reply joins the
		// thread the reply belongs to. Recording the reply's own ts made a
		// nested thread no client can open and conversations.replies on the
		// root never returned.
		threadTimestampValue = domain.NewMessageTimestamp(parent.CreatedAt)
		if parent.ThreadTimestamp != "" {
			threadTimestampValue = parent.ThreadTimestamp
		}
	}
	// link_names rewrites the text only once the author is known to be
	// allowed to post here, so a refused post never reads the directory. It
	// does not apply to markdown_text, which is not Slack markup, or to text
	// posted with mrkdwn=false, which Slack does not parse for markup at all.
	text := request.Text
	if request.LinkNames && !request.MarkdownText && !request.MrkdwnDisabled {
		text, err = m.linkMessageNames(ctx, workspaceID, authorID, text)
		if err != nil {
			return domain.Message{}, err
		}
	}
	id, err := domain.NewMessageID()
	if err != nil {
		return domain.Message{}, err
	}
	// The broadcast flag is a column on the message, not stream state; see
	// domain.Message.ReplyBroadcast. The bot identity is stream state because
	// it is presentation the posting credential supplies, like the username.
	state := domain.MessageStreamState{
		BotID: request.BotID, FunctionExecutionID: request.FunctionExecutionID,
		Username: request.Username, IconEmoji: request.IconEmoji, IconURL: request.IconURL,
		MarkdownText: request.MarkdownText,
		Parse:        request.Parse, MrkdwnDisabled: request.MrkdwnDisabled, LinkNames: request.LinkNames,
		UnfurlLinks: request.UnfurlLinks, UnfurlMedia: request.UnfurlMedia,
	}
	streamState := ""
	if encoded, encodeErr := json.Marshal(state); encodeErr != nil {
		return domain.Message{}, encodeErr
	} else if string(encoded) != "{}" {
		streamState = string(encoded)
	}
	message := domain.Message{
		ID: id, WorkspaceID: workspaceID, Conversation: request.Conversation, AuthorID: authorID,
		AppID: request.AppID, Text: text, Blocks: normalizedBlocks, Attachments: normalizedAttachments,
		Metadata: metadata, StreamState: streamState, ThreadTimestamp: threadTimestampValue,
		ReplyBroadcast: request.ReplyBroadcast,
		CreatedAt:      domain.MessageInstant(time.Now()), Subtype: request.Subtype,
	}
	return m.createMessage(ctx, message, request.IdempotencyKey, scheduledID)
}

// validMessageAuthorship checks a custom identity a message is posted under:
// a username of at most 80 characters, an icon_emoji written :name:, and an
// icon_url a browser can load.
func validMessageAuthorship(username, iconEmoji, iconURL string) bool {
	return utf8.RuneCountInString(username) <= 80 &&
		(iconURL == "" || validMessageIconURL(iconURL)) &&
		(iconEmoji == "" || (strings.HasPrefix(iconEmoji, ":") && strings.HasSuffix(iconEmoji, ":")))
}

// encodePresentation encodes a message's stream state: the presentation an
// edit or an ephemeral message carries, as a posted message's stream state
// encodes it. A state that says nothing is empty.
func encodePresentation(state domain.MessageStreamState) (string, error) {
	encoded, err := json.Marshal(state)
	if err != nil {
		return "", err
	}
	if string(encoded) == `{"active":false}` {
		return "", nil
	}
	return string(encoded), nil
}

// createMessage stores a new message the caller has validated and authorized,
// with its message.created event.
func (m Messages) createMessage(ctx context.Context, message domain.Message, idempotencyKey string, scheduledID domain.ScheduledMessageID) (domain.Message, error) {
	// A message's ts is its public identifier and it carries microseconds, so two
	// messages in one conversation may not be created on the same microsecond.
	// The repository refuses the collision; the remedy is the next microsecond,
	// and the event and the response are rebuilt from the instant that was
	// actually taken so the client is told the identifier the row really has.
	// This is the same construction the real Slack timestamp uses, and it is why
	// the identifier cannot be merged no matter how coarse the host clock is.
	for {
		event, err := messageEventAt(message.WorkspaceID, "message.created", message, nil, message.CreatedAt)
		if err != nil {
			return domain.Message{}, err
		}
		shared, err := linkSharedEvents(message.WorkspaceID, message, nil, message.CreatedAt)
		if err != nil {
			return domain.Message{}, err
		}
		if scheduledID == "" {
			err = m.Store.CreateMessage(ctx, message, event, idempotencyKey, shared...)
		} else {
			err = m.Store.CreateScheduledMessagePost(ctx, scheduledID, message, event, shared...)
		}
		if errors.Is(err, store.ErrMessageTimestampTaken) {
			message.CreatedAt = message.CreatedAt.Add(time.Microsecond)
			continue
		}
		if err != nil {
			if errors.Is(err, store.ErrIdempotencyConflict) {
				return m.Store.GetIdempotentMessage(ctx, message.WorkspaceID, message.AuthorID, idempotencyKey)
			}
			return domain.Message{}, err
		}
		return message, nil
	}
}

func (m Messages) PostIncomingWebhookWithAttachments(ctx context.Context, workspaceID domain.WorkspaceID, appID domain.AppID, secret string, post domain.IncomingWebhookPost) (domain.Message, error) {
	value, err := m.Store.LookupIncomingWebhook(ctx, workspaceID, appID, secret)
	if err != nil {
		return domain.Message{}, err
	}
	// A hook posts as its app's bot (CreateIncomingWebhook proved the hook's
	// user is that bot), so the message names the bot the way a bot-token
	// post does: Slack's webhook messages carry bot_id, and every projection
	// reads it from domain.Message.PostingBot.
	request := domain.MessagePostRequest{
		Conversation: value.ConversationID, Text: post.Text, Blocks: post.Blocks, Attachments: post.Attachments,
		ThreadTimestamp: post.ThreadTimestamp, IdempotencyKey: post.IdempotencyKey, AppID: value.AppID,
		UnfurlLinks: post.UnfurlLinks, UnfurlMedia: post.UnfurlMedia,
	}
	if bot, botErr := m.Store.GetBotByApp(ctx, workspaceID, value.AppID); botErr == nil && bot.UserID == value.UserID {
		request.BotID = bot.ID
	} else if botErr != nil && !errors.Is(botErr, store.ErrNotFound) {
		return domain.Message{}, botErr
	}
	return m.PostMessageAs(ctx, workspaceID, value.UserID, request)
}

func (m Messages) UpdateWithBlocksAndAttachments(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversation domain.ConversationID, timestamp domain.MessageTimestamp, text, blocks, attachments string) (domain.Message, error) {
	return m.UpdateMessage(ctx, workspaceID, userID, conversation, timestamp, domain.MessagePatch{
		Text:        &text,
		Blocks:      &blocks,
		Attachments: &attachments,
	})
}

// UpdateMessage applies Slack's presence-sensitive chat.update rules: an
// omitted field keeps its current value, and an explicit empty array removes
// blocks or attachments. Slack documents both collections that way — "If you
// don't include this field, the message's previous blocks will be retained" —
// so a text-only edit no longer wipes the blocks an app posted.
func (m Messages) UpdateMessage(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversation domain.ConversationID, timestamp domain.MessageTimestamp, patch domain.MessagePatch) (domain.Message, error) {
	if patch.Empty() || (patch.Parse != "" && patch.Parse != "none" && patch.Parse != "full") ||
		(patch.MarkdownText && (patch.Text == nil || patch.Blocks != nil || utf8.RuneCountInString(*patch.Text) > 12000)) {
		return domain.Message{}, domain.ErrInvalidMessage
	}
	metadata := ""
	if patch.Metadata != nil {
		// As on chat.postMessage, only an app attaches metadata.
		if patch.AppID == "" {
			return domain.Message{}, domain.ErrInvalidMessage
		}
		normalized, normalizeErr := normalizeMessageMetadata(*patch.Metadata)
		if normalizeErr != nil {
			return domain.Message{}, domain.ErrInvalidMessage
		}
		metadata = normalized
	}
	message, err := m.messageForMutation(ctx, workspaceID, userID, conversation, timestamp)
	if err != nil {
		return domain.Message{}, err
	}
	if message.Deleted {
		return domain.Message{}, domain.ErrMessageAlreadyDeleted
	}
	previous := message
	// The presentation chat.postMessage records — markdown_text, parse and
	// link_names — describes the text, so an edit that replaces the text
	// replaces it, and parse and link_names describe every edit.
	state := domain.MessageStreamState{}
	if message.StreamState != "" {
		if err := json.Unmarshal([]byte(message.StreamState), &state); err != nil {
			return domain.Message{}, err
		}
	}
	if patch.Text != nil {
		state.MarkdownText = patch.MarkdownText
	}
	state.Parse, state.LinkNames = patch.Parse, patch.LinkNames
	if message.StreamState, err = encodePresentation(state); err != nil {
		return domain.Message{}, err
	}
	if patch.Metadata != nil {
		message.Metadata = metadata
	}
	if patch.ReplyBroadcast && message.ThreadTimestamp != "" && !message.ReplyBroadcast {
		target, err := m.Store.GetConversation(ctx, conversation)
		if err != nil {
			return domain.Message{}, err
		}
		if target.Archived {
			return domain.Message{}, domain.ErrConversationAlreadyArchived
		}
		if message.AppID == "" || message.AppID != patch.AppID {
			if err := m.requirePostingPermission(ctx, workspaceID, userID, target, message.ThreadTimestamp, true); err != nil {
				return domain.Message{}, err
			}
		}
		message.ReplyBroadcast = true
	}
	if patch.FileIDs != nil {
		message.Files, err = m.messageFilesForEdit(ctx, workspaceID, userID, conversation, *patch.FileIDs)
		if err != nil {
			return domain.Message{}, err
		}
	}
	if patch.Text != nil {
		message.Text = *patch.Text
		if patch.LinkNames && message.TextIsMarkup() {
			message.Text, err = m.linkMessageNames(ctx, workspaceID, userID, message.Text)
			if err != nil {
				return domain.Message{}, err
			}
		}
	}
	if patch.Blocks != nil {
		message.Blocks, err = domain.NormalizeBlocks([]byte(*patch.Blocks))
		if err != nil {
			return domain.Message{}, domain.ErrInvalidBlocks
		}
	}
	if patch.Attachments != nil {
		message.Attachments, err = domain.NormalizeAttachments([]byte(*patch.Attachments))
		if err != nil {
			return domain.Message{}, domain.ErrInvalidMessage
		}
	}
	// A message that carries files has something to show without text.
	if messagePayloadTooLong(message.Blocks, message.Attachments) ||
		messageTextTooLong(message.Text) ||
		(strings.TrimSpace(message.Text) == "" && domain.NoStructuredContent(message.Blocks) && domain.NoStructuredContent(message.Attachments) && len(message.Files) == 0) {
		return domain.Message{}, domain.ErrInvalidMessage
	}
	if patch.Blocks != nil {
		if err := validateMessageBlocks(message.Blocks); err != nil {
			return domain.Message{}, err
		}
	}
	// The edit is recorded on the message itself, not only on the event it
	// emits. Slack's message object carries an `edited` sub-object, and every
	// reader — history, replies, the first-party timeline — needs it; deriving
	// it from an outbox event meant a replayed event and the message could
	// disagree about when the edit happened.
	message.EditedAt = time.Now().UTC()
	message.EditedBy = userID
	event, err := messageMutationEvent(workspaceID, "message.changed", message, previous)
	if err != nil {
		return domain.Message{}, err
	}
	// Slack unfurls a link an edit adds, so the edit shares it as a new
	// message would; the links the message already shared are not repeated.
	shared, err := linkSharedEvents(workspaceID, message, &previous, event.CreatedAt)
	if err != nil {
		return domain.Message{}, err
	}
	if patch.FileIDs == nil {
		if err := m.Store.UpdateMessage(ctx, message, event, shared...); err != nil {
			return domain.Message{}, err
		}
		return message, nil
	}
	grants, unshares, err := fileShareChanges(workspaceID, userID, previous.Files, message.Files, conversation, event.CreatedAt)
	if err != nil {
		return domain.Message{}, err
	}
	if err := m.Store.UpdateMessageFiles(ctx, message, event, grants, unshares, shared...); err != nil {
		return domain.Message{}, err
	}
	return message, nil
}

// messageFilesForEdit reads the files chat.update's file_ids names. They are
// shared into the message's conversation as ShareFile shares an upload: each
// must be a live file of this workspace that the editing member uploaded.
// Any other id is an invalid argument, whether or not it names a file.
func (m Messages) messageFilesForEdit(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, conversation domain.ConversationID, ids []domain.FileID) ([]domain.File, error) {
	// The composer holds a message to ten attachments (SaveDraftWithAttachments).
	if len(ids) > 10 {
		return nil, domain.ErrInvalidFile
	}
	files := make([]domain.File, 0, len(ids))
	for _, id := range ids {
		if id == "" || slices.ContainsFunc(files, func(file domain.File) bool { return file.ID == id }) {
			return nil, domain.ErrInvalidFile
		}
		file, err := m.Store.GetFile(ctx, id)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		if err != nil || file.WorkspaceID != workspaceID || file.Uploader != userID || file.Deleted || file.IsExternal() {
			return nil, domain.ErrInvalidFile
		}
		// The edit shares the file here, so the message reports it shared.
		if !slices.Contains(file.SharedChannels, conversation) {
			file.SharedChannels = append(append([]domain.ConversationID(nil), file.SharedChannels...), conversation)
		}
		files = append(files, file)
	}
	return files, nil
}

// fileShareChanges names what an edit that replaces a message's files does to
// the conversation's shares: a file the message now carries is shared into it
// (journaled only when the share is new), and a file it no longer carries is
// unshared (journaled only when no other message still carries it). The store
// decides both conditions inside the write.
func fileShareChanges(workspaceID domain.WorkspaceID, userID domain.UserID, before, after []domain.File, conversation domain.ConversationID, at time.Time) ([]store.FileShareGrant, []store.FileUnshare, error) {
	carries := func(files []domain.File, id domain.FileID) bool {
		return slices.ContainsFunc(files, func(file domain.File) bool { return file.ID == id })
	}
	grants := make([]store.FileShareGrant, 0, len(after))
	for _, file := range after {
		if carries(before, file.ID) {
			continue
		}
		event, err := fileEventAt(workspaceID, userID, "file.shared", file, conversation, at)
		if err != nil {
			return nil, nil, err
		}
		grants = append(grants, store.FileShareGrant{FileID: file.ID, Event: event})
	}
	unshares := make([]store.FileUnshare, 0, len(before))
	for _, file := range before {
		if carries(after, file.ID) {
			continue
		}
		unshared := file
		unshared.SharedChannels = slices.DeleteFunc(append([]domain.ConversationID(nil), file.SharedChannels...),
			func(channel domain.ConversationID) bool { return channel == conversation })
		event, err := fileEventAt(workspaceID, userID, "file.unshared", unshared, conversation, at)
		if err != nil {
			return nil, nil, err
		}
		unshares = append(unshares, store.FileUnshare{FileID: file.ID, Event: event})
	}
	return grants, unshares, nil
}

func messageTextTooLong(text string) bool {
	return utf8.RuneCountInString(text) > domain.MaxMessageTextRunes
}

func messagePayloadTooLong(blocks, attachments string) bool {
	return len(blocks) > domain.MaxMessageBodyBytes || len(attachments) > domain.MaxMessageBodyBytes-len(blocks)
}

func messageUnfurlsTooLong(unfurls map[string]string) bool {
	remaining := domain.MaxMessageBodyBytes
	for sourceURL, value := range unfurls {
		if len(sourceURL) > remaining {
			return true
		}
		remaining -= len(sourceURL)
		if len(value) > remaining {
			return true
		}
		remaining -= len(value)
	}
	return false
}

func (m Messages) CreateExternalUpload(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, request domain.ExternalUploadRequest) (domain.ExternalUpload, error) {
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return domain.ExternalUpload{}, err
	}
	name := strings.TrimSpace(request.Name)
	mimeType := strings.TrimSpace(request.MIMEType)
	description := strings.TrimSpace(request.Description)
	fileType := strings.TrimSpace(request.FileType)
	// The description is held to the bound a member's own description is
	// (SetFileDescription), and a snippet's language to the bound a remote
	// file's filetype is.
	if name == "" || mimeType == "" || request.Size <= 0 || request.TTL <= 0 ||
		utf8.RuneCountInString(description) > FileDescriptionLimit || len(fileType) > 100 {
		return domain.ExternalUpload{}, domain.ErrInvalidExternalUpload
	}
	id, err := domain.NewExternalUploadID()
	if err != nil {
		return domain.ExternalUpload{}, err
	}
	now := time.Now().UTC()
	value := domain.ExternalUpload{ID: id, WorkspaceID: workspaceID, Uploader: userID, Name: name, Title: name, MIMEType: mimeType, BlobKey: string(workspaceID) + "/external/" + string(id), Size: request.Size, Description: description, FileType: fileType, Status: domain.ExternalUploadPending, CreatedAt: now, ExpiresAt: now.Add(request.TTL)}
	if err := m.Store.CreateExternalUpload(ctx, value); err != nil {
		return domain.ExternalUpload{}, err
	}
	return value, nil
}

func (m Messages) UploadExternalFile(ctx context.Context, id domain.ExternalUploadID, size int64, source io.Reader) error {
	// A negative size means the transport is a multipart part whose own length
	// is not exposed by net/http. The upload ticket remains authoritative and
	// the blob store still reads exactly Size+1 bytes, so short and oversized
	// parts fail closed just like raw bodies.
	if source == nil || size < -1 {
		return domain.ErrInvalidExternalUpload
	}
	if m.Blob == nil {
		return domain.ErrBlobUnavailable
	}
	value, err := m.Store.GetExternalUpload(ctx, id)
	if err != nil {
		return err
	}
	if size == -1 {
		size = value.Size
	}
	// A ticket that already received its bytes, or outlived its window, is
	// spent: it no longer names an upload that can happen. A length that
	// disagrees with the ticket is a bad request against a live one.
	if value.Status != domain.ExternalUploadPending || !value.ExpiresAt.After(time.Now().UTC()) {
		return store.ErrNotFound
	}
	if value.Size != size {
		return domain.ErrInvalidExternalUpload
	}
	if _, err := m.Blob.Put(ctx, value.BlobKey, value.Size, source); err != nil {
		if errors.Is(err, blob.ErrUnavailable) {
			return domain.ErrBlobUnavailable
		}
		if errors.Is(err, blob.ErrSizeMismatch) {
			return domain.ErrInvalidExternalUpload
		}
		return err
	}
	if err := m.Store.MarkExternalUploadUploaded(ctx, id, time.Now().UTC()); err != nil {
		return err
	}
	return nil
}

func (m Messages) CompleteExternalUpload(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, id domain.ExternalUploadID, title string, channels []domain.ConversationID, initialComment, blocks string, threadTimestamp domain.MessageTimestamp) (domain.File, error) {
	files, err := m.CompleteExternalUploads(ctx, workspaceID, userID, []domain.ExternalUploadCompletion{{ID: id, Title: title}}, channels, initialComment, blocks, threadTimestamp, false)
	if err != nil {
		return domain.File{}, err
	}
	if len(files) != 1 {
		return domain.File{}, errors.New("external upload completion returned an unexpected file count")
	}
	return files[0], nil
}

func normalizeFileShareChannels(values []domain.ConversationID) []domain.ConversationID {
	seen := make(map[domain.ConversationID]struct{}, len(values))
	result := make([]domain.ConversationID, 0, len(values))
	for _, value := range values {
		value = domain.ConversationID(strings.TrimSpace(string(value)))
		if value == "" {
			continue
		}
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	return result
}

// CompleteExternalUploads shares completed uploads as one message per
// channel. replyBroadcast is the composer's "Also send to" for a thread reply
// that carries files; files.completeUploadExternal has no such argument and
// passes false.
func (m Messages) CompleteExternalUploads(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, completions []domain.ExternalUploadCompletion, channels []domain.ConversationID, initialComment, blocks string, threadTimestamp domain.MessageTimestamp, replyBroadcast bool) ([]domain.File, error) {
	return m.completeExternalUploads(ctx, workspaceID, userID, completions, channels, initialComment, blocks, threadTimestamp, replyBroadcast, "")
}

func (m Messages) completeExternalUploads(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, completions []domain.ExternalUploadCompletion, channels []domain.ConversationID, initialComment, blocks string, threadTimestamp domain.MessageTimestamp, replyBroadcast bool, idempotencyKey string) ([]domain.File, error) {
	if idempotencyKey != "" {
		cached, err := m.Store.GetIdempotentMessage(ctx, workspaceID, userID, idempotencyKey)
		if err == nil {
			return append([]domain.File(nil), cached.Files...), nil
		}
		if !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
	}
	if err := m.authorizeWorkspace(ctx, workspaceID, userID); err != nil {
		return nil, err
	}
	completions, err := normalizeExternalUploadCompletions(completions)
	if err != nil {
		return nil, err
	}
	channels = normalizeFileShareChannels(channels)
	if len(channels) > 100 || (threadTimestamp != "" && len(channels) != 1) {
		return nil, domain.ErrInvalidExternalUpload
	}
	// A broadcast is a thread reply also sent to its channel, as
	// chat.postMessage's reply_broadcast is.
	if replyBroadcast && threadTimestamp == "" {
		return nil, domain.ErrInvalidMessage
	}
	if strings.TrimSpace(initialComment) != "" {
		blocks = ""
	}
	if messagePayloadTooLong(blocks, "") {
		return nil, domain.ErrInvalidExternalUpload
	}
	normalizedBlocks, err := domain.NormalizeBlocks([]byte(blocks))
	if err != nil {
		return nil, domain.ErrInvalidExternalUpload
	}
	if err := validateMessageBlocks(normalizedBlocks); err != nil {
		return nil, err
	}
	values := make([]domain.ExternalUpload, len(completions))
	for index, completion := range completions {
		value, err := m.Store.GetExternalUpload(ctx, completion.ID)
		if err != nil || value.WorkspaceID != workspaceID || value.Uploader != userID {
			return nil, store.ErrNotFound
		}
		if !value.ExpiresAt.After(time.Now().UTC()) {
			pendingOwned, pendingErr := m.Store.PendingUploadReferenceExists(ctx, workspaceID, userID, value.ID)
			if pendingErr != nil {
				return nil, pendingErr
			}
			if !pendingOwned {
				return nil, domain.ErrInvalidExternalUpload
			}
		}
		values[index] = value
	}
	for _, channel := range channels {
		if err := m.requireConversationMembership(ctx, workspaceID, userID, channel); err != nil {
			return nil, err
		}
		conversation, err := m.Store.GetConversation(ctx, channel)
		if err != nil || conversation.WorkspaceID != workspaceID {
			return nil, store.ErrNotFound
		}
		if conversation.Archived {
			return nil, domain.ErrConversationAlreadyArchived
		}
		if err := m.requirePostingPermission(ctx, workspaceID, userID, conversation, threadTimestamp, replyBroadcast); err != nil {
			return nil, err
		}
	}
	threadTimestampValue := domain.MessageTimestamp("")
	if threadTimestamp != "" {
		createdAt, parseErr := domain.ParseMessageTimestamp(threadTimestamp)
		if parseErr != nil {
			return nil, domain.ErrInvalidTimestamp
		}
		parent, lookupErr := m.Store.GetMessageByCreatedAt(ctx, channels[0], createdAt)
		if lookupErr != nil || parent.WorkspaceID != workspaceID {
			return nil, store.ErrNotFound
		}
		threadTimestampValue = threadTimestamp
	}
	completed, allCompleted, err := m.completedExternalUploadFiles(ctx, workspaceID, userID, completions)
	if err != nil {
		return nil, err
	}
	if allCompleted {
		// A completed ticket is retry evidence only when it was shared to this
		// exact destination set. Without this check, a client could complete a
		// draft-owned upload through files.completeUploadExternal in one
		// channel, then "send" the stale draft in another; the composer would
		// report success and clear the draft although no message was posted.
		if len(channels) != 0 && !sameFileShareChannels(completed, channels) {
			return nil, domain.ErrInvalidExternalUpload
		}
		if idempotencyKey != "" {
			if _, err := m.Store.GetIdempotentMessage(ctx, workspaceID, userID, idempotencyKey); err != nil {
				return nil, domain.ErrInvalidExternalUpload
			}
		}
		return completed, nil
	}
	for _, value := range values {
		// A ticket whose bytes never arrived names no file yet.
		if value.Status != domain.ExternalUploadUploaded {
			return nil, store.ErrNotFound
		}
	}
	files := make([]domain.File, len(values))
	eventsToEmit := make([]events.Event, 0, len(values)*(len(channels)+1))
	for index, value := range values {
		// The upload identifier was handed to the client as file_id when the
		// upload URL was issued. Minting a fresh one here would strand every
		// client that recorded it, so the completed file keeps it.
		fileID := domain.FileID(value.ID)
		title := completions[index].Title
		if title == "" {
			title = value.Title
		}
		createdAt := time.Now().UTC()
		files[index] = domain.File{ID: fileID, WorkspaceID: value.WorkspaceID, Uploader: value.Uploader, Name: value.Name, Title: title, MIMEType: value.MIMEType, BlobKey: value.BlobKey, Size: value.Size, Description: value.Description, FileType: value.FileType, CreatedAt: createdAt, SharedChannels: append([]domain.ConversationID(nil), channels...)}
		emitted, err := fileEventAt(workspaceID, userID, "file.created", files[index], "", createdAt)
		if err != nil {
			return nil, err
		}
		eventsToEmit = append(eventsToEmit, emitted)
		for _, channel := range channels {
			shared, err := fileEventAt(workspaceID, userID, "file.shared", files[index], channel, createdAt)
			if err != nil {
				return nil, err
			}
			eventsToEmit = append(eventsToEmit, shared)
		}
	}
	messages := make([]domain.Message, len(channels))
	messageEvents := make([]events.Event, len(channels))
	createdAt := domain.MessageInstant(time.Now())
	for index, channel := range channels {
		messageID, idErr := domain.NewMessageID()
		if idErr != nil {
			return nil, idErr
		}
		messages[index] = domain.Message{
			ID: messageID, WorkspaceID: workspaceID, Conversation: channel, AuthorID: userID,
			Text: initialComment, Blocks: normalizedBlocks, ThreadTimestamp: threadTimestampValue, ReplyBroadcast: replyBroadcast,
			CreatedAt: createdAt.Add(time.Duration(index) * time.Microsecond), Files: append([]domain.File(nil), files...),
		}
		emitted, eventErr := messageEventAt(workspaceID, "message.created", messages[index], nil, messages[index].CreatedAt)
		if eventErr != nil {
			return nil, eventErr
		}
		messageEvents[index] = emitted
	}
	// Paired at the call, so the store cannot be handed a completion without
	// its file or a message without its event.
	uploaded := make([]store.UploadedFile, 0, len(completions))
	for index, completion := range completions {
		uploaded = append(uploaded, store.UploadedFile{Completion: completion, File: files[index]})
	}
	for {
		posts := make([]store.PostedMessage, 0, len(messages))
		for index, message := range messages {
			posts = append(posts, store.PostedMessage{Message: message, Event: messageEvents[index]})
		}
		var err error
		if idempotencyKey == "" {
			err = m.Store.CompleteExternalUploads(ctx, uploaded, channels, eventsToEmit, posts)
		} else {
			err = m.Store.CompleteScheduledExternalUploads(ctx, domain.ScheduledMessageID(idempotencyKey), uploaded, channels, eventsToEmit, posts[0])
		}
		if errors.Is(err, store.ErrMessageTimestampTaken) {
			// Completion is transactional, so none of the tickets or shares
			// changed. Move the public message timestamps together and retry;
			// the upload must not fail merely because another message occupied
			// the host clock's current microsecond.
			for index := range messages {
				messages[index].CreatedAt = messages[index].CreatedAt.Add(time.Microsecond)
				messageEvents[index], err = messageEventAt(workspaceID, "message.created", messages[index], nil, messages[index].CreatedAt)
				if err != nil {
					return nil, err
				}
			}
			continue
		}
		if err == nil {
			break
		}
		// A concurrent caller may have completed these tickets between the read
		// above and this write. The store rejects the second writer rather than
		// completing twice, which is correct, but the caller's upload did
		// finish: reporting a conflict would make a retry or a duplicated
		// request look like a failure. Re-read and answer with what the winner
		// produced, exactly as a sequential retry is answered.
		if errors.Is(err, store.ErrIdempotencyConflict) {
			cached, cachedErr := m.Store.GetIdempotentMessage(ctx, workspaceID, userID, idempotencyKey)
			if cachedErr != nil {
				return nil, errors.Join(err, cachedErr)
			}
			return append([]domain.File(nil), cached.Files...), nil
		}
		if !errors.Is(err, store.ErrConflict) {
			return nil, err
		}
		settled, allSettled, settleErr := m.completedExternalUploadFiles(ctx, workspaceID, userID, completions)
		if settleErr != nil || !allSettled {
			return nil, err
		}
		files = settled
		if idempotencyKey != "" {
			cached, cachedErr := m.Store.GetIdempotentMessage(ctx, workspaceID, userID, idempotencyKey)
			if cachedErr != nil {
				return nil, errors.Join(err, cachedErr)
			}
			return append([]domain.File(nil), cached.Files...), nil
		}
		break
	}
	return files, nil
}

// completedExternalUploadFiles reports the files behind a set of tickets when
// every one of them has already been completed. Completion is answered from
// here both when the caller is retrying and when a concurrent caller won the
// write, so a retry and a race produce the same answer.
func (m Messages) completedExternalUploadFiles(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, completions []domain.ExternalUploadCompletion) ([]domain.File, bool, error) {
	files := make([]domain.File, len(completions))
	for index, completion := range completions {
		value, err := m.Store.GetExternalUpload(ctx, completion.ID)
		if err != nil {
			return nil, false, err
		}
		if value.Status != domain.ExternalUploadCompleted {
			return nil, false, nil
		}
		if value.FileID == "" {
			return nil, false, errors.New("completed external upload has no file reference")
		}
		file, err := m.FileInfo(ctx, workspaceID, userID, value.FileID)
		if err != nil {
			return nil, false, err
		}
		files[index] = file
	}
	return files, true, nil
}

func normalizeExternalUploadCompletions(values []domain.ExternalUploadCompletion) ([]domain.ExternalUploadCompletion, error) {
	if len(values) == 0 {
		return nil, domain.ErrInvalidExternalUpload
	}
	seen := make(map[domain.ExternalUploadID]struct{}, len(values))
	result := make([]domain.ExternalUploadCompletion, 0, len(values))
	for _, value := range values {
		value.ID = domain.ExternalUploadID(strings.TrimSpace(string(value.ID)))
		value.Title = strings.TrimSpace(value.Title)
		if value.ID == "" || len(value.Title) > 255 {
			return nil, domain.ErrInvalidExternalUpload
		}
		if _, exists := seen[value.ID]; exists {
			return nil, domain.ErrInvalidExternalUpload
		}
		seen[value.ID] = struct{}{}
		result = append(result, value)
	}
	return result, nil
}

func sameFileShareChannels(files []domain.File, channels []domain.ConversationID) bool {
	for _, file := range files {
		if !reflect.DeepEqual(file.SharedChannels, channels) {
			return false
		}
	}
	return true
}
