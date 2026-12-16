package slack

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/sameoldchat/sameoldchat/internal/domain"
	"github.com/sameoldchat/sameoldchat/internal/store"
)

type connectionProvider struct {
	Value     string `json:"value"`
	Name      string `json:"name"`
	Connected *bool  `json:"is_connected"`
	URL       string `json:"auth_url"`
}

const connectionCallback = "someoldchat.connection.auth"

func connectionModal(provider connectionProvider) (string, error) {
	plain := func(value string) map[string]string { return map[string]string{"type": "plain_text", "text": value} }
	status := "Connect your " + provider.Name + " account"
	if *provider.Connected {
		status = "Connected to " + provider.Name
	}
	block := map[string]any{"type": "section", "text": plain(status)}
	if provider.URL != "" {
		u, err := url.Parse(provider.URL)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
			return "", domain.ErrInvalidView
		}
		if !*provider.Connected {
			block["accessory"] = map[string]any{"type": "button", "text": plain("Connect"), "url": u.String(), "action_id": "connect", "value": provider.Value}
		}
	}
	payload, err := json.Marshal(map[string]any{"type": "modal", "callback_id": connectionCallback, "title": plain("Account connection"), "close": plain("Close"), "blocks": []any{block}})
	return string(payload), err
}

func (h Handler) requestConnectionAuth(w http.ResponseWriter, r *http.Request) {
	p, ok := h.connectionPrincipal(w, r)
	if !ok {
		return
	}
	f, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	var provider connectionProvider
	target := domain.UserID(strings.TrimSpace(f["user_id"]))
	trigger := strings.TrimSpace(f["trigger_id"])
	if json.Unmarshal([]byte(f["primary_provider"]), &provider) != nil || strings.TrimSpace(provider.Name) == "" || strings.TrimSpace(provider.Value) == "" || provider.Connected == nil || trigger == "" && target == "" {
		writeError(w, "invalid_arguments")
		return
	}
	payload, err := connectionModal(provider)
	if err != nil {
		writeError(w, "invalid_arguments")
		return
	}
	result := map[string]any{"ok": true}
	if trigger != "" {
		view, err := h.Messages.OpenView(r.Context(), p.WorkspaceID, p.UserID, p.AppID, trigger, payload, "")
		if err != nil {
			if errors.Is(err, domain.ErrTriggerExpired) || errors.Is(err, domain.ErrTriggerExchanged) || errors.Is(err, domain.ErrInvalidTrigger) {
				writeError(w, "invalid_trigger")
				return
			}
			writeError(w, viewMethodError(err))
			return
		}
		target = view.UserID
	} else {
		view, err := h.Messages.CurrentModalView(r.Context(), p.WorkspaceID, target)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			writeError(w, viewMethodError(err))
			return
		}
		var marker struct {
			Callback string `json:"callback_id"`
		}
		if err == nil && view.AppID == p.AppID && view.UserID == target && json.Unmarshal([]byte(view.Payload), &marker) == nil && marker.Callback == connectionCallback {
			if _, err = h.Messages.UpdateView(r.Context(), p.WorkspaceID, p.UserID, p.AppID, string(view.ID), "", payload, view.Hash); err != nil {
				writeError(w, viewMethodError(err))
				return
			}
		} else {
			result["warning"] = "auth_modal_not_found"
			result["response_metadata"] = map[string]any{"warnings": []string{"auth_modal_not_found"}}
		}
	}
	status := domain.AppUserDisconnected
	if *provider.Connected {
		status = domain.AppUserConnected
	}
	if err := h.Messages.UpdateUserAppConnection(r.Context(), p.WorkspaceID, p.UserID, p.AppID, target, status); err != nil {
		writeError(w, mapServiceError(err, "app_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, result)
}
