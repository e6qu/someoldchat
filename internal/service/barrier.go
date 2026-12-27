package service

import (
	"context"
	"errors"
	"slices"

	"github.com/sameoldchat/sameoldchat/internal/domain"
	"github.com/sameoldchat/sameoldchat/internal/store"
)

const barrierPageSize = 200

type barrierGroup map[domain.UserID]bool
type barrierPair struct{ primary, other barrierGroup }
type barrierPolicy []barrierPair

// Read all applicable rules, resolving each group only once per request.
// Search and channel membership use every rule. DMs and calls use the
// subject configured by the administrator. Never decide from a partial page.
func (m Messages) barrierPolicy(ctx context.Context, workspace domain.WorkspaceID, subject domain.BarrierSubject) (barrierPolicy, error) {
	groups := make(map[domain.UserGroupID]barrierGroup)
	members := func(id domain.UserGroupID) (barrierGroup, error) {
		if known, ok := groups[id]; ok {
			return known, nil
		}
		group, err := m.Store.GetUserGroup(ctx, workspace, id)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		set := make(barrierGroup, len(group.Users))
		for _, user := range group.Users {
			set[user] = true
		}
		groups[id] = set
		return set, nil
	}
	var policy barrierPolicy
	seen := make(map[domain.Cursor]bool)
	req := domain.PageRequest{Limit: barrierPageSize}
	for {
		if seen[req.Cursor] {
			return nil, domain.ErrInvalidCursor
		}
		seen[req.Cursor] = true
		page, err := m.Store.ListBarriers(ctx, workspace, req)
		if err != nil {
			return nil, err
		}
		for _, rule := range page.Barriers {
			if subject != "" && !slices.Contains(rule.Subjects, subject) {
				continue
			}
			primary, err := members(rule.PrimaryGroupID)
			if err != nil {
				return nil, err
			}
			for _, id := range rule.BarrieredFromIDs {
				other, err := members(id)
				if err != nil {
					return nil, err
				}
				policy = append(policy, barrierPair{primary, other})
			}
		}
		if !page.HasMore {
			return policy, nil
		}
		req.Cursor = page.NextCursor
	}
}

func (policy barrierPolicy) separatedFrom(actor domain.UserID) map[domain.UserID]struct{} {
	result := make(map[domain.UserID]struct{})
	add := func(group barrierGroup) {
		for id := range group {
			result[id] = struct{}{}
		}
	}
	for _, pair := range policy {
		if pair.primary[actor] {
			add(pair.other)
		}
		if pair.other[actor] {
			add(pair.primary)
		}
	}
	delete(result, actor)
	return result
}

func (m Messages) barrieredMembers(ctx context.Context, workspace domain.WorkspaceID, actor domain.UserID) (map[domain.UserID]struct{}, error) {
	policy, err := m.barrierPolicy(ctx, workspace, "")
	if err != nil {
		return nil, err
	}
	return policy.separatedFrom(actor), nil
}

func (m Messages) barrierSeparates(ctx context.Context, workspace domain.WorkspaceID, members []domain.UserID, subject domain.BarrierSubject) (bool, error) {
	if len(members) < 2 {
		return false, nil
	}
	policy, err := m.barrierPolicy(ctx, workspace, subject)
	if err != nil {
		return false, err
	}
	admission := channelAdmission{policy, make(barrierGroup)}
	for _, id := range members {
		if !admission.admit(id) {
			return true, nil
		}
	}
	return false, nil
}

type channelAdmission struct {
	policy  barrierPolicy
	present barrierGroup
}

// Include earlier invitees in the same request, without modifying persistent
// membership until the entire request has been validated.
func (a channelAdmission) admit(user domain.UserID) bool {
	if len(a.policy) == 0 {
		return true
	}
	for id := range a.policy.separatedFrom(user) {
		if a.present[id] {
			return false
		}
	}
	a.present[user] = true
	return true
}

func (m Messages) channelAdmission(ctx context.Context, workspace domain.WorkspaceID, channel domain.ConversationID) (channelAdmission, error) {
	policy, err := m.barrierPolicy(ctx, workspace, "")
	if err != nil || len(policy) == 0 {
		return channelAdmission{}, err
	}
	admission := channelAdmission{policy, make(barrierGroup)}
	seen := make(map[domain.Cursor]bool)
	req := domain.PageRequest{Limit: barrierPageSize}
	for {
		if seen[req.Cursor] {
			return channelAdmission{}, domain.ErrInvalidCursor
		}
		seen[req.Cursor] = true
		page, err := m.Store.ListConversationMembers(ctx, channel, req)
		if err != nil {
			return channelAdmission{}, err
		}
		for _, member := range page.Users {
			admission.present[member.ID] = true
		}
		if !page.HasMore {
			return admission, nil
		}
		req.Cursor = page.NextCursor
	}
}
