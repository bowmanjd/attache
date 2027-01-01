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
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bowmanjd/attache/extensions"
	"github.com/bowmanjd/attache/internal/agent"
	"github.com/bowmanjd/attache/internal/agent/fakepi"
	"github.com/bowmanjd/attache/internal/auth"
	"github.com/bowmanjd/attache/internal/chat"
	"github.com/bowmanjd/attache/internal/config"
	"github.com/bowmanjd/attache/internal/events"
	"github.com/bowmanjd/attache/internal/history"
	"github.com/bowmanjd/attache/internal/httpapi"
	"github.com/bowmanjd/attache/internal/models"
	"github.com/bowmanjd/attache/internal/notify"
	"github.com/bowmanjd/attache/internal/prompts"
	"github.com/bowmanjd/attache/internal/push"
	"github.com/bowmanjd/attache/internal/research"
	"github.com/bowmanjd/attache/internal/store"
	"github.com/bowmanjd/attache/internal/voice"
)

type recordedServiceCall struct {
	Path    string
	Payload map[string]any
}

type liveVoiceTestEnv struct {
	server        *httptest.Server
	store         *store.Store
	hub           *events.Hub
	agent         *agent.Manager
	chat          *chat.Service
	push          *push.Service
	notify        *notify.Service
	research      *research.Service
	researchOpts  research.Options
	voice         *voice.Service
	proxy         *mockSmartProxy
	proxySrv      *httptest.Server
	haSrv         *httptest.Server
	piLogPath     string
	transcriptDir string
	aliceSecret   string
	bobSecret     string
	bridgeSecret  string
	haSecret      string

	cfg          *config.Config
	satState     string
	haMu         sync.Mutex
	serviceCalls []recordedServiceCall
	announceCh   chan recordedAnnouncement
}

func newLiveVoiceTestEnv(t *testing.T, spillTimeout time.Duration) *liveVoiceTestEnv {
	t.Helper()

	env := &liveVoiceTestEnv{
		proxy:      newMockSmartProxy(),
		announceCh: make(chan recordedAnnouncement, 32),
		haSecret:   "ha-live-voice-secret",
	}
	env.proxy.target = "medium"
	env.proxy.candidates = map[string]string{
		"medium":         "loaded",
		"smart-pi-think": "unloaded",
	}
	env.proxySrv = httptest.NewServer(env.proxy.handler())

	env.haSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/states/") {
			_ = json.NewEncoder(w).Encode(map[string]string{"state": env.satState})
			return
		}
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)

		env.haMu.Lock()
		env.serviceCalls = append(env.serviceCalls, recordedServiceCall{
			Path:    r.URL.Path,
			Payload: payload,
		})
		env.haMu.Unlock()

		if r.URL.Path == "/api/services/assist_satellite/announce" {
			ent, _ := payload["entity_id"].(string)
			msg, _ := payload["message"].(string)
			pre, _ := payload["preannounce"].(bool)
			env.announceCh <- recordedAnnouncement{
				EntityID:    ent,
				Message:     msg,
				Preannounce: pre,
				Query:       r.URL.RawQuery,
				ReceivedAt:  time.Now(),
			}
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`[]`))
	}))

	dir := t.TempDir()
	env.piLogPath = filepath.Join(dir, "pi.log")
	env.transcriptDir = filepath.Join(dir, "transcripts")

	voiceExtPath, err := extensions.MaterializeVoice(filepath.Join(dir, "runtime", "extensions"))
	if err != nil {
		t.Fatalf("MaterializeVoice: %v", err)
	}

	cfg := config.Default()
	cfg.StateDir = dir
	cfg.HomeAssistant.URL = env.haSrv.URL
	cfg.Voice.DefaultSatelliteID = "assist_satellite.kitchen_default"
	cfg.Voice.AttachePipelineName = "Attaché Pipeline"
	cfg.Voice.EndListeningScript = "script.end_listening"
	if spillTimeout > 0 {
		cfg.Voice.LiveSpillTimeout = config.Duration{Duration: spillTimeout}
	}
	cfg.Transcripts = config.TranscriptsConfig{
		MemberDirTemplate: filepath.Join(env.transcriptDir, "{member}"),
		HouseholdDir:      filepath.Join(env.transcriptDir, "shared"),
	}
	cfg.Models = config.ModelsConfig{
		SmartProxyURL: env.proxySrv.URL,
		DefaultShared: "medium",
		Catalog: []config.ModelCatalogEntry{
			{
				Alias:       "medium",
				DisplayName: "Medium",
				Provider:    "local",
				ModelID:     "smart",
				Preset:      "medium",
				Kind:        "shared",
				ThinkingMap: map[string]string{"low": "low", "medium": "medium", "high": "high", "off": "off"},
			},
		},
	}

	cfg.ExternalURL = "https://attache.example"
	rosterPath := filepath.Join(dir, "members.json")
	if err := os.WriteFile(rosterPath, []byte(`{"members": [
		{"name": "alice", "oidc_username": "alice", "home_assistant_notify": "notify.mobile_app_alice_phone"},
		{"name": "bob", "oidc_username": "bob"}
	]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	roster, err := config.LoadMemberRosterFile(rosterPath)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	hub := events.NewHub(512)
	chatSvc := chat.NewService(cfg, st, nil, hub)
	chatSvc.SetRoster(roster)
	pushSvc, err := push.New(context.Background(), push.Options{Store: st, Hub: hub})
	if err != nil {
		t.Fatal(err)
	}
	chatSvc.SetPushService(pushSvc)
	chatSvc.SetModelsManager(models.NewManager(cfg.Models, models.Options{
		Hub:                 hub,
		PollInterval:        15 * time.Millisecond,
		VoiceBusyCooldown:   30 * time.Second,
		ActiveConversations: func() bool { return false },
	}))

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	authSvc, err := auth.New(context.Background(), auth.Options{
		Config:       cfg,
		Store:        st,
		Roster:       roster,
		HAVoiceToken: env.haSecret,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, env.aliceSecret, err = authSvc.CreateMemberToken(context.Background(), "alice", "alice-cli")
	if err != nil {
		t.Fatal(err)
	}
	_, env.bobSecret, err = authSvc.CreateMemberToken(context.Background(), "bob", "bob-cli")
	if err != nil {
		t.Fatal(err)
	}
	_, env.bridgeSecret, err = auth.CreateBridgeToken(context.Background(), st, "discord", "discord-bridge", time.Now())
	if err != nil {
		t.Fatal(err)
	}

	// Start httptest server first so InternalURL points to its loopback listener.
	var handler http.Handler
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r)
	}))

	// Socket paths have a short length limit, which t.TempDir can exceed.
	socketsDir, err := os.MkdirTemp("", "sock")
	if err != nil {
		t.Fatal(err)
	}
	mgr := agent.NewManager(agent.ManagerConfig{
		SocketsDir:     socketsDir,
		Binary:         exe,
		SessionsDir:    cfg.SessionsDir(),
		VoiceExtension: voiceExtPath,
		InternalURL:    srv.URL,
		IdleTimeout:    5 * time.Minute,
		ShutdownGrace:  2 * time.Second,
		ExtraEnv: []string{
			fakepi.EnvHelperMode + "=1",
			"FAKE_PI_LOG=" + env.piLogPath,
		},
		OnEvent: chatSvc.HandleAgentEvent,
	})
	chatSvc.SetAgentManager(mgr)
	chatSvc.ModelsManager().SetActiveConversationsFunc(mgr.HasActiveTurns)
	chatSvc.ModelsManager().SetActiveConversationsExcludingFunc(mgr.HasActiveTurnsExcluding)

	voiceSvc := voice.NewService(voice.ServiceOptions{
		Config: cfg,
		Store:  st,
		Chat:   chatSvc,
		Hub:    hub,
	})

	env.notify = notify.New(notify.Options{
		Config: cfg, Roster: roster, Store: st, Chat: chatSvc, Push: pushSvc, HomeAssistant: voiceSvc.Announcer(),
	})
	env.researchOpts = research.Options{
		Choice:        env.notify,
		Config:        cfg,
		Roster:        roster,
		Store:         st,
		Chat:          chatSvc,
		Push:          pushSvc,
		HomeAssistant: voiceSvc.Announcer(),
		SettleDelay:   50 * time.Millisecond,
	}
	env.research = research.New(env.researchOpts)

	api := httpapi.New(httpapi.Options{
		Auth:           authSvc,
		Chat:           chatSvc,
		Hub:            hub,
		Voice:          voiceSvc,
		Research:       env.research,
		History:        history.New(st),
		AgentCallbacks: mgr,
	})
	mgr.SetCommandHandler(api.ServeAgentCommand)
	mux := http.NewServeMux()
	authSvc.Register(mux)
	api.Register(mux)
	handler = api.Wrap(mux)

	env.server = srv
	env.cfg = cfg
	env.store = st
	env.hub = hub
	env.agent = mgr
	env.chat = chatSvc
	env.voice = voiceSvc
	env.push = pushSvc

	t.Cleanup(func() {
		srv.Close()
		env.research.Close()
		voiceSvc.Close()
		chatSvc.Close()
		_ = mgr.Shutdown(context.Background())
		_ = os.RemoveAll(socketsDir)
		hub.Close()
		_ = st.Close()
		env.proxySrv.Close()
		env.haSrv.Close()
	})

	return env
}

func (e *liveVoiceTestEnv) postChatCompletions(ctx context.Context, bearer string, headers map[string]string, payload any) (*http.Response, error) {
	b, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.server.URL+"/v1/chat/completions", bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return http.DefaultClient.Do(req)
}

func readOpenAISSE(t *testing.T, resp *http.Response) (chunks []string, sawDone bool, finishReason string) {
	t.Helper()
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("expected Content-Type text/event-stream, got %q (status %d, body %q)", ct, resp.StatusCode, string(body))
	}
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		data := strings.TrimPrefix(line, "data: ")
		if data == "[DONE]" {
			sawDone = true
			continue
		}
		var chunk struct {
			Object  string `json:"object"`
			Model   string `json:"model"`
			Choices []struct {
				Delta struct {
					Role    string `json:"role"`
					Content string `json:"content"`
				} `json:"delta"`
				FinishReason *string `json:"finish_reason"`
			} `json:"choices"`
		}
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			t.Fatalf("invalid SSE JSON chunk %q: %v", data, err)
		}
		if chunk.Object != "chat.completion.chunk" {
			t.Errorf("chunk.object = %q, want chat.completion.chunk", chunk.Object)
		}
		if len(chunk.Choices) > 0 {
			if chunk.Choices[0].Delta.Content != "" {
				chunks = append(chunks, chunk.Choices[0].Delta.Content)
			}
			if chunk.Choices[0].FinishReason != nil && *chunk.Choices[0].FinishReason != "" {
				finishReason = *chunk.Choices[0].FinishReason
			}
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("read SSE stream: %v", err)
	}
	return chunks, sawDone, finishReason
}

func TestOpenAIModelsEndpointAndVoiceAuthIsolation(t *testing.T) {
	env := newLiveVoiceTestEnv(t, 5*time.Second)

	// Reject missing, wrong, member, and bridge tokens on /v1/models and /v1/chat/completions.
	for _, tok := range []string{"", "wrong", env.aliceSecret, env.bridgeSecret} {
		req, _ := http.NewRequest(http.MethodGet, env.server.URL+"/v1/models", nil)
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("GET /v1/models with token %q: got %d, want 401", tok, resp.StatusCode)
		}

		resp2, err := env.postChatCompletions(context.Background(), tok, nil, map[string]any{
			"model":    "attache",
			"stream":   true,
			"messages": []map[string]any{{"role": "user", "content": "hi"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		_ = resp2.Body.Close()
		if resp2.StatusCode != http.StatusUnauthorized {
			t.Fatalf("POST /v1/chat/completions with token %q: got %d, want 401", tok, resp2.StatusCode)
		}
	}

	// Valid HA voice token returns single virtual model "attache".
	req, _ := http.NewRequest(http.MethodGet, env.server.URL+"/v1/models", nil)
	req.Header.Set("Authorization", "Bearer "+env.haSecret)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/models: got %d, want 200", resp.StatusCode)
	}
	var payload struct {
		Object string `json:"object"`
		Data   []struct {
			ID     string `json:"id"`
			Object string `json:"object"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	if payload.Object != "list" || len(payload.Data) != 1 || payload.Data[0].ID != "attache" {
		t.Fatalf("unexpected /v1/models payload: %+v", payload)
	}
}

func TestLiveChatCompletionsStreamingMetadataHistoryDiscardAndMarkdownPreservation(t *testing.T) {
	env := newLiveVoiceTestEnv(t, 5*time.Second)

	resp, err := env.postChatCompletions(context.Background(), env.haSecret, map[string]string{
		"X-HA-Conversation-Id": "ha-conv-stream-1",
	}, map[string]any{
		"model":          "attache",
		"stream":         true,
		"stream_options": map[string]any{"include_usage": true},
		"messages": []map[string]any{
			{"role": "system", "content": "Ignored placeholder system prompt"},
			{"role": "user", "content": "OLD_HISTORY_TURN_MUST_BE_DISCARDED"},
			{"role": "assistant", "content": "Old House Voice Agent answer"},
			{
				"role":    "system",
				"content": "# Contextual information to assist with the following user request\nsatellite_id=assist_satellite.kitchen_dot\nhome_slot_entity=select.kitchen_dot_assistant\nhome_slot_state=Attaché Pipeline\narea=Kitchen",
			},
			{"role": "user", "content": "Show MARKDOWN example please"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		t.Fatalf("POST /v1/chat/completions: got %d (%s)", resp.StatusCode, string(body))
	}

	chunks, sawDone, finishReason := readOpenAISSE(t, resp)
	if !sawDone || finishReason != "stop" {
		t.Fatalf("SSE completion incomplete: sawDone=%v finishReason=%q chunks=%v", sawDone, finishReason, chunks)
	}
	spoken := strings.Join(chunks, "")
	if strings.Contains(spoken, "```") || strings.Contains(spoken, "<script>") {
		t.Fatalf("spoken SSE contained raw Markdown/HTML: %q", spoken)
	}
	if !strings.Contains(spoken, "First paragraph.") || !strings.Contains(spoken, "Trailing paragraph.") {
		t.Fatalf("unexpected spoken SSE text: %q", spoken)
	}

	// Verify voice_bindings row, owner=household, origin=voice_live, thinking_level=off,
	// unaltered Markdown in SQLite, and discarded HA history.
	binding, err := env.store.GetVoiceBinding(context.Background(), "ha-conv-stream-1")
	if err != nil {
		t.Fatalf("GetVoiceBinding: %v", err)
	}
	if binding.SatelliteID == nil || *binding.SatelliteID != "assist_satellite.kitchen_dot" {
		t.Fatalf("unexpected binding satellite_id: %+v", binding)
	}
	conv, err := env.store.GetConversation(context.Background(), binding.ConversationID)
	if err != nil {
		t.Fatal(err)
	}
	if conv.Owner != "household" || conv.Origin != "voice_live" || conv.ThinkingLevel != "off" {
		t.Fatalf("unexpected conv metadata: owner=%q origin=%q thinking=%q", conv.Owner, conv.Origin, conv.ThinkingLevel)
	}

	msgs, err := env.store.ListAllMessages(context.Background(), conv.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 {
		t.Fatalf("expected 2 messages (user + agent), got %d: %+v", len(msgs), msgs)
	}
	if msgs[0].BodyMarkdown != "Show MARKDOWN example please" {
		t.Fatalf("user message = %q, want newest user message only", msgs[0].BodyMarkdown)
	}
	if strings.Contains(msgs[0].BodyMarkdown, "OLD_HISTORY") || strings.Contains(msgs[0].BodyMarkdown, "satellite_id=") {
		t.Fatalf("user message leaked HA history or metadata: %q", msgs[0].BodyMarkdown)
	}
	if !strings.Contains(msgs[1].BodyMarkdown, "```go") {
		t.Fatalf("expected unaltered Markdown persisted in SQLite, got %q", msgs[1].BodyMarkdown)
	}

	// Verify derived transcript also holds unaltered Markdown.
	matches, _ := filepath.Glob(filepath.Join(env.transcriptDir, "shared", "*_"+conv.ID+".md"))
	if len(matches) != 1 {
		t.Fatalf("expected 1 transcript file in shared/, got %v", matches)
	}
	trRaw, err := os.ReadFile(matches[0])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(trRaw), "```go") {
		t.Fatalf("expected unaltered Markdown in transcript, got:\n%s", string(trRaw))
	}

	// Verify pi launch args included --thinking off, attache-voice.ts, and generic default voice prompt.
	logRaw, err := os.ReadFile(env.piLogPath)
	if err != nil {
		t.Fatal(err)
	}
	logText := string(logRaw)
	if !strings.Contains(logText, "--thinking off") {
		t.Errorf("expected --thinking off in pi launch log:\n%s", logText)
	}
	if !strings.Contains(logText, "attache-voice.ts") {
		t.Errorf("expected attache-voice.ts in pi launch log:\n%s", logText)
	}
	if !strings.Contains(logText, "--append-system-prompt") {
		t.Errorf("expected --append-system-prompt in pi launch log:\n%s", logText)
	}

	// Verify Shared Model busy check respects the 30-second live spoken activity window.
	if !env.chat.ModelsManager().IsBusy(context.Background()) {
		t.Fatalf("expected ModelsManager.IsBusy()=true within 30s of live spoken reply")
	}

	// Non-streaming fallback (stream: false) with metadata.session_id fallback.
	resp2, err := env.postChatCompletions(context.Background(), env.haSecret, nil, map[string]any{
		"model":    "attache",
		"stream":   false,
		"metadata": map[string]any{"session_id": "ha-conv-nonstream-1"},
		"messages": []map[string]any{
			{"role": "user", "content": "Show MARKDOWN nonstream"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp2.Body)
		t.Fatalf("non-streaming POST /v1/chat/completions: got %d (%s)", resp2.StatusCode, string(body))
	}
	var nonStream struct {
		Object  string `json:"object"`
		Model   string `json:"model"`
		Choices []struct {
			Message struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.NewDecoder(resp2.Body).Decode(&nonStream); err != nil {
		t.Fatal(err)
	}
	if nonStream.Object != "chat.completion" || len(nonStream.Choices) != 1 || nonStream.Choices[0].FinishReason != "stop" {
		t.Fatalf("unexpected non-streaming response: %+v", nonStream)
	}
	if strings.Contains(nonStream.Choices[0].Message.Content, "```") || !strings.Contains(nonStream.Choices[0].Message.Content, "First paragraph.") {
		t.Fatalf("unexpected non-streaming spoken content: %q", nonStream.Choices[0].Message.Content)
	}
}

func TestLiveChatCompletionsRetryDeduplicationInFlightAndCompleted(t *testing.T) {
	env := newLiveVoiceTestEnv(t, 5*time.Second)

	payload := map[string]any{
		"model":  "attache",
		"stream": true,
		"messages": []map[string]any{
			{
				"role":    "system",
				"content": "satellite_id=assist_satellite.kitchen_dot\nhome_slot_entity=select.kitchen_dot_assistant\nhome_slot_state=preferred",
			},
			{"role": "user", "content": "LIVE_SLOW deduplicate me"},
		},
	}

	// Start original request (takes ~350ms).
	var wg sync.WaitGroup
	var origSpoken string
	var origErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		resp, err := env.postChatCompletions(context.Background(), env.haSecret, map[string]string{
			"X-HA-Conversation-Id": "ha-conv-retry-1",
		}, payload)
		if err != nil {
			origErr = err
			return
		}
		chunks, sawDone, _ := readOpenAISSE(t, resp)
		if !sawDone {
			t.Errorf("original stream missing [DONE]")
		}
		origSpoken = strings.Join(chunks, "")
	}()

	// Wait briefly until the turn is in-flight, then send an x-stainless-retry-count: 1 retry.
	time.Sleep(60 * time.Millisecond)
	retryResp, err := env.postChatCompletions(context.Background(), env.haSecret, map[string]string{
		"X-HA-Conversation-Id":    "ha-conv-retry-1",
		"x-stainless-retry-count": "1",
	}, payload)
	if err != nil {
		t.Fatal(err)
	}
	retryChunks, retryDone, _ := readOpenAISSE(t, retryResp)
	if !retryDone {
		t.Fatal("in-flight retry stream missing [DONE]")
	}
	retrySpoken := strings.Join(retryChunks, "")

	wg.Wait()
	if origErr != nil {
		t.Fatalf("original request failed: %v", origErr)
	}
	if !strings.Contains(origSpoken, "Finished checking everything for you.") || !strings.Contains(retrySpoken, "Finished checking everything for you.") {
		t.Fatalf("expected both original (%q) and retry (%q) to receive final spoken reply", origSpoken, retrySpoken)
	}

	// Now send a post-completion retry with x-stainless-retry-count: 2 -> replays without re-prompting pi.
	retry2Resp, err := env.postChatCompletions(context.Background(), env.haSecret, map[string]string{
		"X-HA-Conversation-Id":    "ha-conv-retry-1",
		"x-stainless-retry-count": "2",
	}, payload)
	if err != nil {
		t.Fatal(err)
	}
	retry2Chunks, retry2Done, _ := readOpenAISSE(t, retry2Resp)
	if !retry2Done {
		t.Fatal("post-completion retry missing [DONE]")
	}
	if !strings.Contains(strings.Join(retry2Chunks, ""), "Finished checking everything for you.") {
		t.Fatalf("unexpected post-completion retry replay: %q", strings.Join(retry2Chunks, ""))
	}

	// Confirm pi was prompted ONLY ONCE (1 user message + 1 assistant message in SQLite).
	binding, err := env.store.GetVoiceBinding(context.Background(), "ha-conv-retry-1")
	if err != nil {
		t.Fatal(err)
	}
	msgs, err := env.store.ListAllMessages(context.Background(), binding.ConversationID)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 {
		t.Fatalf("expected exactly 2 messages (1 user + 1 agent) despite 2 retries, got %d: %+v", len(msgs), msgs)
	}
}

func TestLiveChatCompletionsDroppedClientContinuesAndAnnounces(t *testing.T) {
	env := newLiveVoiceTestEnv(t, 5*time.Second)

	reqCtx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(80 * time.Millisecond)
		cancel()
	}()

	resp, err := env.postChatCompletions(reqCtx, env.haSecret, map[string]string{
		"X-HA-Conversation-Id": "ha-conv-drop-1",
	}, map[string]any{
		"model":  "attache",
		"stream": true,
		"messages": []map[string]any{
			{"role": "system", "content": "satellite_id=assist_satellite.kitchen_drop"},
			{"role": "user", "content": "LIVE_SLOW keep going after drop"},
		},
	})
	if err == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}

	// pi must continue running uninterrupted and announce the finished answer on the satellite.
	select {
	case ann := <-env.announceCh:
		if ann.EntityID != "assist_satellite.kitchen_drop" {
			t.Fatalf("announcement satellite = %q, want assist_satellite.kitchen_drop", ann.EntityID)
		}
		if !strings.Contains(ann.Message, "Finished checking everything for you.") {
			t.Fatalf("unexpected dropped-client announcement: %q", ann.Message)
		}
		if strings.Contains(ann.Message, "**") {
			t.Fatalf("announcement leaked Markdown: %q", ann.Message)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for announcement after dropped HTTP client")
	}

	// Persisted reply in SQLite keeps unaltered Markdown ("**everything**").
	binding, err := env.store.GetVoiceBinding(context.Background(), "ha-conv-drop-1")
	if err != nil {
		t.Fatal(err)
	}
	msgs, err := env.store.ListAllMessages(context.Background(), binding.ConversationID)
	if err != nil {
		t.Fatal(err)
	}
	var foundRaw bool
	for _, m := range msgs {
		if m.SenderKind == "agent" && strings.Contains(m.BodyMarkdown, "**everything**") {
			foundRaw = true
		}
	}
	if !foundRaw {
		t.Fatalf("expected unaltered Markdown persisted in SQLite after dropped client, got %+v", msgs)
	}
}

func TestLiveChatCompletionsMidWorkFollowUpSteersRunningTurn(t *testing.T) {
	env := newLiveVoiceTestEnv(t, 5*time.Second)

	// Start a SLOW turn (3s wait unless steered) and drop/cancel the first HTTP request or keep it open.
	firstDone := make(chan string, 1)
	go func() {
		resp, err := env.postChatCompletions(context.Background(), env.haSecret, map[string]string{
			"X-HA-Conversation-Id": "ha-conv-steer-1",
		}, map[string]any{
			"model":  "attache",
			"stream": true,
			"messages": []map[string]any{
				{"role": "user", "content": "SLOW initial long work"},
			},
		})
		if err != nil {
			firstDone <- "err:" + err.Error()
			return
		}
		chunks, _, _ := readOpenAISSE(t, resp)
		firstDone <- strings.Join(chunks, "")
	}()

	// Wait until the agent is actively streaming.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := env.store.GetVoiceBinding(context.Background(), "ha-conv-steer-1"); err == nil && env.agent.IsStreaming(b.ConversationID) {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Speak a follow-up sentence on the same ha_conversation_id while Atty is working -> steers!
	steerResp, err := env.postChatCompletions(context.Background(), env.haSecret, map[string]string{
		"X-HA-Conversation-Id": "ha-conv-steer-1",
	}, map[string]any{
		"model":  "attache",
		"stream": true,
		"messages": []map[string]any{
			{"role": "user", "content": "also check the price"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	steerChunks, sawDone, _ := readOpenAISSE(t, steerResp)
	if !sawDone {
		t.Fatal("steered stream missing [DONE]")
	}
	steeredText := strings.Join(steerChunks, "")
	if !strings.Contains(steeredText, "Steered to: also check the price") {
		t.Fatalf("expected steered reply, got %q", steeredText)
	}
	<-firstDone
}

func TestLiveChatCompletionsSpillClosesCleanlyAndAnnouncesFinalAnswer(t *testing.T) {
	// Configure a short spill timeout (~120ms) while LIVE_SLOW takes ~350ms.
	env := newLiveVoiceTestEnv(t, 120*time.Millisecond)

	resp, err := env.postChatCompletions(context.Background(), env.haSecret, map[string]string{
		"X-HA-Conversation-Id": "ha-conv-spill-1",
	}, map[string]any{
		"model":  "attache",
		"stream": true,
		"messages": []map[string]any{
			{"role": "system", "content": "satellite_id=assist_satellite.kitchen_spill"},
			{"role": "user", "content": "LIVE_SLOW take longer than spill"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	chunks, sawDone, finishReason := readOpenAISSE(t, resp)
	if !sawDone || finishReason != "stop" {
		t.Fatalf("spilled SSE did not close cleanly: sawDone=%v finishReason=%q chunks=%v", sawDone, finishReason, chunks)
	}
	spoken := strings.Join(chunks, "")
	if !strings.Contains(spoken, voice.LiveSpillMessage) {
		t.Fatalf("expected spill message %q in SSE stream, got %q", voice.LiveSpillMessage, spoken)
	}

	// Background turn completes and announces the final spoken reply via per-satellite FIFO queue.
	select {
	case ann := <-env.announceCh:
		if ann.EntityID != "assist_satellite.kitchen_spill" {
			t.Fatalf("announcement satellite = %q, want assist_satellite.kitchen_spill", ann.EntityID)
		}
		if !strings.Contains(ann.Message, "Finished checking everything for you.") {
			t.Fatalf("unexpected post-spill announcement: %q", ann.Message)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for post-spill announcement")
	}
}

func TestLiveVoiceReturnToHomeHomeSlotAndAttacheSlot(t *testing.T) {
	env := newLiveVoiceTestEnv(t, 5*time.Second)

	// 1. Entered via Home Slot (home_slot_state == "Attaché Pipeline"): calls HA select/select_option.
	resp1, err := env.postChatCompletions(context.Background(), env.haSecret, map[string]string{
		"X-HA-Conversation-Id": "ha-conv-home-slot",
	}, map[string]any{
		"model":  "attache",
		"stream": true,
		"messages": []map[string]any{
			{
				"role":    "system",
				"content": "satellite_id=assist_satellite.kitchen_dot\nhome_slot_entity=select.kitchen_dot_assistant\nhome_slot_state=Attaché Pipeline\narea=Kitchen",
			},
			{"role": "user", "content": "CALL_RETURN_TO_HOME"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	chunks1, sawDone1, _ := readOpenAISSE(t, resp1)
	if !sawDone1 {
		t.Fatal("Home Slot return_to_home SSE missing [DONE]")
	}
	if !strings.Contains(strings.Join(chunks1, ""), "Switched back to the house voice agent") {
		t.Fatalf("unexpected Home Slot return_to_home text: %q", strings.Join(chunks1, ""))
	}

	env.haMu.Lock()
	var sawSelectCall bool
	for _, call := range env.serviceCalls {
		if call.Path == "/api/services/select/select_option" &&
			call.Payload["entity_id"] == "select.kitchen_dot_assistant" &&
			call.Payload["option"] == "preferred" {
			sawSelectCall = true
		}
	}
	callsBeforeAttacheSlot := len(env.serviceCalls)
	env.haMu.Unlock()
	if !sawSelectCall {
		t.Fatalf("expected HA POST /api/services/select/select_option for Home Slot return_to_home")
	}

	// 2. Entered via Attaché Slot (home_slot_state == "preferred"): no HA call, reports no-op.
	resp2, err := env.postChatCompletions(context.Background(), env.haSecret, map[string]string{
		"X-HA-Conversation-Id": "ha-conv-attache-slot",
	}, map[string]any{
		"model":  "attache",
		"stream": true,
		"messages": []map[string]any{
			{
				"role":    "system",
				"content": "satellite_id=assist_satellite.kitchen_dot\nhome_slot_entity=select.kitchen_dot_assistant\nhome_slot_state=preferred\narea=Kitchen",
			},
			{"role": "user", "content": "CALL_RETURN_TO_HOME"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	chunks2, sawDone2, _ := readOpenAISSE(t, resp2)
	if !sawDone2 {
		t.Fatal("Attaché Slot return_to_home SSE missing [DONE]")
	}
	if !strings.Contains(strings.Join(chunks2, ""), "Attaché slot, so there is nothing to switch") {
		t.Fatalf("unexpected Attaché Slot return_to_home text: %q", strings.Join(chunks2, ""))
	}

	env.haMu.Lock()
	callsAfterAttacheSlot := len(env.serviceCalls)
	env.haMu.Unlock()
	if callsAfterAttacheSlot != callsBeforeAttacheSlot {
		t.Fatalf("Attaché Slot return_to_home must not call Home Assistant, saw %d extra calls", callsAfterAttacheSlot-callsBeforeAttacheSlot)
	}
}

func TestLiveVoiceIdentifySpeakerStubDeletionStreamTransferAndUnknown(t *testing.T) {
	env := newLiveVoiceTestEnv(t, 5*time.Second)

	haConvID := "ha-conv-identify-stub"

	// Turn 1: household asks personal request -> Atty replies "Who is this?" (remains is_stub = true).
	resp1, err := env.postChatCompletions(context.Background(), env.haSecret, map[string]string{
		"X-HA-Conversation-Id": haConvID,
	}, map[string]any{
		"model":  "attache",
		"stream": true,
		"messages": []map[string]any{
			{"role": "system", "content": "satellite_id=assist_satellite.kitchen_dot\nhome_slot_entity=select.kitchen_dot_assistant\nhome_slot_state=Attaché Pipeline"},
			{"role": "user", "content": "ASK_WHO_IS_THIS check my calendar"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	chunks1, _, _ := readOpenAISSE(t, resp1)
	if strings.TrimSpace(strings.Join(chunks1, "")) != "Who is this?" {
		t.Fatalf("turn 1 spoken = %q, want Who is this?", strings.Join(chunks1, ""))
	}

	stubBinding, err := env.store.GetVoiceBinding(context.Background(), haConvID)
	if err != nil {
		t.Fatal(err)
	}
	if !stubBinding.IsStub {
		t.Fatalf("expected is_stub=true after unanswered 'Who is this?' prompt, got %+v", stubBinding)
	}
	stubConvID := stubBinding.ConversationID
	stubConv, err := env.store.GetConversation(context.Background(), stubConvID)
	if err != nil {
		t.Fatal(err)
	}
	stubSessionFile := ""
	if stubConv.AgentFilePath != nil {
		stubSessionFile = *stubConv.AgentFilePath
	}

	// Turn 2a: unrecognized name ("charlie") leaves ownership unchanged and lists known Members.
	respUnknown, err := env.postChatCompletions(context.Background(), env.haSecret, map[string]string{
		"X-HA-Conversation-Id": haConvID,
	}, map[string]any{
		"model":  "attache",
		"stream": true,
		"messages": []map[string]any{
			{"role": "user", "content": `CALL_IDENTIFY_SPEAKER:{"member":"charlie","pending_request":"REPORT_MEMBER check my calendar"}`},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	unknownChunks, sawDoneU, _ := readOpenAISSE(t, respUnknown)
	if !sawDoneU {
		t.Fatal("unknown speaker stream missing [DONE]")
	}
	unknownText := strings.Join(unknownChunks, "")
	if !strings.Contains(unknownText, "Unknown member 'charlie'") || !strings.Contains(unknownText, "alice") || !strings.Contains(unknownText, "bob") {
		t.Fatalf("unexpected unknown member response: %q", unknownText)
	}

	// Reset stub flag back to true (Turn 2a had a second household assistant turn) and test clean stub deletion on a fresh ha_conversation_id.
	haStub2 := "ha-conv-identify-stub-2"
	respS1, err := env.postChatCompletions(context.Background(), env.haSecret, map[string]string{
		"X-HA-Conversation-Id": haStub2,
	}, map[string]any{
		"model":  "attache",
		"stream": true,
		"messages": []map[string]any{
			{"role": "system", "content": "satellite_id=assist_satellite.kitchen_dot\nhome_slot_entity=select.kitchen_dot_assistant\nhome_slot_state=Attaché Pipeline"},
			{"role": "user", "content": "ASK_WHO_IS_THIS check my reminders"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _, _ = readOpenAISSE(t, respS1)
	bStub2, err := env.store.GetVoiceBinding(context.Background(), haStub2)
	if err != nil || !bStub2.IsStub {
		t.Fatalf("expected is_stub=true on haStub2, got %+v err=%v", bStub2, err)
	}
	oldStubID := bStub2.ConversationID
	oldStubConv, _ := env.store.GetConversation(context.Background(), oldStubID)
	oldStubTranscripts, _ := filepath.Glob(filepath.Join(env.transcriptDir, "shared", "*_"+oldStubID+".md"))
	if len(oldStubTranscripts) != 1 {
		t.Fatalf("expected 1 stub transcript before identify_speaker, got %v", oldStubTranscripts)
	}

	// Turn 2: speaker answers "Alice" -> identify_speaker creates fresh Alice Conversation,
	// rebinds voice_bindings (is_stub=false), transfers the active SSE stream seamlessly
	// onto Alice's pi reply, aborts old turn, and hard-deletes the old household stub!
	respS2, err := env.postChatCompletions(context.Background(), env.haSecret, map[string]string{
		"X-HA-Conversation-Id": haStub2,
	}, map[string]any{
		"model":  "attache",
		"stream": true,
		"messages": []map[string]any{
			{"role": "user", "content": `CALL_IDENTIFY_SPEAKER:{"member":"Alice","pending_request":"REPORT_MEMBER check my reminders"}`},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	transferChunks, sawDoneT, _ := readOpenAISSE(t, respS2)
	if !sawDoneT {
		t.Fatal("transferred stream missing [DONE]")
	}
	transferredText := strings.Join(transferChunks, "")
	for _, want := range []string{"Member alice heard:", "identified as alice", "REPORT_MEMBER check my reminders"} {
		if !strings.Contains(transferredText, want) {
			t.Fatalf("transferred reply = %q, want it to contain %q", transferredText, want)
		}
	}

	// Verify voice_bindings rebound to Alice's new Conversation with is_stub = false.
	rebound, err := env.store.GetVoiceBinding(context.Background(), haStub2)
	if err != nil {
		t.Fatal(err)
	}
	if rebound.ConversationID == oldStubID || rebound.IsStub {
		t.Fatalf("expected rebound non-stub binding, got %+v", rebound)
	}
	aliceConv, err := env.store.GetConversation(context.Background(), rebound.ConversationID)
	if err != nil {
		t.Fatal(err)
	}
	if aliceConv.Owner != "alice" || aliceConv.Origin != "voice_live" || aliceConv.ThinkingLevel != "off" {
		t.Fatalf("unexpected rebound alice conversation: %+v", aliceConv)
	}

	// Verify old household stub Conversation was hard-deleted (SQLite, session file, transcript).
	if _, err := env.store.GetConversation(context.Background(), oldStubID); err == nil {
		t.Fatalf("expected old stub Conversation %s to be hard-deleted from SQLite", oldStubID)
	}
	if oldStubConv.AgentFilePath != nil && *oldStubConv.AgentFilePath != "" {
		if _, err := os.Stat(*oldStubConv.AgentFilePath); !os.IsNotExist(err) {
			t.Fatalf("expected old stub session file %s to be deleted", *oldStubConv.AgentFilePath)
		}
	}
	if _, err := os.Stat(oldStubTranscripts[0]); !os.IsNotExist(err) {
		t.Fatalf("expected old stub transcript %s to be deleted", oldStubTranscripts[0])
	}
	_ = stubSessionFile

	// Same-owner identify_speaker("alice") acknowledges without creating a new Conversation.
	respSame, err := env.postChatCompletions(context.Background(), env.haSecret, map[string]string{
		"X-HA-Conversation-Id": haStub2,
	}, map[string]any{
		"model":  "attache",
		"stream": true,
		"messages": []map[string]any{
			{"role": "user", "content": `CALL_IDENTIFY_SPEAKER:{"member":"alice"}`},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	sameChunks, _, _ := readOpenAISSE(t, respSame)
	if !strings.Contains(strings.Join(sameChunks, ""), "already belongs to alice") {
		t.Fatalf("expected same-owner acknowledgement, got %q", strings.Join(sameChunks, ""))
	}
	afterSame, _ := env.store.GetVoiceBinding(context.Background(), haStub2)
	if afterSame.ConversationID != aliceConv.ID {
		t.Fatalf("same-owner identify_speaker must not rebind Conversation: got %s, want %s", afterSame.ConversationID, aliceConv.ID)
	}
}

func TestLiveVoiceIdentifySpeakerPreservesNonStubHouseholdAndPreviousMember(t *testing.T) {
	env := newLiveVoiceTestEnv(t, 5*time.Second)
	haConvID := "ha-conv-nonstub-handoff"

	// Turn 1: real general household question -> is_stub becomes false!
	resp1, err := env.postChatCompletions(context.Background(), env.haSecret, map[string]string{
		"X-HA-Conversation-Id": haConvID,
	}, map[string]any{
		"model":  "attache",
		"stream": true,
		"messages": []map[string]any{
			{"role": "user", "content": "What is the weather in Denver today?"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _, _ = readOpenAISSE(t, resp1)

	b1, err := env.store.GetVoiceBinding(context.Background(), haConvID)
	if err != nil {
		t.Fatal(err)
	}
	if b1.IsStub {
		t.Fatalf("expected is_stub=false after real household turn, got %+v", b1)
	}
	houseConvID := b1.ConversationID

	// Turn 2: Bob identifies himself with context -> fresh Bob Conversation, household Conversation preserved!
	resp2, err := env.postChatCompletions(context.Background(), env.haSecret, map[string]string{
		"X-HA-Conversation-Id": haConvID,
	}, map[string]any{
		"model":  "attache",
		"stream": true,
		"messages": []map[string]any{
			{"role": "user", "content": `CALL_IDENTIFY_SPEAKER:{"member":"bob","pending_request":"REPORT_MEMBER pack my jacket","context":"We just checked Denver weather."}`},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	chunks2, sawDone2, _ := readOpenAISSE(t, resp2)
	if !sawDone2 {
		t.Fatal("bob handoff missing [DONE]")
	}
	text2 := strings.Join(chunks2, "")
	if !strings.Contains(text2, "Member bob heard:") || !strings.Contains(text2, "Denver weather") {
		t.Fatalf("expected bob's reply with context handoff, got %q", text2)
	}

	b2, err := env.store.GetVoiceBinding(context.Background(), haConvID)
	if err != nil {
		t.Fatal(err)
	}
	if b2.ConversationID == houseConvID {
		t.Fatal("expected rebinding to fresh Bob Conversation")
	}
	// Earlier household Conversation MUST remain untouched in SQLite.
	if _, err := env.store.GetConversation(context.Background(), houseConvID); err != nil {
		t.Fatalf("non-stub household Conversation must be preserved, got err=%v", err)
	}
}

func TestFirstWebMessageInVoiceConversationAppendsChannelChangeNoticeOnce(t *testing.T) {
	env := newLiveVoiceTestEnv(t, 5*time.Second)

	// Start a voice_live Conversation owned by alice (via X-Attache-Speaker).
	resp, err := env.postChatCompletions(context.Background(), env.haSecret, map[string]string{
		"X-HA-Conversation-Id": "ha-conv-web-notice-1",
		"X-Attache-Speaker":    "alice",
	}, map[string]any{
		"model":  "attache",
		"stream": true,
		"messages": []map[string]any{
			{"role": "user", "content": "Voice turn one"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	voiceChunks, _, _ := readOpenAISSE(t, resp)
	if strings.Contains(strings.Join(voiceChunks, ""), prompts.New("").Render("voice-to-web-notice", nil)) {
		t.Fatalf("voice turn must NOT include web channel-change notice: %q", strings.Join(voiceChunks, ""))
	}

	binding, err := env.store.GetVoiceBinding(context.Background(), "ha-conv-web-notice-1")
	if err != nil {
		t.Fatal(err)
	}
	convID := binding.ConversationID

	// Subscribe to events to inspect Atty's echoed prompt on web message 1 and web message 2.
	sub := env.hub.Subscribe(context.Background(), "alice", events.SubscribeOptions{
		ConversationID: convID,
		Mode:           "final",
	})
	defer sub.Close()

	// Send FIRST typed web/API message in this voice_live Conversation.
	code, raw := doAuthJSON(t, http.MethodPost, env.server.URL+"/api/v1/conversations/"+convID+"/messages", env.aliceSecret, map[string]any{
		"body": "Please show the full breakdown in a Markdown table.",
	})
	if code != http.StatusCreated {
		t.Fatalf("first web message: got %d (%s)", code, raw)
	}

	var firstReply store.Message
	deadline := time.After(5 * time.Second)
	for firstReply.ID == 0 {
		select {
		case evt := <-sub.Events:
			if evt.Type == events.TypeMessageCompleted {
				if msg, ok := evt.Data.(store.Message); ok {
					firstReply = msg
				}
			}
		case <-deadline:
			t.Fatal("timed out waiting for first web reply")
		}
	}
	if !strings.Contains(firstReply.BodyMarkdown, prompts.New("").Render("voice-to-web-notice", nil)) {
		t.Fatalf("expected first typed web message prompt to include channel-change notice %q, got reply %q", prompts.New("").Render("voice-to-web-notice", nil), firstReply.BodyMarkdown)
	}

	// Verify the persisted user message in SQLite does NOT contain the internal notice.
	msgs, err := env.store.ListAllMessages(context.Background(), convID)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range msgs {
		if m.SenderKind == "member" && strings.Contains(m.BodyMarkdown, prompts.New("").Render("voice-to-web-notice", nil)) {
			t.Fatalf("persisted user message should stay clean without internal notice: %q", m.BodyMarkdown)
		}
	}

	// Send SECOND typed web/API message -> must NOT include the channel-change notice again!
	code, raw = doAuthJSON(t, http.MethodPost, env.server.URL+"/api/v1/conversations/"+convID+"/messages", env.aliceSecret, map[string]any{
		"body": "Second typed follow-up question.",
	})
	if code != http.StatusCreated {
		t.Fatalf("second web message: got %d (%s)", code, raw)
	}

	var secondReply store.Message
	deadline2 := time.After(5 * time.Second)
	for secondReply.ID == 0 {
		select {
		case evt := <-sub.Events:
			if evt.Type == events.TypeMessageCompleted {
				if msg, ok := evt.Data.(store.Message); ok {
					secondReply = msg
				}
			}
		case <-deadline2:
			t.Fatal("timed out waiting for second web reply")
		}
	}
	if strings.Contains(secondReply.BodyMarkdown, prompts.New("").Render("voice-to-web-notice", nil)) {
		t.Fatalf("second typed web message must NOT repeat channel-change notice, got reply %q", secondReply.BodyMarkdown)
	}

	// Verify the same one-time channel-change notice also applies to voice_delegation Conversations.
	delegResp, err := env.voice.Ask(context.Background(), "alice", voice.AskRequest{
		Task:        "Background pantry check",
		SatelliteID: "assist_satellite.kitchen_default",
	})
	if err != nil {
		t.Fatalf("voice.Ask: %v", err)
	}
	select {
	case <-env.announceCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for delegation announcement")
	}

	subDeleg := env.hub.Subscribe(context.Background(), "alice", events.SubscribeOptions{
		ConversationID: delegResp.ConversationID,
		Mode:           "final",
	})
	defer subDeleg.Close()

	code, raw = doAuthJSON(t, http.MethodPost, env.server.URL+"/api/v1/conversations/"+delegResp.ConversationID+"/messages", env.aliceSecret, map[string]any{
		"body": "Show the full delegated details.",
	})
	if code != http.StatusCreated {
		t.Fatalf("first web message in voice_delegation: got %d (%s)", code, raw)
	}
	var delegReply store.Message
	deadline3 := time.After(5 * time.Second)
	for delegReply.ID == 0 {
		select {
		case evt := <-subDeleg.Events:
			if evt.Type == events.TypeMessageCompleted {
				if msg, ok := evt.Data.(store.Message); ok {
					delegReply = msg
				}
			}
		case <-deadline3:
			t.Fatal("timed out waiting for voice_delegation web reply")
		}
	}
	if !strings.Contains(delegReply.BodyMarkdown, prompts.New("").Render("voice-to-web-notice", nil)) {
		t.Fatalf("expected voice_delegation first web message to include channel-change notice, got %q", delegReply.BodyMarkdown)
	}
}
