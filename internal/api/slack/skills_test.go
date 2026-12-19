package slack

import (
	"net/url"
	"strings"
	"testing"

	"github.com/sameoldchat/sameoldchat/internal/auth"
	"github.com/sameoldchat/sameoldchat/internal/domain"
	"github.com/sameoldchat/sameoldchat/internal/service"
)

func TestSlackbotSkillLifecycle(t *testing.T) {
	handler, s := testFixtureAs(true, domain.TokenUser, auth.ScopeSkillsRead, auth.ScopeSkillsWrite, auth.ScopeAdminSkillsRead, auth.ScopeAdminSkillsWrite)
	call := func(method string, args url.Values) map[string]any {
		t.Helper()
		v := callAppAccess(t, handler, method, args)
		if v["ok"] != true {
			t.Fatalf("%s: %+v", method, v)
		}
		return v
	}
	created := call("slackbot.skills.create", url.Values{"display_name": {"Check in"}, "instructions": {"Review the calendar"}})
	id := created["skill"].(map[string]any)["id"].(string)
	q := url.Values{"skill_id": {id}}
	call("slackbot.skills.update", url.Values{"skill_id": {id}, "instructions": {"Find priorities"}})
	if skill := call("slackbot.skills.info", q)["skill"].(map[string]any); strings.TrimSpace(skill["instructions"].(string)) != "Find priorities" || skill["display_name"] != "Check in" {
		t.Fatalf("incorrect skill %+v", skill)
	}
	call("slackbot.skills.library.remove", q)
	if len(call("slackbot.skills.list", nil)["skills"].([]any)) != 0 {
		t.Fatal("removed skill retained in library")
	}
	set := call("slackbot.skillSets.create", url.Values{"display_name": {"Team tools"}})["skill_set"].(map[string]any)
	sq := url.Values{"skill_set_id": {set["id"].(string)}}
	call("slackbot.skillSets.update", url.Values{"skill_set_id": sq["skill_set_id"], "description": {"Our routines"}})
	items := url.Values{"skill_set_id": sq["skill_set_id"], "skill_ids": {id}}
	call("slackbot.skillSets.items.add", items)
	if len(call("slackbot.skillSets.info", sq)["items"].([]any)) != 1 || len(call("slackbot.skills.list", nil)["skills"].([]any)) != 1 {
		t.Fatal("library missing inherited skill")
	}
	call("slackbot.skillSets.library.remove", sq)
	if len(call("slackbot.skillSets.list", nil)["skill_sets"].([]any)) != 0 {
		t.Fatal("set remained enabled")
	}
	call("slackbot.skillSets.library.add", sq)
	call("slackbot.skillSets.items.remove", items)
	call("slackbot.skillSets.delete", sq)
	call("slackbot.skills.library.add", q)
	batch := url.Values{"skill_ids": {id}}
	call("admin.slackbot.skills.publish", batch)
	if len(call("admin.slackbot.skills.list", url.Values{"publish_status": {"published"}})["skills"].([]any)) != 1 {
		t.Fatal("missing published skill")
	}
	call("admin.slackbot.skills.setAutoEnabled", url.Values{"skill_id": {id}, "permission_type": {"everyone"}})
	call("admin.slackbot.skills.unpublish", batch)
	if err := s.SeedWorkspaceRole("T1", "U1", domain.WorkspaceRoleMember); err != nil {
		t.Fatal(err)
	}
	if res := callAppAccess(t, handler, "admin.slackbot.skills.publish", batch); res["error"] != "no_permission" {
		t.Fatalf("non-admin publish: %+v", res)
	}
	call("slackbot.skills.delete", q)
	if res := callAppAccess(t, handler, "slackbot.skills.info", q); res["error"] != "skill_not_found" {
		t.Fatalf("deleted skill: %+v", res)
	}
}
func TestSkillSetBatchCapacityAndRetries(t *testing.T) {
	h, _ := testFixtureAs(true, domain.TokenUser, auth.ScopeSkillsRead, auth.ScopeSkillsWrite)
	call := func(method string, args url.Values) map[string]any {
		t.Helper()
		return callAppAccess(t, h, "slackbot."+method, args)
	}
	set := call("skillSets.create", url.Values{"display_name": {"Team"}})["skill_set"].(map[string]any)
	sid := set["id"].(string)
	if set["access"] != "owner" || !strings.HasSuffix(set["permalink"].(string), "/app/skills?filter=sets#"+sid) {
		t.Fatal(set)
	}
	var ids []string
	for range 26 {
		v := call("skills.create", url.Values{"display_name": {"Routine"}, "instructions": {"Review"}})
		ids = append(ids, v["skill"].(map[string]any)["id"].(string))
	}
	add := func(batch []string) map[string]any {
		return call("skillSets.items.add", url.Values{"skill_set_id": {sid}, "skill_ids": {strings.Join(batch, ",")}})
	}
	if v := add(ids[:21]); v["error"] != "invalid_arguments" {
		t.Fatal(v)
	}
	if v := add(ids[:20]); v["ok"] != true {
		t.Fatal(v)
	}
	for range 2 {
		v := add([]string{ids[20], "Fmissing", ids[20], ids[21], ids[22], ids[23], ids[24], ids[25], "Fmissing", ids[0]})
		if v["error"] != "failed_for_some_skills" {
			t.Fatal(v)
		}
		failures := v["failed_skills"].([]any)
		if len(failures) != 2 || failures[0].(map[string]any)["error"] != "skill_not_found" || failures[1].(map[string]any)["error"] != "skill_set_full" || failures[1].(map[string]any)["skill_id"] != ids[25] {
			t.Fatal(failures)
		}
	}
	sq := url.Values{"skill_set_id": {sid}}
	items := call("skillSets.info", sq)["items"].([]any)
	if len(items) != 25 {
		t.Fatal(len(items))
	}
	for i, item := range items {
		if item.(map[string]any)["skill_id"] != ids[i] {
			t.Fatalf("incorrect order at %d", i)
		}
	}
	if v := call("skills.delete", url.Values{"skill_id": {ids[0]}}); v["ok"] != true {
		t.Fatal(v)
	}
	if v := add(ids[25:]); v["ok"] != true {
		t.Fatal(v)
	}
}

func TestSkillSetRevokedItemIsRemovableAndPrivate(t *testing.T) {
	h, repo := testFixtureAs(true, domain.TokenUser, auth.ScopeSkillsRead, auth.ScopeSkillsWrite)
	ctx := t.Context()
	m := service.Messages{Store: repo}
	rows, err := m.SkillCatalog(ctx, domain.SkillRequest{Action: "create", Actor: "U2", Workspace: "T1", Name: "Sensitive", Instructions: "Private"})
	if err != nil {
		t.Fatal(err)
	}
	id := rows[0].ID
	if err := m.SetCanvasAccess(ctx, "T1", "U2", domain.CanvasID(id), domain.AccessRead, nil, []domain.UserID{"U1"}); err != nil {
		t.Fatal(err)
	}
	convert := url.Values{"canvas_id": {id}, "display_name": {"Convert"}}
	if v := callAppAccess(t, h, "slackbot.skills.create", convert); v["error"] != "not_canvas_owner" {
		t.Fatal(v)
	}
	set := callAppAccess(t, h, "slackbot.skillSets.create", url.Values{"display_name": {"Personal"}})["skill_set"].(map[string]any)
	q := url.Values{"skill_set_id": {set["id"].(string)}, "skill_ids": {id}}
	if v := callAppAccess(t, h, "slackbot.skillSets.items.add", q); v["ok"] != true {
		t.Fatal(v)
	}
	if err := m.DeleteCanvasAccess(ctx, "T1", "U2", domain.CanvasID(id), nil, []domain.UserID{"U1"}); err != nil {
		t.Fatal(err)
	}
	if v := callAppAccess(t, h, "slackbot.skills.create", convert); v["error"] != "canvas_not_found" {
		t.Fatal(v)
	}
	v := callAppAccess(t, h, "slackbot.skillSets.info", q)
	items := v["items"].([]any)
	if len(items) != 1 || v["skill_set"].(map[string]any)["skill_count"] != float64(1) {
		t.Fatal(v)
	}
	item := items[0].(map[string]any)
	if skill, ok := item["skill"]; !ok || skill != nil || item["skill_id"] != id {
		t.Fatal(item)
	}
	for range 2 {
		if v := callAppAccess(t, h, "slackbot.skillSets.items.remove", q); v["ok"] != true {
			t.Fatal(v)
		}
	}
	if v := callAppAccess(t, h, "slackbot.skillSets.info", q); len(v["items"].([]any)) != 0 {
		t.Fatal(v)
	}
}

func TestSkillMetadataAndListBoundaries(t *testing.T) {
	h, _ := testFixtureAs(true, domain.TokenUser, auth.ScopeSkillsRead, auth.ScopeSkillsWrite)
	call := func(method string, args url.Values) map[string]any {
		return callAppAccess(t, h, "slackbot.skills."+method, args)
	}
	if v := call("list", url.Values{"filter": {"accessible"}}); v["error"] != "invalid_filter" {
		t.Fatal(v)
	}
	for _, tc := range []struct{ field, value, reason string }{
		{"display_name", strings.Repeat("x", 256), "display_name_too_long"},
		{"description", strings.Repeat("é", 401), "description_too_long"},
		{"example_prompt", strings.Repeat("x", 201), "example_prompt_too_long"},
		{"category", "unknown", "invalid_category"},
	} {
		q := url.Values{"display_name": {"Task"}, "instructions": {"Run"}}
		q.Set(tc.field, tc.value)
		if v := call("create", q); v["error"] != tc.reason {
			t.Fatalf("%s: %+v", tc.field, v)
		}
	}
	for range 2 {
		if v := call("create", url.Values{"display_name": {"Task"}, "instructions": {"Run"}, "description": {strings.Repeat("é", 400)}}); v["ok"] != true {
			t.Fatal(v)
		}
	}
	page := call("list", url.Values{"limit": {"1"}})
	cursor := page["response_metadata"].(map[string]any)["next_cursor"].(string)
	if cursor == "" {
		t.Fatal(page)
	}
	if v := call("list", url.Values{"cursor": {cursor}, "filter": {"owned"}}); v["error"] != "invalid_cursor" {
		t.Fatal(v)
	}
	if v := call("list", url.Values{"cursor": {cursor}, "category": {"engineering"}}); v["error"] != "invalid_cursor" {
		t.Fatal(v)
	}
	if v := call("list", url.Values{"cursor": {cursor}}); len(v["skills"].([]any)) != 1 {
		t.Fatal(v)
	}
}
