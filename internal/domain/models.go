package domain

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// directKeySeparator joins the parts of a direct conversation key. It is the
// ASCII unit separator rather than NUL: PostgreSQL text rejects a NUL byte, so
// a NUL-joined key made every direct message fail to open on that profile.
const directKeySeparator = "\x1f"

// DirectConversationKey is the canonical identity of a direct conversation:
// its workspace and its exact, order-independent member set.
func DirectConversationKey(workspaceID WorkspaceID, members []UserID) string {
	values := make([]string, 0, len(members))
	for _, member := range members {
		values = append(values, string(member))
	}
	sort.Strings(values)
	return string(workspaceID) + directKeySeparator + strings.Join(values, directKeySeparator)
}

type Workspace struct {
	ID                WorkspaceID
	Domain            string
	Name              string
	Description       string
	Discoverability   WorkspaceDiscoverability
	IconURL           string
	DefaultChannelIDs []ConversationID
	Plan              WorkspacePlan
}

type WorkspaceDiscoverability string

const (
	WorkspaceDiscoverabilityOpen       WorkspaceDiscoverability = "open"
	WorkspaceDiscoverabilityInviteOnly WorkspaceDiscoverability = "invite_only"
	WorkspaceDiscoverabilityClosed     WorkspaceDiscoverability = "closed"
	WorkspaceDiscoverabilityUnlisted   WorkspaceDiscoverability = "unlisted"
)

func (value WorkspaceDiscoverability) Valid() bool {
	switch value {
	case WorkspaceDiscoverabilityOpen, WorkspaceDiscoverabilityInviteOnly, WorkspaceDiscoverabilityClosed, WorkspaceDiscoverabilityUnlisted:
		return true
	default:
		return false
	}
}

type WorkspaceRole string

const (
	WorkspaceRoleMember WorkspaceRole = "member"
	WorkspaceRoleAdmin  WorkspaceRole = "admin"
	WorkspaceRoleOwner  WorkspaceRole = "owner"
)

// Rank orders the workspace roles so authority can be compared rather than
// enumerated. An unrecognised role ranks below every real one, so a corrupt or
// future value can never be read as authority.
//
// The three roles were previously compared by equality at each call site, which
// made Admin and Owner interchangeable everywhere: an administrator could grant
// themselves Owner and demote the real owner, because "is an administrator" was
// the only question anyone asked.
func (r WorkspaceRole) Rank() int {
	switch r {
	case WorkspaceRoleOwner:
		return 3
	case WorkspaceRoleAdmin:
		return 2
	case WorkspaceRoleMember:
		return 1
	default:
		return 0
	}
}

// Outranks reports whether r holds strictly more authority than other.
func (r WorkspaceRole) Outranks(other WorkspaceRole) bool { return r.Rank() > other.Rank() }

type WorkspaceMembership struct {
	WorkspaceID     WorkspaceID
	UserID          UserID
	Role            WorkspaceRole
	Active          bool
	Restricted      bool
	UltraRestricted bool
	// PrimaryOwner marks the one owner Slack calls the primary owner. A
	// workspace has at most one, and has one whenever it has any owner.
	PrimaryOwner bool
}

// Guest reports Slack's two guest membership tiers. Restricted is a
// multi-channel guest and UltraRestricted is a single-channel guest.
func (membership WorkspaceMembership) Guest() bool {
	return membership.Restricted || membership.UltraRestricted
}

// WorkspaceMembershipSummary is one workspace a person belongs to, with the
// identity they hold there. A user row belongs to exactly one workspace, so the
// same person in two workspaces is two rows sharing an email address — which is
// why a switcher resolves by address and reports the local identity for each.
type WorkspaceMembershipSummary struct {
	Workspace Workspace
	UserID    UserID
	Role      WorkspaceRole
}

type BillableUser struct {
	UserID        UserID
	BillingActive bool
}

// WorkspacePlan is which Slack plan a workspace is on. team.billing.info reports
// it, and several enterprise surfaces are gated on it, so the value is a type
// rather than a free string that could name a plan nobody sells.
type WorkspacePlan string

const (
	PlanFree       WorkspacePlan = ""
	PlanStandard   WorkspacePlan = "std"
	PlanPlus       WorkspacePlan = "plus"
	PlanEnterprise WorkspacePlan = "compliance"
)

func (plan WorkspacePlan) Valid() bool {
	switch plan {
	case PlanFree, PlanStandard, PlanPlus, PlanEnterprise:
		return true
	}
	return false
}

// AnomalyAllowList is what an administrator has told audit not to flag. Slack
// keeps the addresses and the reasons together, because a reason without the
// address it excuses explains nothing.
type AnomalyAllowList struct {
	WorkspaceID WorkspaceID
	IPAddresses []string
	Reasons     []string
	UpdatedAt   time.Time
}

type BillableInfo struct {
	Users []BillableUser
}

type UserProfile struct {
	DisplayName string
	// Title and Pronouns are the member-editable standard fields Slack's
	// profile carries beside the display name ("Title", "Pronouns").
	Title    string
	Pronouns string
	// FirstName and LastName are the two parts of the member's full name, which
	// Slack's profile carries beside real_name and lets the member set; the
	// user's RealName is always the two joined. Both are empty for a member
	// whose name was never written through the profile, whose parts are then
	// read from RealName (see User.NameParts).
	FirstName string
	LastName  string
	// Phone is the member-editable phone number Slack's profile carries.
	Phone string
	// Timezone is the member's IANA zone, which Slack reports on the user
	// object as tz and uses for a profile's "local time". It travels with the
	// profile because every member-editable fact about a member already does;
	// empty means unknown, which is rendered as no local time rather than a
	// guessed UTC.
	Timezone         string
	StatusText       string
	StatusEmoji      string
	StatusExpiration time.Time
	// ActiveScheduledStatusID is internal lifecycle fencing. It is deliberately
	// absent from Slack Web API profile JSON.
	ActiveScheduledStatusID ScheduledStatusID
	Image24                 string
	Image32                 string
	Image48                 string
	Image72                 string
	Image192                string
	Image512                string
	Image1024               string
}

// ScheduledStatus is a first-party Slack client feature, not a Slack Web API
// resource. Slack lets a member keep at most five future statuses, edit or
// cancel them before they start, and chooses the resulting current-status
// expiration from the scheduled end time.
type ScheduledStatus struct {
	ID          ScheduledStatusID
	WorkspaceID WorkspaceID
	UserID      UserID
	StatusText  string
	StatusEmoji string
	StartsAt    time.Time
	EndsAt      time.Time
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

type User struct {
	ID          UserID
	WorkspaceID WorkspaceID
	Email       string
	Name        string
	RealName    string
	Profile     UserProfile
	Presence    Presence
	// LastActiveAt is the most recent moment this member was observed
	// interacting. It drives automatic presence and nothing else; it is not a
	// login record and carries no session identity.
	LastActiveAt time.Time
	// ConnectedUntil is when the member's last open client connection lapses
	// unless it is renewed: while it is ahead, at least one client — a web
	// client's event stream or an RTM socket — is connected. Zero is never
	// connected.
	ConnectedUntil time.Time
	Deleted        bool
	// Updated is when the member's record — identity, profile, status, or
	// activation — last changed. It is zero for a record last written before
	// schema 181, which kept no such instant.
	Updated time.Time
	// HuddleCallID is the huddle the member is in right now, empty when they
	// are in none. Only the huddle mutations write it, in the transaction that
	// moves the member in or out, so it never names a huddle the member has
	// left or one that has ended. Slack's profile reports it as huddle_state
	// and huddle_state_call_id (see HuddleState).
	HuddleCallID CallID

	// The fields below are not stored with the user. The service derives them
	// from the member's workspace membership and from the bot, if any, the
	// account belongs to, because Slack's user object reports both.

	// BotID and AppID name the bot and app a bot user belongs to; both are
	// empty for a person.
	BotID BotID
	AppID AppID
	// Role, Restricted and UltraRestricted are the member's workspace role and
	// guest tier.
	Role            WorkspaceRole
	Restricted      bool
	UltraRestricted bool
	PrimaryOwner    bool
	// Locale is the language the member chose (LanguagePreference), empty
	// when they chose none.
	Locale string
}

// SlackDomain is the workspace's subdomain as Slack reports it. A workspace
// created through admin.teams.create names one; a workspace seeded or migrated
// without one is addressed by its lower-cased identifier, which is unique where
// a name is not. team.info reported an empty domain for every such workspace.
func (w Workspace) SlackDomain() string {
	if value := strings.TrimSpace(w.Domain); value != "" {
		return value
	}
	return strings.ToLower(string(w.ID))
}

// NameParts is the member's first and last name as Slack's profile reports
// them: the stored parts, or, for a member whose name was never written through
// the profile, RealName split at its first space.
// ShownName is how a member is named to other people: their display name,
// else their full name, else their handle, else their ID.
func (u User) ShownName() string {
	for _, candidate := range []string{u.Profile.DisplayName, u.RealName, u.Name} {
		if trimmed := strings.TrimSpace(candidate); trimmed != "" {
			return trimmed
		}
	}
	return string(u.ID)
}

func (u User) NameParts() (string, string) {
	if u.Profile.FirstName != "" || u.Profile.LastName != "" {
		return u.Profile.FirstName, u.Profile.LastName
	}
	first, last, _ := strings.Cut(strings.TrimSpace(u.RealName), " ")
	return first, strings.TrimSpace(last)
}

// JoinRealName is the full name a first and last name make.
func JoinRealName(first, last string) string {
	return strings.TrimSpace(strings.TrimSpace(first) + " " + strings.TrimSpace(last))
}

// The values Slack's profile carries in huddle_state. Slack publishes them in
// the user_huddle_changed reference's example (in a huddle) and in every
// users.info profile of a member who is not in one.
const (
	HuddleStateInAHuddle    = "in_a_huddle"
	HuddleStateDefaultUnset = "default_unset"
)

// HuddleState is the member's huddle_state: in_a_huddle while HuddleCallID
// names a huddle, default_unset otherwise.
func (u User) HuddleState() string {
	if u.HuddleCallID != "" {
		return HuddleStateInAHuddle
	}
	return HuddleStateDefaultUnset
}

// IsBot reports whether the account is an app's bot user rather than a person.
func (u User) IsBot() bool {
	return u.BotID != ""
}

type AdminUser struct {
	User       User
	Membership WorkspaceMembership
}

type AdminUserPage struct {
	Users      []AdminUser
	NextCursor Cursor
	HasMore    bool
}

type CustomEmoji struct {
	WorkspaceID WorkspaceID
	Name        string
	URL         string
	AliasFor    string
	// CreatedAt and CreatedBy are admin.emoji.list's date_created and
	// uploaded_by. Rows written before they were recorded carry zero values.
	CreatedAt time.Time
	CreatedBy UserID
}

type Presence string

const (
	PresenceAuto Presence = "auto"
	PresenceAway Presence = "away"
)

// PresenceIdleAfter is the inactivity threshold for users.getPresence
// and RTM. Desktop clients have a separate availability interval.
const PresenceIdleAfter = 10 * time.Minute

// Current reports presence with no knowledge of activity, which means automatic
// presence resolves to active. It is correct only where the caller genuinely
// has no activity to consult.
//
// Prefer CurrentAt. This exists because `auto` used to be the *only* answer:
// every reader called this, so a member who selected automatic presence and
// then closed their laptop stayed "active" indefinitely, and automatic presence
// was indistinguishable from a manual "always active".
func (p Presence) Current() string {
	return p.CurrentAt(time.Time{}, time.Time{})
}

// CurrentAt resolves automatic presence against the member's last observed
// activity. A zero lastActive means nothing has ever been observed, which is
// treated as active rather than away: reporting a member away because the
// deployment has not yet seen them would make every member away at startup.
func (p Presence) CurrentAt(lastActive, now time.Time) string {
	return p.currentAt(lastActive, now, PresenceIdleAfter)
}

func (p Presence) currentAt(lastActive, now time.Time, idleAfter time.Duration) string {
	if p == PresenceAway {
		return "away"
	}
	if lastActive.IsZero() || now.IsZero() {
		return "active"
	}
	if now.Sub(lastActive) >= idleAfter {
		return "away"
	}
	return "active"
}

type DoNotDisturb struct {
	WorkspaceID WorkspaceID
	UserID      UserID
	Enabled     bool
	SnoozeUntil time.Time
	NextStartAt time.Time
	NextEndAt   time.Time
}

// CallKind separates the two things a call record can be. An external call is
// one an app registered through calls.add: the media lives with the app, which
// is why ExternalUniqueID and JoinURL are required for it. A huddle is started
// inside a conversation by a person here, so it has a conversation and no
// external identity at all — the two could not share one shape without one of
// them carrying required fields it has no value for.
type CallKind string

const (
	CallKindExternal CallKind = "external"
	CallKindHuddle   CallKind = "huddle"
)

func (kind CallKind) Valid() bool {
	return kind == CallKindExternal || kind == CallKindHuddle
}

// CurrentHuddle chooses the huddle a member is in from the running huddles
// they participate in: preferred when they are in it (the one they have just
// joined), else recorded (their state before the change) while they are still
// in it, else the most recently started (the lowest ID among equals), else
// none. Both repositories settle User.HuddleCallID with it, so a member who
// leaves one of two huddles stays in the other on every storage profile.
func CurrentHuddle(in []Call, preferred, recorded CallID) CallID {
	contains := func(id CallID) bool {
		if id == "" {
			return false
		}
		for _, call := range in {
			if call.ID == id {
				return true
			}
		}
		return false
	}
	switch {
	case contains(preferred):
		return preferred
	case contains(recorded):
		return recorded
	case len(in) == 0:
		return ""
	}
	latest := in[0]
	for _, call := range in[1:] {
		if call.StartedAt.After(latest.StartedAt) || (call.StartedAt.Equal(latest.StartedAt) && call.ID < latest.ID) {
			latest = call
		}
	}
	return latest.ID
}

// CallSignalKind is one step of the WebRTC handshake. The three are the whole
// vocabulary: an offer proposes a session, an answer accepts it, and a
// candidate names one route between the two machines.
type CallSignalKind string

const (
	CallSignalOffer     CallSignalKind = "offer"
	CallSignalAnswer    CallSignalKind = "answer"
	CallSignalCandidate CallSignalKind = "candidate"
)

func (kind CallSignalKind) Valid() bool {
	return kind == CallSignalOffer || kind == CallSignalAnswer || kind == CallSignalCandidate
}

// CallSignalCeiling bounds one signal's payload. An SDP description is a few
// kilobytes and a candidate is a line; the bound is what stops the signalling
// path being a way to push arbitrary data at another member.
const CallSignalCeiling = 64 << 10

type Call struct {
	ID          CallID
	WorkspaceID WorkspaceID
	Kind        CallKind
	// ConversationID is the conversation a huddle belongs to, and empty for an
	// external call. At most one huddle per conversation may be active at a
	// time; see Store.StartHuddle.
	ConversationID    ConversationID
	ExternalUniqueID  string
	ExternalDisplayID string
	JoinURL           string
	DesktopAppJoinURL string
	Title             string
	CreatedBy         UserID
	// Participants are the people currently in the call, not everyone who ever
	// was. Someone who leaves is removed; the record of their having been there
	// is the huddle.joined and huddle.left pair in the durable journal.
	Participants []UserID
	// ExternalParticipants are the people in an app-registered call who have
	// no account here: Slack's calls API names them by the provider's
	// external_id with a display name and avatar. A huddle never has any.
	ExternalParticipants []ExternalCallParticipant
	StartedAt            time.Time
	EndedAt              time.Time
	DurationSeconds      int64
	// ThreadTimestamp is the huddle's message in its conversation, whose
	// thread is the huddle's chat. It is empty for an external call and for a
	// huddle started before huddles posted one.
	ThreadTimestamp MessageTimestamp
}

// ExternalCallParticipant is a calls-API participant identified by the call
// provider rather than by a member ID.
type ExternalCallParticipant struct {
	ExternalID  string
	DisplayName string
	AvatarURL   string
}

// CallParticipant is one entry of a calls-API `users` list: either a member
// (SlackID) or an external participant, never both.
type CallParticipant struct {
	SlackID  UserID
	External ExternalCallParticipant
}

// Active reports whether the call is still running.
func (call Call) Active() bool { return call.EndedAt.IsZero() }

// View stores the validated Slack view envelope without imposing a closed
// schema on Block Kit, whose fields are intentionally extensible.
type View struct {
	ID             ViewID
	AppID          AppID
	WorkspaceID    WorkspaceID
	UserID         UserID
	Type           string
	ExternalID     string
	Payload        string
	State          string
	Errors         map[string]string
	Hash           string
	RootViewID     ViewID
	PreviousViewID ViewID
	// FunctionExecutionID is the function execution whose execution-scoped
	// token opened or pushed the view. It is fixed when the view is created:
	// Slack routes the view's view_submission and view_closed with that
	// execution's function_data, and an update does not move a view to
	// another execution.
	FunctionExecutionID WorkflowStepID
	CreatedAt           time.Time
	UpdatedAt           time.Time
}

type ViewInteractionResult struct {
	Errors  map[string]string
	Pending bool
}

type WorkflowStepStatus string

const (
	WorkflowStepConfigured WorkflowStepStatus = "configured"
	WorkflowStepExecuting  WorkflowStepStatus = "executing"
	WorkflowStepWaiting    WorkflowStepStatus = "waiting"
	WorkflowStepCompleted  WorkflowStepStatus = "completed"
	WorkflowStepFailed     WorkflowStepStatus = "failed"
	WorkflowStepCancelled  WorkflowStepStatus = "cancelled"
)

// Terminal reports a step that has finished. Nothing may move it afterwards:
// completing a failed step, failing a completed one, or answering a step that
// was cancelled when its workflow was deleted all rewrite an outcome that was
// already recorded, and a run's own status is derived from its steps.
func (status WorkflowStepStatus) Terminal() bool {
	switch status {
	case WorkflowStepCompleted, WorkflowStepFailed, WorkflowStepCancelled:
		return true
	}
	return false
}

// WorkflowStepResponse is one member's answer to one interactive step, across
// every run of the workflow. It is what
// functions.workflows.steps.responses.export reports.
type WorkflowStepResponse struct {
	RunID       WorkflowRunID
	StepID      WorkflowStepID
	ActorID     UserID
	Status      WorkflowStepStatus
	Outputs     string
	CompletedAt time.Time
}

type WorkflowStep struct {
	ID            WorkflowStepID
	WorkflowRunID WorkflowRunID
	WorkspaceID   WorkspaceID
	AppID         AppID
	UserID        UserID
	FunctionID    string
	EditID        string
	Status        WorkflowStepStatus
	Inputs        string
	Outputs       string
	Error         string
	StepName      string
	ImageURL      string
	// ResumeAt is when a delay step becomes due. It is zero for every other
	// kind: a step that waits on a person or an app is woken by them arriving,
	// and only a step that waits on the clock needs the clock recorded. Storing
	// the instant rather than the duration is what makes a delay survive a
	// restart — a duration would start again from whenever the process did.
	ResumeAt  time.Time
	CreatedAt time.Time
	UpdatedAt time.Time
}

// AssistantThread is the state an assistant app may set on one thread: the
// title it is given in the client, the transient status it shows while working,
// and the prompts it offers before anyone has typed. All three are written by
// the app through assistant.threads.*; none of them is content, so none is
// authored by a member.
type AssistantThread struct {
	WorkspaceID     WorkspaceID
	Conversation    ConversationID
	ThreadTimestamp MessageTimestamp
	Title           string
	Status          string
	// LoadingMessages are the lines a client rotates through while the
	// status is shown; they are set and cleared with it.
	LoadingMessages []string
	// StatusUserID is who set the status, and StatusIdentity the
	// icon_emoji, icon_url and username it was set with; a client shows the
	// identity in place of that user's own name. Both are set and cleared
	// with the status.
	StatusUserID   UserID
	StatusIdentity AgentIdentity
	PromptsTitle   string
	Prompts        []AssistantPrompt
	UpdatedAt      time.Time
}

// AssistantLoadingMessageLimit is Slack's documented maximum for
// assistant.threads.setStatus loading_messages.
const AssistantLoadingMessageLimit = 10

type AssistantPrompt struct {
	Title   string
	Message string
}

// AssistantThreadField names which piece of assistant state a write sets. The
// three API methods each set exactly one, and a store method that took the
// whole record would silently clear the other two whenever a caller left them
// empty — which is what an app setting only its status would do.
type AssistantThreadField string

const (
	AssistantThreadTitle   AssistantThreadField = "title"
	AssistantThreadStatus  AssistantThreadField = "status"
	AssistantThreadPrompts AssistantThreadField = "prompts"
)

func (f AssistantThreadField) Valid() bool {
	return f == AssistantThreadTitle || f == AssistantThreadStatus || f == AssistantThreadPrompts
}

// AssistantPromptLimit is how many prompts one thread may offer. Slack's own
// assistant pane shows a short list; the bound exists so an app cannot turn the
// pane into an unbounded page.
const AssistantPromptLimit = 8

// TypingSignal is one member composing in one conversation, and it is the only
// piece of workspace state in this product that is deliberately not journalled.
// Every other mutation writes an outbox record because the fact it records is
// worth replaying: a message posted an hour ago is still true. "Someone is
// typing" is true for about as long as it takes to read, and a journal entry
// for it would be replayed to a reconnecting client as news, delivered to apps
// that have no use for it, and written twenty times a minute per composing
// member for as long as the workspace exists.
//
// So a signal is state with an expiry rather than an event. It is written by
// replacing the member's own row, read by asking who has not expired, and
// stopped by the clock rather than by a second message — which also means a
// client that closes its laptop mid-word stops appearing without having to
// announce it, and a process that restarts finds every signal it left behind
// already expired.
type TypingSignal struct {
	WorkspaceID  WorkspaceID
	Conversation ConversationID
	UserID       UserID
	// ExpiresAt is when this signal stops being shown. Readers compare it
	// against their own clock, so there is no "stopped typing" write to lose.
	ExpiresAt time.Time
}

func (s TypingSignal) Valid() bool {
	return s.WorkspaceID != "" && s.Conversation != "" && s.UserID != "" && !s.ExpiresAt.IsZero()
}

// Active reports whether this signal should still be shown at the given
// instant. Expiry is exclusive so a signal written and read in the same
// instant — which the tests do — is active.
func (s TypingSignal) Active(now time.Time) bool {
	return s.ExpiresAt.After(now)
}

// TypingSignalsIn narrows a reader's signals to one conversation. It lives
// here rather than in either composition because both of them need it — the
// local service filters what it read from the store, the gRPC client filters
// what it read from the wire — and a filter implemented twice is a rule that
// can disagree with itself.
func TypingSignalsIn(signals []TypingSignal, conversation ConversationID) []TypingSignal {
	filtered := make([]TypingSignal, 0, len(signals))
	for _, signal := range signals {
		if signal.Conversation == conversation {
			filtered = append(filtered, signal)
		}
	}
	return filtered
}

const (
	// TypingSignalTTL is how long one signal lasts without being renewed.
	// Slack's indicator clears a few seconds after the last keystroke rather
	// than the moment a key is released, so a member who pauses to think keeps
	// the indicator rather than making it flicker.
	TypingSignalTTL = 6 * time.Second
	// TypingSignalInterval is how often a composing client renews its signal.
	// It has to be comfortably shorter than the TTL or a member typing steadily
	// would blink out between renewals; it also bounds the write rate, because
	// every keystroke past the first in each interval is discarded by the
	// client rather than sent.
	TypingSignalInterval = 3 * time.Second
)

type Dialog struct {
	ID          DialogID
	WorkspaceID WorkspaceID
	UserID      UserID
	// AppID is the app that opened the dialog and receives its
	// dialog_submission and dialog_cancellation.
	AppID   AppID
	Payload string
	// Errors are the per-element messages ({name: error}) the app answered
	// the last submission with; the dialog stays open showing them.
	Errors    map[string]string
	CreatedAt time.Time
}

type Bot struct {
	ID          BotID
	WorkspaceID WorkspaceID
	AppID       AppID
	UserID      UserID
	Name        string
	Image36     string
	Image48     string
	Image72     string
	Deleted     bool
	UpdatedAt   time.Time
}

type UserMigration struct {
	WorkspaceID WorkspaceID
	OldID       UserID
	GlobalID    UserID
}

type MigrationExchange struct {
	WorkspaceID    WorkspaceID
	UserIDMap      map[UserID]UserID
	InvalidUserIDs []UserID
}

type ConnectedChannelInfo struct {
	ChannelID                  ConversationID
	InternalTeamIDs            []WorkspaceID
	OriginalConnectedChannelID ConversationID
	OriginalConnectedHostID    WorkspaceID
}

type OAuthClient struct {
	ID         string
	SecretHash string
	AppID      AppID
}

type AuthMethod struct {
	WorkspaceID WorkspaceID
	Provider    string
	Enabled     bool
}

type ExternalIdentity struct {
	WorkspaceID WorkspaceID
	Provider    string
	Subject     string
	UserID      UserID
}

type OAuthCode struct {
	Code                   string
	ClientID               string
	WorkspaceID            WorkspaceID
	UserID                 UserID
	Scopes                 []string
	BotID                  BotID
	BotUserID              UserID
	BotScopes              []string
	UserScopes             []string
	RedirectURI            string
	IncomingWebhookChannel ConversationID
	CodeChallenge          string
	CodeChallengeMethod    string
	// Nonce and AuthorizedAt belong to a Sign in with Slack request: the ID
	// token the code is redeemed for repeats the relying party's nonce and says
	// when the member authorized it.
	Nonce        string
	AuthorizedAt time.Time
}

type OAuthToken struct {
	AccessToken string
	ClientID    string
	AppID       AppID
	WorkspaceID WorkspaceID
	// WorkspaceName is the installing workspace's name, which oauth.v2.access
	// reports as team.name and oauth.access as team_name.
	WorkspaceName          string
	UserID                 UserID
	InstallerID            UserID
	BotID                  BotID
	Scopes                 []string
	TokenType              TokenType
	RefreshToken           string
	ExpiresAt              time.Time
	AuthedUserAccessToken  string
	AuthedUserScopes       []string
	AuthedUserRefreshToken string
	AuthedUserExpiresAt    time.Time
	CodeVerifier           string
	// Nonce and AuthorizedAt travel from the redeemed code to the ID token
	// openid.connect.token signs. No response carries them otherwise.
	Nonce        string
	AuthorizedAt time.Time
	// The incoming-webhook fields are populated only when the install requested
	// the incoming-webhook scope and chose a channel: the exchange mints the
	// webhook and the oauth.v2.access response hands its coordinates back, the
	// one time the app ever sees the URL. IncomingWebhookChannel travels from the
	// consumed code; the rest are the freshly created hook.
	//
	// The two paths are relative to the deployment's public base URL, which only
	// the HTTP boundary knows; it makes them absolute for the response. Minting
	// an absolute URL here used to hard-code Slack's own host, so an app posted
	// its webhook to hooks.slack.com instead of this deployment.
	IncomingWebhookChannel     ConversationID
	IncomingWebhookChannelName string
	IncomingWebhookID          IncomingWebhookID
	IncomingWebhookPath        string
	IncomingWebhookConfigPath  string
}

// OAuthRefreshGrant is the durable, one-time capability behind a rotating
// OAuth access token. TokenHash and AccessTokenHash are digests; repositories
// never persist either bearer credential in plaintext.
type OAuthRefreshGrant struct {
	TokenHash       string
	AccessTokenHash string
	ClientID        string
	AppID           AppID
	WorkspaceID     WorkspaceID
	UserID          UserID
	InstallerID     UserID
	BotID           BotID
	Scopes          []string
	TokenType       TokenType
	AccessExpiresAt time.Time
	CreatedAt       time.Time
	Revoked         bool
}

type OAuthAuthorizationRequest struct {
	ClientID    string
	WorkspaceID WorkspaceID
	UserID      UserID
	RedirectURI string
	BotScopes   []string
	UserScopes  []string
	State       string
	// IncomingWebhookChannel is the channel the installer chose for the app's
	// incoming webhook. It is meaningful only when the requested scopes include
	// incoming-webhook, and it must be a channel the installer can reach.
	IncomingWebhookChannel ConversationID
	CodeChallenge          string
	CodeChallengeMethod    string
	// Nonce is the Sign in with Slack relying party's replay guard, returned
	// unchanged in the ID token.
	Nonce string
}

type OAuthAuthorization struct {
	AppID                  AppID
	AppName                string
	ClientID               string
	WorkspaceID            WorkspaceID
	UserID                 UserID
	RedirectURI            string
	BotScopes              []string
	UserScopes             []string
	State                  string
	Code                   string
	BotID                  BotID
	BotUserID              UserID
	IncomingWebhookChannel ConversationID
	CodeChallenge          string
	CodeChallengeMethod    string
	Nonce                  string
}

// WantsIncomingWebhook reports whether this authorization requests the
// incoming-webhook scope, which is what makes the installer's channel choice
// meaningful. Slack asks for the channel only when the scope is present.
func (a OAuthAuthorization) WantsIncomingWebhook() bool {
	for _, scope := range a.BotScopes {
		if scope == "incoming-webhook" {
			return true
		}
	}
	return false
}

// OpenIDSigningKey is the RSA key Sign in with Slack ID tokens are signed
// with. One key serves the deployment, so every replica signs with it and a
// relying party verifies against the one key set. The private key is stored
// sealed under the app credential key; KeyID names it in each token's header.
type OpenIDSigningKey struct {
	KeyID                string
	PrivateKeyCiphertext string
	CreatedAt            time.Time
}

// OpenIDKey is the public half of a signing key as a JSON Web Key carries it:
// the modulus and exponent base64url encoded.
type OpenIDKey struct {
	KeyID    string
	Modulus  string
	Exponent string
}

type OpenIDToken struct {
	OAuthToken
	IDToken      string
	RefreshToken string
}

type OpenIDRefreshToken struct {
	TokenHash   string
	ClientID    string
	WorkspaceID WorkspaceID
	UserID      UserID
	Scopes      []string
	ExpiresAt   time.Time
}

type OpenIDUserInfo struct {
	Subject           UserID
	UserID            UserID
	WorkspaceID       WorkspaceID
	Email             string
	EmailVerified     bool
	DateEmailVerified int64
	Name              string
	GivenName         string
	FamilyName        string
	Locale            string
	Picture           string
	TeamName          string
	TeamDomain        string
	UserImages        map[string]string
	TeamImages        map[string]string
	TeamImageDefault  bool
}

// Claims are the member's claims as Slack names them, which
// openid.connect.userInfo returns and every ID token carries. The
// https://slack.com/... names are Slack's literal claim keys, not URLs.
func (v OpenIDUserInfo) Claims() map[string]any {
	claims := map[string]any{"sub": v.Subject, "https://slack.com/user_id": v.UserID, "https://slack.com/team_id": v.WorkspaceID, "email": v.Email, "email_verified": v.EmailVerified, "name": v.Name, "given_name": v.GivenName, "family_name": v.FamilyName, "locale": v.Locale, "picture": v.Picture, "https://slack.com/team_name": v.TeamName, "https://slack.com/team_domain": v.TeamDomain, "https://slack.com/team_image_default": v.TeamImageDefault}
	if v.DateEmailVerified != 0 {
		claims["date_email_verified"] = v.DateEmailVerified
	}
	for size, image := range v.UserImages {
		claims["https://slack.com/user_image_"+size] = image
	}
	for size, image := range v.TeamImages {
		claims["https://slack.com/team_image_"+size] = image
	}
	return claims
}

func (d DoNotDisturb) SnoozeEnabled(now time.Time) bool {
	return d.SnoozeUntil.After(now)
}

func (d DoNotDisturb) SnoozeRemaining(now time.Time) int64 {
	if !d.SnoozeEnabled(now) {
		return 0
	}
	return int64(d.SnoozeUntil.Sub(now).Seconds())
}

type TokenRecord struct {
	WorkspaceID WorkspaceID
	UserID      UserID
	AppID       AppID
	BotID       BotID
	Scopes      []string
	TokenType   TokenType
	ExpiresAt   time.Time
	Revoked     bool
	// FunctionExecutionID names the function execution an execution-scoped
	// bot token (xwfp-) was issued for. It is empty for every other token.
	// Messages posted and views opened with such a token belong to that
	// execution, and the token expires the moment the execution ends.
	FunctionExecutionID WorkflowStepID
}

// FileAccessGrant lets one user read a file that is shared nowhere they can
// see. Slack grants an app read access to the files a member attaches in a
// modal's file_input: the app's bot user receives the grant when the files
// are handed to it, so files.info and url_private work with its bot token
// while the file stays private to the member who uploaded it.
type FileAccessGrant struct {
	FileID      FileID
	WorkspaceID WorkspaceID
	UserID      UserID
	GrantedAt   time.Time
}

// FunctionExecutionToken is the execution-scoped bot credential Slack sends
// an app as bot_access_token with function_executed and with every
// interaction that comes from what the execution posted or opened. It acts as
// the app's bot, with the bot's scopes, for one execution only: it is minted
// once per execution (a redelivered function_executed carries the same one),
// sealed so the platform can hand it out again with later interactions, and
// it stops authenticating when the execution completes, fails, or is
// cancelled, or when the app loses its bot installation.
type FunctionExecutionToken struct {
	WorkspaceID WorkspaceID
	ExecutionID WorkflowStepID
	AppID       AppID
	// CallbackID is the function's callback_id, which function_data names.
	CallbackID string
	UserID     UserID
	BotID      BotID
	Scopes     []string
	// Ciphertext is the token sealed with the application credential key.
	Ciphertext string
	CreatedAt  time.Time
}

type AppTokenRecord struct {
	AppID   AppID
	Scopes  []string
	Revoked bool
	// IssuedAt is when the token was minted. Tokens created before this was
	// recorded carry the zero time, which reads as unknown; inventing an issue
	// time for them would be worse than admitting it was never recorded.
	IssuedAt time.Time
}

// AppTokenSummary is one app-level token as its app's owner sees it in the
// inventory. Like a WorkspaceSession it is named by the stored hash of the
// token, never the token: an owner needs to tell two tokens apart and revoke
// one, and neither needs the credential. Handing back the token would turn
// listing an app's tokens into a way to obtain them.
type AppTokenSummary struct {
	ID       string
	IssuedAt time.Time
	Scopes   []string
	Revoked  bool
}

type AppTokenCredentials struct {
	Token  string
	AppID  AppID
	Scopes []string
}

type SessionRecord struct {
	WorkspaceID WorkspaceID
	UserID      UserID
	Scopes      []string
	// CreatedAt is when the session began. Sessions written before this was
	// recorded carry the zero time, which reads as unknown; inventing a start
	// for them would be worse than admitting it was never recorded.
	CreatedAt    time.Time
	ExpiresAt    time.Time
	Revoked      bool
	OIDCProvider string
	OIDCIDToken  string
	OIDCSubject  string
	OIDCSID      string
}

// WorkspaceSession is one session as an administrator sees it. The identifier
// is the stored hash of the token, never the token: an administrator needs to
// tell two sessions apart and end one, and neither needs the credential. A list
// that handed out session tokens would turn "review who is signed in" into a
// way to become them.
type WorkspaceSession struct {
	ID        string
	UserID    UserID
	CreatedAt time.Time
	ExpiresAt time.Time
}

// ScheduledMessageOwner is the identity a scheduled message belongs to for
// chat.scheduledMessages.list and chat.deleteScheduledMessage: the app's bot
// for a bot token, and the member together with the app for a user token (a
// first-party session is a user with no app). Slack scopes those methods to
// who scheduled the message, not to the bytes of one token, so a rotated or
// reissued token of the same bot or user keeps its schedules. It used to be the
// hash of the exact bearer token, which lost every schedule on rotation.
func ScheduledMessageOwner(workspace WorkspaceID, user UserID, app AppID, bot BotID) string {
	if bot != "" {
		return HashToken("scheduled-owner\x00bot\x00" + string(workspace) + "\x00" + string(app) + "\x00" + string(bot))
	}
	return HashToken("scheduled-owner\x00user\x00" + string(workspace) + "\x00" + string(user) + "\x00" + string(app))
}

func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func VerifyPKCE(codeChallenge, method, verifier string) bool {
	codeChallenge = strings.TrimSpace(codeChallenge)
	method = strings.TrimSpace(method)
	verifier = strings.TrimSpace(verifier)
	if codeChallenge == "" {
		return verifier == ""
	}
	if method != "S256" || verifier == "" {
		return false
	}
	hash := sha256.Sum256([]byte(verifier))
	// The challenge arrives from the authorization request and the verifier from
	// the token request, so this comparison runs against attacker-supplied input
	// on every exchange. A data-dependent early exit would report how many
	// leading characters of a guessed verifier hashed correctly.
	return hmac.Equal([]byte(base64.RawURLEncoding.EncodeToString(hash[:])), []byte(codeChallenge))
}

// NormalizeEmail produces the single canonical form of a workspace e-mail
// address. Case-insensitive identity must not be delegated to the database:
// SQLite's built-in lower() folds ASCII only, PostgreSQL's lower() is
// locale-aware, and the in-memory repository used strings.EqualFold, so
// "Ä@x.test" and "ä@x.test" were one identity on PostgreSQL and in memory but
// two distinct users on SQLite and dqlite — a workspace-scoped identity
// collision reachable from sign-in. Normalizing in Go before the value reaches
// any repository makes every profile agree by construction, and lets the
// uniqueness index be a plain column index instead of a per-engine expression.
//
// The fold is strings.ToLower and deliberately NOT strings.EqualFold. Full
// Unicode case folding maps distinct letters onto one another — U+017F LATIN
// SMALL LETTER LONG S folds onto 's', so EqualFold("ſmith@x.test",
// "smith@x.test") is true — which turns a lookup by an attacker-controlled
// address into a lookup of somebody else's account. ToLower leaves U+017F
// alone, so the two addresses stay two identities. Every comparison of a
// workspace e-mail address, on every profile, must go through this function:
// the in-memory repository compared with EqualFold and the SQL repositories
// with this canonical form, so the same address resolved to different users
// depending on the configured storage profile.
func NormalizeEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

// FoldSearchText produces the single canonical form a case-insensitive search
// compares, for both the stored value and the query term.
//
// Case-insensitive MATCHING must not be delegated to the database either, and
// for exactly the reason case-insensitive IDENTITY must not be: SQLite's and
// dqlite's lower() folds ASCII only, PostgreSQL's is locale-aware, and the
// in-memory repository folds with Go. The search paths folded the TERM in Go and
// the COLUMN in SQL, so the two disagreed the moment a character was not ASCII:
// a message containing "ÄPFEL" was found by SearchMessages("äpfel") and by
// SearchMessages("ÄPFEL") in memory and on PostgreSQL, and by neither on SQLite
// or dqlite. The same held for conversations.name, .topic and .purpose. A
// workspace could not find its own data, and which data it could not find
// depended on the configured storage profile.
//
// The repair is a stored, Go-folded copy of each searchable value — see the
// *_folded columns in the SQL schema — maintained by every write path and
// backfilled for rows written before it existed. Both sides of every comparison
// then come out of this one function, so every profile agrees by construction
// and the predicate stays a plain indexable column comparison rather than a
// per-engine expression.
//
// The fold is strings.ToLower and deliberately NOT strings.EqualFold's full
// Unicode case folding, for consistency with NormalizeEmail: full folding maps
// distinct letters onto one another (U+017F LATIN SMALL LETTER LONG S folds onto
// 's'), and one fold for the whole product is worth more here than the handful
// of extra matches the wider one would find.
func FoldSearchText(value string) string {
	return strings.ToLower(value)
}

// UserPhotoBlobKey decodes the blob key behind a stored profile photo URL, and
// reports whether the URL is one this deployment minted.
//
// users.profile.set accepts image_24 as free text, so a member can store an
// ordinary external avatar URL there. Both repositories used to treat that as a
// corrupt database and fail the whole WalkBlobReferences walk, which let any
// member disable blob garbage collection for the entire workspace by editing
// their own profile. A URL that is not one of ours simply names no blob of
// ours, so it is not a reference — reporting false is the whole of the repair.
//
// The user identifier embedded in the URL must match the user the row belongs
// to, so one member cannot mint a reference that pins another member's blob.
func UserPhotoBlobKey(workspace WorkspaceID, user UserID, imageURL string) (string, bool) {
	prefix := "/users/" + string(workspace) + "/" + string(user) + "/photo/"
	if !strings.HasPrefix(imageURL, prefix) {
		return "", false
	}
	token := strings.TrimPrefix(imageURL, prefix)
	if token == "" || strings.Contains(token, "/") {
		return "", false
	}
	return string(workspace) + "/users/" + string(user) + "/" + token, true
}

// CustomEmojiImageURL is the origin-relative URL of an uploaded custom emoji's
// image, as UserPhotoBlobKey's photo URLs are origin-relative.
func CustomEmojiImageURL(workspace WorkspaceID, token string) string {
	return "/emoji/" + string(workspace) + "/" + token
}

// CustomEmojiBlobKey reports the blob an uploaded custom emoji's image URL
// names. An image URL an administrator supplied names no blob of ours:
// admin.emoji.add accepts only absolute http(s) URLs, so only a URL this
// deployment minted can match.
func CustomEmojiBlobKey(workspace WorkspaceID, imageURL string) (string, bool) {
	token, ok := strings.CutPrefix(imageURL, CustomEmojiImageURL(workspace, ""))
	if !ok || token == "" || strings.Contains(token, "/") {
		return "", false
	}
	return string(workspace) + "/emoji/" + token, true
}

func NormalizeScopes(scopes []string) []string {
	seen := make(map[string]struct{}, len(scopes))
	for _, scope := range scopes {
		scope = strings.TrimSpace(scope)
		if scope != "" {
			seen[scope] = struct{}{}
		}
	}
	result := make([]string, 0, len(seen))
	for scope := range seen {
		result = append(result, scope)
	}
	sort.Strings(result)
	return result
}

// MaxChannelInvitees is the per-request conversations.invite limit.
const MaxChannelInvitees = 1000

type Conversation struct {
	ID          ConversationID
	WorkspaceID WorkspaceID
	Name        string
	Topic       string
	Purpose     string
	Archived    bool
	// Kind states what this conversation is. Three booleans held the same fact
	// before and allowed four combinations that mean nothing, such as a
	// conversation that is both a one-to-one and a group.
	Kind        ConversationType
	UnreadCount int
	// The Slack Connect identity conversations.info must emit. A channel is
	// externally shared once another organization has accepted an invitation
	// to it, and pending while one is outstanding: the two are different facts
	// and a client shows different chrome for each, so neither can be derived
	// from the other.
	IsExtShared        bool
	IsPendingExtShared bool
	// Created and CreatorID record when and by whom the conversation was made.
	// They are zero for a conversation created before schema 180, which kept no
	// record of either; nothing reconstructs them because any guess (the first
	// message, the first member) would be a different fact wearing their name.
	Created   time.Time
	CreatorID UserID
	// Who last set the topic and the purpose, and when. Slack reports both
	// with the value; an unset one is the empty user at the zero instant.
	TopicSetBy   UserID
	TopicSetAt   time.Time
	PurposeSetBy UserID
	PurposeSetAt time.Time

	// The fields below are not stored. They are derived for one reader when a
	// conversation is returned through the service, because each is a fact
	// about the conversation relative to the workspace or to the reader rather
	// than about the conversation itself.

	// IsMember reports whether the reader belongs to the conversation.
	IsMember bool
	// IsGeneral reports that the conversation is one of the workspace's
	// required channels: the ones a member cannot leave and nobody can
	// archive, which is exactly what Slack's #general is.
	IsGeneral bool
	// NumMembers is how many people belong to the conversation.
	NumMembers int
	// DirectUserID is, for a one-to-one DM, the participant who is not the
	// reader, or the reader themselves for a self-DM.
	DirectUserID UserID
	// DirectUserDeleted reports that DirectUserID has been deactivated.
	DirectUserDeleted bool
	// GroupDirectHandle is Slack's name for a group DM, derived from its
	// participants' usernames (mpdm-alice--bob--carol-1). It is separate from
	// Name because a group DM's stored name is either a placeholder or the
	// label its members gave it, and first-party clients show that instead.
	GroupDirectHandle string
}

// DirectOpening is the result of opening a direct conversation: the
// conversation, and whether it was already open for the caller before the
// request, which conversations.open reports as already_open.
type DirectOpening struct {
	Conversation Conversation
	AlreadyOpen  bool
}

// ConversationText is a channel topic or purpose as it is written: the value,
// who set it, and when. The three travel together so that a store cannot record
// a new value while keeping the previous setter.
type ConversationText struct {
	Value string
	SetBy UserID
	SetAt time.Time
}

// SharedInviteStatus is the state machine CONNECT-02 requires. Approval and
// acceptance are deliberately distinct transitions: the host approves who may
// be invited, and the invited organization decides separately whether to come.
type SharedInviteStatus string

const (
	SharedInvitePending  SharedInviteStatus = "pending"
	SharedInviteApproved SharedInviteStatus = "approved"
	SharedInviteAccepted SharedInviteStatus = "accepted"
	SharedInviteDeclined SharedInviteStatus = "declined"
	SharedInviteRevoked  SharedInviteStatus = "revoked"
)

// SharedInviteTransition reports whether one status may follow another. A
// pending invitation is approved or revoked by the host; an approved one is
// accepted or declined by the invited organization, or revoked by the host
// while it is still outstanding. Accepted and declined are terminal.
func SharedInviteTransition(from, to SharedInviteStatus) bool {
	switch from {
	case SharedInvitePending:
		return to == SharedInviteApproved || to == SharedInviteRevoked
	case SharedInviteApproved:
		return to == SharedInviteAccepted || to == SharedInviteDeclined || to == SharedInviteRevoked
	default:
		return false
	}
}

// ExternalTeam is one organization this workspace shares channels with.
//
// It is derived rather than stored: a connection is the fact that some
// conversation of this workspace carries another organization, so the set of
// connections is exactly the set of organizations appearing in those channels.
// Recording it a second time would give the product two answers to the same
// question and a way for them to disagree.
//
// There is no "connected since": nothing records when a connection began, only
// which channels carry it, and deriving a date from the oldest shared channel
// would be a number that looks precise and means something else.
type ExternalTeam struct {
	ID   WorkspaceID
	Name string
	// Channels is how many of this workspace's conversations the organization
	// is in. It is the whole reason to look at this list: disconnecting an
	// organization ends its access to every one of them.
	Channels int
}

// ExternalTeamPage is one page of connections, ordered by name and then
// identifier (the reverse when the request is descending), so a list read
// twice reads the same.
type ExternalTeamPage struct {
	Teams      []ExternalTeam
	NextCursor Cursor
	HasMore    bool
}

// ExternalTeamCursorKey is the keyset position after one connection: its name
// and identifier, which is the order the page is read in.
func ExternalTeamCursorKey(team ExternalTeam) string {
	return team.Name + "\x00" + string(team.ID)
}

// ParseExternalTeamCursorKey reads a position ExternalTeamCursorKey minted.
func ParseExternalTeamCursorKey(key string) (string, WorkspaceID, bool) {
	name, id, found := strings.Cut(key, "\x00")
	if !found || id == "" {
		return "", "", false
	}
	return name, WorkspaceID(id), true
}

// ExternalTeamAfter reports whether a connection belongs on the page a
// request with this cursor position asks for. Both repositories decide the
// boundary here or with the equivalent SQL predicate.
func (r PageRequest) ExternalTeamAfter(team ExternalTeam, name string, id WorkspaceID) bool {
	if r.Descending {
		return team.Name < name || (team.Name == name && team.ID < id)
	}
	return team.Name > name || (team.Name == name && team.ID > id)
}

// Connection statuses team.externalTeams.list filters by. Every connection
// this deployment records is a channel some organization is in, so it is
// connected; the others name states nothing here can reach.
const (
	ExternalTeamConnected    = "CONNECTED"
	ExternalTeamDisconnected = "DISCONNECTED"
	ExternalTeamBlocked      = "BLOCKED"
	ExternalTeamInReview     = "IN_REVIEW"
)

// ExternalTeamPrefs are the Slack Connect preference overrides
// team.externalTeams.list's slack_connect_pref_filter names.
var ExternalTeamPrefs = []string{
	"approved_orgs_only", "allow_sc_file_uploads", "profile_visibility", "away_team_sc_invite_permissions",
	"accept_sc_invites", "sc_mpdm_to_private", "require_sc_channel_for_sc_dm", "external_awareness_context_bar",
}

// ExternalTeamFilter narrows team.externalTeams.list. A connection matches when
// its status is ConnectionStatus (any, when empty), it carries an override of
// one of SlackConnectPrefs (any connection, when empty), and it is connected
// through one of Workspaces (any, when empty).
type ExternalTeamFilter struct {
	ConnectionStatus  string
	SlackConnectPrefs []string
	Workspaces        []WorkspaceID
}

// Valid reports whether every value the filter names is one Slack defines.
func (filter ExternalTeamFilter) Valid() bool {
	switch filter.ConnectionStatus {
	case "", ExternalTeamConnected, ExternalTeamDisconnected, ExternalTeamBlocked, ExternalTeamInReview:
	default:
		return false
	}
	for _, pref := range filter.SlackConnectPrefs {
		if !slices.Contains(ExternalTeamPrefs, pref) {
			return false
		}
	}
	return true
}

// MatchesNothing reports whether, for a workspace, the filter excludes every
// connection the workspace can have. A connection here is always connected,
// carries no Slack Connect preference override (the workspace keeps none),
// and is made through the workspace itself — there is one workspace per
// organization.
func (filter ExternalTeamFilter) MatchesNothing(workspace WorkspaceID) bool {
	if filter.ConnectionStatus != "" && filter.ConnectionStatus != ExternalTeamConnected {
		return true
	}
	if len(filter.SlackConnectPrefs) > 0 {
		return true
	}
	return len(filter.Workspaces) > 0 && !slices.Contains(filter.Workspaces, workspace)
}

// SharedInvite is one invitation for an external organization to join one
// conversation. It is modelled on InviteRequest — the same recorded/issued/
// redeemed shape — because it is the same kind of fact about a different
// subject.
type SharedInvite struct {
	ID             SharedInviteID
	WorkspaceID    WorkspaceID
	ConversationID ConversationID
	// TargetWorkspaceID is the organization invited. Within one deployment an
	// organization is another workspace; a cross-deployment federation would
	// carry an external team identifier here instead, and is a recorded gap.
	TargetWorkspaceID WorkspaceID
	// TargetEmail is the person invited, when the invitation names one. Slack
	// allows either, and conversations.inviteShared takes both.
	TargetEmail string
	InvitedBy   UserID
	Status      SharedInviteStatus
	CreatedAt   time.Time
	ReviewedAt  time.Time
	SettledAt   time.Time
	ExpiresAt   time.Time
	// ExternalLimited makes the invited organization an external-limited
	// participant: once it accepts, it may post in the conversation but may
	// not invite further organizations into it. conversations.inviteShared
	// sets it (Slack defaults it to true) and
	// conversations.requestSharedInvite.approve may override it.
	ExternalLimited bool
	// ReviewMessage is the host's note on its decision: the text attached to
	// an approval, or the reason given to the member whose request was
	// denied. It reaches the requester with the decision.
	ReviewMessage string
}

// SharedInviteRecipient is who conversations.inviteShared invites. Exactly one
// of Workspace, User and Email names the recipient: an organization chosen
// directly (the browser's picker), a person in another organization on this
// deployment, whose organization is the one invited, or an address.
type SharedInviteRecipient struct {
	Workspace       WorkspaceID
	User            UserID
	Email           string
	ExternalLimited bool
}

// SharedInviteReview is what a host may say with its decision on a pending
// invitation. Conversation, when set, moves an approved invitation to another
// of the host's conversations; SetExternalLimited overrides the restriction
// the invitation was raised with. Both apply only to an approval. Message is
// kept with either decision.
type SharedInviteReview struct {
	Conversation       ConversationID
	SetExternalLimited bool
	ExternalLimited    bool
	Message            string
}

// MaxSharedInviteReviewMessage bounds the note a host keeps with a decision.
const MaxSharedInviteReviewMessage = 4000

// SharedInviteDecision is the host's decision on a member's request to invite
// an organization, as conversations.requestSharedInvite.list reports it: not
// yet made, approved (whatever the invited organization then did), or denied
// before the invitation was ever sent. It is derived from SharedInviteStatus
// rather than stored, so it is a classification and not a second lifecycle.
type SharedInviteDecision string

const (
	SharedInviteDecisionPending  SharedInviteDecision = "pending"
	SharedInviteDecisionApproved SharedInviteDecision = "approved"
	SharedInviteDecisionDenied   SharedInviteDecision = "denied"
)

// Decision classifies an invitation as a request. A revoked invitation
// that was never reviewed was denied; one revoked after its approval was
// approved and then withdrawn, and reads as approved.
func (invite SharedInvite) Decision() SharedInviteDecision {
	switch invite.Status {
	case SharedInvitePending:
		return SharedInviteDecisionPending
	case SharedInviteRevoked:
		if invite.ReviewedAt.IsZero() {
			return SharedInviteDecisionDenied
		}
	}
	return SharedInviteDecisionApproved
}

// SharedInviteFilter selects the invitations a listing reports. Statuses and
// Decisions each match any of their members and are both applied when both
// are set; IDs, Conversation and InvitedBy narrow further. ExcludeExpiredAt,
// when set, leaves out an invitation still awaiting an answer (pending or
// approved) whose deadline had passed by that instant.
type SharedInviteFilter struct {
	Statuses         []SharedInviteStatus
	Decisions        []SharedInviteDecision
	IDs              []SharedInviteID
	Conversation     ConversationID
	InvitedBy        UserID
	ExcludeExpiredAt time.Time
}

// Matches is the single definition of the filter, which the SQL profile
// spells as the equivalent predicate.
func (filter SharedInviteFilter) Matches(invite SharedInvite) bool {
	if len(filter.Statuses) > 0 && !slices.Contains(filter.Statuses, invite.Status) {
		return false
	}
	if len(filter.Decisions) > 0 && !slices.Contains(filter.Decisions, invite.Decision()) {
		return false
	}
	if len(filter.IDs) > 0 && !slices.Contains(filter.IDs, invite.ID) {
		return false
	}
	if filter.Conversation != "" && invite.ConversationID != filter.Conversation {
		return false
	}
	if filter.InvitedBy != "" && invite.InvitedBy != filter.InvitedBy {
		return false
	}
	if !filter.ExcludeExpiredAt.IsZero() && (invite.Status == SharedInvitePending || invite.Status == SharedInviteApproved) && invite.Expired(filter.ExcludeExpiredAt) {
		return false
	}
	return true
}

// Valid reports whether the filter names something to list, in states that
// exist.
func (filter SharedInviteFilter) Valid() bool {
	if len(filter.Statuses) == 0 && len(filter.Decisions) == 0 {
		return false
	}
	for _, status := range filter.Statuses {
		switch status {
		case SharedInvitePending, SharedInviteApproved, SharedInviteAccepted, SharedInviteDeclined, SharedInviteRevoked:
		default:
			return false
		}
	}
	for _, state := range filter.Decisions {
		switch state {
		case SharedInviteDecisionPending, SharedInviteDecisionApproved, SharedInviteDecisionDenied:
		default:
			return false
		}
	}
	return true
}

// Acceptable reports whether the invitation can still be accepted or declined.
func (invite SharedInvite) Acceptable(at time.Time) bool {
	return invite.Status == SharedInviteApproved && !invite.Expired(at)
}

// Expired is the single definition of a lapsed invitation. It used to be
// spelled out inside Acceptable, which meant acceptance was the only operation
// that knew about the deadline: an invitation could be approved a month after
// it lapsed, and the approval queue offered the control to do it. The result
// was an invitation recorded as approved that nothing could ever accept, which
// is the state CONNECT-01 requires to be explicit rather than implied by a
// date sitting in the past.
//
// An invitation with no deadline never expires, which is what a zero ExpiresAt
// means on a row written before the lifetime existed.
func (invite SharedInvite) Expired(at time.Time) bool {
	return !invite.ExpiresAt.IsZero() && at.After(invite.ExpiresAt)
}

type SharedInvitePage struct {
	Invites    []SharedInvite
	NextCursor Cursor
	HasMore    bool
}

// SlackConnectCapacity is the documented maximum number of organizations in
// one Slack Connect channel, including the host. It is checked atomically when
// an invitation is accepted, never from a count read earlier: CONNECT-01
// forbids promising a place from a stale count.
const SlackConnectCapacity = 250

// DirectHistorySelection is the first-party choice Slack presents when people
// are added to a DM. Slack's public Web API does not expose this transition;
// the browser journey deliberately uses a typed application seam instead of
// inventing a conversations.* method.
type DirectHistorySelection string

const (
	DirectHistoryNone DirectHistorySelection = "none"
	DirectHistoryAll  DirectHistorySelection = "all"
)

func (selection DirectHistorySelection) Valid() bool {
	return selection == DirectHistoryNone || selection == DirectHistoryAll
}

// DirectConversationExpansion is the atomic store command behind adding people
// to a DM. The original conversation is never mutated. Target contains the new
// canonical participant set, while the two notices make Slack's visible
// participant notification part of the same commit as history and membership.
type DirectConversationExpansion struct {
	Source       ConversationID
	Target       Conversation
	Members      []UserID
	History      DirectHistorySelection
	SourceNotice Message
	TargetNotice Message
}

// GroupDirectConversion is the atomic store command behind Slack's
// "Change to a private channel" journey.
type GroupDirectConversion struct {
	Conversation ConversationID
	Name         string
	Notice       Message
}

type ConversationPreferenceList struct {
	Types []ConversationPreferenceType
	Users []UserID
}

// ConversationPreferenceType names a class of members a channel's posting or
// threading permission may admit. Slack's "manage posting permissions" surface
// offers everyone, everyone-except-guests, admins-only, and a named allowlist;
// the first three are these member classes and the fourth is the Users list.
// A value this deployment does not hold is not a member class and cannot be
// stored, exactly as an unknown workspace role ranks below every real one.
type ConversationPreferenceType string

const (
	// ConversationPosterEveryone admits every member and is Slack's default and
	// the value its manage-posting-permissions surface labels "everyone". It is
	// the explicit spelling of the same permission an empty list carries, so a
	// channel that sets it and one that clears the permission behave alike.
	ConversationPosterEveryone ConversationPreferenceType = "everyone"
	// ConversationPosterRegularMembers admits full members — everyone who is
	// not a guest. Combined with ConversationPosterAdmins (who are never
	// restricted anyway) this is Slack's "everyone except guests".
	ConversationPosterRegularMembers ConversationPreferenceType = "regular_members"
	// ConversationPosterGuests admits multi- and single-channel guests.
	ConversationPosterGuests ConversationPreferenceType = "guests"
	// ConversationPosterAdmins admits workspace admins and owners. They are
	// never restricted regardless of the list, so this token only makes the
	// admins-only choice expressible on its own.
	ConversationPosterAdmins ConversationPreferenceType = "admins"
)

func (t ConversationPreferenceType) Valid() bool {
	switch t {
	case ConversationPosterEveryone, ConversationPosterRegularMembers, ConversationPosterGuests, ConversationPosterAdmins:
		return true
	}
	return false
}

// Permits reports whether a member may act under this preference list. An empty
// list restricts nothing — Slack's default is that everyone may post, so a
// channel that never set a permission admits everyone. Workspace admins and
// owners are never restricted, which is Slack's channel-management invariant:
// they can always post no matter what the list says. Otherwise the member
// qualifies by an explicit allowlist entry or by their member class.
func (list ConversationPreferenceList) Permits(membership WorkspaceMembership) bool {
	if len(list.Types) == 0 && len(list.Users) == 0 {
		return true
	}
	if membership.Role.Rank() >= WorkspaceRoleAdmin.Rank() {
		return true
	}
	for _, user := range list.Users {
		if user == membership.UserID {
			return true
		}
	}
	for _, kind := range list.Types {
		switch kind {
		case ConversationPosterEveryone:
			return true
		case ConversationPosterGuests:
			if membership.Guest() {
				return true
			}
		case ConversationPosterRegularMembers:
			if !membership.Guest() {
				return true
			}
		}
	}
	return false
}

type ConversationPrefs struct {
	ConversationID ConversationID
	CanThread      ConversationPreferenceList
	WhoCanPost     ConversationPreferenceList
}

// PostingPermissions is what a member may post in one conversation: a new
// message (who_can_post) and a thread reply (can_thread). A client reads it to
// offer only the composers the send would accept.
type PostingPermissions struct {
	Messages bool
	Replies  bool
}

// OrPublic reads the zero kind as a public channel. A caller that builds a
// Conversation and says nothing describes the least restricted kind, which is
// what the three booleans said when a caller set none of them.
func (t ConversationType) OrPublic() ConversationType {
	if t == "" {
		return ConversationTypePublic
	}
	return t
}

// IsDirectOrGroup reports whether this conversation joins people rather than
// forms a channel.
func (c Conversation) IsDirectOrGroup() bool {
	return c.Kind == ConversationTypeIM || c.Kind == ConversationTypeMPIM
}

// SlackChannelType is the channel_type the Events API puts on a message
// event: Slack's legacy vocabulary, where a private channel is a "group" and a
// multi-person direct message is an "mpim". Apps route on it — Bolt's
// Assistant middleware only handles message events whose channel_type is "im".
func (c Conversation) SlackChannelType() string {
	switch c.Kind.OrPublic() {
	case ConversationTypeIM:
		return "im"
	case ConversationTypeMPIM:
		return "mpim"
	case ConversationTypePrivate:
		return "group"
	}
	return "channel"
}

// DirectKindFor is the kind of a direct conversation holding this many people,
// the caller included: a self-DM or a one-to-one is an IM, anything larger a
// group DM.
func DirectKindFor(members int) ConversationType {
	if members <= 2 {
		return ConversationTypeIM
	}
	return ConversationTypeMPIM
}

// ValidDirectMemberCount reports whether a direct conversation of this kind may
// hold this many members. An IM holds its two participants, or one person
// writing to themselves; a group DM holds at least three. Both stores check it
// so that neither accepts a membership the other would refuse.
func ValidDirectMemberCount(kind ConversationType, members int) bool {
	switch kind {
	case ConversationTypeIM:
		return members == 1 || members == 2
	case ConversationTypeMPIM:
		return members >= 3
	}
	return false
}

// DirectConversationIDPrefix is the first letter of a new direct conversation's
// identifier. Slack gives IMs D-prefixed identifiers and group DMs the
// C/G space channels use, and official SDKs model a D identifier as a DM.
func DirectConversationIDPrefix(kind ConversationType) string {
	if kind == ConversationTypeIM {
		return "D"
	}
	return "C"
}

// PrivateFlag reports the value the stored is_private column carries for this
// kind. A one-to-one and a group are private as well as a private channel, so
// every reader of the old boolean keeps its exact meaning.
func (c Conversation) PrivateFlag() bool {
	private, _, _ := ConversationKindFlags(c.Kind.OrPublic())
	return private
}

// ConversationKindFor maps the three stored flags to one kind. Both stores call
// it when they read a row, and nothing else interprets the flags.
func ConversationKindFor(private, direct, groupDirect bool) ConversationType {
	switch {
	case groupDirect:
		return ConversationTypeMPIM
	case direct:
		return ConversationTypeIM
	case private:
		return ConversationTypePrivate
	}
	return ConversationTypePublic
}

// ConversationKindFlags reverses ConversationKindFor for a store that writes
// the three columns.
func ConversationKindFlags(kind ConversationType) (private, direct, groupDirect bool) {
	switch kind {
	case ConversationTypeMPIM:
		return true, false, true
	case ConversationTypeIM:
		return true, true, false
	case ConversationTypePrivate:
		return true, false, false
	}
	return false, false, false
}

func MatchesConversationType(conversation Conversation, typeValue ConversationType) bool {
	return conversation.Kind.OrPublic() == typeValue
}

type ReadCursor struct {
	WorkspaceID  WorkspaceID
	UserID       UserID
	Conversation ConversationID
	LastRead     MessageTimestamp
	UpdatedAt    time.Time
}

// NotificationLevel is the durable trigger selection behind Slack's
// workspace default and conversation-specific notification controls.
// NotificationInherit is valid only for a conversation override.
type NotificationLevel string

const (
	NotificationInherit  NotificationLevel = "inherit"
	NotificationAll      NotificationLevel = "all"
	NotificationMentions NotificationLevel = "mentions"
	NotificationMute     NotificationLevel = "mute"
)

// ValidWorkspaceDefault is Slack's three workspace triggers: all new
// messages, direct messages and mentions (and keywords), or nothing. Nothing
// silences notifications, not Activity: mentions and DMs are still recorded.
func (level NotificationLevel) ValidWorkspaceDefault() bool {
	return level == NotificationAll || level == NotificationMentions || level == NotificationMute
}

func (level NotificationLevel) ValidConversationOverride() bool {
	switch level {
	case NotificationInherit, NotificationAll, NotificationMentions, NotificationMute:
		return true
	default:
		return false
	}
}

type WorkspaceNotificationPreferences struct {
	WorkspaceID       WorkspaceID
	UserID            UserID
	Level             NotificationLevel
	Keywords          []string
	ActivityChannels  bool
	ActivityReminders bool
	// BrowserNotifications is off unless the person turns it on. It is only
	// half of what a notification needs — the browser must also grant
	// permission — and the two are deliberately separate: a preference this
	// product stores cannot grant a permission only the browser can.
	BrowserNotifications bool
	// Schedule is the window a member allows notifications in. Outside it,
	// nothing is delivered — which makes it a fourth reason a notification does
	// not arrive, beside the stored preference, the browser's own grant and Do
	// Not Disturb. The page names which one is missing, because a surface that
	// says notifications are on while none arrive is worse than one that admits
	// it is off.
	Schedule NotificationSchedule
	// VIPs are the people whose every channel message reaches this member, even
	// in a channel they have muted or set to mentions only. It is the member's
	// opinion of others — the first such per-target relation in this subsystem —
	// so it belongs on the member's own preferences and is consulted for the
	// author when a message fans out to them. Resolved when the preferences are
	// read; changed through SetNotificationVIP, so the layout and keyword writes
	// do not have to carry it.
	VIPs []UserID
}

// ContainsUserID reports whether a user id appears in a list. It is the one
// place the VIP membership test lives, so the memory and SQL fanout, which must
// stay byte-identical, cannot drift on how a VIP is recognised.
func ContainsUserID(ids []UserID, id UserID) bool {
	for _, candidate := range ids {
		if candidate == id {
			return true
		}
	}
	return false
}

// NormalizeUserIDs trims blanks and drops duplicates, keeping first-seen order,
// so a stored VIP list is a set of real ids.
func NormalizeUserIDs(ids []UserID) []UserID {
	seen := make(map[UserID]struct{}, len(ids))
	result := make([]UserID, 0, len(ids))
	for _, id := range ids {
		id = UserID(strings.TrimSpace(string(id)))
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		result = append(result, id)
	}
	return result
}

// NotificationSchedule is Slack's "allow notifications" window: some days, and
// a start and end time on those days.
//
// The time zone is carried rather than inferred. A schedule is a statement
// about the member's day, and the server's clock is not their day; the browser
// supplies its own zone the same way a scheduled message and a reminder already
// do, so the same instant means the same thing to all three.
type NotificationSchedule struct {
	Enabled bool
	// Days are the weekdays the window applies on. Empty with Enabled true is
	// refused rather than read as "every day": a schedule that allows nothing
	// is almost certainly a mistake, and one that allows everything is what
	// turning the schedule off already means.
	Days []time.Weekday
	// StartMinute and EndMinute are minutes from midnight in TimeZone. Start
	// equal to end is refused for the same reason an empty day set is.
	StartMinute int
	EndMinute   int
	TimeZone    string
}

// NotificationScheduleDayMinutes is the number of minutes in a day, and the
// exclusive upper bound of both ends of the window.
const NotificationScheduleDayMinutes = 24 * 60

func (s NotificationSchedule) Valid() bool {
	if !s.Enabled {
		return true
	}
	if len(s.Days) == 0 || s.StartMinute == s.EndMinute {
		return false
	}
	if s.StartMinute < 0 || s.StartMinute >= NotificationScheduleDayMinutes || s.EndMinute < 0 || s.EndMinute >= NotificationScheduleDayMinutes {
		return false
	}
	seen := make(map[time.Weekday]struct{}, len(s.Days))
	for _, day := range s.Days {
		if day < time.Sunday || day > time.Saturday {
			return false
		}
		if _, repeated := seen[day]; repeated {
			return false
		}
		seen[day] = struct{}{}
	}
	if _, err := time.LoadLocation(s.TimeZone); err != nil {
		return false
	}
	return true
}

// AllowsAt reports whether notifications may be delivered at this instant. A
// schedule that is off allows everything, which is what off means.
//
// A window whose end is before its start runs overnight — 22:00 to 07:00 is a
// real answer to "when may I be interrupted", and reading it as an empty window
// would silence a member who asked to be reachable at night. The day a
// wrapped window belongs to is the day it started on, so a Friday-night window
// keeps notifying into Saturday morning without Saturday being selected.
func (s NotificationSchedule) AllowsAt(instant time.Time) bool {
	if !s.Enabled {
		return true
	}
	location, err := time.LoadLocation(s.TimeZone)
	if err != nil {
		// A zone this build cannot resolve must not silence a member. Failing
		// open is the only safe direction: the cost is a notification that
		// should have waited, and the alternative is one that never arrives.
		return true
	}
	local := instant.In(location)
	minute := local.Hour()*60 + local.Minute()
	if s.StartMinute < s.EndMinute {
		return s.allowsDay(local.Weekday()) && minute >= s.StartMinute && minute < s.EndMinute
	}
	if minute >= s.StartMinute {
		return s.allowsDay(local.Weekday())
	}
	if minute < s.EndMinute {
		return s.allowsDay(local.AddDate(0, 0, -1).Weekday())
	}
	return false
}

func (s NotificationSchedule) allowsDay(day time.Weekday) bool {
	for _, allowed := range s.Days {
		if allowed == day {
			return true
		}
	}
	return false
}

func DefaultWorkspaceNotificationPreferences(workspace WorkspaceID, user UserID) WorkspaceNotificationPreferences {
	return WorkspaceNotificationPreferences{
		WorkspaceID: workspace, UserID: user, Level: NotificationMentions,
		ActivityChannels: true, ActivityReminders: true,
	}
}

func (preferences WorkspaceNotificationPreferences) Valid() bool {
	if preferences.WorkspaceID == "" || preferences.UserID == "" || !preferences.Level.ValidWorkspaceDefault() || len(preferences.Keywords) > 50 {
		return false
	}
	for _, keyword := range preferences.Keywords {
		if keyword == "" || len(keyword) > 100 || keyword != strings.TrimSpace(keyword) {
			return false
		}
	}
	if !preferences.Schedule.Valid() {
		return false
	}
	return true
}

type ConversationNotificationPreferences struct {
	WorkspaceID       WorkspaceID
	UserID            UserID
	Conversation      ConversationID
	Level             NotificationLevel
	FollowEveryThread bool
}

// ConversationActivity is what the sidebar needs about one conversation: when
// its newest message was posted (zero when it has none) and the member's own
// notification preferences for it.
type ConversationActivity struct {
	LatestAt      time.Time
	Notifications ConversationNotificationPreferences
}

func DefaultConversationNotificationPreferences(workspace WorkspaceID, user UserID, conversation ConversationID) ConversationNotificationPreferences {
	return ConversationNotificationPreferences{
		WorkspaceID: workspace, UserID: user, Conversation: conversation, Level: NotificationInherit,
	}
}

func (preferences ConversationNotificationPreferences) Valid() bool {
	return preferences.WorkspaceID != "" && preferences.UserID != "" && preferences.Conversation != "" &&
		preferences.Level.ValidConversationOverride()
}

func (preferences ConversationNotificationPreferences) EffectiveLevel(workspace WorkspaceNotificationPreferences) NotificationLevel {
	if preferences.Level == NotificationInherit {
		return workspace.Level
	}
	return preferences.Level
}

// RetentionMaximumDays is Slack's documented upper bound on a retention
// duration: an integer greater than 0 and less than 36500 days.
const RetentionMaximumDays = 36500

// RetentionPolicy is a workspace's default for the two kinds of bulk content
// it stores. Messages and files carry separate durations because Slack
// configures them separately, and a workspace that wants to keep the
// conversation but not the attachments is an ordinary choice.
//
// Zero means keep forever. Slack's per-channel API cannot express forever —
// its duration must be positive — so forever is reached by having no override
// and a workspace default of zero, which is also the default for a workspace
// nobody has configured.
type RetentionPolicy struct {
	MessageDays int
	FileDays    int
	// CanvasListDays is how long a canvas or list is kept after it was last
	// edited. Slack gives canvases and lists one retention setting of their
	// own, apart from messages and files, and restarts the period on every
	// edit. Zero keeps them for the life of the workspace.
	CanvasListDays int
}

// DocumentRetentionSweep reports one workspace's canvas and list retention
// pass: how many of each it deleted, with their content, version history,
// comments and sharing.
type DocumentRetentionSweep struct {
	WorkspaceID WorkspaceID
	Canvases    int
	Lists       int
	SweptAt     time.Time
}

// ValidRetentionDays reports whether a duration may be stored. Zero is
// permitted here and means forever; the API layer refuses zero separately,
// because Slack's setCustomRetention has no way to say it.
func ValidRetentionDays(days int) bool {
	return days >= 0 && days < RetentionMaximumDays
}

func (policy RetentionPolicy) Valid() bool {
	return ValidRetentionDays(policy.MessageDays) && ValidRetentionDays(policy.FileDays) && ValidRetentionDays(policy.CanvasListDays)
}

// ConversationRetention is one channel's override of the workspace message
// retention. It exists as its own record rather than a column on
// ConversationPrefs because ConversationPrefs is the response body of
// admin.conversations.getConversationPrefs, and Slack does not report
// retention there.
type ConversationRetention struct {
	ConversationID ConversationID
	// DurationDays is always positive when the record exists: an override that
	// meant "forever" would be indistinguishable from having no override, and
	// removing the override is how a channel returns to the workspace default.
	DurationDays int
	UpdatedAt    time.Time
}

// Effective resolves the duration that actually governs a conversation's
// messages, in the shape ConversationNotificationPreferences.EffectiveLevel
// already established: the override wins when it exists, and the workspace
// default applies when it does not.
func (override ConversationRetention) Effective(workspace RetentionPolicy) int {
	if override.DurationDays > 0 {
		return override.DurationDays
	}
	return workspace.MessageDays
}

// RetentionHorizon is the instant before which content governed by this
// duration has expired. A zero duration keeps everything, and returns the zero
// time so a caller can test it with IsZero rather than comparing against a
// sentinel far in the past.
func RetentionHorizon(days int, now time.Time) time.Time {
	if days <= 0 {
		return time.Time{}
	}
	return now.UTC().Add(-time.Duration(days) * 24 * time.Hour)
}

// RetentionSweepRequest is one pass over one conversation. The horizons are
// computed by the caller rather than derived from a policy here, so the store
// never has to resolve an override against a workspace default — and a test
// can ask for an exact horizon instead of arranging a clock.
type RetentionSweepRequest struct {
	WorkspaceID    WorkspaceID
	ConversationID ConversationID
	// MessageHorizon and FileHorizon are zero when that kind of content is
	// kept forever, which the store reads as "sweep nothing of this kind".
	MessageHorizon time.Time
	FileHorizon    time.Time
	SweptAt        time.Time
	// Limit bounds how many messages one pass may delete, so a workspace with
	// years of backlog drains over many cycles instead of holding one
	// transaction open across all of it.
	Limit int
}

// RetentionSweep is what one pass over one conversation removed. The counts
// are what the sweep event carries and what the administration page reports,
// so an operator can see the policy doing something rather than infer it.
type RetentionSweep struct {
	ConversationID ConversationID
	Messages       int
	Files          int
	SweptAt        time.Time
	// Complete is false when the batch limit was reached, so the caller knows
	// this conversation still has expired content and should not advance its
	// watermark past the work it did not do.
	Complete bool
	// ExpiredBlobs names the bytes the sweep orphaned. The store removes the
	// rows; the caller journals one blob-delete event per entry so the
	// existing blob cleanup worker reclaims the storage, which is the path an
	// ordinary file deletion already takes.
	ExpiredBlobs []ExpiredBlob
}

type ExpiredBlob struct {
	FileID  FileID
	BlobKey string
}

func NormalizeNotificationKeywords(keywords []string) []string {
	unique := make(map[string]struct{}, len(keywords))
	for _, keyword := range keywords {
		keyword = strings.ToLower(strings.TrimSpace(keyword))
		if keyword != "" {
			unique[keyword] = struct{}{}
		}
	}
	result := make([]string, 0, len(unique))
	for keyword := range unique {
		result = append(result, keyword)
	}
	sort.Strings(result)
	return result
}

// MatchesNotificationKeyword implements Slack's documented case-insensitive
// exact-match rule. Letter and number boundaries prevent "ship" from alerting
// on "shipping", while phrases and punctuation remain usable keywords.
func MatchesNotificationKeyword(text string, keywords []string) bool {
	haystack := []rune(strings.ToLower(text))
	for _, keyword := range keywords {
		needle := []rune(strings.ToLower(strings.TrimSpace(keyword)))
		if len(needle) == 0 || len(needle) > len(haystack) {
			continue
		}
		for start := 0; start+len(needle) <= len(haystack); start++ {
			match := true
			for offset := range needle {
				if haystack[start+offset] != needle[offset] {
					match = false
					break
				}
			}
			if !match {
				continue
			}
			beforeWord := start > 0 && (unicode.IsLetter(haystack[start-1]) || unicode.IsNumber(haystack[start-1]))
			end := start + len(needle)
			afterWord := end < len(haystack) && (unicode.IsLetter(haystack[end]) || unicode.IsNumber(haystack[end]))
			if !beforeWord && !afterWord {
				return true
			}
		}
	}
	return false
}

type Reaction struct {
	Message   MessageID
	Name      string
	UserID    UserID
	CreatedAt time.Time
}

// ActivityKind is one filter in Slack's Activity view. One item may carry more
// than one kind: a direct message that mentions the recipient must appear under
// both DMs and Mentions without creating two independently triageable rows.
type ActivityKind string

const (
	ActivityDM         ActivityKind = "dm"
	ActivityMention    ActivityKind = "mention"
	ActivityThread     ActivityKind = "thread"
	ActivityChannel    ActivityKind = "channel"
	ActivityKeyword    ActivityKind = "keyword"
	ActivityReaction   ActivityKind = "reaction"
	ActivityApp        ActivityKind = "app"
	ActivityReminder   ActivityKind = "reminder"
	ActivityInvitation ActivityKind = "invitation"
)

func (kind ActivityKind) Valid() bool {
	switch kind {
	case ActivityDM, ActivityMention, ActivityThread, ActivityChannel, ActivityKeyword, ActivityReaction, ActivityApp, ActivityReminder, ActivityInvitation:
		return true
	default:
		return false
	}
}

type ActivityLayout string

const (
	ActivityDetailed ActivityLayout = "detailed"
	ActivityDense    ActivityLayout = "dense"
)

func (layout ActivityLayout) Valid() bool {
	return layout == ActivityDetailed || layout == ActivityDense
}

// ActivityItem is the durable per-recipient notification state. Source content
// is hydrated only after authorization; SourceAvailable distinguishes a
// deleted/inaccessible source from a malformed empty message.
type ActivityItem struct {
	ID           ActivityID
	WorkspaceID  WorkspaceID
	UserID       UserID
	Kinds        []ActivityKind
	ActorID      UserID
	Conversation ConversationID
	// CanvasID is set when the item is a canvas someone shared with this
	// member. It sits beside Conversation rather than replacing it because an
	// invitation to a channel and a share of a canvas are the same news — you
	// have been given access to something — arriving from different objects,
	// and Slack files both under invitations.
	CanvasID CanvasID
	// ListItemID is set when the item is work someone assigned to this member.
	// It joins the conversation and the canvas as a third kind of "you have
	// been given something". The growth is deliberate and bounded: each names a
	// different object, and one column holding any of them would make every
	// reader guess which it was holding.
	ListItemID ListItemID
	ListID     ListID
	// SharedInviteID is set when the item is a decision on a Slack Connect
	// invitation this member asked for. The conversation it concerns is carried
	// in Conversation, so the row links where the member wants to go; this
	// field exists to tell the two kinds of channel news apart, because "you
	// were added to #general" and "your invitation to #general was approved"
	// are different things to be told.
	SharedInviteID SharedInviteID
	// CallID is set when the item is an invitation to a huddle. Conversation
	// carries where the huddle is; this tells "you were added to #general"
	// from "you were invited to the huddle in #general".
	CallID    CallID
	MessageID MessageID
	// TodoID is a to-do whose reminder came due.
	TodoID TodoID
	// AppReminderID is a reminders.add reminder coming due. It sits beside
	// TodoID rather than replacing it because the two are different
	// identifiers for different things: a to-do is where a member puts
	// something to come back to, and reminders.add is the deprecated app
	// surface Slack keeps for compatibility. One column holding either would
	// make every reader guess which it was holding.
	AppReminderID ReminderID
	ReactionName  string
	OccurredAt    time.Time
	ReadAt        time.Time
	ClearedAt     time.Time
	Message       Message
	Todo          Todo
	// AppReminder is resolved when the item is read, like Todo. Without it
	// the row says a reminder came due and not which one, which reminds the
	// member of nothing.
	AppReminder Reminder
	// CanvasTitle is resolved when the item is read, like Message and Todo,
	// so a row can name what was shared without the reader following the link.
	CanvasTitle string
	// ListItem is what an Activity row needs to describe assigned work: enough
	// to name it and say whether it is late, and no more. It is a type of its
	// own rather than a whole ListItem so the conversion is complete rather
	// than lossy — a row carrying a half-filled item would be a second,
	// differently-shaped copy of the record that nothing else could trust.
	ListItem ListItemSummary
	ListName string
	// SharedInviteStatus is resolved when the item is read, so a row can say
	// what was decided without the reader opening anything.
	SharedInviteStatus SharedInviteStatus
	// SharedInviteMessage is the note the host kept with that decision, such
	// as the reason a request was denied, read with the status.
	SharedInviteMessage string
	SourceAvailable     bool
}

type ActivityQuery struct {
	Kinds       []ActivityKind
	UnreadOnly  bool
	ClearedOnly bool
	Page        PageRequest
}

func (query ActivityQuery) Valid() bool {
	for _, kind := range query.Kinds {
		if !kind.Valid() {
			return false
		}
	}
	return true
}

type ActivityPage struct {
	Items      []ActivityItem
	NextCursor Cursor
	HasMore    bool
}

type ActivityPreferences struct {
	WorkspaceID WorkspaceID
	UserID      UserID
	Layout      ActivityLayout
	// SavedViews are the member's named Activity filters, resolved when the
	// preferences are read. They are a read projection here — created and
	// deleted through their own operations — so the layout write does not have
	// to carry the whole list and race a concurrent create.
	SavedViews []ActivitySavedView
}

// ActivitySavedViewNameLimit bounds a saved view's name: a label for a filter,
// not a description.
const ActivitySavedViewNameLimit = 80

// ActivitySavedViewLimit bounds how many saved views one member keeps, so the
// tab strip stays a strip rather than growing without bound.
const ActivitySavedViewLimit = 20

// ActivitySavedView is a member's named Activity filter — a reusable
// combination of kinds, the way Slack lets a member save a custom Activity
// view. It belongs to the member who made it; the read path feeds its Kinds
// into the same ActivityQuery a single filter tab uses.
type ActivitySavedView struct {
	ID          ActivitySavedViewID
	WorkspaceID WorkspaceID
	UserID      UserID
	Name        string
	Kinds       []ActivityKind
	CreatedAt   time.Time
}

func (view ActivitySavedView) Valid() bool {
	if strings.TrimSpace(view.Name) == "" || len(view.Kinds) == 0 {
		return false
	}
	for _, kind := range view.Kinds {
		if !kind.Valid() {
			return false
		}
	}
	return true
}

// SidebarSectionNameLimit bounds a section's name: a label for a group of
// channels, not a description.
const SidebarSectionNameLimit = 80

// SidebarSectionLimit bounds how many sections one member keeps.
const SidebarSectionLimit = 30

// SidebarSection is a member's named, collapsible group of channels in their
// own sidebar, the way Slack lets a member organise the channel list. It
// belongs to the member who made it; the ordered conversations it holds are
// resolved when it is read, and a channel the member has left or that is gone
// simply falls out of the group rather than lingering. Position orders the
// sections against each other; Collapsed is durable per-section state.
type SidebarSection struct {
	ID          SidebarSectionID
	WorkspaceID WorkspaceID
	UserID      UserID
	Name        string
	Position    int
	Collapsed   bool
	// NotificationLevel is the level the section's channels notify at when they
	// carry no override of their own — Slack's per-section notification setting.
	// NotificationInherit (the default) leaves each channel on the workspace
	// default, so a plain section changes nothing.
	NotificationLevel NotificationLevel
	CreatedAt         time.Time
	Conversations     []ConversationID
}

func (section SidebarSection) Valid() bool {
	return strings.TrimSpace(section.Name) != ""
}

// EffectiveLevelWithSection resolves the level a channel notifies at when its
// member has placed it in a section: the channel's own override wins, then the
// section's, then the workspace default. It layers the section between the
// conversation and the workspace exactly where Slack does.
func (preferences ConversationNotificationPreferences) EffectiveLevelWithSection(section NotificationLevel, workspace WorkspaceNotificationPreferences) NotificationLevel {
	if preferences.Level != NotificationInherit {
		return preferences.Level
	}
	if section != "" && section != NotificationInherit {
		return section
	}
	return workspace.Level
}

type ActivityMutation string

const (
	ActivityMarkRead   ActivityMutation = "read"
	ActivityMarkUnread ActivityMutation = "unread"
	ActivityClear      ActivityMutation = "clear"
	ActivityRestore    ActivityMutation = "restore"
)

func (mutation ActivityMutation) Valid() bool {
	switch mutation {
	case ActivityMarkRead, ActivityMarkUnread, ActivityClear, ActivityRestore:
		return true
	default:
		return false
	}
}

type UserReaction struct {
	Conversation ConversationID
	Message      Message
	Reaction     Reaction
}

func ReactionKey(reaction Reaction) string { return reaction.Name + "\x00" + string(reaction.UserID) }

type Pin struct {
	Message   MessageID
	UserID    UserID
	CreatedAt time.Time
	// Item is the pinned message as it reads now. pins.list returns the
	// whole message object; carrying only the identifier made every caller
	// either answer `{"id": ...}` or make a read per pin.
	Item Message
}

// Star is a legacy stars.* item: a starred message, or - when Message is the
// zero value - a starred channel.
type Star struct {
	Message      Message
	Conversation ConversationID
	UserID       UserID
	CreatedAt    time.Time
}

// IsChannel reports whether the star is on a channel rather than a message.
func (s Star) IsChannel() bool { return s.Message.ID == "" }

// StarPage is one page of a member's stars and how many they have in all.
type StarPage struct {
	Stars      []Star
	NextCursor Cursor
	HasMore    bool
	Total      int
}

// SavedItem is a member's private bookmark on a message or file: Slack's
// Saved section of Home ("Your saved items are only visible to you"). It has
// no state of its own. Slack moved the In progress / Archived / Completed
// organization out of saved items when Later became To-dos, so a saved item
// is either saved or not, and work with a due date or a done state is a Todo.
//
// It is intentionally distinct from Star: Slack does not expose saved items
// through the deprecated stars.* API.
//
// Message is populated only when the requesting member can still read the
// source. SourceAvailable is explicit so a deleted or inaccessible source is
// distinguishable from a malformed empty message without leaking its content.
type SavedItem struct {
	ID              SavedItemID
	WorkspaceID     WorkspaceID
	UserID          UserID
	MessageID       MessageID
	Conversation    ConversationID
	CreatedAt       time.Time
	Message         Message
	SourceAvailable bool
}

// SavedItemPage lists saved items newest first, as the Saved section does.
type SavedItemPage struct {
	Items      []SavedItem
	NextCursor Cursor
	HasMore    bool
}

// BookmarkType is what a bookmark points at. Slack defines the link and
// nothing else today, and the value was a bare string compared against "link"
// in the one place that validates it.
type BookmarkType string

const BookmarkLink BookmarkType = "link"

func (kind BookmarkType) Valid() bool { return kind == BookmarkLink }

type Bookmark struct {
	ID           BookmarkID
	WorkspaceID  WorkspaceID
	Conversation ConversationID
	Title        string
	Type         BookmarkType
	Link         string
	Emoji        string
	EntityID     string
	AccessLevel  string
	ParentID     BookmarkID
	CreatedAt    time.Time
	UpdatedAt    time.Time
	UpdatedBy    UserID
}

type BookmarkUpdate struct {
	Title    string
	Link     string
	Emoji    string
	SetTitle bool
	SetLink  bool
	SetEmoji bool
}

const MaxBookmarksPerConversation = 100

type File struct {
	ID          FileID
	WorkspaceID WorkspaceID
	Uploader    UserID
	Name        string
	Title       string
	MIMEType    string
	BlobKey     string
	PublicToken string
	Size        int64
	// Description is what the file is, in words, for a reader who cannot see
	// it. Slack calls it an image description and shows a control for it. The
	// pinned OpenAPI snapshot predates it, but the pinned SDKs carry it: it is
	// files.getUploadURLExternal's alt_txt (alt_text in @slack/web-api 8.2.0)
	// and the alt_txt of the file object those SDKs read back.
	Description string
	// FileType is the syntax language of a snippet: text uploaded as a snippet
	// rather than a file. It is empty for an ordinary hosted upload and
	// non-empty for a snippet, which is what makes it the discriminator. The
	// classic content= upload sets it (defaulting to "text"), and so does the
	// snippet_type of files.getUploadURLExternal.
	FileType       string
	CreatedAt      time.Time
	Deleted        bool
	SharedChannels []ConversationID
	// External is set only on an app's remote file (files.remote.add), as a
	// search returns one beside hosted files.
	External ExternalFile
	// Shares are the live messages that carry the file, as files.info
	// reports them. Only files.info reads them, so every other file value
	// leaves them empty rather than paying a join per file.
	Shares []FileShare
}

// FileShare is one message that shared a file into a conversation: an entry
// of the file object's shares map in Slack's files.info.
type FileShare struct {
	Conversation     ConversationID
	ConversationName string
	// Private places the share under shares.private: a private channel, a
	// direct message, or a group direct message.
	Private         bool
	Timestamp       MessageTimestamp
	ThreadTimestamp MessageTimestamp
	SharedBy        UserID
	// ReplyCount, ReplyUsers and LatestReply summarize the thread the sharing
	// message starts. They are empty for a message without replies and for a
	// reply; the service, not the repository, fills them.
	ReplyCount  int
	ReplyUsers  []UserID
	LatestReply time.Time
}

// IsSnippet reports whether this file is an inline text/code snippet rather than
// an uploaded file. Slack calls the two modes "snippet" and "hosted".
func (f File) IsSnippet() bool {
	return strings.TrimSpace(f.FileType) != ""
}

// Mode is the Slack file mode: a snippet the member typed, a hosted upload, or
// the tombstone a deleted file leaves behind.
func (f File) Mode() string {
	if f.Deleted {
		return "tombstone"
	}
	if f.IsExternal() {
		return "external"
	}
	if f.IsSnippet() {
		return "snippet"
	}
	return "hosted"
}

// imageMIMEPrefix is the whole test for whether a file is shown rather than
// linked. Sniffing the bytes would be a second opinion about a fact the upload
// already recorded, and a file whose declared type is wrong is wrong
// everywhere else too.
const imageMIMEPrefix = "image/"

// IsImage reports whether this file is one a client should render in place. It
// lives on the domain because the answer decides both what the timeline draws
// and whether a description is worth asking for.
func (f File) IsImage() bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(f.MIMEType)), imageMIMEPrefix)
}

// AccessibleName is what a screen reader announces for this file's image. The
// description wins because it was written for this purpose; the title is a
// reasonable second, because a member who titled an upload was describing it
// too. The file name is deliberately not a third: "IMG_4032.png" tells a reader
// nothing they did not already know, and an alt text that adds nothing is worse
// than an empty one, which at least lets the image be skipped.
func (f File) AccessibleName() string {
	if description := strings.TrimSpace(f.Description); description != "" {
		return description
	}
	return strings.TrimSpace(f.Title)
}

type Canvas struct {
	ID              CanvasID
	WorkspaceID     WorkspaceID
	OwnerID         UserID
	Title           string
	DocumentContent string
	// TextState is the collaborative text editors write in (package crdt): the
	// document as markdown, with every character's identity and the deleted
	// ones it still has to place edits against, stored as crdt.Run JSON.
	// DocumentContent's sections are what it projects to. Empty means no
	// writer has edited the canvas since it gained one, and its text is the
	// seed its sections write (see service.canvasText).
	TextState string
	// Version is a monotonic compare-and-swap revision. Writers submit the
	// revision they read plus one; stores reject stale writes with ErrConflict.
	Version   int64
	CreatedAt time.Time
	UpdatedAt time.Time
}

// CanvasRevision is what a canvas said before an edit replaced it.
//
// It records the state that was superseded rather than the state that arrived,
// which is the difference between a history you can read backwards and a log of
// what happened. Version is the version the canvas held while this content was
// current, so restoring revision 3 means putting revision 3's content back — a
// row numbered by the edit that displaced it would make every reader subtract
// one.
type CanvasRevision struct {
	CanvasID        CanvasID
	WorkspaceID     WorkspaceID
	Version         int64
	Title           string
	DocumentContent string
	// EditedBy is who replaced this content, not who wrote it. A history
	// answers "who changed this", and the person who wrote a revision is the
	// EditedBy of the row before it.
	EditedBy  UserID
	CreatedAt time.Time
}

// CanvasComment is a remark anchored to one section of a canvas.
//
// It is anchored rather than attached to the document because a canvas is a
// document people argue about a paragraph at a time, and a comment list with no
// anchor is a chat log next to a page. The anchor is the section identifier the
// editor already assigns, so a comment survives the section's text changing —
// which is the ordinary case, since the comment is usually why it changed.
type CanvasComment struct {
	ID          CanvasCommentID
	CanvasID    CanvasID
	WorkspaceID WorkspaceID
	// SectionID is the section this comment is about. A comment whose section
	// has since been removed keeps its identifier and is shown against the
	// document instead: deleting a paragraph does not unsay what was said about
	// it, and silently dropping the comment would lose the reason it went.
	SectionID string
	UserID    UserID
	Text      string
	CreatedAt time.Time
	Deleted   bool
}

// CanvasCommentLimit bounds one comment. It is a remark on a paragraph, not a
// second document; a comment longer than the section it annotates is a sign the
// conversation belongs in a channel.
const CanvasCommentLimit = 4000

type CanvasCommentPage struct {
	Comments   []CanvasComment
	NextCursor Cursor
	HasMore    bool
}

// ListItemComment is a remark anchored to one item of a list. It mirrors a canvas
// comment: read access to the list is enough to leave one, only the author
// deletes it, and it is soft-deleted so a removed comment leaves no gap in the
// order. It keeps its list id as well as its item id so access can be checked
// against the list a reader was granted, not the item alone.
type ListItemComment struct {
	ID          ListItemCommentID
	ListID      ListID
	ItemID      ListItemID
	WorkspaceID WorkspaceID
	UserID      UserID
	Text        string
	CreatedAt   time.Time
	Deleted     bool
}

// ListItemCommentLimit bounds one comment, the same length a canvas comment gets:
// a remark on a row, not a document stuffed into a cell's margin.
const ListItemCommentLimit = 4000

type ListItemCommentPage struct {
	Comments   []ListItemComment
	NextCursor Cursor
	HasMore    bool
}

// ListItemFile records that a file is attached to one item of a list. It is the
// product's first file-to-non-message association: unlike a message's files it
// carries no conversation share, so the readers of the bytes are exactly the
// readers of the list. A list editor attaches and detaches; every list reader
// can then download, resolved in authorizeFileAccess through the same list
// grants the item itself is read under.
type ListItemFile struct {
	ID          ListItemFileID
	ListID      ListID
	ItemID      ListItemID
	WorkspaceID WorkspaceID
	FileID      FileID
	CreatedAt   time.Time
}

type CanvasRevisionPage struct {
	Revisions  []CanvasRevision
	NextCursor Cursor
	HasMore    bool
}

// CanvasRevisionLimit bounds how many revisions one canvas keeps. A document
// edited all day would otherwise grow an unbounded table nobody reads past the
// first screen of, and Slack's own history is not infinite either.
const CanvasRevisionLimit = 50

// CanvasRevisionGroupWindow groups one writer's run of edits into one
// revision, as Slack's version history does. An edit made within this long of
// a revision the same writer made keeps no revision of its own: the state
// before their run is already kept, and the states in between are keystroke
// noise that would push the history's meaningful revisions out of
// CanvasRevisionLimit. Another writer's edit, or a restore, always keeps one,
// and a run lasts no longer than this window from its first revision.
const CanvasRevisionGroupWindow = 5 * time.Minute

// CanvasRevisionGrouped reports whether an ordinary edit (topic
// canvas.updated) by actor at at continues the run whose newest revision was
// made by editedBy at made, and so keeps no revision of its own.
func CanvasRevisionGrouped(topic string, actor UserID, at time.Time, editedBy UserID, made time.Time) bool {
	return topic == "canvas.updated" && actor != "" && editedBy == actor && !made.IsZero() && at.Sub(made) < CanvasRevisionGroupWindow
}

// AccessLevel is what a grant lets someone do with a document. It is a closed
// set because every layer compares it — the service to decide an operation, the
// stores to write it, the client to label it — and a level nobody declared can
// only be a typo that silently grants nothing or, worse, ranks unexpectedly.
type AccessLevel string

const (
	AccessRead  AccessLevel = "read"
	AccessWrite AccessLevel = "write"
	AccessOwner AccessLevel = "owner"
)

// Valid reports whether the level is one the product declares. The two
// validators this replaces were near-identical chains of != in the canvas and
// list services, one of which could drift from the other.
func (a AccessLevel) Valid() bool {
	switch a {
	case AccessRead, AccessWrite, AccessOwner:
		return true
	}
	return false
}

// Rank orders levels so a resolved grant can be compared with what an operation
// requires. An undeclared level ranks 0, below every real grant, so a value cast
// in from outside can never satisfy a requirement.
func (a AccessLevel) Rank() int {
	switch a {
	case AccessRead:
		return 1
	case AccessWrite:
		return 2
	case AccessOwner:
		return 3
	}
	return 0
}

// GrantEntity is who a grant names. A channel grant reaches everyone in that
// channel; a channel_canvas grant is the tab that makes a canvas the channel's
// own, which is why it exists separately and why it cannot be revoked like an
// ordinary share.
type GrantEntity string

const (
	GrantUser          GrantEntity = "user"
	GrantChannel       GrantEntity = "channel"
	GrantChannelCanvas GrantEntity = "channel_canvas"
)

func (g GrantEntity) Valid() bool {
	switch g {
	case GrantUser, GrantChannel, GrantChannelCanvas:
		return true
	}
	return false
}

// ReachesChannelMembers reports whether a grant is held by a conversation
// rather than by one person, which is the question every access resolution asks
// and which used to be written as a two-value string comparison in four places.
func (g GrantEntity) ReachesChannelMembers() bool {
	return g == GrantChannel || g == GrantChannelCanvas
}

type CanvasAccess struct {
	CanvasID   CanvasID
	EntityType GrantEntity
	EntityID   string
	Access     AccessLevel
}

// CanvasSectionType is what one canvas section holds. The set is deliberately
// open: a document may carry a kind this deployment does not enumerate, and
// refusing one would lose the author's content. What is named here is the two
// rules that were inline string tests in three places - which kinds are headers,
// and which the editor may edit.
type CanvasSectionType string

const (
	CanvasSectionMarkdown CanvasSectionType = "markdown"
	CanvasSectionHeading1 CanvasSectionType = "h1"
	CanvasSectionHeading2 CanvasSectionType = "h2"
	CanvasSectionHeading3 CanvasSectionType = "h3"
	// CanvasSectionAnyHeader is a filter term rather than a stored kind: Slack
	// accepts it in a section filter to mean every heading level at once.
	CanvasSectionAnyHeader CanvasSectionType = "any_header"
)

// IsHeader reports whether this is a heading of any level. Slack numbers them
// h1 upward, so the prefix is the rule rather than an enumeration that would
// stop being true at h4.
func (kind CanvasSectionType) IsHeader() bool {
	return strings.HasPrefix(string(kind), "h")
}

// Editable reports whether the editor may change this section. An unset kind is
// prose, which is what a section written before kinds existed holds.
func (kind CanvasSectionType) Editable() bool {
	return kind == CanvasSectionMarkdown || kind == ""
}

// Markdown reports whether markdown can write this kind: prose and the three
// heading levels. Any other kind is an app's own (canvases.create takes any),
// and a document rewritten through markdown has to keep it some other way.
func (kind CanvasSectionType) Markdown() bool {
	switch kind {
	case CanvasSectionMarkdown, "", CanvasSectionHeading1, CanvasSectionHeading2, CanvasSectionHeading3:
		return true
	}
	return false
}

type CanvasSection struct {
	ID   string
	Type CanvasSectionType
	Text string
}

// CanvasDocument is the stored shape of a canvas body. It lives here rather
// than beside the editor because the store needs it too: a canvas is searchable
// by its prose, and the folded column that makes it searchable has to be built
// from the same sections the editor writes. Two decoders for one shape is how a
// search index comes to disagree with the document it indexes.
type CanvasDocument struct {
	Sections []CanvasSection `json:"sections"`
}

// CanvasSearchText is the prose a canvas is findable by: its title and the text
// of its sections, and nothing else.
//
// Indexing the stored JSON directly would be simpler and wrong. A member
// searching for "type" would match the key of every section ever written, and a
// member searching for a heading they can see would miss it whenever the
// document held any punctuation JSON escapes. Content that cannot be decoded
// contributes its title alone rather than failing the write: a canvas with a
// body this version cannot read is still a canvas someone should be able to
// find by name.
func CanvasSearchText(title, content string) string {
	var document CanvasDocument
	if err := json.Unmarshal([]byte(content), &document); err != nil {
		return title
	}
	parts := make([]string, 0, len(document.Sections)+1)
	if strings.TrimSpace(title) != "" {
		parts = append(parts, title)
	}
	for _, section := range document.Sections {
		if strings.TrimSpace(section.Text) != "" {
			parts = append(parts, section.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// ListSearchText is the prose a Lists-tab query matches against: the list's name
// and any text carried by its description blocks. Like CanvasSearchText it reads
// prose rather than JSON structure, so a member searching for a word in the
// description finds the list while "text" or "rich_text" — the block-format keys
// — match nothing. A description this version cannot decode contributes the name
// alone rather than failing, because a list should still be findable by name.
func ListSearchText(name, descriptionBlocks string) string {
	parts := make([]string, 0, 4)
	if strings.TrimSpace(name) != "" {
		parts = append(parts, name)
	}
	var decoded any
	if err := json.Unmarshal([]byte(descriptionBlocks), &decoded); err == nil {
		collectBlockProse(decoded, &parts)
	}
	return strings.Join(parts, "\n")
}

// collectBlockProse walks a decoded block tree and appends the string value of
// every "text" field it finds, in a deterministic order so the folded result a
// write stores does not depend on Go's map iteration.
func collectBlockProse(node any, out *[]string) {
	switch value := node.(type) {
	case map[string]any:
		keys := make([]string, 0, len(value))
		for key := range value {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			if key == "text" {
				if text, ok := value[key].(string); ok && strings.TrimSpace(text) != "" {
					*out = append(*out, text)
				}
			}
			collectBlockProse(value[key], out)
		}
	case []any:
		for _, item := range value {
			collectBlockProse(item, out)
		}
	}
}

type FileComment struct {
	ID          FileCommentID
	File        FileID
	WorkspaceID WorkspaceID
	UserID      UserID
	Text        string
	Blocks      string
	CreatedAt   time.Time
	Deleted     bool
}

type Reminder struct {
	WorkspaceID WorkspaceID
	ID          ReminderID
	Creator     UserID
	User        UserID
	Text        string
	// Time is when the reminder next comes due; a recurring reminder's Time
	// moves to its next occurrence each time it is delivered.
	Time       time.Time
	CompleteAt time.Time
	// Recurring is Slack's flag; Recurrence, TimeZone and RecurrenceAnchor
	// say how a recurring reminder recurs ("every Thursday" in the member's
	// zone, positioned by its first occurrence).
	Recurring        bool
	Recurrence       ReminderRecurrence
	TimeZone         string
	RecurrenceAnchor time.Time
	// Weekdays are the days a weekly reminder recurs on, as reminders.add's
	// recurrence.weekdays names them. Empty means the weekday of its anchor.
	Weekdays []time.Weekday
}

// ReminderSchedule is when a reminders.add reminder comes due and whether,
// and in which zone, it recurs.
type ReminderSchedule struct {
	Due        time.Time
	Recurrence ReminderRecurrence
	TimeZone   string
	// Anchor positions a recurring series when it differs from Due (see
	// ReminderOccurrence); zero means the series starts at Due.
	Anchor time.Time
	// Weekdays are a weekly recurrence's days; see Reminder.Weekdays.
	Weekdays []time.Weekday
}

type ReminderPage struct {
	Reminders  []Reminder
	NextCursor Cursor
	HasMore    bool
}

type ReminderRecurrence string

const (
	ReminderOnce    ReminderRecurrence = ""
	ReminderDaily   ReminderRecurrence = "daily"
	ReminderWeekly  ReminderRecurrence = "weekly"
	ReminderMonthly ReminderRecurrence = "monthly"
	ReminderYearly  ReminderRecurrence = "yearly"
)

func (recurrence ReminderRecurrence) Valid() bool {
	switch recurrence {
	case ReminderOnce, ReminderDaily, ReminderWeekly, ReminderMonthly, ReminderYearly:
		return true
	default:
		return false
	}
}

// ReminderTiming is when a first-party reminder comes due and how it recurs.
// The zero value is "no reminder": a to-do can have none, while a channel
// reminder always has one.
type ReminderTiming struct {
	DueAt      time.Time
	TimeZone   string
	Recurrence ReminderRecurrence
	// RecurrenceAnchor positions the series, fixed at creation (or edit) and
	// never advanced. It is the first due instant, or, when that first
	// occurrence was already clamped ("every month" set on the 31st after its
	// time had passed, first due on the 30th), the passed occurrence whose day
	// the series keeps. Recurrence is computed from it rather than from the
	// last DueAt so a monthly reminder on the 31st clamps to each short month's
	// last day and returns to the 31st afterwards, instead of drifting earlier
	// every time it meets a February. For one-time reminders it equals DueAt.
	RecurrenceAnchor time.Time
}

// Scheduled reports whether there is a reminder at all.
func (timing ReminderTiming) Scheduled() bool { return !timing.DueAt.IsZero() }

// ReminderDelivery is what the delivery worker has recorded about a reminder.
// An occurrence is delivered once LastDeliveredAt has reached its DueAt: a
// one-time reminder keeps its due date after it fires (so a to-do reads as
// overdue rather than done), and a recurring one moves DueAt to the next
// occurrence.
type ReminderDelivery struct {
	LastDeliveredAt time.Time
	AcknowledgedAt  time.Time
	FailedAt        time.Time
	FailureCode     string
}

// Pending reports whether the occurrence at the timing's due instant has
// still to be delivered.
func (delivery ReminderDelivery) Pending(timing ReminderTiming) bool {
	return timing.Scheduled() && delivery.FailedAt.IsZero() && delivery.LastDeliveredAt.Before(timing.DueAt)
}

// TodoSource is the message a to-do was made from: "Remind me about this" on
// a message, or a saved item moved to To-dos. The zero value is a to-do the
// member wrote themselves.
type TodoSource struct {
	MessageID    MessageID
	Conversation ConversationID
	Timestamp    MessageTimestamp
}

func (source TodoSource) Set() bool { return source.MessageID != "" }

// TodoTitleLimit and TodoDetailsLimit bound what a member types into Add
// To-do. Slack publishes no limit; these are product choices sized like the
// reminder text Later accepted.
const (
	TodoTitleLimit   = 3000
	TodoDetailsLimit = 4000
)

// Todo is an item in a member's private To-dos tab, Slack's replacement for
// Later. "Reminders attach a due date to your to-dos": Reminder is optional,
// and its delivery never marks the to-do done — an overdue to-do is one whose
// reminder has fired and that the member has not finished. Done is the
// member's own decision, recorded in CompletedAt.
type Todo struct {
	ID           TodoID
	WorkspaceID  WorkspaceID
	UserID       UserID
	Title        string
	Details      string
	Source       TodoSource
	Reminder     ReminderTiming
	Delivery     ReminderDelivery
	CreatedAt    time.Time
	UpdatedAt    time.Time
	CompletedAt  time.Time
	SnoozedUntil int64
}

func (todo Todo) Done() bool { return !todo.CompletedAt.IsZero() }

// Valid is the shape every storage profile requires of a stored to-do: a
// title, an owner, a complete source or none, and a recurrence only on a
// reminder that exists.
func (todo Todo) Valid() bool {
	return todo.ID != "" && todo.WorkspaceID != "" && todo.UserID != "" &&
		strings.TrimSpace(todo.Title) != "" && len(todo.Title) <= TodoTitleLimit && len(todo.Details) <= TodoDetailsLimit &&
		todo.Source.Set() == (todo.Source.Conversation != "" && todo.Source.Timestamp != "") &&
		todo.Reminder.Valid()
}

// Valid allows the zero timing (no reminder) and otherwise requires a known
// recurrence and zone.
func (timing ReminderTiming) Valid() bool {
	if !timing.Scheduled() {
		return timing.Recurrence == ReminderOnce && timing.RecurrenceAnchor.IsZero()
	}
	return timing.Recurrence.Valid() && timing.TimeZone != ""
}

// ReminderGroup places the to-do in one of the To-dos filter's three
// reminder groups at now.
func (todo Todo) ReminderGroup(now time.Time) TodoReminderGroup {
	switch {
	case !todo.Reminder.Scheduled():
		return TodoNoReminder
	case todo.Reminder.DueAt.After(now):
		return TodoUpcoming
	default:
		return TodoOverdue
	}
}

// Badged reports whether this to-do's reminder has come due since the member
// last opened To-dos, which is what puts a badge on To-dos and Activity.
func (todo Todo) Badged() bool {
	return !todo.Done() && todo.Delivery.LastDeliveredAt.After(todo.Delivery.AcknowledgedAt)
}

// TodoTitleFromMessage is the title a to-do made from a message takes when
// nobody typed one (moving a saved item to To-dos, or a saved item completed
// in Later before schema 218): the message's first line, shortened, or a
// plain description of a message with no text of its own, such as a file.
// Slack publishes nothing on this; it is a product choice.
func TodoTitleFromMessage(text string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	line = strings.TrimSpace(line)
	if line == "" {
		return "Saved message"
	}
	const limit = 150
	runes := []rune(line)
	if len(runes) <= limit {
		return line
	}
	return strings.TrimSpace(string(runes[:limit-1])) + "…"
}

// TodoReminderGroup is one of the reminder groups Slack's To-dos filter
// offers. It is derived from the due date and the present, not stored, so it
// is a grouping rather than a lifecycle a to-do moves through: "Overdue to-dos with reminders in the past, Upcoming reminders with
// due dates in the future, and No reminder scheduled for to-dos with no
// reminder."
type TodoReminderGroup string

const (
	TodoOverdue    TodoReminderGroup = "overdue"
	TodoUpcoming   TodoReminderGroup = "upcoming"
	TodoNoReminder TodoReminderGroup = "none"
)

func (status TodoReminderGroup) Valid() bool {
	return status == TodoOverdue || status == TodoUpcoming || status == TodoNoReminder
}

// TodoSort is the To-dos "Sort by" choice: "Due date, Earliest date created,
// or Latest date created."
type TodoSort string

const (
	TodoSortDueDate       TodoSort = "due"
	TodoSortEarliestFirst TodoSort = "created"
	TodoSortLatestFirst   TodoSort = "created_desc"
)

func (sort TodoSort) Valid() bool {
	return sort == TodoSortDueDate || sort == TodoSortEarliestFirst || sort == TodoSortLatestFirst
}

// TodoQuery selects a page of a member's to-dos. Reminders empty means every
// group; Now is the instant that divides overdue from upcoming, fixed by the
// caller so one page and the next agree on it.
type TodoQuery struct {
	Done      bool
	Reminders []TodoReminderGroup
	Sort      TodoSort
	Now       time.Time
	Page      PageRequest
}

func (query TodoQuery) Valid() bool {
	if !query.Sort.Valid() || query.Now.IsZero() {
		return false
	}
	for _, status := range query.Reminders {
		if !status.Valid() {
			return false
		}
	}
	return true
}

// Includes reports whether a to-do in this reminder group belongs on the page.
func (query TodoQuery) Includes(status TodoReminderGroup) bool {
	return len(query.Reminders) == 0 || slices.Contains(query.Reminders, status)
}

// TodoPosition is where a to-do falls in a To-dos sort, in the units every
// storage profile keeps: whole seconds and the identifier that breaks ties.
// Due-date order puts to-dos with no reminder after every dated one.
type TodoPosition struct {
	DueAt     int64
	CreatedAt int64
	ID        TodoID
}

func PositionOf(todo Todo) TodoPosition {
	position := TodoPosition{CreatedAt: todo.CreatedAt.Unix(), ID: todo.ID}
	if todo.Reminder.Scheduled() {
		position.DueAt = todo.Reminder.DueAt.Unix()
	}
	return position
}

// Precedes reports whether position comes before other under sort.
func (position TodoPosition) Precedes(other TodoPosition, sort TodoSort) bool {
	switch sort {
	case TodoSortDueDate:
		if (position.DueAt == 0) != (other.DueAt == 0) {
			return other.DueAt == 0
		}
		if position.DueAt != other.DueAt {
			return position.DueAt < other.DueAt
		}
		return position.ID < other.ID
	case TodoSortLatestFirst:
		if position.CreatedAt != other.CreatedAt {
			return position.CreatedAt > other.CreatedAt
		}
		return position.ID > other.ID
	default:
		if position.CreatedAt != other.CreatedAt {
			return position.CreatedAt < other.CreatedAt
		}
		return position.ID < other.ID
	}
}

// NewTodoCursor names the last to-do of a page under its sort. The sort is
// part of the cursor, so a cursor from one sort is refused by another rather
// than silently skipping or repeating to-dos.
func NewTodoCursor(todo Todo, sort TodoSort) (Cursor, error) {
	position := PositionOf(todo)
	return NewListCursor(fmt.Sprintf("%s|%d|%d|%s", sort, position.DueAt, position.CreatedAt, position.ID))
}

// DecodeTodoCursor reads a NewTodoCursor cursor for sort. ok is false for the
// empty cursor, which starts at the beginning.
func DecodeTodoCursor(cursor Cursor, sort TodoSort) (TodoPosition, bool, error) {
	raw, err := DecodeListCursor(cursor)
	if err != nil || raw == "" {
		return TodoPosition{}, false, err
	}
	parts := strings.SplitN(raw, "|", 4)
	if len(parts) != 4 || TodoSort(parts[0]) != sort || parts[3] == "" {
		return TodoPosition{}, false, ErrInvalidCursor
	}
	due, dueErr := strconv.ParseInt(parts[1], 10, 64)
	created, createdErr := strconv.ParseInt(parts[2], 10, 64)
	if dueErr != nil || createdErr != nil || due < 0 {
		return TodoPosition{}, false, ErrInvalidCursor
	}
	return TodoPosition{DueAt: due, CreatedAt: created, ID: TodoID(parts[3])}, true, nil
}

type TodoPage struct {
	Items      []Todo
	NextCursor Cursor
	HasMore    bool
}

// TodoRequest is what Add To-do, "Remind me about this" and moving a saved
// item to To-dos ask for. SourceChannel and SourceTimestamp name a message
// the member can read; both or neither.
type TodoRequest struct {
	// RequireUnsaved applies the Web API's one-save-per-message rule.
	RequireUnsaved  bool
	Title           string
	Details         string
	SourceChannel   ConversationID
	SourceTimestamp MessageTimestamp
	Reminder        ReminderTiming
	DateDue         int64
}

// TodoEdit replaces the text in the editor. Partial edits from todos.update
// preserve details and any field omitted by the app. A zero date clears it.
type TodoEdit struct {
	Partial      bool
	DateDue      *int64
	Status       string
	SnoozedUntil int64
	Title        string
	Details      string
}

// ChannelReminder is a reminder /remind sets for a channel: Slackbot posts it
// there when it comes due. It is not a to-do: it has no done state, never
// appears in To-dos, and "can't be edited, but you can delete and recreate"
// it. /remind list privately lists the ones a member created.
type ChannelReminder struct {
	ID          ChannelReminderID
	WorkspaceID WorkspaceID
	Creator     UserID
	Channel     ConversationID
	Text        string
	Reminder    ReminderTiming
	Delivery    ReminderDelivery
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// Valid is the shape every storage profile requires of a stored channel
// reminder: unlike a to-do, it always has a due date.
func (reminder ChannelReminder) Valid() bool {
	return reminder.ID != "" && reminder.WorkspaceID != "" && reminder.Creator != "" && reminder.Channel != "" &&
		strings.TrimSpace(reminder.Text) != "" && len(reminder.Text) <= TodoTitleLimit &&
		reminder.Reminder.Scheduled() && reminder.Reminder.Valid()
}

// Finished reports whether a one-time channel reminder has been posted.
func (reminder ChannelReminder) Finished() bool {
	return reminder.Reminder.Recurrence == ReminderOnce && reminder.Delivery.FailedAt.IsZero() && !reminder.Delivery.Pending(reminder.Reminder)
}

type ChannelReminderPage struct {
	Items      []ChannelReminder
	NextCursor Cursor
	HasMore    bool
}

type ChannelReminderRequest struct {
	Channel  ConversationID
	Text     string
	Reminder ReminderTiming
}

type ScheduledMessage struct {
	WorkspaceID     WorkspaceID
	ID              ScheduledMessageID
	Channel         ConversationID
	Author          UserID
	AppID           AppID
	BotID           BotID
	CredentialHash  string
	Text            string
	Blocks          string
	Attachments     string
	Metadata        string
	StreamState     string
	ThreadTimestamp MessageTimestamp
	PostAt          time.Time
	CreatedAt       time.Time
	DeliveredAt     time.Time
	FailedAt        time.Time
	FailureCode     string
	FileAttachments []DraftAttachment
}

type ScheduledMessagePage struct {
	Items      []ScheduledMessage
	NextCursor Cursor
	HasMore    bool
}

type ScheduledMessageRequest struct {
	Channel         ConversationID
	Text            string
	Blocks          string
	Attachments     string
	Metadata        string
	StreamState     string
	ThreadTimestamp MessageTimestamp
	PostAt          time.Time
	AppID           AppID
	BotID           BotID
	CredentialHash  string
	FileAttachments []DraftAttachment
}

type ScheduledMessageQuery struct {
	CredentialHash string
	Channel        ConversationID
	Oldest         time.Time
	Latest         time.Time
	Page           PageRequest
}

// Draft is private first-party composer state. Conversation and
// ThreadTimestamp form the destination coordinate: a channel composer and each
// thread composer have independent drafts, as Slack exposes them.
type Draft struct {
	WorkspaceID     WorkspaceID
	UserID          UserID
	ConversationID  ConversationID
	ThreadTimestamp MessageTimestamp
	Text            string
	Attachments     []DraftAttachment
	UpdatedAt       time.Time
}

// DraftAttachment is a private reference to an uploaded-but-unshared blob.
// The upload remains owned by the draft's member and is not a workspace File
// until the composer sends it through the ordinary atomic file completion
// path.
type DraftAttachment struct {
	UploadID ExternalUploadID
	Name     string
	Title    string
	MIMEType string
	Size     int64
}

type DraftPage struct {
	Items      []Draft
	NextCursor Cursor
	HasMore    bool
}

// ScheduledMessageUpdate is a first-party client operation, not an invented
// Slack Web API method. Slack's public API updates by delete-plus-schedule;
// SameOldChat's own UI needs one atomic replacement so a failed reschedule
// cannot lose the pending message.
type ScheduledMessageUpdate struct {
	WorkspaceID    WorkspaceID
	ID             ScheduledMessageID
	Channel        ConversationID
	Text           string
	PostAt         time.Time
	CredentialHash string
}

type UserGroup struct {
	WorkspaceID WorkspaceID
	ID          UserGroupID
	Name        string
	Handle      string
	Description string
	Creator     UserID
	UpdatedBy   UserID
	CreatedAt   time.Time
	UpdatedAt   time.Time
	DeletedAt   time.Time
	Enabled     bool
	Users       []UserID
	Channels    []ConversationID
	// OrgLevel marks a group admin.usergroups.create made for the whole
	// organization, as distinct from one usergroups.create made in a workspace.
	// It is fixed when the group is created.
	OrgLevel bool
	// Hidden is the inverse of Slack's is_visible, so that the zero value is
	// the visible group every existing record and every usergroups.create
	// group is.
	Hidden bool
	// Teams are the workspaces an organization group is assigned to by
	// admin.usergroups.addTeams and released from by removeTeams.
	Teams []WorkspaceID
}

type UserGroupPage struct {
	Groups     []UserGroup
	NextCursor Cursor
	HasMore    bool
}

type InviteRequestStatus string

const (
	InviteRequestPending  InviteRequestStatus = "pending"
	InviteRequestApproved InviteRequestStatus = "approved"
	InviteRequestDenied   InviteRequestStatus = "denied"
	// InviteRequestAccepted is terminal and is what makes an invitation
	// single-use: the transition to it is the same transaction that creates
	// the member, so a second acceptance finds nothing approved.
	InviteRequestAccepted InviteRequestStatus = "accepted"
	// InviteRequestRevoked is an approved invitation withdrawn before anyone
	// accepted it. Denied is the answer to a request; revoked is the
	// withdrawal of an answer already given, and an administrator reading the
	// record needs to tell those apart.
	InviteRequestRevoked InviteRequestStatus = "revoked"
)

type InviteRequest struct {
	ID                InviteRequestID
	WorkspaceID       WorkspaceID
	Email             string
	RequestedBy       UserID
	ChannelIDs        []ConversationID
	CustomMessage     string
	RealName          string
	Resend            bool
	Restricted        bool
	UltraRestricted   bool
	GuestExpirationAt time.Time
	Status            InviteRequestStatus
	CreatedAt         time.Time
	ReviewedAt        time.Time
	// ExpiresAt bounds how long the invitation may be accepted for. It is set
	// when the invitation is recorded, not when it is approved, because it is
	// the promise made to the invited person that ages — an invitation that
	// sat in the queue for a month is not fresh because someone finally
	// clicked approve.
	ExpiresAt  time.Time
	AcceptedAt time.Time
	AcceptedBy UserID
}

// InviteRequestAcceptance is everything one acceptance writes. It travels as a
// value because the store applies all of it or none of it.
type InviteRequestAcceptance struct {
	WorkspaceID WorkspaceID
	RequestID   InviteRequestID
	User        User
	Membership  WorkspaceMembership
	Channels    []ConversationID
	AcceptedAt  time.Time
}

// InviteRequestReviewable reports whether an administrator may move an
// invitation from one status to another. Approving and denying answer a
// pending request; revoking withdraws an approval nobody has accepted yet.
// Accepting is not a review — it is the invited person's transition, and it
// only happens inside the transaction that creates the member.
func InviteRequestReviewable(from, to InviteRequestStatus) bool {
	switch {
	case from == InviteRequestPending && (to == InviteRequestApproved || to == InviteRequestDenied):
		return true
	case from == InviteRequestApproved && to == InviteRequestRevoked:
		return true
	default:
		return false
	}
}

// Acceptable reports whether this invitation can still become a member at the
// given instant. Only an approved invitation can be accepted: recording an
// invitation and issuing it are deliberately distinct transitions, so an
// invitation nobody has approved confers nothing.
func (request InviteRequest) Acceptable(at time.Time) bool {
	return request.Status == InviteRequestApproved && !request.Expired(at)
}

// Expired is the single definition of a lapsed request, for the same reason
// SharedInvite.Expired is: the deadline used to be spelled out inside
// Acceptable, so acceptance was the only operation that knew about it and a
// request could be approved long after the promise it carries had aged out.
// The comment on ExpiresAt above describes exactly that case — a request that
// sat in the queue for a month — and nothing enforced it.
//
// A request with no deadline never expires, which is what a zero ExpiresAt
// means on a row written before the lifetime existed.
func (request InviteRequest) Expired(at time.Time) bool {
	return !request.ExpiresAt.IsZero() && at.After(request.ExpiresAt)
}

type InviteRequestPage struct {
	Requests   []InviteRequest
	NextCursor Cursor
	HasMore    bool
}

type AppApprovalStatus string

const (
	AppApprovalRequested  AppApprovalStatus = "requested"
	AppApprovalApproved   AppApprovalStatus = "approved"
	AppApprovalRestricted AppApprovalStatus = "restricted"
	// AppApprovalCancelled records that the member who asked withdrew the
	// request. An administrator never decided it, so it is not a restriction.
	AppApprovalCancelled AppApprovalStatus = "cancelled"
)

type AppApproval struct {
	ID          AppID
	RequestID   AppRequestID
	WorkspaceID WorkspaceID
	Status      AppApprovalStatus
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

type AppApprovalPage struct {
	Apps       []AppApproval
	NextCursor Cursor
	HasMore    bool
}

type AppInstallation struct {
	AppID       AppID
	WorkspaceID WorkspaceID
	Enabled     bool
	CreatedAt   time.Time
}

// AppAuthorization is the non-secret perspective under which an installed app
// may receive Events API traffic. Multiple rotated access tokens can represent
// the same authorization; repositories collapse them by app/workspace/type/
// subject so delivery never duplicates a callback merely because credentials
// rotated.
type AppAuthorization struct {
	AppID       AppID
	WorkspaceID WorkspaceID
	UserID      UserID
	BotID       BotID
	TokenType   TokenType
	Scopes      []string
}

// AppEventCursor summarises the durable delivery state of one app transport.
// It is intentionally payload-free: administration can explain queue progress
// and retry state without exposing event bodies from installed workspaces.
//
// Delivery state is kept per record, so this is a summary: every record at or
// below AcknowledgedSequence is settled; InFlight* names the earliest record a
// worker holds a lease on; Retry* describes the earliest record waiting for a
// retry; Pending counts the records claimed but not yet settled.
type AppEventCursor struct {
	AppID                AppID
	Surface              string
	AcknowledgedSequence uint64
	InFlightSequence     uint64
	InFlightUntil        time.Time
	RetryAt              time.Time
	RetryCount           int
	RetryReason          string
	Pending              int
}

// AppDeliveryHealth is the developer-facing projection of an app's configured
// event transport and its durable cursor. PendingEvaluation means at least one
// journal record still needs subscription and visibility evaluation; it does
// not incorrectly claim that every pending record will become a callback.
type AppDeliveryHealth struct {
	AppID                AppID
	Surface              string
	Endpoint             string
	Configured           bool
	Installed            bool
	AcknowledgedSequence uint64
	InFlightSequence     uint64
	InFlightUntil        time.Time
	RetryAt              time.Time
	RetryCount           int
	RetryReason          string
	PendingEvaluation    bool
	NextEventTopic       string
	NextEventAt          time.Time
	// RecentAttempts is a bounded, newest-first history of delivery outcomes, and
	// DeliveredCount/FailedCount summarise the retained window. They are honest
	// about being a window: they count what is still retained, not all time.
	RecentAttempts []AppDeliveryAttempt
	DeliveredCount int
	FailedCount    int
}

// AppDeliveryAttempt is one recorded outcome of handing an event to an app:
// delivered when the app acknowledged it, or failed when it was released back for
// retry with a reason. It is retained as a bounded, best-effort audit history so
// an app owner sees what happened rather than only the current cursor.
type AppDeliveryAttempt struct {
	AppID       AppID
	Surface     string
	Sequence    uint64
	Attempt     int
	Delivered   bool
	Reason      string
	AttemptedAt time.Time
}

// App is the durable developer-owned Slack application. Installation records
// deliberately reference this aggregate rather than acting as the app model
// themselves: an uninstalled app still has credentials, configuration,
// collaborators, and manifest history.
type App struct {
	ID                     AppID
	DevelopmentWorkspaceID WorkspaceID
	OwnerID                UserID
	Name                   string
	Description            string
	ClientID               string
	SigningSecretHash      string
	// SigningSecretCiphertext is storage-internal encrypted credential
	// material. It must never cross the public service or gRPC boundary.
	SigningSecretCiphertext     string
	VerificationTokenHash       string
	VerificationTokenCiphertext string
	ManifestVersion             int64
	Distribution                string
	SocketModeEnabled           bool
	TokenRotationEnabled        bool
	Deleted                     bool
	// IconURL is what a client draws beside the app's messages. It is a URL and
	// not blob bytes: the icon is set from a URL the app already serves.
	IconURL   string
	CreatedAt time.Time
	UpdatedAt time.Time
}

// ExternalAuthToken is an app's credential with a service outside this
// deployment. The secret is stored encrypted and never crosses the public
// boundary, in the same way an app's signing secret does not.
type ExternalAuthToken struct {
	ID          string
	AppID       AppID
	WorkspaceID WorkspaceID
	UserID      UserID
	Provider    string
	Ciphertext  string
	ExpiresAt   time.Time
	CreatedAt   time.Time
}

// AppConnectionResult keeps per-member failures separate from an invalid
// batch or failed transaction. Repeating an unchanged status adds no entry.
type AppConnectionResult struct {
	Changed []UserID
	Missing []UserID
}

// AppUserConnection is what apps.user.connection.update reports about a
// member's connection to an app: connected or disconnected.
type AppUserConnection string

const (
	AppUserConnected    AppUserConnection = "connected"
	AppUserDisconnected AppUserConnection = "disconnected"
)

func (status AppUserConnection) Valid() bool {
	return status == AppUserConnected || status == AppUserDisconnected
}

// ExternalAuthProvider is an OAuth provider an app declares so its members can
// connect an account with a service outside this deployment. The client secret
// is stored encrypted and never crosses the public boundary, the same way an
// app's signing secret does not. AuthorizationURL and TokenURL are the
// provider's own OAuth endpoints; the connect flow redirects to the first and
// exchanges the returned code at the second.
type ExternalAuthProvider struct {
	AppID                  AppID
	Name                   string
	ClientID               string
	ClientSecretCiphertext string
	AuthorizationURL       string
	TokenURL               string
	Scopes                 []string
	CreatedAt              time.Time
}

// ExternalAuthProviderConfig is the plaintext an owner supplies to declare a
// provider: the client secret is sealed on the way into storage, so it appears
// here and nowhere the value is read back.
type ExternalAuthProviderConfig struct {
	Name             string
	ClientID         string
	ClientSecret     string
	AuthorizationURL string
	TokenURL         string
	Scopes           []string
}

// AssistantSearchAvailability is what an assistant may search here.
type AssistantSearchAvailability struct {
	Enabled           bool
	SearchableSources []string
}

type AppManifestRevision struct {
	AppID     AppID
	Version   int64
	Manifest  string
	CreatedBy UserID
	CreatedAt time.Time
}

// AppManifestSnapshot is the current durable configuration for an installed
// application. It is an internal storage result used by delivery workers; the
// manifest remains versioned independently of the app aggregate.
type AppManifestSnapshot struct {
	App      App
	Manifest string
}

// InstalledApp is the user-facing, non-secret projection of an app installed
// in one workspace. It deliberately excludes developer credentials and the raw
// manifest from the process boundary.
// AppFunction is one function an installed app declares in its manifest.
// RoleAssignment gives one member a system role over one entity. Slack scopes a
// role to a channel or to the workspace, so the entity identifier carries which.
type RoleAssignment struct {
	RoleID      string
	EntityID    string
	UserID      UserID
	WorkspaceID WorkspaceID
	CreatedAt   time.Time
}

type RoleAssignmentPage struct {
	Assignments []RoleAssignment
	NextCursor  Cursor
	HasMore     bool
}

// ActivityLevel is how severe one app activity entry is. Slack orders them, and
// a caller asking for warnings and above needs the order rather than the names.
type ActivityLevel string

const (
	ActivityTrace ActivityLevel = "trace"
	ActivityDebug ActivityLevel = "debug"
	ActivityInfo  ActivityLevel = "info"
	ActivityWarn  ActivityLevel = "warn"
	ActivityError ActivityLevel = "error"
	ActivityFatal ActivityLevel = "fatal"
)

// Rank orders the levels. An unrecognised level ranks below trace, so a filter
// asking for warnings and above never admits one by accident.
func (level ActivityLevel) Rank() int {
	switch level {
	case ActivityTrace:
		return 1
	case ActivityDebug:
		return 2
	case ActivityInfo:
		return 3
	case ActivityWarn:
		return 4
	case ActivityError:
		return 5
	case ActivityFatal:
		return 6
	}
	return 0
}

func (level ActivityLevel) Valid() bool { return level.Rank() > 0 }

// AppActivity is one entry in an app's activity log: what the platform ran on
// the app's behalf, and how it went.
type AppActivity struct {
	ID            int64
	AppID         AppID
	WorkspaceID   WorkspaceID
	ComponentType string
	ComponentID   string
	Level         ActivityLevel
	EventType     string
	Source        string
	Message       string
	TraceID       string
	CreatedAt     time.Time
}

type AppActivityPage struct {
	Activities []AppActivity
	NextCursor Cursor
	HasMore    bool
}

// AppActivityFilter narrows an activity read. A zero field is not applied.
type AppActivityFilter struct {
	AppID         AppID
	MinLevel      ActivityLevel
	MinCreatedAt  time.Time
	MaxCreatedAt  time.Time
	ComponentType string
	ComponentID   string
	Source        string
	TraceID       string
}

// LinkedObject is an external record a channel is linked to. Slack links a
// channel to a Salesforce record, so the pair names the organization and the
// record inside it.
type LinkedObject struct {
	ConversationID ConversationID
	WorkspaceID    WorkspaceID
	OrgID          string
	RecordID       string
	CreatedAt      time.Time
}

// ConversationLookup narrows a channel search to the channels an administrator
// is looking for. Slack lets an administrator find channels that have gone
// quiet or stayed small; a zero field means the filter is not applied, so a
// lookup that names nothing answers every channel.
type ConversationLookup struct {
	TeamIDs                   []WorkspaceID
	LastMessageActivityBefore time.Time
	MaxMemberCount            int
}

// WorkflowAuthStrategy decides whose credentials a workflow step runs under.
// Slack names two, and an unrecognised value would silently run a step as the
// builder when the administrator asked for the end user.
type WorkflowAuthStrategy string

const (
	WorkflowAuthBuilderChoice WorkflowAuthStrategy = "builder_choice"
	WorkflowAuthEndUserOnly   WorkflowAuthStrategy = "end_user_only"
)

func (strategy WorkflowAuthStrategy) Valid() bool {
	return strategy == WorkflowAuthBuilderChoice || strategy == WorkflowAuthEndUserOnly
}

// AppConfig is what an administrator decides about one installed app: which
// destinations its steps may reach, and whose credentials they run under.
type AppConfig struct {
	AppID                AppID
	WorkspaceID          WorkspaceID
	DomainURLs           []string
	DomainEmails         []string
	WorkflowAuthStrategy WorkflowAuthStrategy
	UpdatedAt            time.Time
}

// TokenType is which kind of credential a token is. It was a bare string
// compared against "bot" in about fifteen authorisation decisions, so a
// misspelling read as "not a bot" and sent a bot token down the user path.
type TokenType string

const (
	TokenBot  TokenType = "bot"
	TokenUser TokenType = "user"
)

func (kind TokenType) Valid() bool { return kind == TokenBot || kind == TokenUser }

// IsBot is the question every one of those decisions was really asking.
func (kind TokenType) IsBot() bool { return kind == TokenBot }

type BarrierID string

// BarrierSubject is what an information barrier stops. Slack declares three and
// requires every barrier to restrict all three, so a barrier that restricts a
// subset cannot be built.
type BarrierSubject string

const (
	BarrierSubjectDirect      BarrierSubject = "im"
	BarrierSubjectGroupDirect BarrierSubject = "mpim"
	BarrierSubjectCall        BarrierSubject = "call"
)

// BarrierSubjects is every subject a barrier restricts, in the order Slack
// reports them.
func BarrierSubjects() []BarrierSubject {
	return []BarrierSubject{BarrierSubjectDirect, BarrierSubjectGroupDirect, BarrierSubjectCall}
}

// ValidBarrierSubjects accepts exactly the three subjects, in any order and
// without repeats. Slack refuses anything else, because a barrier that stops
// direct messages but not calls is not a barrier.
func ValidBarrierSubjects(subjects []BarrierSubject) bool {
	seen := make(map[BarrierSubject]struct{}, len(subjects))
	for _, subject := range subjects {
		switch subject {
		case BarrierSubjectDirect, BarrierSubjectGroupDirect, BarrierSubjectCall:
			seen[subject] = struct{}{}
		default:
			return false
		}
	}
	return len(seen) == len(BarrierSubjects())
}

// InformationBarrier stops one user group from reaching another. The barrier is
// symmetric in effect but not in shape: Slack names one primary group and the
// groups it is barriered from.
type InformationBarrier struct {
	ID               BarrierID
	WorkspaceID      WorkspaceID
	PrimaryGroupID   UserGroupID
	BarrieredFromIDs []UserGroupID
	Subjects         []BarrierSubject
	UpdatedAt        time.Time
}

type InformationBarrierPage struct {
	Barriers   []InformationBarrier
	NextCursor Cursor
	HasMore    bool
}

// SessionDuration is how long a session lives, counted in seconds. Slack states
// the duration in seconds and refuses anything under eight hours, so a value
// finer than a second means nothing. Holding it as time.Duration let one be
// written and then truncated to zero at the transport boundary; this type
// cannot express one.
type SessionDuration int64

// MinimumSessionDuration is the shortest session Slack accepts.
const MinimumSessionDuration SessionDuration = 8 * 60 * 60

// Valid accepts the floor and anything above it. Zero means the workspace
// default; anything between zero and the floor is not valid, because storing it
// would silently make it the floor.
func (duration SessionDuration) Valid() bool {
	return duration == 0 || duration >= MinimumSessionDuration
}

func (duration SessionDuration) Duration() time.Duration {
	return time.Duration(duration) * time.Second
}

// DefaultSessionDuration is how long a session lives when no administrator has
// chosen a duration for the member. It is the workspace default the zero value
// of SessionDuration refers to.
const DefaultSessionDuration SessionDuration = 24 * 60 * 60

// SessionSettings is how long one member's sessions live and what ends them.
type SessionSettings struct {
	UserID                UserID
	WorkspaceID           WorkspaceID
	Duration              SessionDuration
	DesktopAppBrowserQuit bool
	MobileDeviceCheck     bool
	UpdatedAt             time.Time
}

// Lifetime is how long a session minted for this member may live.
//
// A session-minting path must ask this rather than write a constant. Both of
// them used to write 24 hours directly, so a duration an administrator set was
// stored, reported back by admin.users.session.getSettings, and then ignored:
// an administrator who set eight hours got a day. Resolving the default here
// means the zero value — "no override" — cannot be mistaken for "no session",
// and there is one place a caller can be wrong about.
func (settings SessionSettings) Lifetime() time.Duration {
	if settings.Duration == 0 {
		return DefaultSessionDuration.Duration()
	}
	return settings.Duration.Duration()
}

// AuthPolicyName names one authentication policy. Slack defines exactly one,
// and a name this deployment does not hold cannot be assigned to anybody.
type AuthPolicyName string

const AuthPolicyEmailPassword AuthPolicyName = "email_password"

func (name AuthPolicyName) Valid() bool { return name == AuthPolicyEmailPassword }

// PolicyEntityType names what an authentication policy applies to. Slack
// defines the member and nothing else, and the storage carries a foreign key to
// users, so widening this type means widening that key in the same change.
type PolicyEntityType string

const PolicyEntityUser PolicyEntityType = "USER"

func (kind PolicyEntityType) Valid() bool { return kind == PolicyEntityUser }

type AuthPolicyEntity struct {
	Policy      AuthPolicyName
	EntityType  PolicyEntityType
	EntityID    string
	WorkspaceID WorkspaceID
	CreatedAt   time.Time
}

type AuthPolicyEntityPage struct {
	Entities   []AuthPolicyEntity
	TotalCount int
	NextCursor Cursor
	HasMore    bool
}

type AppFunction struct {
	AppID       AppID
	AppName     string
	CallbackID  string
	Title       string
	Description string
}

type InstalledApp struct {
	ID                  AppID
	Name                string
	Description         string
	HomeTabEnabled      bool
	MessagesTabEnabled  bool
	MessagesTabReadOnly bool
	BotDisplayName      string
	BotUserID           UserID
}

// AppTrigger is the durable one-use, short-lived capability produced by an
// interaction. TokenHash is a digest; the plaintext trigger_id is returned only
// in the signed request to the owning app.
type AppTrigger struct {
	TokenHash   string
	AppID       AppID
	WorkspaceID WorkspaceID
	UserID      UserID
	CreatedAt   time.Time
	ExpiresAt   time.Time
	ConsumedAt  time.Time
}

// AppResponseURL is the durable capability behind response_url. Slack permits
// at most five uses in thirty minutes. OriginalMessageID is populated for
// interactive-message actions and empty for slash commands.
type AppResponseURL struct {
	TokenHash         string
	AppID             AppID
	WorkspaceID       WorkspaceID
	UserID            UserID
	ConversationID    ConversationID
	OriginalMessageID MessageID
	ThreadTimestamp   MessageTimestamp
	CreatedAt         time.Time
	ExpiresAt         time.Time
	UsesRemaining     int
}

type AppBlockAction struct {
	MessageID MessageID
	BlockID   string
	ActionID  string
	Type      string
	Value     string
	// ChosenOptions reports the text of the options chosen in an
	// external_select or multi_external_select, each with the Token the
	// service issued when it was loaded (AppOption.Token). Text without a
	// valid token is never sent to the app.
	ChosenOptions []AppChosenOption
}

// AppChosenOption is an external-select option a client says it chose.
type AppChosenOption struct {
	Value string
	Text  string
	Token string
}

// AppViewBlockAction is an interaction with an element rendered inside a
// modal or App Home view. State is the complete Slack view.state object at the
// instant of the action, not only the element that changed.
type AppViewBlockAction struct {
	ViewID   ViewID
	BlockID  string
	ActionID string
	Type     string
	Value    string
	State    string
}

// AppOptionQuery identifies one external_select or multi_external_select
// element, or one legacy dialog select with data_source "external". Exactly
// one of MessageID, ViewID and DialogID is set; a dialog element's name is
// both its BlockID and its ActionID.
type AppOptionQuery struct {
	AppID     AppID
	MessageID MessageID
	ViewID    ViewID
	DialogID  DialogID
	BlockID   string
	ActionID  string
	Value     string
}

type AppOption struct {
	Text        string
	Value       string
	Description string
	Group       string
	// Token vouches for Text within the view or message the option was
	// loaded for: the client returns it with a chosen option so the service
	// can put the option's text in view_submission and block_actions
	// payloads, as Slack does, without trusting text the browser made up.
	Token string
}

type AppShortcut struct {
	AppID        AppID
	AppName      string
	Name         string
	CallbackID   string
	Description  string
	Type         string
	Command      string
	UsageHint    string
	ShouldEscape bool
}

// AppConfigurationToken authenticates the manifest-management APIs. Only
// digests are persisted; plaintext access and refresh tokens are returned once
// by the service that creates or rotates them.
type AppAccessRequest struct {
	AppID              AppID
	WorkspaceID        WorkspaceID
	Actor              UserID
	ConfigurationToken string
	Manager            AppID
	Action             string
	Target             UserID
}

type AppAccess struct {
	// RestrictedTo is a storage-only policy additional to the administrator ACL.
	RestrictedTo  UserID
	Collaborators []UserID
	Manager       AppID
	Version       int64
}

func (access AppAccess) Includes(actor UserID) bool {
	return slices.Contains(access.Collaborators, actor)
}

type AppConfigurationToken struct {
	WorkspaceID WorkspaceID
	UserID      UserID
	ExpiresAt   time.Time
	Revoked     bool
}

type AppConfigurationCredentials struct {
	Token        string
	RefreshToken string
	WorkspaceID  WorkspaceID
	UserID       UserID
	IssuedAt     time.Time
	ExpiresAt    time.Time
}

type AppCredentials struct {
	ClientID          string
	ClientSecret      string
	SigningSecret     string
	VerificationToken string
}

// IncomingWebhookPost is what an incoming webhook's payload asks to post:
// its text, blocks and attachments, the thread it replies in, and whether its
// links and media are handed to apps to unfurl. The official SDKs' webhook
// clients send unfurl_links and unfurl_media (Python WebhookClient.send, Java
// com.slack.api.webhook.Payload); left out, they keep a message's default.
type IncomingWebhookPost struct {
	Text            string
	Blocks          string
	Attachments     string
	ThreadTimestamp MessageTimestamp
	IdempotencyKey  string
	UnfurlLinks     *bool
	UnfurlMedia     *bool
}

type IncomingWebhook struct {
	ID             IncomingWebhookID
	WorkspaceID    WorkspaceID
	AppID          AppID
	ConversationID ConversationID
	UserID         UserID
	SecretHash     string
	Enabled        bool
	CreatedAt      time.Time
}

// DeveloperWebhook identifies a channel binding without its URL or digest.
type DeveloperWebhook struct {
	ID        IncomingWebhookID
	Channel   string
	CreatedAt time.Time
	Enabled   bool
}

// AppDatastoreItem is one durable JSON object owned by one installed hosted
// app. Item contains canonical JSON; ID is the value of the datastore's
// declared primary key and is indexed separately so reads never depend on a
// database-specific JSON query implementation.
type AppDatastoreItem struct {
	AppID       AppID
	WorkspaceID WorkspaceID
	Datastore   string
	ID          string
	Item        string
	UpdatedAt   time.Time
}

type AppDatastoreQuery struct {
	Expression           string
	ExpressionAttributes string
	ExpressionValues     string
	Page                 PageRequest
}

type AppDatastoreQueryPage struct {
	Items      []string
	NextCursor Cursor
	HasMore    bool
}

type AppPermissionRequest struct {
	ID           AppRequestID
	WorkspaceID  WorkspaceID
	RequesterID  UserID
	TargetUserID UserID
	Scopes       []string
	TriggerID    string
	CreatedAt    time.Time
}

type FilePage struct {
	Files      []File
	NextCursor Cursor
	HasMore    bool
	// Total is populated by search reads. Ordinary file listings leave it zero.
	Total int
}

type RemoteFile struct {
	ID                FileID
	WorkspaceID       WorkspaceID
	ExternalID        string
	Title             string
	FileType          string
	ExternalURL       string
	PreviewImage      string
	IndexableContents string
	CreatedAt         time.Time
	Deleted           bool
	SharedChannels    []ConversationID
}

// ExternalFile is where a remote file lives: the app's own ID and URL for
// it, its preview image, and the file type the app declared.
type ExternalFile struct {
	ID           string
	URL          string
	FileType     string
	PreviewImage string
}

// IsExternal reports an app's remote file.
func (f File) IsExternal() bool {
	return f.External.ID != ""
}

// AsFile is the remote file as a file of the workspace, as search returns it.
func (r RemoteFile) AsFile() File {
	return File{
		ID: r.ID, WorkspaceID: r.WorkspaceID, Name: r.Title, Title: r.Title, CreatedAt: r.CreatedAt, Deleted: r.Deleted,
		SharedChannels: append([]ConversationID(nil), r.SharedChannels...),
		External:       ExternalFile{ID: r.ExternalID, URL: r.ExternalURL, FileType: r.FileType, PreviewImage: r.PreviewImage},
	}
}

type RemoteFilePage struct {
	Files      []RemoteFile
	NextCursor Cursor
	HasMore    bool
}

// RemoteFileFilter is files.remote.list's channel, ts_from and ts_to: the
// files shared into one channel, created within inclusive bounds. A zero
// field does not narrow the list. It is applied by the store, inside the
// keyset read, so a page is never emptied by a filter applied after it.
type RemoteFileFilter struct {
	Channel ConversationID
	From    time.Time
	To      time.Time
}

// Matches reports whether a remote file passes the filter.
func (f RemoteFileFilter) Matches(file RemoteFile) bool {
	if f.Channel != "" && !slices.Contains(file.SharedChannels, f.Channel) {
		return false
	}
	if !f.From.IsZero() && file.CreatedAt.Before(f.From) {
		return false
	}
	return f.To.IsZero() || !file.CreatedAt.After(f.To)
}

type List struct {
	ID                ListID
	WorkspaceID       WorkspaceID
	OwnerID           UserID
	Name              string
	DescriptionBlocks string
	Schema            string
	TodoMode          bool
	Version           int64
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

// ListTemplate is a reusable list definition — a name, a column schema, whether
// it is a to-do list, and optional starter rows — that a member instantiates
// into a new list. It is the workspace's, shared by everyone in it, so a team
// that keeps recreating the same shape saves it once. Slack ships templates and
// lets members save their own; this carries the member-saved kind, which is the
// one with durable per-workspace state.
type ListTemplate struct {
	ID                ListTemplateID
	WorkspaceID       WorkspaceID
	Creator           UserID
	Name              string
	DescriptionBlocks string
	Schema            string
	TodoMode          bool
	// SeedItems is a JSON array of starter rows a list receives when created from
	// this template, each row an item's fields in the same shape List items use.
	// It is empty for a structure-only template.
	SeedItems string
	CreatedAt time.Time
	UpdatedAt time.Time
}

type ListItem struct {
	ID           ListItemID
	ListID       ListID
	ParentItemID ListItemID
	WorkspaceID  WorkspaceID
	Fields       string
	CreatedBy    UserID
	UpdatedBy    UserID
	// AssigneeID is who the item belongs to, and DueAt is when it is wanted.
	// Both are columns of their own rather than cells inside Fields: the cells
	// are free-form values a list's own schema names, and these two are asked
	// about by the product itself — who is this for, and is it late — which a
	// value buried in JSON cannot answer without every reader parsing it.
	AssigneeID UserID
	DueAt      time.Time
	CreatedAt  time.Time
	UpdatedAt  time.Time
	Archived   bool
	Version    int64
}

// ListItemSummary is the part of an item an Activity row draws.
type ListItemSummary struct {
	ID       ListItemID
	Fields   string
	Archived bool
	DueAt    time.Time
}

// Overdue reports whether this summary is late at the given instant, by the
// same rule the item itself uses.
func (i ListItemSummary) Overdue(now time.Time) bool {
	return !i.Archived && !i.DueAt.IsZero() && i.DueAt.Before(now)
}

// Summary reduces an item to what a row needs.
func (i ListItem) Summary() ListItemSummary {
	return ListItemSummary{ID: i.ID, Fields: i.Fields, Archived: i.Archived, DueAt: i.DueAt}
}

// Overdue reports whether this item is late at the given instant. An archived
// item is never overdue: it has been dealt with, and telling someone that
// finished work is late is noise dressed as urgency.
func (i ListItem) Overdue(now time.Time) bool {
	return !i.Archived && !i.DueAt.IsZero() && i.DueAt.Before(now)
}

type ListItemPage struct {
	Items      []ListItem
	NextCursor Cursor
	HasMore    bool
}

type ListAccess struct {
	ListID     ListID
	EntityType GrantEntity
	EntityID   string
	Access     AccessLevel
}

type ListDownload struct {
	ID              ListDownloadID
	ListID          ListID
	WorkspaceID     WorkspaceID
	Status          string
	URL             string
	IncludeArchived bool
	CreatedAt       time.Time
}

type RemoteFileLookup struct {
	ID         FileID
	ExternalID string
}

type RemoteFileUpdate struct {
	Lookup            RemoteFileLookup
	SetTitle          bool
	Title             string
	SetFileType       bool
	FileType          string
	SetExternalURL    bool
	ExternalURL       string
	SetPreviewImage   bool
	PreviewImage      string
	SetIndexableData  bool
	IndexableContents string
}

func (value RemoteFileLookup) Valid() bool {
	return (strings.TrimSpace(string(value.ID)) != "") != (strings.TrimSpace(value.ExternalID) != "")
}

type Message struct {
	ID           MessageID
	WorkspaceID  WorkspaceID
	Conversation ConversationID
	AuthorID     UserID
	// AppID identifies the Slack app that authored the message. It is empty for
	// first-party human messages. Interactive elements must route through this
	// durable provenance rather than guessing from an action label or bot user.
	AppID       AppID
	Text        string
	Blocks      string
	Attachments string
	// Metadata is Slack's app-authored message metadata object as normalized
	// JSON. StreamState is an internal durable projection of chat.*Stream
	// chunks; it is not emitted by the Web API.
	Metadata        string
	StreamState     string
	ThreadTimestamp MessageTimestamp
	// ReplyBroadcast marks a thread reply that was also sent to the channel.
	// It is a column, not part of StreamState, because history pages on it:
	// conversations.history lists roots and broadcast replies, and a flag
	// buried in a JSON blob cannot be part of a keyset read.
	ReplyBroadcast bool
	CreatedAt      time.Time
	// EditedAt and EditedBy record the last edit. Slack's message object
	// carries an `edited` sub-object, and clients render "(edited)" from it.
	// The edit instant used to live only on the outbox event, so the fact was
	// unavailable to any reader of the message itself and the two could
	// disagree once an event was replayed.
	EditedAt time.Time
	EditedBy UserID
	// Subtype is Slack's message subtype for the messages a workspace
	// generates rather than a person composing them — joins, topic and
	// purpose changes, renames, and /me. An empty subtype is an ordinary
	// message. Subtypes a projection derives from other durable state
	// (file_share, thread_broadcast, bot_message) are deliberately NOT stored
	// here: they are computed where they are read.
	Subtype MessageSubtype
	Deleted bool
	Unfurls map[string]string
	// Files are the durable file shares carried by this message. A file that
	// merely names a channel in its metadata is not visible conversation
	// content; the message relationship supplies ordering, threads, events, API
	// projection, and the first-party timeline.
	Files []File
}

// MessageSubtype is the durable subtype vocabulary for workspace-generated
// messages. Slack renders each of these differently from a composed message:
// no avatar, no author column, and no message actions.
type MessageSubtype string

const (
	MessageSubtypeChannelJoin    MessageSubtype = "channel_join"
	MessageSubtypeChannelLeave   MessageSubtype = "channel_leave"
	MessageSubtypeChannelTopic   MessageSubtype = "channel_topic"
	MessageSubtypeChannelPurpose MessageSubtype = "channel_purpose"
	MessageSubtypeChannelName    MessageSubtype = "channel_name"
	MessageSubtypeMeMessage      MessageSubtype = "me_message"
	// MessageSubtypeHuddleThread is the message a huddle posts into its
	// conversation when it starts. The huddle's chat is that message's
	// thread, as in Slack, so what was said stays with the conversation after
	// the huddle ends.
	MessageSubtypeHuddleThread MessageSubtype = "huddle_thread"
)

// Valid reports whether a subtype is one this repository writes. An
// unrecognized value is refused at the storage boundary rather than being
// projected to clients as a subtype Slack does not define.
func (s MessageSubtype) Valid() bool {
	switch s {
	case "", MessageSubtypeChannelJoin, MessageSubtypeChannelLeave, MessageSubtypeChannelTopic,
		MessageSubtypeChannelPurpose, MessageSubtypeChannelName, MessageSubtypeMeMessage, MessageSubtypeHuddleThread:
		return true
	}
	return false
}

// System reports whether the subtype marks a message the workspace generated.
// Such a message carries no author identity to render and no actions to take.
func (s MessageSubtype) System() bool {
	return s != "" && s != MessageSubtypeMeMessage
}

// ThreadSummary is what a parent message reports about its replies: how many
// there are, who wrote them, and when the last one landed. Slack renders it
// under the parent as "N replies · last reply …", and it is the reason a
// timeline can show a thread without opening it.
//
// It is computed per parent by one batched query, never by counting a
// per-parent reply page: fifty rendered parents must not become fifty reads.
type ThreadSummary struct {
	ReplyCount   int
	Participants []UserID
	LastReplyAt  time.Time
	// Subscribed reports whether the reader follows the thread. It is the
	// only per-reader fact in the summary, which is why the service, not the
	// repository, fills it.
	Subscribed bool
}

// ReactionSummary is one emoji's row of Slack's `reactions` array: who reacted
// with it, in the order they did, and how many.
type ReactionSummary struct {
	Name  string
	Users []UserID
	Count int
}

// SummarizeReactions groups reaction rows into Slack's `reactions` array.
// Emoji appear in the order each was first used and users in the order they
// reacted, ties broken by name and user so the result is a function of the
// rows alone. Every storage profile builds the array here, so they cannot
// disagree about its order.
func SummarizeReactions(reactions []Reaction) []ReactionSummary {
	ordered := slices.Clone(reactions)
	slices.SortStableFunc(ordered, func(left, right Reaction) int {
		if compared := left.CreatedAt.Compare(right.CreatedAt); compared != 0 {
			return compared
		}
		if compared := strings.Compare(left.Name, right.Name); compared != 0 {
			return compared
		}
		return strings.Compare(string(left.UserID), string(right.UserID))
	})
	index := make(map[string]int, len(ordered))
	result := make([]ReactionSummary, 0, len(ordered))
	for _, reaction := range ordered {
		position, seen := index[reaction.Name]
		if !seen {
			position = len(result)
			index[reaction.Name] = position
			result = append(result, ReactionSummary{Name: reaction.Name})
		}
		result[position].Users = append(result[position].Users, reaction.UserID)
		result[position].Count++
	}
	return result
}

// MessageAnnotation is what a message carries beside its content in every
// Slack read that returns it: its reactions, grouped by emoji in the order each
// emoji first appeared, and whether it is pinned to its conversation.
type MessageAnnotation struct {
	Reactions []ReactionSummary
	Pinned    bool
}

// FollowedThread is one row of Slack's Threads view: a thread the member
// follows, with enough context to decide whether to open it.
//
// Unread is the count of replies after the member's read position in the
// containing conversation. It is deliberately not a separate per-thread cursor:
// the product has one read position per conversation, and inventing a second
// one here would let the Threads view and the conversation disagree about the
// same replies.
type FollowedThread struct {
	Conversation     ConversationID
	ConversationName string
	Root             MessageTimestamp
	RootText         string
	RootAuthorID     UserID
	ReplyCount       int
	UnreadReplies    int
	LastReplyAt      time.Time
}

type FollowedThreadPage struct {
	Threads    []FollowedThread
	NextCursor Cursor
	HasMore    bool
}

type MessageStreamStart struct {
	Conversation    ConversationID
	ThreadTimestamp MessageTimestamp
	AppID           AppID
	BotID           BotID
	RecipientTeamID WorkspaceID
	RecipientUserID UserID
	MarkdownText    string
	Chunks          string
	TaskDisplayMode string
	Username        string
	IconEmoji       string
	IconURL         string
}

type MessageStreamMutation struct {
	Conversation ConversationID
	Timestamp    MessageTimestamp
	AppID        AppID
	MarkdownText string
	Chunks       string
	Blocks       string
	Metadata     string
}

type MessageStreamState struct {
	Active          bool              `json:"active"`
	TaskDisplayMode string            `json:"task_display_mode,omitempty"`
	BotID           BotID             `json:"bot_id,omitempty"`
	Username        string            `json:"username,omitempty"`
	IconEmoji       string            `json:"icon_emoji,omitempty"`
	IconURL         string            `json:"icon_url,omitempty"`
	PlanTitle       string            `json:"plan_title,omitempty"`
	Tasks           []json.RawMessage `json:"tasks,omitempty"`
	ChunkBlocks     []json.RawMessage `json:"chunk_blocks,omitempty"`
	Warnings        []string          `json:"warnings,omitempty"`
	MarkdownText    bool              `json:"markdown_text,omitempty"`
	// ReplyBroadcast carries the flag on a scheduled message until it is
	// delivered. A delivered message records it in Message.ReplyBroadcast;
	// rows written before that column existed were migrated from here.
	ReplyBroadcast bool   `json:"reply_broadcast,omitempty"`
	Parse          string `json:"parse,omitempty"`
	MrkdwnDisabled bool   `json:"mrkdwn_disabled,omitempty"`
	LinkNames      bool   `json:"link_names,omitempty"`
	UnfurlLinks    *bool  `json:"unfurl_links,omitempty"`
	UnfurlMedia    *bool  `json:"unfurl_media,omitempty"`
	// FunctionExecutionID records that the message was posted with a
	// function execution's token. Like the bot identity it is provenance the
	// posting credential supplies: block_actions from the message carry that
	// execution's function_data.
	FunctionExecutionID WorkflowStepID `json:"function_execution_id,omitempty"`
}

// PostingBot is the bot a message was posted as: the bot a bot token
// authenticated, which the service records in the stream state of every
// bot-token post. A message a person posted with a user token issued to an
// app carries that app's app_id but no bot, exactly as on Slack — clients such
// as python-slack-sdk's RTM client drop every event whose bot_id is their own,
// so naming the app's bot on a user-token post hid it from the very app that
// posted it. Every projection (Web API, Events API, RTM) reads the bot here.
func (m Message) PostingBot() BotID {
	if m.StreamState == "" {
		return ""
	}
	var state MessageStreamState
	if json.Unmarshal([]byte(m.StreamState), &state) != nil {
		return ""
	}
	return state.BotID
}

// TextIsMarkup reports whether the message's text is Slack markup: neither
// markdown_text, which is Markdown, nor text posted with mrkdwn=false, which
// Slack shows without parsing. link_names applies only to markup.
func (m Message) TextIsMarkup() bool {
	if m.StreamState == "" {
		return true
	}
	var state MessageStreamState
	if json.Unmarshal([]byte(m.StreamState), &state) != nil {
		return true
	}
	return !state.MarkdownText && !state.MrkdwnDisabled
}

// UnfurlsLinks reports whether the links in the message may be unfurled as
// text-based content — the kind an app's unfurl domains produce through
// link_shared and chat.unfurl. chat.postMessage's unfurl_links ("Pass true to
// enable unfurling of primarily text-based content") decides when the poster
// gave it explicitly. A message that omits it is unfurled, whoever posted it:
// no published source in the repository states a different default for bot
// and person messages, so the behaviour before unfurl_links was applied is
// kept (specs/product-gap-audit.md).
func (m Message) UnfurlsLinks() bool {
	if m.StreamState == "" {
		return true
	}
	var state MessageStreamState
	if json.Unmarshal([]byte(m.StreamState), &state) != nil {
		return true
	}
	if state.UnfurlLinks != nil {
		return *state.UnfurlLinks
	}
	return true
}

// FunctionExecution is the function execution whose token posted the
// message, or empty for every other message.
func (m Message) FunctionExecution() WorkflowStepID {
	if m.StreamState == "" {
		return ""
	}
	var state MessageStreamState
	if json.Unmarshal([]byte(m.StreamState), &state) != nil {
		return ""
	}
	return state.FunctionExecutionID
}

// MessagePostRequest is the complete current chat.postMessage payload after
// transport decoding. Keeping it typed prevents the Web API, scheduled worker,
// and first-party composer from silently supporting different message shapes.
type MessagePostRequest struct {
	Conversation    ConversationID
	Text            string
	Blocks          string
	Attachments     string
	Metadata        string
	ThreadTimestamp MessageTimestamp
	IdempotencyKey  string
	AppID           AppID
	MarkdownText    bool
	ReplyBroadcast  bool
	Parse           string
	MrkdwnDisabled  bool
	LinkNames       bool
	UnfurlLinks     *bool
	UnfurlMedia     *bool
	Username        string
	IconEmoji       string
	IconURL         string
	// Subtype marks a message the workspace generated rather than a person
	// composing it. chat.meMessage sets me_message; the conversation
	// lifecycle mutations set their own. A caller cannot choose an arbitrary
	// value — postMessageAs refuses one the vocabulary does not define.
	Subtype MessageSubtype
	// BotID is the posting token's bot identity. A bot token's message
	// carries it as `bot_id`, and readers resolve `bot_profile` from it.
	BotID BotID
	// WritePublic is the chat:write.public grant: a bot holding it may post
	// to a public channel without joining it. It never reaches a private
	// channel or a direct conversation.
	WritePublic bool
	// FunctionExecutionID is the execution an execution-scoped token posted
	// for (TokenRecord.FunctionExecutionID).
	FunctionExecutionID WorkflowStepID
}

// MessagePatch preserves the difference between an omitted Slack field and a
// field explicitly set to an empty value. That distinction is observable:
// chat.update retains omitted blocks and attachments, while [] removes them.
// Plain strings cannot represent both states and previously caused the HTTP
// and gRPC compositions to erase rich content that an official SDK omitted.
type MessagePatch struct {
	Text        *string
	Blocks      *string
	Attachments *string
	// LinkNames is chat.update's link_names: it links the @names and #names
	// of the new text. It describes this edit only — the pinned reference
	// says an omitted link_names is overwritten with the default, none — so
	// an edit without it is not linked, whatever the message was posted with.
	LinkNames bool
	// MarkdownText marks Text as chat.update's markdown_text rather than
	// Slack markup, as chat.postMessage's markdown_text does.
	MarkdownText bool
	// Parse is chat.update's parse ("", "none" or "full"). Like link_names it
	// describes this edit: the pinned reference says an omitted parse is
	// overwritten with the default.
	Parse string
	// Metadata, when set, replaces the message's metadata. Only an app may
	// attach metadata, so AppID names the app making the edit.
	Metadata *string
	AppID    AppID
	// ReplyBroadcast broadcasts a thread reply to its channel, as
	// chat.update's reply_broadcast does. It cannot be withdrawn, and a
	// message outside a thread is already in its channel.
	ReplyBroadcast bool
	// FileIDs, when set, are the files the message carries after the edit,
	// in order: chat.update's file_ids.
	FileIDs *[]FileID
}

// Empty reports an edit that changes nothing.
func (p MessagePatch) Empty() bool {
	return p.Text == nil && p.Blocks == nil && p.Attachments == nil && p.Metadata == nil && !p.ReplyBroadcast && p.FileIDs == nil
}

// NoStructuredContent reports whether a normalized blocks or attachments value
// carries nothing: absent, or the empty array. Both storage profiles persist an
// absent attachment list as "[]", so a message read back never compares equal
// to "" — which is how chat.update with text="" used to blank a message whose
// only content was its text instead of answering no_text.
func NoStructuredContent(value string) bool {
	value = strings.TrimSpace(value)
	return value == "" || value == "[]"
}

// NormalizeBlocks validates and compacts a message's blocks and fills in the
// block_id and action_id values Slack generates when an app leaves them out
// (see AssignBlockIdentifiers). Every message write path calls it, so a stored
// message is always addressable by interactions.
func NormalizeBlocks(raw []byte) (string, error) {
	normalized, err := normalizeJSONArrayObjects(raw, "blocks")
	if err != nil || normalized == "" {
		return normalized, err
	}
	return assignMessageBlockIdentifiers(normalized)
}

func NormalizeAttachments(raw []byte) (string, error) {
	return normalizeJSONArrayObjects(raw, "attachments")
}

func normalizeJSONArrayObjects(raw []byte, name string) (string, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return "", nil
	}
	var blocks []json.RawMessage
	if err := json.Unmarshal(raw, &blocks); err != nil || blocks == nil {
		return "", fmt.Errorf("%s must be a JSON array", name)
	}
	if len(blocks) > 100 {
		return "", fmt.Errorf("%s exceed the maximum count", name)
	}
	for _, block := range blocks {
		// The array decode above already rejected malformed JSON, so a value
		// beginning with '{' is an object. Decoding each one into a map to
		// learn only its kind walks every nested value for nothing.
		if trimmed := bytes.TrimLeft(block, " \t\r\n"); len(trimmed) == 0 || trimmed[0] != '{' {
			return "", fmt.Errorf("each %s item must be a JSON object", name)
		}
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, raw); err != nil {
		return "", err
	}
	return compact.String(), nil
}

// NewUnfurlID names the posted message whose links a link_shared event asks
// an app to unfurl. chat.unfurl accepts it, with source=conversations_history,
// in place of channel and ts. Slack treats the value as opaque; this one is the
// conversation and the message timestamp joined by a dot, which neither part's
// leading segment can contain.
func NewUnfurlID(conversation ConversationID, timestamp MessageTimestamp) string {
	return string(conversation) + "." + string(timestamp)
}

// ParseUnfurlID reverses NewUnfurlID.
func ParseUnfurlID(value string) (ConversationID, MessageTimestamp, bool) {
	conversation, timestamp, found := strings.Cut(strings.TrimSpace(value), ".")
	if !found || conversation == "" || timestamp == "" {
		return "", "", false
	}
	return ConversationID(conversation), MessageTimestamp(timestamp), true
}

func NormalizeUnfurls(values map[string]string) (map[string]string, error) {
	result := make(map[string]string, len(values))
	for key, raw := range values {
		key = strings.TrimSpace(key)
		if key == "" || len(result) >= 100 {
			return nil, errors.New("invalid unfurl")
		}
		// Compact rejects malformed JSON on its own, so validating first would
		// scan every value twice to learn what the compaction already reports.
		var compact bytes.Buffer
		if err := json.Compact(&compact, []byte(raw)); err != nil {
			return nil, errors.New("invalid unfurl")
		}
		result[key] = compact.String()
	}
	return result, nil
}

// UnfurlEntities reads the Work Object entities of chat.unfurl's metadata
// argument as unfurls keyed by the link each one previews. The shape is
// @slack/types' EntityMetadata, which @slack/web-api 8.2.0's ChatUnfurlMetadata
// requires: entity_type, url, external_ref.id, entity_payload.attributes.title
// .text, and app_unfurl_url, "the exact URL posted in the source message.
// Required in metadata passed to chat.unfurl." Each entity is kept whole, as
// an unfurl's attachment is. Two entities for one link are refused rather than
// one silently replacing the other.
func UnfurlEntities(raw string) (map[string]string, error) {
	var metadata struct {
		Entities []json.RawMessage `json:"entities"`
	}
	if err := json.Unmarshal([]byte(raw), &metadata); err != nil || len(metadata.Entities) == 0 {
		return nil, errors.New("unfurl metadata names no entities")
	}
	result := make(map[string]string, len(metadata.Entities))
	for _, entity := range metadata.Entities {
		var shape struct {
			EntityType   string `json:"entity_type"`
			URL          string `json:"url"`
			AppUnfurlURL string `json:"app_unfurl_url"`
			ExternalRef  *struct {
				ID string `json:"id"`
			} `json:"external_ref"`
			EntityPayload *struct {
				Attributes *struct {
					Title *struct {
						Text string `json:"text"`
					} `json:"title"`
				} `json:"attributes"`
			} `json:"entity_payload"`
		}
		if err := json.Unmarshal(entity, &shape); err != nil ||
			strings.TrimSpace(shape.EntityType) == "" || strings.TrimSpace(shape.URL) == "" ||
			strings.TrimSpace(shape.AppUnfurlURL) == "" || shape.ExternalRef == nil || strings.TrimSpace(shape.ExternalRef.ID) == "" ||
			shape.EntityPayload == nil || shape.EntityPayload.Attributes == nil || shape.EntityPayload.Attributes.Title == nil ||
			strings.TrimSpace(shape.EntityPayload.Attributes.Title.Text) == "" {
			return nil, errors.New("unfurl metadata entity is incomplete")
		}
		link := strings.TrimSpace(shape.AppUnfurlURL)
		if _, duplicate := result[link]; duplicate {
			return nil, errors.New("two unfurl metadata entities name one link")
		}
		result[link] = string(entity)
	}
	return result, nil
}

type EphemeralMessage struct {
	ID           MessageID
	WorkspaceID  WorkspaceID
	Conversation ConversationID
	AuthorID     UserID
	AppID        AppID
	RecipientID  UserID
	Text         string
	Blocks       string
	Attachments  string
	Timestamp    MessageTimestamp
	// ThreadTimestamp places the ephemeral message in a thread, as
	// chat.postEphemeral's thread_ts does; empty is the channel.
	ThreadTimestamp MessageTimestamp
	// StreamState is the presentation the message was posted with, encoded
	// as Message.StreamState encodes a posted message's: markdown_text,
	// parse, link_names and the custom username and icon. Empty is none.
	StreamState string
	CreatedAt   time.Time
}

// EphemeralPresentation is how chat.postEphemeral asks its text to be shown
// and who it is shown as from: link_names, markdown_text, parse, and the
// username, icon_emoji and icon_url of a custom identity. It is what
// chat.postMessage records in MessageStreamState for a posted message.
type EphemeralPresentation struct {
	LinkNames    bool
	MarkdownText bool
	Parse        string
	Username     string
	IconEmoji    string
	IconURL      string
}

// WorkspaceAnalytics is the shape of the administration dashboard: counts a
// workspace owner needs to answer "how big is this and is it being used",
// derived from the durable rows rather than from a metrics pipeline this
// product does not have.
//
// Every "recent" figure is relative to one instant the caller passes, so the
// dashboard and any export made from the same call describe the same window —
// a store that chose its own window would make two readers disagree.
type WorkspaceAnalytics struct {
	Members          int
	ActiveMembers    int
	Guests           int
	Admins           int
	PublicChannels   int
	PrivateChannels  int
	ArchivedChannels int
	Messages         int
	RecentMessages   int
	Files            int
	RecentFiles      int
	// BusiestChannels are the conversations with the most messages in the
	// window, most first. Direct conversations are excluded: they are private
	// between their members and are not workspace activity an administrator
	// governs.
	BusiestChannels []ChannelActivity
	Since           time.Time
}

// AnalyticsKind is which analytics file an administrator asked for. Slack names
// three and refuses anything else, so a report nobody can produce cannot be
// requested.
type AnalyticsKind string

const (
	AnalyticsMember        AnalyticsKind = "member"
	AnalyticsPublicChannel AnalyticsKind = "public_channel"
	AnalyticsConversations AnalyticsKind = "conversations"
)

func (kind AnalyticsKind) Valid() bool {
	switch kind {
	case AnalyticsMember, AnalyticsPublicChannel, AnalyticsConversations:
		return true
	}
	return false
}

// AnalyticsDate renders the day an analytics row covers. Slack writes the day
// as YYYY-MM-DD, and the layout lives here so the two storage profiles cannot
// render it differently.
func AnalyticsDate(day time.Time) string {
	return day.UTC().Truncate(24 * time.Hour).Format(time.DateOnly)
}

// ParseAnalyticsDate reads the same rendering back.
func ParseAnalyticsDate(value string) (time.Time, error) {
	return time.Parse(time.DateOnly, value)
}

// AnalyticsRow is one line of an analytics file: what one member or one channel
// did on one day. A field the row's kind does not describe stays zero, because
// a member has no member count and a channel posts nothing itself.
type AnalyticsRow struct {
	Kind           AnalyticsKind
	Date           string
	EntityID       string
	Name           string
	MessagesPosted int
	ReactionsAdded int
	MemberCount    int
	IsActive       bool
}

type ChannelActivity struct {
	ConversationID ConversationID
	Name           string
	Messages       int
}

// AccessLog is one row of team.accessLogs: every access by one member from
// one IP address with one user agent, aggregated. Slack reports each such
// combination once with how many times it was seen and when first and last;
// recording a row per request answered the same login thousands of times.
type AccessLog struct {
	WorkspaceID WorkspaceID
	UserID      UserID
	Username    string
	// FirstAt and CreatedAt are date_first and date_last.
	FirstAt   time.Time
	CreatedAt time.Time
	Count     int64
	IP        string
	UserAgent string
}

// AccessLogPage is one page of the aggregated access log and the size of the
// whole log it pages through.
type AccessLogPage struct {
	Logins  []AccessLog
	Total   int
	HasMore bool
}

// AccessLogIP is the address an access is attributed to: the host part of a
// remote address, without the ephemeral source port that made every request
// from one machine look like a different address.
func AccessLogIP(remoteAddr string) string {
	remoteAddr = strings.TrimSpace(remoteAddr)
	if host, _, err := net.SplitHostPort(remoteAddr); err == nil {
		return host
	}
	return remoteAddr
}

type IntegrationLog struct {
	AppID       AppID
	AppType     string
	ChangeType  string
	ChannelID   ConversationID
	Date        time.Time
	Scope       string
	ServiceID   string
	ServiceType string
	UserID      UserID
	UserName    string
}

type IntegrationLogPage struct {
	Logs  []IntegrationLog
	Page  int
	Pages int
	Total int
}

type RTMConnection struct {
	ID          string
	WorkspaceID WorkspaceID
	UserID      UserID
	ExpiresAt   time.Time
	// Cursor is the journal position the stream opens at, captured when
	// rtm.connect issued the ticket.
	//
	// Without it the stream had nowhere to start and began at sequence zero,
	// so an official RTM client — which sends no Last-Event-ID and has no
	// argument to pass one — received the entire workspace journal as live
	// events on every connect. Real Slack sends hello and then only what
	// happens next.
	//
	// It is captured at rtm.connect rather than when the socket opens so the
	// gap between the two loses nothing: whatever is posted while the client
	// is dialling is delivered, exactly once, when it arrives.
	Cursor uint64
}

type SocketModeConnection struct {
	// CredentialHash binds the ticket and subsequent lease renewals to the
	// app-level credential. Only internal, preauthenticated tickets omit it.
	CredentialHash string `json:"-"`
	ID             string
	AppID          AppID
	ExpiresAt      time.Time
}

const SocketModeConnectionLimit = 10

type SocketModeResponse struct {
	AppID          AppID
	EnvelopeID     string
	Payload        string
	ReceivedAt     time.Time
	LeaseOwner     string
	LeaseExpiresAt time.Time
	AcknowledgedAt time.Time
}

// SocketModeInteraction is a durable, app-targeted slash command or
// interactivity envelope. It is separate from the workspace event outbox:
// interactions belong to exactly one app, while an ordinary workspace event
// may be subscribed to by several apps.
type SocketModeInteraction struct {
	EnvelopeID     string
	AppID          AppID
	WorkspaceID    WorkspaceID
	UserID         UserID
	Type           string
	Payload        string
	Response       AppResponseURL
	CreatedAt      time.Time
	LeaseOwner     string
	LeaseExpiresAt time.Time
	RetryAt        time.Time
	RetryCount     int
	RetryReason    string
	AcknowledgedAt time.Time
}

type ExternalUploadStatus string

type ExternalUpload struct {
	ID          ExternalUploadID
	WorkspaceID WorkspaceID
	Uploader    UserID
	Name        string
	Title       string
	MIMEType    string
	BlobKey     string
	FileID      FileID
	Size        int64
	// Description and FileType are files.getUploadURLExternal's alt_txt and
	// snippet_type, held on the ticket until completion makes the file they
	// describe; see File.Description and File.FileType.
	Description string
	FileType    string
	Status      ExternalUploadStatus
	CreatedAt   time.Time
	ExpiresAt   time.Time
	UploadedAt  time.Time
	CompletedAt time.Time
}

// ExternalUploadRequest asks for an upload ticket: the file's name, media
// type and exact length, how long the ticket lives, and the alt_txt and
// snippet_type files.getUploadURLExternal takes.
type ExternalUploadRequest struct {
	Name        string
	MIMEType    string
	Size        int64
	TTL         time.Duration
	Description string
	FileType    string
}

const (
	ExternalUploadPending   ExternalUploadStatus = "pending"
	ExternalUploadUploaded  ExternalUploadStatus = "uploaded"
	ExternalUploadCompleted ExternalUploadStatus = "completed"
)

type ExternalUploadCompletion struct {
	ID    ExternalUploadID
	Title string
}

// InternalScheduledCredential is the owner of a message a member schedules
// through the first-party client: the member, with no app. Keeping this
// coordinate in one place lets the web client preserve thread context through
// ScheduleMessageAs without duplicating the ownership contract that list and
// delete use.
func InternalScheduledCredential(workspaceID WorkspaceID, userID UserID) string {
	return ScheduledMessageOwner(workspaceID, userID, "", "")
}
