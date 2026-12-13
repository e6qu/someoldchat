package web

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/sameoldchat/sameoldchat/internal/auth"
	"github.com/sameoldchat/sameoldchat/internal/domain"
	"github.com/sameoldchat/sameoldchat/internal/store"
)

// Match the profile panel: even a search result must not reveal a hidden email.
func directoryEmail(principal auth.Principal, user domain.User) string {
	if principal.HasScope(auth.ScopeUsersReadEmail) {
		return user.Email
	}
	return ""
}

type channelApp struct {
	domain.InstalledApp
	Joined bool
}

func membershipReturn(channel domain.ConversationID, fields map[string]string) string {
	if fields["return"] == detailsTabIntegrations {
		return conversationDetailsURL(channel, detailsTabIntegrations)
	}
	return conversationDetailsURL(channel, detailsTabMembers)
}

// The same checkbox convention is used by channel creation, invitations,
// the DM review and user groups. Only the displayed selection is submitted.
func chosenPeople(fields map[string]string) []domain.UserID {
	var selected []domain.UserID
	for field, value := range fields {
		if id, ok := strings.CutPrefix(field, "user_"); ok && id != "" && value == "1" {
			selected = append(selected, domain.UserID(id))
		}
	}
	slices.Sort(selected)
	return selected
}

type inviteGroup struct {
	Name, Handle, IDs string
	Count             int
}

// Group selection is a shortcut for ticking eligible checkboxes. A later
// change to the group must not silently invite additional people.
func (h Handler) channelInviteGroups(ctx context.Context, p auth.Principal, invitees []memberView) ([]inviteGroup, string) {
	eligible := make(map[string]bool, len(invitees))
	for _, person := range invitees {
		eligible[person.ID] = true
	}
	groups, notice := h.directoryGroups(ctx, p, false)
	var options []inviteGroup
	for _, group := range groups {
		var ids []string
		for _, id := range group.Users {
			if eligible[string(id)] {
				ids = append(ids, string(id))
			}
		}
		if len(ids) > 0 {
			options = append(options, inviteGroup{group.Name, group.Handle, strings.Join(ids, " "), len(ids)})
		}
	}
	return options, notice
}

type groupPage struct {
	Shell                            shellView
	Groups                           []domain.UserGroup
	Selected                         *domain.UserGroup
	Members, Candidates              []memberView
	CanManage, Truncated             bool
	Error, Name, Handle, Description string
	Editing                          domain.UserGroupID
}

var groupTemplate = mustPage(`{{define "title"}}User groups · SameOldChat{{end}}
{{define "styles"}}` + shellStyle + shellPageStyle + viewStyle + peoplePickerStyle + `<style>
.groups-page{width:min(820px,calc(100% - 32px));overflow-wrap:anywhere}
.groups-page .v-head{flex-wrap:wrap;gap:12px}
.groups-page h1{margin:0 auto 0 0;font-size:24px}
.group-list{display:flex;flex-wrap:wrap;gap:6px;margin-block:16px}
.group-list a[aria-current]{background:var(--hover);box-shadow:inset 0 0 0 1px var(--action)}
.group-card{border:1px solid var(--line);border-radius:10px;padding:16px;margin-block:12px}
.group-card h2{margin:0;font-size:18px}
.group-card .invite-actions{padding:8px 0;border-bottom:1px solid var(--line)}
.group-card summary{min-height:32px;padding:5px 0;cursor:pointer;font-weight:700}
.groups-page .group-form button{justify-self:start}
.groups-page .group-form>label{display:grid;gap:4px}
</style>{{end}}
{{define "content"}}{{template "shell-open" .Shell}}
<main class="v-page groups-page">
 <div class="v-head"><h1>User groups</h1><a class="v-btn" href="/app/members">People</a></div>
 <p>Mention a group by its handle or select it when adding people to a channel.</p>
 {{if .Error}}<p role="alert">{{.Error}}</p>{{end}}
 {{if .CanManage}}<details class="group-card" {{if and .Error (not .Editing)}}open{{end}}><summary>Create user group</summary>
 <form class="group-form" method="post" action="/app/user-groups">
 <input type="hidden" name="_csrf" value="{{.Shell.CSRFToken}}"><input type="hidden" name="action" value="create">
 <label>Name<input name="name" required maxlength="255" value="{{.Name}}" placeholder="Design team"></label>
 <label>Handle<input name="handle" required maxlength="255" value="{{.Handle}}" placeholder="designers"></label>
 <label>Purpose (optional)<input name="description" maxlength="2000" value="{{.Description}}"></label>
 <button type="submit" class="v-btn primary">Create group</button>
 </form></details>{{else}}<p>Workspace owners and admins with group permissions can edit membership.</p>{{end}}
 <nav class="group-list" aria-label="User groups">{{range .Groups}}<a class="v-btn" href="/app/user-groups?id={{.ID}}" {{if and $.Selected (eq $.Selected.ID .ID)}}aria-current="page"{{end}}>@{{.Handle}} · {{len .Users}}{{if not .Enabled}} · Deactivated{{end}}</a>{{else}}<p>No active user groups yet.</p>{{end}}</nav>
 {{with .Selected}}
 <section class="group-card">
 <h2>{{.Name}} · @{{.Handle}}</h2><p>{{.Description}}</p>
 {{if $.CanManage}}
 {{if .Enabled}}<details {{if $.Editing}}open{{end}}><summary>Edit group</summary>
 <form class="group-form" method="post" action="/app/user-groups?id={{.ID}}">
 <input type="hidden" name="_csrf" value="{{$.Shell.CSRFToken}}">
 <label>Group name<input name="name" required maxlength="255" value="{{if $.Editing}}{{$.Name}}{{else}}{{.Name}}{{end}}"></label>
 <label>Group handle<input name="handle" required maxlength="255" value="{{if $.Editing}}{{$.Handle}}{{else}}{{.Handle}}{{end}}"></label>
 <label>Group purpose<input name="description" maxlength="2000" value="{{if $.Editing}}{{$.Description}}{{else}}{{.Description}}{{end}}"></label>
 <button class="v-btn primary" type="submit" name="action" value="edit">Save changes</button>
 </form></details>{{end}}
 <details><summary>{{if .Enabled}}Deactivate{{else}}Reactivate{{end}} user group</summary>
 <p>{{if .Enabled}}This hides the group from new mentions and invitations. Existing channel memberships stay in place.{{else}}This restores mentions and invitations for the current roster.{{end}}</p>
 <form method="post" action="/app/user-groups">
 <input type="hidden" name="_csrf" value="{{$.Shell.CSRFToken}}"><input type="hidden" name="id" value="{{.ID}}">
 {{if .Enabled}}<button class="v-btn" name="action" value="disable">Deactivate group</button>{{else}}<button class="v-btn" name="action" value="enable">Reactivate group</button>{{end}}
 </form></details>
 {{end}}
 {{if $.CanManage}}<p>Membership can grant access to restricted channels. Check the names before saving.</p>{{end}}
 <h3>Members ({{len .Users}})</h3>
 {{range $.Members}}<div class="invite-actions"><span>{{.Name}}</span>
 {{if and $.CanManage $.Selected.Enabled}}<form method="post" action="/app/user-groups">
 <input type="hidden" name="_csrf" value="{{$.Shell.CSRFToken}}"><input type="hidden" name="id" value="{{$.Selected.ID}}">
 <input type="hidden" name="user_{{.ID}}" value="1"><button class="v-btn" name="action" value="remove" aria-label="Remove {{.Name}} from group">Remove</button>
 </form>{{end}}</div>{{else}}<p>No members yet.</p>{{end}}
 {{if $.Truncated}}<p role="status">Only part of the workspace directory is available here.</p>{{end}}
 {{if and $.CanManage .Enabled $.Candidates}}
 <form class="group-form" method="post" action="/app/user-groups">
 <input type="hidden" name="_csrf" value="{{$.Shell.CSRFToken}}"><input type="hidden" name="id" value="{{.ID}}">
 <label>Find people<input type="search" data-member-filter aria-controls="group-options" data-empty="group-empty" autocomplete="off"></label>
 <div class="people-options" id="group-options">
 {{range $.Candidates}}<label data-member-name="{{.Name}}"><input type="checkbox" name="user_{{.ID}}" value="1">{{.Name}}</label>{{end}}</div>
 <p id="group-empty" role="status"></p><button class="v-btn primary" type="submit" name="action" value="add">Add people</button>
 </form>{{end}}</section>{{end}}
</main>{{template "shell-close" .Shell}}{{end}}{{define "scripts"}}` + shellScript + searchSuggestionsScript + `{{end}}`)

func (h Handler) userGroups(w http.ResponseWriter, r *http.Request) {
	p, err := h.authenticate(r, auth.ScopeUserGroupsRead)
	if err != nil {
		h.writeAuthError(w, r, err)
		return
	}
	h.renderGroups(w, r, p, groupPage{}, http.StatusOK)
}

func (h Handler) renderGroups(w http.ResponseWriter, r *http.Request, p auth.Principal, data groupPage, status int) {
	ctx := r.Context()
	data.Shell = h.newShell(r, p, shellRequest{Destination: destinationMore})
	if p.HasScope(auth.ScopeUserGroupsWrite) && p.HasScope(auth.ScopeUsersRead) {
		member, err := h.Messages.WorkspaceMembership(ctx, p.WorkspaceID, p.UserID, p.UserID)
		if err != nil {
			h.writePageError(w, http.StatusServiceUnavailable, "Group permissions unavailable", "Reload to try again.")
			return
		}
		data.CanManage = member.Active && (member.Role == domain.WorkspaceRoleAdmin || member.Role == domain.WorkspaceRoleOwner)
	}
	groups, notice := h.directoryGroups(ctx, p, data.CanManage)
	if notice != "" {
		h.writePageError(w, http.StatusServiceUnavailable, "User groups unavailable", notice)
		return
	}
	data.Groups = groups
	id := r.URL.Query().Get("id")
	for i := range groups {
		if id == "" || string(groups[i].ID) == id {
			data.Selected = &groups[i]
			break
		}
	}
	if id != "" && data.Selected == nil {
		h.writePageError(w, http.StatusNotFound, "User group unavailable", "Return to User groups to find an active group.")
		return
	}
	if data.Selected != nil {
		if !p.HasScope(auth.ScopeUsersRead) {
			h.writeAuthError(w, r, auth.ErrMissingScope)
			return
		}
		names := map[domain.UserID]memberView{}
		joined := map[domain.UserID]bool{}
		for _, id := range data.Selected.Users {
			joined[id] = true
		}
		cursor := domain.Cursor("")
		seen := map[domain.Cursor]bool{}
		for {
			directory, err := h.Messages.Users(ctx, p.WorkspaceID, p.UserID, domain.PageRequest{Limit: memberWindow, Cursor: cursor})
			if err != nil || seen[cursor] {
				h.writePageError(w, http.StatusServiceUnavailable, "People unavailable", "Reload to try again.")
				return
			}
			seen[cursor] = true
			for _, person := range directory.Users {
				if person.Deleted || person.IsSlackbot() || person.IsBot() {
					continue
				}
				view := memberView{ID: string(person.ID), Name: displayName(person)}
				names[person.ID] = view
				if !joined[person.ID] && !person.Restricted && !person.UltraRestricted {
					data.Candidates = append(data.Candidates, view)
				}
			}
			if !directory.HasMore {
				break
			}
			if len(seen) >= 10 || directory.NextCursor == "" {
				data.Truncated = true
				break
			}
			cursor = directory.NextCursor
		}
		for _, id := range data.Selected.Users {
			view, ok := names[id]
			if !ok {
				view = memberView{ID: string(id), Name: "Unavailable member · " + string(id)}
			}
			data.Members = append(data.Members, view)
		}
	}
	h.writeHTML(w, groupTemplate, data, status, "user groups unavailable")
}

func (h Handler) changeUserGroup(w http.ResponseWriter, r *http.Request) {
	p, err := h.authenticate(r, auth.ScopeUserGroupsWrite)
	if err != nil {
		h.writeAuthError(w, r, err)
		return
	}
	fields, ok := h.decodeMutation(w, r, "Reload User groups and try again.")
	if !ok {
		return
	}
	if !p.HasScope(auth.ScopeUsersRead) || !p.HasScope(auth.ScopeUserGroupsRead) {
		h.writeAuthError(w, r, auth.ErrMissingScope)
		return
	}
	id := domain.UserGroupID(fields["id"])
	selected := chosenPeople(fields)
	ctx := r.Context()
	switch fields["action"] {
	case "enable", "disable":
		_, err = h.Messages.SetUserGroupEnabled(ctx, p.WorkspaceID, p.UserID, id, fields["action"] == "enable")
	case "create", "edit":
		var group domain.UserGroup
		name, handle, purpose := fields["name"], fields["handle"], fields["description"]
		if fields["action"] == "edit" {
			group, err = h.Messages.AdminUpdateUserGroup(ctx, p.WorkspaceID, p.UserID, id, domain.UserGroupPatch{Name: &name, Handle: &handle, Description: &purpose})
		} else {
			id = ""
			group, err = h.Messages.CreateUserGroup(ctx, p.WorkspaceID, p.UserID, name, handle, purpose, nil)
		}
		if errors.Is(err, domain.ErrUserGroupNeedsHandle) || errors.Is(err, domain.ErrUserGroupNameTaken) || errors.Is(err, domain.ErrUserGroupHandleTaken) || errors.Is(err, domain.ErrInvalidUserGroup) || errors.Is(err, store.ErrAlreadyExists) {
			h.renderGroups(w, r, p, groupPage{Editing: id, Name: name, Handle: handle, Description: purpose, Error: "Choose a unique name and handle. Use letters, numbers, periods, underscores or hyphens for the handle."}, http.StatusBadRequest)
			return
		}
		id = group.ID
	case "add", "remove":
		if len(selected) == 0 || id == "" {
			h.writeMutationError(w, r, http.StatusBadRequest, "Choose people first", "Select at least one member. Nothing changed.")
			return
		}
		if fields["action"] == "remove" {
			err = h.Messages.AdminRemoveUserGroupUsers(ctx, p.WorkspaceID, p.UserID, id, selected)
		} else {
			var result domain.UserGroupMembershipResult
			result, err = h.Messages.AdminAddUserGroupUsers(ctx, p.WorkspaceID, p.UserID, id, selected)
			if err == nil && len(result.Invalid) > 0 {
				h.writeMutationError(w, r, http.StatusConflict, "Some people could not be added", "Eligible people were added. Review membership before trying again.")
				return
			}
		}
	default:
		h.writeMutationError(w, r, http.StatusBadRequest, "Unknown group action", "Reload User groups and try again.")
		return
	}
	switch {
	case err == nil:
		h.redirectMutation(w, r, "/app/user-groups?id="+url.QueryEscape(string(id)))
	case errors.Is(err, domain.ErrNotWorkspaceAdmin):
		h.writeMutationError(w, r, http.StatusForbidden, "Group permissions required", "Ask a workspace admin to change this group.")
	case errors.Is(err, store.ErrNotFound), errors.Is(err, domain.ErrInvalidUserGroup), errors.Is(err, domain.ErrInvalidUserGroupUsers), errors.Is(err, domain.ErrUserNotFound):
		h.writeMutationError(w, r, http.StatusConflict, "Group membership changed", "Reload User groups and check that the members are still available.")
	default:
		h.writeMutationError(w, r, http.StatusServiceUnavailable, "Group update unavailable", "Check the current membership before trying again.")
	}
}
