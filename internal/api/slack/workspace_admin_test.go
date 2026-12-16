package slack

import (
	"github.com/sameoldchat/sameoldchat/internal/auth"
	"github.com/sameoldchat/sameoldchat/internal/domain"
	"strings"
	"testing"
)

func TestWorkspaceAdministration(t *testing.T) {
	handler, s := testFixtureAs(true, domain.TokenUser, auth.ScopeAdminConversationsWrite, auth.ScopeAdminAnalyticsRead, auth.ScopeAdminUsersWrite)
	s.SeedConversation(domain.Conversation{ID: "C3", WorkspaceID: "T1", Name: "coffee"})
	s.SeedConversationMember("C3", "U1")
	s.SeedConversationMember("C3", "U2")
	call := func(path, body, want string) {
		t.Helper()
		result := callSlackForm(t, handler, path, body)
		if !strings.Contains(result.Body.String(), want) {
			t.Fatalf("%s: %s, want %s", path, result.Body.String(), want)
		}
	}
	call("/api/admin.analytics.channels.activity", "team_id=T2", "team_access_not_granted")
	call("/api/admin.analytics.channels.activity", "date=2023-11-14", `"message_count":`)
	call("/api/admin.analytics.channels.metadata", "query=coffee", `"total_count":1`)
	call("/api/admin.analytics.members.activity", "date=2023-11-14", `"reaction_count":`)
	call("/api/admin.analytics.members.metadata", "team_id=T1", "alice@example.com")
	call("/api/admin.conversations.kick", "channel_id=C3&user_ids=U2,U99", "failed_for_some_users")
	call("/api/admin.conversations.kick", "channel_id=C3&user_ids=U2", "not_in_channel")
	call("/api/admin.users.deactivate", "user_id=U1", "cannot_deactivate_self")
	call("/api/admin.users.deactivate", "user_id=U2", `"ok":true`)
	if err := s.SeedWorkspaceRole("T1", "U1", domain.WorkspaceRoleMember); err != nil {
		t.Fatal(err)
	}
	call("/api/admin.conversations.kick", "channel_id=C3&user_ids=U2", "no_permission")
}
