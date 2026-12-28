package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bowmanjd/attache/internal/history"
	"github.com/bowmanjd/attache/internal/store"
)

func show(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out, errOut bytes.Buffer
	err := runWithIO(append([]string{"show"}, args...), strings.NewReader(""), &out, &errOut)
	return out.String(), err
}

// newShowState makes a voice Conversation with one answered turn and one stopped turn.
func newShowState(t *testing.T) (stateDir, convID string, st *store.Store) {
	t.Helper()
	ctx := context.Background()
	stateDir = t.TempDir()
	st, err := store.Open(filepath.Join(stateDir, "attache.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })

	conv, err := st.CreateConversation(ctx, store.CreateConversationParams{
		Owner: "alice", Title: "Porch light", Origin: "voice_live", VoiceSatelliteID: "assist_satellite.kitchen",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertVoiceBinding(ctx, store.UpsertVoiceBindingParams{
		HAConversationID: "01HACONVERSATION", ConversationID: conv.ID,
	}); err != nil {
		t.Fatal(err)
	}
	for _, m := range []struct{ kind, name, body, at string }{
		{"member", "Alice", "Is the porch light on?", "2026-12-26T16:00:01Z"},
		// The same second as the tool call that led to it.
		{"agent", "Atty", "The porch light is on.", "2026-12-26T16:00:03Z"},
		{"member", "Alice", "Turn it off", "2026-12-26T16:01:00Z"},
	} {
		msg, err := st.CreateMessage(ctx, store.CreateMessageParams{
			ConversationID: conv.ID, SenderKind: m.kind, SenderDisplayName: m.name, BodyMarkdown: m.body, SentToAgent: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.DB().Exec(`UPDATE messages SET created_at = ? WHERE id = ?`, m.at, msg.ID); err != nil {
			t.Fatal(err)
		}
	}

	session := filepath.Join(stateDir, "session.jsonl")
	lines := []string{
		`{"type":"session","version":3,"id":"s","timestamp":"2026-12-26T16:00:00.000Z"}`,
		`{"type":"message","id":"e1","parentId":null,"timestamp":"2026-12-26T16:00:01.200Z","message":{"role":"user","content":[{"type":"text","text":"Is the porch light on?"}]}}`,
		`{"type":"message","id":"e2","parentId":"e1","timestamp":"2026-12-26T16:00:03.100Z","message":{"role":"assistant","content":[{"type":"thinking","thinking":"Check the state."},{"type":"text","text":"Let me look."},{"type":"toolCall","id":"c1","name":"bash","arguments":{"command":"cat a && cat b"}}]}}`,
		`{"type":"message","id":"e3","parentId":"e2","timestamp":"2026-12-26T16:00:03.200Z","message":{"role":"toolResult","toolCallId":"c1","toolName":"bash","content":[{"type":"text","text":"` + strings.Repeat("x", 2000) + `END"}],"isError":false}}`,
		`{"type":"message","id":"e4","parentId":"e3","timestamp":"2026-12-26T16:00:03.300Z","message":{"role":"assistant","content":[{"type":"text","text":"The porch light is on."}]}}`,
		`{"type":"message","id":"e5","parentId":"e4","timestamp":"2026-12-26T16:01:00.500Z","message":{"role":"user","content":[{"type":"text","text":"Turn it off"}]}}`,
		`{"type":"message","id":"e6","parentId":"e5","timestamp":"2026-12-26T16:01:02.000Z","message":{"role":"assistant","content":[{"type":"toolCall","id":"c2","name":"ha_request","arguments":{"entity":"light.porch"}}]}}`,
		`{"type":"message","id":"e7","parentId":"e6","timestamp":"2026-12-26T16:01:03.000Z","message":{"role":"assistant","content":[],"stopReason":"aborted","errorMessage":"Request was aborted"}}`,
	}
	if err := os.WriteFile(session, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := st.SetConversationAgentFilePath(ctx, conv.ID, session); err != nil {
		t.Fatal(err)
	}
	return stateDir, conv.ID, st
}

func TestShowPrintsMessagesAndStepsInOrder(t *testing.T) {
	stateDir, convID, _ := newShowState(t)

	// A flag after the conversation must still count.
	out, err := show(t, convID, "--state-dir", stateDir)
	if err != nil {
		t.Fatal(err)
	}
	pos := 0
	for _, want := range []string{
		"Origin: voice_live",
		"Satellite: assist_satellite.kitchen",
		"Home Assistant conversation: 01HACONVERSATION",
		"Is the porch light on?",
		"Check the state.",
		"Let me look.",
		"tool: bash",
		"cat a && cat b",
		"[503 more characters; use --full]",
		"The porch light is on.",
		"Turn it off",
		"tool: ha_request",
		"(empty or not finished)",
		"Request was aborted",
	} {
		i := strings.Index(out[pos:], want)
		if i < 0 {
			t.Fatalf("missing or out of order: %q in:\n%s", want, out)
		}
		pos += i + len(want)
	}
	if n := strings.Count(out, "The porch light is on."); n != 1 {
		t.Errorf("answer printed %d times, want 1", n)
	}

	full, err := show(t, "--state-dir", stateDir, "--full", convID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(full, "xEND") || strings.Contains(full, "more characters") {
		t.Error("--full shortened a tool result")
	}
}

func TestShowFindsConversation(t *testing.T) {
	stateDir, convID, st := newShowState(t)
	task, err := st.CreateVoiceTask(context.Background(), store.CreateVoiceTaskParams{ConversationID: convID})
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{
		"--last", convID, "https://attache.example/c/" + convID + "?x=1#end", task.ID, "01HACONVERSATION",
	} {
		out, err := show(t, "--state-dir", stateDir, "--json", target)
		if err != nil {
			t.Errorf("show %s: %v", target, err)
			continue
		}
		var got history.History
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatal(err)
		}
		if got.Conversation.ID != convID || len(got.Entries) != 8 {
			t.Errorf("show %s = %s with %d entries, want %s with 8", target, got.Conversation.ID, len(got.Entries), convID)
		}
	}

	list, err := show(t, "--state-dir", stateDir)
	if err != nil || !strings.Contains(list, convID) || !strings.Contains(list, "voice_live") {
		t.Errorf("list = %q, %v", list, err)
	}
	if _, err := show(t, "--state-dir", stateDir, "conv_missing"); err == nil {
		t.Error("an unknown conversation should fail")
	}
	if _, err := show(t, "--state-dir", stateDir, "--last", convID); err == nil {
		t.Error("--last with a conversation should fail")
	}
}

func TestShowReportsMissingSessionFile(t *testing.T) {
	stateDir, convID, _ := newShowState(t)
	if err := os.Remove(filepath.Join(stateDir, "session.jsonl")); err != nil {
		t.Fatal(err)
	}
	out, err := show(t, "--state-dir", stateDir, convID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Thinking and tool calls are missing") || !strings.Contains(out, "The porch light is on.") {
		t.Errorf("output:\n%s", out)
	}
}

func TestShowNeedsNoWriteAccess(t *testing.T) {
	stateDir, convID, st := newShowState(t)
	readOnly := func() {
		t.Helper()
		files, err := filepath.Glob(filepath.Join(stateDir, "attache.db*"))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			if err := os.Chmod(f, 0o400); err != nil {
				t.Fatal(err)
			}
			defer os.Chmod(f, 0o600)
		}
		if err := os.Chmod(stateDir, 0o500); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(stateDir, 0o700)
		if out, err := show(t, "--state-dir", stateDir, convID); err != nil || !strings.Contains(out, "tool: ha_request") {
			t.Errorf("show = %v\n%s", err, out)
		}
	}
	readOnly()
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	readOnly()

	empty := filepath.Join(t.TempDir(), "nothing")
	if _, err := show(t, "--state-dir", empty); err == nil || !strings.Contains(err.Error(), "--state-dir") {
		t.Errorf("missing database error = %v", err)
	}
	if _, err := os.Stat(empty); !os.IsNotExist(err) {
		t.Error("show created the state directory")
	}
}

func TestLocalCommandsUseConfigFromEnvironment(t *testing.T) {
	stateDir, convID, _ := newShowState(t)
	cfgPath := filepath.Join(t.TempDir(), "attache.json")
	if err := os.WriteFile(cfgPath, []byte(`{"state_dir":"`+stateDir+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ATTACHE_CONFIG", cfgPath)
	t.Chdir(t.TempDir())

	if out, err := show(t); err != nil || !strings.Contains(out, convID) {
		t.Errorf("show = %q, %v", out, err)
	}
	if _, err := show(t, "--state-dir", t.TempDir()); err == nil {
		t.Error("--state-dir should win over ATTACHE_CONFIG")
	}
	var out, errOut bytes.Buffer
	if err := runWithIO([]string{"token", "list"}, strings.NewReader(""), &out, &errOut); err != nil {
		t.Errorf("token list: %v", err)
	}
	if _, err := os.Stat("attache-state"); !os.IsNotExist(err) {
		t.Error("token list ignored ATTACHE_CONFIG and made a new state directory")
	}
}
