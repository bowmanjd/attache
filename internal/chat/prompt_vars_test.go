package chat

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/bowmanjd/attache/internal/config"
	"github.com/bowmanjd/attache/internal/events"
	"github.com/bowmanjd/attache/internal/store"
)

func TestSystemPromptSaysWhoIsTalking(t *testing.T) {
	cfg := config.Default()
	cfg.StateDir, cfg.PromptsDir = t.TempDir(), t.TempDir()
	for _, name := range []string{"web-system", "voice-live-system"} {
		text := "one={{.MemberName}} many={{.MemberList}} at={{.SatelliteID}}"
		if err := os.WriteFile(filepath.Join(cfg.PromptsDir, name+".md"), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	hub := events.NewHub(1)
	defer hub.Close()
	svc := NewService(cfg, st, nil, hub)
	defer svc.Close()
	satellite := "assist_satellite.kitchen"

	for _, tc := range []struct {
		conv store.Conversation
		want string
	}{
		{store.Conversation{Owner: "alice", Origin: "web", Participants: []string{"alice"}}, "one=alice many= at="},
		{store.Conversation{Owner: "alice", Origin: "web", Participants: []string{"alice", "bob"}}, "one= many=alice, bob at="},
		{store.Conversation{Owner: "household", Origin: "web"}, "one= many= at="},
		{store.Conversation{Owner: "alice", Origin: "voice_live", VoiceSatelliteID: &satellite}, "one=alice many= at=assist_satellite.kitchen"},
	} {
		if got := svc.conversationSpec(tc.conv).AppendSystemPrompt; got != tc.want {
			t.Errorf("%s with %v: prompt = %q, want %q", tc.conv.Owner, tc.conv.Participants, got, tc.want)
		}
	}
}
