package web_test

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/bowmanjd/attache/internal/store"
)

func TestMessageMenuExportsAndBranches(t *testing.T) {
	ctx := context.Background()
	env := newWebGroupEnv(t)
	conv, err := env.store.CreateConversation(ctx, store.CreateConversationParams{
		Owner: "alice", Title: `Café "menu" / week 2`, TitleSource: "manual", Origin: "web",
	})
	if err != nil {
		t.Fatal(err)
	}
	msg, err := env.store.CreateMessage(ctx, store.CreateMessageParams{
		ConversationID: conv.ID, SenderKind: "member", SenderID: "alice", SenderDisplayName: "Alice", BodyMarkdown: "1. **Soup**\n2. <b>Bread</b>",
	})
	if err != nil {
		t.Fatal(err)
	}
	path := fmt.Sprintf("/ui/conversations/%s/messages/%d/", conv.ID, msg.ID)

	resp, body := env.do(t, "alice", http.MethodGet, path+"markdown", nil, false)
	if resp.StatusCode != http.StatusOK || body != "1. **Soup**\n2. <b>Bread</b>\n" {
		t.Errorf("export = %d %q", resp.StatusCode, body)
	}
	if got := resp.Header.Get("Content-Type"); got != "text/markdown; charset=utf-8" {
		t.Errorf("Content-Type = %q", got)
	}
	if got := resp.Header.Get("Content-Disposition"); !strings.HasPrefix(got, "attachment; filename*=utf-8''Caf%C3%A9-menu-week-2-20") || !strings.HasSuffix(got, ".md") {
		t.Errorf("Content-Disposition = %q", got)
	}
	for _, request := range [][2]string{{http.MethodGet, "markdown"}, {http.MethodPost, "branch"}} {
		if resp, _ := env.do(t, "bob", request[0], path+request[1], nil, true); resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s for bob = %d", request[1], resp.StatusCode)
		}
	}

	resp, _ = env.do(t, "alice", http.MethodPost, path+"branch", nil, true)
	target := resp.Header.Get("HX-Redirect")
	if !strings.HasPrefix(target, "/c/conv_") || target == "/c/"+conv.ID {
		t.Fatalf("branch = %d, redirect %q", resp.StatusCode, target)
	}
	if _, page := env.do(t, "alice", http.MethodGet, target, nil, false); !strings.Contains(page, "<strong>Soup</strong>") || !strings.Contains(page, "week 2 (branch)") {
		t.Error("the branch does not show the copied message")
	}
}
