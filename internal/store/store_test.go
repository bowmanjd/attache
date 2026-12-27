package store_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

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
		"research_tasks",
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

func TestAuthSessionsAndAPITokens(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "attache.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	expires := now.Add(30 * 24 * time.Hour)

	if err := st.CreateAuthSession(ctx, "hash-1", "alice", now, now, expires); err != nil {
		t.Fatalf("CreateAuthSession: %v", err)
	}
	sess, err := st.GetAuthSession(ctx, "hash-1")
	if err != nil {
		t.Fatalf("GetAuthSession: %v", err)
	}
	if sess.MemberID != "alice" || !sess.ExpiresAt.Equal(expires) {
		t.Fatalf("unexpected session: %+v", sess)
	}

	later := now.Add(5 * 24 * time.Hour)
	newExpires := later.Add(30 * 24 * time.Hour)
	if err := st.TouchAuthSession(ctx, "hash-1", later, newExpires); err != nil {
		t.Fatalf("TouchAuthSession: %v", err)
	}
	sess, err = st.GetAuthSession(ctx, "hash-1")
	if err != nil || !sess.ExpiresAt.Equal(newExpires) || !sess.LastSeenAt.Equal(later) {
		t.Fatalf("touched session = %+v, err = %v", sess, err)
	}
	if err := st.DeleteAuthSession(ctx, "hash-1"); err != nil {
		t.Fatalf("DeleteAuthSession: %v", err)
	}
	if _, err := st.GetAuthSession(ctx, "hash-1"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected ErrNotFound after delete, got %v", err)
	}

	// API tokens: member and bridge.
	aliceTok, err := st.CreateAPIToken(ctx, store.CreateAPITokenParams{
		TokenHash: "sha256-alice-1",
		Name:      "laptop",
		Kind:      "member",
		MemberID:  "alice",
	})
	if err != nil {
		t.Fatalf("CreateAPIToken(member): %v", err)
	}
	bridgeTok, err := st.CreateAPIToken(ctx, store.CreateAPITokenParams{
		TokenHash: "sha256-bridge-1",
		Name:      "discord-main",
		Kind:      "bridge",
		Platform:  "discord",
	})
	if err != nil {
		t.Fatalf("CreateAPIToken(bridge): %v", err)
	}

	// Member list returns ONLY that member's member tokens (never bridge tokens).
	aliceTokens, err := st.ListMemberAPITokens(ctx, "alice")
	if err != nil || len(aliceTokens) != 1 || aliceTokens[0].ID != aliceTok.ID {
		t.Fatalf("ListMemberAPITokens(alice) = %+v, err = %v", aliceTokens, err)
	}
	bobTokens, err := st.ListMemberAPITokens(ctx, "bob")
	if err != nil || len(bobTokens) != 0 {
		t.Fatalf("ListMemberAPITokens(bob) = %+v, err = %v", bobTokens, err)
	}

	// Admin list returns both.
	allTokens, err := st.ListAllAPITokens(ctx, "")
	if err != nil || len(allTokens) != 2 {
		t.Fatalf("ListAllAPITokens = %+v, err = %v", allTokens, err)
	}

	// Bob cannot revoke Alice's token; Alice cannot revoke a bridge token.
	if err := st.RevokeMemberAPIToken(ctx, aliceTok.ID, "bob", now); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected ErrNotFound when bob revokes alice's token, got %v", err)
	}
	if err := st.RevokeMemberAPIToken(ctx, bridgeTok.ID, "alice", now); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected ErrNotFound when member revokes bridge token, got %v", err)
	}

	// Alice can revoke her own token; admin can revoke bridge token.
	if err := st.RevokeMemberAPIToken(ctx, aliceTok.ID, "alice", now); err != nil {
		t.Fatalf("RevokeMemberAPIToken: %v", err)
	}
	gotAlice, err := st.GetAPITokenByHash(ctx, "sha256-alice-1")
	if err != nil || gotAlice.RevokedAt == nil {
		t.Fatalf("expected revoked_at set, got %+v, err=%v", gotAlice, err)
	}
	if err := st.RevokeAPIToken(ctx, bridgeTok.ID, now); err != nil {
		t.Fatalf("RevokeAPIToken: %v", err)
	}
}

func TestBridgeExternalAccountsLinksAndIdempotentSourceMessage(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "attache.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	if err := st.UpsertExternalAccount(ctx, "discord", "u-100", "alice"); err != nil {
		t.Fatalf("UpsertExternalAccount: %v", err)
	}
	member, ok, err := st.LookupExternalAccount(ctx, "discord", "u-100")
	if err != nil || !ok || member != "alice" {
		t.Fatalf("LookupExternalAccount = (%q, %v, %v), want (alice, true, nil)", member, ok, err)
	}
	if _, ok, err := st.LookupExternalAccount(ctx, "discord", "u-999"); err != nil || ok {
		t.Fatalf("expected unmapped account lookup false, got ok=%v err=%v", ok, err)
	}

	c1, err := st.CreateConversation(ctx, store.CreateConversationParams{
		Owner: "household", Title: "Discord General", Origin: "bridge", Participants: []string{"alice", "bob"},
	})
	if err != nil {
		t.Fatal(err)
	}
	c2, err := st.CreateConversation(ctx, store.CreateConversationParams{
		Owner: "alice", Title: "Private Alice", Origin: "web", Participants: []string{"alice"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.LinkConversation(ctx, "discord", "chan-1", c1.ID); err != nil {
		t.Fatalf("LinkConversation: %v", err)
	}
	linked, err := st.IsConversationLinkedToPlatform(ctx, c1.ID, "discord")
	if err != nil || !linked {
		t.Fatalf("expected c1 linked to discord, got %v, %v", linked, err)
	}
	linkedPrivate, err := st.IsConversationLinkedToPlatform(ctx, c2.ID, "discord")
	if err != nil || linkedPrivate {
		t.Fatalf("expected c2 NOT linked to discord, got %v, %v", linkedPrivate, err)
	}
	listed, err := st.ListLinkedConversations(ctx, "discord", store.ConversationListOptions{})
	if err != nil || len(listed) != 1 || listed[0].ID != c1.ID {
		t.Fatalf("ListLinkedConversations = %+v, err = %v", listed, err)
	}

	// Idempotent source message creation.
	msg1, created1, err := st.CreateOrGetSourceMessage(ctx, store.CreateMessageParams{
		ConversationID:       c1.ID,
		SenderKind:           "outside",
		SenderDisplayName:    "Sam",
		BodyMarkdown:         "Hey everyone",
		SentToAgent:          true,
		SourcePlatform:       "discord",
		SourceExternalUserID: "u-999",
		SourceMessageID:      "msg-42",
	})
	if err != nil || !created1 {
		t.Fatalf("first CreateOrGetSourceMessage: created=%v err=%v", created1, err)
	}
	msg2, created2, err := st.CreateOrGetSourceMessage(ctx, store.CreateMessageParams{
		ConversationID:       c1.ID,
		SenderKind:           "outside",
		SenderDisplayName:    "Sam",
		BodyMarkdown:         "Hey everyone",
		SentToAgent:          true,
		SourcePlatform:       "discord",
		SourceExternalUserID: "u-999",
		SourceMessageID:      "msg-42",
	})
	if err != nil || created2 || msg2.ID != msg1.ID {
		t.Fatalf("duplicate CreateOrGetSourceMessage: created=%v id=%d want %d err=%v", created2, msg2.ID, msg1.ID, err)
	}
}

func TestFTS5ExternalContentPrefixSearchPunctuationAndDeleteIntegrity(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "attache.db"))
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer st.Close()

	// Verify FTS5 tables are external-content (no duplicated text storage).
	var msgFTSSQL, convFTSSQL string
	if err := st.DB().QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE name='messages_fts'`).Scan(&msgFTSSQL); err != nil {
		t.Fatalf("query messages_fts sql: %v", err)
	}
	if err := st.DB().QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE name='conversations_fts'`).Scan(&convFTSSQL); err != nil {
		t.Fatalf("query conversations_fts sql: %v", err)
	}
	for name, ddl := range map[string]string{"messages_fts": msgFTSSQL, "conversations_fts": convFTSSQL} {
		var contentTable string
		if name == "messages_fts" {
			contentTable = "content='messages'"
		} else {
			contentTable = "content='conversations'"
		}
		if !containsSubstring(ddl, contentTable) {
			t.Errorf("%s DDL missing %s: %s", name, contentTable, ddl)
		}
	}

	conv, err := st.CreateConversation(ctx, store.CreateConversationParams{
		Owner:        "alice",
		Title:        "Sourdough Baking Notes",
		Origin:       "web",
		Participants: []string{"alice"},
	})
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	if _, err := st.CreateMessage(ctx, store.CreateMessageParams{
		ConversationID:    conv.ID,
		SenderKind:        "member",
		SenderID:          "alice",
		SenderDisplayName: "alice",
		BodyMarkdown:      "Use 75% hydration and autolyse for 45 minutes.",
		SentToAgent:       true,
	}); err != nil {
		t.Fatalf("CreateMessage: %v", err)
	}

	// Prefix search across body and title.
	hits, err := st.ListConversations(ctx, "alice", store.ConversationListOptions{Query: "hydrat"})
	if err != nil {
		t.Fatalf("prefix body search error: %v", err)
	}
	if len(hits) != 1 || hits[0].ID != conv.ID {
		t.Fatalf("prefix body search = %+v, want %s", hits, conv.ID)
	}
	hits, err = st.ListConversations(ctx, "alice", store.ConversationListOptions{Query: "Sourdo"})
	if err != nil {
		t.Fatalf("prefix title search error: %v", err)
	}
	if len(hits) != 1 || hits[0].ID != conv.ID {
		t.Fatalf("prefix title search = %+v, want %s", hits, conv.ID)
	}

	// Punctuation-heavy queries must never cause FTS5 syntax errors.
	for _, q := range []string{`???`, `"unclosed`, `a*b:c-d`, `---`, `NOT OR AND`} {
		if _, err := st.ListConversations(ctx, "alice", store.ConversationListOptions{Query: q}); err != nil {
			t.Errorf("ListConversations(query=%q) unexpected error: %v", q, err)
		}
	}

	// Hard delete must remove messages and keep FTS5 external-content indexes valid.
	if err := st.DeleteConversation(ctx, conv.ID); err != nil {
		t.Fatalf("DeleteConversation: %v", err)
	}
	if _, err := st.DB().ExecContext(ctx, `INSERT INTO messages_fts(messages_fts) VALUES('integrity-check')`); err != nil {
		t.Fatalf("messages_fts integrity-check failed after DeleteConversation: %v", err)
	}
	if _, err := st.DB().ExecContext(ctx, `INSERT INTO conversations_fts(conversations_fts) VALUES('integrity-check')`); err != nil {
		t.Fatalf("conversations_fts integrity-check failed after DeleteConversation: %v", err)
	}
	afterDelete, err := st.ListConversations(ctx, "alice", store.ConversationListOptions{Query: "hydrat", Archived: "all"})
	if err != nil {
		t.Fatalf("search after delete: %v", err)
	}
	if len(afterDelete) != 0 {
		t.Fatalf("expected 0 hits after delete, got %+v", afterDelete)
	}
}

func TestMessagePaginationArchiveAndAutoTitleGuards(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "attache.db"))
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer st.Close()

	conv, err := st.CreateConversation(ctx, store.CreateConversationParams{
		Owner:        "alice",
		Title:        "Initial snippet",
		TitleSource:  "auto",
		Origin:       "web",
		Participants: []string{"alice"},
	})
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}

	var ids []int64
	for i := 1; i <= 5; i++ {
		kind := "member"
		senderID := "alice"
		display := "alice"
		if i%2 == 0 {
			kind = "agent"
			senderID = ""
			display = "Atty"
		}
		m, err := st.CreateMessage(ctx, store.CreateMessageParams{
			ConversationID:    conv.ID,
			SenderKind:        kind,
			SenderID:          senderID,
			SenderDisplayName: display,
			BodyMarkdown:      "Message body",
			SentToAgent:       true,
		})
		if err != nil {
			t.Fatalf("CreateMessage %d: %v", i, err)
		}
		ids = append(ids, m.ID)
	}

	// Latest 2 messages: ids[3], ids[4], HasMore = true.
	p1, err := st.ListMessagesPage(ctx, conv.ID, store.MessageListOptions{Limit: 2})
	if err != nil {
		t.Fatalf("ListMessagesPage(latest 2): %v", err)
	}
	if !p1.HasMore || len(p1.Messages) != 2 || p1.Messages[0].ID != ids[3] || p1.Messages[1].ID != ids[4] {
		t.Fatalf("page 1 = %+v, want ids [%d, %d] hasMore=true", p1, ids[3], ids[4])
	}

	// Before ids[3], limit 2: ids[1], ids[2], HasMore = true.
	p2, err := st.ListMessagesPage(ctx, conv.ID, store.MessageListOptions{BeforeID: ids[3], Limit: 2})
	if err != nil {
		t.Fatalf("ListMessagesPage(before %d): %v", ids[3], err)
	}
	if !p2.HasMore || len(p2.Messages) != 2 || p2.Messages[0].ID != ids[1] || p2.Messages[1].ID != ids[2] {
		t.Fatalf("page 2 = %+v, want ids [%d, %d] hasMore=true", p2, ids[1], ids[2])
	}

	// Before ids[1], limit 2: ids[0], HasMore = false.
	p3, err := st.ListMessagesPage(ctx, conv.ID, store.MessageListOptions{BeforeID: ids[1], Limit: 2})
	if err != nil {
		t.Fatalf("ListMessagesPage(before %d): %v", ids[1], err)
	}
	if p3.HasMore || len(p3.Messages) != 1 || p3.Messages[0].ID != ids[0] {
		t.Fatalf("page 3 = %+v, want id [%d] hasMore=false", p3, ids[0])
	}

	// After ids[1], limit 2: ids[2], ids[3], HasMore = true.
	pAfter, err := st.ListMessagesPage(ctx, conv.ID, store.MessageListOptions{AfterID: ids[1], Limit: 2})
	if err != nil {
		t.Fatalf("ListMessagesPage(after %d): %v", ids[1], err)
	}
	if !pAfter.HasMore || len(pAfter.Messages) != 2 || pAfter.Messages[0].ID != ids[2] || pAfter.Messages[1].ID != ids[3] {
		t.Fatalf("page after = %+v, want ids [%d, %d] hasMore=true", pAfter, ids[2], ids[3])
	}

	// Archive hides from default list, keeps visible in archived=true and archived=all.
	if err := st.SetConversationArchived(ctx, conv.ID, true); err != nil {
		t.Fatalf("SetConversationArchived(true): %v", err)
	}
	activeList, _ := st.ListConversations(ctx, "alice", store.ConversationListOptions{})
	if len(activeList) != 0 {
		t.Fatalf("archived conversation leaked into default list: %+v", activeList)
	}
	archList, _ := st.ListConversations(ctx, "alice", store.ConversationListOptions{Archived: "true"})
	if len(archList) != 1 || archList[0].ID != conv.ID {
		t.Fatalf("archived=true list = %+v", archList)
	}
	allList, _ := st.ListConversations(ctx, "alice", store.ConversationListOptions{Archived: "all", Query: "Initial"})
	if len(allList) != 1 || allList[0].ID != conv.ID {
		t.Fatalf("archived=all search = %+v", allList)
	}

	// New message auto-unarchives the Conversation.
	if _, err := st.CreateMessage(ctx, store.CreateMessageParams{
		ConversationID:    conv.ID,
		SenderKind:        "member",
		SenderID:          "alice",
		SenderDisplayName: "alice",
		BodyMarkdown:      "Back again",
		SentToAgent:       true,
	}); err != nil {
		t.Fatalf("CreateMessage auto-unarchive: %v", err)
	}
	gotConv, err := st.GetConversation(ctx, conv.ID)
	if err != nil {
		t.Fatalf("GetConversation: %v", err)
	}
	if gotConv.ArchivedAt != nil {
		t.Fatalf("expected archived_at to be cleared on new message, got %v", *gotConv.ArchivedAt)
	}

	// Auto-title succeeds while title_source='auto'.
	updated, err := st.UpdateConversationAutoTitle(ctx, conv.ID, "Generated Short Title")
	if err != nil || !updated {
		t.Fatalf("UpdateConversationAutoTitle(auto) = (%v, %v), want (true, nil)", updated, err)
	}

	// Manual rename sets title_source='manual' and prevents subsequent auto-title overwrite.
	if err := st.UpdateConversationTitle(ctx, conv.ID, "My Custom Name", "manual"); err != nil {
		t.Fatalf("UpdateConversationTitle(manual): %v", err)
	}
	updated, err = st.UpdateConversationAutoTitle(ctx, conv.ID, "Should Not Overwrite")
	if err != nil || updated {
		t.Fatalf("UpdateConversationAutoTitle(manual) = (%v, %v), want (false, nil)", updated, err)
	}
	gotConv, _ = st.GetConversation(ctx, conv.ID)
	if gotConv.Title != "My Custom Name" || gotConv.TitleSource != "manual" {
		t.Fatalf("title after blocked auto-title = %q (%s)", gotConv.Title, gotConv.TitleSource)
	}
}

func containsSubstring(s, sub string) bool {
	return len(s) >= len(sub) && (s == sub || indexSubstring(s, sub) >= 0)
}

func indexSubstring(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
