package api

import (
	"context"
	"io"
	"time"

	"github.com/sameoldchat/sameoldchat/internal/appmanifest"
	"github.com/sameoldchat/sameoldchat/internal/crdt"
	"github.com/sameoldchat/sameoldchat/internal/domain"
	"github.com/sameoldchat/sameoldchat/internal/events"
)

// Service is the process-independent chat boundary. Implementations may be
// local or generated remote clients; callers do not select transport per call.
type Service interface {
	AgentSessions
	CodeChannels
	RevokeToken(context.Context, string) error
	LookupAppToken(context.Context, string) (domain.AppTokenRecord, error)
	// TakeRateToken admits or refuses one Web API call against the key's
	// allowance, reporting how long a refused caller waits. It is the chat
	// module's because the budget must be shared by every web replica, and
	// the chat module's store is the state they share.
	TakeRateToken(context.Context, string, domain.RateAllowance) (time.Duration, bool, error)
	CreateAppInstallation(context.Context, domain.AppInstallation) error
	ListAppInstallations(context.Context, domain.AppID) ([]domain.AppInstallation, error)
	ListAppAuthorizations(context.Context, domain.AppID, domain.WorkspaceID) ([]domain.AppAuthorization, error)
	IssueAppConfigurationToken(context.Context, domain.WorkspaceID, domain.UserID) (domain.AppConfigurationCredentials, error)
	RotateAppConfigurationToken(context.Context, string) (domain.AppConfigurationCredentials, error)
	ValidateAppManifest(context.Context, string, string, string) ([]appmanifest.Error, error)
	CreateAppFromManifest(context.Context, string, string, domain.WorkspaceID) (domain.App, domain.AppCredentials, error)
	SkillCatalog(context.Context, domain.SkillRequest) ([]domain.Skill, error)
	ManageAppAccess(context.Context, domain.AppAccessRequest) (domain.AppAccess, error)
	ExportAppManifest(context.Context, string, domain.AppID) (domain.App, string, error)
	UpdateAppFromManifest(context.Context, string, domain.AppID, string) (domain.App, error)
	SetAppDistribution(context.Context, string, domain.AppID, bool) (domain.App, error)
	DeleteDeveloperApp(context.Context, string, domain.AppID) error
	ListDeveloperApps(context.Context, domain.WorkspaceID, domain.UserID) ([]domain.App, error)
	ListWorkspaceApps(context.Context, domain.WorkspaceID, domain.UserID) ([]domain.InstalledApp, error)
	AdminFunctions(context.Context, domain.WorkspaceID, domain.UserID) ([]domain.AppFunction, error)
	PutAppDatastoreItems(context.Context, domain.WorkspaceID, domain.UserID, domain.AppID, string, []string, bool) ([]string, error)
	GetAppDatastoreItems(context.Context, domain.WorkspaceID, domain.UserID, domain.AppID, string, []string) ([]string, error)
	QueryAppDatastoreItems(context.Context, domain.WorkspaceID, domain.UserID, domain.AppID, string, domain.AppDatastoreQuery) (domain.AppDatastoreQueryPage, error)
	CountAppDatastoreItems(context.Context, domain.WorkspaceID, domain.UserID, domain.AppID, string, domain.AppDatastoreQuery) (int, error)
	DeleteAppDatastoreItems(context.Context, domain.WorkspaceID, domain.UserID, domain.AppID, string, []string) error
	AppHome(context.Context, domain.WorkspaceID, domain.UserID, domain.AppID) (domain.InstalledApp, domain.View, error)
	OpenAppHome(context.Context, domain.WorkspaceID, domain.UserID, domain.AppID) (domain.InstalledApp, domain.View, error)
	OpenAppMessages(context.Context, domain.WorkspaceID, domain.UserID, domain.AppID) (domain.Conversation, error)
	GetDeveloperApp(context.Context, domain.WorkspaceID, domain.UserID, domain.AppID) (domain.App, string, error)
	GetDeveloperAppDeliveryHealth(context.Context, domain.WorkspaceID, domain.UserID, domain.AppID) (domain.AppDeliveryHealth, error)
	IssueDeveloperAppToken(context.Context, domain.WorkspaceID, domain.UserID, domain.AppID, []string) (domain.AppTokenCredentials, error)
	RevokeDeveloperAppTokens(context.Context, domain.WorkspaceID, domain.UserID, domain.AppID) error
	ListDeveloperAppTokens(context.Context, domain.WorkspaceID, domain.UserID, domain.AppID) ([]domain.AppTokenSummary, error)
	RevokeDeveloperAppToken(context.Context, domain.WorkspaceID, domain.UserID, domain.AppID, string) error
	InspectOAuthAuthorization(context.Context, domain.OAuthAuthorizationRequest) (domain.OAuthAuthorization, error)
	AuthorizeOAuth(context.Context, domain.OAuthAuthorizationRequest) (domain.OAuthAuthorization, error)
	UninstallApp(context.Context, string, string, domain.WorkspaceID, domain.AppID) error
	AdminCreateIncomingWebhook(context.Context, domain.WorkspaceID, domain.UserID, domain.AppID, domain.ConversationID, domain.UserID) (domain.IncomingWebhook, string, error)
	AdminSetIncomingWebhookEnabled(context.Context, domain.WorkspaceID, domain.UserID, domain.IncomingWebhookID, bool) error
	PostIncomingWebhook(context.Context, domain.WorkspaceID, domain.AppID, string, string, string, domain.MessageTimestamp, string) (domain.Message, error)
	PostIncomingWebhookWithAttachments(context.Context, domain.WorkspaceID, domain.AppID, string, domain.IncomingWebhookPost) (domain.Message, error)
	PostAsSlackbot(context.Context, domain.WorkspaceID, domain.UserID, domain.SlackbotPost) (domain.Message, error)
	// SlackbotResponses, AddSlackbotResponse and DeleteSlackbotResponse are
	// the workspace's Slackbot custom responses.
	SlackbotResponses(context.Context, domain.WorkspaceID, domain.UserID) ([]domain.SlackbotResponse, error)
	AddSlackbotResponse(context.Context, domain.WorkspaceID, domain.UserID, []string, []string) (domain.SlackbotResponse, error)
	DeleteSlackbotResponse(context.Context, domain.WorkspaceID, domain.UserID, domain.SlackbotResponseID) error
	// DispatchSlackbotResponses answers the messages posted since the last
	// dispatch: the worker half of Slackbot's custom responses and help.
	DispatchSlackbotResponses(context.Context, domain.WorkspaceID, int) (int, error)
	ListAppEventsAfter(context.Context, domain.AppID, uint64, int) ([]events.Record, error)
	ListUserEventsAfter(context.Context, domain.WorkspaceID, domain.UserID, uint64, int) (events.UserEventPage, error)
	ClaimAppEvent(context.Context, domain.AppID, string, string, time.Duration) (events.AppEventClaim, bool, error)
	AckAppEvent(context.Context, domain.AppID, string, string, uint64) error
	ReleaseAppEvent(context.Context, domain.AppID, string, string, uint64, events.AppEventRelease) error
	DispatchSlashCommand(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, domain.MessageTimestamp, string, string, string) error
	DispatchBlockAction(context.Context, domain.WorkspaceID, domain.UserID, domain.AppBlockAction, string) error
	DispatchViewBlockAction(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, domain.AppViewBlockAction, string) error
	LoadAppOptions(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, domain.AppOptionQuery, string) ([]domain.AppOption, error)
	ListAppShortcuts(context.Context, domain.WorkspaceID, domain.UserID, string) ([]domain.AppShortcut, error)
	DispatchAppShortcut(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, domain.AppID, string, domain.MessageID, string) error
	HandleAppResponse(context.Context, string, string) error
	ClaimSocketModeInteraction(context.Context, domain.AppID, string, time.Duration) (domain.SocketModeInteraction, bool, error)
	AckSocketModeInteraction(context.Context, domain.AppID, string, string) error
	ReleaseSocketModeInteraction(context.Context, domain.AppID, string, string, string, time.Time) error
	HandleSocketModeResponse(context.Context, domain.AppID, string, []byte) error
	GetSocketModeCursor(context.Context, domain.AppID) (uint64, error)
	SetSocketModeCursor(context.Context, domain.AppID, uint64) error
	RevokeSession(context.Context, string) error
	LookupSession(context.Context, string) (domain.SessionRecord, error)
	CreateSession(context.Context, string, domain.SessionRecord) error
	GetAuthMethod(context.Context, domain.WorkspaceID, string) (domain.AuthMethod, error)
	SetAuthMethod(context.Context, domain.AuthMethod) error
	GetExternalIdentity(context.Context, domain.WorkspaceID, string, string) (domain.ExternalIdentity, error)
	CreateExternalIdentity(context.Context, domain.ExternalIdentity) error
	RevokeOIDCSessions(context.Context, domain.WorkspaceID, string, string, string, string, time.Time) error
	ResetUserSessions(context.Context, domain.WorkspaceID, domain.UserID, domain.UserID, domain.SessionClients) error
	UserSessions(context.Context, domain.WorkspaceID, domain.UserID, domain.UserID) ([]domain.WorkspaceSession, error)
	ResetUserSessionsBulk(context.Context, domain.WorkspaceID, domain.UserID, []domain.UserID, domain.SessionClients) error
	Post(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, string, domain.MessageTimestamp, string) (domain.Message, error)
	PostWithBlocks(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, string, string, domain.MessageTimestamp, string) (domain.Message, error)
	ShareFile(context.Context, domain.WorkspaceID, domain.UserID, domain.FileID, domain.ConversationID, domain.MessageTimestamp) (domain.Message, error)
	ShareUploadedFile(context.Context, domain.WorkspaceID, domain.UserID, domain.FileID, []domain.ConversationID, string, domain.MessageTimestamp) ([]domain.ConversationID, error)
	Unfurl(context.Context, domain.WorkspaceID, domain.UserID, domain.AppID, domain.ConversationID, domain.MessageTimestamp, map[string]string) (domain.Message, error)
	// PromptUnfurlAuthentication is chat.unfurl's user_auth_* invitation to the member who shared the links.
	PromptUnfurlAuthentication(ctx context.Context, workspaceID domain.WorkspaceID, userID domain.UserID, appID domain.AppID, conversation domain.ConversationID, timestamp domain.MessageTimestamp, prompt domain.UnfurlAuthPrompt) error
	PostEphemeral(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, domain.UserID, string) (domain.EphemeralMessage, error)
	PostEphemeralWithBlocks(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, domain.UserID, string, string) (domain.EphemeralMessage, error)
	PostWithBlocksAndAttachments(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, string, string, string, domain.MessageTimestamp, string, domain.AppID) (domain.Message, error)
	PostMessageAs(context.Context, domain.WorkspaceID, domain.UserID, domain.MessagePostRequest) (domain.Message, error)
	StartMessageStream(context.Context, domain.WorkspaceID, domain.UserID, domain.MessageStreamStart) (domain.Message, error)
	AppendMessageStream(context.Context, domain.WorkspaceID, domain.UserID, domain.MessageStreamMutation) (domain.Message, error)
	StopMessageStream(context.Context, domain.WorkspaceID, domain.UserID, domain.MessageStreamMutation) (domain.Message, error)
	PostEphemeralWithBlocksAndAttachments(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, domain.UserID, string, string, string, domain.AppID, domain.MessageTimestamp, domain.EphemeralPresentation) (domain.EphemeralMessage, error)
	ListEphemeralMessages(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, int) ([]domain.EphemeralMessage, error)
	RecordAccess(context.Context, domain.WorkspaceID, domain.UserID, string, string) error
	ListAccessLogs(context.Context, domain.WorkspaceID, domain.UserID, time.Time, int, int) (domain.AccessLogPage, error)
	WorkspaceAnalytics(context.Context, domain.WorkspaceID, domain.UserID, time.Time) (domain.WorkspaceAnalytics, error)
	UserWorkspaces(context.Context, domain.WorkspaceID, domain.UserID) ([]domain.WorkspaceMembershipSummary, error)
	// The Slack Connect invitation lifecycle. Approval and acceptance are
	// separate methods because CONNECT-02 makes them separate decisions, taken
	// by different organizations.
	// Retention. ConversationRetention returns the override and the duration
	// that actually governs, so no caller resolves the two itself and none can
	// resolve them differently from the sweep.
	WorkspaceRetention(context.Context, domain.WorkspaceID, domain.UserID) (domain.RetentionPolicy, error)
	SetWorkspaceRetention(context.Context, domain.WorkspaceID, domain.UserID, domain.RetentionPolicy) (domain.RetentionPolicy, error)
	LastRetentionSweep(context.Context, domain.WorkspaceID, domain.UserID) (time.Time, error)
	ConversationRetention(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID) (domain.ConversationRetention, int, error)
	SetConversationRetention(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, int) error
	RemoveConversationRetention(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID) error
	// Workspace permissions. Any member reads them, because the composer and
	// the create-channel dialog follow them; only an administrator sets them.
	WorkspacePolicy(context.Context, domain.WorkspaceID, domain.UserID) (domain.WorkspacePolicy, error)
	SetWorkspacePolicy(context.Context, domain.WorkspaceID, domain.UserID, domain.WorkspacePolicy) (domain.WorkspacePolicy, error)
	InviteShared(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, domain.SharedInviteRecipient) (domain.SharedInvite, error)
	ApproveSharedInvite(context.Context, domain.WorkspaceID, domain.UserID, domain.SharedInviteID, domain.SharedInviteReview) (domain.SharedInvite, error)
	DenySharedInvite(context.Context, domain.WorkspaceID, domain.UserID, domain.SharedInviteID, domain.SharedInviteReview) (domain.SharedInvite, error)
	RevokeSharedInvite(context.Context, domain.WorkspaceID, domain.UserID, domain.SharedInviteID) (domain.SharedInvite, error)
	DeclineSharedInvite(context.Context, domain.WorkspaceID, domain.UserID, domain.SharedInviteID) (domain.SharedInvite, error)
	// AcceptSharedInvite's bool is the accepting organization asking for a
	// private channel.
	AcceptSharedInvite(context.Context, domain.WorkspaceID, domain.UserID, domain.SharedInviteID, bool) (domain.Conversation, error)
	ListSharedInvites(context.Context, domain.WorkspaceID, domain.UserID, domain.SharedInviteFilter, domain.PageRequest) (domain.SharedInvitePage, error)
	ExternalTeams(context.Context, domain.WorkspaceID, domain.UserID, domain.ExternalTeamFilter, domain.PageRequest) (domain.ExternalTeamPage, error)
	DisconnectExternalTeam(context.Context, domain.WorkspaceID, domain.UserID, domain.WorkspaceID) error
	SetExternalInvitePermissions(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, domain.WorkspaceID, bool) (domain.Conversation, error)
	ExternalInvitePermission(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, domain.WorkspaceID) (bool, error)
	IntegrationLogs(context.Context, domain.WorkspaceID, domain.UserID, string, string, string, string, int, int) (domain.IntegrationLogPage, error)
	Permalink(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, domain.MessageTimestamp) (string, error)
	Update(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, domain.MessageTimestamp, string) (domain.Message, error)
	UpdateWithBlocks(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, domain.MessageTimestamp, string, string) (domain.Message, error)
	UpdateWithBlocksAndAttachments(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, domain.MessageTimestamp, string, string, string) (domain.Message, error)
	UpdateMessage(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, domain.MessageTimestamp, domain.MessagePatch) (domain.Message, error)
	Delete(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, domain.MessageTimestamp) (domain.Message, error)
	History(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, domain.HistoryRequest) (domain.MessagePage, error)
	Replies(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, domain.MessageTimestamp, domain.ThreadRequest) (domain.MessagePage, error)
	ConversationInfo(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID) (domain.Conversation, error)
	UserInfo(context.Context, domain.WorkspaceID, domain.UserID, domain.UserID) (domain.User, error)
	RemoveUser(context.Context, domain.WorkspaceID, domain.UserID, domain.UserID) error
	SetUserRole(context.Context, domain.WorkspaceID, domain.UserID, domain.UserID, domain.WorkspaceRole) error
	// TransferPrimaryOwnership hands the actor's primary ownership to the target.
	TransferPrimaryOwnership(ctx context.Context, workspaceID domain.WorkspaceID, actorID, targetID domain.UserID) error

	// WorkspaceMembership reads one membership row. The actor may read their own;
	// reading another user's requires a workspace administrator.
	WorkspaceMembership(context.Context, domain.WorkspaceID, domain.UserID, domain.UserID) (domain.WorkspaceMembership, error)

	// ProvisionExternalUser and SynchronizeExternalUserRole are the sign-in
	// operations of a federated workspace. Neither takes an end-user actor and
	// neither performs an end-user authority check; see the contract on
	// service.Messages, which every implementation of this interface inherits.
	// They must be called only after an identity-provider assertion has been
	// verified, and they must never be exposed on the public HTTP surface.
	ProvisionExternalUser(context.Context, domain.WorkspaceID, string, string, domain.WorkspaceRole) (domain.User, error)
	SynchronizeExternalUserRole(context.Context, domain.WorkspaceID, domain.UserID, domain.WorkspaceRole) error
	SetUserExpiration(context.Context, domain.WorkspaceID, domain.UserID, domain.UserID, time.Time) error
	UserExpiration(context.Context, domain.WorkspaceID, domain.UserID, domain.UserID) (time.Time, error)
	AdminRenameConversation(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, string) (domain.Conversation, error)
	AdminSetConversationArchived(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, bool) (domain.Conversation, error)
	AdminDeleteConversation(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID) error
	AdminBulkArchiveConversations(context.Context, domain.WorkspaceID, domain.UserID, []domain.ConversationID) error
	AdminBulkDeleteConversations(context.Context, domain.WorkspaceID, domain.UserID, []domain.ConversationID) error
	AdminAddConversationAccessGroup(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, domain.UserGroupID) error
	AdminRemoveConversationAccessGroup(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, domain.UserGroupID) error
	AdminListConversationAccessGroups(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID) ([]domain.UserGroupID, error)
	AdminApproveInviteRequest(context.Context, domain.WorkspaceID, domain.UserID, domain.InviteRequestID) error
	AdminDenyInviteRequest(context.Context, domain.WorkspaceID, domain.UserID, domain.InviteRequestID) error
	AdminListInviteRequests(context.Context, domain.WorkspaceID, domain.UserID, domain.InviteRequestStatus, domain.PageRequest) (domain.InviteRequestPage, error)
	// InvitationPreview and AcceptInvitationForEmail carry no actor: the person
	// they serve has no account and no session yet. See the contracts on
	// service.Messages, which explain why each is safe without one.
	InvitationPreview(context.Context, domain.WorkspaceID, domain.InviteRequestID) (domain.InviteRequest, error)
	AcceptInvitationForEmail(context.Context, domain.WorkspaceID, string, string) (domain.User, error)
	AdminInviteUser(context.Context, domain.WorkspaceID, domain.UserID, string, []domain.ConversationID, string, string, bool, bool, bool, time.Time) error
	RequestInvitation(context.Context, domain.WorkspaceID, domain.UserID, string, []domain.ConversationID, string) error
	AdminCreateUser(context.Context, domain.WorkspaceID, domain.UserID, string, string, domain.WorkspaceRole) (domain.User, error)
	AdminListUsers(context.Context, domain.WorkspaceID, domain.UserID, domain.MemberActivity, domain.PageRequest) (domain.AdminUserPage, error)
	AdminAssignUser(context.Context, domain.WorkspaceID, domain.UserID, domain.UserID, domain.GuestTier, []domain.ConversationID) error
	AdminApproveApp(context.Context, domain.WorkspaceID, domain.UserID, domain.AppID, domain.AppRequestID) error
	AdminCancelAppRequest(context.Context, domain.WorkspaceID, domain.UserID, domain.AppID, domain.AppRequestID) error
	AdminUninstallApps(context.Context, domain.WorkspaceID, domain.UserID, []domain.AppID) error
	AdminRestrictApp(context.Context, domain.WorkspaceID, domain.UserID, domain.AppID, domain.AppRequestID) error
	AdminListApps(context.Context, domain.WorkspaceID, domain.UserID, domain.AppApprovalStatus, domain.PageRequest) (domain.AppApprovalPage, error)
	RequestAppPermissions(context.Context, domain.WorkspaceID, domain.UserID, domain.UserID, []string, string) error
	OpenView(context.Context, domain.WorkspaceID, domain.UserID, domain.AppID, string, string, domain.WorkflowStepID) (domain.View, error)
	PublishView(context.Context, domain.WorkspaceID, domain.UserID, domain.AppID, domain.UserID, string, string) (domain.View, error)
	PushView(context.Context, domain.WorkspaceID, domain.UserID, domain.AppID, string, string, domain.WorkflowStepID) (domain.View, error)
	UpdateView(context.Context, domain.WorkspaceID, domain.UserID, domain.AppID, string, string, string, string) (domain.View, error)
	CurrentModalView(context.Context, domain.WorkspaceID, domain.UserID) (domain.View, error)
	SubmitView(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, domain.ViewID, string, string) (domain.ViewInteractionResult, error)
	CloseView(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, domain.ViewID, bool, string) error
	WorkflowStepCompleted(context.Context, domain.WorkspaceID, domain.UserID, string, string) error
	WorkflowStepFailed(context.Context, domain.WorkspaceID, domain.UserID, string, string) error
	WorkflowUpdateStep(context.Context, domain.WorkspaceID, domain.UserID, string, string, string, string, string) error
	CreateWorkflow(context.Context, domain.WorkspaceID, domain.UserID, domain.WorkflowDefinition) (domain.WorkflowDefinition, error)
	GetWorkflow(context.Context, domain.WorkspaceID, domain.UserID, domain.WorkflowID) (domain.WorkflowDefinition, error)
	DiscardWorkflowStagedChanges(context.Context, domain.WorkspaceID, domain.UserID, domain.WorkflowID, uint64) error
	WorkflowStepChanges(context.Context, domain.WorkspaceID, domain.UserID, domain.WorkflowID) ([]domain.WorkflowStepChange, error)
	DuplicateWorkflow(context.Context, domain.WorkspaceID, domain.UserID, domain.WorkflowID) (domain.WorkflowDefinition, error)
	DeleteWorkflow(context.Context, domain.WorkspaceID, domain.UserID, domain.WorkflowID, uint64) error
	WorkflowActivity(context.Context, domain.WorkspaceID, domain.UserID, domain.WorkflowID) (domain.WorkflowActivity, error)
	SubmitWorkflowForm(context.Context, domain.WorkspaceID, domain.UserID, domain.WorkflowRunID, domain.WorkflowStepID, string) error
	CompleteWorkflowButton(context.Context, domain.WorkspaceID, domain.UserID, domain.WorkflowRunID, domain.WorkflowStepID) error
	WorkflowRunInteraction(context.Context, domain.WorkspaceID, domain.UserID, domain.WorkflowRunID) (domain.WorkflowInteraction, error)
	WorkflowRunExport(context.Context, domain.WorkspaceID, domain.UserID, domain.WorkflowID) ([]domain.WorkflowRun, error)
	WorkflowFormResponseExport(context.Context, domain.WorkspaceID, domain.UserID, domain.WorkflowID) ([]domain.WorkflowFormResponse, error)
	SetWorkflowManagers(context.Context, domain.WorkspaceID, domain.UserID, domain.WorkflowID, []domain.UserID) (domain.WorkflowDefinition, error)
	CanManageWorkflow(context.Context, domain.WorkspaceID, domain.UserID, domain.WorkflowID) (bool, error)
	UpdateWorkflow(context.Context, domain.WorkspaceID, domain.UserID, domain.WorkflowDefinition, uint64, bool) (domain.WorkflowDefinition, error)
	ListWorkflows(context.Context, domain.WorkspaceID, domain.UserID, domain.PageRequest) ([]domain.WorkflowDefinition, bool, domain.Cursor, error)
	AdminWorkflows(context.Context, domain.WorkspaceID, domain.UserID, domain.WorkflowSearch, domain.PageRequest) ([]domain.WorkflowDefinition, bool, domain.Cursor, error)
	AdminUnpublishWorkflows(context.Context, domain.WorkspaceID, domain.UserID, []domain.WorkflowID) error
	AddWorkflowCollaborators(context.Context, domain.WorkspaceID, domain.UserID, []domain.WorkflowID, []domain.UserID) error
	RemoveWorkflowCollaborators(context.Context, domain.WorkspaceID, domain.UserID, []domain.WorkflowID, []domain.UserID) error
	SetWorkflowTrigger(context.Context, domain.WorkspaceID, domain.UserID, domain.WorkflowTrigger, uint64) (domain.WorkflowTrigger, error)
	ListWorkflowTriggers(context.Context, domain.WorkspaceID, domain.UserID, domain.WorkflowID) ([]domain.WorkflowTrigger, error)
	RunWorkflow(context.Context, domain.WorkspaceID, domain.UserID, domain.WorkflowTriggerID, domain.ConversationID, string, string) (domain.WorkflowRun, error)
	RunAutomaticWorkflow(context.Context, domain.WorkspaceID, domain.WorkflowTriggerID, domain.ConversationID, string, string) (domain.WorkflowRun, error)
	RunWebhookTrigger(context.Context, domain.WorkspaceID, domain.WorkflowTriggerID, string, string) (domain.WorkflowRun, error)
	WebhookTriggerURL(context.Context, domain.WorkspaceID, domain.UserID, domain.WorkflowTriggerID) (string, error)
	DispatchWorkflowEventTriggers(context.Context, domain.WorkspaceID, int) (int, error)
	GetWorkflowRun(context.Context, domain.WorkspaceID, domain.UserID, domain.WorkflowRunID) (domain.WorkflowRun, error)
	WorkflowRunSteps(context.Context, domain.WorkspaceID, domain.UserID, domain.WorkflowRunID) ([]domain.WorkflowStep, error)
	CompleteFunction(context.Context, domain.WorkspaceID, domain.UserID, domain.AppID, domain.WorkflowStepID, string, string) error
	GetFunctionPermission(context.Context, domain.WorkspaceID, domain.UserID, domain.AppID, string, string) (domain.AutomationPermission, error)
	SetFunctionPermission(context.Context, domain.WorkspaceID, domain.UserID, domain.AppID, string, string, domain.AutomationPermission) (domain.AutomationPermission, error)
	GetTriggerPermission(context.Context, domain.WorkspaceID, domain.UserID, domain.AppID, domain.WorkflowTriggerID) (domain.AutomationPermission, error)
	SetTriggerPermission(context.Context, domain.WorkspaceID, domain.UserID, domain.AppID, domain.WorkflowTriggerID, domain.AutomationPermission) (domain.AutomationPermission, error)
	GetWorkflowPermission(context.Context, domain.WorkspaceID, domain.UserID, domain.WorkflowID, string) (domain.AutomationPermission, error)
	SetWorkflowPermission(context.Context, domain.WorkspaceID, domain.UserID, domain.WorkflowID, string, domain.AutomationPermission) (domain.AutomationPermission, error)
	SetFeaturedWorkflows(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, []domain.WorkflowTriggerID) error
	ListFeaturedWorkflows(context.Context, domain.WorkspaceID, domain.UserID, []domain.ConversationID) ([]domain.FeaturedWorkflow, error)
	ListFunctionWorkflowSteps(context.Context, domain.WorkspaceID, domain.UserID, domain.AppID, string, domain.WorkflowID, string, domain.AppID) ([]domain.WorkflowStepVersion, error)
	OpenDialog(context.Context, domain.WorkspaceID, domain.UserID, domain.AppID, string, string) error
	CurrentDialog(context.Context, domain.WorkspaceID, domain.UserID) (domain.Dialog, error)
	SubmitDialog(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, domain.DialogID, map[string]string, string) (domain.ViewInteractionResult, error)
	CancelDialog(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, domain.DialogID, string) error
	BotInfo(context.Context, domain.WorkspaceID, domain.UserID, domain.BotID) (domain.Bot, error)
	MigrationExchange(context.Context, domain.WorkspaceID, domain.UserID, []domain.UserID, bool) (domain.MigrationExchange, error)
	AdminDisconnectSharedConversation(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, []domain.WorkspaceID) error
	AdminConnectedChannelInfo(context.Context, domain.WorkspaceID, domain.UserID, []domain.ConversationID, []domain.WorkspaceID, domain.PageRequest) ([]domain.ConnectedChannelInfo, bool, domain.Cursor, error)
	OAuthExchange(context.Context, string, string, string, string) (domain.OAuthToken, error)
	UninstallDeveloperApp(context.Context, domain.WorkspaceID, domain.UserID, domain.AppID) error
	ListDeveloperWebhooks(context.Context, domain.WorkspaceID, domain.UserID, domain.AppID) ([]domain.DeveloperWebhook, error)
	DisableDeveloperWebhook(context.Context, domain.WorkspaceID, domain.UserID, domain.AppID, domain.IncomingWebhookID) error
	InstallDeveloperApp(context.Context, domain.WorkspaceID, domain.UserID, domain.AppID, int64, domain.ConversationID) (domain.OAuthToken, error)
	OAuthV2Exchange(context.Context, string, string, string, string, bool) (domain.OAuthToken, error)
	OAuthV2Refresh(context.Context, string, string, string) (domain.OAuthToken, error)
	OAuthV2ExchangeToken(context.Context, string, string, string) (domain.OAuthToken, error)
	// BeginShortTokenRotation and CompleteShortTokenRotation are the
	// one-time short-secret rotation pair: client id, client secret, the
	// token being rotated and, to complete, the replacement begin returned.
	BeginShortTokenRotation(context.Context, string, string, string) (string, error)
	CompleteShortTokenRotation(context.Context, string, string, string, string) (string, error)
	OpenIDConnectToken(context.Context, string, string, string, string, string, string, string) (domain.OpenIDToken, error)
	OpenIDConnectUserInfo(context.Context, string) (domain.OpenIDUserInfo, error)
	// OpenIDKeys is the public key set Sign in with Slack ID tokens verify against.
	OpenIDKeys(context.Context) ([]domain.OpenIDKey, error)
	CreateRTMConnection(context.Context, domain.WorkspaceID, domain.UserID) (domain.RTMConnection, error)
	ConsumeRTMConnection(context.Context, string) (domain.RTMConnection, error)
	CreateSocketModeConnection(context.Context, domain.SocketModeConnection) error
	ConsumeSocketModeConnection(context.Context, string) (domain.SocketModeConnection, error)
	RenewSocketModeConnection(context.Context, string, time.Time) error
	ReleaseSocketModeConnection(context.Context, string) error
	CountSocketModeConnections(context.Context, domain.AppID) (int, error)
	RecordSocketModeResponse(context.Context, domain.SocketModeResponse) error
	ClaimSocketModeResponses(context.Context, domain.AppID, string, int, time.Duration) ([]domain.SocketModeResponse, error)
	RenewSocketModeResponses(context.Context, string, []domain.SocketModeResponse, time.Duration) error
	AckSocketModeResponses(context.Context, string, []domain.SocketModeResponse) error
	ReleaseSocketModeResponses(context.Context, string, []domain.SocketModeResponse, time.Time) error
	AdminInviteConversationMembers(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, []domain.UserID) (domain.Conversation, error)
	AdminConvertConversationToPrivate(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID) (domain.Conversation, error)
	AdminConvertConversationToPublic(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID) (domain.Conversation, error)
	AdminGetConversationPrefs(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID) (domain.ConversationPrefs, error)
	AdminSetConversationPrefs(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, domain.ConversationPrefs) (domain.ConversationPrefs, error)
	PostingPermissions(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID) (domain.PostingPermissions, error)
	AdminSearchConversations(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationSearch, domain.PageRequest) (domain.ConversationPage, error)
	AdminConversationTeams(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, domain.PageRequest) ([]domain.WorkspaceID, bool, domain.Cursor, error)
	AdminSetConversationTeams(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, []domain.WorkspaceID, bool) error
	Emojis(context.Context, domain.WorkspaceID, domain.UserID) ([]domain.CustomEmoji, error)
	EmojiRevision(context.Context, domain.WorkspaceID, domain.UserID) (time.Time, error)
	AdminAddEmoji(context.Context, domain.WorkspaceID, domain.UserID, string, string) error
	AdminAddEmojiAlias(context.Context, domain.WorkspaceID, domain.UserID, string, string) error
	AdminRemoveEmoji(context.Context, domain.WorkspaceID, domain.UserID, string) error
	AdminUploadEmoji(context.Context, domain.WorkspaceID, domain.UserID, string, string, []byte) error
	OpenEmojiImage(context.Context, domain.WorkspaceID, string) (string, []byte, error)
	AdminRenameEmoji(context.Context, domain.WorkspaceID, domain.UserID, string, string) error
	UserGroupChannels(context.Context, domain.WorkspaceID, domain.UserID, domain.UserGroupID) ([]domain.ConversationID, error)
	AddUserGroupChannels(context.Context, domain.WorkspaceID, domain.UserID, domain.UserGroupID, []domain.ConversationID) error
	AdminAddUserGroupTeams(context.Context, domain.WorkspaceID, domain.UserID, domain.UserGroupID, []domain.WorkspaceID) error
	AdminRemoveUserGroupTeams(context.Context, domain.WorkspaceID, domain.UserID, domain.UserGroupID, []domain.WorkspaceID) error
	// AdminCreateUserGroup creates an organization group; the bool is is_visible.
	AdminCreateUserGroup(context.Context, domain.WorkspaceID, domain.UserID, string, string, string, bool) (domain.UserGroup, error)
	AdminFetchUserGroup(context.Context, domain.WorkspaceID, domain.UserID, domain.UserGroupID) (domain.UserGroup, error)
	AdminUpdateUserGroup(context.Context, domain.WorkspaceID, domain.UserID, domain.UserGroupID, domain.UserGroupPatch) (domain.UserGroup, error)
	AdminAddUserGroupUsers(context.Context, domain.WorkspaceID, domain.UserID, domain.UserGroupID, []domain.UserID) (domain.UserGroupMembershipResult, error)
	AdminRemoveUserGroupUsers(context.Context, domain.WorkspaceID, domain.UserID, domain.UserGroupID, []domain.UserID) error
	// AdminUploadUserGroupUsers takes the uploaded "member id, email" CSV text.
	AdminUploadUserGroupUsers(context.Context, domain.WorkspaceID, domain.UserID, domain.UserGroupID, string) (domain.UserGroupMembershipResult, error)
	RemoveUserGroupChannels(context.Context, domain.WorkspaceID, domain.UserID, domain.UserGroupID, []domain.ConversationID) error
	AdminSetWorkspaceName(context.Context, domain.WorkspaceID, domain.UserID, string) (domain.Workspace, error)
	AdminSetWorkspaceDescription(context.Context, domain.WorkspaceID, domain.UserID, string) (domain.Workspace, error)
	AdminSetWorkspaceDiscoverability(context.Context, domain.WorkspaceID, domain.UserID, domain.WorkspaceDiscoverability) (domain.Workspace, error)
	AdminSetWorkspaceIcon(context.Context, domain.WorkspaceID, domain.UserID, string) (domain.Workspace, error)
	AdminSetWorkspaceDefaultChannels(context.Context, domain.WorkspaceID, domain.UserID, []domain.ConversationID) (domain.Workspace, error)
	AdminTeamUsers(context.Context, domain.WorkspaceID, domain.UserID, domain.WorkspaceRole, domain.PageRequest) (domain.UserPage, error)
	UserByEmail(context.Context, domain.WorkspaceID, domain.UserID, string) (domain.User, error)
	SetUserProfile(context.Context, domain.WorkspaceID, domain.UserID, domain.UserID, domain.UserProfile) (domain.User, error)
	SetWorkspaceProfileField(context.Context, domain.WorkspaceID, domain.UserID, domain.ProfileFieldDefinition) (domain.ProfileFieldDefinition, error)
	WorkspaceProfileFields(context.Context, domain.WorkspaceID, domain.UserID) ([]domain.ProfileFieldDefinition, error)
	DeleteWorkspaceProfileField(context.Context, domain.WorkspaceID, domain.UserID, domain.ProfileFieldID) error
	SetUserProfileFields(context.Context, domain.WorkspaceID, domain.UserID, domain.UserID, []domain.UserProfileFieldValue) error
	UserProfileFields(context.Context, domain.WorkspaceID, domain.UserID, domain.UserID) ([]domain.UserProfileFieldValue, error)
	ScheduleUserStatus(context.Context, domain.WorkspaceID, domain.UserID, string, string, time.Time, time.Time) (domain.ScheduledStatus, error)
	ScheduledUserStatuses(context.Context, domain.WorkspaceID, domain.UserID) ([]domain.ScheduledStatus, error)
	UpdateScheduledUserStatus(context.Context, domain.WorkspaceID, domain.UserID, domain.ScheduledStatusID, string, string, time.Time, time.Time) (domain.ScheduledStatus, error)
	DeleteScheduledUserStatus(context.Context, domain.WorkspaceID, domain.UserID, domain.ScheduledStatusID) error
	SetUserPhoto(context.Context, domain.WorkspaceID, domain.UserID, string, int64, io.Reader) (domain.User, error)
	DeleteUserPhoto(context.Context, domain.WorkspaceID, domain.UserID) error
	OpenUserPhoto(context.Context, domain.WorkspaceID, domain.UserID, string) (domain.User, io.ReadCloser, error)
	SetUserPresence(context.Context, domain.WorkspaceID, domain.UserID, domain.Presence) (domain.User, error)
	DoNotDisturbInfo(context.Context, domain.WorkspaceID, domain.UserID, domain.UserID) (domain.DoNotDisturb, error)
	SetSnooze(context.Context, domain.WorkspaceID, domain.UserID, int64) (domain.DoNotDisturb, error)
	PauseNotificationsUntil(context.Context, domain.WorkspaceID, domain.UserID, time.Time) (domain.DoNotDisturb, error)
	EndSnooze(context.Context, domain.WorkspaceID, domain.UserID) (domain.DoNotDisturb, error)
	EndDND(context.Context, domain.WorkspaceID, domain.UserID) error
	Users(context.Context, domain.WorkspaceID, domain.UserID, domain.PageRequest) (domain.UserPage, error)
	ConversationMemberCount(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID) (int, error)
	ConversationMembers(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, domain.PageRequest) (domain.UserPage, error)
	IsConversationMember(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID) (bool, error)
	WorkspaceInfo(context.Context, domain.WorkspaceID, domain.UserID) (domain.Workspace, error)
	AuthorizedAppWorkspaces(context.Context, domain.WorkspaceID, domain.UserID, domain.AppID, domain.PageRequest) (domain.WorkspacePage, error)
	AdminCreateWorkspace(context.Context, domain.WorkspaceID, domain.UserID, string, string, string, domain.WorkspaceDiscoverability) (domain.Workspace, error)
	DiscoverableContacts(context.Context, domain.WorkspaceID, domain.UserID, []string) ([]domain.User, error)
	AdminAddRoleAssignments(context.Context, domain.WorkspaceID, domain.UserID, string, []string, []domain.UserID) error
	AdminRemoveRoleAssignments(context.Context, domain.WorkspaceID, domain.UserID, string, []string, []domain.UserID) error
	AdminListRoleAssignments(context.Context, domain.WorkspaceID, domain.UserID, domain.RoleAssignmentQuery, domain.PageRequest) (domain.RoleAssignmentPage, error)
	SetAppIcon(context.Context, domain.WorkspaceID, domain.UserID, domain.AppID, string) error
	ExternalAuthToken(context.Context, domain.WorkspaceID, domain.AppID, string) (domain.ExternalAuthToken, error)
	DeleteExternalAuthToken(context.Context, domain.WorkspaceID, domain.UserID, domain.AppID, string) error
	SetAppExternalAuthProvider(context.Context, string, domain.AppID, domain.ExternalAuthProviderConfig) error
	AppExternalAuthProviders(context.Context, domain.WorkspaceID, domain.UserID, domain.AppID) ([]domain.ExternalAuthProvider, error)
	StartExternalAuthConnection(context.Context, domain.WorkspaceID, domain.UserID, domain.AppID, string, string) (string, error)
	CompleteExternalAuthConnection(context.Context, domain.WorkspaceID, domain.UserID, domain.AppID, string, string, string, string) error
	BulkUpdateUserAppConnections(context.Context, domain.WorkspaceID, domain.UserID, domain.AppID, []domain.UserID, []domain.UserID) (domain.AppConnectionResult, error)
	// UpdateUserAppConnection records an app's report of a member's
	// connection: the member and the status follow the app.
	UpdateUserAppConnection(context.Context, domain.WorkspaceID, domain.UserID, domain.AppID, domain.UserID, domain.AppUserConnection) error
	AssistantSearchAvailability(context.Context, domain.WorkspaceID, domain.UserID) (domain.AssistantSearchAvailability, error)
	AssistantSearchContext(context.Context, domain.WorkspaceID, domain.UserID, string, domain.PageRequest) (domain.MessagePage, error)
	SendCallSignal(context.Context, domain.WorkspaceID, domain.UserID, domain.CallID, domain.UserID, domain.CallSignalKind, string) error
	SendHuddleReaction(context.Context, domain.WorkspaceID, domain.UserID, domain.CallID, string) error
	InviteToHuddle(context.Context, domain.WorkspaceID, domain.UserID, domain.UserID, domain.ConversationID) error
	AdminRequestExport(context.Context, domain.WorkspaceID, domain.UserID, string, map[string]int64) error
	RequestWorkflowStepResponsesExport(context.Context, domain.WorkspaceID, domain.UserID, domain.WorkflowID, string) error
	WorkflowStepResponses(context.Context, domain.WorkspaceID, domain.UserID, domain.WorkflowID, string) ([]domain.WorkflowStepResponse, error)
	AdminAnomalyAllowList(context.Context, domain.WorkspaceID, domain.UserID) (domain.AnomalyAllowList, error)
	AdminSetAnomalyAllowList(context.Context, domain.WorkspaceID, domain.UserID, []string, []string) (domain.AnomalyAllowList, error)
	TeamBillingInfo(context.Context, domain.WorkspaceID, domain.UserID) (domain.WorkspacePlan, error)
	AdminAnalytics(context.Context, domain.WorkspaceID, domain.UserID, domain.AnalyticsKind, time.Time) ([]domain.AnalyticsRow, error)
	AppActivities(context.Context, domain.WorkspaceID, domain.AppID, domain.AppActivityFilter, domain.PageRequest) (domain.AppActivityPage, error)
	AdminAppActivities(context.Context, domain.WorkspaceID, domain.UserID, domain.AppActivityFilter, domain.PageRequest) (domain.AppActivityPage, error)
	AdminLookupConversations(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationLookup, domain.PageRequest) (domain.ConversationPage, error)
	AdminBulkMoveConversations(context.Context, domain.WorkspaceID, domain.UserID, []domain.ConversationID, domain.WorkspaceID) error
	AdminSetConversationsExcludedFromAI(context.Context, domain.WorkspaceID, domain.UserID, []domain.ConversationID, bool) error
	AdminBulkSetConversationProperties(context.Context, domain.WorkspaceID, domain.UserID, []domain.ConversationID, domain.ConversationProperty) error
	AdminConversationsExcludedFromAI(context.Context, domain.WorkspaceID, domain.UserID, []domain.ConversationID) ([]domain.ConversationID, error)
	AdminLinkConversationObjects(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, string, []string) error
	AdminUnlinkConversationObjects(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, string) error
	AdminConversationObjects(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID) ([]domain.LinkedObject, error)
	AdminCreateConversationForObjects(context.Context, domain.WorkspaceID, domain.UserID, string, string, string, bool) (domain.Conversation, error)
	AdminAppConfigs(context.Context, domain.WorkspaceID, domain.UserID, []domain.AppID) ([]domain.AppConfig, error)
	AdminSetAppConfig(context.Context, domain.WorkspaceID, domain.UserID, domain.AppConfig) (domain.AppConfig, error)
	AdminClearAppResolution(context.Context, domain.WorkspaceID, domain.UserID, domain.AppID) error
	AdminAppPermission(context.Context, domain.WorkspaceID, domain.UserID, domain.AppID) (domain.AppPermission, error)
	AdminSetAppPermission(context.Context, domain.WorkspaceID, domain.UserID, domain.AppPermission) (domain.AppPermission, error)
	AdminAddAppPermissionEntities(context.Context, domain.WorkspaceID, domain.UserID, domain.AppPermissionChange) (domain.AppPermission, error)
	AdminRemoveAppPermissionEntities(context.Context, domain.WorkspaceID, domain.UserID, domain.AppPermissionChange) (domain.AppPermission, error)
	AdminMCPServers(context.Context, domain.WorkspaceID, domain.UserID, domain.PageRequest) (domain.MCPServerPage, error)
	AdminAppMCPServerPermissions(context.Context, domain.WorkspaceID, domain.UserID, domain.AppID) ([]domain.MCPServerAccess, error)
	AdminSetMCPServerPermission(context.Context, domain.WorkspaceID, domain.UserID, domain.MCPServerPermission) (domain.MCPServerPermission, error)
	SetManagedAppPermissions(context.Context, string, domain.AppID, domain.ManagedAppPermission) error
	AdminFunctionPermissions(context.Context, domain.WorkspaceID, domain.UserID, []string) ([]domain.AutomationPermission, error)
	AdminWorkflowPermissions(context.Context, domain.WorkspaceID, domain.UserID, []domain.WorkflowID) ([]domain.AutomationPermission, error)
	AdminTriggerTypePermission(context.Context, domain.WorkspaceID, domain.UserID, domain.WorkflowTriggerType) (domain.AutomationPermission, error)
	AdminSetFunctionPermission(context.Context, domain.WorkspaceID, domain.UserID, string, domain.AutomationPermission) (domain.AutomationPermission, error)
	AdminSetTriggerTypePermission(context.Context, domain.WorkspaceID, domain.UserID, domain.WorkflowTriggerType, domain.AutomationPermission) (domain.AutomationPermission, error)
	AdminCreateBarrier(context.Context, domain.WorkspaceID, domain.UserID, domain.UserGroupID, []domain.UserGroupID, []domain.BarrierSubject) (domain.InformationBarrier, error)
	AdminUpdateBarrier(context.Context, domain.WorkspaceID, domain.UserID, domain.BarrierID, domain.UserGroupID, []domain.UserGroupID, []domain.BarrierSubject) (domain.InformationBarrier, error)
	AdminDeleteBarrier(context.Context, domain.WorkspaceID, domain.UserID, domain.BarrierID) error
	AdminBarriers(context.Context, domain.WorkspaceID, domain.UserID, domain.PageRequest) (domain.InformationBarrierPage, error)
	AdminSetSessionSettings(context.Context, domain.WorkspaceID, domain.UserID, []domain.UserID, domain.SessionSettings) error
	AdminClearSessionSettings(context.Context, domain.WorkspaceID, domain.UserID, []domain.UserID) error
	AdminSessionSettings(context.Context, domain.WorkspaceID, domain.UserID, []domain.UserID) ([]domain.SessionSettings, error)
	MemberSessionSettings(context.Context, domain.WorkspaceID, domain.UserID) (domain.SessionSettings, error)
	AdminAssignAuthPolicy(context.Context, domain.WorkspaceID, domain.UserID, domain.AuthPolicyName, domain.PolicyEntityType, []string) error
	AdminRemoveAuthPolicyEntities(context.Context, domain.WorkspaceID, domain.UserID, domain.AuthPolicyName, domain.PolicyEntityType, []string) error
	AdminAuthPolicyEntities(context.Context, domain.WorkspaceID, domain.UserID, domain.AuthPolicyName, domain.PolicyEntityType, domain.PageRequest) (domain.AuthPolicyEntityPage, error)
	MemberMustUsePasswordSignIn(context.Context, domain.WorkspaceID, domain.UserID) (bool, error)
	TeamBillableInfo(context.Context, domain.WorkspaceID, domain.UserID, domain.UserID) (domain.BillableInfo, error)
	Conversations(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationListRequest) (domain.ConversationPage, error)
	OpenConversation(context.Context, domain.WorkspaceID, domain.UserID, []domain.UserID) (domain.DirectOpening, error)
	AddPeopleToDirectConversation(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, []domain.UserID, domain.DirectHistorySelection) (domain.Conversation, error)
	ConvertGroupDirectToPrivate(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, string) (domain.Conversation, error)
	CreateConversation(context.Context, domain.WorkspaceID, domain.UserID, string, bool, string) (domain.Conversation, error)
	RenameConversation(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, string) (domain.Conversation, error)
	SetConversationTopic(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, string) (domain.Conversation, error)
	SetConversationPurpose(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, string) (domain.Conversation, error)
	SetConversationArchived(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, bool) (domain.Conversation, error)
	JoinConversation(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID) (domain.Conversation, error)
	InviteConversationMembers(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, []domain.UserID) (domain.Conversation, error)
	LeaveConversation(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID) error
	KickConversationMember(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, domain.UserID) error
	MarkRead(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, domain.MessageTimestamp) (domain.ReadCursor, error)
	MarkAllRead(context.Context, domain.WorkspaceID, domain.UserID) (int, error)
	MarkConversationsRead(context.Context, domain.WorkspaceID, domain.UserID, []domain.ConversationID) (int, error)
	FollowedThreads(context.Context, domain.WorkspaceID, domain.UserID, domain.PageRequest) (domain.FollowedThreadPage, error)
	ResumeWorkflowDelays(context.Context, domain.WorkspaceID, time.Time, int) (int, error)
	SetAssistantThreadTitle(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, domain.MessageTimestamp, string) error
	SetAssistantThreadStatus(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, domain.MessageTimestamp, string, []string, domain.AgentIdentity) error
	SetAssistantThreadSuggestedPrompts(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, domain.MessageTimestamp, string, []domain.AssistantPrompt) error
	AssistantThread(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, domain.MessageTimestamp) (domain.AssistantThread, error)
	SetTyping(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID) error
	TypingSignals(context.Context, domain.WorkspaceID, domain.UserID) ([]domain.TypingSignal, error)
	TypingIn(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID) ([]domain.TypingSignal, error)
	RecordActivity(context.Context, domain.WorkspaceID, domain.UserID) error
	OpenClientConnection(context.Context, domain.WorkspaceID, domain.UserID) (domain.ClientConnection, error)
	RenewClientConnection(context.Context, domain.WorkspaceID, domain.UserID, domain.ClientConnectionID) (domain.ClientConnection, error)
	CloseClientConnection(context.Context, domain.WorkspaceID, domain.UserID, domain.ClientConnectionID) error
	ClientConnectionCount(context.Context, domain.WorkspaceID, domain.UserID) (int, error)
	MemberPreferences(context.Context, domain.WorkspaceID, domain.UserID) (map[string]string, error)
	SetMemberPreference(context.Context, domain.WorkspaceID, domain.UserID, string, string) error
	ReadCursor(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID) (domain.ReadCursor, error)
	MessageAt(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, domain.MessageTimestamp) (domain.Message, error)
	ThreadSummaries(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, []domain.MessageTimestamp) (map[domain.MessageTimestamp]domain.ThreadSummary, error)
	MessageAnnotations(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, []domain.MessageID) (map[domain.MessageID]domain.MessageAnnotation, error)
	WorkspaceNotificationPreferences(context.Context, domain.WorkspaceID, domain.UserID) (domain.WorkspaceNotificationPreferences, error)
	SetWorkspaceNotificationPreferences(context.Context, domain.WorkspaceID, domain.UserID, domain.NotificationLevel, []string, bool, bool, bool) (domain.WorkspaceNotificationPreferences, error)
	SetNotificationSchedule(context.Context, domain.WorkspaceID, domain.UserID, domain.NotificationSchedule) (domain.WorkspaceNotificationPreferences, error)
	SetNotificationVIP(context.Context, domain.WorkspaceID, domain.UserID, domain.UserID, bool) error
	ConversationNotificationPreferences(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID) (domain.ConversationNotificationPreferences, error)
	SidebarActivity(context.Context, domain.WorkspaceID, domain.UserID, []domain.ConversationID) (map[domain.ConversationID]domain.ConversationActivity, error)
	SetConversationNotificationPreferences(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, domain.NotificationLevel, bool) (domain.ConversationNotificationPreferences, error)
	ThreadFollowed(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, domain.MessageTimestamp) (bool, error)
	SetThreadFollowed(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, domain.MessageTimestamp, bool) error
	Activity(context.Context, domain.WorkspaceID, domain.UserID, domain.ActivityQuery) (domain.ActivityPage, error)
	MutateActivity(context.Context, domain.WorkspaceID, domain.UserID, []domain.ActivityID, domain.ActivityMutation) error
	ActivityPreferences(context.Context, domain.WorkspaceID, domain.UserID) (domain.ActivityPreferences, error)
	SetActivityPreferences(context.Context, domain.WorkspaceID, domain.UserID, domain.ActivityLayout) (domain.ActivityPreferences, error)
	CreateActivitySavedView(context.Context, domain.WorkspaceID, domain.UserID, string, []domain.ActivityKind) (domain.ActivitySavedView, error)
	DeleteActivitySavedView(context.Context, domain.WorkspaceID, domain.UserID, domain.ActivitySavedViewID) error
	SidebarSections(context.Context, domain.WorkspaceID, domain.UserID) ([]domain.SidebarSection, error)
	CreateSidebarSection(context.Context, domain.WorkspaceID, domain.UserID, string) (domain.SidebarSection, error)
	RenameSidebarSection(context.Context, domain.WorkspaceID, domain.UserID, domain.SidebarSectionID, string) error
	SetSidebarSectionCollapsed(context.Context, domain.WorkspaceID, domain.UserID, domain.SidebarSectionID, bool) error
	SetSidebarSectionNotificationLevel(context.Context, domain.WorkspaceID, domain.UserID, domain.SidebarSectionID, domain.NotificationLevel) error
	DeleteSidebarSection(context.Context, domain.WorkspaceID, domain.UserID, domain.SidebarSectionID) error
	ReorderSidebarSections(context.Context, domain.WorkspaceID, domain.UserID, []domain.SidebarSectionID) error
	AssignConversationToSidebarSection(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, domain.SidebarSectionID, domain.ConversationID) error
	AddReaction(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, domain.MessageTimestamp, string) error
	RemoveReaction(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, domain.MessageTimestamp, string) error
	Reactions(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, domain.MessageTimestamp, domain.PageRequest) ([]domain.Reaction, domain.Cursor, bool, error)
	UserReactions(context.Context, domain.WorkspaceID, domain.UserID, domain.PageRequest) (domain.UserReactionPage, error)
	RecentReactions(context.Context, domain.WorkspaceID, domain.UserID, int) ([]string, error)
	AddPin(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, domain.MessageTimestamp) error
	RemovePin(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, domain.MessageTimestamp) error
	Pins(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, domain.PageRequest) ([]domain.Pin, domain.Cursor, bool, error)
	AddStar(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, domain.MessageTimestamp) error
	RemoveStar(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, domain.MessageTimestamp) error
	Stars(context.Context, domain.WorkspaceID, domain.UserID, domain.PageRequest) (domain.StarPage, error)
	AddToSaved(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, domain.MessageTimestamp) (domain.SavedItem, error)
	SavedItemForMessage(context.Context, domain.WorkspaceID, domain.UserID, domain.MessageID) (domain.SavedItem, error)
	SavedItemsForMessages(context.Context, domain.WorkspaceID, domain.UserID, []domain.MessageID) ([]domain.SavedItem, error)
	SavedItems(context.Context, domain.WorkspaceID, domain.UserID, domain.PageRequest) (domain.SavedItemPage, error)
	RemoveSavedItem(context.Context, domain.WorkspaceID, domain.UserID, domain.SavedItemID) error
	// ClearSavedItems is Saved's clean-up "remove all saved items"; it reports
	// how many it removed.
	ClearSavedItems(context.Context, domain.WorkspaceID, domain.UserID) (int, error)
	// MoveSavedItemToTodo is Saved's clean-up "move to To-dos": the item leaves
	// Saved and becomes a to-do linked to its message, in one step.
	MoveSavedItemToTodo(context.Context, domain.WorkspaceID, domain.UserID, domain.SavedItemID) (domain.Todo, error)
	AddBookmark(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, string, domain.BookmarkType, string, string, string, string, string) (domain.Bookmark, error)
	EditBookmark(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, domain.BookmarkID, domain.BookmarkUpdate) (domain.Bookmark, error)
	Bookmarks(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID) ([]domain.Bookmark, error)
	RemoveBookmark(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, domain.BookmarkID) error
	AddReminder(context.Context, domain.WorkspaceID, domain.UserID, domain.UserID, string, domain.ReminderSchedule) (domain.Reminder, error)
	CompleteReminder(context.Context, domain.WorkspaceID, domain.UserID, domain.ReminderID) error
	DeleteReminder(context.Context, domain.WorkspaceID, domain.UserID, domain.ReminderID) error
	ReminderInfo(context.Context, domain.WorkspaceID, domain.UserID, domain.ReminderID) (domain.Reminder, error)
	Reminders(context.Context, domain.WorkspaceID, domain.UserID, domain.PageRequest) (domain.ReminderPage, error)
	CreateTodo(context.Context, domain.WorkspaceID, domain.UserID, domain.TodoRequest) (domain.Todo, error)
	TodoInfo(context.Context, domain.WorkspaceID, domain.UserID, domain.TodoID) (domain.Todo, error)
	Todos(context.Context, domain.WorkspaceID, domain.UserID, domain.TodoQuery) (domain.TodoPage, error)
	EditTodo(context.Context, domain.WorkspaceID, domain.UserID, domain.TodoID, domain.TodoEdit) (domain.Todo, error)
	// SetTodoReminder is Edit reminder; the zero timing is Clear due date.
	SetTodoReminder(context.Context, domain.WorkspaceID, domain.UserID, domain.TodoID, domain.ReminderTiming) (domain.Todo, error)
	SetTodoDone(context.Context, domain.WorkspaceID, domain.UserID, domain.TodoID, bool) error
	DeleteTodo(context.Context, domain.WorkspaceID, domain.UserID, domain.TodoID) error
	// AcknowledgeTodoReminders clears the due-reminder badge on To-dos and
	// Activity.
	AcknowledgeTodoReminders(context.Context, domain.WorkspaceID, domain.UserID) error
	CreateChannelReminder(context.Context, domain.WorkspaceID, domain.UserID, domain.ChannelReminderRequest) (domain.ChannelReminder, error)
	ChannelReminders(context.Context, domain.WorkspaceID, domain.UserID, domain.PageRequest) (domain.ChannelReminderPage, error)
	DeleteChannelReminder(context.Context, domain.WorkspaceID, domain.UserID, domain.ChannelReminderID) error
	ScheduleMessage(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, string, time.Time) (domain.ScheduledMessage, error)
	ScheduleMessageWithBlocks(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, string, string, time.Time) (domain.ScheduledMessage, error)
	ScheduleMessageWithBlocksAndAttachments(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, string, string, string, time.Time) (domain.ScheduledMessage, error)
	ScheduleMessageAs(context.Context, domain.WorkspaceID, domain.UserID, domain.ScheduledMessageRequest) (domain.ScheduledMessage, error)
	PostScheduledMessage(context.Context, domain.WorkspaceID, domain.ScheduledMessageID) (domain.Message, error)
	ScheduledMessages(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, domain.PageRequest) (domain.ScheduledMessagePage, error)
	ScheduledMessagesForCredential(context.Context, domain.WorkspaceID, domain.UserID, domain.ScheduledMessageQuery) (domain.ScheduledMessagePage, error)
	ScheduledMessageHistory(context.Context, domain.WorkspaceID, domain.UserID, bool, domain.PageRequest) (domain.ScheduledMessagePage, error)
	UpdateScheduledMessage(context.Context, domain.WorkspaceID, domain.UserID, domain.ScheduledMessageID, domain.ConversationID, string, time.Time) (domain.ScheduledMessage, error)
	SendScheduledMessageNow(context.Context, domain.WorkspaceID, domain.UserID, domain.ScheduledMessageID) (domain.Message, error)
	DeleteScheduledMessage(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, domain.ScheduledMessageID) error
	DeleteScheduledMessageForCredential(context.Context, domain.WorkspaceID, domain.UserID, string, domain.ConversationID, domain.ScheduledMessageID) error
	SaveDraft(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, domain.MessageTimestamp, string) (domain.Draft, error)
	SaveDraftWithAttachments(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, domain.MessageTimestamp, string, []domain.DraftAttachment) (domain.Draft, error)
	Draft(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, domain.MessageTimestamp) (domain.Draft, error)
	Drafts(context.Context, domain.WorkspaceID, domain.UserID, domain.PageRequest) (domain.DraftPage, error)
	DeleteDraft(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, domain.MessageTimestamp) error
	SentMessages(context.Context, domain.WorkspaceID, domain.UserID, domain.PageRequest) (domain.MessagePage, error)
	CreateUserGroup(context.Context, domain.WorkspaceID, domain.UserID, string, string, string, []domain.ConversationID) (domain.UserGroup, error)
	UpdateUserGroup(context.Context, domain.WorkspaceID, domain.UserID, domain.UserGroupID, string, string, string, []domain.ConversationID) (domain.UserGroup, error)
	SetUserGroupEnabled(context.Context, domain.WorkspaceID, domain.UserID, domain.UserGroupID, bool) (domain.UserGroup, error)
	ListUserGroups(context.Context, domain.WorkspaceID, domain.UserID, bool, domain.PageRequest) (domain.UserGroupPage, error)
	// UserGroupUsers' bool is usergroups.users.list's include_disabled.
	UserGroupUsers(context.Context, domain.WorkspaceID, domain.UserID, domain.UserGroupID, bool) ([]domain.UserID, error)
	SetUserGroupUsers(context.Context, domain.WorkspaceID, domain.UserID, domain.UserGroupID, []domain.UserID) (domain.UserGroup, error)
	// AddCall's last argument is the member the call is attributed to; empty
	// is the caller.
	AddCall(context.Context, domain.WorkspaceID, domain.UserID, string, string, string, string, string, time.Time, []domain.CallParticipant, domain.UserID) (domain.Call, error)
	// The huddle family takes a conversation rather than a call identifier: a
	// conversation has at most one running huddle, and naming the conversation
	// is what lets two concurrent starts converge on one.
	StartHuddle(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, string) (domain.Call, error)
	JoinHuddle(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID) (domain.Call, error)
	LeaveHuddle(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID) (domain.Call, error)
	EndHuddle(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID) (domain.Call, error)
	ActiveHuddle(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID) (domain.Call, error)
	GetCall(context.Context, domain.WorkspaceID, domain.UserID, domain.CallID) (domain.Call, error)
	UpdateCall(context.Context, domain.WorkspaceID, domain.UserID, domain.CallID, string, string, string) (domain.Call, error)
	EndCall(context.Context, domain.WorkspaceID, domain.UserID, domain.CallID, int64) error
	AddCallParticipants(context.Context, domain.WorkspaceID, domain.UserID, domain.CallID, []domain.CallParticipant) error
	RemoveCallParticipants(context.Context, domain.WorkspaceID, domain.UserID, domain.CallID, []domain.CallParticipant) error
	Search(context.Context, domain.WorkspaceID, domain.UserID, string, domain.PageRequest) (domain.MessagePage, error)
	SearchMessages(context.Context, domain.WorkspaceID, domain.UserID, domain.MessageSearchRequest) (domain.MessagePage, error)
	SearchFiles(context.Context, domain.WorkspaceID, domain.UserID, domain.FileSearchRequest) (domain.FilePage, error)
	RecordSearch(context.Context, domain.WorkspaceID, domain.UserID, string) error
	RecentSearches(context.Context, domain.WorkspaceID, domain.UserID, int) ([]domain.SearchHistoryEntry, error)
	UploadFile(context.Context, domain.WorkspaceID, domain.UserID, string, string, string, string, int64, io.Reader) (domain.File, error)
	CreateExternalUpload(context.Context, domain.WorkspaceID, domain.UserID, domain.ExternalUploadRequest) (domain.ExternalUpload, error)
	UploadExternalFile(context.Context, domain.ExternalUploadID, int64, io.Reader) error
	CompleteExternalUpload(context.Context, domain.WorkspaceID, domain.UserID, domain.ExternalUploadID, string, []domain.ConversationID, string, string, domain.MessageTimestamp) (domain.File, error)
	CompleteExternalUploads(context.Context, domain.WorkspaceID, domain.UserID, []domain.ExternalUploadCompletion, []domain.ConversationID, string, string, domain.MessageTimestamp, bool) ([]domain.File, error)
	OpenFile(context.Context, domain.WorkspaceID, domain.UserID, domain.FileID) (domain.File, io.ReadCloser, error)
	FileInfo(context.Context, domain.WorkspaceID, domain.UserID, domain.FileID) (domain.File, error)
	DeleteFile(context.Context, domain.WorkspaceID, domain.UserID, domain.FileID) error
	SetFileDescription(context.Context, domain.WorkspaceID, domain.UserID, domain.FileID, string) error
	DeleteFileComment(context.Context, domain.WorkspaceID, domain.UserID, domain.FileID, domain.FileCommentID) error
	ShareFilePublic(context.Context, domain.WorkspaceID, domain.UserID, domain.FileID) (domain.File, error)
	RevokeFilePublic(context.Context, domain.WorkspaceID, domain.UserID, domain.FileID) (domain.File, error)
	OpenPublicFile(context.Context, string) (domain.File, io.ReadCloser, error)
	Files(context.Context, domain.WorkspaceID, domain.UserID, domain.PageRequest) (domain.FilePage, error)
	AddRemoteFile(context.Context, domain.WorkspaceID, domain.UserID, domain.RemoteFile) (domain.RemoteFile, error)
	RemoteFileInfo(context.Context, domain.WorkspaceID, domain.UserID, domain.RemoteFileLookup) (domain.RemoteFile, error)
	RemoteFiles(context.Context, domain.WorkspaceID, domain.UserID, domain.RemoteFileFilter, domain.PageRequest) (domain.RemoteFilePage, error)
	RemoveRemoteFile(context.Context, domain.WorkspaceID, domain.UserID, domain.RemoteFileLookup) error
	ShareRemoteFile(context.Context, domain.WorkspaceID, domain.UserID, domain.RemoteFileLookup, []domain.ConversationID) (domain.RemoteFile, error)
	UpdateRemoteFile(context.Context, domain.WorkspaceID, domain.UserID, domain.RemoteFileUpdate) (domain.RemoteFile, error)
	CreateCanvas(context.Context, domain.WorkspaceID, domain.UserID, string, string, domain.ConversationID) (domain.Canvas, error)
	CreateConversationCanvas(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID, string, string) (domain.Canvas, error)
	ConversationCanvas(context.Context, domain.WorkspaceID, domain.UserID, domain.ConversationID) (domain.Canvas, error)
	Canvas(context.Context, domain.WorkspaceID, domain.UserID, domain.CanvasID) (domain.Canvas, error)
	CanvasAccess(context.Context, domain.WorkspaceID, domain.UserID, domain.CanvasID) (domain.CanvasAccess, error)
	Canvases(context.Context, domain.WorkspaceID, domain.UserID, domain.PageRequest) (domain.CanvasPage, error)
	SearchCanvases(context.Context, domain.WorkspaceID, domain.UserID, domain.CanvasSearchRequest) (domain.CanvasPage, error)
	CanvasRevisions(context.Context, domain.WorkspaceID, domain.UserID, domain.CanvasID, domain.PageRequest) (domain.CanvasRevisionPage, error)
	CanvasGrants(context.Context, domain.WorkspaceID, domain.UserID, domain.CanvasID) ([]domain.CanvasAccess, error)
	ListGrants(context.Context, domain.WorkspaceID, domain.UserID, domain.ListID) ([]domain.ListAccess, error)
	CommentOnCanvas(context.Context, domain.WorkspaceID, domain.UserID, domain.CanvasID, string, string) (domain.CanvasComment, error)
	CanvasComments(context.Context, domain.WorkspaceID, domain.UserID, domain.CanvasID, domain.PageRequest) (domain.CanvasCommentPage, error)
	DeleteCanvasComment(context.Context, domain.WorkspaceID, domain.UserID, domain.CanvasCommentID) error
	RestoreCanvasRevision(context.Context, domain.WorkspaceID, domain.UserID, domain.CanvasID, int64) (domain.Canvas, error)
	SearchPeople(context.Context, domain.WorkspaceID, domain.UserID, string, domain.PageRequest) (domain.UserPage, error)
	SearchChannels(context.Context, domain.WorkspaceID, domain.UserID, string, domain.PageRequest) (domain.ConversationPage, error)
	EditCanvas(context.Context, domain.WorkspaceID, domain.UserID, domain.CanvasID, string) error
	// SaveCanvasMarkdown makes the canvas the markdown given, as the web
	// editor writes it: the whole document at once, refused with
	// store.ErrConflict when the canvas is no longer at the version the
	// editor opened. It answers how many sections changed and the version the
	// canvas is now at, which the editor saves against next.
	SaveCanvasMarkdown(context.Context, domain.WorkspaceID, domain.UserID, domain.CanvasID, int64, string) (int, int64, error)
	// EditCanvasText applies an editor's ops (package crdt) to the canvas's
	// collaborative text and makes its sections what the text says. Ops from
	// any number of editors merge, so nothing is refused as stale; an op the
	// canvas cannot place is domain.ErrInvalidCanvas. It answers the version
	// the canvas is at.
	EditCanvasText(context.Context, domain.WorkspaceID, domain.UserID, domain.CanvasID, []crdt.Op) (int64, error)
	// SetCanvasPresence says one page (its session) has the canvas open, with
	// its cursor (and selection) at characters of the text or nowhere;
	// leaving removes it.
	// CanvasPresence reports the pages open on a canvas, named for the
	// reader. Both take read access; see domain.CanvasPresence.
	SetCanvasPresence(context.Context, domain.WorkspaceID, domain.UserID, domain.CanvasID, string, domain.CanvasCursor, bool) error
	CanvasPresence(context.Context, domain.WorkspaceID, domain.UserID, domain.CanvasID) ([]domain.CanvasPresence, error)
	DeleteCanvas(context.Context, domain.WorkspaceID, domain.UserID, domain.CanvasID) error
	SetCanvasAccess(context.Context, domain.WorkspaceID, domain.UserID, domain.CanvasID, domain.AccessLevel, []domain.ConversationID, []domain.UserID) error
	DeleteCanvasAccess(context.Context, domain.WorkspaceID, domain.UserID, domain.CanvasID, []domain.ConversationID, []domain.UserID) error
	LookupCanvasSections(context.Context, domain.WorkspaceID, domain.UserID, domain.CanvasID, string) ([]domain.CanvasSection, error)
	CreateList(context.Context, domain.WorkspaceID, domain.UserID, string, string, string, domain.ListID, bool, bool) (domain.List, error)
	SaveListAsTemplate(context.Context, domain.WorkspaceID, domain.UserID, domain.ListID, string, string, bool) (domain.ListTemplate, error)
	WorkspaceListTemplates(context.Context, domain.WorkspaceID, domain.UserID) ([]domain.ListTemplate, error)
	CreateListFromTemplate(context.Context, domain.WorkspaceID, domain.UserID, domain.ListTemplateID, string) (domain.List, error)
	DeleteListTemplate(context.Context, domain.WorkspaceID, domain.UserID, domain.ListTemplateID) error
	List(context.Context, domain.WorkspaceID, domain.UserID, domain.ListID) (domain.List, error)
	ListAccess(context.Context, domain.WorkspaceID, domain.UserID, domain.ListID) (domain.ListAccess, error)
	Lists(context.Context, domain.WorkspaceID, domain.UserID, domain.PageRequest) (domain.ListPage, error)
	SearchLists(context.Context, domain.WorkspaceID, domain.UserID, domain.ListSearchRequest) (domain.ListPage, error)
	UpdateList(context.Context, domain.WorkspaceID, domain.UserID, domain.ListID, string, string, bool, bool) (domain.List, error)
	// CreateListItem's last argument is an item of the same list to copy.
	CreateListItem(context.Context, domain.WorkspaceID, domain.UserID, domain.ListID, domain.ListItemID, string, domain.ListItemID) (domain.ListItem, error)
	GetListItem(context.Context, domain.WorkspaceID, domain.UserID, domain.ListID, domain.ListItemID) (domain.ListItem, error)
	ListItems(context.Context, domain.WorkspaceID, domain.UserID, domain.ListID, domain.PageRequest, bool) (domain.ListItemPage, error)
	UpdateListItem(context.Context, domain.WorkspaceID, domain.UserID, domain.ListID, domain.ListItemID, string, bool) (domain.ListItem, error)
	AssignListItem(context.Context, domain.WorkspaceID, domain.UserID, domain.ListID, domain.ListItemID, domain.UserID, time.Time) (domain.ListItem, error)
	AddListColumn(context.Context, domain.WorkspaceID, domain.UserID, domain.ListID, string, domain.ListColumnType, []string) (domain.List, error)
	RemoveListColumn(context.Context, domain.WorkspaceID, domain.UserID, domain.ListID, string) (domain.List, error)
	ListAccessFor(context.Context, domain.WorkspaceID, domain.UserID, domain.ListID) error
	UpdateListCells(context.Context, domain.WorkspaceID, domain.UserID, domain.ListID, string) ([]domain.ListItem, error)
	DeleteListItems(context.Context, domain.WorkspaceID, domain.UserID, domain.ListID, []domain.ListItemID) error
	SetListAccess(context.Context, domain.WorkspaceID, domain.UserID, domain.ListID, domain.AccessLevel, []domain.ConversationID, []domain.UserID) error
	DeleteListAccess(context.Context, domain.WorkspaceID, domain.UserID, domain.ListID, []domain.ConversationID, []domain.UserID) error
	StartListDownload(context.Context, domain.WorkspaceID, domain.UserID, domain.ListID, bool) (domain.ListDownload, error)
	GetListDownload(context.Context, domain.WorkspaceID, domain.UserID, domain.ListDownloadID) (domain.ListDownload, error)
	CommentOnListItem(context.Context, domain.WorkspaceID, domain.UserID, domain.ListID, domain.ListItemID, string) (domain.ListItemComment, error)
	ListItemComments(context.Context, domain.WorkspaceID, domain.UserID, domain.ListID, domain.ListItemID, domain.PageRequest) (domain.ListItemCommentPage, error)
	DeleteListItemComment(context.Context, domain.WorkspaceID, domain.UserID, domain.ListItemCommentID) error
	AttachFileToListItem(context.Context, domain.WorkspaceID, domain.UserID, domain.ListID, domain.ListItemID, domain.FileID) (domain.ListItemFile, error)
	ListItemFiles(context.Context, domain.WorkspaceID, domain.UserID, domain.ListID, domain.ListItemID) ([]domain.File, error)
	DetachFileFromListItem(context.Context, domain.WorkspaceID, domain.UserID, domain.ListID, domain.ListItemID, domain.FileID) error
	PresentEntityDetails(context.Context, domain.WorkspaceID, domain.UserID, string, string, bool, string, string) error
	PresentEntityComments(context.Context, domain.WorkspaceID, domain.UserID, string, string, string, bool, string, bool, string, string) error
	AcknowledgeEntityCommentAction(context.Context, domain.WorkspaceID, domain.UserID, string, string, string) error
	// LatestEventSequence is the journal head a new live stream for this
	// member opens at. The raw workspace journal (events.Source) is
	// deliberately not part of this surface: it carries records about
	// conversations a reader is not in. Readers use ListUserEventsAfter or
	// ListAppEventsAfter, which filter by audience.
	LatestEventSequence(context.Context, domain.WorkspaceID, domain.UserID) (uint64, error)
}
