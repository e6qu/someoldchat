package slack

import (
	"errors"
	"github.com/sameoldchat/sameoldchat/internal/appmanifest"
	"github.com/sameoldchat/sameoldchat/internal/auth"
	"github.com/sameoldchat/sameoldchat/internal/domain"
	"net/http"
	"slices"
	"strings"
)

func (h Handler) addAppCollaborator(w http.ResponseWriter, r *http.Request) {
	h.appAccess(w, r, auth.ScopeAppConfigurationsWrite, "add")
}
func (h Handler) removeAppCollaborator(w http.ResponseWriter, r *http.Request) {
	h.appAccess(w, r, auth.ScopeAppConfigurationsWrite, "remove")
}
func (h Handler) listAppCollaborators(w http.ResponseWriter, r *http.Request) {
	h.appAccess(w, r, auth.ScopeAppConfigurationsRead, "list")
}
func (h Handler) connectManager(w http.ResponseWriter, r *http.Request) {
	h.appAccess(w, r, auth.ScopeAppConfigurationsWrite, "connect")
}
func (h Handler) disconnectManager(w http.ResponseWriter, r *http.Request) {
	h.appAccess(w, r, auth.ScopeAppConfigurationsWrite, "disconnect")
}

func (h Handler) appAccess(w http.ResponseWriter, r *http.Request, scope auth.Scope, action string) {
	f, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	req := domain.AppAccessRequest{AppID: domain.AppID(strings.TrimSpace(f["app_id"])), Target: domain.UserID(strings.TrimSpace(f["user_id"])), Action: action}
	token, reason := appConfigurationToken(r, f)
	if reason != "" {
		writeError(w, reason)
		return
	}
	p, err := h.authenticate(r, scope)
	if err != nil {
		if action == "connect" || action == "disconnect" || !strings.HasPrefix(token, "xoxe.xoxp-") || !errors.Is(err, auth.ErrInvalidToken) {
			writeAuthError(w, err)
			return
		}
		req.ConfigurationToken = token
	} else {
		if p.AppID == "" || isBotPrincipal(p) && action != "disconnect" {
			writeError(w, "not_allowed_token_type")
			return
		}
		req.Actor, req.WorkspaceID, req.Manager = p.UserID, p.WorkspaceID, p.AppID
	}
	if req.AppID == "" || ((action == "add" || action == "remove") && req.Target == "") {
		writeError(w, "missing_argument")
		return
	}
	access, err := h.Messages.ManageAppAccess(r.Context(), req)
	if err != nil {
		if errors.Is(err, domain.ErrAppNotManaged) {
			writeError(w, "app_not_managed")
			return
		}
		switch {
		case errors.Is(err, domain.ErrOtherManager):
			writeError(w, "app_managed_by_other_manager_app")
			return
		case errors.Is(err, domain.ErrCannotAbandonApp):
			writeError(w, "cannot_abandon_app")
			return
		case errors.Is(err, domain.ErrAlreadyCollaborator):
			writeError(w, "user_already_collaborator")
			return
		case errors.Is(err, domain.ErrNotCollaborator):
			writeError(w, "user_not_collaborator")
			return
		}
		if errors.Is(err, domain.ErrUserNotFound) {
			writeError(w, "user_not_found")
			return
		}
		writeError(w, appManifestServiceError(err))
		return
	}
	out := map[string]any{"ok": true}
	if action == "remove" {
		out["warnings"] = []string{"Remember to rotate any secrets including app-level tokens that the removed app collaborator may have had access to"}
	}
	if action == "list" {
		page, err := decodeListRequestFields(f, "invalid_cursor")
		if err != nil {
			writeDecodeError(w, err)
			return
		}
		ids := access.Collaborators
		if page.Cursor != "" {
			id, err := domain.DecodeListCursor(page.Cursor)
			i := slices.Index(ids, domain.UserID(id))
			if err != nil || i < 0 {
				writeError(w, "invalid_cursor")
				return
			}
			ids = ids[i+1:]
		}
		var next domain.Cursor
		if len(ids) > page.Limit {
			ids = ids[:page.Limit]
			next, err = domain.NewListCursor(string(ids[len(ids)-1]))
			if err != nil {
				writeError(w, "invalid_cursor")
				return
			}
		}
		values := make([]map[string]any, 0, len(ids))
		for _, id := range ids {
			values = append(values, map[string]any{"user_id": id})
		}
		out["collaborators"] = values
		out["response_metadata"] = map[string]any{"next_cursor": next}
	}
	writeJSON(w, http.StatusOK, out)
}

// The workspace profile allows an owner to grant bot scopes through their
// manager. Use the same version check and approval path as the install page.
func (h Handler) managedInstall(w http.ResponseWriter, r *http.Request) {
	p, err := h.authenticate(r, auth.ScopeManagedAppsInstall)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	if p.AppID == "" || isBotPrincipal(p) {
		writeError(w, "not_allowed_token_type")
		return
	}
	f, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	id := domain.AppID(strings.TrimSpace(f["app_id"]))
	if id == "" {
		writeError(w, "missing_argument")
		return
	}
	if f["team_ids"] != "" || f["team_id"] != "" && domain.WorkspaceID(f["team_id"]) != p.WorkspaceID {
		writeError(w, "team_access_not_granted")
		return
	}
	app, manifest, err := h.Messages.GetDeveloperApp(r.Context(), p.WorkspaceID, p.UserID, id)
	if err != nil {
		writeError(w, mapServiceError(err, "app_not_found"))
		return
	}
	if app.OwnerID != p.UserID {
		writeError(w, "app_not_found")
		return
	}
	parsed, problems := appmanifest.Parse(manifest)
	if len(problems) != 0 || len(parsed.BotScopes) == 0 || len(parsed.UserScopes) > 0 {
		writeError(w, "user_scopes_not_permitted")
		return
	}
	_, err = h.Messages.ManageAppAccess(r.Context(), domain.AppAccessRequest{WorkspaceID: p.WorkspaceID, Actor: p.UserID, AppID: id, Manager: p.AppID, Action: "list"})
	if err != nil {
		writeAppAccessError(w, err, "invalid_arguments")
		return
	}
	token, err := h.Messages.InstallDeveloperApp(r.Context(), p.WorkspaceID, p.UserID, id, app.ManifestVersion, "")
	if err != nil {
		writeError(w, mapServiceError(err, "app_not_found"))
		return
	}
	out := map[string]any{"bot_access_token": token.AccessToken}
	if token.RefreshToken != "" {
		out["bot_refresh_token"] = token.RefreshToken
		out["bot_token_expires_at"] = token.ExpiresAt.Unix()
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "app_id": id, "team_id": p.WorkspaceID, "api_access_tokens": out})
}
