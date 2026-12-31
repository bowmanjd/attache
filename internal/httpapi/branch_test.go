package httpapi_test

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bowmanjd/attache/internal/store"
)

func (e *testEnv) branch(t *testing.T, convID string, msgID int64) (int, store.Conversation) {
	t.Helper()
	status, body := postJSON(t, e.server.URL+"/api/v1/conversations/"+convID+"/messages/"+strconv.FormatInt(msgID, 10)+"/branch", map[string]any{})
	var conv store.Conversation
	if status == http.StatusCreated {
		if err := json.Unmarshal([]byte(body), &conv); err != nil {
			t.Fatal(err)
		}
	}
	return status, conv
}

func bodies(msgs []store.Message) string {
	var out []string
	for _, m := range msgs {
		if m.SenderKind == "member" {
			out = append(out, m.BodyMarkdown)
		}
	}
	return strings.Join(out, " | ")
}

func (e *testEnv) agentFile(t *testing.T, convID string) string {
	t.Helper()
	conv, err := e.store.GetConversation(context.Background(), convID)
	if err != nil || conv.AgentFilePath == nil {
		t.Fatalf("no agent file: %v", err)
	}
	raw, err := os.ReadFile(*conv.AgentFilePath)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestBranchCopiesUpToTheEndOfTheTurn(t *testing.T) {
	env := newTestEnv(t, 256)
	conv := createConversation(t, env.server.URL)
	env.say(t, conv.ID, "TOOL first")
	env.say(t, conv.ID, "TOOL second")
	env.say(t, conv.ID, "TOOL third")
	secondID := env.messageID(t, conv.ID, "TOOL second")
	image := filepath.Join(env.cfg.StateDir, "image")
	if err := os.WriteFile(image, []byte("png"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.DB().Exec(
		`INSERT INTO attachments(id, conversation_id, message_id, uploaded_by, mime_type, size_bytes, storage_path, created_at) VALUES ('att_1', ?, ?, 'alice', 'image/png', 3, ?, ?)`,
		conv.ID, secondID, image, store.NowRFC3339()); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(env.cfg.AttachmentsDir(), 0o750); err != nil {
		t.Fatal(err)
	}
	originalFile := env.agentFile(t, conv.ID)

	status, branch := env.branch(t, conv.ID, secondID)
	if status != http.StatusCreated {
		t.Fatalf("status = %d", status)
	}
	msgs := env.messages(t, branch.ID)
	if len(msgs) != 4 || bodies(msgs) != "TOOL first | TOOL second" || msgs[3].SenderKind != "agent" {
		t.Fatalf("messages = %+v", msgs)
	}
	if !strings.HasSuffix(branch.Title, " (branch)") || branch.UnreadCount != 0 {
		t.Errorf("branch = %+v", branch)
	}
	if file := env.agentFile(t, branch.ID); !strings.Contains(file, "TOOL second") || strings.Contains(file, "TOOL third") {
		t.Errorf("agent file = %s", file)
	}
	steps := func(convID string, msgID int64) int {
		got, err := env.chat.MessageSteps(context.Background(), "alice", convID, msgID)
		if err != nil {
			t.Fatal(err)
		}
		return len(got)
	}
	if n := steps(branch.ID, msgs[3].ID); n == 0 || n != steps(conv.ID, env.messages(t, conv.ID)[3].ID) {
		t.Errorf("the copied answer has %d steps", n)
	}

	env.say(t, branch.ID, "TOOL only in the branch")
	if got := env.agentFile(t, conv.ID); got != originalFile || bodies(env.messages(t, conv.ID)) != "TOOL first | TOOL second | TOOL third" {
		t.Error("the original Conversation changed")
	}

	// The copies must outlive the original.
	req, _ := http.NewRequest(http.MethodDelete, env.server.URL+"/api/v1/conversations/"+conv.ID, nil)
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode >= 300 {
		t.Fatalf("delete the original: %v %v", resp, err)
	}
	atts := env.messages(t, branch.ID)[2].Attachments
	if len(atts) != 1 {
		t.Fatalf("attachments = %+v", atts)
	}
	if raw, err := os.ReadFile(atts[0].StoragePath); err != nil || string(raw) != "png" {
		t.Errorf("copied image = %q, %v", raw, err)
	}
	env.say(t, branch.ID, "TOOL still works")
	if status, _ := env.deleteTurn(t, branch.ID, env.messages(t, branch.ID)[0].ID); status != http.StatusOK {
		t.Errorf("delete a copied turn: %d", status)
	}
	if file := env.agentFile(t, branch.ID); strings.Contains(file, "TOOL first") || !strings.Contains(file, "TOOL second") {
		t.Errorf("agent file after deleting a copied turn = %s", file)
	}
}

func TestBranchOfSharedChatIsPrivate(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, 256)
	conv, err := env.store.CreateConversation(ctx, store.CreateConversationParams{
		Owner: "bob", Title: "Plans", TitleSource: "manual", Origin: "web", Participants: []string{"alice"},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Atty was never sent this message, so there is no agent file to copy.
	msg, err := env.store.CreateMessage(ctx, store.CreateMessageParams{
		ConversationID: conv.ID, SenderKind: "member", SenderID: "bob", SenderDisplayName: "Bob", BodyMarkdown: "hello",
	})
	if err != nil {
		t.Fatal(err)
	}
	status, branch := env.branch(t, conv.ID, msg.ID)
	if status != http.StatusCreated || branch.Owner != "alice" || strings.Join(branch.Participants, " ") != "alice" || branch.Title != "Plans (branch)" {
		t.Errorf("status %d, branch = %+v", status, branch)
	}

	private, err := env.store.CreateConversation(ctx, store.CreateConversationParams{Owner: "bob", Origin: "web"})
	if err != nil {
		t.Fatal(err)
	}
	hidden, err := env.store.CreateMessage(ctx, store.CreateMessageParams{
		ConversationID: private.ID, SenderKind: "member", SenderID: "bob", SenderDisplayName: "Bob", BodyMarkdown: "secret",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, convID := range []string{private.ID, conv.ID} {
		if status, _ := env.branch(t, convID, hidden.ID); status != http.StatusForbidden && status != http.StatusNotFound {
			t.Errorf("branching from someone else's message in %s: %d", convID, status)
		}
	}
}

func TestBranchWhileAttyAnswers(t *testing.T) {
	env := newTestEnv(t, 256)
	conv := createConversation(t, env.server.URL)
	env.say(t, conv.ID, "first")
	if status, body := postJSON(t, env.server.URL+"/api/v1/conversations/"+conv.ID+"/messages", map[string]any{"body": "PONDER second"}); status != http.StatusCreated {
		t.Fatalf("send: %d %s", status, body)
	}
	for deadline := time.Now().Add(5 * time.Second); !env.chat.IsStreaming(conv.ID) && time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond)
	}
	if status, _ := env.branch(t, conv.ID, env.messageID(t, conv.ID, "PONDER second")); status != http.StatusConflict {
		t.Errorf("branch from the unfinished turn: %d", status)
	}
	if status, branch := env.branch(t, conv.ID, env.messageID(t, conv.ID, "first")); status != http.StatusCreated || bodies(env.messages(t, branch.ID)) != "first" {
		t.Errorf("branch from the finished turn: %d", status)
	}
}
