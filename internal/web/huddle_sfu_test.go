package web

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/sameoldchat/sameoldchat/internal/auth"
	"github.com/sameoldchat/sameoldchat/internal/huddlesfu"
	"github.com/sameoldchat/sameoldchat/internal/service"
)

func TestHuddleSignallingRequiresMembershipAndAnActiveMediaConnection(t *testing.T) {
	repo, _ := browserWorkspace(t, auth.AllScopes())
	authenticator, err := auth.NewBrowser(repo)
	if err != nil {
		t.Fatal(err)
	}
	manager, err := huddlesfu.NewManager(HuddleSignalEmitter{Store: repo}, huddlesfu.Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	h := Handler{Messages: service.Messages{Store: repo}, Authenticator: authenticator, SFU: manager}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /app/huddle/sfu/signal", h.huddleSFUSignal)
	call, err := h.startHuddle(t.Context(), "T1", "U1", "Cdev")
	if err != nil {
		t.Fatal(err)
	}
	send := func() int {
		return postForm(t, mux, "/app/huddle/sfu/signal", url.Values{"call_id": {string(call.ID)}, "kind": {"candidate"}, "candidate": {"candidate:1"}}.Encode(), false).Code
	}
	if status := send(); status != http.StatusConflict {
		t.Fatalf("candidate before offer returned %d", status)
	}
	if _, err := h.endHuddle(t.Context(), "T1", "U1", "Cdev"); err != nil {
		t.Fatal(err)
	}
	if status := send(); status != http.StatusForbidden {
		t.Fatalf("candidate after end returned %d", status)
	}
}
