package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bowmanjd/attache/internal/agent"
	"github.com/bowmanjd/attache/internal/chat"
	"github.com/bowmanjd/attache/internal/config"
	"github.com/bowmanjd/attache/internal/events"
	"github.com/bowmanjd/attache/internal/store"
)

func (e *testEnv) say(t *testing.T, convID, body string) {
	t.Helper()
	before, err := e.store.CountAssistantMessages(context.Background(), convID)
	if err != nil {
		t.Fatal(err)
	}
	if st, resp := postJSON(t, e.server.URL+"/api/v1/conversations/"+convID+"/messages", map[string]any{"body": body}); st != http.StatusCreated {
		t.Fatalf("send %q: status %d, %s", body, st, resp)
	}
	e.waitForAnswers(t, convID, before+1)
}

func (e *testEnv) waitForAnswers(t *testing.T, convID string, want int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		n, err := e.store.CountAssistantMessages(context.Background(), convID)
		if err != nil {
			t.Fatal(err)
		}
		if n >= want && !e.chat.IsStreaming(convID) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no answer number %d", want)
}

func (e *testEnv) messages(t *testing.T, convID string) []store.Message {
	t.Helper()
	msgs, err := e.store.ListAllMessages(context.Background(), convID)
	if err != nil {
		t.Fatal(err)
	}
	return msgs
}

// messageID returns the ID of the only message with this exact text.
func (e *testEnv) messageID(t *testing.T, convID, body string) int64 {
	t.Helper()
	for _, m := range e.messages(t, convID) {
		if m.BodyMarkdown == body {
			return m.ID
		}
	}
	t.Fatalf("no message %q", body)
	return 0
}

func (e *testEnv) deleteTurn(t *testing.T, convID string, msgID int64) (int, []int64) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodDelete, e.server.URL+"/api/v1/conversations/"+convID+"/messages/"+strconv.FormatInt(msgID, 10)+"/turn", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		IDs []int64 `json:"deleted_message_ids"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out.IDs
}

// filesWith lists files under the state directory that contain text, except the
// log that the fake agent writes for tests.
func (e *testEnv) filesWith(t *testing.T, text string) []string {
	t.Helper()
	var found []string
	err := filepath.WalkDir(e.cfg.StateDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || path == e.logPath {
			return err
		}
		raw, err := os.ReadFile(path)
		if bytes.Contains(bytes.ToLower(raw), []byte(text)) {
			found = append(found, path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

func TestDeleteTurnRemovesItEverywhereAndKeepsTheRest(t *testing.T) {
	env := newTestEnv(t, 256)
	conv := createConversation(t, env.server.URL)
	replayFrom := env.hub.CurrentID()

	env.say(t, conv.ID, "TOOL the first question")
	env.say(t, conv.ID, "TOOL my code is gopher5512")
	env.say(t, conv.ID, "TOOL the last question")
	secretID := env.messageID(t, conv.ID, "TOOL my code is gopher5512")

	image := filepath.Join(env.cfg.StateDir, "image")
	if err := os.WriteFile(image, []byte("png"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.DB().Exec(
		`INSERT INTO attachments(id, conversation_id, message_id, uploaded_by, mime_type, size_bytes, storage_path, created_at) VALUES ('att_1', ?, ?, 'alice', 'image/png', 3, ?, ?)`,
		conv.ID, secretID, image, store.NowRFC3339()); err != nil {
		t.Fatal(err)
	}
	if len(env.filesWith(t, "gopher5512")) < 3 {
		t.Fatal("the test text should be in the database, the agent's file and the transcript")
	}

	// Any message of the turn stands for the whole turn, so use the answer.
	status, ids := env.deleteTurn(t, conv.ID, secretID+1)
	if status != http.StatusOK || len(ids) != 2 || ids[0] != secretID {
		t.Fatalf("delete = %d, %v; want the question and its answer", status, ids)
	}

	if found := env.filesWith(t, "gopher5512"); len(found) > 0 {
		t.Errorf("the deleted text is still in %v", found)
	}
	if _, err := os.Stat(image); !os.IsNotExist(err) {
		t.Errorf("the image was not deleted: %v", err)
	}
	msgs := env.messages(t, conv.ID)
	if len(msgs) != 4 || msgs[0].BodyMarkdown != "TOOL the first question" || msgs[2].BodyMarkdown != "TOOL the last question" {
		t.Fatalf("remaining messages = %+v", msgs)
	}
	for i, question := range map[int]string{1: "first", 3: "last"} {
		steps, err := env.chat.MessageSteps(context.Background(), "alice", conv.ID, msgs[i].ID)
		if err != nil || len(steps) != 2 || !strings.Contains(steps[1].Output, question) {
			t.Errorf("steps of the %s answer = %+v, %v", question, steps, err)
		}
	}

	sub := env.hub.Subscribe(context.Background(), "alice", events.SubscribeOptions{LastEventID: replayFrom})
	defer sub.Close()
	refreshes := false
	for len(sub.Events) > 0 {
		evt := <-sub.Events
		raw, _ := json.Marshal(evt)
		if bytes.Contains(raw, []byte("gopher5512")) {
			t.Errorf("a reconnecting page is still sent %s", raw)
		}
		refreshes = refreshes || evt.Type == events.TypeMessagesDeleted || evt.Type == events.TypeResync
	}
	if !refreshes {
		t.Error("a reconnecting page is not told to refresh")
	}

	// The agent carries on from the shortened file.
	env.say(t, conv.ID, "TOOL one more question")
	if n := len(env.messages(t, conv.ID)); n != 6 {
		t.Errorf("messages after another turn = %d, want 6", n)
	}
	if status, _ := env.deleteTurn(t, conv.ID, secretID); status != http.StatusNotFound {
		t.Errorf("deleting it again = %d, want 404", status)
	}
}

func TestDeletingFirstTurnReplacesTheTitleMadeFromIt(t *testing.T) {
	env := newTestEnv(t, 64)
	conv := createConversation(t, env.server.URL)
	env.say(t, conv.ID, "my code is gopher5512")
	env.say(t, conv.ID, "what is for supper")

	title := func() string {
		c, err := env.store.GetConversation(context.Background(), conv.ID)
		if err != nil {
			t.Fatal(err)
		}
		return c.Title
	}
	if !strings.Contains(title(), "gopher5512") {
		t.Fatalf("title = %q", title())
	}
	if status, _ := env.deleteTurn(t, conv.ID, env.messageID(t, conv.ID, "my code is gopher5512")); status != http.StatusOK {
		t.Fatalf("status = %d", status)
	}
	if title() != "what is for supper" {
		t.Errorf("title = %q, want the next question", title())
	}
	if found := env.filesWith(t, "gopher5512"); len(found) > 0 {
		t.Errorf("the deleted text is still in %v", found)
	}
	env.deleteTurn(t, conv.ID, env.messageID(t, conv.ID, "what is for supper"))
	if title() != "New Conversation" || len(env.messages(t, conv.ID)) != 0 {
		t.Errorf("empty chat: title = %q, %d messages", title(), len(env.messages(t, conv.ID)))
	}
}

func TestDeleteTurnWaitsForAttyToFinish(t *testing.T) {
	env := newTestEnv(t, 64)
	conv := createConversation(t, env.server.URL)
	postJSON(t, env.server.URL+"/api/v1/conversations/"+conv.ID+"/messages", map[string]any{"body": "PONDER this"})
	if status, _ := env.deleteTurn(t, conv.ID, env.messageID(t, conv.ID, "PONDER this")); status != http.StatusConflict {
		t.Errorf("deleting while Atty works = %d, want 409", status)
	}
	if n := len(env.messages(t, conv.ID)); n == 0 {
		t.Error("the message was deleted anyway")
	}
	env.waitForAnswers(t, conv.ID, 1)
}

func TestDeleteTurnInGroupChat(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, 64)
	conv, err := env.store.CreateConversation(ctx, store.CreateConversationParams{
		Owner: "bob", Title: "Supper", Origin: "web", Participants: []string{"alice", "bob"},
	})
	if err != nil {
		t.Fatal(err)
	}
	send := func(member, body, trigger string) {
		t.Helper()
		if _, err := env.chat.SendMessage(ctx, member, conv.ID, chat.SendMessageRequest{Body: body, Trigger: trigger}); err != nil {
			t.Fatal(err)
		}
	}
	send("bob", "bob writes to alice", "never")
	send("alice", "alice asks", "always")
	env.waitForAnswers(t, conv.ID, 1)
	send("bob", "bob asks", "always")
	env.waitForAnswers(t, conv.ID, 2)
	send("bob", "bob adds a note", "never")
	send("alice", "alice adds a note", "never")

	if status, _ := env.deleteTurn(t, conv.ID, env.messageID(t, conv.ID, "bob asks")); status != http.StatusForbidden {
		t.Errorf("alice deleting bob's turn in bob's chat = %d, want 403", status)
	}
	// Atty has not been sent the notes, so each stands alone.
	if status, ids := env.deleteTurn(t, conv.ID, env.messageID(t, conv.ID, "alice adds a note")); status != http.StatusOK || len(ids) != 1 {
		t.Errorf("deleting a note = %d, %v; want one message", status, ids)
	}
	// Both messages were sent to Atty together, so they are one turn.
	if status, ids := env.deleteTurn(t, conv.ID, env.messageID(t, conv.ID, "alice asks")); status != http.StatusOK || len(ids) != 3 {
		t.Errorf("deleting a shared turn = %d, %v; want both messages and the answer", status, ids)
	}
	var left []string
	for _, m := range env.messages(t, conv.ID) {
		if m.SenderKind == "member" {
			left = append(left, m.BodyMarkdown)
		}
	}
	if strings.Join(left, "; ") != "bob asks; bob adds a note" {
		t.Errorf("left = %v", left)
	}
	if found := env.filesWith(t, "alice asks"); len(found) > 0 {
		t.Errorf("the deleted turn is still in %v", found)
	}
}

func TestDeleteTurnLeavesOtherRemindersAlone(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, 64)
	var conv store.Conversation
	for _, body := range []string{"old reminder", "newer reminder"} {
		var err error
		if conv, _, err = env.chat.RecordReminder(ctx, conv.ID, "alice", body); err != nil {
			t.Fatal(err)
		}
	}
	if _, ids := env.deleteTurn(t, conv.ID, env.messageID(t, conv.ID, "old reminder")); len(ids) != 1 {
		t.Errorf("deleted %v, want one reminder", ids)
	}
	env.say(t, conv.ID, "thanks")
	// Atty was sent the reminder and the reply together.
	if _, ids := env.deleteTurn(t, conv.ID, env.messageID(t, conv.ID, "newer reminder")); len(ids) != 3 {
		t.Errorf("deleted %v, want the reminder, the reply and the answer", ids)
	}
	if found := env.filesWith(t, "newer reminder"); len(found) > 0 {
		t.Errorf("the deleted reminder is still in %v", found)
	}
}

func TestDeleteTurnClearsVoiceResult(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, 64)
	conv := createConversation(t, env.server.URL)
	env.say(t, conv.ID, "read me the code")
	task, err := env.store.CreateVoiceTask(ctx, store.CreateVoiceTaskParams{ConversationID: conv.ID, Status: "completed", Summary: "The code is gopher5512"})
	if err != nil {
		t.Fatal(err)
	}
	env.deleteTurn(t, conv.ID, env.messageID(t, conv.ID, "read me the code"))
	if task, err = env.store.GetVoiceTask(ctx, task.ID); err != nil || task.Summary != nil {
		t.Errorf("voice task = %+v, %v; want no summary", task, err)
	}
}

func TestFindTextReportsRemainingCopies(t *testing.T) {
	ctx := context.Background()
	const secret = `gopher "5512"`
	var notes string
	env := newTestEnv(t, 64, func(cfg *config.Config) {
		notes = filepath.Join(cfg.StateDir, "notes")
		cfg.Sandbox.WritablePaths = []string{notes}
	})
	conv := createConversation(t, env.server.URL)
	env.say(t, conv.ID, "TOOL look up "+secret)

	private, err := env.store.CreateConversation(ctx, store.CreateConversationParams{Owner: "bob", Title: "Private " + secret, Origin: "web"})
	if err != nil {
		t.Fatal(err)
	}
	summary := filepath.Join(env.cfg.SessionsDir(), "summary.jsonl")
	if err := os.WriteFile(summary, []byte(`{"type":"compaction","id":"c","summary":"They use gopher \"5512\"."}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := env.store.SetConversationAgentFilePath(ctx, private.ID, summary); err != nil {
		t.Fatal(err)
	}
	// Place the text across the boundary between two reads.
	big := filepath.Join(notes, "sub", "big.txt")
	if err := os.MkdirAll(filepath.Dir(big), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(big, []byte(strings.Repeat("x", 1<<20+5)+secret), 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := env.chat.FindText(ctx, "alice", " "+secret+"\n")
	if err != nil || got.Incomplete {
		t.Fatalf("FindText = %+v, %v", got, err)
	}
	if len(got.Found) != 3 {
		t.Fatalf("found %+v; want two chats and one file", got.Found)
	}
	byKind := map[string]chat.FoundText{}
	for _, f := range got.Found {
		switch {
		case f.Path != "":
			byKind["file"] = f
		case f.ConversationID != "":
			byKind["own"] = f
		default:
			byKind["private"] = f
		}
	}
	if byKind["file"].Path != big {
		t.Errorf("file = %+v, want %s", byKind["file"], big)
	}
	if own := byKind["own"]; own.ConversationID != conv.ID || len(own.Places) != 3 {
		t.Errorf("own chat = %+v; want the title, messages and steps", own)
	}
	if p := byKind["private"]; p.Title != "" || strings.Join(p.Places, "; ") != "the title; Atty's summary of earlier messages" {
		t.Errorf("private chat = %+v; want no title shown, and the summary reported", p)
	}

	if _, err := env.chat.FindText(ctx, "alice", "abc"); err == nil {
		t.Error("a very short text should be refused")
	}
	if got, err := env.chat.FindText(ctx, "alice", "not written anywhere"); err != nil || len(got.Found) != 0 || got.Incomplete {
		t.Errorf("FindText for absent text = %+v, %v", got, err)
	}
	if steps, err := agent.ReadAllSteps(summary); err != nil || len(steps) != 0 {
		t.Errorf("searching changed the file: %v, %v", steps, err)
	}
}
