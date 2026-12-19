package slack

import (
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/sameoldchat/sameoldchat/internal/auth"
	"github.com/sameoldchat/sameoldchat/internal/domain"
	"github.com/sameoldchat/sameoldchat/internal/store"
)

func (h Handler) adminSlackbotSkillsList(w http.ResponseWriter, r *http.Request) {
	h.skillRequest(w, r, auth.ScopeAdminSkillsRead, "admin.list", false)
}
func (h Handler) adminSlackbotSkillsPublish(w http.ResponseWriter, r *http.Request) {
	h.skillRequest(w, r, auth.ScopeAdminSkillsWrite, "admin.publish", false)
}
func (h Handler) adminSlackbotSkillsSetAutoEnabled(w http.ResponseWriter, r *http.Request) {
	h.skillRequest(w, r, auth.ScopeAdminSkillsWrite, "admin.setAutoEnabled", false)
}
func (h Handler) adminSlackbotSkillsUnpublish(w http.ResponseWriter, r *http.Request) {
	h.skillRequest(w, r, auth.ScopeAdminSkillsWrite, "admin.unpublish", false)
}
func (h Handler) slackbotSkillsCreate(w http.ResponseWriter, r *http.Request) {
	h.skillRequest(w, r, auth.ScopeSkillsWrite, "create", false)
}
func (h Handler) slackbotSkillsDelete(w http.ResponseWriter, r *http.Request) {
	h.skillRequest(w, r, auth.ScopeSkillsWrite, "delete", false)
}
func (h Handler) slackbotSkillsInfo(w http.ResponseWriter, r *http.Request) {
	h.skillRequest(w, r, auth.ScopeSkillsRead, "info", false)
}
func (h Handler) slackbotSkillsLibraryAdd(w http.ResponseWriter, r *http.Request) {
	h.skillRequest(w, r, auth.ScopeSkillsWrite, "library.add", false)
}
func (h Handler) slackbotSkillsLibraryRemove(w http.ResponseWriter, r *http.Request) {
	h.skillRequest(w, r, auth.ScopeSkillsWrite, "library.remove", false)
}
func (h Handler) slackbotSkillsList(w http.ResponseWriter, r *http.Request) {
	h.skillRequest(w, r, auth.ScopeSkillsRead, "list", false)
}
func (h Handler) slackbotSkillsUpdate(w http.ResponseWriter, r *http.Request) {
	h.skillRequest(w, r, auth.ScopeSkillsWrite, "update", false)
}
func (h Handler) slackbotSkillSetsCreate(w http.ResponseWriter, r *http.Request) {
	h.skillRequest(w, r, auth.ScopeSkillsWrite, "create", true)
}
func (h Handler) slackbotSkillSetsDelete(w http.ResponseWriter, r *http.Request) {
	h.skillRequest(w, r, auth.ScopeSkillsWrite, "delete", true)
}
func (h Handler) slackbotSkillSetsInfo(w http.ResponseWriter, r *http.Request) {
	h.skillRequest(w, r, auth.ScopeSkillsRead, "info", true)
}
func (h Handler) slackbotSkillSetsItemsAdd(w http.ResponseWriter, r *http.Request) {
	h.skillRequest(w, r, auth.ScopeSkillsWrite, "items.add", true)
}
func (h Handler) slackbotSkillSetsItemsRemove(w http.ResponseWriter, r *http.Request) {
	h.skillRequest(w, r, auth.ScopeSkillsWrite, "items.remove", true)
}
func (h Handler) slackbotSkillSetsLibraryAdd(w http.ResponseWriter, r *http.Request) {
	h.skillRequest(w, r, auth.ScopeSkillsWrite, "library.add", true)
}
func (h Handler) slackbotSkillSetsLibraryRemove(w http.ResponseWriter, r *http.Request) {
	h.skillRequest(w, r, auth.ScopeSkillsWrite, "library.remove", true)
}
func (h Handler) slackbotSkillSetsList(w http.ResponseWriter, r *http.Request) {
	h.skillRequest(w, r, auth.ScopeSkillsRead, "list", true)
}
func (h Handler) slackbotSkillSetsUpdate(w http.ResponseWriter, r *http.Request) {
	h.skillRequest(w, r, auth.ScopeSkillsWrite, "update", true)
}

func (h Handler) skillRequest(w http.ResponseWriter, r *http.Request, scope auth.Scope, action string, set bool) {
	p, err := h.authenticate(r, scope)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	f, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	key, missing := "skill", "skill_not_found"
	if set {
		key, missing = "skill_set", "skill_set_not_found"
	}
	q := domain.SkillRequest{Workspace: p.WorkspaceID, Actor: p.UserID, Set: set, Action: action, ID: f[key+"_id"], Name: f["display_name"], Description: f["description"], Category: f["category"], Prompt: f["example_prompt"], Instructions: f["instructions"], Items: parseIDList[string](f["skill_ids"]), AutoEnable: f["permission_type"], Groups: parseIDList[string](f["usergroup_ids"]), Filter: f["filter"]}
	for name := range f {
		q.Fields = append(q.Fields, name)
	}
	if f["custom_category_id"] != "" || f["mcp_servers"] != "" || f["app_id"] != "" {
		writeError(w, "invalid_arguments")
		return
	}
	if action == "create" {
		q.ID = f["canvas_id"]
	}
	if action == "create" || action == "update" {
		if reason := q.MetadataError(); reason != "" {
			writeError(w, reason)
			return
		}
	}
	if action == "list" {
		if q.Filter == "" {
			q.Filter = "library"
		}
		valid := q.Filter == "library" || q.Filter == "owned"
		if set {
			valid = valid || q.Filter == "accessible" || q.Filter == "editable"
		} else {
			valid = valid || q.Filter == "catalog"
		}
		if !valid {
			writeError(w, "invalid_filter")
			return
		}
		if !domain.ValidSkillCategory(q.Category) {
			writeError(w, "invalid_category")
			return
		}
	}
	if action == "items.add" || action == "items.remove" {
		h.changeSkillSetItems(w, r, q)
		return
	}
	if action == "admin.publish" || action == "admin.unpublish" {
		if len(q.Items) < 1 || len(q.Items) > 50 {
			writeError(w, "invalid_arguments")
			return
		}
		failed := []map[string]any{}
		for _, id := range q.Items {
			q.ID = id
			if _, err := h.Messages.SkillCatalog(r.Context(), q); err != nil {
				if errors.Is(err, domain.ErrNotWorkspaceAdmin) {
					writeError(w, "no_permission")
					return
				}
				failed = append(failed, map[string]any{"skill_id": id, "error": mapServiceError(err, missing)})
			}
		}
		if len(failed) > 0 {
			writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": "failed_for_some_skills", "failed_skills": failed})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	values, err := h.Messages.SkillCatalog(r.Context(), q)
	if err != nil {
		if action == "create" && !set && q.ID != "" && errors.Is(err, store.ErrNotFound) {
			// Only disclose that another member owns a canvas if this caller
			// can read it. The catalog itself masks both denials as not found.
			canvas, readErr := h.Messages.Canvas(r.Context(), q.Workspace, q.Actor, domain.CanvasID(q.ID))
			if readErr != nil {
				writeError(w, mapServiceError(readErr, "canvas_not_found"))
				return
			}
			if canvas.OwnerID != q.Actor {
				writeError(w, "not_canvas_owner")
				return
			}
			writeError(w, "canvas_not_found")
			return
		}
		if errors.Is(err, store.ErrConflict) && action == "create" {
			writeError(w, "already_a_skill")
			return
		}
		if errors.Is(err, store.ErrInvalidArgument) {
			writeError(w, "invalid_arguments")
			return
		}
		writeError(w, mapServiceError(err, missing))
		return
	}
	out := map[string]any{"ok": true}
	project := func(v domain.Skill) map[string]any {
		result := map[string]any{"id": v.ID, "display_name": v.Name, "description": v.Description, "creator_id": v.Owner, "date_created": v.Created, "date_updated": v.Updated, "is_in_library": v.Enabled}
		if v.Set {
			result["access"] = "owner"
			result["permalink"] = h.origin(r) + "/app/skills?filter=sets#" + v.ID
			result["skill_count"] = len(v.Items)
		} else {
			result["type"] = "canvas"
			result["name"] = nil
			result["access"] = "read"
			if p.UserID == v.Owner {
				result["access"] = "owner"
			}
			result["category"], result["example_prompt"], result["is_official"] = v.Category, v.Prompt, v.Official
			result["instructions"] = nil
			if action == "info" && !set {
				result["instructions"] = v.Instructions
			}
			result["permalink"] = h.origin(r) + "/app/canvases/" + v.ID
			if action == "admin.list" {
				result["permission_type"] = v.AutoEnable
				result["usergroup_ids"] = v.Groups
			}
		}
		return result
	}
	switch action {
	case "admin.setAutoEnabled":
		out["skill_id"], out["permission_type"], out["usergroup_ids"] = q.ID, q.AutoEnable, q.Groups
	case "list", "admin.list":
		page, err := decodeListRequestFields(f, "invalid_cursor")
		if err != nil {
			writeDecodeError(w, err)
			return
		}
		prefix := strings.Join([]string{action, key, q.Filter, q.Category, ""}, "|")
		after, err := domain.DecodeListCursor(page.Cursor)
		if err != nil || after != "" && (!strings.HasPrefix(after, prefix) || after == prefix) {
			writeError(w, "invalid_cursor")
			return
		}
		after = strings.TrimPrefix(after, prefix)
		creators := parseIDList[domain.UserID](f["creator_ids"])
		list := []map[string]any{}
		var next domain.Cursor
		last := ""
		for _, v := range values {
			if v.ID <= after || len(creators) > 0 && !slices.Contains(creators, v.Owner) {
				continue
			}
			if f["publish_status"] == "published" && !v.Official || f["publish_status"] == "unpublished" && v.Official {
				continue
			}
			if len(list) == page.Limit {
				next, err = domain.NewListCursor(prefix + last)
				if err != nil {
					writeError(w, "invalid_cursor")
					return
				}
				break
			}
			list = append(list, project(v))
			last = v.ID
		}
		out[key+"s"] = list
		out["response_metadata"] = map[string]any{"next_cursor": next}
	case "info", "update", "create":
		if len(values) != 1 {
			writeError(w, missing)
			return
		}
		out[key] = project(values[0])
		if action == "info" && set {
			skills, err := h.Messages.SkillCatalog(r.Context(), domain.SkillRequest{Actor: p.UserID, Workspace: p.WorkspaceID, Action: "list", Filter: "accessible"})
			if err != nil {
				writeError(w, mapServiceError(err, missing))
				return
			}
			byID := map[string]domain.Skill{}
			for _, v := range skills {
				byID[v.ID] = v
			}
			items := []map[string]any{}
			for _, id := range values[0].Items {
				var skill any
				if v, ok := byID[id]; ok {
					skill = project(v)
				}
				items = append(items, map[string]any{"skill_id": id, "skill": skill})
			}
			out["items"] = items
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// Set edits are independent. Retrying a partial batch preserves both order
// and earlier successes, even when those successes filled the set.
func (h Handler) changeSkillSetItems(w http.ResponseWriter, r *http.Request, q domain.SkillRequest) {
	if len(q.Items) == 0 || len(q.Items) > 20 {
		writeError(w, "invalid_arguments")
		return
	}
	check := q
	check.Action = "info"
	check.Items = nil
	if _, err := h.Messages.SkillCatalog(r.Context(), check); err != nil {
		writeError(w, mapServiceError(err, "skill_set_not_found"))
		return
	}
	failed := []map[string]string{}
	seen := map[string]bool{}
	for _, id := range q.Items {
		if seen[id] {
			continue
		}
		seen[id] = true
		q.Items = []string{id}
		if _, err := h.Messages.SkillCatalog(r.Context(), q); err != nil {
			reason := mapServiceError(err, "skill_not_found")
			if errors.Is(err, store.ErrInvalidArgument) && q.Action == "items.add" {
				reason = "skill_set_full"
			}
			failed = append(failed, map[string]string{"skill_id": id, "error": reason})
		}
	}
	if len(failed) > 0 {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": "failed_for_some_skills", "failed_skills": failed})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
