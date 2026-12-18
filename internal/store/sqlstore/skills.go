package sqlstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"

	"github.com/sameoldchat/sameoldchat/internal/domain"
	"github.com/sameoldchat/sameoldchat/internal/store"
)

func (s *Store) ListSkills(ctx context.Context, w domain.WorkspaceID) ([]domain.Skill, error) {
	return listSkills(ctx, s.db, w)
}

func listSkills(ctx context.Context, db queryExecutor, w domain.WorkspaceID) ([]domain.Skill, error) {
	return querySkills(ctx, db, `SELECT data FROM slackbot_skills WHERE workspace_id=? ORDER BY id`, w)
}

func querySkills(ctx context.Context, db queryExecutor, query string, args ...any) ([]domain.Skill, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Skill
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var v domain.Skill
		if err := json.Unmarshal([]byte(raw), &v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (s *Store) SaveSkill(ctx context.Context, w domain.WorkspaceID, v domain.Skill, remove bool) error {
	tx, err := s.beginWrite(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if remove && (!v.Set || v.Version == 0) {
		return store.ErrConflict
	}
	// Serialize registration with canvas deletion, and set edits with
	// deletion of any referenced skill. Lock in ID order across sets.
	if !v.Set && v.Version == 0 {
		var found int
		if err := tx.QueryRowContext(ctx, `SELECT 1 FROM canvases WHERE id=? AND workspace_id=? AND owner_id=?`+s.forUpdate(), v.ID, w, v.Owner).Scan(&found); err != nil {
			return translateNotFound(err)
		}
	}
	if v.Set && !remove && len(v.Items) > 0 {
		items, err := s.skillsForUpdate(ctx, tx, w, v.Items)
		if err != nil {
			return err
		}
		if len(items) != len(v.Items) || slices.ContainsFunc(items, func(item domain.Skill) bool { return item.Set }) {
			return store.ErrConflict
		}
	}
	if err := saveSkill(ctx, tx, w, v, remove); err != nil {
		return err
	}
	return tx.Commit()
}

func saveSkill(ctx context.Context, db queryExecutor, w domain.WorkspaceID, v domain.Skill, remove bool) error {
	previous := v.Version
	v.Version++
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	var result sql.Result
	switch {
	case remove:
		result, err = db.ExecContext(ctx, `DELETE FROM slackbot_skills WHERE workspace_id=? AND id=? AND version=?`, w, v.ID, previous)
	case previous == 0:
		result, err = db.ExecContext(ctx, `INSERT INTO slackbot_skills(workspace_id,id,version,data) VALUES(?,?,?,?) ON CONFLICT(workspace_id,id) DO NOTHING`, w, v.ID, v.Version, string(raw))
	default:
		result, err = db.ExecContext(ctx, `UPDATE slackbot_skills SET data=?,version=? WHERE workspace_id=? AND id=? AND version=?`, string(raw), v.Version, w, v.ID, previous)
	}
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return store.ErrConflict
	}
	return nil
}

func (s *Store) skillsForUpdate(ctx context.Context, db queryExecutor, w domain.WorkspaceID, ids []string) ([]domain.Skill, error) {
	args := []any{w}
	for _, id := range ids {
		args = append(args, id)
	}
	return querySkills(ctx, db, `SELECT data FROM slackbot_skills WHERE workspace_id=? AND id IN (`+placeholders(len(ids))+`) ORDER BY id`+s.forUpdate(), args...)
}

// Retention may delete many canvases at once. Stay below the SQLite
// parameter limit and reconcile the workspace's sets once per sweep.
func (s *Store) removeCanvasSkills(ctx context.Context, db queryExecutor, w domain.WorkspaceID, ids []string) error {
	removed := false
	for batch := range slices.Chunk(ids, 500) {
		skills, err := s.skillsForUpdate(ctx, db, w, batch)
		if err != nil {
			return err
		}
		for _, v := range skills {
			if v.Set {
				continue
			}
			if err := saveSkill(ctx, db, w, v, true); err != nil {
				return err
			}
			removed = true
		}
	}
	if !removed {
		return nil
	}
	return pruneSkillSets(ctx, db, w)
}

func pruneSkillSets(ctx context.Context, db queryExecutor, w domain.WorkspaceID) error {
	all, err := listSkills(ctx, db, w)
	if err != nil {
		return err
	}
	live := map[string]bool{}
	for _, v := range all {
		live[v.ID] = !v.Set
	}
	for _, v := range all {
		if !v.Set {
			continue
		}
		before := len(v.Items)
		v.Items = slices.DeleteFunc(v.Items, func(id string) bool { return !live[id] })
		if len(v.Items) != before {
			if err := saveSkill(ctx, db, w, v, false); err != nil {
				return err
			}
		}
	}
	return nil
}

func repairSkills(ctx context.Context, db queryExecutor) error {
	workspaces, err := queryStrings(ctx, db, `SELECT DISTINCT workspace_id FROM slackbot_skills`)
	if err != nil {
		return err
	}
	for _, workspace := range workspaces {
		w := domain.WorkspaceID(workspace)
		unbacked, err := querySkills(ctx, db, `SELECT s.data FROM slackbot_skills s WHERE s.workspace_id=? AND NOT EXISTS
			(SELECT 1 FROM canvases c WHERE c.workspace_id=s.workspace_id AND c.id=s.id)`, w)
		if err != nil {
			return err
		}
		for _, v := range unbacked {
			if !v.Set {
				if err := saveSkill(ctx, db, w, v, true); err != nil {
					return err
				}
			}
		}
		if err := pruneSkillSets(ctx, db, w); err != nil {
			return err
		}
	}
	return nil
}
