package slack

import (
	"context"
	"github.com/sameoldchat/sameoldchat/internal/auth"
	"github.com/sameoldchat/sameoldchat/internal/domain"
	"github.com/sameoldchat/sameoldchat/internal/service"
	"strings"
	"testing"
)

func TestAppAccessLifecycle(t *testing.T) {
	handler, s := testFixtureAs(true, domain.TokenUser, auth.ScopeAppConfigurationsWrite, auth.ScopeAppConfigurationsRead, auth.ScopeManagedAppsInstall)
	ctx := context.Background()
	if err := s.SeedUser(domain.User{ID: "U3", WorkspaceID: "T1", Name: "carol"}); err != nil {
		t.Fatal(err)
	}
	m := service.Messages{Store: s, AppCredentialKey: []byte(strings.Repeat("k", 32))}
	config, err := m.IssueAppConfigurationToken(ctx, "T1", "U1")
	if err != nil {
		t.Fatal(err)
	}
	other, err := m.IssueAppConfigurationToken(ctx, "T1", "U3")
	if err != nil {
		t.Fatal(err)
	}
	const manifest = `{"display_information":{"name":"Calendar"},"features":{"bot_user":{"display_name":"Calendar"}},"oauth_config":{"scopes":{"bot":["chat:write"]}}}`
	app, _, err := m.CreateAppFromManifest(ctx, config.Token, manifest, "")
	if err != nil {
		t.Fatal(err)
	}
	call := func(path, token, user, want string) map[string]any {
		t.Helper()
		res := callManifestAPI(t, handler, path, token, map[string]any{"app_id": app.ID, "user_id": user})
		if want != "" && res["error"] != want || want == "" && res["ok"] != true {
			t.Fatalf("%s wanted %q, got %+v", path, want, res)
		}
		return res
	}
	call("/api/apps.collaborators.add", other.Token, "U3", "invalid_app_id")
	call("/api/apps.collaborators.add", config.Token, "U3", "")
	call("/api/apps.collaborators.add", config.Token, "U3", "user_already_collaborator")
	if _, err := m.UpdateAppFromManifest(ctx, other.Token, app.ID, manifest); err != nil {
		t.Fatal(err)
	}
	if apps, err := m.ListDeveloperApps(ctx, "T1", "U3"); err != nil || len(apps) != 1 {
		t.Fatalf("collaborator apps %v %v", apps, err)
	}
	if err := m.DeleteDeveloperApp(ctx, other.Token, app.ID); err == nil {
		t.Fatal("collaborator deleted app")
	}
	call("/api/apps.collaborators.remove", config.Token, "U1", "cannot_abandon_app")
	call("/api/apps.connectManager", "token", "", "")
	if res := callManifestAPI(t, handler, "/api/apps.managed.permissions.set", config.Token, map[string]any{"app_id": app.ID, "permissions": "app_owner"}); res["ok"] != true {
		t.Fatalf("set access: %+v", res)
	}
	if access, err := s.AppAccess(ctx, app.ID); err != nil || access.RestrictedTo != "U1" {
		t.Fatalf("access=%+v err=%v", access, err)
	}
	install := call("/api/apps.managedInstall", "token", "", "")
	if !strings.HasPrefix(install["api_access_tokens"].(map[string]any)["bot_access_token"].(string), "xoxb-") {
		t.Fatal("missing installed bot token")
	}
	res := call("/api/apps.collaborators.list", "token", "", "")
	if len(res["collaborators"].([]any)) != 2 {
		t.Fatalf("missing collaborator: %+v", res)
	}
	call("/api/apps.collaborators.remove", "token", "U3", "")
	if _, _, err := m.ExportAppManifest(ctx, other.Token, app.ID); err == nil {
		t.Fatal("removed collaborator retained access")
	}
	call("/api/apps.disconnectManager", "token", "", "")
	call("/api/apps.collaborators.list", "token", "", "app_not_managed")
	call("/api/apps.managedInstall", "token", "", "app_not_managed")
}
