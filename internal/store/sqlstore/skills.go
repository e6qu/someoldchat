package sqlstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"github.com/sameoldchat/sameoldchat/internal/domain"
	"github.com/sameoldchat/sameoldchat/internal/store"
)

func (s *Store) ListSkills(ctx context.Context, w domain.WorkspaceID) ([]domain.Skill, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT data FROM slackbot_skills WHERE workspace_id=? ORDER BY id`, w)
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
	previous := v.Version
	v.Version++
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	var result sql.Result
	switch {
	case remove:
		result, err = s.db.ExecContext(ctx, `DELETE FROM slackbot_skills WHERE workspace_id=? AND id=? AND version=?`, w, v.ID, previous)
	case previous == 0:
		result, err = s.db.ExecContext(ctx, `INSERT INTO slackbot_skills(workspace_id,id,version,data) VALUES(?,?,?,?) ON CONFLICT(workspace_id,id) DO NOTHING`, w, v.ID, v.Version, string(raw))
	default:
		result, err = s.db.ExecContext(ctx, `UPDATE slackbot_skills SET data=?,version=? WHERE workspace_id=? AND id=? AND version=?`, string(raw), v.Version, w, v.ID, previous)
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
