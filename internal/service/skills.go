package service

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/sameoldchat/sameoldchat/internal/domain"
	"github.com/sameoldchat/sameoldchat/internal/store"
)

// SkillCatalog keeps metadata and library membership separate from the
// instructions. A shared canvas can lose a grant after a skill was saved.
func (m Messages) SkillCatalog(ctx context.Context, q domain.SkillRequest) ([]domain.Skill, error) {
	actor, err := m.activeWorkspaceMembership(ctx, q.Workspace, q.Actor)
	if err != nil {
		return nil, err
	}
	admin := strings.HasPrefix(q.Action, "admin.")
	if admin && (actor.Role.Rank() < domain.WorkspaceRoleAdmin.Rank() || actor.Guest()) {
		return nil, domain.ErrNotWorkspaceAdmin
	}
	if q.Action == "create" || q.Action == "update" {
		if reason := q.MetadataError(); reason != "" {
			return nil, store.InvalidArgument(reason)
		}
	}
	if q.Action == "list" && (!slices.Contains([]string{"", "library", "owned", "accessible", "editable", "catalog"}, q.Filter) || !domain.ValidSkillCategory(q.Category)) {
		return nil, store.InvalidArgument("unknown skill filter or category")
	}
	all, err := m.Store.ListSkills(ctx, q.Workspace)
	if err != nil {
		return nil, err
	}
	byID := map[string]domain.Skill{}
	fromSet := map[string]bool{}
	for _, v := range all {
		byID[v.ID] = v
		if v.Set && v.Owner == q.Actor && slices.Contains(v.Library, q.Actor) {
			for _, id := range v.Items {
				fromSet[id] = true
			}
		}
	}
	if q.Action == "create" {
		return m.createSkill(ctx, q, byID)
	}
	if q.Action == "list" || q.Action == "admin.list" {
		out := []domain.Skill{}
		for _, v := range all {
			if v.Set != q.Set || q.Category != "" && q.Category != v.Category {
				continue
			}
			if !admin {
				if v.Set && v.Owner != q.Actor {
					continue
				}
				if !v.Set {
					_, err := m.Canvas(ctx, q.Workspace, q.Actor, domain.CanvasID(v.ID))
					if errors.Is(err, store.ErrNotFound) {
						continue
					}
					if err != nil {
						return nil, err
					}
				}
			}
			enabled, err := m.skillEnabled(ctx, q, v, fromSet[v.ID])
			if err != nil {
				return nil, err
			}
			v.Enabled = enabled
			if !admin {
				switch q.Filter {
				case "", "library":
					if !enabled {
						continue
					}
				case "editable", "owned":
					if v.Owner != q.Actor {
						continue
					}
				case "catalog":
					if !v.Official {
						continue
					}
				case "accessible":
				}
			}
			out = append(out, skillView(v, byID, q.Actor))
		}
		slices.SortFunc(out, func(a, b domain.Skill) int { return cmp.Compare(a.ID, b.ID) })
		return out, nil
	}
	v, ok := byID[q.ID]
	if !ok || v.Set != q.Set || v.Set && v.Owner != q.Actor {
		return nil, store.ErrNotFound
	}
	var canvas domain.Canvas
	if !v.Set && !admin {
		canvas, err = m.Canvas(ctx, q.Workspace, q.Actor, domain.CanvasID(v.ID))
		if err != nil {
			return nil, err
		}
	}
	owner := v.Owner == q.Actor
	switch q.Action {
	case "info":
		if !v.Set {
			v.Instructions, err = domain.CanvasDocumentMarkdown(canvas.DocumentContent)
			if err != nil {
				return nil, err
			}
		}
	case "delete":
		if !owner {
			return nil, store.ErrNotFound
		}
		if !v.Set {
			// Deleting the canvas also removes its catalog record and set
			// membership in the same transaction, including direct deletes.
			return nil, m.DeleteCanvas(ctx, q.Workspace, q.Actor, canvas.ID)
		}
		return nil, m.Store.SaveSkill(ctx, q.Workspace, v, true)
	case "library.add", "library.remove":
		v.Library = slices.DeleteFunc(v.Library, func(id domain.UserID) bool { return id == q.Actor })
		if q.Action == "library.add" {
			v.Library = append(v.Library, q.Actor)
		}
	case "update":
		if !owner {
			return nil, store.ErrNotFound
		}
		if slices.Contains(q.Fields, "display_name") {
			v.Name = strings.TrimSpace(q.Name)
		}
		if slices.Contains(q.Fields, "description") {
			v.Description = q.Description
		}
		if slices.Contains(q.Fields, "example_prompt") {
			v.Prompt = q.Prompt
		}
		if slices.Contains(q.Fields, "category") {
			v.Category = q.Category
		}
		if slices.Contains(q.Fields, "instructions") {
			if v.Set || strings.TrimSpace(q.Instructions) == "" {
				return nil, store.InvalidArgument("invalid skill instructions")
			}
			if _, _, err := m.SaveCanvasMarkdown(ctx, q.Workspace, q.Actor, canvas.ID, canvas.Version, q.Instructions); err != nil {
				return nil, err
			}
		}
	case "items.add", "items.remove":
		if !v.Set || len(q.Items) == 0 || len(q.Items) > 20 {
			return nil, store.InvalidArgument("invalid skill set items")
		}
		before := len(v.Items)
		for _, id := range q.Items {
			if q.Action == "items.remove" {
				v.Items = slices.DeleteFunc(v.Items, func(item string) bool { return item == id })
				continue
			}
			if slices.Contains(v.Items, id) {
				continue
			}
			item, exists := byID[id]
			if !exists || item.Set {
				return nil, store.ErrNotFound
			}
			if _, err := m.Canvas(ctx, q.Workspace, q.Actor, domain.CanvasID(id)); err != nil {
				return nil, err
			}
			if len(v.Items) >= domain.SkillSetLimit {
				return nil, store.InvalidArgument("skill set full")
			}
			v.Items = append(v.Items, id)
		}
		if len(v.Items) == before {
			return nil, nil
		}
	case "admin.publish", "admin.unpublish":
		if v.Set {
			return nil, store.ErrNotFound
		}
		v.Official = q.Action == "admin.publish"
		if !v.Official {
			v.AutoEnable = "no_one"
			v.Groups = nil
		}
	case "admin.setAutoEnabled":
		if v.Set || !slices.Contains([]string{"everyone", "no_one", "named_entities"}, q.AutoEnable) || (q.AutoEnable == string(domain.PermissionNamedEntities)) != (len(q.Groups) > 0) || len(q.Groups) > 100 {
			return nil, store.InvalidArgument("invalid auto-enable settings")
		}
		for _, id := range q.Groups {
			group, err := m.Store.GetUserGroup(ctx, q.Workspace, domain.UserGroupID(id))
			if err != nil {
				return nil, err
			}
			if !group.Enabled {
				return nil, store.InvalidArgument("disabled user group")
			}
			for _, member := range group.Users {
				if err := m.requireCanvasAccess(ctx, q.Workspace, member, domain.CanvasID(v.ID), domain.AccessRead); err != nil {
					return nil, err
				}
			}
		}
		v.AutoEnable = q.AutoEnable
		v.Groups = q.Groups
	default:
		return nil, store.InvalidArgument("unknown skill action")
	}
	if q.Action != "info" {
		v.Updated = time.Now().Unix()
		if err := m.Store.SaveSkill(ctx, q.Workspace, v, false); err != nil {
			return nil, err
		}
	}
	v.Enabled, err = m.skillEnabled(ctx, q, v, fromSet[v.ID])
	if err != nil {
		return nil, err
	}
	return []domain.Skill{skillView(v, byID, q.Actor)}, nil
}

func skillView(v domain.Skill, all map[string]domain.Skill, actor domain.UserID) domain.Skill {
	v.InheritedOnly = v.Enabled && !slices.Contains(v.Library, actor)
	v.Library = nil
	v.Version = 0
	v.Items = slices.DeleteFunc(v.Items, func(id string) bool { _, exists := all[id]; return !exists })
	return v
}

func (m Messages) skillEnabled(ctx context.Context, q domain.SkillRequest, v domain.Skill, fromSet bool) (bool, error) {
	if fromSet || v.AutoEnable == "everyone" || slices.Contains(v.Library, q.Actor) {
		return true, nil
	}
	for _, id := range v.Groups {
		group, err := m.Store.GetUserGroup(ctx, q.Workspace, domain.UserGroupID(id))
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return false, err
		}
		if group.Enabled && slices.Contains(group.Users, q.Actor) {
			return true, nil
		}
	}
	return false, nil
}

func (m Messages) createSkill(ctx context.Context, q domain.SkillRequest, existing map[string]domain.Skill) ([]domain.Skill, error) {
	now := time.Now().Unix()
	v := domain.Skill{ID: q.ID, Owner: q.Actor, Set: q.Set, Name: strings.TrimSpace(q.Name), Description: q.Description, Category: q.Category, Prompt: q.Prompt, Created: now, Updated: now, AutoEnable: "no_one", Library: []domain.UserID{q.Actor}}
	switch {
	case q.Set:
		id, err := domain.NewCanvasID()
		if err != nil {
			return nil, err
		}
		v.ID = string(id)
	case (q.ID == "") == (strings.TrimSpace(q.Instructions) == ""):
		return nil, store.InvalidArgument("supply a canvas or instructions")
	case q.ID != "":
		c, err := m.Canvas(ctx, q.Workspace, q.Actor, domain.CanvasID(q.ID))
		if err != nil {
			return nil, err
		}
		if c.OwnerID != q.Actor {
			return nil, store.ErrNotFound
		}
		if _, exists := existing[v.ID]; exists {
			return nil, store.ErrConflict
		}
	default:
		content, err := json.Marshal(map[string]string{"type": "markdown", "markdown": q.Instructions})
		if err != nil {
			return nil, err
		}
		c, err := m.CreateCanvas(ctx, q.Workspace, q.Actor, v.Name, string(content), "")
		if err != nil {
			return nil, err
		}
		v.ID = string(c.ID)
	}
	if err := m.Store.SaveSkill(ctx, q.Workspace, v, false); err != nil {
		if !q.Set && q.ID == "" {
			err = errors.Join(err, m.DeleteCanvas(ctx, q.Workspace, q.Actor, domain.CanvasID(v.ID)))
		}
		return nil, err
	}
	v.Enabled = true
	return []domain.Skill{skillView(v, existing, q.Actor)}, nil
}
