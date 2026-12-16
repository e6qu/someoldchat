package slack

import (
	"cmp"
	"errors"
	"github.com/sameoldchat/sameoldchat/internal/auth"
	"github.com/sameoldchat/sameoldchat/internal/domain"
	"net/http"
	"slices"
	"strings"
)

func (h Handler) adminUsersDeactivate(w http.ResponseWriter, r *http.Request) {
	p, f, ok := h.userFields(w, r, auth.ScopeAdminUsersWrite)
	if !ok {
		return
	}
	target := domain.UserID(strings.TrimSpace(f["user_id"]))
	if target == "" {
		writeError(w, "missing_argument")
		return
	}
	if target == p.UserID {
		writeError(w, "cannot_deactivate_self")
		return
	}
	if err := h.Messages.RemoveUser(r.Context(), p.WorkspaceID, p.UserID, target); err != nil {
		writeError(w, mapServiceError(err, "user_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) adminConversationKick(w http.ResponseWriter, r *http.Request) {
	p, f, ok := h.userFields(w, r, auth.ScopeAdminConversationsWrite)
	if !ok {
		return
	}
	channel := domain.ConversationID(strings.TrimSpace(f["channel_id"]))
	users := parseIDList[domain.UserID](f["user_ids"])
	if channel == "" || len(users) < 1 || len(users) > 100 {
		writeError(w, "invalid_arguments")
		return
	}
	membership, err := h.Messages.WorkspaceMembership(r.Context(), p.WorkspaceID, p.UserID, p.UserID)
	if err != nil {
		writeError(w, mapServiceError(err, "user_not_found"))
		return
	}
	if !membership.Active || membership.Role.Rank() < domain.WorkspaceRoleAdmin.Rank() {
		writeError(w, "no_permission")
		return
	}
	removed := []domain.UserID{}
	failed := []map[string]any{}
	for _, id := range users {
		err := h.Messages.KickConversationMember(r.Context(), p.WorkspaceID, p.UserID, channel, id)
		if err == nil {
			removed = append(removed, id)
			continue
		}
		code := mapServiceError(err, "channel_not_found")
		switch {
		case errors.Is(err, domain.ErrNotInConversation):
			code = "not_in_channel"
		case errors.Is(err, domain.ErrCannotKickSelf):
			code = "cant_kick_self"
		case errors.Is(err, domain.ErrCannotKickFromDefault):
			code = "cant_kick_from_general"
		case errors.Is(err, domain.ErrUserNotFound):
			code = "user_not_found"
		}
		failed = append(failed, map[string]any{"user_id": id, "error": code})
	}
	out := map[string]any{"ok": len(removed) > 0, "removed_user_ids": removed, "failed_user_ids": failed}
	if len(removed) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": "failed_for_all_users", "failed_user_ids": failed})
		return
	} else if len(failed) > 0 {
		out["warning"] = "failed_for_some_users"
		out["response_metadata"] = map[string]any{"warnings": []string{"failed_for_some_users"}}
	}
	writeJSON(w, http.StatusOK, out)
}

func (h Handler) analyticsMembersActivity(w http.ResponseWriter, r *http.Request) {
	h.workspaceAnalytics(w, r, domain.AnalyticsMember, true)
}
func (h Handler) analyticsMembersMetadata(w http.ResponseWriter, r *http.Request) {
	h.workspaceAnalytics(w, r, domain.AnalyticsMember, false)
}
func (h Handler) analyticsChannelsActivity(w http.ResponseWriter, r *http.Request) {
	h.workspaceAnalytics(w, r, domain.AnalyticsConversations, true)
}
func (h Handler) analyticsChannelsMetadata(w http.ResponseWriter, r *http.Request) {
	h.workspaceAnalytics(w, r, domain.AnalyticsConversations, false)
}

func (h Handler) workspaceAnalytics(w http.ResponseWriter, r *http.Request, kind domain.AnalyticsKind, activity bool) {
	p, f, ok := h.analyticsRequest(w, r)
	if !ok {
		return
	}
	if f["team_id"] != "" && domain.WorkspaceID(f["team_id"]) != p.WorkspaceID {
		writeError(w, "team_access_not_granted")
		return
	}
	if kind == domain.AnalyticsConversations && f["privacy"] != "" && f["privacy"] != "public" {
		if f["privacy"] != "private" && f["privacy"] != "all" {
			writeError(w, "invalid_arguments")
			return
		}
		writeError(w, "private_channel_access_denied")
		return
	}
	page, err := decodeListRequestFields(f, "invalid_cursor")
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	after, err := domain.DecodeListCursor(page.Cursor)
	if err != nil {
		writeError(w, "invalid_cursor")
		return
	}
	day, err := analyticsDay(f["date"])
	if err != nil {
		writeError(w, "invalid_arguments")
		return
	}
	rows, err := h.Messages.AdminAnalytics(r.Context(), p.WorkspaceID, p.UserID, kind, day)
	if err != nil {
		writeError(w, mapServiceError(err, "user_not_found"))
		return
	}
	stats := make(map[string]domain.AnalyticsRow, len(rows))
	for _, row := range rows {
		stats[row.EntityID] = row
	}
	out := map[string]any{"ok": true}
	if activity || kind == domain.AnalyticsConversations {
		out["date"] = domain.AnalyticsDate(day)
	}
	values := map[string]map[string]any{}
	name := "members"
	request := domain.PageRequest{Limit: 200}
	if kind == domain.AnalyticsMember {
		types := parseIDList[string](f["member_types"])
		for {
			members, err := h.Messages.AdminListUsers(r.Context(), p.WorkspaceID, p.UserID, domain.MemberActivityActive, request)
			if err != nil {
				writeError(w, mapServiceError(err, "user_not_found"))
				return
			}
			for _, member := range members.Users {
				user, m := member.User, member.Membership
				if user.IsBot() {
					continue
				}
				owner, admin := m.Role == domain.WorkspaceRoleOwner, m.Role == domain.WorkspaceRoleAdmin
				category := "regular_members"
				switch {
				case m.UltraRestricted:
					category = "single_channel_guests"
				case m.Restricted:
					category = "multi_channel_guests"
				case m.PrimaryOwner:
					category = "workspace_primary_owners"
				case owner:
					category = "workspace_owners"
				case admin:
					category = "workspace_admins"
				}
				if len(types) > 0 && !slices.Contains(types, category) {
					continue
				}
				value := map[string]any{"user_id": user.ID, "team_id": p.WorkspaceID}
				if activity {
					row := stats[string(user.ID)]
					value["message_count"], value["reaction_count"] = row.MessagesPosted, row.ReactionsAdded
					value["is_admin"], value["is_owner"], value["is_primary_owner"] = admin || owner, owner, m.PrimaryOwner
					value["is_restricted"], value["is_ultra_restricted"] = m.Restricted, m.UltraRestricted
					value["active_day_count"] = 0
					if row.IsActive {
						value["active_day_count"] = 1
					}
				} else {
					value["username"], value["real_name"], value["display_name"] = user.Name, user.RealName, user.Profile.DisplayName
					value["user_title"], value["email"] = user.Profile.Title, user.Email
				}
				values[string(user.ID)] = value
			}
			if !members.HasMore {
				break
			}
			request.Cursor = members.NextCursor
		}
	} else {
		name = "channels"
		private := false
		search := domain.ConversationSearch{Private: &private, Sort: domain.ConversationSortName}
		for {
			channels, err := h.Messages.AdminSearchConversations(r.Context(), p.WorkspaceID, p.UserID, search, request)
			if err != nil {
				writeError(w, mapServiceError(err, "channel_not_found"))
				return
			}
			for _, c := range channels.Conversations {
				if c.Kind.OrPublic() != domain.ConversationTypePublic {
					continue
				}
				matches := true
				for _, term := range strings.Fields(strings.ToLower(f["query"])) {
					if !strings.Contains(strings.ToLower(c.Name), term) {
						matches = false
						break
					}
				}
				if !matches {
					continue
				}
				row := stats[string(c.ID)]
				value := map[string]any{"channel_id": c.ID, "team_id": p.WorkspaceID}
				if activity {
					value["message_count"] = row.MessagesPosted
				} else {
					value["name"], value["topic"], value["purpose"] = c.Name, c.Topic, c.Purpose
					value["is_private"], value["is_ext_shared"], value["total_member_count"] = false, c.IsExtShared, row.MemberCount
					if !c.Created.IsZero() {
						value["date_created"] = c.Created.Unix()
					}
				}
				values[string(c.ID)] = value
			}
			if !channels.HasMore {
				break
			}
			request.Cursor = channels.NextCursor
		}
	}
	ids := make([]string, 0, len(values))
	for id := range values {
		if cmp.Compare(id, after) > 0 {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	var next domain.Cursor
	if len(ids) > page.Limit {
		ids = ids[:page.Limit]
		next, err = domain.NewListCursor(ids[len(ids)-1])
		if err != nil {
			writeError(w, "invalid_cursor")
			return
		}
	}
	result := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		result = append(result, values[id])
	}
	out[name] = result
	out["total_count"] = len(values)
	out["response_metadata"] = map[string]any{"next_cursor": next}
	writeJSON(w, http.StatusOK, out)
}
