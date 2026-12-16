package service

import (
	"errors"
	"testing"

	"github.com/sameoldchat/sameoldchat/internal/domain"
	"github.com/sameoldchat/sameoldchat/internal/store"
)

func TestSkillsRecheckCanvasAccessEvenAfterPublishing(t *testing.T) {
	ctx, _, m := seedAppAccessWorld(t)
	rows, err := m.SkillCatalog(ctx, domain.SkillRequest{Workspace: "T1", Actor: "U1", Action: "create", Name: "Private", Instructions: "Only for me"})
	if err != nil {
		t.Fatal(err)
	}
	id := rows[0].ID
	q := domain.SkillRequest{Workspace: "T1", Actor: "UA", ID: id, Action: "admin.publish"}
	if _, err = m.SkillCatalog(ctx, q); err != nil {
		t.Fatal(err)
	}
	q.Action = "info"
	if _, err = m.SkillCatalog(ctx, q); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("admin read private instructions: %v", err)
	}
	if err := m.SetCanvasAccess(ctx, "T1", "U1", domain.CanvasID(id), domain.AccessRead, nil, []domain.UserID{"UA"}); err != nil {
		t.Fatal(err)
	}
	q.Action = "library.add"
	if _, err = m.SkillCatalog(ctx, q); err != nil {
		t.Fatal(err)
	}
	if err := m.DeleteCanvasAccess(ctx, "T1", "U1", domain.CanvasID(id), nil, []domain.UserID{"UA"}); err != nil {
		t.Fatal(err)
	}
	q.Action = "list"
	if values, err := m.SkillCatalog(ctx, q); err != nil || len(values) != 0 {
		t.Fatalf("revoked skill still visible: %+v %v", values, err)
	}
}
