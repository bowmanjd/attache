package web_test

import (
	"context"
	"html"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/bowmanjd/attache/internal/agent"
	"github.com/bowmanjd/attache/internal/chat"
	"github.com/bowmanjd/attache/internal/store"
)

func countConversations(t *testing.T, env *webGroupEnv, member string) int {
	t.Helper()
	convs, err := env.store.ListConversations(context.Background(), member, store.ConversationListOptions{Archived: "all"})
	if err != nil {
		t.Fatal(err)
	}
	return len(convs)
}

func TestHomePageIsANewChatStoredOnFirstMessage(t *testing.T) {
	env := newWebGroupEnv(t)
	if _, err := env.store.CreateConversation(context.Background(), store.CreateConversationParams{Owner: "alice", Title: "Earlier chat", Participants: []string{"alice"}}); err != nil {
		t.Fatal(err)
	}

	resp, page := env.do(t, "alice", http.MethodGet, "/", nil, false)
	if resp.StatusCode != http.StatusOK || !strings.Contains(page, `hx-post="/ui/conversations"`) || !strings.Contains(page, "Earlier chat") {
		t.Fatalf("home page status = %d, want a composer for a new chat beside the chat list:\n%s", resp.StatusCode, page)
	}
	if n := countConversations(t, env, "alice"); n != 1 {
		t.Fatalf("opening the home page left %d Conversations, want 1", n)
	}

	// Rejected first messages leave nothing behind, and /new needs no storage.
	resp, body := env.do(t, "alice", http.MethodPost, "/ui/conversations", url.Values{"body": {"/nope"}}, true)
	if resp.Header.Get("HX-Redirect") != "" || !strings.Contains(strings.ToLower(body), "unknown command") {
		t.Fatalf("unknown command: redirect=%q body=%s", resp.Header.Get("HX-Redirect"), body)
	}
	resp, _ = env.do(t, "alice", http.MethodPost, "/ui/conversations", url.Values{"body": {"/new"}, "owner": {"household"}}, true)
	if got := resp.Header.Get("HX-Redirect"); got != "/?profile=household" {
		t.Fatalf("/new redirected to %q", got)
	}
	if n := countConversations(t, env, "alice"); n != 1 {
		t.Fatalf("rejected messages left %d Conversations, want 1", n)
	}

	resp, body = env.do(t, "alice", http.MethodPost, "/ui/conversations", url.Values{"owner": {"alice"}, "body": {"Plan the picnic"}}, true)
	id, ok := strings.CutPrefix(resp.Header.Get("HX-Redirect"), "/c/")
	if !ok {
		t.Fatalf("first message: status=%d redirect=%q body=%s", resp.StatusCode, resp.Header.Get("HX-Redirect"), body)
	}
	msgs, err := env.store.ListMessages(context.Background(), id, store.MessageListOptions{Limit: 10})
	if err != nil || len(msgs) == 0 || msgs[0].BodyMarkdown != "Plan the picnic" {
		t.Fatalf("stored messages = %+v, err=%v", msgs, err)
	}

	// Inside a chat, /new opens the home page of the same profile without storing a chat.
	before := countConversations(t, env, "alice")
	resp, _ = env.do(t, "alice", http.MethodPost, "/ui/conversations/"+id+"/messages", url.Values{"body": {"/new"}}, true)
	if got := resp.Header.Get("HX-Redirect"); got != "/" || countConversations(t, env, "alice") != before {
		t.Fatalf("/new in a chat: redirect=%q, Conversations %d -> %d", got, before, countConversations(t, env, "alice"))
	}
}

func TestProfilesSeparateHouseholdAndPersonalChats(t *testing.T) {
	env := newWebGroupEnv(t)
	create := func(owner, title string) string {
		c, err := env.store.CreateConversation(context.Background(), store.CreateConversationParams{Owner: owner, Title: title, Participants: []string{"alice", "bob"}})
		if err != nil {
			t.Fatal(err)
		}
		return c.ID
	}
	personal, house := create("alice", "Alice private topic"), create("household", "Shared groceries")
	if _, err := env.store.CreateMessage(context.Background(), store.CreateMessageParams{ConversationID: house, SenderKind: "member", SenderID: "bob", SenderDisplayName: "Bob", BodyMarkdown: "Milk"}); err != nil {
		t.Fatal(err)
	}

	// The order matters: opening the household chat marks it as read.
	for _, want := range []struct {
		path, shown, hidden, owner string
	}{
		{"/", "Alice private topic", "Shared groceries", "alice"},
		{"/c/" + personal, "Alice private topic", "Shared groceries", ""},
		{"/?profile=household", "Shared groceries", "Alice private topic", "household"},
		{"/c/" + house, "Shared groceries", "Alice private topic", ""},
	} {
		path := want.path
		resp, page := env.do(t, "alice", http.MethodGet, path, nil, false)
		if resp.StatusCode != http.StatusOK || !strings.Contains(page, want.shown) || strings.Contains(page, want.hidden) {
			t.Errorf("%s: status=%d, want chat list with %q and without %q", path, resp.StatusCode, want.shown, want.hidden)
		}
		if want.owner != "" && !strings.Contains(page, `name="owner" value="`+want.owner+`"`) {
			t.Errorf("%s: new chats are not owned by %q", path, want.owner)
		}
		if path == "/" && !strings.Contains(page, `title="Unread chats in the other profile">1<`) {
			t.Errorf("%s does not show the unread household chat", path)
		}
	}
}

func TestChatMenuFollowsPermissionsAndKeepsOtherPagesOpen(t *testing.T) {
	env := newWebGroupEnv(t)
	c, err := env.store.CreateConversation(context.Background(), store.CreateConversationParams{Owner: "alice", Title: "Garden", Participants: []string{"alice", "bob"}})
	if err != nil {
		t.Fatal(err)
	}
	del := "/dialogs/delete"
	if _, page := env.do(t, "alice", http.MethodGet, "/", nil, false); !strings.Contains(page, c.ID+del) || !strings.Contains(page, "Archive</button>") {
		t.Error("owner's chat menu lacks Archive or Delete")
	}
	if _, page := env.do(t, "bob", http.MethodGet, "/", nil, false); !strings.Contains(page, "Garden") || strings.Contains(page, c.ID+del) {
		t.Error("another participant's chat menu offers Delete")
	}
	if resp, _ := env.do(t, "alice", http.MethodGet, "/ui/conversations/missing"+del, nil, true); resp.StatusCode != http.StatusNotFound {
		t.Errorf("dialog for a missing chat = %d, want 404", resp.StatusCode)
	}

	// Deleting from the home page updates the list in place.
	req, err := http.NewRequest(http.MethodPost, env.server.URL+"/ui/conversations/"+c.ID+"/delete", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+env.tokens["alice"])
	req.Header.Set("HX-Request", "true")
	req.Header.Set("HX-Current-URL", env.server.URL+"/")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("HX-Redirect") != "" {
		t.Errorf("delete from home page: status=%d redirect=%q", resp.StatusCode, resp.Header.Get("HX-Redirect"))
	}
}

func TestMessagesSentWhileThePageLoadsAreShownOnce(t *testing.T) {
	env := newWebGroupEnv(t)
	ctx := context.Background()
	c, err := env.store.CreateConversation(ctx, store.CreateConversationParams{Owner: "alice", Title: "Trip", Participants: []string{"alice", "bob"}})
	if err != nil {
		t.Fatal(err)
	}
	send := func(body string) {
		if _, err := env.chat.SendMessage(ctx, "bob", c.ID, chat.SendMessageRequest{Body: body, Trigger: "never"}); err != nil {
			t.Fatal(err)
		}
	}
	send("Already on the page")
	_, page := env.do(t, "alice", http.MethodGet, "/c/"+c.ID, nil, false)
	m := regexp.MustCompile(`hx-sse:connect="/ui/events\?([^"]+)"`).FindStringSubmatch(page)
	if m == nil || !strings.Contains(page, "Already on the page") {
		t.Fatalf("page lacks an event stream or the first message:\n%s", page)
	}
	send("Sent before the stream opened")

	// Atty starts answering, and a second page opens in the middle of that answer.
	env.chat.HandleAgentEvent(agent.Event{ConversationID: c.ID, Kind: agent.EventAnswerDelta, Delta: "Opening words of the answer"})
	_, late := env.do(t, "alice", http.MethodGet, "/c/"+c.ID, nil, false)
	lateURL := regexp.MustCompile(`hx-sse:connect="/ui/events\?([^"]+)"`).FindStringSubmatch(late)
	lateRecords, cancelLate := openUISSE(t, env, "alice", html.UnescapeString(lateURL[1]))
	defer cancelLate()
	waitUISSE(t, lateRecords, func(r uiSSERecord) bool { return strings.Contains(r.Data, "Opening words of the answer") }, "text streamed before the page opened")

	records, cancel := openUISSE(t, env, "alice", html.UnescapeString(m[1]))
	defer cancel()
	waitUISSE(t, records, func(r uiSSERecord) bool {
		if strings.Contains(r.Data, "Already on the page") {
			t.Error("a message that was already on the page was sent again")
		}
		return strings.Contains(r.Data, "Sent before the stream opened")
	}, "message sent before the stream opened")
}
