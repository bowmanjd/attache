package store_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/bowmanjd/attache/internal/store"
)

func TestOpenMigratesOldThinkingLevelsWithoutLosingData(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "attache.db")

	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]string{}
	for _, old := range []string{"removed", "quick", "normal", "deep", "off"} {
		conv, err := st.CreateConversation(ctx, store.CreateConversationParams{Owner: "alice", Title: "Title " + old, Origin: "web"})
		if err != nil {
			t.Fatal(err)
		}
		ids[old] = conv.ID
		if _, err := st.CreateMessage(ctx, store.CreateMessageParams{ConversationID: conv.ID, SenderKind: "member", SenderID: "alice", SenderDisplayName: "Alice", BodyMarkdown: "body " + old}); err != nil {
			t.Fatal(err)
		}
	}
	// Leave a gap in the rowids, so renumbering them would break title search.
	if err := st.DeleteConversation(ctx, ids["removed"]); err != nil {
		t.Fatal(err)
	}
	st.Close()

	// Put the database back into its version 1 form.
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	for _, q := range []string{
		`PRAGMA writable_schema = ON`,
		`UPDATE sqlite_schema SET sql = replace(replace(sql, 'DEFAULT ''medium''', 'DEFAULT ''normal'''), '''off'', ''minimal'', ''low'', ''medium'', ''high'', ''xhigh'', ''max''', '''quick'', ''normal'', ''deep'', ''off''') WHERE name = 'conversations'`,
		`PRAGMA writable_schema = RESET`,
		`DELETE FROM schema_migrations WHERE version = 2`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for _, old := range []string{"quick", "normal", "deep", "off"} {
		if _, err := db.Exec(`UPDATE conversations SET thinking_level = ? WHERE id = ?`, old, ids[old]); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()

	for range 2 { // The second open must leave the migrated data alone.
		st, err = store.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		for old, want := range map[string]string{"quick": "low", "normal": "medium", "deep": "high", "off": "off"} {
			conv, err := st.GetConversation(ctx, ids[old])
			if err != nil {
				t.Fatal(err)
			}
			if conv.ThinkingLevel != want {
				t.Errorf("%s migrated to %q, want %q", old, conv.ThinkingLevel, want)
			}
			for _, query := range []string{"Title " + old, "body " + old} {
				found, err := st.ListConversations(ctx, "alice", store.ConversationListOptions{Query: query})
				if err != nil {
					t.Fatal(err)
				}
				if len(found) != 1 || found[0].ID != ids[old] {
					t.Errorf("search %q returned %v, want only %s", query, found, ids[old])
				}
			}
		}
		st.Close()
	}

	st, err = store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.UpdateConversationTitle(ctx, ids["quick"], "Renamed", "manual"); err != nil {
		t.Fatal(err)
	}
	if found, err := st.ListConversations(ctx, "alice", store.ConversationListOptions{Query: "Renamed"}); err != nil || len(found) != 1 {
		t.Errorf("title search after rename = %v, %v; want one result", found, err)
	}
	if err := st.DeleteConversation(ctx, ids["quick"]); err != nil {
		t.Fatal(err)
	}
	if msgs, err := st.ListMessages(ctx, ids["quick"], store.MessageListOptions{}); err != nil || len(msgs) != 0 {
		t.Errorf("messages after delete = %v, %v; want none, so foreign keys are on again", msgs, err)
	}
}
