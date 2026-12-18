package web

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/sameoldchat/sameoldchat/internal/auth"
	"github.com/sameoldchat/sameoldchat/internal/domain"
	"github.com/sameoldchat/sameoldchat/internal/events"
	"github.com/sameoldchat/sameoldchat/internal/service"
)

func TestUnavailableSkillCanBeRemovedWithoutDisclosingItsCanvas(t *testing.T) {
	repo, mux := browserWorkspace(t, auth.AllScopes())
	ctx := t.Context()
	if err := repo.SeedUser(domain.User{ID: "U2", WorkspaceID: "T1", Name: "Owner"}); err != nil {
		t.Fatal(err)
	}
	m := service.Messages{Store: repo}
	create := func(actor domain.UserID, name string, set bool) string {
		t.Helper()
		q := domain.SkillRequest{Workspace: "T1", Actor: actor, Action: "create", Name: name, Set: set}
		if !set {
			q.Instructions = "Private instructions"
		}
		v, err := m.SkillCatalog(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		return v[0].ID
	}
	id := create("U2", "Private routine", false)
	own := create("U1", "Public routine", false)
	sid := create("U1", "My set", true)
	if err := m.SetCanvasAccess(ctx, "T1", "U2", domain.CanvasID(id), domain.AccessRead, nil, []domain.UserID{"U1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.SkillCatalog(ctx, domain.SkillRequest{Workspace: "T1", Actor: "U1", Action: "items.add", Set: true, ID: sid, Items: []string{id, own}}); err != nil {
		t.Fatal(err)
	}
	if err := m.DeleteCanvasAccess(ctx, "T1", "U2", domain.CanvasID(id), nil, []domain.UserID{"U1"}); err != nil {
		t.Fatal(err)
	}
	path := "/app/skills?filter=sets"
	body := get(t, mux, path).Body.String()
	requireContains(t, "set with unavailable skill", body, `id="`+sid+`"`, "Unavailable skill", "Public routine", `name="item" value="`+id+`"`)
	if strings.Contains(body, "Private routine") || strings.Contains(body, "/app/canvases/"+id) || strings.Index(body, "Unavailable skill") > strings.Index(body, "Public routine") {
		t.Fatal("lost order or disclosed revoked skill")
	}
	post := func(form url.Values) int { return postForm(t, mux, "/app/skills", form.Encode(), false).Code }
	if status := post(url.Values{"action": {"set.items.remove"}, "skill": {sid}, "item": {id}}); status != http.StatusSeeOther {
		t.Fatal(status)
	}
	if strings.Contains(get(t, mux, path).Body.String(), "Unavailable skill") {
		t.Fatal("unavailable item retained")
	}
	if status := post(url.Values{"action": {"delete"}, "skill": {own}}); status != http.StatusBadRequest {
		t.Fatalf("unconfirmed deletion: %d", status)
	}
	if _, err := repo.GetCanvas(ctx, "T1", domain.CanvasID(own)); err != nil {
		t.Fatal(err)
	}
}

func TestGuestDeveloperConsoleExplainsAccess(t *testing.T) {
	repo, mux := browserWorkspace(t, auth.AllScopes())
	if err := repo.AssignUser(t.Context(), "T1", "U1", domain.GuestTierSingleChannel, []domain.ConversationID{"Cdev"}, events.Event{CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	page := get(t, mux, "/app/developer/apps")
	if page.Code != http.StatusForbidden {
		t.Fatal(page.Code)
	}
	requireContains(t, "guest access", page.Body.String(), "Only full workspace members can manage apps.")
	if page := get(t, mux, "/app/apps"); page.Code != http.StatusOK {
		t.Fatalf("installed apps unavailable: %d", page.Code)
	}
}
