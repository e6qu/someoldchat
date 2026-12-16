package slack

import (
	"cmp"
	"encoding/base64"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sameoldchat/sameoldchat/internal/auth"
	"github.com/sameoldchat/sameoldchat/internal/domain"
	"github.com/sameoldchat/sameoldchat/internal/store"
)

func (h Handler) userFields(w http.ResponseWriter, r *http.Request, scope auth.Scope) (auth.Principal, map[string]string, bool) {
	p, err := h.authenticate(r, scope)
	if err != nil {
		writeAuthError(w, err)
		return p, nil, false
	}
	if p.TokenType != domain.TokenUser {
		writeError(w, "not_allowed_token_type")
		return p, nil, false
	}
	f, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return p, nil, false
	}
	return p, f, true
}

func todoStatus(t domain.Todo, now int64) string {
	if t.Done() {
		return "completed"
	}
	if t.SnoozedUntil > now {
		return "snoozed"
	}
	return "pending"
}

func (h Handler) todoResponse(r *http.Request, t domain.Todo, now int64) (map[string]any, error) {
	status := todoStatus(t, now)
	result := map[string]any{"id": t.ID, "title": t.Title, "source_type": "manual", "status": status, "date_created": t.CreatedAt.Unix()}
	if t.Done() {
		result["date_completed"] = t.CompletedAt.Unix()
	}
	if status == "snoozed" {
		result["date_snoozed_until"] = t.SnoozedUntil
	}
	if t.Reminder.Scheduled() {
		result["date_due"] = t.Reminder.DueAt.Unix()
	}
	if t.Source.Set() {
		m, err := h.Messages.MessageAt(r.Context(), t.WorkspaceID, t.UserID, t.Source.Conversation, t.Source.Timestamp)
		if err != nil {
			return nil, err
		}
		if m.Deleted || m.ID != t.Source.MessageID {
			return nil, store.ErrNotFound
		}
		result["source_type"] = "message"
		result["message_ts"] = t.Source.Timestamp
		result["channel_id"] = t.Source.Conversation
		result["permalink"] = h.permalink(r, m)
		result["title"] = domain.TodoTitleFromMessage(m.Text)
	}
	return result, nil
}

func todoDate(raw string, clear bool) (int64, bool) {
	n, err := strconv.ParseUint(raw, 10, 32)
	return int64(n), err == nil && (n >= 2 || clear && n == 0)
}

func (h Handler) todosCreate(w http.ResponseWriter, r *http.Request) {
	p, f, ok := h.userFields(w, r, auth.ScopeTodosWrite)
	if !ok {
		return
	}
	req := domain.TodoRequest{SourceChannel: domain.ConversationID(f["channel_id"]), SourceTimestamp: domain.MessageTimestamp(f["message_ts"])}
	if (req.SourceChannel == "") != (req.SourceTimestamp == "") {
		writeError(w, "invalid_arguments")
		return
	}
	if raw, set := f["date_due"]; set {
		req.DateDue, ok = todoDate(raw, false)
		if !ok {
			writeError(w, "invalid_arguments")
			return
		}
	}
	if req.SourceChannel == "" {
		req.Title = strings.TrimSpace(f["title"])
		if req.Title == "" {
			writeError(w, "title_required")
			return
		}
		if utf8.RuneCountInString(req.Title) > 500 {
			writeError(w, "invalid_arguments")
			return
		}
	} else {
		msg, err := h.Messages.MessageAt(r.Context(), p.WorkspaceID, p.UserID, req.SourceChannel, req.SourceTimestamp)
		if err != nil || msg.Deleted {
			writeError(w, "message_not_found")
			return
		}
		if _, err = h.Messages.SavedItemForMessage(r.Context(), p.WorkspaceID, p.UserID, msg.ID); err == nil {
			writeError(w, "already_saved")
			return
		} else if !errors.Is(err, store.ErrNotFound) {
			writeError(w, mapServiceError(err, "message_not_found"))
			return
		}
	}
	t, err := h.Messages.CreateTodo(r.Context(), p.WorkspaceID, p.UserID, req)
	if err != nil {
		writeError(w, mapServiceError(err, "message_not_found"))
		return
	}
	h.writeTodo(w, r, t)
}

func (h Handler) writeTodo(w http.ResponseWriter, r *http.Request, t domain.Todo) {
	value, err := h.todoResponse(r, t, time.Now().Unix())
	if err != nil {
		writeError(w, mapServiceError(err, "invalid_todo_id"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "todo": value})
}

func (h Handler) todosUpdate(w http.ResponseWriter, r *http.Request) {
	p, f, ok := h.userFields(w, r, auth.ScopeTodosWrite)
	if !ok {
		return
	}
	id := domain.TodoID(f["todo_id"])
	if id == "" {
		writeError(w, "missing_argument")
		return
	}
	edit := domain.TodoEdit{Partial: true, Status: f["status"]}
	if _, set := f["status"]; set && !slices.Contains([]string{"completed", "pending", "snoozed"}, edit.Status) {
		writeError(w, "invalid_arguments")
		return
	}
	if edit.Status == "snoozed" && f["date_snoozed_until"] == "" {
		writeError(w, "date_snoozed_until_required")
		return
	}
	if raw, set := f["date_snoozed_until"]; set && (edit.Status == "" || edit.Status == "snoozed") {
		edit.SnoozedUntil, ok = todoDate(raw, false)
		if !ok || edit.SnoozedUntil <= time.Now().Unix() {
			writeError(w, "invalid_arguments")
			return
		}
	}
	if raw, set := f["date_due"]; set {
		n, valid := todoDate(raw, true)
		if !valid {
			writeError(w, "invalid_arguments")
			return
		}
		edit.DateDue = &n
	}
	if raw, set := f["title"]; set {
		edit.Title = strings.TrimSpace(raw)
		if edit.Title == "" || utf8.RuneCountInString(edit.Title) > 500 {
			writeError(w, "invalid_arguments")
			return
		}
	}
	if edit.Status == "" && edit.Title == "" && edit.DateDue == nil && edit.SnoozedUntil == 0 {
		writeError(w, "no_fields_to_update")
		return
	}
	t, err := h.Messages.TodoInfo(r.Context(), p.WorkspaceID, p.UserID, id)
	if err != nil {
		writeError(w, mapServiceError(err, "invalid_todo_id"))
		return
	}
	if t.Source.Set() {
		if _, err = h.todoResponse(r, t, time.Now().Unix()); err != nil {
			writeError(w, mapServiceError(err, "invalid_todo_id"))
			return
		}
		if edit.Title != "" {
			writeError(w, "title_not_editable")
			return
		}
	}
	t, err = h.Messages.EditTodo(r.Context(), p.WorkspaceID, p.UserID, id, edit)
	if errors.Is(err, domain.ErrInvalidTodo) {
		writeError(w, "invalid_arguments")
		return
	}
	if err != nil {
		writeError(w, mapServiceError(err, "invalid_todo_id"))
		return
	}
	h.writeTodo(w, r, t)
}

func (h Handler) todosList(w http.ResponseWriter, r *http.Request) {
	p, f, ok := h.userFields(w, r, auth.ScopeTodosRead)
	if !ok {
		return
	}
	status, by, direction := cmp.Or(f["status"], "pending"), cmp.Or(f["sort_by"], "date_due"), cmp.Or(f["sort_direction"], "asc")
	limit, err := strconv.Atoi(cmp.Or(f["limit"], "20"))
	if err != nil || limit < 1 || limit > 50 || !slices.Contains([]string{"all", "pending", "completed", "snoozed"}, status) || (by != "date_due" && by != "date_created") || (direction != "asc" && direction != "desc") {
		writeError(w, "invalid_arguments")
		return
	}
	now := time.Now().UTC()
	var items []domain.Todo
	for _, done := range []bool{false, true} {
		if status != "all" && done != (status == "completed") {
			continue
		}
		q := domain.TodoQuery{Done: done, Now: now, Page: domain.PageRequest{Limit: 200}}
		for {
			page, err := h.Messages.Todos(r.Context(), p.WorkspaceID, p.UserID, q)
			if err != nil {
				writeError(w, mapServiceError(err, "invalid_arguments"))
				return
			}
			for _, t := range page.Items {
				if status == "all" || todoStatus(t, now.Unix()) == status {
					items = append(items, t)
				}
			}
			if !page.HasMore {
				break
			}
			q.Page.Cursor = page.NextCursor
		}
	}
	date := func(t domain.Todo) int64 {
		if by == "date_created" {
			return t.CreatedAt.Unix()
		}
		if !t.Reminder.Scheduled() {
			return 1 << 62
		}
		return t.Reminder.DueAt.Unix()
	}
	slices.SortFunc(items, func(a, b domain.Todo) int {
		c := cmp.Or(cmp.Compare(date(a), date(b)), cmp.Compare(a.ID, b.ID))
		if direction == "desc" {
			return -c
		}
		return c
	})
	cursor := func(id domain.TodoID) string {
		return base64.RawURLEncoding.EncodeToString([]byte(status + ":" + by + ":" + direction + ":" + string(id)))
	}
	if raw := f["cursor"]; raw != "" {
		i := slices.IndexFunc(items, func(t domain.Todo) bool { return cursor(t.ID) == raw })
		if i < 0 {
			writeError(w, "invalid_cursor")
			return
		}
		items = items[i+1:]
	}
	values := make([]map[string]any, 0, limit)
	next, last := "", ""
	for _, t := range items {
		value, err := h.todoResponse(r, t, now.Unix())
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			writeError(w, mapServiceError(err, "invalid_arguments"))
			return
		}
		if len(values) == limit {
			next = last
			break
		}
		values = append(values, value)
		last = cursor(t.ID)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "todos": values, "response_metadata": map[string]string{"next_cursor": next}})
}
