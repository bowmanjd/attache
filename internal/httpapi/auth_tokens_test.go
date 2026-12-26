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

type multiMemberEnv struct {
	server       *httptest.Server
	store        *store.Store
	hub          *events.Hub
	agent        *agent.Manager
	chat         *chat.Service
	auth         *auth.Service
	aliceSecret  string
	bobSecret    string
	bridgeSecret string
	haSecret     string
}

func newMultiMemberEnv(t *testing.T) *multiMemberEnv {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Default()
	cfg.StateDir = dir
	cfg.Models.DefaultShared = "medium"
	cfg.Models.Catalog = []config.ModelCatalogEntry{
		{Alias: "medium", DisplayName: "Medium", Provider: "local", ModelID: "medium", Kind: "shared"},
		{Alias: "fast", DisplayName: "Fast", Provider: "local", ModelID: "fast", Kind: "conversation"},
	}

	roster, err := config.NewStaticMemberRoster([]string{"alice", "bob"})
	if err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(cfg.DBPath())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	hub := events.NewHub(128)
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

	haSecret := "ha-voice-only-secret"
	authSvc, err := auth.New(context.Background(), auth.Options{
		Config:       cfg,
		Store:        st,
		Roster:       roster,
		HAVoiceToken: haSecret,
	})
	if err != nil {
		t.Fatalf("auth.New: %v", err)
	}

	_, aliceSecret, err := authSvc.CreateMemberToken(context.Background(), "alice", "alice-cli")
	if err != nil {
		t.Fatal(err)
	}
	_, bobSecret, err := authSvc.CreateMemberToken(context.Background(), "bob", "bob-cli")
	if err != nil {
		t.Fatal(err)
	}
	_, bridgeSecret, err := auth.CreateBridgeToken(context.Background(), st, "discord", "discord-bridge", time.Now())
	if err != nil {
		t.Fatal(err)
	}

	api := httpapi.New(httpapi.Options{
		Auth: authSvc,
		Chat: chatSvc,
		Hub:  hub,
	})
	mux := http.NewServeMux()
	authSvc.Register(mux)
	api.Register(mux)
	srv := httptest.NewServer(api.Wrap(mux))

	t.Cleanup(func() {
		srv.Close()
		_ = mgr.Shutdown(context.Background())
		_ = st.Close()
	})

	return &multiMemberEnv{
		server:       srv,
		store:        st,
		hub:          hub,
		agent:        mgr,
		chat:         chatSvc,
		auth:         authSvc,
		aliceSecret:  aliceSecret,
		bobSecret:    bobSecret,
		bridgeSecret: bridgeSecret,
		haSecret:     haSecret,
	}
}

func doAuthJSON(t *testing.T, method, url, bearer string, payload any) (int, string) {
	t.Helper()
	var bodyReader io.Reader
	if payload != nil {
		b, _ := json.Marshal(payload)
		bodyReader = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, url, bodyReader)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

func TestMemberAPITokensLifecycleAndScoping(t *testing.T) {
	env := newMultiMemberEnv(t)

	// 1. Unauthenticated /api/v1/me is 401.
	stCode, _ := doAuthJSON(t, http.MethodGet, env.server.URL+"/api/v1/me", "", nil)
	if stCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /api/v1/me = %d, want 401", stCode)
	}

	// 2. HA voice token is rejected on general API endpoints.
	stCode, _ = doAuthJSON(t, http.MethodGet, env.server.URL+"/api/v1/conversations", env.haSecret, nil)
	if stCode != http.StatusForbidden && stCode != http.StatusUnauthorized {
		t.Fatalf("HA voice token on /api/v1/conversations = %d, want 401/403", stCode)
	}

	// 3. Alice creates a new named member API token.
	stCode, body := doAuthJSON(t, http.MethodPost, env.server.URL+"/api/v1/tokens", env.aliceSecret, map[string]any{
		"name": "scripts",
	})
	if stCode != http.StatusCreated {
		t.Fatalf("POST /api/v1/tokens = %d, body=%s", stCode, body)
	}
	var created struct {
		Token  store.APIToken `json:"token"`
		Secret string         `json:"secret"`
	}
	if err := json.Unmarshal([]byte(body), &created); err != nil {
		t.Fatalf("decode token response: %v", err)
	}
	if created.Token.ID == "" || created.Token.Name != "scripts" || created.Secret == "" {
		t.Fatalf("unexpected token creation response: %+v", created)
	}

	// Verify DB stores ONLY hash, never plaintext secret.
	var storedHash string
	if err := env.store.DB().QueryRow(`SELECT token_hash FROM api_tokens WHERE id = ?`, created.Token.ID).Scan(&storedHash); err != nil {
		t.Fatal(err)
	}
	if storedHash == created.Secret || storedHash != auth.HashSecret(created.Secret) {
		t.Fatalf("token_hash in SQLite is not SHA-256 hash of secret")
	}

	// 4. GET /api/v1/tokens returns metadata without secrets, hashes, other members' tokens, or bridge tokens.
	stCode, listBody := doAuthJSON(t, http.MethodGet, env.server.URL+"/api/v1/tokens", env.aliceSecret, nil)
	if stCode != http.StatusOK {
		t.Fatalf("GET /api/v1/tokens = %d, body=%s", stCode, listBody)
	}
	if strings.Contains(listBody, created.Secret) || strings.Contains(listBody, storedHash) || strings.Contains(listBody, "discord") || strings.Contains(listBody, "bob-cli") {
		t.Fatalf("GET /api/v1/tokens leaked secret, hash, bridge token, or bob token: %s", listBody)
	}

	// 5. New token authenticates as alice.
	stCode, meBody := doAuthJSON(t, http.MethodGet, env.server.URL+"/api/v1/me", created.Secret, nil)
	if stCode != http.StatusOK || !strings.Contains(meBody, `"alice"`) {
		t.Fatalf("GET /api/v1/me with new token = %d %s", stCode, meBody)
	}

	// 6. Bob cannot revoke Alice's token.
	stCode, _ = doAuthJSON(t, http.MethodDelete, env.server.URL+"/api/v1/tokens/"+created.Token.ID, env.bobSecret, nil)
	if stCode != http.StatusNotFound {
		t.Fatalf("bob revoking alice token = %d, want 404", stCode)
	}

	// 7. Alice revokes her token -> 204, and subsequent requests with that secret fail with 401.
	stCode, _ = doAuthJSON(t, http.MethodDelete, env.server.URL+"/api/v1/tokens/"+created.Token.ID, env.aliceSecret, nil)
	if stCode != http.StatusNoContent {
		t.Fatalf("DELETE /api/v1/tokens/{id} = %d, want 204", stCode)
	}
	stCode, _ = doAuthJSON(t, http.MethodGet, env.server.URL+"/api/v1/me", created.Secret, nil)
	if stCode != http.StatusUnauthorized {
		t.Fatalf("revoked token status = %d, want 401", stCode)
	}
}

func TestParticipantScopingAcrossAllEndpointsAndSSE(t *testing.T) {
	env := newMultiMemberEnv(t)

	// Alice creates a private Conversation with a unique searchable word.
	stCode, body := doAuthJSON(t, http.MethodPost, env.server.URL+"/api/v1/conversations", env.aliceSecret, map[string]any{
		"title": "Alice Secret Garden",
	})
	if stCode != http.StatusCreated {
		t.Fatalf("create conv = %d %s", stCode, body)
	}
	var aliceConv store.Conversation
	_ = json.Unmarshal([]byte(body), &aliceConv)

	// Open Bob's SSE stream before Alice posts a message.
	bobCtx, bobCancel := context.WithCancel(context.Background())
	defer bobCancel()
	bobReq, _ := http.NewRequestWithContext(bobCtx, http.MethodGet, env.server.URL+"/api/v1/events", nil)
	bobReq.Header.Set("Authorization", "Bearer "+env.bobSecret)
	bobResp, err := http.DefaultClient.Do(bobReq)
	if err != nil {
		t.Fatal(err)
	}
	defer bobResp.Body.Close()
	bobReader := bufio.NewReader(bobResp.Body)
	_ = readSSEFrame(t, bobReader) // connected

	// Alice sends a message in her private Conversation.
	stCode, _ = doAuthJSON(t, http.MethodPost, env.server.URL+"/api/v1/conversations/"+aliceConv.ID+"/messages", env.aliceSecret, map[string]any{
		"body": "secret-kumquat-recipe",
	})
	if stCode != http.StatusCreated {
		t.Fatalf("alice send message = %d", stCode)
	}

	// Bob's list and search must NOT include Alice's Conversation.
	for _, q := range []string{"", "?q=kumquat", "?q=Garden", "?archived=all"} {
		stCode, listBody := doAuthJSON(t, http.MethodGet, env.server.URL+"/api/v1/conversations"+q, env.bobSecret, nil)
		if stCode != http.StatusOK {
			t.Fatalf("bob list %s = %d", q, stCode)
		}
		if strings.Contains(listBody, aliceConv.ID) {
			t.Fatalf("bob saw alice's private conversation in %s: %s", q, listBody)
		}
	}

	// Bob's direct read/write/patch/delete/abort/compact/SSE-filter on Alice's Conversation must all return 404.
	checks := []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodGet, "/api/v1/conversations/" + aliceConv.ID, nil},
		{http.MethodPatch, "/api/v1/conversations/" + aliceConv.ID, map[string]any{"title": "hacked"}},
		{http.MethodDelete, "/api/v1/conversations/" + aliceConv.ID, nil},
		{http.MethodGet, "/api/v1/conversations/" + aliceConv.ID + "/messages", nil},
		{http.MethodPost, "/api/v1/conversations/" + aliceConv.ID + "/messages", map[string]any{"body": "hi"}},
		{http.MethodPost, "/api/v1/conversations/" + aliceConv.ID + "/abort", map[string]any{}},
		{http.MethodPost, "/api/v1/conversations/" + aliceConv.ID + "/compact", map[string]any{}},
		{http.MethodGet, "/api/v1/events?conversation_id=" + aliceConv.ID, nil},
	}
	for _, c := range checks {
		code, respBody := doAuthJSON(t, c.method, env.server.URL+c.path, env.bobSecret, c.body)
		if code != http.StatusNotFound {
			t.Fatalf("bob %s %s = %d (%s), want 404", c.method, c.path, code, respBody)
		}
	}

	// Bob creates his own Conversation; the next SSE event Bob receives must be for Bob's Conversation, never Alice's.
	stCode, bobConvBody := doAuthJSON(t, http.MethodPost, env.server.URL+"/api/v1/conversations", env.bobSecret, map[string]any{
		"title": "Bob Space",
	})
	if stCode != http.StatusCreated {
		t.Fatalf("bob create conv = %d", stCode)
	}
	var bobConv store.Conversation
	_ = json.Unmarshal([]byte(bobConvBody), &bobConv)

	ev := readSSEFrame(t, bobReader)
	if strings.Contains(ev.Data, aliceConv.ID) || !strings.Contains(ev.Data, bobConv.ID) {
		t.Fatalf("bob SSE stream leaked alice event or missed bob event: %+v", ev)
	}
}

func TestBridgeTokensChannelLinksOutsideSenderDedupAndFinalSSE(t *testing.T) {
	env := newMultiMemberEnv(t)

	// Map discord user "u-alice" -> alice; leave "u-outsider" unmapped.
	if err := env.store.UpsertExternalAccount(context.Background(), "discord", "u-alice", "alice"); err != nil {
		t.Fatal(err)
	}

	// 1. Bridge token cannot access /api/v1/tokens.
	stCode, _ := doAuthJSON(t, http.MethodGet, env.server.URL+"/api/v1/tokens", env.bridgeSecret, nil)
	if stCode != http.StatusForbidden {
		t.Fatalf("bridge GET /api/v1/tokens = %d, want 403", stCode)
	}

	// 2. Alice creates a private Conversation (not linked to discord).
	_, privateBody := doAuthJSON(t, http.MethodPost, env.server.URL+"/api/v1/conversations", env.aliceSecret, map[string]any{
		"title": "Alice Unlinked Private",
	})
	var privateConv store.Conversation
	_ = json.Unmarshal([]byte(privateBody), &privateConv)

	// 3. Bridge creates a Conversation linked to discord channel "chan-family".
	stCode, linkedBody := doAuthJSON(t, http.MethodPost, env.server.URL+"/api/v1/conversations", env.bridgeSecret, map[string]any{
		"title":               "Discord Family",
		"external_channel_id": "chan-family",
	})
	if stCode != http.StatusCreated {
		t.Fatalf("bridge create linked conv = %d %s", stCode, linkedBody)
	}
	var linkedConv store.Conversation
	_ = json.Unmarshal([]byte(linkedBody), &linkedConv)

	// Duplicate channel link returns 409 with existing conversation_id.
	stCode, dupLinkBody := doAuthJSON(t, http.MethodPost, env.server.URL+"/api/v1/conversations", env.bridgeSecret, map[string]any{
		"title":               "Duplicate Channel",
		"external_channel_id": "chan-family",
	})
	if stCode != http.StatusConflict || !strings.Contains(dupLinkBody, linkedConv.ID) {
		t.Fatalf("duplicate channel link = %d %s, want 409 with %s", stCode, dupLinkBody, linkedConv.ID)
	}

	// Bridge cannot see or read Alice's unlinked Conversation.
	stCode, listBody := doAuthJSON(t, http.MethodGet, env.server.URL+"/api/v1/conversations", env.bridgeSecret, nil)
	if stCode != http.StatusOK || strings.Contains(listBody, privateConv.ID) || !strings.Contains(listBody, linkedConv.ID) {
		t.Fatalf("bridge list conversations = %d %s", stCode, listBody)
	}
	stCode, _ = doAuthJSON(t, http.MethodGet, env.server.URL+"/api/v1/conversations/"+privateConv.ID, env.bridgeSecret, nil)
	if stCode != http.StatusNotFound {
		t.Fatalf("bridge GET unlinked conv = %d, want 404", stCode)
	}
	stCode, _ = doAuthJSON(t, http.MethodGet, env.server.URL+"/api/v1/events?mode=final&conversation_id="+privateConv.ID, env.bridgeSecret, nil)
	if stCode != http.StatusNotFound {
		t.Fatalf("bridge SSE on unlinked conv = %d, want 404", stCode)
	}

	// 4. Open bridge SSE stream with ?mode=final.
	sseCtx, sseCancel := context.WithCancel(context.Background())
	defer sseCancel()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, env.server.URL+"/api/v1/events?mode=final", nil)
	sseReq.Header.Set("Authorization", "Bearer "+env.bridgeSecret)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatal(err)
	}
	defer sseResp.Body.Close()
	bridgeReader := bufio.NewReader(sseResp.Body)
	_ = readSSEFrame(t, bridgeReader) // connected

	// Alice posts to her unlinked private Conversation -> bridge SSE must NOT see it.
	_, _ = doAuthJSON(t, http.MethodPost, env.server.URL+"/api/v1/conversations/"+privateConv.ID+"/messages", env.aliceSecret, map[string]any{
		"body": "private message",
	})

	// 5. Bridge posts a message from unmapped Outside Sender with source_message_id.
	stCode, outBody := doAuthJSON(t, http.MethodPost, env.server.URL+"/api/v1/conversations/"+linkedConv.ID+"/messages", env.bridgeSecret, map[string]any{
		"body":              "Hi from an outside friend",
		"external_user_id":  "u-outsider",
		"display_name":      "Charlie Guest",
		"source_message_id": "dmsg-101",
	})
	if stCode != http.StatusCreated {
		t.Fatalf("bridge outside message = %d %s", stCode, outBody)
	}
	var outRes struct {
		Action  string        `json:"action"`
		Message store.Message `json:"message"`
	}
	_ = json.Unmarshal([]byte(outBody), &outRes)
	if outRes.Message.SenderKind != "outside" || outRes.Message.SenderID != nil || outRes.Message.SenderDisplayName != "Charlie Guest" {
		t.Fatalf("unexpected outside sender message: %+v", outRes.Message)
	}

	// Bridge SSE must deliver message_created and message_completed for linkedConv, NEVER answer_delta and NEVER privateConv!
	var sawCompleted bool
	for !sawCompleted {
		ev := readSSEFrame(t, bridgeReader)
		if strings.Contains(ev.Data, privateConv.ID) {
			t.Fatalf("bridge SSE leaked unlinked conversation event: %+v", ev)
		}
		if ev.Event == events.TypeAnswerDelta {
			t.Fatalf("bridge ?mode=final SSE must never emit answer_delta: %+v", ev)
		}
		if ev.Event == events.TypeMessageCompleted && strings.Contains(ev.Data, linkedConv.ID) {
			sawCompleted = true
		}
	}

	// 6. Duplicate (source_platform, source_message_id) deduplicates idempotently without re-triggering Atty.
	stCode, dupBody := doAuthJSON(t, http.MethodPost, env.server.URL+"/api/v1/conversations/"+linkedConv.ID+"/messages", env.bridgeSecret, map[string]any{
		"body":              "Hi from an outside friend",
		"external_user_id":  "u-outsider",
		"display_name":      "Charlie Guest",
		"source_message_id": "dmsg-101",
	})
	if stCode != http.StatusOK {
		t.Fatalf("duplicate source_message_id status = %d %s, want 200", stCode, dupBody)
	}
	var dupRes struct {
		Action       string        `json:"action"`
		Deduplicated bool          `json:"deduplicated"`
		Message      store.Message `json:"message"`
	}
	_ = json.Unmarshal([]byte(dupBody), &dupRes)
	if !dupRes.Deduplicated || dupRes.Message.ID != outRes.Message.ID {
		t.Fatalf("expected deduplicated original message %d, got %+v", outRes.Message.ID, dupRes)
	}

	// 7. Mapped external_user_id ("u-alice") records sender_kind="member", sender_id="alice".
	stCode, mappedBody := doAuthJSON(t, http.MethodPost, env.server.URL+"/api/v1/conversations/"+linkedConv.ID+"/messages", env.bridgeSecret, map[string]any{
		"body":              "Alice via Discord",
		"external_user_id":  "u-alice",
		"display_name":      "Alice D",
		"source_message_id": "dmsg-102",
		"trigger":           "never",
	})
	if stCode != http.StatusCreated {
		t.Fatalf("bridge mapped member message = %d %s", stCode, mappedBody)
	}
	var mappedRes struct {
		Message store.Message `json:"message"`
	}
	_ = json.Unmarshal([]byte(mappedBody), &mappedRes)
	if mappedRes.Message.SenderKind != "member" || mappedRes.Message.SenderID == nil || *mappedRes.Message.SenderID != "alice" {
		t.Fatalf("expected mapped member alice, got %+v", mappedRes.Message)
	}

	// Verify total messages in linkedConv = 3 (outsider + Atty reply + alice), NOT duplicated.
	stCode, msgsBody := doAuthJSON(t, http.MethodGet, env.server.URL+"/api/v1/conversations/"+linkedConv.ID+"/messages", env.bridgeSecret, nil)
	if stCode != http.StatusOK {
		t.Fatalf("GET linked messages = %d", stCode)
	}
	var msgs struct {
		Messages []store.Message `json:"messages"`
	}
	_ = json.Unmarshal([]byte(msgsBody), &msgs)
	if len(msgs.Messages) != 3 {
		t.Fatalf("expected 3 messages (outsider, Atty, alice), got %d: %+v", len(msgs.Messages), msgs.Messages)
	}
}
