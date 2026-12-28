package web_test

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/bowmanjd/attache/internal/agent"
	"github.com/bowmanjd/attache/internal/agent/fakepi"
	"github.com/bowmanjd/attache/internal/chat"
	"github.com/bowmanjd/attache/internal/config"
	"github.com/bowmanjd/attache/internal/events"
	"github.com/bowmanjd/attache/internal/httpapi"
	"github.com/bowmanjd/attache/internal/store"
	"github.com/bowmanjd/attache/internal/web"
)

func TestStatusLineNamesWhatAttyIsDoingAndClearsForTheAnswer(t *testing.T) {
	topics := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		reply := "parsnip soup"
		if strings.Contains(string(body), "Roasted parsnips - Example Kitchen") {
			reply = "roasted parsnips and rosemary"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"content": reply}}},
		})
	}))
	defer topics.Close()

	cfg := config.Default()
	cfg.StateDir = t.TempDir()
	cfg.Models.TitleModel = "fast"
	cfg.Models.TitleURL = topics.URL
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	hub := events.NewHub(64)
	chatSvc := chat.NewService(cfg, st, nil, hub)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	mgr := agent.NewManager(agent.ManagerConfig{
		Binary:        exe,
		SessionsDir:   cfg.SessionsDir(),
		IdleTimeout:   5 * time.Minute,
		ShutdownGrace: 2 * time.Second,
		ExtraEnv:      []string{fakepi.EnvHelperMode + "=1"},
		OnEvent:       chatSvc.HandleAgentEvent,
	})
	chatSvc.SetAgentManager(mgr)
	ui, err := web.New(web.Options{Chat: chatSvc, Hub: hub})
	if err != nil {
		t.Fatal(err)
	}
	api := httpapi.New(httpapi.Options{DevMember: "alice", Chat: chatSvc, Hub: hub})
	mux := http.NewServeMux()
	api.Register(mux)
	ui.Register(mux)
	srv := httptest.NewServer(api.Wrap(mux))
	defer func() {
		srv.Close()
		chatSvc.Close()
		_ = mgr.Shutdown(context.Background())
		_ = st.Close()
	}()

	conv, err := chatSvc.CreateConversation(context.Background(), "alice", "", "web")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/ui/events?conversation_id="+conv.ID, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	reader := bufio.NewReader(resp.Body)

	post, err := http.PostForm(srv.URL+"/ui/conversations/"+conv.ID+"/messages", url.Values{"body": {"PONDER dinner"}})
	if err != nil {
		t.Fatal(err)
	}
	post.Body.Close()

	const statusStart = `<hx-partial hx-target="#stream-status" hx-swap="innerHTML">`
	var shown []string
	for {
		data := readNextSSEData(t, reader)
		if _, rest, ok := strings.Cut(data, statusStart); ok {
			text, _, _ := strings.Cut(rest, "</hx-partial>")
			text = strings.ReplaceAll(text, "&#39;", "'")
			shown = append(shown, text)
			if strings.Contains(text, "still thinking about") {
				page, err := http.Get(srv.URL + "/c/" + conv.ID)
				if err != nil {
					t.Fatal(err)
				}
				html, _ := io.ReadAll(page.Body)
				page.Body.Close()
				if !strings.Contains(string(html), `class="status-line">I&#39;m still thinking about parsnip soup.</p>`) {
					t.Error("a page opened during the turn does not show the status")
				}
			}
		}
		if strings.Contains(data, "stream-trailing") && strings.Contains(data, "Roast the parsnips") {
			break
		}
	}
	want := []string{
		"I'm thinking about that now.",
		"I'm still thinking about parsnip soup.",
		"I'm searching the web now.",
		"I found results about roasted parsnips and rosemary.",
		"",
	}
	if strings.Join(shown, "|") != strings.Join(want, "|") {
		t.Errorf("status line showed %q, want %q", shown, want)
	}
	msgs, err := st.ListAllMessages(context.Background(), conv.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range msgs {
		if strings.Contains(m.BodyMarkdown, "thinking about") || strings.Contains(m.BodyMarkdown, "found results") {
			t.Errorf("a status was saved: %q", m.BodyMarkdown)
		}
	}
}
