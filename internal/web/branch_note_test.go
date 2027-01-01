package web_test

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/bowmanjd/attache/internal/store"
)

var (
	listedChat = regexp.MustCompile(`<li id="chat-(conv_\w+)"`)
	listItem   = regexp.MustCompile(`message-menu-\d+" class|branch-note`)
)

func (e *webGroupEnv) chatList(t *testing.T, member string) []string {
	t.Helper()
	_, body := e.do(t, member, http.MethodGet, "/ui/conversations", nil, true)
	var ids []string
	for _, m := range listedChat.FindAllStringSubmatch(body, -1) {
		ids = append(ids, m[1])
	}
	return ids
}

// outline describes a list of messages: "m" for a message and "|" for the branch note.
func outline(html string) string {
	var out strings.Builder
	for _, item := range listItem.FindAllString(html, -1) {
		if item == "branch-note" {
			out.WriteString("|")
		} else {
			out.WriteString("m")
		}
	}
	return out.String()
}

func TestBranchShowsWhereItBegan(t *testing.T) {
	ctx := context.Background()
	env := newWebGroupEnv(t)
	create := func(title string, participants ...string) store.Conversation {
		conv, err := env.store.CreateConversation(ctx, store.CreateConversationParams{
			Owner: "bob", Title: title, TitleSource: "manual", Origin: "web", Participants: participants,
		})
		if err != nil {
			t.Fatal(err)
		}
		return conv
	}
	say := func(convID, text string) store.Message {
		msg, err := env.store.CreateMessage(ctx, store.CreateMessageParams{
			ConversationID: convID, SenderKind: "member", SenderID: "bob", SenderDisplayName: "Bob", BodyMarkdown: text,
		})
		if err != nil {
			t.Fatal(err)
		}
		return msg
	}
	original := create("Supper <plans>", "alice")
	other := create("Newer chat", "alice")
	if _, err := env.store.DB().Exec(`UPDATE conversations SET updated_at = CASE id WHEN ? THEN '2026-01-01T00:00:00Z' ELSE '2026-01-02T00:00:00Z' END`, original.ID); err != nil {
		t.Fatal(err)
	}
	var messages []store.Message
	for i := range 4 {
		messages = append(messages, say(original.ID, fmt.Sprintf("message %d", i)))
	}
	if _, err := env.store.DB().Exec(`UPDATE conversations SET updated_at = '2026-01-01T00:00:00Z' WHERE id = ?`, original.ID); err != nil {
		t.Fatal(err)
	}

	resp, _ := env.do(t, "alice", http.MethodPost, fmt.Sprintf("/ui/conversations/%s/messages/%d/branch", original.ID, messages[2].ID), nil, true)
	page := resp.Header.Get("HX-Redirect")
	branchID := strings.TrimPrefix(page, "/c/")

	if got, want := env.chatList(t, "alice"), []string{branchID, original.ID, other.ID}; !slices.Equal(got, want) {
		t.Errorf("alice's list = %v, want %v", got, want)
	}
	if got, want := env.chatList(t, "bob"), []string{other.ID, original.ID}; !slices.Equal(got, want) {
		t.Errorf("bob's list = %v, want %v", got, want)
	}

	const autofocus = `rows="2" autofocus>`
	_, body := env.do(t, "alice", http.MethodGet, page, nil, false)
	if got := outline(body); got != "mmm|" {
		t.Errorf("new branch = %q", got)
	}
	if !strings.Contains(body, `Branched from <a href="/c/`+original.ID+`">Supper &lt;plans&gt;</a>`) {
		t.Error("the note does not link to the original")
	}
	if !strings.Contains(body, autofocus) {
		t.Error("a new branch does not focus the message box")
	}
	if n := strings.Count(body, `title="Branch of another chat"`); n != 1 {
		t.Errorf("%d chats are marked as branches", n)
	}
	if _, body := env.do(t, "alice", http.MethodGet, "/c/"+original.ID, nil, false); outline(body) != "mmmm" || strings.Contains(body, autofocus) {
		t.Errorf("original = %q", outline(body))
	}

	first := say(branchID, "new 1")
	second := say(branchID, "new 2")
	_, body = env.do(t, "alice", http.MethodGet, page, nil, false)
	if got := outline(body); got != "mmm|mm" || strings.Contains(body, autofocus) {
		t.Errorf("continued branch = %q", got)
	}
	copied, err := env.store.ListAllMessages(ctx, branchID)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		before int64
		limit  int
		want   string
	}{
		{second.ID, 1, "m"},
		{second.ID, 2, "m|m"},
		{first.ID, 2, "mm|"},
		{copied[2].ID, 2, "mm"},
	} {
		_, body := env.do(t, "alice", http.MethodGet, fmt.Sprintf("/ui/conversations/%s/messages?before=%d&limit=%d", branchID, tc.before, tc.limit), nil, true)
		if got := outline(body); got != tc.want {
			t.Errorf("%d messages before %d = %q, want %q", tc.limit, tc.before, got, tc.want)
		}
	}

	// The note stays in place when the last copied message is deleted.
	if _, err := env.store.DB().Exec(`DELETE FROM messages WHERE id = ?`, copied[2].ID); err != nil {
		t.Fatal(err)
	}
	if _, body := env.do(t, "alice", http.MethodGet, page, nil, false); outline(body) != "mm|mm" {
		t.Errorf("after deleting a copied message = %q", outline(body))
	}

	// Someone who cannot open the original, or anyone after it is deleted, sees no title.
	if _, err := env.store.AddParticipants(ctx, branchID, []string{"carol"}, "alice"); err != nil {
		t.Fatal(err)
	}
	hidden := func(member string) {
		t.Helper()
		if _, body := env.do(t, member, http.MethodGet, page, nil, false); !strings.Contains(body, "Branched from another chat.") || strings.Contains(body, original.ID) {
			t.Errorf("%s sees the original", member)
		}
	}
	hidden("carol")
	if err := env.store.DeleteConversation(ctx, original.ID); err != nil {
		t.Fatal(err)
	}
	hidden("alice")
}
