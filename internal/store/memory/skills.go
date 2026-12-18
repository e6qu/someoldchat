package memory

import (
	"context"
	"slices"

	"github.com/sameoldchat/sameoldchat/internal/domain"
	"github.com/sameoldchat/sameoldchat/internal/store"
)

func copySkill(v domain.Skill) domain.Skill {
	v.Library = slices.Clone(v.Library)
	v.Items = slices.Clone(v.Items)
	v.Groups = slices.Clone(v.Groups)
	v.Instructions = ""
	v.Enabled, v.InheritedOnly = false, false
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
	current, exists := s.skills[w][v.ID]
	if current.Version != v.Version || exists && current.Set != v.Set || remove && (!exists || !current.Set) {
		return store.ErrConflict
	}
	if remove {
		delete(s.skills[w], v.ID)
		return nil
	}
	if !v.Set {
		if canvas, ok := s.canvases[domain.CanvasID(v.ID)]; !ok || canvas.WorkspaceID != w || canvas.OwnerID != v.Owner {
			return store.ErrNotFound
		}
	}
	seen := map[string]bool{}
	for _, id := range v.Items {
		if skill, ok := s.skills[w][id]; !ok || skill.Set || seen[id] {
			return store.ErrConflict
		}
		seen[id] = true
	}
	v.Version++
	s.skills[w][v.ID] = copySkill(v)
	return nil
}

func (s *Store) removeCanvasSkill(w domain.WorkspaceID, id string) {
	if v, ok := s.skills[w][id]; !ok || v.Set {
		return
	}
	delete(s.skills[w], id)
	for key, set := range s.skills[w] {
		if set.Set && slices.Contains(set.Items, id) {
			set.Items = slices.DeleteFunc(set.Items, func(item string) bool { return item == id })
			set.Version++
			s.skills[w][key] = set
		}
	}
}
