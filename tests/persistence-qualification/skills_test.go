package qualification

import (
	"errors"
	"testing"
	"time"

	"github.com/sameoldchat/sameoldchat/internal/domain"
	"github.com/sameoldchat/sameoldchat/internal/store"
)

func canvasSkillDeletion(t *testing.T, open opener) {
	ctx := t.Context()
	f, closeRepo := newFixture(t, ctx, open)
	defer closeRepo()
	now := time.Unix(1700000000, 0).UTC()
	repo, w := f.repository, f.workspaceID
	a, b := "Fa"+f.suffix, "Fb"+f.suffix
	for _, id := range []string{a, b} {
		canvas := domain.Canvas{ID: domain.CanvasID(id), WorkspaceID: w, OwnerID: f.userID, Title: "Notes", DocumentContent: `{"sections":[]}`, CreatedAt: now, UpdatedAt: now, Version: 1}
		if err := repo.CreateCanvas(ctx, canvas, f.event(id, "canvas.created", id)); err != nil {
			t.Fatal(err)
		}
		if err := repo.SaveSkill(ctx, w, domain.Skill{ID: id, Owner: f.userID, Official: true}, false); err != nil {
			t.Fatal(err)
		}
	}
	set := domain.Skill{ID: "Fs" + f.suffix, Set: true, Owner: f.userID, Items: []string{b, a}}
	if err := repo.SaveSkill(ctx, w, set, false); err != nil {
		t.Fatal(err)
	}
	if err := repo.DeleteCanvas(ctx, w, domain.CanvasID(a), f.event("delete", "canvas.deleted", a)); err != nil {
		t.Fatal(err)
	}
	values, err := repo.ListSkills(ctx, w)
	if err != nil || len(values) != 2 {
		t.Fatalf("after delete: %+v %v", values, err)
	}
	for _, v := range values {
		if v.ID == a || v.Set && (len(v.Items) != 1 || v.Items[0] != b || v.Version != 2) {
			t.Fatalf("stale skill: %+v", v)
		}
	}
	set.Version = 1
	if err := repo.SaveSkill(ctx, w, set, false); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("stale set edit: %v", err)
	}
	if err := repo.SaveSkill(ctx, w, domain.Skill{ID: a, Owner: f.userID}, false); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("stale registration: %v", err)
	}
	if _, err := repo.SweepDocumentRetention(ctx, w, now.Add(time.Hour), 5); err != nil {
		t.Fatal(err)
	}
	values, err = repo.ListSkills(ctx, w)
	if err != nil || len(values) != 1 || values[0].ID != set.ID || len(values[0].Items) != 0 {
		t.Fatalf("after sweep: %+v %v", values, err)
	}
}
