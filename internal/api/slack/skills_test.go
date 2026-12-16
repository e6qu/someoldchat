package slack

import (
	"github.com/sameoldchat/sameoldchat/internal/auth"
	"github.com/sameoldchat/sameoldchat/internal/domain"
	"net/url"
	"strings"
	"testing"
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
