package memory

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sameoldchat/sameoldchat/internal/domain"
	"github.com/sameoldchat/sameoldchat/internal/events"
	"github.com/sameoldchat/sameoldchat/internal/store"
)

func TestFindUserByEmailIsCaseInsensitiveAndWorkspaceScoped(t *testing.T) {
	s := New()
	s.SeedUser(domain.User{ID: "U1", WorkspaceID: "T1", Email: "Alice@example.com"})
	s.SeedUser(domain.User{ID: "U2", WorkspaceID: "T2", Email: "alice@example.com"})
	user, err := s.FindUserByEmail(context.Background(), "T1", " ALICE@EXAMPLE.COM ")
	if err != nil || user.ID != "U1" {
		t.Fatalf("user=%+v err=%v", user, err)
	}
	if _, err := s.FindUserByEmail(context.Background(), "T3", "alice@example.com"); err != store.ErrNotFound {
		t.Fatalf("cross-workspace lookup error=%v", err)
	}
}

func TestCreateUserRequiresWorkspaceAndRejectsDuplicateEmail(t *testing.T) {
	s := New()
	ctx := context.Background()
	if err := s.CreateUser(ctx, domain.User{ID: "U1", WorkspaceID: "T1", Email: "a@example.com", Name: "Alice"}, domain.WorkspaceMembership{WorkspaceID: "T1", UserID: "U1", Role: domain.WorkspaceRoleMember, Active: true}, events.Event{ID: "E1", WorkspaceID: "T1", Topic: "user.created"}); err != store.ErrNotFound {
		t.Fatalf("missing workspace error=%v", err)
	}
	s.SeedWorkspace(domain.Workspace{ID: "T1"})
	if err := s.CreateUser(ctx, domain.User{ID: "U1", WorkspaceID: "T1", Email: "a@example.com", Name: "Alice"}, domain.WorkspaceMembership{WorkspaceID: "T1", UserID: "U1", Role: domain.WorkspaceRoleMember, Active: true}, events.Event{ID: "E1", WorkspaceID: "T1", Topic: "user.created"}); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateUser(ctx, domain.User{ID: "U2", WorkspaceID: "T1", Email: "A@EXAMPLE.COM", Name: "Other"}, domain.WorkspaceMembership{WorkspaceID: "T1", UserID: "U2", Role: domain.WorkspaceRoleMember, Active: true}, events.Event{ID: "E2", WorkspaceID: "T1", Topic: "user.created"}); err != store.ErrAlreadyExists {
		t.Fatalf("duplicate email error=%v", err)
	}
}

func TestWorkflowAutomationLifecycleIsAtomicAndVersioned(t *testing.T) {
	ctx := context.Background()
	s := New()
	now := time.Now().UTC()
	if err := s.SeedWorkspace(domain.Workspace{ID: "T1"}); err != nil {
		t.Fatal(err)
	}
	if err := s.SeedUser(domain.User{ID: "U1", WorkspaceID: "T1"}); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateConversation(ctx, domain.Conversation{ID: "C1", WorkspaceID: "T1", Name: "general"}, "U1", events.Event{ID: "E0", WorkspaceID: "T1", Topic: "conversation.created", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	workflow := domain.WorkflowDefinition{ID: "Wf1", WorkspaceID: "T1", AppID: "A1", OwnerID: "U1", Title: "Triage", InputSchema: `{}`, Steps: `[]`, Status: domain.WorkflowDraft, CreatedAt: now, UpdatedAt: now}
	if err := s.CreateWorkflow(ctx, workflow, events.Event{ID: "E1", WorkspaceID: "T1", Topic: "workflow.created", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	loaded, err := s.GetWorkflow(ctx, "T1", "Wf1")
	if err != nil || loaded.Version != 1 {
		t.Fatalf("workflow=%+v err=%v", loaded, err)
	}
	workflow.Title = "Published triage"
	workflow.Status = domain.WorkflowPublished
	workflow.PublishedVersion = 2
	workflow.Version = 2
	workflow.UpdatedAt = now.Add(time.Second)
	if err := s.UpdateWorkflow(ctx, workflow, events.Event{ID: "E2", WorkspaceID: "T1", Topic: "workflow.published", CreatedAt: workflow.UpdatedAt}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateWorkflow(ctx, workflow, events.Event{ID: "E3", WorkspaceID: "T1", Topic: "workflow.updated", CreatedAt: workflow.UpdatedAt}); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("stale update error=%v", err)
	}
	revisions, err := s.ListWorkflowRevisions(ctx, "T1", "Wf1")
	if err != nil || len(revisions) != 2 || revisions[0].Version != 1 || revisions[1].Version != 2 {
		t.Fatalf("revisions=%+v err=%v", revisions, err)
	}
	trigger := domain.WorkflowTrigger{ID: "Ft1", WorkflowID: "Wf1", WorkspaceID: "T1", AppID: "A1", Title: "Run triage", Type: "link", Config: `{}`, Enabled: true, CreatedAt: now, UpdatedAt: now}
	if err := s.SetWorkflowTrigger(ctx, trigger, events.Event{ID: "E4", WorkspaceID: "T1", Topic: "workflow.trigger_created", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	otherWorkflow := workflow
	otherWorkflow.ID = "Wf2"
	otherWorkflow.Version = 1
	otherWorkflow.Status = domain.WorkflowDraft
	otherWorkflow.PublishedVersion = 0
	if err := s.CreateWorkflow(ctx, otherWorkflow, events.Event{ID: "E4b", WorkspaceID: "T1", Topic: "workflow.created", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	movedTrigger := trigger
	movedTrigger.WorkflowID = otherWorkflow.ID
	movedTrigger.Version = 2
	movedTrigger.UpdatedAt = now.Add(2 * time.Second)
	if err := s.SetWorkflowTrigger(ctx, movedTrigger, events.Event{ID: "E4c", WorkspaceID: "T1", Topic: "workflow.trigger_updated", CreatedAt: movedTrigger.UpdatedAt}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("trigger moved across workflows: %v", err)
	}
	permission := domain.AutomationPermission{ResourceType: "trigger", ResourceID: "Ft1", WorkspaceID: "T1", AppID: "A1", PermissionType: "named_entities", UserIDs: []domain.UserID{"U1"}, UpdatedAt: now}
	if err := s.SetAutomationPermission(ctx, permission, events.Event{ID: "E5", WorkspaceID: "T1", Topic: "workflow.permission_set", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	permission.UserIDs[0] = "MUTATED"
	storedPermission, err := s.GetAutomationPermission(ctx, "T1", "trigger", "Ft1")
	if err != nil || !slices.Equal(storedPermission.UserIDs, []domain.UserID{"U1"}) {
		t.Fatalf("permission=%+v err=%v", storedPermission, err)
	}
	if err := s.SetFeaturedWorkflows(ctx, "T1", "C1", []domain.FeaturedWorkflow{{TriggerID: "Ft1", Title: "Run triage"}}, events.Event{ID: "E6", WorkspaceID: "T1", Topic: "workflow.featured_set", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	featured, err := s.ListFeaturedWorkflows(ctx, "T1", []domain.ConversationID{"C1"})
	if err != nil || len(featured) != 1 || featured[0].Position != 0 || featured[0].WorkspaceID != "T1" {
		t.Fatalf("featured=%+v err=%v", featured, err)
	}
	run := domain.WorkflowRun{ID: "Wr1", WorkflowID: "Wf1", WorkflowVersion: 2, TriggerID: "Ft1", WorkspaceID: "T1", AppID: "A1", ActorID: "U1", ConversationID: "C1", Status: domain.WorkflowRunRunning, Inputs: `{}`, Outputs: `{}`, IdempotencyKey: "once", CreatedAt: now, UpdatedAt: now}
	firstStep := domain.WorkflowStep{ID: "Fx1", WorkflowRunID: "Wr1", WorkspaceID: "T1", AppID: "A1", UserID: "U1", FunctionID: "Fn1", Status: domain.WorkflowStepExecuting, Inputs: `{}`, Outputs: `{}`, CreatedAt: now, UpdatedAt: now}
	if err := s.CreateWorkflowRun(ctx, run, &firstStep, []events.Event{{ID: "E7", WorkspaceID: "T1", Topic: "workflow.run_started", CreatedAt: now}}); err != nil {
		t.Fatal(err)
	}
	duplicate := run
	duplicate.ID = "Wr2"
	if err := s.CreateWorkflowRun(ctx, duplicate, nil, []events.Event{{ID: "E8", WorkspaceID: "T1", Topic: "workflow.run_started", CreatedAt: now}}); !errors.Is(err, store.ErrAlreadyExists) {
		t.Fatalf("idempotency error=%v", err)
	}
	run.Status = domain.WorkflowRunCompleted
	run.Outputs = `{"result":"ok"}`
	run.CompletedAt = now.Add(time.Second)
	run.UpdatedAt = run.CompletedAt
	firstStep.Status = domain.WorkflowStepCompleted
	firstStep.Outputs = run.Outputs
	firstStep.UpdatedAt = run.UpdatedAt
	if err := s.AdvanceWorkflowRun(ctx, firstStep, nil, run, 0, []events.Event{{ID: "E9", WorkspaceID: "T1", Topic: "workflow.run_completed", CreatedAt: run.CompletedAt}}); err != nil {
		t.Fatal(err)
	}
	if err := s.AdvanceWorkflowRun(ctx, firstStep, nil, run, 0, []events.Event{{ID: "E10", WorkspaceID: "T1", Topic: "workflow.run_completed", CreatedAt: run.CompletedAt}}); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("stale run update error=%v", err)
	}
}

func TestIncomingWebhookSecretIsHashedAndRevocable(t *testing.T) {
	ctx := context.Background()
	s := New()
	value := domain.IncomingWebhook{ID: "wh_1", WorkspaceID: "T1", AppID: "A1", ConversationID: "C1", UserID: "U1", SecretHash: domain.HashToken("secret"), Enabled: true, CreatedAt: time.Unix(100, 0).UTC()}
	if err := s.CreateIncomingWebhook(ctx, value); err != nil {
		t.Fatal(err)
	}
	if got, err := s.LookupIncomingWebhook(ctx, "T1", "A1", "secret"); err != nil || got.ID != value.ID || got.SecretHash == "secret" {
		t.Fatalf("lookup=%+v err=%v", got, err)
	}
	if _, err := s.LookupIncomingWebhook(ctx, "T1", "A1", "wrong"); err != store.ErrNotFound {
		t.Fatalf("wrong secret error=%v", err)
	}
	if err := s.SetIncomingWebhookEnabled(ctx, "T1", value.ID, false, events.Event{ID: "evt_1", WorkspaceID: "T1", Topic: "incoming_webhook.disabled"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LookupIncomingWebhook(ctx, "T1", "A1", "secret"); err != store.ErrNotFound {
		t.Fatalf("disabled webhook error=%v", err)
	}
}

func TestSocketModeResponseQueueLeasesAndRecovers(t *testing.T) {
	ctx := context.Background()
	s := New()
	now := time.Now().UTC().Truncate(time.Microsecond)
	first := domain.SocketModeResponse{AppID: "A1", EnvelopeID: "b", Payload: `{}`, ReceivedAt: now}
	second := domain.SocketModeResponse{AppID: "A1", EnvelopeID: "a", Payload: `{}`, ReceivedAt: now}
	if err := s.RecordSocketModeResponse(ctx, first); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordSocketModeResponse(ctx, second); err != nil {
		t.Fatal(err)
	}
	claimed, err := s.ClaimSocketModeResponses(ctx, "A1", "worker-1", 2, time.Minute)
	if err != nil || len(claimed) != 2 || claimed[0].EnvelopeID != "a" || claimed[1].EnvelopeID != "b" {
		t.Fatalf("claimed=%+v err=%v", claimed, err)
	}
	if claimedAgain, err := s.ClaimSocketModeResponses(ctx, "A1", "worker-2", 2, time.Minute); err != nil || len(claimedAgain) != 0 {
		t.Fatalf("claimed again=%+v err=%v", claimedAgain, err)
	}
	if err := s.ReleaseSocketModeResponses(ctx, "worker-1", claimed[1:], now.Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := s.AckSocketModeResponses(ctx, "worker-1", claimed[:1]); err != nil {
		t.Fatal(err)
	}
	reclaimed, err := s.ClaimSocketModeResponses(ctx, "A1", "worker-2", 2, now.Add(time.Minute).Sub(now))
	if err != nil || len(reclaimed) != 1 || reclaimed[0].EnvelopeID != "b" {
		t.Fatalf("reclaimed=%+v err=%v", reclaimed, err)
	}
	if err := s.AckSocketModeResponses(ctx, "worker-2", reclaimed); err != nil {
		t.Fatal(err)
	}
}

func TestSocketModeResponseRenewalKeepsSlowLeaseOwned(t *testing.T) {
	ctx := context.Background()
	s := New()
	now := time.Now().UTC()
	response := domain.SocketModeResponse{AppID: "A1", EnvelopeID: "slow", Payload: `{}`, ReceivedAt: now}
	if err := s.RecordSocketModeResponse(ctx, response); err != nil {
		t.Fatal(err)
	}
	claimed, err := s.ClaimSocketModeResponses(ctx, response.AppID, "worker-1", 1, 200*time.Millisecond)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claimed=%+v err=%v", claimed, err)
	}
	time.Sleep(20 * time.Millisecond)
	if err := s.RenewSocketModeResponses(ctx, "worker-1", claimed, time.Second); err != nil {
		t.Fatal(err)
	}
	time.Sleep(250 * time.Millisecond)
	if replacement, err := s.ClaimSocketModeResponses(ctx, response.AppID, "worker-2", 1, time.Minute); err != nil || len(replacement) != 0 {
		t.Fatalf("renewed response was reclaimed=%+v err=%v", replacement, err)
	}
}

func TestScheduledMessageClaimsSortBeforeApplyingLimit(t *testing.T) {
	ctx := context.Background()
	s := New()
	s.SeedWorkspace(domain.Workspace{ID: "T1"})
	s.SeedUser(domain.User{ID: "U1", WorkspaceID: "T1"})
	s.SeedConversation(domain.Conversation{ID: "C1", WorkspaceID: "T1", Name: "general"})
	created := time.Now().UTC().Add(-time.Minute)
	for _, id := range []domain.ScheduledMessageID{"scheduled-a", "scheduled-b"} {
		value := domain.ScheduledMessage{WorkspaceID: "T1", ID: id, Channel: "C1", Author: "U1", Text: string(id), PostAt: created, CreatedAt: created}
		if err := s.CreateScheduledMessage(ctx, value, events.Event{ID: domain.EventID("event-" + string(id)), WorkspaceID: "T1", Topic: "message.scheduled", Payload: string(id), CreatedAt: created}); err != nil {
			t.Fatal(err)
		}
	}
	first, err := s.ClaimScheduledMessages(ctx, "T1", "worker-1", 1, time.Minute)
	if err != nil || len(first) != 1 || first[0].ID != "scheduled-a" {
		t.Fatalf("first claim=%+v err=%v", first, err)
	}
	second, err := s.ClaimScheduledMessages(ctx, "T1", "worker-2", 1, time.Minute)
	if err != nil || len(second) != 1 || second[0].ID != "scheduled-b" {
		t.Fatalf("second claim=%+v err=%v", second, err)
	}
}

func TestListUsersAndConversationsAreBoundedAndAuthorized(t *testing.T) {
	ctx := context.Background()
	s := New()
	s.SeedWorkspace(domain.Workspace{ID: "T1"})
	s.SeedUser(domain.User{ID: "U1", WorkspaceID: "T1"})
	s.SeedUser(domain.User{ID: "U2", WorkspaceID: "T1"})
	s.SeedConversation(domain.Conversation{ID: "C1", WorkspaceID: "T1", Name: "general"})
	s.SeedConversation(domain.Conversation{ID: "C2", WorkspaceID: "T1", Name: "private", Kind: domain.ConversationTypePrivate})
	membership, err := s.GetWorkspaceMembership(ctx, "T1", "U1")
	if err != nil || membership.Role != "member" || !membership.Active {
		t.Fatalf("membership=%+v err=%v", membership, err)
	}

	users, err := s.ListUsers(ctx, "T1", domain.PageRequest{Limit: 1})
	if err != nil || len(users.Users) != 1 || !users.HasMore || users.NextCursor == "" {
		t.Fatalf("first users=%+v err=%v", users, err)
	}
	users, err = s.ListUsers(ctx, "T1", domain.PageRequest{Limit: 1, Cursor: users.NextCursor})
	if err != nil || len(users.Users) != 1 || users.HasMore {
		t.Fatalf("second users=%+v err=%v", users, err)
	}
	adminUsers, err := s.ListAdminUsers(ctx, "T1", domain.MemberActivityAny, domain.PageRequest{Limit: 1})
	if err != nil || len(adminUsers.Users) != 1 || !adminUsers.HasMore || adminUsers.NextCursor == "" {
		t.Fatalf("first administrator users=%+v err=%v", adminUsers, err)
	}

	conversations, err := s.ListConversations(ctx, "T1", "U1", domain.ConversationListRequest{Limit: 10})
	if err != nil || len(conversations.Conversations) != 1 || conversations.Conversations[0].ID != "C1" {
		t.Fatalf("unauthorized private conversations=%+v err=%v", conversations, err)
	}
	s.SeedConversationMember("C2", "U1")
	conversations, err = s.ListConversations(ctx, "T1", "U1", domain.ConversationListRequest{Limit: 10})
	if err != nil || len(conversations.Conversations) != 2 {
		t.Fatalf("authorized conversations=%+v err=%v", conversations, err)
	}
}

func TestConversationUnreadCountFollowsReadCursor(t *testing.T) {
	ctx := context.Background()
	s := New()
	s.SeedWorkspace(domain.Workspace{ID: "T1"})
	s.SeedUser(domain.User{ID: "U1", WorkspaceID: "T1"})
	s.SeedConversation(domain.Conversation{ID: "C1", WorkspaceID: "T1", Name: "general"})
	// Another member's message: a member's own posts are never unread to them.
	if err := s.SeedUser(domain.User{ID: "U2", WorkspaceID: "T1"}); err != nil {
		t.Fatal(err)
	}
	created := time.Unix(1700000000, 123456789).UTC()
	if err := s.CreateMessage(ctx, domain.Message{ID: "M1", WorkspaceID: "T1", Conversation: "C1", AuthorID: "U2", Text: "unread", CreatedAt: created}, events.Event{ID: "E1", WorkspaceID: "T1", Topic: "message.created", Payload: "M1", CreatedAt: created}, ""); err != nil {
		t.Fatal(err)
	}
	page, err := s.ListConversations(ctx, "T1", "U1", domain.ConversationListRequest{Limit: 10})
	if err != nil || len(page.Conversations) != 1 || page.Conversations[0].UnreadCount != 1 {
		t.Fatalf("unread page=%+v err=%v", page, err)
	}
	if err := s.SetReadCursor(ctx, domain.ReadCursor{WorkspaceID: "T1", UserID: "U1", Conversation: "C1", LastRead: domain.NewMessageTimestamp(created), UpdatedAt: time.Now().UTC()}, events.Event{ID: "E2", WorkspaceID: "T1", Topic: "conversation.read", Payload: "C1", CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	page, err = s.ListConversations(ctx, "T1", "U1", domain.ConversationListRequest{Limit: 10})
	if err != nil || page.Conversations[0].UnreadCount != 0 {
		t.Fatalf("read page=%+v err=%v", page, err)
	}
}

func TestConversationListFiltersBeforePagination(t *testing.T) {
	ctx := context.Background()
	s := New()
	s.SeedWorkspace(domain.Workspace{ID: "T1"})
	s.SeedUser(domain.User{ID: "U1", WorkspaceID: "T1"})
	s.SeedConversation(domain.Conversation{ID: "C1", WorkspaceID: "T1", Name: "public"})
	s.SeedConversation(domain.Conversation{ID: "C2", WorkspaceID: "T1", Name: "private", Kind: domain.ConversationTypePrivate, Archived: true})
	s.SeedConversationMember("C2", "U1")
	public, err := s.ListConversations(ctx, "T1", "U1", domain.ConversationListRequest{Limit: 1, Types: []domain.ConversationType{domain.ConversationTypePublic}})
	if err != nil || len(public.Conversations) != 1 || public.Conversations[0].ID != "C1" || public.HasMore {
		t.Fatalf("public filter=%+v err=%v", public, err)
	}
	active, err := s.ListConversations(ctx, "T1", "U1", domain.ConversationListRequest{Limit: 10, ExcludeArchived: true})
	if err != nil || len(active.Conversations) != 1 || active.Conversations[0].ID != "C1" {
		t.Fatalf("archived filter=%+v err=%v", active, err)
	}
}

func TestAuthSeedingDoesNotOverwriteDurableState(t *testing.T) {
	s := New()
	s.SeedToken(context.Background(), "token", domain.TokenRecord{WorkspaceID: "T1", UserID: "U1", Scopes: []string{"chat:write"}})
	s.SeedToken(context.Background(), "token", domain.TokenRecord{WorkspaceID: "T2", UserID: "U2", Revoked: true})
	token, err := s.LookupToken(context.Background(), "token")
	if err != nil || token.WorkspaceID != "T1" || token.Revoked {
		t.Fatalf("token=%+v err=%v", token, err)
	}
	firstExpiry := time.Now().UTC().Add(time.Hour)
	if err := s.SeedSession(context.Background(), "session", domain.SessionRecord{WorkspaceID: "T1", UserID: "U1", ExpiresAt: firstExpiry}); err != nil {
		t.Fatal(err)
	}
	if err := s.SeedSession(context.Background(), "session", domain.SessionRecord{WorkspaceID: "T2", UserID: "U2", Revoked: true}); err != nil {
		t.Fatal(err)
	}
	session, err := s.LookupSession(context.Background(), "session")
	if err != nil || session.WorkspaceID != "T1" || session.Revoked || !session.ExpiresAt.Equal(firstExpiry) {
		t.Fatalf("session=%+v err=%v", session, err)
	}
	if err := s.RevokeSession(context.Background(), "session"); err != nil {
		t.Fatal(err)
	}
	session, err = s.LookupSession(context.Background(), "session")
	if err != nil || !session.Revoked {
		t.Fatalf("revoked session=%+v err=%v", session, err)
	}
}

func TestOIDCLogoutRejectsAnUnscopedRevocation(t *testing.T) {
	s := New()
	err := s.RevokeOIDCSessions(context.Background(), "T1", "oidc", "", "", "logout-token", time.Now().UTC().Add(time.Minute), events.Event{})
	if !errors.Is(err, store.ErrInvalidArgument) {
		t.Fatalf("unscoped OpenID Connect logout error=%v, want invalid argument", err)
	}
}

func TestFileMetadataIsDurableAndSoftDeleted(t *testing.T) {
	s := New()
	s.SeedWorkspace(domain.Workspace{ID: "T1"})
	s.SeedUser(domain.User{ID: "U1", WorkspaceID: "T1"})
	file := domain.File{ID: "file_1", WorkspaceID: "T1", Uploader: "U1", Name: "notes.txt", BlobKey: "T1/file_1", Size: 7, CreatedAt: time.Now().UTC()}
	ctx := context.Background()
	if err := s.CreateFile(ctx, file, events.Event{ID: "evt_file", WorkspaceID: "T1", Topic: "file.created", Payload: string(file.ID), CreatedAt: file.CreatedAt}); err != nil {
		t.Fatal(err)
	}
	page, err := s.ListFiles(ctx, "T1", domain.PageRequest{Limit: 10})
	if err != nil || len(page.Files) != 1 || page.Files[0].ID != file.ID {
		t.Fatalf("files=%+v err=%v", page, err)
	}
	if err := s.DeleteFile(ctx, file.ID, events.Event{ID: "evt_file_delete", WorkspaceID: "T1", Topic: "file.deleted", Payload: string(file.ID), CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetFile(ctx, file.ID); err != store.ErrNotFound {
		t.Fatalf("deleted file err=%v", err)
	}
}

func TestDoNotDisturbStateIsDurableInMemoryStore(t *testing.T) {
	ctx := context.Background()
	s := New()
	s.SeedWorkspace(domain.Workspace{ID: "T1"})
	s.SeedUser(domain.User{ID: "U1", WorkspaceID: "T1"})
	until := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	value := domain.DoNotDisturb{WorkspaceID: "T1", UserID: "U1", Enabled: true, SnoozeUntil: until}
	if err := s.SetDoNotDisturb(ctx, value, events.Event{ID: "dnd-1", WorkspaceID: "T1", Topic: "user.dnd_changed", Payload: "U1", CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetDoNotDisturb(ctx, "T1", "U1")
	if err != nil || !got.Enabled || !got.SnoozeUntil.Equal(until) {
		t.Fatalf("dnd=%+v err=%v", got, err)
	}
}

func TestStarsAreDurableAndPaged(t *testing.T) {
	ctx := context.Background()
	s := New()
	s.SeedWorkspace(domain.Workspace{ID: "T1"})
	s.SeedUser(domain.User{ID: "U1", WorkspaceID: "T1"})
	s.SeedConversation(domain.Conversation{ID: "C1", WorkspaceID: "T1"})
	s.SeedConversationMember("C1", "U1")
	created := time.Unix(300, 0).UTC()
	message := domain.Message{ID: "M1", WorkspaceID: "T1", Conversation: "C1", AuthorID: "U1", Text: "starred", Blocks: `[{"type":"section","block_id":"b1"}]`, CreatedAt: created}
	if err := s.CreateMessage(ctx, message, events.Event{ID: "message-1", WorkspaceID: "T1", Topic: "message.created", Payload: "M1", CreatedAt: created}, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.AddStar(ctx, domain.Star{Message: message, Conversation: "C1", UserID: "U1", CreatedAt: created}, events.Event{ID: "star-1", WorkspaceID: "T1", Topic: "star.added", Payload: "M1", CreatedAt: created}); err != nil {
		t.Fatal(err)
	}
	page, err := s.ListStars(ctx, "T1", "U1", domain.PageRequest{Limit: 1})
	stars, next, more := page.Stars, page.NextCursor, page.HasMore
	if err != nil || len(stars) != 1 || stars[0].Message.ID != "M1" || stars[0].Message.Blocks != message.Blocks || more || next != "" || page.Total != 1 {
		t.Fatalf("stars=%+v next=%q more=%v err=%v", stars, next, more, err)
	}
}

func TestRemindersAreDurableAndCompletable(t *testing.T) {
	ctx := context.Background()
	s := New()
	s.SeedWorkspace(domain.Workspace{ID: "T1"})
	s.SeedUser(domain.User{ID: "U1", WorkspaceID: "T1"})
	id, err := domain.NewReminderID()
	if err != nil {
		t.Fatal(err)
	}
	due := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	reminder := domain.Reminder{WorkspaceID: "T1", ID: id, Creator: "U1", User: "U1", Text: "check-in", Time: due}
	if err := s.CreateReminder(ctx, reminder, events.Event{ID: "reminder-1", WorkspaceID: "T1", Topic: "reminder.created", Payload: string(id), CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	second := domain.Reminder{WorkspaceID: "T1", ID: "RmZZ", Creator: "U1", User: "U1", Text: "second", Time: due}
	if err := s.CreateReminder(ctx, second, events.Event{ID: "reminder-3", WorkspaceID: "T1", Topic: "reminder.created", Payload: string(second.ID), CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	page, err := s.ListReminders(ctx, "T1", "U1", domain.PageRequest{Limit: 1})
	if err != nil || len(page.Reminders) != 1 || !page.HasMore || page.NextCursor == "" {
		t.Fatalf("first reminder page=%+v err=%v", page, err)
	}
	page, err = s.ListReminders(ctx, "T1", "U1", domain.PageRequest{Limit: 1, Cursor: page.NextCursor})
	if err != nil || len(page.Reminders) != 1 || page.HasMore {
		t.Fatalf("second reminder page=%+v err=%v", page, err)
	}
	if err := s.CompleteReminder(ctx, "T1", "U1", id, time.Now().UTC(), events.Event{ID: "reminder-2", WorkspaceID: "T1", Topic: "reminder.completed", Payload: string(id), CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetReminder(ctx, "T1", "U1", id)
	if err != nil || got.CompleteAt.IsZero() || got.Text != "check-in" {
		t.Fatalf("reminder=%+v err=%v", got, err)
	}
}

func TestAccessLogsPaginationDoesNotMaterializeHistory(t *testing.T) {
	ctx := context.Background()
	s := New()
	// Four addresses, so four aggregate rows; a repeat of the first address
	// counts into its row instead of adding a fifth.
	for index := 0; index < 4; index++ {
		if err := s.RecordAccess(ctx, domain.AccessLog{WorkspaceID: "T1", UserID: "U1", IP: "10.0.0." + strconv.Itoa(index), CreatedAt: time.Unix(int64(index+1), 0).UTC()}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.RecordAccess(ctx, domain.AccessLog{WorkspaceID: "T1", UserID: "U1", IP: "10.0.0.0", CreatedAt: time.Unix(10, 0).UTC()}); err != nil {
		t.Fatal(err)
	}
	page, err := s.ListAccessLogs(ctx, "T1", time.Time{}, 2, 1)
	values := page.Logins
	if err != nil || len(values) != 2 || !page.HasMore || page.Total != 4 || values[0].IP != "10.0.0.0" || values[0].Count != 2 ||
		values[0].FirstAt.Unix() != 1 || values[0].CreatedAt.Unix() != 10 || values[1].CreatedAt.Unix() != 4 {
		t.Fatalf("first page=%+v err=%v", page, err)
	}
	page, err = s.ListAccessLogs(ctx, "T1", time.Time{}, 2, 2)
	values = page.Logins
	if err != nil || len(values) != 2 || page.HasMore || values[0].CreatedAt.Unix() != 3 || values[1].CreatedAt.Unix() != 2 {
		t.Fatalf("second page=%+v err=%v", page, err)
	}
}

func TestUserGroupListingIsBoundedAndCursorPaginated(t *testing.T) {
	ctx := context.Background()
	s := New()
	s.SeedWorkspace(domain.Workspace{ID: "T1"})
	s.SeedUser(domain.User{ID: "U1", WorkspaceID: "T1"})
	now := time.Now().UTC()
	for _, id := range []domain.UserGroupID{"S1", "S2"} {
		if err := s.CreateUserGroup(ctx, domain.UserGroup{ID: id, WorkspaceID: "T1", Name: string(id), Handle: strings.ToLower(string(id)), Creator: "U1", UpdatedBy: "U1", CreatedAt: now, UpdatedAt: now, Enabled: true}, events.Event{ID: domain.EventID("event-" + string(id)), WorkspaceID: "T1", Topic: "usergroup.created", Payload: string(id), CreatedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	page, err := s.ListUserGroups(ctx, "T1", false, domain.PageRequest{Limit: 1})
	if err != nil || len(page.Groups) != 1 || !page.HasMore || page.NextCursor == "" {
		t.Fatalf("first page=%+v err=%v", page, err)
	}
	page, err = s.ListUserGroups(ctx, "T1", false, domain.PageRequest{Limit: 1, Cursor: page.NextCursor})
	if err != nil || len(page.Groups) != 1 || page.HasMore {
		t.Fatalf("second page=%+v err=%v", page, err)
	}
}

func TestScheduledMessagesAreDurableAndRemovable(t *testing.T) {
	ctx := context.Background()
	s := New()
	s.SeedWorkspace(domain.Workspace{ID: "T1"})
	s.SeedUser(domain.User{ID: "U1", WorkspaceID: "T1"})
	s.SeedConversation(domain.Conversation{ID: "C1", WorkspaceID: "T1"})
	id, err := domain.NewScheduledMessageID()
	if err != nil {
		t.Fatal(err)
	}
	value := domain.ScheduledMessage{WorkspaceID: "T1", ID: id, Channel: "C1", Author: "U1", Text: "later", PostAt: time.Now().UTC().Add(time.Hour), CreatedAt: time.Now().UTC()}
	if err := s.CreateScheduledMessage(ctx, value, events.Event{ID: "scheduled-1", WorkspaceID: "T1", Topic: "message.scheduled", Payload: string(id), CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	page, err := s.ListScheduledMessages(ctx, "T1", "U1", "C1", domain.PageRequest{Limit: 10})
	if err != nil || len(page.Items) != 1 || page.Items[0].ID != id {
		t.Fatalf("page=%+v err=%v", page, err)
	}
	if err := s.DeleteScheduledMessage(ctx, "T1", "U1", "C1", id, events.Event{ID: "scheduled-2", WorkspaceID: "T1", Topic: "message.schedule_deleted", Payload: string(id), CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
}

func TestExternalUploadBatchPreflightsEveryMessageBeforeMutation(t *testing.T) {
	ctx := context.Background()
	s := New()
	s.SeedWorkspace(domain.Workspace{ID: "T1"})
	s.SeedUser(domain.User{ID: "U1", WorkspaceID: "T1"})
	for _, conversation := range []domain.ConversationID{"C1", "C2"} {
		s.SeedConversation(domain.Conversation{ID: conversation, WorkspaceID: "T1"})
		s.SeedConversationMember(conversation, "U1")
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	if err := s.CreateMessage(ctx, domain.Message{
		ID: "M-taken", WorkspaceID: "T1", Conversation: "C2", AuthorID: "U1", Text: "existing", CreatedAt: now.Add(-time.Second),
	}, events.Event{ID: "existing-event", WorkspaceID: "T1", Topic: "message.created", CreatedAt: now.Add(-time.Second)}, ""); err != nil {
		t.Fatal(err)
	}
	completions := make([]domain.ExternalUploadCompletion, 2)
	files := make([]domain.File, 2)
	fileEvents := make([]events.Event, 2)
	for index, uploadID := range []domain.ExternalUploadID{"upload-1", "upload-2"} {
		completions[index] = domain.ExternalUploadCompletion{ID: uploadID}
		files[index] = domain.File{
			ID: domain.FileID(uploadID), WorkspaceID: "T1", Uploader: "U1", Name: "evidence.txt", Title: "Evidence",
			MIMEType: "text/plain", BlobKey: "T1/external/" + string(uploadID), Size: 8, CreatedAt: now,
		}
		fileEvents[index] = events.Event{ID: domain.EventID("file-event-" + string(uploadID)), WorkspaceID: "T1", Topic: "file.created", CreatedAt: now}
		if err := s.CreateExternalUpload(ctx, domain.ExternalUpload{
			ID: uploadID, WorkspaceID: "T1", Uploader: "U1", Name: files[index].Name, Title: files[index].Title,
			MIMEType: files[index].MIMEType, BlobKey: files[index].BlobKey, Size: files[index].Size,
			Status: domain.ExternalUploadUploaded, CreatedAt: now, ExpiresAt: now.Add(time.Hour), UploadedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
	}
	first := domain.Message{
		ID: "M-first", WorkspaceID: "T1", Conversation: "C1", AuthorID: "U1",
		Text: "first", CreatedAt: now, Files: append([]domain.File(nil), files...),
	}
	second := domain.Message{
		ID: "M-taken", WorkspaceID: "T1", Conversation: "C2", AuthorID: "U1",
		Text: "second", CreatedAt: now.Add(time.Microsecond), Files: append([]domain.File(nil), files...),
	}
	uploaded := make([]store.UploadedFile, 0, len(completions))
	for index, completion := range completions {
		uploaded = append(uploaded, store.UploadedFile{Completion: completion, File: files[index]})
	}
	err := s.CompleteExternalUploads(ctx, uploaded, []domain.ConversationID{"C1", "C2"}, fileEvents, []store.PostedMessage{
		{Message: first, Event: events.Event{ID: "first-event", WorkspaceID: "T1", Topic: "message.created", CreatedAt: first.CreatedAt}},
		{Message: second, Event: events.Event{ID: "second-event", WorkspaceID: "T1", Topic: "message.created", CreatedAt: second.CreatedAt}},
	})
	if !errors.Is(err, store.ErrAlreadyExists) {
		t.Fatalf("batch error=%v, want already exists", err)
	}
	for _, completion := range completions {
		upload, err := s.GetExternalUpload(ctx, completion.ID)
		if err != nil || upload.Status != domain.ExternalUploadUploaded || upload.FileID != "" {
			t.Fatalf("upload %s changed=%+v err=%v", completion.ID, upload, err)
		}
		if _, err := s.GetFile(ctx, domain.FileID(completion.ID)); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("file %s leaked after rollback: %v", completion.ID, err)
		}
	}
	history, err := s.ListMessages(ctx, "C1", domain.HistoryRequest{Page: domain.PageRequest{Limit: 10}})
	if err != nil || len(history.Messages) != 0 {
		t.Fatalf("first message leaked=%+v err=%v", history, err)
	}
	followed, err := s.IsThreadFollowed(ctx, "T1", "U1", "C1", domain.NewMessageTimestamp(first.CreatedAt))
	if err != nil || followed {
		t.Fatalf("rolled-back message left a thread follow: followed=%v err=%v", followed, err)
	}
}
func TestReinstallCanRecoverOnlyRefreshableScopes(t *testing.T) {
	s := New()
	now := time.Now().UTC()
	hash := domain.HashToken("expired")
	s.tokens[hash] = domain.TokenRecord{AppID: "A1", WorkspaceID: "T1", UserID: "U1", TokenType: domain.TokenUser, Scopes: []string{"users:read"}, ExpiresAt: now.Add(-time.Hour)}
	grant := domain.OAuthRefreshGrant{WorkspaceID: "T1", AppID: "A1", ClientID: "client", AccessTokenHash: hash}
	s.oauthRefreshGrants["refresh"] = grant
	for client, want := range map[string]int{"": 0, "other": 0, "client": 1} {
		if values := s.appAuthorizationsLocked("A1", "T1", now, client); len(values) != want {
			t.Fatalf("client %q: %+v", client, values)
		}
	}
	grant.Revoked = true
	s.oauthRefreshGrants["refresh"] = grant
	if values := s.appAuthorizationsLocked("A1", "T1", now, "client"); len(values) != 0 {
		t.Fatal("revoked grant restored")
	}
}
