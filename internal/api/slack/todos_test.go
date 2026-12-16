package slack

import (
	"encoding/json"
	"github.com/sameoldchat/sameoldchat/internal/auth"
	"github.com/sameoldchat/sameoldchat/internal/domain"
	"strings"
	"testing"
)

func TestTodosWebAPI(t *testing.T) {
	handler, _ := testFixtureAs(true, domain.TokenUser, auth.ScopeTodosRead, auth.ScopeTodosWrite, auth.ScopeChatWrite)
	call := func(path, body, want string) map[string]any {
		t.Helper()
		res := callSlackForm(t, handler, path, body)
		var out map[string]any
		if err := json.Unmarshal(res.Body.Bytes(), &out); err != nil || !strings.Contains(res.Body.String(), want) {
			t.Fatalf("%s: %s (%v), want %s", path, res.Body.String(), err, want)
		}
		return out
	}
	call("/api/todos.create", "", "title_required")
	call("/api/todos.create", "title=x&date_due=1", "invalid_arguments")
	call("/api/todos.create", "channel_id=C1", "invalid_arguments")
	id := call("/api/todos.create", "title=Milk&date_due=123", `"date_due":123`)["todo"].(map[string]any)["id"].(string)
	call("/api/todos.update", "todo_id="+id, "no_fields_to_update")
	call("/api/todos.update", "todo_id="+id+"&status=snoozed", "date_snoozed_until_required")
	call("/api/todos.update", "todo_id="+id+"&title=Bread&date_due=0&status=snoozed&date_snoozed_until=4102444800", "Bread")
	call("/api/todos.list", "", `"todos":[]`)
	snoozed := call("/api/todos.list", "status=snoozed", "4102444800")["todos"].([]any)[0].(map[string]any)
	if _, ok := snoozed["date_due"]; ok {
		t.Fatal("due date not cleared")
	}
	call("/api/todos.update", "todo_id="+id+"&status=completed", "date_completed")
	call("/api/todos.list", "status=completed", "Bread")
	call("/api/todos.update", "todo_id="+id+"&status=pending", `"status":"pending"`)
	call("/api/todos.create", "title=Coffee&date_due=200", `"ok":true`)
	cursor := call("/api/todos.list", "limit=1", "Coffee")["response_metadata"].(map[string]any)["next_cursor"].(string)
	if cursor == "" {
		t.Fatal("missing cursor")
	}
	call("/api/todos.list", "cursor="+cursor, "Bread")
	call("/api/todos.list", "sort_direction=desc&cursor="+cursor, "invalid_cursor")
	ts := call("/api/chat.postMessage", "channel=C1&text=Review", `"ok":true`)["ts"].(string)
	msg := call("/api/todos.create", "title=ignored&channel_id=C1&message_ts="+ts, `"title":"Review"`)["todo"].(map[string]any)
	call("/api/todos.create", "channel_id=C1&message_ts="+ts, "already_saved")
	call("/api/todos.update", "todo_id="+msg["id"].(string)+"&title=override", "title_not_editable")
}
