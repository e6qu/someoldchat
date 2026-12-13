package web

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/sameoldchat/sameoldchat/internal/auth"
	"github.com/sameoldchat/sameoldchat/internal/domain"

	"github.com/sameoldchat/sameoldchat/internal/store"
)

// ADMIN-02 is explicit that a policy the deployment cannot apply must not be
// rendered as a working control. This page therefore carries exactly the
// settings with a durable backend and an enforced effect — the workspace name,
// description, discoverability, icon, default channels and the permissions in
// domain.WorkspacePolicy — and says in plain
// words which governance controls do not exist here rather than drawing an
// inert switch for them.
//
// Retention used to be the largest of those, and this page said so. It now has
// a policy, storage, a sweep and an API, so the control is real — and it says
// two things a working toggle still owes the person using it: that deletion is
// permanent, and that it runs on a schedule rather than the instant content
// expires, which is Slack's behaviour too. The last-swept line exists so a
// stalled worker is visible; without it, a workspace could believe a policy was
// being applied for weeks after it stopped.

type workspaceSettingsData struct {
	CSRFToken       string
	Notice          string
	Name            string
	Description     string
	IconURL         string
	Discoverability string
	// Retention. The summary and the swept line are what make the control
	// honest: a duration alone would not tell an administrator whether the
	// policy is actually being applied.
	MessageRetentionDays  int
	FileRetentionDays     int
	CanvasRetentionDays   int
	RetentionSummary      string
	RetentionSweptAt      string
	RetentionSweptMachine string
	// ExternalTeams are the organizations this workspace shares channels with,
	// each with the number of channels a disconnection would end access to.
	// That count is the whole reason the list is worth reading before acting.
	ExternalTeams []workspaceConnectionView
	Options       []workspaceDiscoverabilityOption
	Channels      []workspaceDefaultChannelOption
	// ProfileFields are the custom profile fields members can fill in, and
	// FieldTypeOptions are the kinds a new one can be.
	ProfileFields    []profileFieldView
	FieldTypeOptions []profileFieldTypeOption
	// Permissions. PolicyError replaces the controls when the policy could
	// not be read, so a default is never drawn as though it were the
	// workspace's choice.
	BroadcastWarning       bool
	PrivateChannelCreators []workspaceAudienceOption
	PolicyError            string
	CanWrite               bool
}

type workspaceAudienceOption struct {
	Value    domain.PolicyAudience
	Label    string
	Detail   string
	Selected bool
}

// privateChannelCreatorChoices names every audience domain.PolicyAudience
// accepts for "who can create private channels", with what each one means.
var privateChannelCreatorChoices = []workspaceAudienceOption{
	{Value: domain.PolicyAudienceEveryone, Label: "Everyone", Detail: "Every full member. Multi-channel guests can also turn a group DM they are in into a private channel."},
	{Value: domain.PolicyAudienceAdmins, Label: "Workspace admins and owners only", Detail: "Everyone else is refused, whether they create a private channel or convert a group DM."},
	{Value: domain.PolicyAudienceOwners, Label: "Workspace owners only", Detail: "Administrators are refused too."},
}

type profileFieldView struct {
	ID      string
	Label   string
	Hint    string
	Type    string
	Options string
	Hidden  bool
}

type profileFieldTypeOption struct {
	Value string
	Label string
}

var profileFieldTypeChoices = []profileFieldTypeOption{
	{Value: string(domain.ProfileFieldText), Label: "Text"},
	{Value: string(domain.ProfileFieldDate), Label: "Date"},
	{Value: string(domain.ProfileFieldLink), Label: "Link"},
	{Value: string(domain.ProfileFieldOptionsList), Label: "Options list"},
}

type workspaceConnectionView struct {
	ID       string
	Name     string
	Channels int
}

type workspaceDiscoverabilityOption struct {
	Value    domain.WorkspaceDiscoverability
	Label    string
	Detail   string
	Selected bool
}

type workspaceDefaultChannelOption struct {
	ID       string
	Name     string
	Selected bool
}

// workspaceDiscoverabilityChoices names every value domain.Workspace accepts,
// with what each one means. A bare enum value in a dropdown makes an
// administrator guess which of "closed" and "invite_only" is stricter.
var workspaceDiscoverabilityChoices = []workspaceDiscoverabilityOption{
	{Value: domain.WorkspaceDiscoverabilityOpen, Label: "Open", Detail: "Anyone with an allowed email domain can find and join."},
	{Value: domain.WorkspaceDiscoverabilityInviteOnly, Label: "Invite only", Detail: "Findable, but joining requires an invitation."},
	{Value: domain.WorkspaceDiscoverabilityUnlisted, Label: "Unlisted", Detail: "Not listed anywhere; reachable only by a direct link."},
	{Value: domain.WorkspaceDiscoverabilityClosed, Label: "Closed", Detail: "Neither findable nor joinable."},
}

const workspaceSettingsMarkup = `{{define "title"}}Workspace settings · SameOldChat{{end}}
{{define "styles"}}` + authAdminStyle + `{{end}}
{{define "scripts"}}` + localTimeScript + `{{end}}
{{define "content"}}` + authAdminBar + `<main class="wrap" id="admin-main">
<div class="heading"><h1>Workspace settings</h1><p>Every control here changes durable workspace state and takes effect immediately.</p></div>
{{if .Notice}}<p class="notice" role="status">{{.Notice}}</p>{{end}}
<section class="card" aria-labelledby="identity-heading">
<div class="section-head"><h2 id="identity-heading">Identity</h2><p>What this workspace is called, and how it introduces itself.</p></div>
<form class="setup" method="post" action="/app/admin/settings/identity">
<input type="hidden" name="_csrf" value="{{.CSRFToken}}">
<label>Name<input name="name" maxlength="200" value="{{.Name}}" {{if not .CanWrite}}disabled{{end}} required></label>
<label>Icon URL<input name="icon_url" type="url" maxlength="2048" value="{{.IconURL}}" {{if not .CanWrite}}disabled{{end}}></label>
<label class="wide">Description<input name="description" maxlength="1000" value="{{.Description}}" {{if not .CanWrite}}disabled{{end}}></label>
{{if .CanWrite}}<button class="toggle" type="submit">Save identity</button>{{end}}
</form>
</section>
<section class="card" aria-labelledby="discoverability-heading">
<div class="section-head"><h2 id="discoverability-heading">Who can find and join</h2><p>This is enforced when someone tries to discover or join the workspace.</p></div>
<form method="post" action="/app/admin/settings/discoverability">
<input type="hidden" name="_csrf" value="{{.CSRFToken}}">
{{range .Options}}<div class="row"><span><strong>{{.Label}}</strong><br><span class="status">{{.Detail}}</span></span><label class="inline-form"><input type="radio" name="discoverability" value="{{.Value}}"{{if .Selected}} checked{{end}} {{if not $.CanWrite}}disabled{{end}}> <span class="visually-hidden">Choose {{.Label}}</span></label></div>{{end}}
{{if .CanWrite}}<p><button class="toggle" type="submit">Save who can join</button></p>{{end}}
</form>
</section>
<section class="card" aria-labelledby="defaults-heading">
<div class="section-head"><h2 id="defaults-heading">Default channels</h2><p>Every new member joins these when their account is created.</p></div>
<form method="post" action="/app/admin/settings/default-channels">
<input type="hidden" name="_csrf" value="{{.CSRFToken}}">
<fieldset class="channel-choices"><legend class="visually-hidden">Default channels</legend>{{range .Channels}}<label><input type="checkbox" name="channel_ids" value="{{.ID}}"{{if .Selected}} checked{{end}} {{if not $.CanWrite}}disabled{{end}}> #{{.Name}}</label>{{else}}<span class="read-only">This workspace has no channel to default into.</span>{{end}}</fieldset>
{{if .CanWrite}}<p><button class="toggle" type="submit">Save default channels</button></p>{{end}}
</form>
</section>
<section class="card" aria-labelledby="permissions-heading">
<div class="section-head"><h2 id="permissions-heading">Permissions</h2><p>Each of these is applied wherever the action happens: in the web client, the Web API, and an app acting for a member.</p></div>
{{if .PolicyError}}<p class="read-only" role="status">{{.PolicyError}}</p>{{else}}<form method="post" action="/app/admin/settings/permissions">
<input type="hidden" name="_csrf" value="{{.CSRFToken}}">
<fieldset class="channel-choices"><legend>Channel notifications</legend>
<label><input type="checkbox" name="broadcast_warning" value="on" aria-describedby="broadcast-warning-detail"{{if .BroadcastWarning}} checked{{end}} {{if not .CanWrite}}disabled{{end}}> Ask members to confirm before @channel, @here or @everyone notifies a channel</label>
<p class="read-only" id="broadcast-warning-detail">The confirmation appears in channels of six or more members. Turning it off does not change who may use these mentions.</p>
</fieldset>
<fieldset class="channel-choices"><legend>Who can create private channels</legend>
{{range .PrivateChannelCreators}}<label><input type="radio" name="private_channel_creators" value="{{.Value}}" aria-describedby="private-creators-{{.Value}}"{{if .Selected}} checked{{end}} {{if not $.CanWrite}}disabled{{end}}> <strong>{{.Label}}</strong></label>
<p class="read-only" id="private-creators-{{.Value}}">{{.Detail}}</p>{{end}}
<p class="read-only">Converting a group DM makes a private channel, so this governs that conversion too. Guests never create channels.</p>
</fieldset>
{{if .CanWrite}}<p><button class="toggle" type="submit">Save permissions</button></p>{{end}}
</form>{{end}}
</section>
<section class="card" aria-labelledby="retention-heading">
<div class="section-head"><h2 id="retention-heading">Retention</h2><p>Deletion under this policy is permanent and cannot be undone. It runs on a schedule rather than the instant something expires, so content stays readable for up to a day after its age passes the limit.</p></div>
<form class="setup" method="post" action="/app/admin/settings/retention">
<input type="hidden" name="_csrf" value="{{.CSRFToken}}">
<label>Keep messages for<input name="message_days" type="number" min="0" max="36499" value="{{.MessageRetentionDays}}" {{if not .CanWrite}}disabled{{end}}><span class="read-only">days · 0 keeps them forever</span></label>
<label>Keep files for<input name="file_days" type="number" min="0" max="36499" value="{{.FileRetentionDays}}" {{if not .CanWrite}}disabled{{end}}><span class="read-only">days · 0 keeps them forever</span></label>
<label>Keep canvases and lists for<input name="canvas_list_days" type="number" min="0" max="36499" value="{{.CanvasRetentionDays}}" {{if not .CanWrite}}disabled{{end}}><span class="read-only">days after their last edit · 0 keeps them forever</span></label>
{{if .CanWrite}}<button class="toggle" type="submit">Save retention</button>{{end}}
</form>
<p class="read-only">{{.RetentionSummary}}</p>
{{if .RetentionSweptAt}}<p class="read-only">Last swept <time datetime="{{.RetentionSweptMachine}}" data-local-time>{{.RetentionSweptAt}}</time>. A conversation is swept about once a day; if this is much older, the retention worker is not running.</p>{{else}}<p class="read-only">Nothing has been swept yet.</p>{{end}}
<p class="read-only">A channel can be given a shorter message limit of its own from its conversation details. A canvas or list is counted from its last edit, so editing one restarts its period; deleting it removes its version history and comments too.</p>
</section>
<section class="card" aria-labelledby="profile-fields-heading">
<div class="section-head"><h2 id="profile-fields-heading">Custom profile fields</h2><p>Fields every member can fill in on their profile. A hidden field's value is visible only to the member and to administrators; everyone else does not see it at all.</p></div>
{{if .ProfileFields}}<ul class="connections">{{range .ProfileFields}}<li class="connection"><span class="connection-name">{{.Label}} <span class="status">{{.Type}}{{if .Hidden}} · hidden{{end}}{{if .Options}} · {{.Options}}{{end}}</span></span>{{if $.CanWrite}}<form method="post" action="/app/admin/settings/profile-fields/delete"><input type="hidden" name="_csrf" value="{{$.CSRFToken}}"><input type="hidden" name="field_id" value="{{.ID}}"><button class="toggle" type="submit">Remove {{.Label}}</button></form>{{end}}</li>{{end}}</ul>
{{else}}<p class="read-only">No custom profile fields yet.</p>{{end}}
{{if .CanWrite}}<form class="setup" method="post" action="/app/admin/settings/profile-fields">
<input type="hidden" name="_csrf" value="{{.CSRFToken}}">
<label>Label<input name="label" maxlength="64" required></label>
<label>Hint<input name="hint" maxlength="255"></label>
<label>Type<select name="type">{{range .FieldTypeOptions}}<option value="{{.Value}}">{{.Label}}</option>{{end}}</select></label>
<label>Options<input name="options" placeholder="comma, separated"><span class="read-only">options list only</span></label>
<label class="inline-form"><input type="checkbox" name="hidden" value="true"> Hidden from other members</label>
<button class="toggle" type="submit">Add field</button>
</form>{{end}}
</section>
<section class="card" aria-labelledby="connect-heading">
<div class="section-head"><h2 id="connect-heading">Connected organizations</h2><p>Organizations this workspace shares channels with. Disconnecting one ends its access to every shared channel at once, not just the one you are looking at.</p></div>
{{if .ExternalTeams}}<ul class="connections">{{range .ExternalTeams}}<li class="connection"><span class="connection-name">{{.Name}}</span><span class="connection-count">{{.Channels}}</span>{{if $.CanWrite}}<form method="post" action="/app/admin/settings/disconnect"><input type="hidden" name="_csrf" value="{{$.CSRFToken}}"><input type="hidden" name="target_team" value="{{.ID}}"><button class="toggle" type="submit">Disconnect {{.Name}}</button></form>{{end}}</li>{{end}}</ul>
{{else}}<p class="read-only">This workspace shares no channels with another organization.</p>{{end}}
</section>
<section class="card" aria-labelledby="absent-heading">
<div class="section-head"><h2 id="absent-heading">Not governed here</h2><p>These are absent rather than off. A switch that changed nothing would be worse than no switch, because you would stop looking for the missing capability.</p></div>
<ul>
<li><strong>Converting Slack Connect group DMs.</strong> Slack lets owners restrict who converts a group DM with people from another organization into a private channel. A group DM here only ever holds members of this workspace, so there is no such conversion to restrict; converting any group DM follows who can create private channels, above.</li>
<li><strong>Audio and video.</strong> A huddle connects browsers directly to each other. There is no media server, so a huddle is only as large as every participant can upload to every other.</li>
</ul>
<p><a href="/app/admin/analytics">Workspace analytics</a> · <a href="/app/admin/audit">Audit</a> · <a href="/app/admin/auth">Access and invitations</a></p>
</section>
</main>{{end}}`

var workspaceSettingsTemplate = mustPage(workspaceSettingsMarkup)

type analyticsData struct {
	Since            string
	Days             int
	DayOptions       []int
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
	Busiest          []domain.ChannelActivity
}

const analyticsMarkup = `{{define "title"}}Workspace analytics · SameOldChat{{end}}
{{define "styles"}}` + authAdminStyle + `<style>
.figures{display:grid;grid-template-columns:repeat(auto-fit,minmax(min(100%,150px),1fr));gap:14px;margin:0}
.figure{padding:14px;border:1px solid var(--line);border-radius:10px}
.figure dt{color:var(--muted);font-size:12px;text-transform:uppercase;letter-spacing:.04em}
.figure dd{margin:4px 0 0;font-size:26px;font-weight:800}
.figure .qualifier{display:block;font-size:12px;font-weight:400;color:var(--muted)}
</style>{{end}}
{{define "scripts"}}` + localTimeScript + `{{end}}
{{define "content"}}` + authAdminBar + `<main class="wrap" id="admin-main">
<div class="heading"><h1>Workspace analytics</h1><p>Counted from the durable rows at the moment you loaded this page. There is no sampling and no delay, and nothing here is retained separately.</p></div>
<section class="card" aria-labelledby="window-heading">
<div class="section-head"><h2 id="window-heading">Window</h2><p>Recent figures cover the last {{.Days}} days, from {{.Since}}.</p></div>
<form method="get" action="/app/admin/analytics"><label class="inline-form">Days<select name="days">{{range .DayOptions}}<option value="{{.}}"{{if eq . $.Days}} selected{{end}}>{{.}}</option>{{end}}</select></label> <button class="toggle secondary" type="submit">Change window</button></form>
</section>
<section class="card" aria-labelledby="people-heading">
<div class="section-head"><h2 id="people-heading">People</h2></div>
<dl class="figures">
<div class="figure"><dt>Members</dt><dd>{{.Members}}</dd></div>
<div class="figure"><dt>Active</dt><dd>{{.ActiveMembers}}<span class="qualifier">not deactivated</span></dd></div>
<div class="figure"><dt>Guests</dt><dd>{{.Guests}}</dd></div>
<div class="figure"><dt>Administrators</dt><dd>{{.Admins}}<span class="qualifier">including owners</span></dd></div>
</dl>
</section>
<section class="card" aria-labelledby="places-heading">
<div class="section-head"><h2 id="places-heading">Channels</h2><p>Direct conversations are not counted: they are private between their members.</p></div>
<dl class="figures">
<div class="figure"><dt>Public</dt><dd>{{.PublicChannels}}</dd></div>
<div class="figure"><dt>Private</dt><dd>{{.PrivateChannels}}</dd></div>
<div class="figure"><dt>Archived</dt><dd>{{.ArchivedChannels}}</dd></div>
</dl>
</section>
<section class="card" aria-labelledby="activity-heading">
<div class="section-head"><h2 id="activity-heading">Activity</h2></div>
<dl class="figures">
<div class="figure"><dt>Messages</dt><dd>{{.Messages}}<span class="qualifier">all time, excluding deleted</span></dd></div>
<div class="figure"><dt>Messages recently</dt><dd>{{.RecentMessages}}<span class="qualifier">last {{.Days}} days</span></dd></div>
<div class="figure"><dt>Files</dt><dd>{{.Files}}</dd></div>
<div class="figure"><dt>Files recently</dt><dd>{{.RecentFiles}}<span class="qualifier">last {{.Days}} days</span></dd></div>
</dl>
<h3>Busiest channels</h3>
<div class="table-scroll" tabindex="0" role="region" aria-label="Busiest channels"><table><thead><tr><th scope="col">Channel</th><th scope="col">Messages</th></tr></thead><tbody>{{range .Busiest}}<tr><td>#{{.Name}}</td><td>{{.Messages}}</td></tr>{{else}}<tr><td colspan="2"><p class="empty">Nothing was posted in this window.</p></td></tr>{{end}}</tbody></table></div>
</section>
<p><a href="/app/admin/settings">Workspace settings</a> · <a href="/app/admin/audit">Audit</a></p>
</main>{{end}}`

var analyticsTemplate = mustPage(analyticsMarkup)

func (h Handler) workspaceSettingsPage(w http.ResponseWriter, r *http.Request) {
	principal, ok := h.authAdminAllowed(w, r, auth.ScopeAdminUsersRead, auth.ScopeAdminUsersWrite)
	if !ok {
		return
	}
	sessionCookie, err := r.Cookie(auth.SessionCookieName)
	if err != nil || strings.TrimSpace(sessionCookie.Value) == "" {
		h.writeAuthAdminProblem(w, r, problemSessionMissing)
		return
	}
	workspace, err := h.Messages.WorkspaceInfo(r.Context(), principal.WorkspaceID, principal.UserID)
	if err != nil {
		h.writeAuthAdminProblem(w, r, workspaceSettingsProblem(err, "The workspace settings could not be read."))
		return
	}
	data := workspaceSettingsData{
		CSRFToken:       auth.CSRFToken(sessionCookie.Value),
		Notice:          strings.TrimSpace(r.URL.Query().Get("notice")),
		Name:            workspace.Name,
		Description:     workspace.Description,
		IconURL:         workspace.IconURL,
		Discoverability: string(workspace.Discoverability),
		CanWrite:        principal.HasScope(auth.ScopeAdminUsersWrite),
	}
	if policy, policyErr := h.Messages.WorkspaceRetention(r.Context(), principal.WorkspaceID, principal.UserID); policyErr == nil {
		data.MessageRetentionDays = policy.MessageDays
		data.FileRetentionDays = policy.FileDays
		data.CanvasRetentionDays = policy.CanvasListDays
		data.RetentionSummary = retentionSummary(policy)
	} else {
		// A policy that cannot be read must not render as "keep forever": that
		// would tell an administrator their retention is off when it may be
		// deleting content right now.
		data.RetentionSummary = "The retention policy could not be read, so what is shown above may not be what is being applied."
	}
	if swept, sweptErr := h.Messages.LastRetentionSweep(r.Context(), principal.WorkspaceID, principal.UserID); sweptErr == nil && !swept.IsZero() {
		data.RetentionSweptAt = formatTime(swept)
		data.RetentionSweptMachine = swept.UTC().Format(time.RFC3339Nano)
	}
	for _, option := range workspaceDiscoverabilityChoices {
		option.Selected = option.Value == workspace.Discoverability
		data.Options = append(data.Options, option)
	}
	defaults := make(map[domain.ConversationID]struct{}, len(workspace.DefaultChannelIDs))
	for _, channelID := range workspace.DefaultChannelIDs {
		defaults[channelID] = struct{}{}
	}
	if options, optionsErr := h.visibleChannelOptions(r.Context(), principal); optionsErr == nil {
		for _, option := range options {
			_, selected := defaults[domain.ConversationID(option.ID)]
			data.Channels = append(data.Channels, workspaceDefaultChannelOption{ID: option.ID, Name: option.Name, Selected: selected})
		}
	}
	if policy, policyErr := h.Messages.WorkspacePolicy(r.Context(), principal.WorkspaceID, principal.UserID); policyErr == nil {
		data.BroadcastWarning = !policy.BroadcastWarningOff
		for _, option := range privateChannelCreatorChoices {
			option.Selected = option.Value == policy.PrivateChannelCreators
			data.PrivateChannelCreators = append(data.PrivateChannelCreators, option)
		}
	} else {
		data.PolicyError = "The workspace permissions could not be read, so they are not shown. Reload the page to try again."
	}
	data.FieldTypeOptions = profileFieldTypeChoices
	if definitions, fieldsErr := h.Messages.WorkspaceProfileFields(r.Context(), principal.WorkspaceID, principal.UserID); fieldsErr == nil {
		for _, definition := range definitions {
			data.ProfileFields = append(data.ProfileFields, profileFieldView{
				ID: string(definition.ID), Label: definition.Label, Hint: definition.Hint, Type: string(definition.Type),
				Options: strings.Join(definition.PossibleValues, ", "), Hidden: definition.IsHidden,
			})
		}
	}
	if connections, connectErr := h.Messages.ExternalTeams(r.Context(), principal.WorkspaceID, principal.UserID, domain.ExternalTeamFilter{}, domain.PageRequest{Limit: searchFilterOptionLimit}); connectErr == nil {
		for _, team := range connections.Teams {
			name := strings.TrimSpace(team.Name)
			if name == "" {
				// An organization whose name this deployment does not hold is
				// still one that can read the shared channels, so it is listed
				// by the identifier rather than left out.
				name = string(team.ID)
			}
			data.ExternalTeams = append(data.ExternalTeams, workspaceConnectionView{ID: string(team.ID), Name: name, Channels: team.Channels})
		}
	}
	h.writeHTMLWithPolicy(w, workspaceSettingsTemplate, data, http.StatusOK, "the workspace settings could not be rendered", authAdminContentSecurityPolicy)
}

// retentionSummary says in words what the two numbers mean together, because
// "90" and "0" in adjacent boxes do not tell an administrator that their files
// outlive their messages.
func retentionSummary(policy domain.RetentionPolicy) string {
	documents := " Canvases and lists are kept forever."
	if policy.CanvasListDays > 0 {
		documents = " Canvases and lists are deleted permanently once they go unedited past their limit."
	}
	return messageFileRetentionSummary(policy) + documents
}

func messageFileRetentionSummary(policy domain.RetentionPolicy) string {
	switch {
	case policy.MessageDays == 0 && policy.FileDays == 0:
		return "Nothing is deleted by policy. Messages and files are kept until someone removes them."
	case policy.MessageDays == 0:
		return "Messages are kept forever. Files are deleted permanently once they pass their limit."
	case policy.FileDays == 0:
		return "Messages are deleted permanently once they pass their limit. Files are kept forever."
	default:
		return "Messages and files are both deleted permanently once they pass their limits."
	}
}

func (h Handler) workspaceRetentionSet(w http.ResponseWriter, r *http.Request) {
	principal, fields, ok := h.workspaceSettingsMutation(w, r, "")
	if !ok {
		return
	}
	messageDays, messageErr := strconv.Atoi(strings.TrimSpace(fields["message_days"]))
	fileDays, fileErr := strconv.Atoi(strings.TrimSpace(fields["file_days"]))
	if messageErr != nil || fileErr != nil {
		h.writeAuthAdminProblem(w, r, authAdminProblem{Status: http.StatusBadRequest, Code: "invalid_duration", Title: "Request rejected", Message: "A retention limit is a number of days, or 0 to keep everything."})
		return
	}
	policy := domain.RetentionPolicy{MessageDays: messageDays, FileDays: fileDays}
	// A form without the canvas and list field (a page opened before it
	// existed) keeps the stored duration rather than turning it off.
	if raw, present := fields["canvas_list_days"]; present {
		days, err := strconv.Atoi(strings.TrimSpace(raw))
		if err != nil {
			h.writeAuthAdminProblem(w, r, authAdminProblem{Status: http.StatusBadRequest, Code: "invalid_duration", Title: "Request rejected", Message: "A retention limit is a number of days, or 0 to keep everything."})
			return
		}
		policy.CanvasListDays = days
	} else if current, err := h.Messages.WorkspaceRetention(r.Context(), principal.WorkspaceID, principal.UserID); err == nil {
		policy.CanvasListDays = current.CanvasListDays
	} else {
		h.writeAuthAdminProblem(w, r, workspaceSettingsProblem(err, "The retention policy was not changed."))
		return
	}
	if _, err := h.Messages.SetWorkspaceRetention(r.Context(), principal.WorkspaceID, principal.UserID, policy); err != nil {
		if errors.Is(err, domain.ErrInvalidRetentionDuration) {
			h.writeAuthAdminProblem(w, r, authAdminProblem{Status: http.StatusBadRequest, Code: "invalid_duration", Title: "Request rejected", Message: "A retention limit must be between 0 and 36499 days."})
			return
		}
		h.writeAuthAdminProblem(w, r, workspaceSettingsProblem(err, "The retention policy was not changed."))
		return
	}
	h.redirectSettings(w, r, "Retention saved")
}

// workspacePermissionsSet replaces the workspace's permissions. The form
// carries the whole policy, so an unchecked box is the warning turned off.
func (h Handler) workspacePermissionsSet(w http.ResponseWriter, r *http.Request) {
	principal, fields, ok := h.workspaceSettingsMutation(w, r, "")
	if !ok {
		return
	}
	policy := domain.WorkspacePolicy{
		BroadcastWarningOff:    strings.TrimSpace(fields["broadcast_warning"]) != "on",
		PrivateChannelCreators: domain.PolicyAudience(strings.TrimSpace(fields["private_channel_creators"])),
	}
	if _, err := h.Messages.SetWorkspacePolicy(r.Context(), principal.WorkspaceID, principal.UserID, policy); err != nil {
		if errors.Is(err, domain.ErrInvalidWorkspacePolicy) {
			h.writeAuthAdminProblem(w, r, authAdminProblem{Status: http.StatusBadRequest, Code: "invalid_policy", Title: "Request rejected", Message: "Choose who can create private channels: everyone, workspace admins and owners, or workspace owners only."})
			return
		}
		h.writeAuthAdminProblem(w, r, workspaceSettingsProblem(err, "The permissions were not changed."))
		return
	}
	h.redirectSettings(w, r, "Permissions saved")
}

// workspaceProfileFieldSet defines or replaces a custom profile field. An
// options_list carries its options as a comma-separated list; every other type
// carries none.
func (h Handler) workspaceProfileFieldSet(w http.ResponseWriter, r *http.Request) {
	principal, fields, ok := h.workspaceSettingsMutation(w, r, "")
	if !ok {
		return
	}
	definition := domain.ProfileFieldDefinition{
		ID:       domain.ProfileFieldID(strings.TrimSpace(fields["field_id"])),
		Label:    strings.TrimSpace(fields["label"]),
		Hint:     strings.TrimSpace(fields["hint"]),
		Type:     domain.ProfileFieldType(strings.TrimSpace(fields["type"])),
		IsHidden: strings.TrimSpace(fields["hidden"]) == "true",
	}
	if definition.Type == domain.ProfileFieldOptionsList {
		for _, option := range strings.Split(fields["options"], ",") {
			if trimmed := strings.TrimSpace(option); trimmed != "" {
				definition.PossibleValues = append(definition.PossibleValues, trimmed)
			}
		}
	}
	if _, err := h.Messages.SetWorkspaceProfileField(r.Context(), principal.WorkspaceID, principal.UserID, definition); err != nil {
		if errors.Is(err, domain.ErrInvalidProfileField) {
			h.writeAuthAdminProblem(w, r, authAdminProblem{Status: http.StatusBadRequest, Code: "invalid_profile_field", Title: "Request rejected", Message: "A field needs a label and a type, and an options list needs at least one option."})
			return
		}
		h.writeAuthAdminProblem(w, r, workspaceSettingsProblem(err, "The custom field was not saved."))
		return
	}
	h.redirectSettings(w, r, "Custom field saved")
}

// workspaceProfileFieldDelete removes a custom profile field and every member's
// value for it.
func (h Handler) workspaceProfileFieldDelete(w http.ResponseWriter, r *http.Request) {
	principal, fields, ok := h.workspaceSettingsMutation(w, r, "")
	if !ok {
		return
	}
	id := domain.ProfileFieldID(strings.TrimSpace(fields["field_id"]))
	if err := h.Messages.DeleteWorkspaceProfileField(r.Context(), principal.WorkspaceID, principal.UserID, id); err != nil {
		h.writeAuthAdminProblem(w, r, workspaceSettingsProblem(err, "The custom field was not removed. It may already be gone."))
		return
	}
	h.redirectSettings(w, r, "Custom field removed")
}

// workspaceDisconnectTeam ends a connection with one organization everywhere.
func (h Handler) workspaceDisconnectTeam(w http.ResponseWriter, r *http.Request) {
	principal, fields, ok := h.workspaceSettingsMutation(w, r, "")
	if !ok {
		return
	}
	target := domain.WorkspaceID(strings.TrimSpace(fields["target_team"]))
	if err := h.Messages.DisconnectExternalTeam(r.Context(), principal.WorkspaceID, principal.UserID, target); err != nil {
		h.writeAuthAdminProblem(w, r, workspaceSettingsProblem(err, "The organization was not disconnected. It may already have been."))
		return
	}
	h.redirectSettings(w, r, "Organization disconnected")
}

func (h Handler) workspaceIdentitySet(w http.ResponseWriter, r *http.Request) {
	principal, fields, ok := h.workspaceSettingsMutation(w, r, "")
	if !ok {
		return
	}
	// Each field is a separate durable mutation with its own validation, so a
	// rejected icon must not silently discard an accepted name: the first
	// refusal stops and reports, and what was already applied stays applied.
	if _, err := h.Messages.AdminSetWorkspaceName(r.Context(), principal.WorkspaceID, principal.UserID, strings.TrimSpace(fields["name"])); err != nil {
		h.writeAuthAdminProblem(w, r, workspaceSettingsProblem(err, "The workspace name was not changed."))
		return
	}
	if _, err := h.Messages.AdminSetWorkspaceDescription(r.Context(), principal.WorkspaceID, principal.UserID, strings.TrimSpace(fields["description"])); err != nil {
		h.writeAuthAdminProblem(w, r, workspaceSettingsProblem(err, "The name was saved; the description was not."))
		return
	}
	if _, err := h.Messages.AdminSetWorkspaceIcon(r.Context(), principal.WorkspaceID, principal.UserID, strings.TrimSpace(fields["icon_url"])); err != nil {
		h.writeAuthAdminProblem(w, r, workspaceSettingsProblem(err, "The name and description were saved; the icon was not."))
		return
	}
	h.redirectSettings(w, r, "Workspace identity saved")
}

func (h Handler) workspaceDiscoverabilitySet(w http.ResponseWriter, r *http.Request) {
	principal, fields, ok := h.workspaceSettingsMutation(w, r, "")
	if !ok {
		return
	}
	value := domain.WorkspaceDiscoverability(strings.TrimSpace(fields["discoverability"]))
	if _, err := h.Messages.AdminSetWorkspaceDiscoverability(r.Context(), principal.WorkspaceID, principal.UserID, value); err != nil {
		h.writeAuthAdminProblem(w, r, workspaceSettingsProblem(err, "Who can join was not changed."))
		return
	}
	h.redirectSettings(w, r, "Who can join saved")
}

func (h Handler) workspaceDefaultChannelsSet(w http.ResponseWriter, r *http.Request) {
	principal, fields, ok := h.workspaceSettingsMutation(w, r, "channel_ids")
	if !ok {
		return
	}
	channels := normalizeAdminInviteChannels(fields["channel_ids"])
	if _, err := h.Messages.AdminSetWorkspaceDefaultChannels(r.Context(), principal.WorkspaceID, principal.UserID, channels); err != nil {
		h.writeAuthAdminProblem(w, r, workspaceSettingsProblem(err, "The default channels were not changed."))
		return
	}
	h.redirectSettings(w, r, "Default channels saved")
}

func (h Handler) workspaceSettingsMutation(w http.ResponseWriter, r *http.Request, repeated string) (auth.Principal, map[string]string, bool) {
	principal, ok := h.authAdminAllowed(w, r, auth.ScopeAdminUsersWrite)
	if !ok {
		return auth.Principal{}, nil, false
	}
	if !h.requireCSRF(w, r) {
		return auth.Principal{}, nil, false
	}
	fields, _, err := decodeFormValues(w, r, repeated)
	if err != nil {
		h.writeAuthAdminProblem(w, r, problemInvalidForm)
		return auth.Principal{}, nil, false
	}
	return principal, fields, true
}

func (h Handler) redirectSettings(w http.ResponseWriter, r *http.Request, notice string) {
	if wantsAuthAdminJSON(r) {
		writeAuthAdminJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	authAdminSecurityHeaders(w)
	http.Redirect(w, r, "/app/admin/settings?notice="+url.QueryEscape(notice), http.StatusSeeOther)
}

func workspaceSettingsProblem(err error, message string) authAdminProblem {
	switch {
	case errors.Is(err, domain.ErrNotWorkspaceAdmin):
		return authAdminProblem{Status: http.StatusForbidden, Code: "not_authorized", Title: "Not authorized", Message: "Your workspace role does not change workspace settings. " + message}
	case errors.Is(err, domain.ErrInvalidWorkspace), errors.Is(err, store.ErrInvalidArgument):
		return authAdminProblem{Status: http.StatusBadRequest, Code: "invalid_workspace", Title: "Request rejected", Message: "That value is not one this workspace accepts. " + message}
	case errors.Is(err, store.ErrNotFound):
		return authAdminProblem{Status: http.StatusNotFound, Code: "not_found", Title: "Not found", Message: message}
	default:
		return authAdminProblem{Status: http.StatusServiceUnavailable, Code: "workspace_settings_unavailable", Title: "Temporarily unavailable", Message: message}
	}
}

// analyticsWindows are the windows the dashboard offers. They are a closed set
// so the page cannot be asked for a window the counts would take a table scan
// per day to produce.
var analyticsWindows = []int{7, 30, 90}

func (h Handler) analyticsPage(w http.ResponseWriter, r *http.Request) {
	principal, ok := h.authAdminAllowed(w, r, auth.ScopeAdminUsersRead, auth.ScopeAdminUsersWrite)
	if !ok {
		return
	}
	days := analyticsWindows[0]
	if raw := strings.TrimSpace(r.URL.Query().Get("days")); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || !slicesContainsInt(analyticsWindows, value) {
			h.writeAuthAdminProblem(w, r, authAdminProblem{Status: http.StatusBadRequest, Code: "invalid_window", Title: "Request rejected", Message: "The window must be 7, 30 or 90 days."})
			return
		}
		days = value
	}
	since := time.Now().UTC().Add(-time.Duration(days) * 24 * time.Hour)
	analytics, err := h.Messages.WorkspaceAnalytics(r.Context(), principal.WorkspaceID, principal.UserID, since)
	if err != nil {
		h.writeAuthAdminProblem(w, r, workspaceSettingsProblem(err, "The analytics could not be read."))
		return
	}
	h.writeHTMLWithPolicy(w, analyticsTemplate, analyticsData{
		Since: formatTime(since), Days: days, DayOptions: analyticsWindows,
		Members: analytics.Members, ActiveMembers: analytics.ActiveMembers, Guests: analytics.Guests, Admins: analytics.Admins,
		PublicChannels: analytics.PublicChannels, PrivateChannels: analytics.PrivateChannels, ArchivedChannels: analytics.ArchivedChannels,
		Messages: analytics.Messages, RecentMessages: analytics.RecentMessages,
		Files: analytics.Files, RecentFiles: analytics.RecentFiles, Busiest: analytics.BusiestChannels,
	}, http.StatusOK, "the analytics could not be rendered", authAdminContentSecurityPolicy)
}

func slicesContainsInt(values []int, want int) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
