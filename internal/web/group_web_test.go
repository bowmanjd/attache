package web_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bowmanjd/attache/internal/agent"
	"github.com/bowmanjd/attache/internal/agent/fakepi"
	"github.com/bowmanjd/attache/internal/auth"
	"github.com/bowmanjd/attache/internal/chat"
	"github.com/bowmanjd/attache/internal/config"
	"github.com/bowmanjd/attache/internal/events"
	"github.com/bowmanjd/attache/internal/httpapi"
	"github.com/bowmanjd/attache/internal/store"
	"github.com/bowmanjd/attache/internal/web"
)

type webGroupEnv struct {
	server *httptest.Server
	store  *store.Store
	hub    *events.Hub
	chat   *chat.Service
	tokens map[string]string
}

func newWebGroupEnv(t *testing.T) *webGroupEnv {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Default()
	cfg.StateDir = dir

	rosterPath := filepath.Join(dir, "members.json")
	rawRoster, _ := json.Marshal(map[string]any{
		"members": []map[string]any{
			{"name": "alice", "oidc_username": "alice", "display_name": "Alice"},
			{"name": "bob", "oidc_username": "bob", "display_name": "Bob"},
			{"name": "carol", "oidc_username": "carol", "display_name": "Carol"},
		},
	})
	if err := os.WriteFile(rosterPath, rawRoster, 0o600); err != nil {
		t.Fatal(err)
	}
	roster, err := config.LoadMemberRosterFile(rosterPath)
	if err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	hub := events.NewHub(128)
	hub.SetPresenceGrace(120 * time.Millisecond)
	chatSvc := chat.NewService(cfg, st, nil, hub)
	chatSvc.SetRoster(roster)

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

	authSvc, err := auth.New(context.Background(), auth.Options{
		Config: cfg,
		Store:  st,
		Roster: roster,
	})
	if err != nil {
		t.Fatal(err)
	}
	tokens := make(map[string]string, 3)
	for _, m := range []string{"alice", "bob", "carol"} {
		_, secret, err := authSvc.CreateMemberToken(context.Background(), m, m+"-web")
		if err != nil {
			t.Fatal(err)
		}
		tokens[m] = secret
	}

	api := httpapi.New(httpapi.Options{Auth: authSvc, Chat: chatSvc, Hub: hub})
	ui, err := web.New(web.Options{Auth: authSvc, Chat: chatSvc, Hub: hub})
	if err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	authSvc.Register(mux)
	api.Register(mux)
	ui.Register(mux)
	srv := httptest.NewServer(api.Wrap(mux))

	t.Cleanup(func() {
		srv.Close()
		hub.Close()
		chatSvc.Close()
		_ = mgr.Shutdown(context.Background())
		_ = st.Close()
	})

	return &webGroupEnv{
		server: srv,
		store:  st,
		hub:    hub,
		chat:   chatSvc,
		tokens: tokens,
	}
}

func (e *webGroupEnv) do(t *testing.T, member, method, path string, form url.Values, hx bool) (*http.Response, string) {
	t.Helper()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequest(method, e.server.URL+path, body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+e.tokens[member])
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if hx {
		req.Header.Set("HX-Request", "true")
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, string(raw)
}

func (e *webGroupEnv) doJSON(t *testing.T, member, method, path string, payload any) (*http.Response, string) {
	t.Helper()
	b, _ := json.Marshal(payload)
	req, err := http.NewRequest(method, e.server.URL+path, bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+e.tokens[member])
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, string(raw)
}

type uiSSERecord struct {
	Event string
	Data  string
}

func openUISSE(t *testing.T, env *webGroupEnv, member, query string) (<-chan uiSSERecord, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	u := env.server.URL + "/ui/events"
	if query != "" {
		u += "?" + query
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+env.tokens[member])
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		cancel()
		t.Fatalf("GET /ui/events status = %d: %s", resp.StatusCode, b)
	}

	ch := make(chan uiSSERecord, 128)
	go func() {
		defer close(ch)
		defer resp.Body.Close()
		r := bufio.NewReader(resp.Body)
		var cur uiSSERecord
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimRight(line, "\r\n")
			if line == "" {
				if cur.Event != "" || cur.Data != "" {
					select {
					case ch <- cur:
					case <-ctx.Done():
						return
					}
					cur = uiSSERecord{}
				}
				continue
			}
			if v, ok := strings.CutPrefix(line, "event: "); ok {
				cur.Event = v
			} else if v, ok := strings.CutPrefix(line, "data: "); ok {
				if cur.Data != "" {
					cur.Data += "\n"
				}
				cur.Data += v
			}
		}
	}()
	return ch, cancel
}

func waitUISSE(t *testing.T, ch <-chan uiSSERecord, match func(uiSSERecord) bool, desc string) uiSSERecord {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case rec, ok := <-ch:
			if !ok {
				t.Fatalf("UI SSE closed waiting for %s", desc)
			}
			if match(rec) {
				return rec
			}
		case <-deadline:
			t.Fatalf("timed out waiting for %s", desc)
		}
	}
}

func TestWebGroupChatParticipantsHouseholdAndModeToggle(t *testing.T) {
	env := newWebGroupEnv(t)

	// Start a household Conversation from the UI.
	resp, _ := env.do(t, "alice", http.MethodPost, "/ui/conversations", url.Values{"owner": {"household"}}, true)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("create household conv status = %d, want 204", resp.StatusCode)
	}
	houseTarget := resp.Header.Get("HX-Redirect")
	houseID := strings.TrimPrefix(houseTarget, "/c/")
	if houseID == "" || houseID == houseTarget {
		t.Fatalf("unexpected household HX-Redirect %q", houseTarget)
	}
	houseConv, err := env.store.GetConversation(context.Background(), houseID)
	if err != nil {
		t.Fatal(err)
	}
	if houseConv.Owner != "household" || len(houseConv.Participants) != 3 {
		t.Fatalf("household conv owner=%q participants=%v, want household with 3 members", houseConv.Owner, houseConv.Participants)
	}

	// Start a Member-owned Conversation for Alice.
	resp, _ = env.do(t, "alice", http.MethodPost, "/ui/conversations", url.Values{}, true)
	convID := strings.TrimPrefix(resp.Header.Get("HX-Redirect"), "/c/")

	// The participants dialog warns about history visibility, and the page keeps its stream open in the background.
	resp, html := env.do(t, "alice", http.MethodGet, "/c/"+convID, nil, false)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /c/%s status = %d", convID, resp.StatusCode)
	}
	resp, dialog := env.do(t, "alice", http.MethodGet, "/ui/conversations/"+convID+"/dialogs/participants", nil, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("participants dialog status = %d", resp.StatusCode)
	}
	if !strings.Contains(strings.ToLower(dialog), "entire conversation history") {
		t.Fatalf("participants dialog missing history visibility warning")
	}
	if !strings.Contains(html, `"pauseOnBackground":false`) {
		t.Fatalf("workspace missing hx-config pauseOnBackground:false for visibilitychange presence")
	}

	// Alice adds Bob via UI route.
	resp, body := env.do(t, "alice", http.MethodPost, "/ui/conversations/"+convID+"/participants", url.Values{"member": {"bob"}}, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("add participant status = %d: %s", resp.StatusCode, body)
	}
	if !strings.Contains(body, "Bob") {
		t.Fatalf("expected updated participants partial containing Bob, got: %s", body)
	}

	// Group Conversation page now shows @ mention menu, group_reply_mode control, and remove button for Alice.
	resp, aliceHTML := env.do(t, "alice", http.MethodGet, "/c/"+convID, nil, false)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /c/%s (alice) status = %d", convID, resp.StatusCode)
	}
	for _, want := range []string{`class="mention-menu"`, `data-mention="@atty"`, `data-mention="@bob"`, `id="group-mode-control"`} {
		if !strings.Contains(aliceHTML, want) {
			t.Fatalf("alice group HTML missing %q", want)
		}
	}
	if _, dialog := env.do(t, "alice", http.MethodGet, "/ui/conversations/"+convID+"/dialogs/participants", nil, true); !strings.Contains(dialog, "/participants/bob/remove") {
		t.Fatalf("alice's participants dialog has no way to remove bob:\n%s", dialog)
	}

	// Non-owner Bob sees Leave button and can toggle group_reply_mode.
	resp, bobHTML := env.do(t, "bob", http.MethodGet, "/ui/conversations/"+convID+"/dialogs/participants", nil, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("bob's participants dialog status = %d", resp.StatusCode)
	}
	if !strings.Contains(bobHTML, "/ui/conversations/"+convID+"/leave") {
		t.Fatalf("bob group HTML missing leave action")
	}
	resp, modePartial := env.do(t, "bob", http.MethodPost, "/ui/conversations/"+convID+"/group-reply-mode", url.Values{"group_reply_mode": {"mentions_only"}}, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("toggle group_reply_mode status = %d: %s", resp.StatusCode, modePartial)
	}
	if !strings.Contains(modePartial, "Mentions only") {
		t.Fatalf("expected Mentions only button in partial: %s", modePartial)
	}
	toggledConv, err := env.store.GetConversation(context.Background(), convID)
	if err != nil || toggledConv.GroupReplyMode != "mentions_only" {
		t.Fatalf("persisted group_reply_mode = %q (err=%v), want mentions_only", toggledConv.GroupReplyMode, err)
	}

	// Bob leaves via UI route.
	resp, _ = env.do(t, "bob", http.MethodPost, "/ui/conversations/"+convID+"/leave", url.Values{}, true)
	if resp.StatusCode != http.StatusNoContent || resp.Header.Get("HX-Redirect") != "/" {
		t.Fatalf("bob leave status=%d HX-Redirect=%q, want 204 + /", resp.StatusCode, resp.Header.Get("HX-Redirect"))
	}
}

func TestWebMentionHighlightingUnreadBadgesAndLivePresence(t *testing.T) {
	env := newWebGroupEnv(t)

	// Create group Conversation with Alice and Bob.
	conv, err := env.chat.CreateConversationWithOptions(context.Background(), "alice", chat.CreateConversationOptions{
		Title:          "Design Sync",
		Participants:   []string{"bob"},
		GroupReplyMode: "mentions_only",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Alice posts a message mentioning @bob (and also `@bob` inside inline code).
	resp, _ := env.do(t, "alice", http.MethodPost, "/ui/conversations/"+conv.ID+"/messages", url.Values{
		"body": {"Hey @bob check `@bob` please"},
	}, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("alice post status = %d", resp.StatusCode)
	}

	// Verify rendered HTML highlights @bob outside code and includes Alice's sent history for up-arrow recall.
	resp, alicePage := env.do(t, "alice", http.MethodGet, "/c/"+conv.ID, nil, false)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("alice page status = %d", resp.StatusCode)
	}
	if !strings.Contains(alicePage, `<mark class="mention" data-variant="member">@bob</mark>`) {
		t.Fatalf("expected highlighted @bob mention in HTML:\n%s", alicePage)
	}
	if !strings.Contains(alicePage, `<code>@bob</code>`) {
		t.Fatalf("inline code `@bob` should not be wrapped in <mark>:\n%s", alicePage)
	}
	if !strings.Contains(alicePage, `class="sent-history"`) || !strings.Contains(alicePage, "Hey @bob check") {
		t.Fatalf("missing sent-history for desktop up-arrow recall")
	}

	// Bob's sidebar shows unread count 1 before visiting the Conversation.
	resp, sidebarBefore := env.do(t, "bob", http.MethodGet, "/ui/conversations", nil, false)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("bob sidebar status = %d", resp.StatusCode)
	}
	if !strings.Contains(sidebarBefore, `data-variant="unread">1<`) {
		t.Fatalf("expected unread badge 1 in bob sidebar before reading:\n%s", sidebarBefore)
	}

	// Visiting /c/{id} marks the Conversation read for Bob.
	resp, bobPage := env.do(t, "bob", http.MethodGet, "/c/"+conv.ID, nil, false)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("bob page status = %d", resp.StatusCode)
	}
	if strings.Contains(bobPage, `data-variant="unread">`) {
		t.Fatalf("expected unread badge cleared after opening Conversation")
	}

	// Open live /ui/events streams for Alice and Bob.
	aliceSSE, cancelAlice := openUISSE(t, env, "alice", "conversation_id="+conv.ID+"&visible=1")
	defer cancelAlice()
	_ = waitUISSE(t, aliceSSE, func(r uiSSERecord) bool { return r.Event == "connected" }, "alice connected")

	bobSSE, cancelBob := openUISSE(t, env, "bob", "conversation_id="+conv.ID+"&visible=1")
	defer cancelBob()
	bobConn := waitUISSE(t, bobSSE, func(r uiSSERecord) bool { return r.Event == "connected" }, "bob connected")
	var connPayload struct {
		StreamID string `json:"stream_id"`
	}
	if err := json.Unmarshal([]byte(bobConn.Data), &connPayload); err != nil || connPayload.StreamID == "" {
		t.Fatalf("bad bob connected payload: %s", bobConn.Data)
	}

	// Alice sees Bob in live presence bar.
	waitUISSE(t, aliceSSE, func(r uiSSERecord) bool {
		return strings.Contains(r.Data, `hx-target="#presence-bar"`) && strings.Contains(r.Data, "Bob")
	}, "alice presence-bar with Bob")

	// Bob hides his tab via POST /ui/presence -> Alice's presence bar drops Bob.
	resp, raw := env.doJSON(t, "bob", http.MethodPost, "/ui/presence", map[string]any{
		"stream_id":       connPayload.StreamID,
		"conversation_id": conv.ID,
		"visible":         false,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /ui/presence hide status = %d: %s", resp.StatusCode, raw)
	}
	waitUISSE(t, aliceSSE, func(r uiSSERecord) bool {
		return strings.Contains(r.Data, `hx-target="#presence-bar"`) && !strings.Contains(r.Data, "Bob")
	}, "alice presence-bar without Bob")

	// While Bob's tab is hidden, Alice sends a message -> Bob's sidebar SSE updates with unread badge 1.
	resp, _ = env.do(t, "alice", http.MethodPost, "/ui/conversations/"+conv.ID+"/messages", url.Values{
		"body": {"Are you back yet?"},
	}, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("alice hidden-tab post status = %d", resp.StatusCode)
	}
	waitUISSE(t, bobSSE, func(r uiSSERecord) bool {
		return strings.Contains(r.Data, `hx-target="#sidebar-list"`) && strings.Contains(r.Data, `data-variant="unread">1<`)
	}, "bob sidebar unread badge 1 while hidden")

	// Bob makes his tab visible again -> server marks Conversation read and updates Bob's sidebar.
	resp, raw = env.doJSON(t, "bob", http.MethodPost, "/ui/presence", map[string]any{
		"stream_id":       connPayload.StreamID,
		"conversation_id": conv.ID,
		"visible":         true,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /ui/presence visible status = %d: %s", resp.StatusCode, raw)
	}
	waitUISSE(t, bobSSE, func(r uiSSERecord) bool {
		return strings.Contains(r.Data, `hx-target="#sidebar-list"`) && !strings.Contains(r.Data, `data-variant="unread">`)
	}, "bob sidebar unread badge cleared on visible")
}
