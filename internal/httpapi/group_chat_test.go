package httpapi_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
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
)

type groupTestEnv struct {
	server        *httptest.Server
	cfg           *config.Config
	store         *store.Store
	hub           *events.Hub
	agent         *agent.Manager
	chat          *chat.Service
	auth          *auth.Service
	tokens        map[string]string
	transcriptDir string
}

func newGroupTestEnv(t *testing.T, cfgMods ...func(*config.Config)) *groupTestEnv {
	t.Helper()
	dir := t.TempDir()
	transcriptDir := filepath.Join(dir, "transcripts")
	cfg := config.Default()
	cfg.StateDir = dir
	cfg.Transcripts = config.TranscriptsConfig{
		MemberDirTemplate: filepath.Join(transcriptDir, "{member}", "conversations"),
		HouseholdDir:      filepath.Join(transcriptDir, "shared", "conversations"),
	}
	for _, mod := range cfgMods {
		if mod != nil {
			mod(cfg)
		}
	}

	roster, err := config.NewStaticMemberRoster([]string{"alice", "bob", "carol"})
	if err != nil {
		t.Fatal(err)
	}
	// Give readable display names to verify attribution and d1-2b formatting.
	roster.Members[0].DisplayName = "Alice"
	roster.Members[1].DisplayName = "Bob"
	roster.Members[2].DisplayName = "Carol"
	// Re-index display names via a JSON round-trip through LoadMemberRosterFile.
	rosterPath := filepath.Join(dir, "members.json")
	rawRoster, err := json.Marshal(map[string]any{
		"members": []map[string]any{
			{"name": "alice", "oidc_username": "alice", "display_name": "Alice"},
			{"name": "bob", "oidc_username": "bob", "display_name": "Bob"},
			{"name": "carol", "oidc_username": "carol", "display_name": "Carol"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rosterPath, rawRoster, 0o600); err != nil {
		t.Fatal(err)
	}
	roster, err = config.LoadMemberRosterFile(rosterPath)
	if err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(cfg.DBPath())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	hub := events.NewHub(256)
	chatSvc := chat.NewService(cfg, st, nil, hub)
	chatSvc.SetRoster(roster)

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	mgr := agent.NewManager(agent.ManagerConfig{
		Binary:        exe,
		SessionsDir:   cfg.SessionsDir(),
		IdleTimeout:   5 * time.Minute,
		ShutdownGrace: 2 * time.Second,
		ExtraEnv: []string{
			fakepi.EnvHelperMode + "=1",
		},
		OnEvent: chatSvc.HandleAgentEvent,
	})
	chatSvc.SetAgentManager(mgr)

	authSvc, err := auth.New(context.Background(), auth.Options{
		Config: cfg,
		Store:  st,
		Roster: roster,
	})
	if err != nil {
		t.Fatalf("auth.New: %v", err)
	}

	tokens := make(map[string]string, 3)
	for _, m := range []string{"alice", "bob", "carol"} {
		_, secret, err := authSvc.CreateMemberToken(context.Background(), m, m+"-test")
		if err != nil {
			t.Fatal(err)
		}
		tokens[m] = secret
	}

	api := httpapi.New(httpapi.Options{
		Auth:           authSvc,
		Chat:           chatSvc,
		Hub:            hub,
		AgentCallbacks: mgr,
	})
	mux := http.NewServeMux()
	authSvc.Register(mux)
	api.Register(mux)
	srv := httptest.NewServer(api.Wrap(mux))

	t.Cleanup(func() {
		srv.Close()
		hub.Close()
		chatSvc.Close()
		_ = mgr.Shutdown(context.Background())
		_ = st.Close()
	})

	return &groupTestEnv{
		server:        srv,
		cfg:           cfg,
		store:         st,
		hub:           hub,
		agent:         mgr,
		chat:          chatSvc,
		auth:          authSvc,
		tokens:        tokens,
		transcriptDir: transcriptDir,
	}
}

func (e *groupTestEnv) doJSON(t *testing.T, member, method, path string, body any) (*http.Response, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, e.server.URL+path, rdr)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if member != "" {
		req.Header.Set("Authorization", "Bearer "+e.tokens[member])
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	raw, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("read body %s %s: %v", method, path, err)
	}
	return resp, raw
}

type sseRecord struct {
	ID    string
	Event string
	Data  string
}

func openMemberSSE(t *testing.T, env *groupTestEnv, member, rawQuery string) (<-chan sseRecord, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	url := env.server.URL + "/api/v1/events"
	if rawQuery != "" {
		url += "?" + rawQuery
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		cancel()
		t.Fatalf("new SSE request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+env.tokens[member])
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		cancel()
		t.Fatalf("SSE connect: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		cancel()
		t.Fatalf("SSE status = %d: %s", resp.StatusCode, body)
	}

	ch := make(chan sseRecord, 128)
	go func() {
		defer close(ch)
		defer resp.Body.Close()
		reader := bufio.NewReader(resp.Body)
		var cur sseRecord
		for {
			line, err := reader.ReadString('\n')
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
					cur = sseRecord{}
				}
				continue
			}
			if strings.HasPrefix(line, ":") {
				continue
			}
			if v, ok := strings.CutPrefix(line, "id: "); ok {
				cur.ID = v
			} else if v, ok := strings.CutPrefix(line, "event: "); ok {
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

func waitSSEEvent(t *testing.T, ch <-chan sseRecord, wantEvent string, timeout time.Duration) sseRecord {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case rec, ok := <-ch:
			if !ok {
				t.Fatalf("SSE stream closed while waiting for %q", wantEvent)
			}
			if rec.Event == wantEvent {
				return rec
			}
		case <-deadline:
			t.Fatalf("timed out waiting for SSE event %q", wantEvent)
		}
	}
}

func TestParticipantManagementHouseholdAndOwnershipImmutability(t *testing.T) {
	env := newGroupTestEnv(t)

	// Open SSE streams for Alice and Bob to observe participants_changed broadcasts.
	aliceSSE, cancelAlice := openMemberSSE(t, env, "alice", "")
	defer cancelAlice()
	bobSSE, cancelBob := openMemberSSE(t, env, "bob", "")
	defer cancelBob()
	waitSSEEvent(t, aliceSSE, "connected", 3*time.Second)
	waitSSEEvent(t, bobSSE, "connected", 3*time.Second)

	// Alice creates a private Conversation and posts a message.
	resp, raw := env.doJSON(t, "alice", http.MethodPost, "/api/v1/conversations", map[string]any{
		"title": "Family Trip",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create conv status = %d: %s", resp.StatusCode, raw)
	}
	var conv store.Conversation
	if err := json.Unmarshal(raw, &conv); err != nil {
		t.Fatal(err)
	}

	resp, raw = env.doJSON(t, "alice", http.MethodPost, "/api/v1/conversations/"+conv.ID+"/messages", map[string]any{
		"body":    "Before Bob joined",
		"trigger": "never",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("alice post status = %d: %s", resp.StatusCode, raw)
	}

	// Bob cannot view the Conversation yet.
	resp, _ = env.doJSON(t, "bob", http.MethodGet, "/api/v1/conversations/"+conv.ID, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("bob before add status = %d, want 404", resp.StatusCode)
	}

	// Alice adds Bob as Participant.
	resp, raw = env.doJSON(t, "alice", http.MethodPost, "/api/v1/conversations/"+conv.ID+"/participants", map[string]any{
		"members": []string{"bob"},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("add bob status = %d: %s", resp.StatusCode, raw)
	}
	var updated store.Conversation
	if err := json.Unmarshal(raw, &updated); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(updated.Participants, "bob") || !slices.Contains(updated.Participants, "alice") {
		t.Fatalf("expected alice and bob in participants, got %v", updated.Participants)
	}

	// Both Alice and Bob receive participants_changed SSE events.
	waitSSEEvent(t, aliceSSE, "participants_changed", 3*time.Second)
	waitSSEEvent(t, bobSSE, "participants_changed", 3*time.Second)

	// Bob sees the full Conversation history, including messages before he joined.
	resp, raw = env.doJSON(t, "bob", http.MethodGet, "/api/v1/conversations/"+conv.ID+"/messages", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("bob list messages status = %d: %s", resp.StatusCode, raw)
	}
	var msgsResp struct {
		Messages []store.Message `json:"messages"`
	}
	if err := json.Unmarshal(raw, &msgsResp); err != nil {
		t.Fatal(err)
	}
	if len(msgsResp.Messages) != 1 || msgsResp.Messages[0].BodyMarkdown != "Before Bob joined" {
		t.Fatalf("bob expected full history, got %+v", msgsResp.Messages)
	}

	// Non-owner Bob cannot add Carol or remove Alice.
	resp, _ = env.doJSON(t, "bob", http.MethodPost, "/api/v1/conversations/"+conv.ID+"/participants", map[string]any{
		"members": []string{"carol"},
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("bob adding carol status = %d, want 403", resp.StatusCode)
	}
	resp, _ = env.doJSON(t, "bob", http.MethodDelete, "/api/v1/conversations/"+conv.ID+"/participants/alice", nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("bob removing alice status = %d, want 403", resp.StatusCode)
	}

	// Owner Alice cannot leave without deleting, cannot remove herself, and cannot change owner.
	resp, _ = env.doJSON(t, "alice", http.MethodDelete, "/api/v1/conversations/"+conv.ID+"/participants/me", nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("owner leave status = %d, want 403", resp.StatusCode)
	}
	resp, _ = env.doJSON(t, "alice", http.MethodDelete, "/api/v1/conversations/"+conv.ID+"/participants/alice", nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("owner self-remove status = %d, want 403", resp.StatusCode)
	}
	resp, _ = env.doJSON(t, "alice", http.MethodPatch, "/api/v1/conversations/"+conv.ID, map[string]any{
		"owner": "bob",
	})
	if resp.StatusCode != http.StatusBadRequest && resp.StatusCode != http.StatusForbidden {
		t.Fatalf("patch owner status = %d, want 400 or 403", resp.StatusCode)
	}

	// Bob posts a message, then leaves the Conversation.
	resp, raw = env.doJSON(t, "bob", http.MethodPost, "/api/v1/conversations/"+conv.ID+"/messages", map[string]any{
		"body":    "Count me in for Saturday",
		"trigger": "never",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("bob post status = %d: %s", resp.StatusCode, raw)
	}
	resp, raw = env.doJSON(t, "bob", http.MethodDelete, "/api/v1/conversations/"+conv.ID+"/participants/me", nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("bob leave status = %d: %s", resp.StatusCode, raw)
	}
	waitSSEEvent(t, aliceSSE, "participants_changed", 3*time.Second)

	// Bob can no longer view the Conversation, but his past message retains attribution.
	resp, _ = env.doJSON(t, "bob", http.MethodGet, "/api/v1/conversations/"+conv.ID, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("bob after leave status = %d, want 404", resp.StatusCode)
	}
	resp, raw = env.doJSON(t, "alice", http.MethodGet, "/api/v1/conversations/"+conv.ID+"/messages", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("alice list messages status = %d: %s", resp.StatusCode, raw)
	}
	if err := json.Unmarshal(raw, &msgsResp); err != nil {
		t.Fatal(err)
	}
	if len(msgsResp.Messages) != 2 {
		t.Fatalf("expected 2 messages preserved, got %d", len(msgsResp.Messages))
	}
	if msgsResp.Messages[1].SenderID == nil || *msgsResp.Messages[1].SenderID != "bob" || msgsResp.Messages[1].SenderDisplayName != "Bob" {
		t.Fatalf("bob's past message lost attribution: %+v", msgsResp.Messages[1])
	}

	// Alice adds Carol and then removes Carol.
	resp, raw = env.doJSON(t, "alice", http.MethodPost, "/api/v1/conversations/"+conv.ID+"/participants", map[string]any{
		"members": []string{"carol"},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("add carol status = %d: %s", resp.StatusCode, raw)
	}
	resp, raw = env.doJSON(t, "alice", http.MethodDelete, "/api/v1/conversations/"+conv.ID+"/participants/carol", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("remove carol status = %d: %s", resp.StatusCode, raw)
	}
	resp, _ = env.doJSON(t, "carol", http.MethodGet, "/api/v1/conversations/"+conv.ID, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("carol after removal status = %d, want 404", resp.StatusCode)
	}

	// Household Conversation includes all configured Members; any Member can manage settings and delete.
	resp, raw = env.doJSON(t, "alice", http.MethodPost, "/api/v1/conversations", map[string]any{
		"owner": "household",
		"title": "Household Chores",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create household conv status = %d: %s", resp.StatusCode, raw)
	}
	var houseConv store.Conversation
	if err := json.Unmarshal(raw, &houseConv); err != nil {
		t.Fatal(err)
	}
	if houseConv.Owner != "household" {
		t.Fatalf("household owner = %q, want household", houseConv.Owner)
	}
	for _, m := range []string{"alice", "bob", "carol"} {
		if !slices.Contains(houseConv.Participants, m) {
			t.Fatalf("household missing participant %q: %v", m, houseConv.Participants)
		}
	}

	// Bob (non-creator) can toggle group_reply_mode and archive/unarchive a household Conversation.
	resp, raw = env.doJSON(t, "bob", http.MethodPatch, "/api/v1/conversations/"+houseConv.ID, map[string]any{
		"group_reply_mode": "mentions_only",
		"archived":         true,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("bob patch household status = %d: %s", resp.StatusCode, raw)
	}
	if err := json.Unmarshal(raw, &houseConv); err != nil {
		t.Fatal(err)
	}
	if houseConv.GroupReplyMode != "mentions_only" || houseConv.ArchivedAt == nil {
		t.Fatalf("expected mentions_only + archived, got %+v", houseConv)
	}

	// Leaving a household Conversation is refused.
	resp, _ = env.doJSON(t, "bob", http.MethodDelete, "/api/v1/conversations/"+houseConv.ID+"/participants/me", nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("leave household status = %d, want 403", resp.StatusCode)
	}

	// Carol can delete the household Conversation.
	resp, _ = env.doJSON(t, "carol", http.MethodDelete, "/api/v1/conversations/"+houseConv.ID, nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("carol delete household status = %d, want 204", resp.StatusCode)
	}
}

func TestGroupReplyModeAndUnreadMarkers(t *testing.T) {
	env := newGroupTestEnv(t)

	resp, raw := env.doJSON(t, "alice", http.MethodPost, "/api/v1/conversations", map[string]any{
		"title":        "Dinner Plans",
		"participants": []string{"bob"},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create group conv status = %d: %s", resp.StatusCode, raw)
	}
	var conv store.Conversation
	if err := json.Unmarshal(raw, &conv); err != nil {
		t.Fatal(err)
	}

	// Non-owner Bob can toggle group_reply_mode.
	resp, raw = env.doJSON(t, "bob", http.MethodPatch, "/api/v1/conversations/"+conv.ID, map[string]any{
		"group_reply_mode": "mentions_only",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("bob patch group_reply_mode status = %d: %s", resp.StatusCode, raw)
	}
	if err := json.Unmarshal(raw, &conv); err != nil {
		t.Fatal(err)
	}
	if conv.GroupReplyMode != "mentions_only" {
		t.Fatalf("group_reply_mode = %q, want mentions_only", conv.GroupReplyMode)
	}

	// Alice sends two messages.
	var msg1ID, msg2ID int64
	for i, text := range []string{"Tacos tonight?", "Or pasta?"} {
		resp, raw = env.doJSON(t, "alice", http.MethodPost, "/api/v1/conversations/"+conv.ID+"/messages", map[string]any{
			"body":    text,
			"trigger": "never",
		})
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("alice post %d status = %d: %s", i, resp.StatusCode, raw)
		}
		var res struct {
			Message store.Message `json:"message"`
		}
		if err := json.Unmarshal(raw, &res); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			msg1ID = res.Message.ID
		} else {
			msg2ID = res.Message.ID
		}
	}

	getUnread := func(member string) int {
		t.Helper()
		resp, raw := env.doJSON(t, member, http.MethodGet, "/api/v1/conversations", nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("list convs (%s) status = %d: %s", member, resp.StatusCode, raw)
		}
		var list struct {
			Conversations []struct {
				ID          string `json:"id"`
				UnreadCount int    `json:"unread_count"`
			} `json:"conversations"`
		}
		if err := json.Unmarshal(raw, &list); err != nil {
			t.Fatal(err)
		}
		for _, c := range list.Conversations {
			if c.ID == conv.ID {
				return c.UnreadCount
			}
		}
		t.Fatalf("conversation %s not found in %s's list", conv.ID, member)
		return -1
	}

	// Alice's own messages are not unread for Alice; Bob has 2 unread messages.
	if got := getUnread("alice"); got != 0 {
		t.Fatalf("alice unread_count = %d, want 0", got)
	}
	if got := getUnread("bob"); got != 2 {
		t.Fatalf("bob unread_count = %d, want 2", got)
	}

	// Bob reads up to msg1 -> 1 unread remains.
	resp, raw = env.doJSON(t, "bob", http.MethodPost, "/api/v1/conversations/"+conv.ID+"/read", map[string]any{
		"last_read_message_id": msg1ID,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("bob read msg1 status = %d: %s", resp.StatusCode, raw)
	}
	if got := getUnread("bob"); got != 1 {
		t.Fatalf("bob unread_count after msg1 = %d, want 1", got)
	}

	// Bob reads up to msg2 -> 0 unread.
	resp, raw = env.doJSON(t, "bob", http.MethodPost, "/api/v1/conversations/"+conv.ID+"/read", map[string]any{
		"last_read_message_id": msg2ID,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("bob read msg2 status = %d: %s", resp.StatusCode, raw)
	}
	if got := getUnread("bob"); got != 0 {
		t.Fatalf("bob unread_count after msg2 = %d, want 0", got)
	}

	// Bob replies -> Alice now has 1 unread, Bob still has 0.
	resp, raw = env.doJSON(t, "bob", http.MethodPost, "/api/v1/conversations/"+conv.ID+"/messages", map[string]any{
		"body":    "Definitely tacos!",
		"trigger": "never",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("bob reply status = %d: %s", resp.StatusCode, raw)
	}
	if got := getUnread("bob"); got != 0 {
		t.Fatalf("bob unread_count after own reply = %d, want 0", got)
	}
	if got := getUnread("alice"); got != 1 {
		t.Fatalf("alice unread_count after bob reply = %d, want 1", got)
	}
}

func assertNoSSEEvent(t *testing.T, ch <-chan sseRecord, forbiddenEvent string, wait time.Duration) {
	t.Helper()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		select {
		case rec, ok := <-ch:
			if !ok {
				return
			}
			if rec.Event == forbiddenEvent {
				t.Fatalf("unexpected SSE event %q: %s", forbiddenEvent, rec.Data)
			}
		case <-timer.C:
			return
		}
	}
}

// postQuietly stores a message without asking Atty, which counts its author as a sender.
func postQuietly(t *testing.T, env *groupTestEnv, member, convID, body string) {
	t.Helper()
	resp, raw := env.doJSON(t, member, http.MethodPost, "/api/v1/conversations/"+convID+"/messages", map[string]any{
		"body":    body,
		"trigger": "never",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("quiet post by %s: %d %s", member, resp.StatusCode, raw)
	}
}

func TestSharedConversationRepliesUntilSecondPersonWrites(t *testing.T) {
	// Without a decision model, Atty answers unaddressed messages only outside group chats.
	env := newGroupTestEnv(t)
	ctx := context.Background()

	conv, err := env.chat.CreateVoiceConversation(ctx, "household", "voice_live", "kitchen", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(conv.Participants) < 2 {
		t.Fatalf("household participants = %v, want the whole roster", conv.Participants)
	}
	if _, err := env.store.CreateMessage(ctx, store.CreateMessageParams{
		ConversationID:    conv.ID,
		SenderKind:        "member",
		SenderDisplayName: "Household",
		BodyMarkdown:      "What is a good soup?",
		SentToAgent:       true,
	}); err != nil {
		t.Fatal(err)
	}

	send := func(member, body, want string) {
		t.Helper()
		resp, raw := env.doJSON(t, member, http.MethodPost, "/api/v1/conversations/"+conv.ID+"/messages", map[string]any{
			"body": body,
		})
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("send %q: %d %s", body, resp.StatusCode, raw)
		}
		var res chat.SendMessageResult
		if err := json.Unmarshal(raw, &res); err != nil {
			t.Fatal(err)
		}
		if res.Action != want {
			t.Fatalf("%s sending %q: action = %q, want %q", member, body, res.Action, want)
		}
	}

	send("alice", "Thanks", "sent")
	send("alice", "Hey @bob look at this", "stored")
	send("alice", "Hello?", "sent")
	send("alice", "@atty ask @bob about soup", "sent")
	send("alice", "Note for @alice: buy leeks", "sent")
	send("bob", "Soup sounds good", "stored")
	send("alice", "I agree", "stored")
	send("alice", "Atty, find a recipe", "sent")

	solo, err := env.chat.CreateConversationWithOptions(ctx, "alice", chat.CreateConversationOptions{
		Participants:   []string{"bob"},
		GroupReplyMode: "mentions_only",
	})
	if err != nil {
		t.Fatal(err)
	}
	conv = solo
	send("alice", "Note to self", "stored")
}

func TestGroupChatImmediateTriggersAndMentionsOnly(t *testing.T) {
	// No decision model URL configured -> silent mentions-only fallback.
	env := newGroupTestEnv(t)

	aliceSSE, cancelAlice := openMemberSSE(t, env, "alice", "")
	defer cancelAlice()
	waitSSEEvent(t, aliceSSE, "connected", 3*time.Second)

	resp, raw := env.doJSON(t, "alice", http.MethodPost, "/api/v1/conversations", map[string]any{
		"title":        "Kitchen Chat",
		"participants": []string{"bob"},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create group conv: %d %s", resp.StatusCode, raw)
	}
	var conv store.Conversation
	if err := json.Unmarshal(raw, &conv); err != nil {
		t.Fatal(err)
	}

	postQuietly(t, env, "bob", conv.ID, "Hello all")

	// Quiet messages: plain message, @member mention, non-leading "Atty".
	quietCases := []struct {
		member string
		body   string
	}{
		{"alice", "What should we cook?"},
		{"bob", "@alice I vote tacos"},
		{"alice", "I asked Atty yesterday about soup"},
	}
	for _, tc := range quietCases {
		resp, raw = env.doJSON(t, tc.member, http.MethodPost, "/api/v1/conversations/"+conv.ID+"/messages", map[string]any{
			"body": tc.body,
		})
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("send %q: %d %s", tc.body, resp.StatusCode, raw)
		}
		var res chat.SendMessageResult
		if err := json.Unmarshal(raw, &res); err != nil {
			t.Fatal(err)
		}
		if res.Action != "stored" || res.Message == nil || res.Message.SentToAgent {
			t.Fatalf("quiet message %q got action=%q sent_to_agent=%v, want stored + false", tc.body, res.Action, res.Message != nil && res.Message.SentToAgent)
		}
	}
	assertNoSSEEvent(t, aliceSSE, "message_completed", 150*time.Millisecond)

	// Leading "Hey Atty" triggers immediately and bundles all prior quiet messages chronologically.
	resp, raw = env.doJSON(t, "bob", http.MethodPost, "/api/v1/conversations/"+conv.ID+"/messages", map[string]any{
		"body": "Hey Atty, suggest a side dish",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("trigger send: %d %s", resp.StatusCode, raw)
	}
	var trigRes chat.SendMessageResult
	if err := json.Unmarshal(raw, &trigRes); err != nil {
		t.Fatal(err)
	}
	if trigRes.Action != "sent" {
		t.Fatalf("leading Hey Atty action = %q, want sent", trigRes.Action)
	}

	completed := waitSSEEvent(t, aliceSSE, "message_completed", 5*time.Second)
	var envelope struct {
		Data store.Message `json:"data"`
	}
	if err := json.Unmarshal([]byte(completed.Data), &envelope); err != nil {
		t.Fatal(err)
	}
	wantBundled := "[Alice]: What should we cook?\n[Bob]: @alice I vote tacos\n[Alice]: I asked Atty yesterday about soup\n[Bob]: Hey Atty, suggest a side dish"
	if !strings.Contains(envelope.Data.BodyMarkdown, wantBundled) {
		t.Fatalf("expected chronological bundle %q in Atty reply, got:\n%s", wantBundled, envelope.Data.BodyMarkdown)
	}

	// Verify all messages are now marked sent_to_agent = true.
	resp, raw = env.doJSON(t, "alice", http.MethodGet, "/api/v1/conversations/"+conv.ID+"/messages", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list messages: %d %s", resp.StatusCode, raw)
	}
	var list struct {
		Messages []store.Message `json:"messages"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatal(err)
	}
	for _, m := range list.Messages {
		if !m.SentToAgent {
			t.Fatalf("message %d (%q) still has sent_to_agent=false after trigger", m.ID, m.BodyMarkdown)
		}
	}

	// Set mentions_only explicitly and verify @atty, @attache, leading "Atty:", and /skill:weather all trigger immediately.
	resp, _ = env.doJSON(t, "bob", http.MethodPatch, "/api/v1/conversations/"+conv.ID, map[string]any{
		"group_reply_mode": "mentions_only",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("patch mentions_only status = %d", resp.StatusCode)
	}
	for _, body := range []string{
		"can you check @atty please",
		"ping @attache now",
		"Atty: what time is it?",
		"/skill:weather Boston",
	} {
		resp, raw = env.doJSON(t, "alice", http.MethodPost, "/api/v1/conversations/"+conv.ID+"/messages", map[string]any{
			"body": body,
		})
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("send %q: %d %s", body, resp.StatusCode, raw)
		}
		var res chat.SendMessageResult
		if err := json.Unmarshal(raw, &res); err != nil {
			t.Fatal(err)
		}
		if res.Action != "sent" {
			t.Fatalf("trigger %q got action=%q, want sent", body, res.Action)
		}
		waitSSEEvent(t, aliceSSE, "message_completed", 5*time.Second)
	}
}

func TestGroupChatD12BEvaluatorDebounceThresholdsAndFallback(t *testing.T) {
	type sysOneReq struct {
		Model     string `json:"model"`
		State     string `json:"state"`
		Questions map[string]struct {
			Type         string `json:"type"`
			Instructions string `json:"instructions"`
		} `json:"questions"`
	}

	var (
		mu       = make(chan struct{}, 1)
		nextResp = func(req sysOneReq) (int, float64, time.Duration) {
			return http.StatusOK, 0.1, 0
		}
		captured []sysOneReq
	)
	lock := func() { mu <- struct{}{} }
	unlock := func() { <-mu }

	d1Server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/systemone" {
			http.NotFound(w, r)
			return
		}
		var req sysOneReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		lock()
		captured = append(captured, req)
		fn := nextResp
		unlock()

		status, score, delay := fn(req)
		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
				return
			}
		}
		if status != http.StatusOK {
			http.Error(w, "upstream failure", status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"answers": map[string]any{
				"q": map[string]any{"noul": score},
			},
			"usage": map[string]any{"input_tokens": 120},
		})
	}))
	defer d1Server.Close()

	env := newGroupTestEnv(t, func(cfg *config.Config) {
		cfg.GroupDecision = config.GroupDecisionConfig{
			URL:               d1Server.URL,
			Model:             "d1-2b",
			PostAttyThreshold: 0.6,
			GeneralThreshold:  0.9,
			Debounce:          config.Duration{Duration: 90 * time.Millisecond},
			Timeout:           config.Duration{Duration: 250 * time.Millisecond},
		}
	})

	aliceSSE, cancelAlice := openMemberSSE(t, env, "alice", "")
	defer cancelAlice()
	waitSSEEvent(t, aliceSSE, "connected", 3*time.Second)

	resp, raw := env.doJSON(t, "alice", http.MethodPost, "/api/v1/conversations", map[string]any{
		"title":        "Family Trivia",
		"participants": []string{"bob"},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create conv: %d %s", resp.StatusCode, raw)
	}
	var conv store.Conversation
	if err := json.Unmarshal(raw, &conv); err != nil {
		t.Fatal(err)
	}

	postQuietly(t, env, "bob", conv.ID, "Hello all")

	// 1) Debounce batching + general threshold (0.85 < 0.9 stays quiet).
	lock()
	nextResp = func(req sysOneReq) (int, float64, time.Duration) { return http.StatusOK, 0.85, 0 }
	unlock()

	resp, _ = env.doJSON(t, "alice", http.MethodPost, "/api/v1/conversations/"+conv.ID+"/messages", map[string]any{
		"body": "Hey everyone",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("first message status = %d", resp.StatusCode)
	}
	time.Sleep(35 * time.Millisecond)
	resp, _ = env.doJSON(t, "alice", http.MethodPost, "/api/v1/conversations/"+conv.ID+"/messages", map[string]any{
		"body": "anyone remember what time soccer starts?",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("second message status = %d", resp.StatusCode)
	}

	// Wait for debounce to fire once and confirm Atty stayed quiet because 0.85 < 0.9.
	assertNoSSEEvent(t, aliceSSE, "message_completed", 250*time.Millisecond)

	lock()
	if len(captured) != 1 {
		unlock()
		t.Fatalf("expected 1 batched d1-2b call after debounce, got %d", len(captured))
	}
	firstReq := captured[0]
	unlock()

	if firstReq.Model != "d1-2b" {
		t.Fatalf("d1-2b model = %q, want d1-2b", firstReq.Model)
	}
	if firstReq.Questions["q"].Type != "noul" || firstReq.Questions["q"].Instructions == "" {
		t.Fatalf("unexpected d1-2b question shape: %+v", firstReq.Questions)
	}
	if !strings.Contains(firstReq.State, "Alice") || !strings.Contains(firstReq.State, "Bob") || !strings.Contains(firstReq.State, "Atty is the family's AI assistant") {
		t.Fatalf("d1-2b state missing description: %s", firstReq.State)
	}
	if !strings.Contains(firstReq.State, "Newest message, from Alice:\nHey everyone\nanyone remember what time soccer starts?") {
		t.Fatalf("d1-2b state did not batch Alice's messages:\n%s", firstReq.State)
	}

	// 2) General threshold >= 0.9 triggers Atty and bundles prior quiet messages chronologically.
	lock()
	nextResp = func(req sysOneReq) (int, float64, time.Duration) { return http.StatusOK, 0.92, 0 }
	unlock()

	resp, _ = env.doJSON(t, "bob", http.MethodPost, "/api/v1/conversations/"+conv.ID+"/messages", map[string]any{
		"body": "What is the capital of France?",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("bob question status = %d", resp.StatusCode)
	}
	completed := waitSSEEvent(t, aliceSSE, "message_completed", 5*time.Second)
	var envelope struct {
		Data store.Message `json:"data"`
	}
	if err := json.Unmarshal([]byte(completed.Data), &envelope); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(envelope.Data.BodyMarkdown, "[Alice]: Hey everyone\n[Alice]: anyone remember what time soccer starts?\n[Bob]: What is the capital of France?") {
		t.Fatalf("expected bundled context in Atty reply, got:\n%s", envelope.Data.BodyMarkdown)
	}

	// 3) Post-Atty threshold (0.6): immediately after Atty spoke, 0.65 triggers!
	lock()
	nextResp = func(req sysOneReq) (int, float64, time.Duration) { return http.StatusOK, 0.65, 0 }
	unlock()

	resp, _ = env.doJSON(t, "bob", http.MethodPost, "/api/v1/conversations/"+conv.ID+"/messages", map[string]any{
		"body": "And what about Germany?",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("bob follow-up status = %d", resp.StatusCode)
	}
	completed = waitSSEEvent(t, aliceSSE, "message_completed", 5*time.Second)
	if err := json.Unmarshal([]byte(completed.Data), &envelope); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(envelope.Data.BodyMarkdown, "[Bob]: And what about Germany?") {
		t.Fatalf("expected post-Atty reply for Germany, got:\n%s", envelope.Data.BodyMarkdown)
	}

	// Verify d1-2b received Atty's previous message in the context window.
	lock()
	lastReq := captured[len(captured)-1]
	unlock()
	if !strings.Contains(lastReq.State, "Atty: ") {
		t.Fatalf("expected Atty's message in d1-2b context state:\n%s", lastReq.State)
	}

	// 4) Post-Atty threshold: score 0.55 < 0.6 stays quiet.
	lock()
	nextResp = func(req sysOneReq) (int, float64, time.Duration) { return http.StatusOK, 0.55, 0 }
	unlock()
	resp, _ = env.doJSON(t, "alice", http.MethodPost, "/api/v1/conversations/"+conv.ID+"/messages", map[string]any{
		"body": "Nice!",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("alice reaction status = %d", resp.StatusCode)
	}
	assertNoSSEEvent(t, aliceSSE, "message_completed", 250*time.Millisecond)

	// 5) Error and timeout fall back silently without crashing or losing messages.
	lock()
	nextResp = func(req sysOneReq) (int, float64, time.Duration) { return http.StatusInternalServerError, 0, 0 }
	unlock()
	resp, _ = env.doJSON(t, "bob", http.MethodPost, "/api/v1/conversations/"+conv.ID+"/messages", map[string]any{
		"body": "Message during 500 error",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("500-fallback message status = %d", resp.StatusCode)
	}
	assertNoSSEEvent(t, aliceSSE, "message_completed", 250*time.Millisecond)

	lock()
	nextResp = func(req sysOneReq) (int, float64, time.Duration) { return http.StatusOK, 0.99, 600 * time.Millisecond }
	unlock()
	resp, _ = env.doJSON(t, "bob", http.MethodPost, "/api/v1/conversations/"+conv.ID+"/messages", map[string]any{
		"body": "Message during timeout",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("timeout-fallback message status = %d", resp.StatusCode)
	}
	assertNoSSEEvent(t, aliceSSE, "message_completed", 450*time.Millisecond)

	// 6) Toggling to mentions_only prevents calling d1-2b at all.
	lock()
	countBefore := len(captured)
	unlock()
	resp, _ = env.doJSON(t, "bob", http.MethodPatch, "/api/v1/conversations/"+conv.ID, map[string]any{
		"group_reply_mode": "mentions_only",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("patch mentions_only: %d", resp.StatusCode)
	}
	resp, _ = env.doJSON(t, "alice", http.MethodPost, "/api/v1/conversations/"+conv.ID+"/messages", map[string]any{
		"body": "Should not invoke d1-2b",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("mentions_only msg: %d", resp.StatusCode)
	}
	assertNoSSEEvent(t, aliceSSE, "message_completed", 250*time.Millisecond)
	lock()
	countAfter := len(captured)
	unlock()
	if countAfter != countBefore {
		t.Fatalf("d1-2b was called %d times while group_reply_mode=mentions_only, want 0", countAfter-countBefore)
	}
}

func TestGroupChatActiveTurnSteerEvaluation(t *testing.T) {
	var (
		mu       = make(chan struct{}, 1)
		curScore = 0.2
	)
	lock := func() { mu <- struct{}{} }
	unlock := func() { <-mu }

	d1Server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lock()
		s := curScore
		unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"answers": map[string]any{
				"q": map[string]any{"noul": s},
			},
		})
	}))
	defer d1Server.Close()

	env := newGroupTestEnv(t, func(cfg *config.Config) {
		cfg.GroupDecision = config.GroupDecisionConfig{
			URL:               d1Server.URL,
			Model:             "d1-2b",
			PostAttyThreshold: 0.6,
			GeneralThreshold:  0.9,
			Debounce:          config.Duration{Duration: 60 * time.Millisecond},
			Timeout:           config.Duration{Duration: 250 * time.Millisecond},
		}
	})

	aliceSSE, cancelAlice := openMemberSSE(t, env, "alice", "")
	defer cancelAlice()
	waitSSEEvent(t, aliceSSE, "connected", 3*time.Second)

	resp, raw := env.doJSON(t, "alice", http.MethodPost, "/api/v1/conversations", map[string]any{
		"title":        "Live Steer",
		"participants": []string{"bob"},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create conv: %d %s", resp.StatusCode, raw)
	}
	var conv store.Conversation
	if err := json.Unmarshal(raw, &conv); err != nil {
		t.Fatal(err)
	}

	// Start a SLOW turn via explicit @atty mention.
	resp, raw = env.doJSON(t, "alice", http.MethodPost, "/api/v1/conversations/"+conv.ID+"/messages", map[string]any{
		"body": "@atty SLOW check calendar",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("start slow turn: %d %s", resp.StatusCode, raw)
	}
	waitSSEEvent(t, aliceSSE, "answer_delta", 5*time.Second)

	// Message 1 during active turn scores 0.2 -> remains stored (sent_to_agent = false), does NOT steer.
	resp, _ = env.doJSON(t, "bob", http.MethodPost, "/api/v1/conversations/"+conv.ID+"/messages", map[string]any{
		"body": "Side comment for Alice",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("side comment status = %d", resp.StatusCode)
	}
	assertNoSSEEvent(t, aliceSSE, "message_completed", 150*time.Millisecond)

	// Message 2 during active turn scores 0.95 -> steers Atty with both unsent messages bundled!
	lock()
	curScore = 0.95
	unlock()
	resp, _ = env.doJSON(t, "bob", http.MethodPost, "/api/v1/conversations/"+conv.ID+"/messages", map[string]any{
		"body": "Check next week instead",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("steer message status = %d", resp.StatusCode)
	}

	completed := waitSSEEvent(t, aliceSSE, "message_completed", 5*time.Second)
	var envelope struct {
		Data store.Message `json:"data"`
	}
	if err := json.Unmarshal([]byte(completed.Data), &envelope); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(envelope.Data.BodyMarkdown, "Steered to:") {
		t.Fatalf("expected active turn to be steered, got:\n%s", envelope.Data.BodyMarkdown)
	}
	wantBundle := "[Bob]: Side comment for Alice\n[Bob]: Check next week instead"
	if !strings.Contains(envelope.Data.BodyMarkdown, wantBundle) {
		t.Fatalf("expected steered prompt to bundle %q, got:\n%s", wantBundle, envelope.Data.BodyMarkdown)
	}
}

func TestPresenceVisibilityAndDisconnectGraceWindow(t *testing.T) {
	env := newGroupTestEnv(t)
	env.hub.SetPresenceGrace(180 * time.Millisecond)

	resp, raw := env.doJSON(t, "alice", http.MethodPost, "/api/v1/conversations", map[string]any{
		"title":        "Presence Room",
		"participants": []string{"bob"},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create conv: %d %s", resp.StatusCode, raw)
	}
	var conv store.Conversation
	if err := json.Unmarshal(raw, &conv); err != nil {
		t.Fatal(err)
	}

	parseConnected := func(rec sseRecord) string {
		t.Helper()
		var p struct {
			StreamID string `json:"stream_id"`
		}
		if err := json.Unmarshal([]byte(rec.Data), &p); err != nil || p.StreamID == "" {
			t.Fatalf("invalid connected event %q: %v", rec.Data, err)
		}
		return p.StreamID
	}
	parsePresence := func(rec sseRecord) []string {
		t.Helper()
		var p struct {
			ConversationID string `json:"conversation_id"`
			Data           struct {
				Members []string `json:"members"`
			} `json:"data"`
		}
		if err := json.Unmarshal([]byte(rec.Data), &p); err != nil {
			t.Fatalf("invalid presence_changed event %q: %v", rec.Data, err)
		}
		return p.Data.Members
	}

	// Alice connects visibly with push_subscription_id.
	aliceSSE, cancelAlice := openMemberSSE(t, env, "alice", "conversation_id="+conv.ID+"&visible=1&push_subscription_id=sub-alice-laptop")
	defer cancelAlice()
	aliceStreamID := parseConnected(waitSSEEvent(t, aliceSSE, "connected", 3*time.Second))
	members := parsePresence(waitSSEEvent(t, aliceSSE, "presence_changed", 3*time.Second))
	if !slices.Equal(members, []string{"alice"}) {
		t.Fatalf("presence_changed after alice connect = %v, want [alice]", members)
	}

	if got := env.hub.PresentMembers(conv.ID); !slices.Equal(got, []string{"alice"}) {
		t.Fatalf("present after alice connect = %v, want [alice]", got)
	}
	if subs := env.hub.ActivePushSubscriptions("alice", conv.ID); !slices.Equal(subs, []string{"sub-alice-laptop"}) {
		t.Fatalf("alice active push subs = %v, want [sub-alice-laptop]", subs)
	}

	// Bob connects visibly.
	bobSSE, cancelBob := openMemberSSE(t, env, "bob", "conversation_id="+conv.ID+"&visible=1&push_subscription_id=sub-bob-phone")
	defer cancelBob()
	bobStreamID := parseConnected(waitSSEEvent(t, bobSSE, "connected", 3*time.Second))

	members = parsePresence(waitSSEEvent(t, aliceSSE, "presence_changed", 3*time.Second))
	if !slices.Equal(members, []string{"alice", "bob"}) {
		t.Fatalf("presence_changed after bob connect = %v, want [alice bob]", members)
	}

	// Bob hides his tab via POST /api/v1/presence without reconnecting SSE.
	resp, raw = env.doJSON(t, "bob", http.MethodPost, "/api/v1/presence", map[string]any{
		"stream_id":       bobStreamID,
		"conversation_id": conv.ID,
		"visible":         false,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("bob hide presence status = %d: %s", resp.StatusCode, raw)
	}
	members = parsePresence(waitSSEEvent(t, aliceSSE, "presence_changed", 3*time.Second))
	if !slices.Equal(members, []string{"alice"}) {
		t.Fatalf("presence_changed after bob hidden = %v, want [alice]", members)
	}
	if subs := env.hub.ActivePushSubscriptions("bob", conv.ID); len(subs) != 0 {
		t.Fatalf("bob active push subs while hidden = %v, want empty", subs)
	}

	// Bob returns visibly via POST /api/v1/presence.
	resp, raw = env.doJSON(t, "bob", http.MethodPost, "/api/v1/presence", map[string]any{
		"stream_id":       bobStreamID,
		"conversation_id": conv.ID,
		"visible":         true,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("bob visible presence status = %d: %s", resp.StatusCode, raw)
	}
	members = parsePresence(waitSSEEvent(t, aliceSSE, "presence_changed", 3*time.Second))
	if !slices.Equal(members, []string{"alice", "bob"}) {
		t.Fatalf("presence_changed after bob visible = %v, want [alice bob]", members)
	}

	// Security checks: Alice cannot update Bob's stream_id; non-participant Carol cannot claim presence on conv.
	resp, _ = env.doJSON(t, "alice", http.MethodPost, "/api/v1/presence", map[string]any{
		"stream_id":       bobStreamID,
		"conversation_id": conv.ID,
		"visible":         false,
	})
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("alice spoofing bob stream status = %d, want 404", resp.StatusCode)
	}
	carolSSE, cancelCarol := openMemberSSE(t, env, "carol", "")
	defer cancelCarol()
	carolStreamID := parseConnected(waitSSEEvent(t, carolSSE, "connected", 3*time.Second))
	resp, _ = env.doJSON(t, "carol", http.MethodPost, "/api/v1/presence", map[string]any{
		"stream_id":       carolStreamID,
		"conversation_id": conv.ID,
		"visible":         true,
	})
	if resp.StatusCode != http.StatusNotFound && resp.StatusCode != http.StatusForbidden {
		t.Fatalf("non-participant carol presence status = %d, want 404 or 403", resp.StatusCode)
	}
	_ = aliceStreamID

	// Disconnect grace window: Bob disconnects and reconnects before 180ms -> no presence_changed flicker.
	cancelBob()
	assertNoSSEEvent(t, aliceSSE, "presence_changed", 70*time.Millisecond)
	if got := env.hub.PresentMembers(conv.ID); !slices.Equal(got, []string{"alice", "bob"}) {
		t.Fatalf("present during grace window = %v, want [alice bob]", got)
	}

	bobSSE2, cancelBob2 := openMemberSSE(t, env, "bob", "conversation_id="+conv.ID+"&visible=1")
	defer cancelBob2()
	_ = parseConnected(waitSSEEvent(t, bobSSE2, "connected", 3*time.Second))
	// Even past the original 180ms mark, Bob stayed present because he reconnected in time.
	assertNoSSEEvent(t, aliceSSE, "presence_changed", 180*time.Millisecond)

	// Now Bob disconnects for real and stays gone past 180ms -> presence_changed removes Bob.
	cancelBob2()
	members = parsePresence(waitSSEEvent(t, aliceSSE, "presence_changed", 2*time.Second))
	if !slices.Equal(members, []string{"alice"}) {
		t.Fatalf("presence_changed after grace expiry = %v, want [alice]", members)
	}
}
