package service

import (
	"context"
	"errors"
	"github.com/sameoldchat/sameoldchat/internal/domain"
	"github.com/sameoldchat/sameoldchat/internal/store"
	"slices"
)

func (m Messages) checkDeveloper(ctx context.Context, app domain.App, workspace domain.WorkspaceID, actor domain.UserID) error {
	if app.DevelopmentWorkspaceID != workspace {
		return store.ErrNotFound
	}
	if app.OwnerID == actor {
		return nil
	}
	access, err := m.Store.AppAccess(ctx, app.ID)
	if err != nil {
		return err
	}
	if !access.Includes(actor) {
		return store.ErrNotFound
	}
	return nil
}

// ManageAppAccess uses the session actor in the console, a configuration token
// for the CLI, or the calling installation for a connected manager. The owner
// stays on the app record and cannot be removed through the collaborator list.
func (m Messages) ManageAppAccess(ctx context.Context, req domain.AppAccessRequest) (domain.AppAccess, error) {
	var empty domain.AppAccess
	if req.ConfigurationToken != "" {
		p, err := m.appConfigurationPrincipal(ctx, req.ConfigurationToken)
		if err != nil {
			return empty, err
		}
		req.WorkspaceID, req.Actor, req.Manager = p.WorkspaceID, p.UserID, ""
	}
	actor, err := m.activeWorkspaceMembership(ctx, req.WorkspaceID, req.Actor)
	if err != nil {
		return empty, err
	}
	if actor.Guest() {
		return empty, store.ErrNotFound
	}
	app, _, err := m.Store.GetApp(ctx, req.AppID)
	if err != nil {
		return empty, err
	}
	if app.DevelopmentWorkspaceID != req.WorkspaceID {
		return empty, store.ErrNotFound
	}
	a, err := m.Store.AppAccess(ctx, app.ID)
	if err != nil {
		return empty, err
	}
	owner := req.Actor == app.OwnerID
	if req.Manager != "" {
		manager, _, err := m.Store.GetApp(ctx, req.Manager)
		if err != nil {
			return empty, err
		}
		if manager.ID == app.ID || manager.DevelopmentWorkspaceID != req.WorkspaceID {
			return empty, store.ErrNotFound
		}
		if req.Action != "connect" && a.Manager != req.Manager {
			return empty, domain.ErrAppNotManaged
		}
	} else if !owner && (req.Action != "list" || !a.Includes(req.Actor)) {
		return empty, store.ErrNotFound
	}
	switch req.Action {
	case "connect":
		if req.Manager == "" || !owner {
			return empty, store.ErrNotFound
		}
		if a.Manager != "" && a.Manager != req.Manager {
			return empty, domain.ErrOtherManager
		}
		a.Manager = req.Manager
	case "disconnect":
		if req.Manager == "" {
			return empty, store.ErrNotFound
		}
		a.Manager = ""
		a.RestrictedTo = ""
	case "add":
		if req.Target == app.OwnerID || a.Includes(req.Target) {
			return empty, domain.ErrAlreadyCollaborator
		}
		membership, err := m.activeWorkspaceMembership(ctx, req.WorkspaceID, req.Target)
		if errors.Is(err, store.ErrNotFound) || err == nil && membership.Guest() {
			return empty, domain.ErrUserNotFound
		}
		if err != nil {
			return empty, err
		}
		user, err := m.Store.GetUser(ctx, req.Target)
		if err != nil {
			return empty, err
		}
		if user.IsBot() {
			return empty, domain.ErrUserNotFound
		}
		a.Collaborators = append(a.Collaborators, req.Target)
		slices.Sort(a.Collaborators)
	case "remove":
		if req.Target == app.OwnerID {
			return empty, domain.ErrCannotAbandonApp
		}
		i := slices.Index(a.Collaborators, req.Target)
		if i < 0 {
			return empty, domain.ErrNotCollaborator
		}
		a.Collaborators = slices.Delete(a.Collaborators, i, i+1)
	case "list":
	default:
		return empty, store.InvalidArgument("unknown app access action")
	}
	if req.Action != "list" {
		if err := m.Store.SaveAppAccess(ctx, app.ID, a); err != nil {
			return empty, err
		}
		a.Version++
	}
	a.RestrictedTo = ""
	a.Collaborators = append([]domain.UserID{app.OwnerID}, a.Collaborators...)
	return a, nil
}
