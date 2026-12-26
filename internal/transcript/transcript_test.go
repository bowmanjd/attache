package transcript_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bowmanjd/attache/internal/config"
	"github.com/bowmanjd/attache/internal/store"
	"github.com/bowmanjd/attache/internal/transcript"
)

func TestWriterDisabledWhenUnconfigured(t *testing.T) {
	w := transcript.New(config.TranscriptsConfig{})
	conv := store.Conversation{
		ID:        "conv_1",
		Owner:     "alice",
		Title:     "Empty config",
		CreatedAt: "2026-12-26T16:00:00Z",
		UpdatedAt: "2026-12-26T16:05:00Z",
	}
	if p := w.Path(conv); p != "" {
		t.Fatalf("Path() = %q, want empty when unconfigured", p)
	}
	if err := w.Write(conv, nil); err != nil {
		t.Fatalf("Write() unexpected error: %v", err)
	}
	if err := w.Delete(conv); err != nil {
		t.Fatalf("Delete() unexpected error: %v", err)
	}
}

func TestWriterMemberAndHouseholdTranscriptsImmutableFilenameAndDelete(t *testing.T) {
	base := t.TempDir()
	w := transcript.New(config.TranscriptsConfig{
		MemberDirTemplate: filepath.Join(base, "{member}", "conversations"),
		HouseholdDir:      filepath.Join(base, "shared", "conversations"),
	})

	conv := store.Conversation{
		ID:           "conv_abc123",
		Owner:        "alice",
		Title:        "Winter Dinner: Root Vegetables",
		TitleSource:  "auto",
		Origin:       "web",
		Participants: []string{"alice", "bob"},
		CreatedAt:    "2026-12-26T16:00:00Z",
		UpdatedAt:    "2026-12-26T16:05:00Z",
	}
	msgs := []store.Message{
		{
			ID:                1,
			ConversationID:    conv.ID,
			SenderKind:        "member",
			SenderDisplayName: "alice",
			BodyMarkdown:      "How do I roast parsnips?",
			CreatedAt:         "2026-12-26T16:00:00Z",
		},
		{
			ID:                2,
			ConversationID:    conv.ID,
			SenderKind:        "agent",
			SenderDisplayName: "Atty",
			BodyMarkdown:      "Toss them in olive oil at 425F.",
			CreatedAt:         "2026-12-26T16:01:00Z",
		},
	}

	if err := w.Write(conv, msgs); err != nil {
		t.Fatalf("Write() error: %v", err)
	}

	wantPath := filepath.Join(base, "alice", "conversations", "2026-12-26_conv_abc123.md")
	if got := w.Path(conv); got != wantPath {
		t.Fatalf("Path() = %q, want %q", got, wantPath)
	}

	raw, err := os.ReadFile(wantPath)
	if err != nil {
		t.Fatalf("read transcript: %v", err)
	}
	content := string(raw)

	for _, wantLine := range []string{
		"---",
		"member: alice",
		"domain: home",
		"source: attache",
		"conversation_id: conv_abc123",
		`title: "Winter Dinner: Root Vegetables"`,
		"participants: [alice, bob]",
		"created_at: 2026-12-26T16:00:00Z",
		"updated_at: 2026-12-26T16:05:00Z",
		"How do I roast parsnips?",
		"Toss them in olive oil at 425F.",
	} {
		if !strings.Contains(content, wantLine) {
			t.Errorf("transcript missing %q:\n%s", wantLine, content)
		}
	}

	// Renaming the Conversation updates frontmatter in place without moving the filename.
	conv.Title = "Roasted Parsnips Recipe"
	conv.UpdatedAt = "2026-12-26T16:10:00Z"
	if err := w.Write(conv, msgs); err != nil {
		t.Fatalf("Write() after rename error: %v", err)
	}

	entries, err := os.ReadDir(filepath.Dir(wantPath))
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "2026-12-26_conv_abc123.md" {
		t.Fatalf("unexpected files after rename: %v", entries)
	}
	raw2, _ := os.ReadFile(wantPath)
	if !strings.Contains(string(raw2), "Roasted Parsnips Recipe") || !strings.Contains(string(raw2), "updated_at: 2026-12-26T16:10:00Z") {
		t.Fatalf("renamed transcript not updated:\n%s", string(raw2))
	}

	// Delete removes the transcript file and succeeds if called again.
	if err := w.Delete(conv); err != nil {
		t.Fatalf("Delete() error: %v", err)
	}
	if _, err := os.Stat(wantPath); !os.IsNotExist(err) {
		t.Fatalf("expected transcript removed, stat err = %v", err)
	}
	if err := w.Delete(conv); err != nil {
		t.Fatalf("second Delete() should be idempotent, got: %v", err)
	}

	// Household Conversation writes under HouseholdDir with member: shared.
	houseConv := store.Conversation{
		ID:           "conv_house1",
		Owner:        "household",
		Title:        "Grocery List",
		Participants: []string{"alice", "bob"},
		CreatedAt:    "2026-12-27T09:00:00Z",
		UpdatedAt:    "2026-12-27T09:00:00Z",
	}
	if err := w.Write(houseConv, nil); err != nil {
		t.Fatalf("Write(household) error: %v", err)
	}
	housePath := filepath.Join(base, "shared", "conversations", "2026-12-27_conv_house1.md")
	houseRaw, err := os.ReadFile(housePath)
	if err != nil {
		t.Fatalf("read household transcript: %v", err)
	}
	if !strings.Contains(string(houseRaw), "member: shared") {
		t.Fatalf("expected member: shared in household transcript:\n%s", string(houseRaw))
	}
}
