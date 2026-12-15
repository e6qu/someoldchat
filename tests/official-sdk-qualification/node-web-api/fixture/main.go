package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/sameoldchat/sameoldchat/internal/api/slack"
	"github.com/sameoldchat/sameoldchat/internal/auth"
	"github.com/sameoldchat/sameoldchat/internal/blob"
	"github.com/sameoldchat/sameoldchat/internal/domain"
	"github.com/sameoldchat/sameoldchat/internal/events"
	"github.com/sameoldchat/sameoldchat/internal/secretbox"
	"github.com/sameoldchat/sameoldchat/internal/service"
	"github.com/sameoldchat/sameoldchat/internal/slackapp"
	storepkg "github.com/sameoldchat/sameoldchat/internal/store"
	"github.com/sameoldchat/sameoldchat/internal/store/memory"
	"github.com/sameoldchat/sameoldchat/internal/web"
)

func main() {
	store := memory.New()
	boltTarget, err := url.Parse("http://127.0.0.1:19090")
	if err != nil {
		panic(err)
	}
	boltProxy := httptest.NewTLSServer(httputil.NewSingleHostReverseProxy(boltTarget))
	defer boltProxy.Close()
	store.SeedWorkspace(domain.Workspace{ID: "T1", Name: "test"})
	store.SeedUser(domain.User{ID: "U1", WorkspaceID: "T1", Name: "alice", Email: "alice@example.com", Profile: domain.UserProfile{DisplayName: "alice"}})
	store.SeedUser(domain.User{ID: "U2", WorkspaceID: "T1", Name: "bob", Email: "bob@example.com"})
	store.SeedUser(domain.User{ID: "U3", WorkspaceID: "T1", Name: "carol", Email: "carol@example.com"})
	// A second organization, so the Slack Connect methods can be exercised
	// across the boundary they exist for: the host approves and the invited
	// organization accepts, and one workspace cannot tell those apart.
	store.SeedWorkspace(domain.Workspace{ID: "T2", Name: "second"})
	// A third, so the deny and decline outcomes can each be exercised without
	// colliding with the accepted invitation T2 already holds: one outstanding
	// invitation per organization per conversation is deliberate.
	store.SeedWorkspace(domain.Workspace{ID: "T3", Name: "third"})
	store.SeedUser(domain.User{ID: "U-third", WorkspaceID: "T3", Name: "erin", Email: "erin@example.com"})
	store.SeedUser(domain.User{ID: "U-external", WorkspaceID: "T2", Name: "dana", Email: "dana@example.com"})
	now := time.Now().UTC()
	newQualificationEvent := func(id domain.EventID, actorID domain.UserID, payload events.Payload) events.Event {
		event, eventErr := events.New(id, "T1", actorID, payload, now)
		if eventErr != nil {
			panic(eventErr)
		}
		return event
	}
	if err := store.SetWorkspaceRole(context.Background(), "T1", "U1", domain.WorkspaceRoleOwner,
		newQualificationEvent("qualification-owner", "U1", events.NewPayload("workspace.role_changed",
			events.String("user_id", "U1"), events.String("role", string(domain.WorkspaceRoleOwner))))); err != nil {
		panic(err)
	}
	if err := store.SetWorkspaceRole(context.Background(), "T1", "U2", domain.WorkspaceRoleAdmin,
		newQualificationEvent("qualification-admin", "U1", events.NewPayload("workspace.role_changed",
			events.String("user_id", "U2"), events.String("role", string(domain.WorkspaceRoleAdmin))))); err != nil {
		panic(err)
	}
	// The invited organization needs its own administrator: accepting is its
	// decision, not the host's.
	if err := store.SetWorkspaceRole(context.Background(), "T2", "U-external", domain.WorkspaceRoleAdmin,
		newQualificationEvent("qualification-external-admin", "U-external", events.NewPayload("workspace.role_changed",
			events.String("user_id", "U-external"), events.String("role", string(domain.WorkspaceRoleAdmin))))); err != nil {
		panic(err)
	}
	if err := store.SetWorkspaceRole(context.Background(), "T3", "U-third", domain.WorkspaceRoleAdmin,
		newQualificationEvent("qualification-third-admin", "U-third", events.NewPayload("workspace.role_changed",
			events.String("user_id", "U-third"), events.String("role", string(domain.WorkspaceRoleAdmin))))); err != nil {
		panic(err)
	}
	if err := store.CreateBot(context.Background(), domain.Bot{ID: "B1", WorkspaceID: "T1", AppID: "A1", UserID: "U1", Name: "qualification-bot", UpdatedAt: time.Now().UTC()}); err != nil {
		panic(err)
	}
	if err := store.CreateUserMigration(context.Background(), domain.UserMigration{WorkspaceID: "T1", OldID: "U1", GlobalID: "W1"},
		newQualificationEvent("qualification-migration", "U1", events.NewPayload("user.migration_created",
			events.String("old_user_id", "U1"), events.String("global_user_id", "W1")))); err != nil {
		panic(err)
	}
	appCredentialKey := bytes.Repeat([]byte("q"), 32)
	signingSecretCiphertext, err := secretbox.Seal(appCredentialKey, "app:A1:signing-secret", "qualification-signing")
	if err != nil {
		panic(err)
	}
	verificationTokenCiphertext, err := secretbox.Seal(appCredentialKey, "app:A1:verification-token", "qualification-verification")
	if err != nil {
		panic(err)
	}
	// A1 opens a legacy dialog in the Web API suite, and Slack refuses a
	// dialog whose app has no interactivity request URL to submit it to
	// (app_missing_action_url), so the manifest declares one.
	manifest := fmt.Sprintf(`{"display_information":{"name":"Qualification"},"features":{"app_home":{"home_tab_enabled":true,"messages_tab_enabled":true},"unfurl_domains":["qualification.example"]},"oauth_config":{"redirect_urls":["https://example.com/oauth"],"scopes":{"bot":["chat:write","datastore:read","datastore:write","links:read","links:write"],"user":["users:read"]}},"settings":{"event_subscriptions":{"request_url":%q,"bot_events":["reaction_added","message.channels","link_shared"]},"interactivity":{"is_enabled":true,"request_url":%q},"token_rotation_enabled":true,"is_hosted":true,"function_runtime":"slack"},"datastores":{"incidents":{"primary_key":"id","attributes":{"id":{"type":"string"},"title":{"type":"string"},"priority":{"type":"integer"}}}}}`, boltProxy.URL+"/slack/events", boltProxy.URL+"/slack/events")
	if err := store.CreateApp(context.Background(),
		domain.App{ID: "A1", DevelopmentWorkspaceID: "T1", OwnerID: "U1", Name: "Qualification", ClientID: "qualification-client", SigningSecretHash: domain.HashToken("qualification-signing"), SigningSecretCiphertext: signingSecretCiphertext, VerificationTokenHash: domain.HashToken("qualification-verification"), VerificationTokenCiphertext: verificationTokenCiphertext, ManifestVersion: 1, Distribution: "private", TokenRotationEnabled: true, CreatedAt: now, UpdatedAt: now},
		domain.AppManifestRevision{AppID: "A1", Version: 1, Manifest: manifest, CreatedBy: "U1", CreatedAt: now},
		domain.OAuthClient{ID: "qualification-client", SecretHash: domain.HashToken("qualification-secret"), AppID: "A1"},
	); err != nil {
		panic(err)
	}
	workflowSigningCiphertext, err := secretbox.Seal(appCredentialKey, "app:A3:signing-secret", "workflow-signing")
	if err != nil {
		panic(err)
	}
	workflowVerificationCiphertext, err := secretbox.Seal(appCredentialKey, "app:A3:verification-token", "workflow-verification")
	if err != nil {
		panic(err)
	}
	workflowManifest := `{"display_information":{"name":"Workflow Qualification"},"oauth_config":{"scopes":{"bot":["triggers:read","triggers:write","bookmarks:read","bookmarks:write"]}},"settings":{"function_runtime":"remote"},"functions":{"triage":{"title":"Triage","description":"Qualify current custom functions","input_parameters":{"properties":{"item":{"type":"string","title":"Item"}},"required":["item"]},"output_parameters":{"properties":{"result":{"type":"string","title":"Result"}},"required":["result"]}}}}`
	if err := store.CreateApp(context.Background(),
		domain.App{ID: "A3", DevelopmentWorkspaceID: "T1", OwnerID: "U1", Name: "Workflow Qualification", ClientID: "workflow-qualification-client", SigningSecretHash: domain.HashToken("workflow-signing"), SigningSecretCiphertext: workflowSigningCiphertext, VerificationTokenHash: domain.HashToken("workflow-verification"), VerificationTokenCiphertext: workflowVerificationCiphertext, ManifestVersion: 1, Distribution: "private", CreatedAt: now, UpdatedAt: now},
		domain.AppManifestRevision{AppID: "A3", Version: 1, Manifest: workflowManifest, CreatedBy: "U1", CreatedAt: now},
		domain.OAuthClient{ID: "workflow-qualification-client", SecretHash: domain.HashToken("workflow-secret"), AppID: "A3"},
	); err != nil {
		panic(err)
	}
	if err := store.CreateAppInstallation(context.Background(), domain.AppInstallation{AppID: "A3", WorkspaceID: "T1", Enabled: true, CreatedAt: now}); err != nil {
		panic(err)
	}
	if err := store.CreateBot(context.Background(), domain.Bot{ID: "B3", WorkspaceID: "T1", AppID: "A3", UserID: "U1", Name: "workflow-qualification-bot", UpdatedAt: now}); err != nil {
		panic(err)
	}
	interactionSigningCiphertext, err := secretbox.Seal(appCredentialKey, "app:A2:signing-secret", "interaction-signing")
	if err != nil {
		panic(err)
	}
	interactionVerificationCiphertext, err := secretbox.Seal(appCredentialKey, "app:A2:verification-token", "interaction-verification")
	if err != nil {
		panic(err)
	}
	interactionManifest := `{"display_information":{"name":"Socket Qualification"},"features":{"slash_commands":[{"command":"/sdk-deploy","description":"Exercise Socket Mode slash commands","usage_hint":"owner channel runbook","should_escape":true}],"shortcuts":[{"name":"Create SDK deployment","callback_id":"create_sdk_deployment","description":"Exercise a global shortcut","type":"global"}]},"oauth_config":{"scopes":{"bot":["chat:write","commands"]}},"settings":{"socket_mode_enabled":true,"interactivity":{"is_enabled":true}}}`
	if err := store.CreateApp(context.Background(),
		domain.App{ID: "A2", DevelopmentWorkspaceID: "T1", OwnerID: "U1", Name: "Socket Qualification", ClientID: "interaction-client", SigningSecretHash: domain.HashToken("interaction-signing"), SigningSecretCiphertext: interactionSigningCiphertext, VerificationTokenHash: domain.HashToken("interaction-verification"), VerificationTokenCiphertext: interactionVerificationCiphertext, ManifestVersion: 1, Distribution: "private", SocketModeEnabled: true, CreatedAt: now, UpdatedAt: now},
		domain.AppManifestRevision{AppID: "A2", Version: 1, Manifest: interactionManifest, CreatedBy: "U1", CreatedAt: now},
		domain.OAuthClient{ID: "interaction-client", SecretHash: domain.HashToken("interaction-secret"), AppID: "A2"},
	); err != nil {
		panic(err)
	}
	if err := store.CreateBot(context.Background(), domain.Bot{ID: "B2", WorkspaceID: "T1", AppID: "A2", UserID: "U1", Name: "interaction-bot", UpdatedAt: now}); err != nil {
		panic(err)
	}
	// An app the OAuth walks install from nothing: no bot, no installation,
	// one redirect URL, so an install may name it or leave it implied.
	installSigningCiphertext, err := secretbox.Seal(appCredentialKey, "app:A4:signing-secret", "install-signing")
	if err != nil {
		panic(err)
	}
	installVerificationCiphertext, err := secretbox.Seal(appCredentialKey, "app:A4:verification-token", "install-verification")
	if err != nil {
		panic(err)
	}
	installManifest := `{"display_information":{"name":"Install Qualification"},"oauth_config":{"redirect_urls":["https://example.com/install"],"scopes":{"bot":["chat:write","incoming-webhook"],"user":["search:read","openid","email","profile"]}}}`
	if err := store.CreateApp(context.Background(),
		domain.App{ID: "A4", DevelopmentWorkspaceID: "T1", OwnerID: "U1", Name: "Install Qualification", ClientID: "install-client", SigningSecretHash: domain.HashToken("install-signing"), SigningSecretCiphertext: installSigningCiphertext, VerificationTokenHash: domain.HashToken("install-verification"), VerificationTokenCiphertext: installVerificationCiphertext, ManifestVersion: 1, Distribution: "private", CreatedAt: now, UpdatedAt: now},
		domain.AppManifestRevision{AppID: "A4", Version: 1, Manifest: installManifest, CreatedBy: "U1", CreatedAt: now},
		domain.OAuthClient{ID: "install-client", SecretHash: domain.HashToken("install-secret"), AppID: "A4"},
	); err != nil {
		panic(err)
	}
	for _, code := range []string{"qualification-code", "qualification-v2-code", "qualification-v2-user-code", "qualification-token-code", "qualification-openid-code"} {
		scopes := auth.AllScopes()
		if code == "qualification-openid-code" {
			scopes = append(scopes, "openid")
		}
		grant := domain.OAuthCode{Code: code, ClientID: "qualification-client", WorkspaceID: "T1", UserID: "U1", Scopes: scopes, UserScopes: scopes, RedirectURI: "https://example.com/oauth"}
		if code == "qualification-v2-code" {
			grant.BotID = "B1"
			grant.BotUserID = "U1"
			grant.BotScopes = scopes
		}
		if err := store.CreateOAuthCode(context.Background(), grant); err != nil {
			panic(err)
		}
	}
	store.SeedToken(context.Background(), "xoxb-test", domain.TokenRecord{WorkspaceID: "T1", UserID: "U1", AppID: "A1", BotID: "B1", TokenType: "bot", Scopes: auth.AllScopes()})
	store.SeedToken(context.Background(), "xoxb-workflow-qualification", domain.TokenRecord{WorkspaceID: "T1", UserID: "U1", AppID: "A3", BotID: "B3", TokenType: "bot", Scopes: auth.AllScopes()})
	store.SeedToken(context.Background(), "xoxp-user-qualification", domain.TokenRecord{WorkspaceID: "T1", UserID: "U1", AppID: "A1", TokenType: "user", Scopes: auth.AllScopes()})
	// U1 also backs the apps' bots. Qualify reminders with a human
	// recipient and just the scopes the reminder methods require.
	store.SeedToken(context.Background(), "xoxp-reminder-qualification", domain.TokenRecord{WorkspaceID: "T1", UserID: "U3", AppID: "A1", TokenType: "user", Scopes: []string{string(auth.ScopeRemindersRead), string(auth.ScopeRemindersWrite)}})
	// Admin methods are a user-token surface: Slack grants admin scopes to an
	// administrator's user token only. U1 is the workspace owner.
	store.SeedToken(context.Background(), "xoxp-admin-qualification", domain.TokenRecord{WorkspaceID: "T1", UserID: "U1", AppID: "A1", TokenType: "user", Scopes: auth.AllScopes()})
	store.SeedToken(context.Background(), "xoxb-qualification-legacy", domain.TokenRecord{WorkspaceID: "T1", UserID: "U1", AppID: "A1", BotID: "B1", TokenType: "bot", Scopes: []string{"chat:write"}})
	// The invited organization's own credential. Slack Connect acceptance is
	// its decision, so exercising it through the host's token would prove the
	// opposite of what CONNECT-02 asks for.
	store.SeedToken(context.Background(), "xoxb-external-org", domain.TokenRecord{WorkspaceID: "T2", UserID: "U-external", AppID: "A1", TokenType: "user", Scopes: auth.AllScopes()})
	store.SeedToken(context.Background(), "xoxb-third-org", domain.TokenRecord{WorkspaceID: "T3", UserID: "U-third", AppID: "A1", TokenType: "user", Scopes: auth.AllScopes()})
	if err := store.CreateAppConfigurationToken(context.Background(), "xoxe.xoxp-qualification", "xoxe-qualification", domain.AppConfigurationToken{WorkspaceID: "T1", UserID: "U1", ExpiresAt: time.Now().UTC().Add(12 * time.Hour)}); err != nil {
		panic(err)
	}
	// A request the walk withdraws. Cancelling applies only to a request nobody
	// has decided, so the walk needs one that is really open.
	// Both records are the ones the service writes for these facts, built
	// through the typed constructor. They used to be hand-written with a bare
	// identifier as the payload (and an invented topic for the credential),
	// which every event stream then reported as an undeliverable malformed
	// record on each qualification run.
	requested, err := events.New("evt-app-request-sdk", "T1", "U1", events.NewPayload("app.requested", events.String("app_id", "request:Rq-sdk"), events.String("app_request_id", "Rq-sdk")), now)
	if err != nil {
		panic(err)
	}
	if err := store.SetAppApproval(context.Background(), "T1", "request:Rq-sdk", "Rq-sdk", domain.AppApprovalRequested, now, requested); err != nil {
		panic(err)
	}
	// An external credential for the walk to read and revoke. The ciphertext is
	// here so the walk can prove the secret does not come back out.
	connected, err := events.New("evt-external-qualification", "T1", "U1", events.NewPayload("app.external_token_connected", events.String("app_id", "A1"), events.String("provider_name", "example")), now)
	if err != nil {
		panic(err)
	}
	if err := store.SetExternalAuthToken(context.Background(), domain.ExternalAuthToken{
		ID: "Et-qualification", AppID: "A1", WorkspaceID: "T1", UserID: "U1", Provider: "example",
		Ciphertext: "sealed-qualification", ExpiresAt: now.Add(12 * time.Hour), CreatedAt: now,
	}, connected); err != nil {
		panic(err)
	}
	for _, candidate := range []struct {
		suffix string
		appID  domain.AppID
	}{
		{suffix: "node", appID: "AUNODE"},
		{suffix: "python", appID: "AUPYTHON"},
		{suffix: "java", appID: "AUJAVA"},
	} {
		clientID := "uninstall-" + candidate.suffix
		if err := store.CreateOAuthClient(context.Background(), domain.OAuthClient{ID: clientID, SecretHash: domain.HashToken("uninstall-secret"), AppID: candidate.appID}); err != nil {
			panic(err)
		}
		store.SeedToken(context.Background(), "xoxp-uninstall-"+candidate.suffix, domain.TokenRecord{WorkspaceID: "T1", UserID: "U1", AppID: candidate.appID, TokenType: "user", Scopes: auth.AllScopes()})
		if err := store.CreateAppInstallation(context.Background(), domain.AppInstallation{AppID: candidate.appID, WorkspaceID: "T1", Enabled: true, CreatedAt: time.Now().UTC()}); err != nil {
			panic(err)
		}
	}
	// ARESTRICT exists so the walk can restrict an app without restricting the
	// one it is authenticated as. Restricting an app uninstalls it and revokes
	// its credentials, so restricting A1 would revoke the walk's own token —
	// which is a real outcome, not one worth spending the rest of the walk on.
	if err := store.CreateAppInstallation(context.Background(), domain.AppInstallation{AppID: "ARESTRICT", WorkspaceID: "T1", Enabled: true, CreatedAt: time.Now().UTC()}); err != nil {
		panic(err)
	}
	store.SeedToken(context.Background(), "xoxb-restricted-app", domain.TokenRecord{WorkspaceID: "T1", UserID: "U1", AppID: "ARESTRICT", TokenType: "bot", Scopes: auth.AllScopes()})
	store.SeedAppToken(context.Background(), "xapp-test", domain.AppTokenRecord{AppID: "A1", Scopes: []string{string(auth.ScopeConnectionsWrite), string(auth.ScopeAuthorizationsRead)}})
	store.SeedAppToken(context.Background(), "xapp-interactions", domain.AppTokenRecord{AppID: "A2", Scopes: []string{string(auth.ScopeConnectionsWrite)}})
	if err := store.CreateAppInstallation(context.Background(), domain.AppInstallation{AppID: "A1", WorkspaceID: "T1", Enabled: true, CreatedAt: time.Now().UTC()}); err != nil {
		panic(err)
	}
	if err := store.CreateAppInstallation(context.Background(), domain.AppInstallation{AppID: "A2", WorkspaceID: "T1", Enabled: true, CreatedAt: time.Now().UTC()}); err != nil {
		panic(err)
	}
	if err := store.SeedSession(context.Background(), "qualification-session", domain.SessionRecord{WorkspaceID: "T1", UserID: "U2", ExpiresAt: time.Now().UTC().Add(time.Hour)}); err != nil {
		panic(err)
	}
	store.SeedConversation(domain.Conversation{ID: "C1", WorkspaceID: "T1", Name: "general"})
	store.SeedConversation(domain.Conversation{ID: "C2", WorkspaceID: "T1", Name: "lifecycle"})
	// A channel of its own for retention: C2 is archived and converted by
	// earlier steps in the walk, and a retention assertion should fail because
	// retention is wrong, not because an unrelated step moved its channel.
	store.SeedConversation(domain.Conversation{ID: "C-retention", WorkspaceID: "T1", Name: "retention"})
	store.SeedConversationMember("C1", "U1")
	blobRoot, err := os.MkdirTemp("", "sameoldchat-sdk-files-")
	if err != nil {
		panic(err)
	}
	defer os.RemoveAll(blobRoot)
	blobs, err := blob.NewFilesystem(blobRoot, 1<<20)
	if err != nil {
		panic(err)
	}
	// The fixture is reached on one address, which is its public URL: the Web
	// API and every event payload build their absolute URLs on it, as a
	// deployment's -auth-public-url makes them.
	messages := service.Messages{Store: store, Blob: blobs, AppCredentialKey: appCredentialKey, PublicURL: fixturePublicURL}
	qualificationWorkflow := domain.WorkflowDefinition{
		ID: "WfQualification", WorkspaceID: "T1", AppID: "A3", OwnerID: "U1", CallbackID: "qualification-workflow",
		Title: "Qualification workflow", InputSchema: `{}`, Steps: `[{"function_id":"triage","title":"Triage"}]`,
		Status: domain.WorkflowPublished, Version: 1, PublishedVersion: 1, CreatedAt: now, UpdatedAt: now,
	}
	if err := store.CreateWorkflow(context.Background(), qualificationWorkflow,
		newQualificationEvent("qualification-workflow", "U1", events.NewPayload("workflow.created",
			events.String("workflow_id", string(qualificationWorkflow.ID)), events.String("app_id", "A3")))); err != nil {
		panic(err)
	}
	qualificationTrigger := domain.WorkflowTrigger{
		ID: "FtQualification", WorkflowID: qualificationWorkflow.ID, WorkspaceID: "T1", AppID: "A3",
		Title: "Run qualification", Type: "link", Config: `{}`, Enabled: true, Version: 1, CreatedAt: now, UpdatedAt: now,
	}
	if err := store.SetWorkflowTrigger(context.Background(), qualificationTrigger,
		newQualificationEvent("qualification-trigger", "U1", events.NewPayload("workflow.trigger_created",
			events.String("workflow_id", string(qualificationWorkflow.ID)), events.String("trigger_id", string(qualificationTrigger.ID))))); err != nil {
		panic(err)
	}
	qualificationRun := domain.WorkflowRun{
		ID: "WxQualification", WorkflowID: qualificationWorkflow.ID, WorkflowVersion: 1, TriggerID: qualificationTrigger.ID,
		WorkspaceID: "T1", AppID: "A3", ActorID: "U1", ConversationID: "C1",
		Status: domain.WorkflowRunRunning, Inputs: `{"item":"SDK qualification"}`, Outputs: `{}`, CreatedAt: now, UpdatedAt: now,
	}
	qualificationExecution := domain.WorkflowStep{
		ID: "FxQualification", WorkflowRunID: qualificationRun.ID, WorkspaceID: "T1", AppID: "A3", UserID: "U1",
		FunctionID: "FnB4D6AFBF12045549", EditID: "triage", Status: domain.WorkflowStepExecuting,
		Inputs: qualificationRun.Inputs, Outputs: `{}`, CreatedAt: now, UpdatedAt: now,
	}
	if err := store.CreateWorkflowRun(context.Background(), qualificationRun, &qualificationExecution, []events.Event{
		newQualificationEvent("qualification-workflow-run", "U1", events.NewPayload("workflow.run_started",
			events.String("workflow_id", string(qualificationWorkflow.ID)), events.String("workflow_run_id", string(qualificationRun.ID)))),
	}); err != nil {
		panic(err)
	}
	failingRun := qualificationRun
	failingRun.ID = "WxQualificationError"
	failingRun.IdempotencyKey = "qualification-error"
	failingExecution := qualificationExecution
	failingExecution.ID = "FxQualificationError"
	failingExecution.WorkflowRunID = failingRun.ID
	if err := store.CreateWorkflowRun(context.Background(), failingRun, &failingExecution, []events.Event{
		newQualificationEvent("qualification-workflow-run-error", "U1", events.NewPayload("workflow.run_started",
			events.String("workflow_id", string(qualificationWorkflow.ID)), events.String("workflow_run_id", string(failingRun.ID)))),
	}); err != nil {
		panic(err)
	}
	if _, err := messages.Post(context.Background(), "T1", "U1", "C1", "socket qualification event", "", "socket-qualification"); err != nil {
		panic(err)
	}
	for _, trigger := range []string{"qualification-dialog-trigger", "qualification-open-trigger", "qualification-push-trigger"} {
		if err := store.CreateAppTrigger(context.Background(), domain.AppTrigger{
			TokenHash: domain.HashToken(trigger), AppID: "A1", WorkspaceID: "T1", UserID: "U1",
			CreatedAt: now, ExpiresAt: now.Add(time.Hour),
		}); err != nil {
			panic(err)
		}
	}
	modalTrigger := "qualification-modal-trigger"
	if err := store.CreateAppTrigger(context.Background(), domain.AppTrigger{
		TokenHash: domain.HashToken(modalTrigger), AppID: "A2", WorkspaceID: "T1", UserID: "U1",
		CreatedAt: now, ExpiresAt: now.Add(time.Hour),
	}); err != nil {
		panic(err)
	}
	qualificationModal, err := messages.OpenView(context.Background(), "T1", "U1", "A2", modalTrigger,
		`{"type":"modal","title":{"type":"plain_text","text":"SDK modal"},"submit":{"type":"plain_text","text":"Save"},"blocks":[{"type":"input","block_id":"release_name","label":{"type":"plain_text","text":"Release name"},"element":{"type":"plain_text_input","action_id":"name"}}]}`, "")
	if err != nil {
		panic(err)
	}
	interactionBlocks := `[{"type":"actions","block_id":"qualification","elements":[{"type":"button","action_id":"open_build","text":{"type":"plain_text","text":"Open build"},"value":"842"}]}]`
	interactionMessage, err := messages.PostWithBlocksAndAttachments(context.Background(), "T1", "U1", "C1", "SDK deployment", interactionBlocks, "", "", "", "A2")
	if err != nil {
		panic(err)
	}
	optionBlocks := `[{"type":"actions","block_id":"project","elements":[{"type":"external_select","action_id":"project_select","placeholder":{"type":"plain_text","text":"Find a project"},"min_query_length":2}]}]`
	optionMessage, err := messages.PostWithBlocksAndAttachments(context.Background(), "T1", "U1", "C1", "Choose a project", optionBlocks, "", "", "", "A2")
	if err != nil {
		panic(err)
	}
	qualificationFile, err := messages.UploadFile(context.Background(), "T1", "U1", "qualification.txt", "qualification file", "text/plain", "", int64(len("qualification file")), strings.NewReader("qualification file"))
	if err != nil {
		panic(err)
	}
	store.SeedFileComment(domain.FileComment{ID: "FC1", File: qualificationFile.ID, WorkspaceID: "T1", UserID: "U1", Text: "qualification comment", CreatedAt: time.Now().UTC()})
	// AFN is a Bolt app built on a remote custom function: function_executed
	// and its interactions reach Bolt on the same signed HTTP endpoint as A1's
	// events (it shares A1's signing secret, since one Bolt App verifies
	// both), and the workflow below runs its "approval" function.
	functionSigningCiphertext, err := secretbox.Seal(appCredentialKey, "app:AFN:signing-secret", "qualification-signing")
	if err != nil {
		panic(err)
	}
	functionVerificationCiphertext, err := secretbox.Seal(appCredentialKey, "app:AFN:verification-token", "qualification-verification")
	if err != nil {
		panic(err)
	}
	functionManifest := fmt.Sprintf(`{"display_information":{"name":"Function Qualification"},"oauth_config":{"scopes":{"bot":["chat:write"]}},"settings":{"event_subscriptions":{"request_url":%q},"interactivity":{"is_enabled":true,"request_url":%q},"function_runtime":"remote"},"functions":{"approval":{"title":"Approval","description":"Asks a member to approve a ticket","input_parameters":{"properties":{"ticket":{"type":"string","title":"Ticket"}},"required":["ticket"]},"output_parameters":{"properties":{"decision":{"type":"string","title":"Decision"}},"required":["decision"]}}}}`, boltProxy.URL+"/slack/events", boltProxy.URL+"/slack/events")
	if err := store.CreateApp(context.Background(),
		domain.App{ID: "AFN", DevelopmentWorkspaceID: "T1", OwnerID: "U1", Name: "Function Qualification", ClientID: "function-qualification-client", SigningSecretHash: domain.HashToken("qualification-signing"), SigningSecretCiphertext: functionSigningCiphertext, VerificationTokenHash: domain.HashToken("qualification-verification"), VerificationTokenCiphertext: functionVerificationCiphertext, ManifestVersion: 1, Distribution: "private", CreatedAt: now, UpdatedAt: now},
		domain.AppManifestRevision{AppID: "AFN", Version: 1, Manifest: functionManifest, CreatedBy: "U1", CreatedAt: now},
		domain.OAuthClient{ID: "function-qualification-client", SecretHash: domain.HashToken("function-secret"), AppID: "AFN"},
	); err != nil {
		panic(err)
	}
	if err := store.CreateAppInstallation(context.Background(), domain.AppInstallation{AppID: "AFN", WorkspaceID: "T1", Enabled: true, CreatedAt: now}); err != nil {
		panic(err)
	}
	if err := store.CreateBot(context.Background(), domain.Bot{ID: "BFN", WorkspaceID: "T1", AppID: "AFN", UserID: "U1", Name: "function-qualification-bot", UpdatedAt: now}); err != nil {
		panic(err)
	}
	store.SeedToken(context.Background(), "xoxb-function-qualification", domain.TokenRecord{WorkspaceID: "T1", UserID: "U1", AppID: "AFN", BotID: "BFN", TokenType: "bot", Scopes: []string{"chat:write"}})
	functionWorkflow := domain.WorkflowDefinition{
		ID: "WfFunctionQualification", WorkspaceID: "T1", AppID: "AFN", OwnerID: "U1", CallbackID: "function-qualification-workflow",
		Title: "Function qualification", InputSchema: `{}`, Steps: `[{"function_id":"approval","title":"Approval","input_mapping":{"ticket":"INC-42"}}]`,
		Status: domain.WorkflowPublished, Version: 1, PublishedVersion: 1, CreatedAt: now, UpdatedAt: now,
	}
	if err := store.CreateWorkflow(context.Background(), functionWorkflow,
		newQualificationEvent("qualification-function-workflow", "U1", events.NewPayload("workflow.created",
			events.String("workflow_id", string(functionWorkflow.ID)), events.String("app_id", "AFN")))); err != nil {
		panic(err)
	}
	if err := store.SetWorkflowTrigger(context.Background(), domain.WorkflowTrigger{
		ID: "FtFunctionQualification", WorkflowID: functionWorkflow.ID, WorkspaceID: "T1", AppID: "AFN",
		Title: "Run function qualification", Type: "link", Config: `{}`, Enabled: true, Version: 1, CreatedAt: now, UpdatedAt: now,
	}, newQualificationEvent("qualification-function-trigger", "U1", events.NewPayload("workflow.trigger_created",
		events.String("workflow_id", string(functionWorkflow.ID)), events.String("trigger_id", "FtFunctionQualification")))); err != nil {
		panic(err)
	}
	authenticator, err := auth.NewStored(store)
	if err != nil {
		panic(err)
	}
	responses := &qualificationResponseSink{messages: messages, values: make(map[string]string), recorded: make(chan struct{})}
	appAuthenticator, err := auth.NewAppStored(store)
	if err != nil {
		panic(err)
	}
	mux := http.NewServeMux()
	// The Slack surface — Web API, Socket Mode and RTM — is mounted by the
	// same composition cmd/server uses, so what qualifies here is the
	// production wiring. No Socket Mode host is configured: connection URLs
	// follow the origin each SDK called apps.connections.open on, exactly as
	// they do in a deployment that sets none. The rate limiter is mounted as
	// in production: registering without one once hid that the limited
	// registration left every route outside /api/ — the files_upload_v2
	// upload URL among them — answering 404 by default.
	if err := slack.Mount(mux, slack.Surface{
		Messages: messages, Authenticator: authenticator, AppAuthenticator: appAuthenticator, Responses: responses,
		Limiter: slack.NewRateLimiter(), PublicURL: fixturePublicURL,
	}); err != nil {
		panic(err)
	}
	// Sign in with Slack's discovery document and key set are the web
	// handler's, mounted as cmd/server mounts them, so a relying party in a
	// suite discovers this fixture and verifies its ID tokens the way it
	// would a deployment's.
	browserAuthenticator, err := auth.NewBrowser(store)
	if err != nil {
		panic(err)
	}
	webHandler, err := web.NewHandler(messages, browserAuthenticator, store, "C1", "")
	if err != nil {
		panic(err)
	}
	if err := webHandler.SetPublicURL(fixturePublicURL); err != nil {
		panic(err)
	}
	webMux := http.NewServeMux()
	webHandler.Register(webMux)
	mux.Handle("GET /.well-known/openid-configuration", webMux)
	mux.Handle("GET /openid/connect/keys", webMux)
	mux.HandleFunc("GET /qualification/ready", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	// The consent stand-in for the OAuth walks. The browser consent page is
	// qualified by the browser suite; this answers the authorize URL an SDK
	// generates by approving it as U1 through the same service call the
	// page's approval makes, and redirects the way the page does.
	mux.HandleFunc("GET /qualification/authorize", func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		split := func(value string) []string {
			var scopes []string
			for _, scope := range strings.Split(value, ",") {
				if scope = strings.TrimSpace(scope); scope != "" {
					scopes = append(scopes, scope)
				}
			}
			return scopes
		}
		authorization, err := messages.AuthorizeOAuth(r.Context(), domain.OAuthAuthorizationRequest{
			ClientID: query.Get("client_id"), WorkspaceID: "T1", UserID: "U1", RedirectURI: query.Get("redirect_uri"),
			// Simulate the installer's channel selection for webhook consent.
			IncomingWebhookChannel: "C1",
			BotScopes:              split(query.Get("scope")), UserScopes: split(query.Get("user_scope")), State: query.Get("state"),
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		target, err := url.Parse(authorization.RedirectURI)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		values := target.Query()
		values.Set("code", authorization.Code)
		values.Set("state", authorization.State)
		target.RawQuery = values.Encode()
		http.Redirect(w, r, target.String(), http.StatusFound)
	})
	// The consent stand-in for Sign in with Slack: the request shape
	// /openid/connect/authorize takes, approved as U1. The browser suite
	// qualifies the page itself.
	mux.HandleFunc("GET /qualification/openid/authorize", func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		scopes := strings.FieldsFunc(query.Get("scope"), func(r rune) bool { return r == ',' || r == ' ' })
		if query.Get("response_type") != "code" || !slices.Contains(scopes, "openid") {
			http.Error(w, "a Sign in with Slack request asks for the openid scope and a code", http.StatusBadRequest)
			return
		}
		authorization, err := messages.AuthorizeOAuth(r.Context(), domain.OAuthAuthorizationRequest{
			ClientID: query.Get("client_id"), WorkspaceID: "T1", UserID: "U1", RedirectURI: query.Get("redirect_uri"),
			UserScopes: scopes, State: query.Get("state"), Nonce: query.Get("nonce"),
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		target, err := url.Parse(authorization.RedirectURI)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		values := target.Query()
		values.Set("code", authorization.Code)
		values.Set("state", authorization.State)
		target.RawQuery = values.Encode()
		http.Redirect(w, r, target.String(), http.StatusFound)
	})
	mux.HandleFunc("GET /qualification/event-context", func(w http.ResponseWriter, r *http.Request) {
		records, err := messages.ListAppEventsAfter(r.Context(), "A1", 0, 1)
		if err != nil || len(records) != 1 {
			http.Error(w, "qualification event is unavailable", http.StatusServiceUnavailable)
			return
		}
		value, err := events.EventContext("A1", records[0], records[0].Event.ID)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, value)
	})
	mux.HandleFunc("GET /qualification/socket-mode-response", func(w http.ResponseWriter, r *http.Request) {
		envelopeID := r.URL.Query().Get("envelope_id")
		payload, ok := responses.wait(r.Context(), envelopeID, 3*time.Second)
		if !ok {
			http.Error(w, "response not recorded", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(payload))
	})
	mux.HandleFunc("POST /qualification/socket-slash", func(w http.ResponseWriter, r *http.Request) {
		if err := messages.DispatchSlashCommand(r.Context(), "T1", "U1", "C1", "", "/sdk-deploy", "ask @alice in #general https://example.com/runbook", "http://127.0.0.1:18080"); err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /qualification/socket-block", func(w http.ResponseWriter, r *http.Request) {
		if err := messages.DispatchBlockAction(r.Context(), "T1", "U1", domain.AppBlockAction{
			MessageID: interactionMessage.ID, BlockID: "qualification", ActionID: "open_build", Type: "button", Value: "842",
		}, "http://127.0.0.1:18080"); err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /qualification/socket-options", func(w http.ResponseWriter, r *http.Request) {
		options, err := messages.LoadAppOptions(r.Context(), "T1", "U1", "C1", domain.AppOptionQuery{
			AppID: "A2", MessageID: optionMessage.ID, BlockID: "project", ActionID: "project_select", Value: "prod",
		}, "http://127.0.0.1:18080")
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(options); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	})
	mux.HandleFunc("POST /qualification/socket-shortcut", func(w http.ResponseWriter, r *http.Request) {
		if err := messages.DispatchAppShortcut(r.Context(), "T1", "U1", "C1", "A2", "create_sdk_deployment", "", "http://127.0.0.1:18080"); err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /qualification/socket-modal", func(w http.ResponseWriter, r *http.Request) {
		value := strings.TrimSpace(r.URL.Query().Get("value"))
		if value == "" {
			http.Error(w, "value is required", http.StatusBadRequest)
			return
		}
		state, err := json.Marshal(map[string]any{"values": map[string]any{
			"release_name": map[string]any{"name": map[string]any{"type": "plain_text_input", "value": value}},
		}})
		if err == nil {
			_, err = messages.SubmitView(r.Context(), "T1", "U1", "C1", qualificationModal.ID, string(state), "http://127.0.0.1:18080")
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /qualification/interaction-state", func(w http.ResponseWriter, r *http.Request) {
		ephemeral, err := messages.ListEphemeralMessages(r.Context(), "T1", "U1", "C1", 100)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		current, err := store.GetMessage(r.Context(), interactionMessage.ID)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		modal, modalErr := messages.CurrentModalView(r.Context(), "T1", "U1")
		modalOpen := modalErr == nil
		if modalErr != nil && !errors.Is(modalErr, storepkg.ErrNotFound) {
			http.Error(w, modalErr.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{
			"ephemeral_count": len(ephemeral),
			"ephemeral_text": func() string {
				if len(ephemeral) == 0 {
					return ""
				}
				return ephemeral[len(ephemeral)-1].Text
			}(),
			"message_text": current.Text,
			"modal_open":   modalOpen,
			"modal_errors": func() map[string]string {
				if !modalOpen {
					return nil
				}
				return modal.Errors
			}(),
			"modal_state": func() string {
				if !modalOpen {
					return ""
				}
				return modal.State
			}(),
		}); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	})
	// deliverToBolt drains the journal to the Bolt app through the production
	// Events API processor: projection, subscription filtering and signing.
	deliverToBolt := func(ctx context.Context) error {
		processor := slackapp.EventProcessor{Store: store, AppCredentialKey: appCredentialKey, Owner: "qualification-bolt", Lease: time.Minute, Client: boltProxy.Client()}
		for index := 0; index < 32; index++ {
			count, cycleErr := processor.RunOnce(ctx)
			// A malformed historical producer record is acknowledged so it
			// cannot block the app forever and is returned as an operator
			// warning. Continue only when that acknowledgement made progress;
			// an error with no progress is an actual delivery outage.
			if cycleErr != nil && count == 0 {
				return cycleErr
			}
			if count == 0 {
				return nil
			}
		}
		return nil
	}
	mux.HandleFunc("POST /qualification/bolt-event", func(w http.ResponseWriter, r *http.Request) {
		event, err := events.New("qualification-bolt-event", "T1", "U1", events.NewPayload("reaction.added",
			events.String("channel_id", "C1"),
			events.String("user_id", "U1"),
			events.String("reaction", "wave"),
			events.String("ts", "3.000000"),
		), time.Unix(3, 0).UTC())
		if err == nil {
			err = store.AppendEvent(r.Context(), event)
		}
		if err == nil {
			err = deliverToBolt(r.Context())
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	// The link_shared round trip starts from a message the Bolt app posts
	// through the Web API, so the event is the one the real producer
	// journals, not one the fixture builds.
	mux.HandleFunc("POST /qualification/bolt-deliver", func(w http.ResponseWriter, r *http.Request) {
		if err := deliverToBolt(r.Context()); err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	// The custom-step round trip: a member runs the workflow, Bolt receives
	// function_executed, posts a button with the execution-scoped token, a
	// member clicks it, and Bolt's complete() finishes the execution.
	functionInteractions := messages
	functionInteractions.AppHTTPClient = boltProxy.Client()
	mux.HandleFunc("POST /qualification/bolt-function", func(w http.ResponseWriter, r *http.Request) {
		run, err := messages.RunWorkflow(r.Context(), "T1", "U1", "FtFunctionQualification", "C1", `{}`, "")
		if err == nil {
			err = deliverToBolt(r.Context())
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		steps, err := store.ListWorkflowRunSteps(r.Context(), "T1", run.ID)
		if err != nil || len(steps) != 1 {
			http.Error(w, fmt.Sprintf("function run steps=%d err=%v", len(steps), err), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"function_execution_id": string(steps[0].ID)})
	})
	mux.HandleFunc("POST /qualification/bolt-function-click", func(w http.ResponseWriter, r *http.Request) {
		created, err := domain.ParseMessageTimestamp(domain.MessageTimestamp(r.URL.Query().Get("ts")))
		if err != nil {
			http.Error(w, "ts is required", http.StatusBadRequest)
			return
		}
		message, err := store.GetMessageByCreatedAt(r.Context(), "C1", created)
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		if err := functionInteractions.DispatchBlockAction(r.Context(), "T1", "U1", domain.AppBlockAction{
			MessageID: message.ID, BlockID: "approval", ActionID: "approve_ticket", Type: "button", Value: "approve",
		}, fixturePublicURL); err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /qualification/bolt-function-state", func(w http.ResponseWriter, r *http.Request) {
		execution := domain.WorkflowStepID(r.URL.Query().Get("function_execution_id"))
		step, err := store.GetWorkflowStep(r.Context(), "T1", execution)
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		state := map[string]string{"status": string(step.Status), "outputs": step.Outputs}
		if created, parseErr := domain.ParseMessageTimestamp(domain.MessageTimestamp(r.URL.Query().Get("ts"))); parseErr == nil {
			if message, messageErr := store.GetMessageByCreatedAt(r.Context(), "C1", created); messageErr == nil {
				state["message_function_execution_id"] = string(message.FunctionExecution())
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(state)
	})
	serverHandler, err := newSDKMethodRecorder(mux, os.Getenv("SAMEOLDCHAT_SDK_COVERAGE_LOG"))
	if err != nil {
		panic(err)
	}
	server := &http.Server{Addr: strings.TrimPrefix(fixturePublicURL, "http://"), Handler: serverHandler}
	go func() {
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			panic(err)
		}
	}()
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	<-signals
	if err := server.Shutdown(context.Background()); err != nil {
		panic(err)
	}
}

type sdkMethodRecorder struct {
	next http.Handler
	path string
	mu   sync.Mutex
}

func newSDKMethodRecorder(next http.Handler, path string) (http.Handler, error) {
	if next == nil {
		return nil, errors.New("SDK method recorder requires an HTTP handler")
	}
	path = strings.TrimSpace(path)
	if path == "" {
		return next, nil
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open SDK coverage log: %w", err)
	}
	if err := file.Close(); err != nil {
		return nil, fmt.Errorf("close SDK coverage log: %w", err)
	}
	return &sdkMethodRecorder{next: next, path: path}, nil
}

func (r *sdkMethodRecorder) ServeHTTP(w http.ResponseWriter, request *http.Request) {
	if method, ok := strings.CutPrefix(request.URL.Path, "/api/"); ok && method != "" && !strings.Contains(method, "/") {
		r.mu.Lock()
		file, err := os.OpenFile(r.path, os.O_APPEND|os.O_WRONLY, 0o600)
		if err == nil {
			_, err = fmt.Fprintln(file, method)
			err = errors.Join(err, file.Close())
		}
		r.mu.Unlock()
		if err != nil {
			http.Error(w, "record SDK method coverage", http.StatusInternalServerError)
			return
		}
	}
	r.next.ServeHTTP(w, request)
}

type qualificationResponseSink struct {
	messages service.Messages
	mu       sync.Mutex
	values   map[string]string
	// recorded is closed, and replaced, whenever a response is recorded.
	recorded chan struct{}
}

func (s *qualificationResponseSink) HandleSocketModeResponse(ctx context.Context, appID domain.AppID, envelopeID string, payload []byte) error {
	if err := s.messages.HandleSocketModeResponse(ctx, appID, envelopeID, payload); err != nil {
		return err
	}
	s.mu.Lock()
	s.values[envelopeID] = string(payload)
	close(s.recorded)
	s.recorded = make(chan struct{})
	s.mu.Unlock()
	return nil
}

// wait returns the response recorded for an envelope, waiting up to timeout
// for it. A client's acknowledgement travels over its socket while the suite
// asks for it over HTTP, so the question can arrive first; answering 404 then
// made the Socket Mode suites fail on the race, not on the contract.
func (s *qualificationResponseSink) wait(ctx context.Context, envelopeID string, timeout time.Duration) (string, bool) {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		s.mu.Lock()
		payload, ok := s.values[envelopeID]
		recorded := s.recorded
		s.mu.Unlock()
		if ok {
			return payload, true
		}
		select {
		case <-recorded:
		case <-deadline.C:
			return "", false
		case <-ctx.Done():
			return "", false
		}
	}
}

// fixturePublicURL is the one address every qualification suite reaches the
// fixture on.
const fixturePublicURL = "http://127.0.0.1:18080"
