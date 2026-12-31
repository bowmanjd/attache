package store_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/bowmanjd/attache/internal/store"
)

// filesContaining returns the database files that hold text.
func filesContaining(t *testing.T, dbPath, text string) []string {
	t.Helper()
	paths, err := filepath.Glob(dbPath + "*")
	if err != nil {
		t.Fatal(err)
	}
	var found []string
	for _, p := range paths {
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(bytes.ToLower(raw), []byte(text)) {
			found = append(found, filepath.Base(p))
		}
	}
	return found
}

func TestDeletedTextLeavesTheDatabaseFiles(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "attache.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	conv, err := st.CreateConversation(ctx, store.CreateConversationParams{Owner: "alice", Title: "Passwords", Origin: "web"})
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	for _, body := range []string{"keep this first", "the code is zebrafish7731", "keep this last"} {
		msg, err := st.CreateMessage(ctx, store.CreateMessageParams{
			ConversationID: conv.ID, SenderKind: "member", SenderID: "alice", SenderDisplayName: "Alice", BodyMarkdown: body,
		})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, msg.ID)
	}
	if len(filesContaining(t, dbPath, "zebrafish7731")) == 0 {
		t.Fatal("the test text was never written")
	}

	if _, err := st.DeleteMessages(ctx, conv.ID, ids[1:2], conv.CreatedAt, ""); err != nil {
		t.Fatalf("DeleteMessages: %v", err)
	}
	if err := st.EraseDeleted(ctx); err != nil {
		t.Fatalf("EraseDeleted: %v", err)
	}

	if found := filesContaining(t, dbPath, "zebrafish7731"); len(found) > 0 {
		t.Errorf("deleted text is still in %v", found)
	}
	msgs, err := st.ListAllMessages(ctx, conv.ID)
	if err != nil || len(msgs) != 2 || msgs[0].ID != ids[0] || msgs[1].ID != ids[2] {
		t.Errorf("messages = %+v, err = %v; want the first and last", msgs, err)
	}
	if hits, err := st.FindWord(ctx, "last", "", ""); err != nil || len(hits) != 1 {
		t.Errorf("search for a kept word = %+v, err = %v", hits, err)
	}
}

func TestOpeningAnOlderDatabaseErasesEarlierDeletions(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "attache.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	var kept store.Conversation
	for _, title := range []string{"walrus9042 plans", "Kept plans"} {
		if kept, err = st.CreateConversation(ctx, store.CreateConversationParams{Owner: "alice", Title: title, Origin: "web"}); err != nil {
			t.Fatal(err)
		}
	}
	// Put the database back in the state an older version left it in.
	for _, stmt := range []string{
		`PRAGMA secure_delete = OFF`,
		`INSERT INTO conversations_fts(conversations_fts, rank) VALUES ('secure-delete', 0)`,
		`DELETE FROM conversations WHERE title LIKE 'walrus%'`,
		`DELETE FROM schema_migrations WHERE version = 3`,
	} {
		if _, err := st.DB().Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if len(filesContaining(t, dbPath, "walrus9042")) == 0 {
		t.Fatal("the older version left nothing to erase")
	}

	st, err = store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if found := filesContaining(t, dbPath, "walrus9042"); len(found) > 0 {
		t.Errorf("deleted text is still in %v", found)
	}
	hits, err := st.FindWord(ctx, "kept", "", "")
	if err != nil || len(hits) != 1 || hits[0].ConversationID != kept.ID {
		t.Errorf("search after rebuilding = %+v, err = %v; want %s", hits, err, kept.ID)
	}
}
