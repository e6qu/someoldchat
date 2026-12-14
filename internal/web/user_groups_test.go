package web

import (
	"context"
	"net/url"
	"testing"

	"github.com/sameoldchat/sameoldchat/internal/auth"
	"github.com/sameoldchat/sameoldchat/internal/domain"
)

func TestDirectoryGroupToChannel(t *testing.T) {
	s, mux := browserWorkspace(t, auth.AllScopes())
	for _, id := range []domain.UserID{"U2", "U3"} {
		if err := s.SeedUser(domain.User{ID: id, WorkspaceID: "T1", Name: string(id)}); err != nil {
			t.Fatal(err)
		}
	}
	const groupPath = "/app/user-groups"
	const create = "action=create&name=Guides&handle=guides"
	if response := postForm(t, mux, groupPath, create, false); response.Code != 403 {
		t.Fatalf("ordinary member can create groups: %d", response.Code)
	}
	if err := s.SeedWorkspaceRole("T1", "U1", domain.WorkspaceRoleAdmin); err != nil {
		t.Fatal(err)
	}
	response := postForm(t, mux, groupPath, create, false)
	if response.Code != 303 {
		t.Fatalf("group creation: %d", response.Code)
	}
	location := response.Header().Get("Location")
	target, err := url.Parse(location)
	if err != nil {
		t.Fatal(err)
	}
	id := target.Query().Get("id")
	requireContains(t, "empty group", get(t, mux, location).Body.String(), "@guides", "No members yet.", "user_U2")
	if r := postForm(t, mux, groupPath, "action=add&id="+id+"&user_U1=1&user_U2=1&user_U3=1", false); r.Code != 303 {
		t.Fatalf("add to group: %d", r.Code)
	}
	requireContains(t, "new group", get(t, mux, location).Body.String(), "Members (3)", "Remove U2 from group")
	const details = "/app?channel=Cdev&details=1&tab=members"
	requireContains(t, "only missing people", get(t, mux, details).Body.String(), `data-select-group="U2 U3"`)
	const invite = "/app/conversation/invite?channel=Cdev"
	if r := postForm(t, mux, invite, "user_U2=1&user_missing=1", false); r.Code != 404 {
		t.Fatalf("invalid batch: %d", r.Code)
	}
	if in, err := s.IsConversationMember(context.Background(), "Cdev", "U2"); err != nil || in {
		t.Fatal("partial membership", err)
	}
	if r := postForm(t, mux, invite, "user_U2=1&user_U3=1", false); r.Code != 303 {
		t.Fatalf("invite batch: %d", r.Code)
	}
	if r := postForm(t, mux, groupPath, "action=remove&id="+id+"&user_U2=1", false); r.Code != 303 {
		t.Fatalf("group removal: %d", r.Code)
	}
	requireContains(t, "changed group", get(t, mux, location).Body.String(), "Members (2)", `name="user_U2"`)
	requireContains(t, "independent channel membership", get(t, mux, details).Body.String(), "Every available workspace member is already in this channel.")
}
func TestInvitationAndDirectoryRespectEmailVisibility(t *testing.T) {
	for _, visible := range []bool{false, true} {
		scopes := []string{string(auth.ScopeChannelsManage), string(auth.ScopeChannelsHistory), string(auth.ScopeUsersRead)}
		if visible {
			scopes = append(scopes, string(auth.ScopeUsersReadEmail))
		}
		s, mux := browserWorkspace(t, scopes)
		const email = "private-directory-name@example.test"
		if err := s.SeedUser(domain.User{ID: "U2", WorkspaceID: "T1", Name: "Bob", Email: email}); err != nil {
			t.Fatal(err)
		}
		details := get(t, mux, "/app?channel=Cdev&details=1&tab=members").Body.String()
		requireContains(t, "eligible teammate", details, `data-person="Bob"`)
		search := get(t, mux, "/app/members?q=private-directory-name").Body.String()
		if visible {
			requireContains(t, "visible invitation address", details, `data-email="`+email+`"`)
			requireContains(t, "visible directory match", search, "Bob")
		} else {
			requireMissing(t, "hidden invitation address", details, email)
			requireMissing(t, "hidden directory match", search, "Bob")
		}
	}
}
