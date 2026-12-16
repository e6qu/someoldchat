package memory

import (
	"context"
	"github.com/sameoldchat/sameoldchat/internal/domain"
	"github.com/sameoldchat/sameoldchat/internal/store"
	"slices"
)

func copySkill(v domain.Skill) domain.Skill {
	v.Library = slices.Clone(v.Library)
	v.Items = slices.Clone(v.Items)
	v.Groups = slices.Clone(v.Groups)
	v.Instructions = ""
	v.Enabled = false
	return v
}

func (s *Store) ListSkills(_ context.Context, w domain.WorkspaceID) ([]domain.Skill, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]domain.Skill, 0, len(s.skills[w]))
	for _, v := range s.skills[w] {
		out = append(out, copySkill(v))
	}
	return out, nil
}

func (s *Store) SaveSkill(_ context.Context, w domain.WorkspaceID, v domain.Skill, remove bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.skills[w] == nil {
		s.skills[w] = make(map[string]domain.Skill)
	}
	if s.skills[w][v.ID].Version != v.Version {
		return store.ErrConflict
	}
	if remove {
		delete(s.skills[w], v.ID)
		return nil
	}
	v.Version++
	s.skills[w][v.ID] = copySkill(v)
	return nil
}
