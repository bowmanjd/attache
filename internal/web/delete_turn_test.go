package web_test

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/bowmanjd/attache/internal/chat"
	"github.com/bowmanjd/attache/internal/store"
)

func TestDeleteTurnDialogUpdatesOpenPagesAndReportsCopies(t *testing.T) {
	ctx := context.Background()
	env := newWebGroupEnv(t)
	conv, err := env.store.CreateConversation(ctx, store.CreateConversationParams{
		Owner: "alice", Title: "Accounts", TitleSource: "manual", Origin: "web", Participants: []string{"alice", "bob"},
	})
	if err != nil {
		t.Fatal(err)
	}
	other, err := env.store.CreateConversation(ctx, store.CreateConversationParams{Owner: "alice", Title: "Elsewhere", TitleSource: "manual", Origin: "web"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.CreateMessage(ctx, store.CreateMessageParams{
		ConversationID: other.ID, SenderKind: "member", SenderID: "alice", SenderDisplayName: "Alice", BodyMarkdown: "gopher5512 again",
	}); err != nil {
		t.Fatal(err)
	}
	for i, body := range []string{"keep this", "my code is gopher5512"} {
		if _, err := env.chat.SendMessage(ctx, "alice", conv.ID, chat.SendMessageRequest{Body: body, Trigger: "always"}); err != nil {
			t.Fatal(err)
		}
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			if n, _ := env.store.CountAssistantMessages(ctx, conv.ID); n > i {
				break
			}
		}
	}
	msgs, err := env.store.ListAllMessages(ctx, conv.ID)
	if err != nil || len(msgs) != 4 {
		t.Fatalf("messages = %+v, %v", msgs, err)
	}
	path := fmt.Sprintf("/ui/conversations/%s/messages/%d/delete", conv.ID, msgs[2].ID)

	if _, page := env.do(t, "alice", http.MethodGet, "/c/"+conv.ID, nil, false); !strings.Contains(page, `hx-get="`+path+`"`) {
		t.Error("the message has no delete button")
	}
	resp, dialog := env.do(t, "alice", http.MethodGet, path, nil, true)
	if resp.StatusCode != http.StatusOK || !strings.Contains(dialog, "Delete these 2 messages?") || !strings.Contains(dialog, ">Delete</button>") {
		t.Errorf("dialog = %d:\n%s", resp.StatusCode, dialog)
	}
	if resp, _ := env.do(t, "bob", http.MethodPost, path, url.Values{}, true); resp.StatusCode != http.StatusForbidden {
		t.Errorf("bob deleting alice's turn = %d, want 403", resp.StatusCode)
	}

	if resp, body := env.do(t, "bob", http.MethodGet, path, nil, true); resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "Only the owner") || !strings.Contains(body, "data-dialog-close") {
		t.Errorf("dialog for bob = %d:\n%s", resp.StatusCode, body)
	}

	resp, body := env.do(t, "alice", http.MethodPost, path, url.Values{"find": {"abc"}}, true)
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "Nothing was deleted") {
		t.Errorf("short search text = %d:\n%s", resp.StatusCode, body)
	}
	if msgs, _ := env.store.ListAllMessages(ctx, conv.ID); len(msgs) != 4 {
		t.Fatalf("%d messages after a refused deletion, want 4", len(msgs))
	}

	events, stop := openUISSE(t, env, "bob", "conversation_id="+conv.ID)
	defer stop()
	resp, body = env.do(t, "alice", http.MethodPost, path, url.Values{"find": {"gopher5512"}}, true)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, `<a href="/c/`+other.ID+`">Elsewhere</a>: 1 message`) {
		t.Errorf("result = %d:\n%s", resp.StatusCode, body)
	}
	if strings.Contains(body, "gopher5512") || strings.Contains(body, `<a href="/c/`+conv.ID) {
		t.Errorf("the result repeats the secret or lists the cleaned chat:\n%s", body)
	}
	update := waitUISSE(t, events, func(r uiSSERecord) bool { return strings.Contains(r.Data, `hx-target="#message-list"`) }, "the shortened chat")
	if !strings.Contains(update.Data, "keep this") || strings.Contains(update.Data, "gopher5512") || !strings.Contains(update.Data, `hx-target=".sent-history"`) {
		t.Errorf("page update = %s", update.Data)
	}
}
