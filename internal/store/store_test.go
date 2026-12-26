package store_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/bowmanjd/attache/internal/store"
)

func TestOpenCreatesWALAndAllThirteenTables(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "attache.db")

	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer st.Close()

	var journalMode string
	if err := st.DB().QueryRowContext(ctx, "PRAGMA journal_mode;").Scan(&journalMode); err != nil {
		t.Fatalf("query journal_mode: %v", err)
	}
	if journalMode != "wal" {
		t.Errorf("journal_mode = %q, want wal", journalMode)
	}

	var foreignKeys int
	if err := st.DB().QueryRowContext(ctx, "PRAGMA foreign_keys;").Scan(&foreignKeys); err != nil {
		t.Fatalf("query foreign_keys: %v", err)
	}
	if foreignKeys != 1 {
		t.Errorf("foreign_keys = %d, want 1", foreignKeys)
	}

	wantTables := []string{
		"conversations",
		"participants",
		"messages",
		"messages_fts",
		"conversations_fts",
		"attachments",
		"auth_sessions",
		"api_tokens",
		"push_subscriptions",
		"gateway_state",
		"voice_tasks",
		"voice_bindings",
		"external_accounts",
		"conversation_links",
	}
	for _, tbl := range wantTables {
		var name string
		err := st.DB().QueryRowContext(ctx, "SELECT name FROM sqlite_master WHERE type='table' AND name = ?", tbl).Scan(&name)
		if err != nil {
			t.Errorf("table %q missing: %v", tbl, err)
		}
	}

	var idxName string
	err = st.DB().QueryRowContext(ctx, "SELECT name FROM sqlite_master WHERE type='index' AND name='idx_messages_source_unique'").Scan(&idxName)
	if err != nil {
		t.Errorf("index idx_messages_source_unique missing: %v", err)
	}
}

func TestConversationMessageLifecycleAndFTS(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "attache.db"))
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer st.Close()

	conv, err := st.CreateConversation(ctx, store.CreateConversationParams{
		Owner:        "alice",
		Title:        "New Conversation",
		Origin:       "web",
		Participants: []string{"alice"},
	})
	if err != nil {
		t.Fatalf("CreateConversation() error = %v", err)
	}
	if conv.ID == "" {
		t.Fatal("expected non-empty conversation ID")
	}

	m1, err := st.CreateMessage(ctx, store.CreateMessageParams{
		ConversationID:    conv.ID,
		SenderKind:        "member",
		SenderID:          "alice",
		SenderDisplayName: "alice",
		BodyMarkdown:      "How do I roast root vegetables?",
		SentToAgent:       true,
	})
	if err != nil {
		t.Fatalf("CreateMessage m1 error = %v", err)
	}
	m2, err := st.CreateMessage(ctx, store.CreateMessageParams{
		ConversationID:    conv.ID,
		SenderKind:        "agent",
		SenderDisplayName: "Atty",
		BodyMarkdown:      "Toss carrots and parsnips in olive oil at 425F.",
		SentToAgent:       true,
	})
	if err != nil {
		t.Fatalf("CreateMessage m2 error = %v", err)
	}
	if m2.ID <= m1.ID {
		t.Errorf("expected monotonic message IDs, got m1=%d m2=%d", m1.ID, m2.ID)
	}

	// Cursor pagination: after m1 should return only m2.
	after, err := st.ListMessages(ctx, conv.ID, store.MessageListOptions{AfterID: m1.ID, Limit: 50})
	if err != nil {
		t.Fatalf("ListMessages(after) error = %v", err)
	}
	if len(after) != 1 || after[0].ID != m2.ID {
		t.Fatalf("ListMessages(after) = %+v, want only m2 (%d)", after, m2.ID)
	}

	// Search by message body via FTS5.
	hits, err := st.ListConversations(ctx, "alice", store.ConversationListOptions{Query: "parsnips"})
	if err != nil {
		t.Fatalf("ListConversations(query=parsnips) error = %v", err)
	}
	if len(hits) != 1 || hits[0].ID != conv.ID {
		t.Fatalf("FTS message search = %+v, want conv %s", hits, conv.ID)
	}

	// Search by updated title via FTS5.
	if err := st.UpdateConversationTitle(ctx, conv.ID, "Winter Dinner Ideas", "manual"); err != nil {
		t.Fatalf("UpdateConversationTitle error = %v", err)
	}
	titleHits, err := st.ListConversations(ctx, "alice", store.ConversationListOptions{Query: "Winter"})
	if err != nil {
		t.Fatalf("ListConversations(query=Winter) error = %v", err)
	}
	if len(titleHits) != 1 || titleHits[0].ID != conv.ID {
		t.Fatalf("FTS title search = %+v, want conv %s", titleHits, conv.ID)
	}

	// Non-participant must not see the conversation.
	bobHits, err := st.ListConversations(ctx, "bob", store.ConversationListOptions{Query: "parsnips"})
	if err != nil {
		t.Fatalf("ListConversations(bob) error = %v", err)
	}
	if len(bobHits) != 0 {
		t.Errorf("non-participant saw conversations: %+v", bobHits)
	}

	// Duplicate source_platform + source_message_id rejected by unique index.
	_, err = st.CreateMessage(ctx, store.CreateMessageParams{
		ConversationID:    conv.ID,
		SenderKind:        "outside",
		SenderDisplayName: "Guest",
		BodyMarkdown:      "Hello",
		SentToAgent:       true,
		SourcePlatform:    "bridge-x",
		SourceMessageID:   "ext-1",
	})
	if err != nil {
		t.Fatalf("first external message failed: %v", err)
	}
	_, err = st.CreateMessage(ctx, store.CreateMessageParams{
		ConversationID:    conv.ID,
		SenderKind:        "outside",
		SenderDisplayName: "Guest",
		BodyMarkdown:      "Hello duplicate",
		SentToAgent:       true,
		SourcePlatform:    "bridge-x",
		SourceMessageID:   "ext-1",
	})
	if err == nil {
		t.Error("expected duplicate (source_platform, source_message_id) to fail")
	}
}
