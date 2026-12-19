package huddlesfu

import (
	"errors"
	"testing"

	"github.com/pion/webrtc/v4"
)

func TestCloseCallbackCannotRemoveRejoinedParticipant(t *testing.T) {
	manager, err := NewManager(nil, Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	room, err := manager.room("workspace", "call", "receiver")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.room("workspace", "call", "publisher"); err != nil {
		t.Fatal(err)
	}
	room.mu.Lock()
	previous := room.peers["publisher"]
	room.mu.Unlock()
	manager.Leave("call", "publisher")
	if !room.has("receiver") || room.has("publisher") {
		t.Fatal("leave affected the wrong participants")
	}
	if _, err := manager.room("workspace", "call", "publisher"); err != nil {
		t.Fatal(err)
	}
	// Simulate the asynchronous close from the departed connection.
	room.leave("publisher", previous)
	if !room.has("publisher") {
		t.Fatal("old connection evicted its replacement")
	}
	room.mu.Lock()
	current := room.peers["publisher"]
	room.mu.Unlock()
	manager.End("call")
	if !room.empty() || current.pc.SignalingState() != webrtc.SignalingStateClosed {
		t.Fatal("ended call retained media connections")
	}
	if err := manager.Signal("call", "publisher", Signal{Kind: "screen_on"}); !errors.Is(err, ErrClosed) {
		t.Fatalf("signal after end: %v", err)
	}
}
