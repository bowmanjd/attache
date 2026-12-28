package httpapi_test

import (
	"bytes"
	"context"
	"encoding/base64"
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

	"github.com/bowmanjd/attache/internal/agent"
	"github.com/bowmanjd/attache/internal/agent/fakepi"
	"github.com/bowmanjd/attache/internal/auth"
	"github.com/bowmanjd/attache/internal/chat"
	"github.com/bowmanjd/attache/internal/config"
	"github.com/bowmanjd/attache/internal/events"
	"github.com/bowmanjd/attache/internal/httpapi"
	"github.com/bowmanjd/attache/internal/models"
	"github.com/bowmanjd/attache/internal/store"
	"github.com/bowmanjd/attache/internal/voice"
)

type recordedAnnouncement struct {
	EntityID    string
	Message     string
	Preannounce bool
	Query       string
	ProxyToken  string
	ReceivedAt  time.Time
}

type voiceTestEnv struct {
	server       *httptest.Server
	store        *store.Store
	hub          *events.Hub
	agent        *agent.Manager
	chat         *chat.Service
	voice        *voice.Service
	proxy        *mockSmartProxy
	proxySrv     *httptest.Server
	haProxySrv   *httptest.Server
	tokenFile    string
	aliceSecret  string
	bobSecret    string
	bridgeSecret string
	haSecret     string

	annMu          sync.Mutex
	announcements  []recordedAnnouncement
	announceCh     chan recordedAnnouncement
	rejectFirst401 bool
	saw401         bool

	switchMu        sync.Mutex
	switchTimes     []time.Time
	failNextSwitch  bool
	failTargetModel string
}

func newVoiceTestEnv(t *testing.T, swapDelay time.Duration) *voiceTestEnv {
	t.Helper()

	env := &voiceTestEnv{
		proxy:      newMockSmartProxy(),
		announceCh: make(chan recordedAnnouncement, 32),
		haSecret:   "ha-voice-test-secret",
	}
	env.proxy.target = "medium"
	env.proxy.candidates = map[string]string{
		"medium":         "loaded",
		"smart-pi":       "unloaded",
		"smart-pi-think": "unloaded",
	}

	// Wrap mockSmartProxy to record switch timestamps and optionally fail a switch.
	baseProxyHandler := env.proxy.handler()
	env.proxySrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/smart-proxy/switch" {
			raw, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(raw))
			var req struct {
				Model string `json:"model"`
			}
			_ = json.Unmarshal(raw, &req)

			env.switchMu.Lock()
			env.switchTimes = append(env.switchTimes, time.Now())
			shouldFail := env.failNextSwitch || (env.failTargetModel != "" && req.Model == env.failTargetModel)
			if env.failNextSwitch {
				env.failNextSwitch = false
			}
			env.switchMu.Unlock()

			if shouldFail {
				http.Error(w, "upstream model load error", http.StatusInternalServerError)
				return
			}
		}
		baseProxyHandler.ServeHTTP(w, r)
	}))

	dir := t.TempDir()
	env.tokenFile = filepath.Join(dir, "attache-gateway.token")
	if err := os.WriteFile(env.tokenFile, []byte("gw-token-v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Mock oblivigate + Home Assistant announce endpoint.
	env.haProxySrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok := parseBasicProxyPassword(r.Header.Get("Proxy-Authorization"))
		env.annMu.Lock()
		reject := env.rejectFirst401 && !env.saw401 && tok == "gw-token-v1"
		if reject {
			env.saw401 = true
		}
		env.annMu.Unlock()

		if reject {
			_ = os.WriteFile(env.tokenFile, []byte("gw-token-v2\n"), 0o600)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		if r.Method != http.MethodPost || r.URL.Path != "/api/services/assist_satellite/announce" {
			http.Error(w, "unexpected HA path "+r.URL.Path, http.StatusNotFound)
			return
		}
		var payload struct {
			EntityID    string `json:"entity_id"`
			Message     string `json:"message"`
			Preannounce bool   `json:"preannounce"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		rec := recordedAnnouncement{
			EntityID:    payload.EntityID,
			Message:     payload.Message,
			Preannounce: payload.Preannounce,
			Query:       r.URL.RawQuery,
			ProxyToken:  tok,
			ReceivedAt:  time.Now(),
		}
		env.annMu.Lock()
		env.announcements = append(env.announcements, rec)
		env.annMu.Unlock()
		env.announceCh <- rec

		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`[]`))
	}))

	cfg := config.Default()
	cfg.StateDir = dir
	cfg.HomeAssistant.URL = "http://ha.example.test"
	cfg.Voice.DefaultSatelliteID = "assist_satellite.kitchen"
	cfg.Voice.ProxyURL = env.haProxySrv.URL
	cfg.Voice.ProxyTokenFile = env.tokenFile
	cfg.Voice.ModelSwapDelay = config.Duration{Duration: swapDelay}
	cfg.Models = config.ModelsConfig{
		SmartProxyURL: env.proxySrv.URL,
		DefaultShared: "medium",
		Catalog: []config.ModelCatalogEntry{
			{
				Alias:       "medium",
				DisplayName: "Medium",
				Synonyms:    []string{"default"},
				Provider:    "local",
				ModelID:     "smart",
				Preset:      "medium",
				Kind:        "shared",
				ThinkingMap: map[string]string{"low": "low", "medium": "medium", "high": "high", "off": "off"},
			},
			{
				Alias:       "smart-pi-think",
				DisplayName: "Smart",
				Synonyms:    []string{"deep", "big"},
				Provider:    "local",
				ModelID:     "smart",
				Preset:      "smart-pi-think",
				Kind:        "shared",
				ThinkingMap: map[string]string{"medium": "medium", "high": "high", "off": "off"},
			},
			{
				Alias:       "fast",
				DisplayName: "Fast",
				Provider:    "local",
				ModelID:     "fast",
				Kind:        "conversation",
			},
		},
	}

	roster, err := config.NewStaticMemberRoster([]string{"alice", "bob"})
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
	chatSvc.SetModelsManager(models.NewManager(cfg.Models, models.Options{
		Hub:          hub,
		PollInterval: 15 * time.Millisecond,
	}))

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

	voiceSvc := voice.NewService(voice.ServiceOptions{
		Config: cfg,
		Store:  st,
		Chat:   chatSvc,
		Hub:    hub,
	})

	api := httpapi.New(httpapi.Options{
		Auth:           authSvc,
		Chat:           chatSvc,
		Hub:            hub,
		Voice:          voiceSvc,
		AgentCallbacks: mgr,
	})
	mux := http.NewServeMux()
	authSvc.Register(mux)
	api.Register(mux)
	srv := httptest.NewServer(api.Wrap(mux))

	env.server = srv
	env.store = st
	env.hub = hub
	env.agent = mgr
	env.chat = chatSvc
	env.voice = voiceSvc

	t.Cleanup(func() {
		srv.Close()
		voiceSvc.Close()
		chatSvc.Close()
		_ = mgr.Shutdown(context.Background())
		hub.Close()
		_ = st.Close()
		env.proxySrv.Close()
		env.haProxySrv.Close()
	})

	return env
}

func (e *voiceTestEnv) doVoice(t *testing.T, method, path, bearer, speaker string, payload any) (int, string) {
	t.Helper()
	var bodyReader io.Reader
	if payload != nil {
		b, _ := json.Marshal(payload)
		bodyReader = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, e.server.URL+path, bodyReader)
	if err != nil {
		t.Fatal(err)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if speaker != "" {
		req.Header.Set("X-Attache-Speaker", speaker)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

func (e *voiceTestEnv) waitAnnouncement(t *testing.T, timeout time.Duration) recordedAnnouncement {
	t.Helper()
	select {
	case ann := <-e.announceCh:
		return ann
	case <-time.After(timeout):
		t.Fatalf("timed out after %v waiting for announcement", timeout)
		return recordedAnnouncement{}
	}
}

func parseBasicProxyPassword(header string) string {
	raw, ok := strings.CutPrefix(header, "Basic ")
	if !ok {
		return ""
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	_, pass, _ := strings.Cut(string(decoded), ":")
	return pass
}

func TestVoiceTokenIsolation(t *testing.T) {
	env := newVoiceTestEnv(t, 20*time.Millisecond)

	voiceEndpoints := []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodPost, "/api/v1/voice/ask", map[string]any{"task": "hello"}},
		{http.MethodGet, "/api/v1/voice/tasks", nil},
		{http.MethodGet, "/api/v1/voice/tasks/nonexistent", nil},
		{http.MethodPost, "/api/v1/voice/model", map[string]any{"model": "medium"}},
		{http.MethodGet, "/api/v1/voice/status", nil},
	}

	badCreds := []struct {
		name   string
		bearer string
	}{
		{"missing", ""},
		{"wrong", "wrong-token"},
		{"member_token", env.aliceSecret},
		{"bridge_token", env.bridgeSecret},
	}

	for _, ep := range voiceEndpoints {
		for _, cred := range badCreds {
			code, body := env.doVoice(t, ep.method, ep.path, cred.bearer, "alice", ep.body)
			if code != http.StatusUnauthorized {
				t.Fatalf("%s %s with %s token: got %d (%s), want 401", ep.method, ep.path, cred.name, code, body)
			}
		}
	}

	// HA voice token works on voice endpoints, but remains forbidden on general API routes.
	if code, body := env.doVoice(t, http.MethodGet, "/api/v1/voice/status", env.haSecret, "", nil); code != http.StatusOK {
		t.Fatalf("HA token on /api/v1/voice/status: got %d (%s), want 200", code, body)
	}
	if code, body := env.doVoice(t, http.MethodGet, "/api/v1/conversations", env.haSecret, "alice", nil); code != http.StatusForbidden {
		t.Fatalf("HA token on /api/v1/conversations: got %d (%s), want 403", code, body)
	}
	if code, body := env.doVoice(t, http.MethodGet, "/api/v1/models", env.haSecret, "alice", nil); code != http.StatusForbidden {
		t.Fatalf("HA token on /api/v1/models: got %d (%s), want 403", code, body)
	}
}

func TestVoiceAskDelegationAnnouncementAndMarkdownPreservation(t *testing.T) {
	env := newVoiceTestEnv(t, 20*time.Millisecond)
	env.rejectFirst401 = true

	// Send MARKDOWN task with unrecognized speaker ("guest" -> defaults to "household").
	code, raw := env.doVoice(t, http.MethodPost, "/api/v1/voice/ask", env.haSecret, "guest", map[string]any{
		"task":         "Show MARKDOWN example",
		"satellite_id": "assist_satellite.kitchen",
	})
	if code != http.StatusOK {
		t.Fatalf("POST /api/v1/voice/ask: got %d (%s)", code, raw)
	}
	var askResp struct {
		TaskID         string `json:"task_id"`
		ConversationID string `json:"conversation_id"`
		Status         string `json:"status"`
	}
	if err := json.Unmarshal([]byte(raw), &askResp); err != nil {
		t.Fatal(err)
	}
	if askResp.TaskID == "" || askResp.ConversationID == "" || askResp.Status != "running" {
		t.Fatalf("unexpected ask response: %+v", askResp)
	}

	// Wait for the completion announcement (which also exercises 401 oblivigate token reload).
	ann := env.waitAnnouncement(t, 5*time.Second)
	if ann.EntityID != "assist_satellite.kitchen" {
		t.Fatalf("unexpected satellite: %q", ann.EntityID)
	}
	if ann.ProxyToken != "gw-token-v2" {
		t.Fatalf("expected rotated proxy token gw-token-v2 after 401 retry, got %q", ann.ProxyToken)
	}
	if strings.Contains(ann.Query, "return_response") {
		t.Fatalf("unexpected return_response in query: %q", ann.Query)
	}
	if strings.Contains(ann.Message, "```") || strings.Contains(ann.Message, "<script>") {
		t.Fatalf("announcement still contains raw Markdown/HTML: %q", ann.Message)
	}
	if !strings.Contains(ann.Message, "First paragraph.") || !strings.Contains(ann.Message, "Trailing paragraph.") {
		t.Fatalf("unexpected spoken announcement text: %q", ann.Message)
	}

	// Verify persisted Conversation in SQLite has owner="household", origin="voice_delegation",
	// and unaltered Markdown in the assistant message.
	conv, err := env.store.GetConversation(context.Background(), askResp.ConversationID)
	if err != nil {
		t.Fatal(err)
	}
	if conv.Owner != "household" || conv.Origin != "voice_delegation" {
		t.Fatalf("unexpected conv metadata: owner=%q origin=%q", conv.Owner, conv.Origin)
	}
	if conv.VoiceSatelliteID == nil || *conv.VoiceSatelliteID != "assist_satellite.kitchen" {
		t.Fatalf("unexpected voice_satellite_id: %v", conv.VoiceSatelliteID)
	}
	msgs, err := env.store.ListAllMessages(context.Background(), conv.ID)
	if err != nil {
		t.Fatal(err)
	}
	var foundRawMD bool
	for _, m := range msgs {
		if m.SenderKind == "agent" && strings.Contains(m.BodyMarkdown, "```go") {
			foundRawMD = true
		}
	}
	if !foundRawMD {
		t.Fatalf("expected unaltered Markdown persisted in SQLite, got messages: %+v", msgs)
	}

	// Verify voice_tasks transitioned to completed with summary.
	code, raw = env.doVoice(t, http.MethodGet, "/api/v1/voice/tasks/"+askResp.TaskID, env.haSecret, "", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/v1/voice/tasks/{id}: got %d (%s)", code, raw)
	}
	var taskResp struct {
		TaskID      string `json:"task_id"`
		Status      string `json:"status"`
		Summary     string `json:"summary"`
		CompletedAt string `json:"completed_at"`
	}
	if err := json.Unmarshal([]byte(raw), &taskResp); err != nil {
		t.Fatal(err)
	}
	if taskResp.Status != "completed" || taskResp.CompletedAt == "" || taskResp.Summary != ann.Message {
		t.Fatalf("unexpected completed task: %+v", taskResp)
	}
}

func TestVoiceAskSpeakerAttributionContinuationAndVisibility(t *testing.T) {
	env := newVoiceTestEnv(t, 20*time.Millisecond)

	// Alice asks a task (case-insensitive X-Attache-Speaker header).
	code, raw := env.doVoice(t, http.MethodPost, "/api/v1/voice/ask", env.haSecret, "AlIcE", map[string]any{
		"task":         "Check my groceries",
		"satellite_id": "assist_satellite.kitchen",
	})
	if code != http.StatusOK {
		t.Fatalf("alice ask: got %d (%s)", code, raw)
	}
	var aliceAsk struct {
		TaskID         string `json:"task_id"`
		ConversationID string `json:"conversation_id"`
		Status         string `json:"status"`
	}
	_ = json.Unmarshal([]byte(raw), &aliceAsk)
	env.waitAnnouncement(t, 5*time.Second)

	// Confirm Conversation is owned by alice and visible in alice's API list, not bob's.
	conv, err := env.store.GetConversation(context.Background(), aliceAsk.ConversationID)
	if err != nil {
		t.Fatal(err)
	}
	if conv.Owner != "alice" {
		t.Fatalf("expected owner alice, got %q", conv.Owner)
	}
	if code, _ := doAuthJSON(t, http.MethodGet, env.server.URL+"/api/v1/conversations/"+conv.ID, env.aliceSecret, nil); code != http.StatusOK {
		t.Fatalf("alice should see her voice conversation via REST API, got %d", code)
	}
	if code, _ := doAuthJSON(t, http.MethodGet, env.server.URL+"/api/v1/conversations/"+conv.ID, env.bobSecret, nil); code != http.StatusNotFound {
		t.Fatalf("bob must not see alice's voice conversation, got %d", code)
	}

	// Bob and household speakers cannot continue alice's conversation_id.
	if code, body := env.doVoice(t, http.MethodPost, "/api/v1/voice/ask", env.haSecret, "bob", map[string]any{
		"task":            "Hijack alice task",
		"conversation_id": conv.ID,
	}); code != http.StatusNotFound {
		t.Fatalf("bob continuing alice's conversation: got %d (%s), want 404", code, body)
	}
	if code, body := env.doVoice(t, http.MethodPost, "/api/v1/voice/ask", env.haSecret, "", map[string]any{
		"task":            "Household hijack",
		"conversation_id": conv.ID,
	}); code != http.StatusNotFound {
		t.Fatalf("household continuing alice's conversation: got %d (%s), want 404", code, body)
	}

	// Alice CAN continue her own conversation with a context recap.
	code, raw = env.doVoice(t, http.MethodPost, "/api/v1/voice/ask", env.haSecret, "alice", map[string]any{
		"task":            "Also add oat milk",
		"context":         "We were reviewing the weekly list.",
		"conversation_id": conv.ID,
	})
	if code != http.StatusOK {
		t.Fatalf("alice follow-up ask: got %d (%s)", code, raw)
	}
	ann := env.waitAnnouncement(t, 5*time.Second)
	if !strings.Contains(ann.Message, "weekly list") || !strings.Contains(ann.Message, "oat milk") {
		t.Fatalf("expected follow-up prompt to include context and task, got announcement %q", ann.Message)
	}

	// Tasks lookup scoping:
	// - alice can look up by task_id or conversation_id
	if code, _ := env.doVoice(t, http.MethodGet, "/api/v1/voice/tasks/"+aliceAsk.ConversationID, env.haSecret, "alice", nil); code != http.StatusOK {
		t.Fatalf("alice lookup by conversation_id: got %d, want 200", code)
	}
	// - bob cannot look up alice's task
	if code, _ := env.doVoice(t, http.MethodGet, "/api/v1/voice/tasks/"+aliceAsk.TaskID, env.haSecret, "bob", nil); code != http.StatusNotFound {
		t.Fatalf("bob lookup alice task: got %d, want 404", code)
	}
	// - household speaker cannot see alice's task in list
	code, raw = env.doVoice(t, http.MethodGet, "/api/v1/voice/tasks", env.haSecret, "", nil)
	if code != http.StatusOK {
		t.Fatalf("household list tasks: got %d (%s)", code, raw)
	}
	var houseList struct {
		Speaker string            `json:"speaker"`
		Tasks   []store.VoiceTask `json:"tasks"`
	}
	_ = json.Unmarshal([]byte(raw), &houseList)
	if houseList.Speaker != "household" || len(houseList.Tasks) != 0 {
		t.Fatalf("household should see 0 tasks when only alice has tasks, got %+v", houseList)
	}
}

func TestVoiceAskModelSwapBusyConfirmationAndWaitingForModel(t *testing.T) {
	env := newVoiceTestEnv(t, 40*time.Millisecond)
	env.proxy.mu.Lock()
	env.proxy.slotsBusy = true
	env.proxy.mu.Unlock()

	// Requesting a Shared Model swap while busy with force=false returns HTTP 200 model_switch_needs_confirmation.
	code, raw := env.doVoice(t, http.MethodPost, "/api/v1/voice/ask", env.haSecret, "alice", map[string]any{
		"task":         "Analyze our solar output",
		"model":        "smart-pi-think",
		"satellite_id": "assist_satellite.kitchen",
		"force":        false,
	})
	if code != http.StatusOK {
		t.Fatalf("busy ask: got %d (%s), want 200", code, raw)
	}
	var busyResp struct {
		TaskID         string `json:"task_id"`
		ConversationID string `json:"conversation_id"`
		Status         string `json:"status"`
		Message        string `json:"message"`
	}
	_ = json.Unmarshal([]byte(raw), &busyResp)
	if busyResp.Status != "model_switch_needs_confirmation" || busyResp.TaskID != "" || busyResp.Message == "" {
		t.Fatalf("unexpected busy response: %+v", busyResp)
	}
	env.switchMu.Lock()
	if len(env.switchTimes) != 0 {
		t.Fatalf("expected zero smart-proxy switches on busy rejection, got %d", len(env.switchTimes))
	}
	env.switchMu.Unlock()

	// Re-submit with force=true: returns immediately with waiting_for_model, delays swap, then runs task and announces.
	start := time.Now()
	code, raw = env.doVoice(t, http.MethodPost, "/api/v1/voice/ask", env.haSecret, "alice", map[string]any{
		"task":         "Analyze our solar output",
		"model":        "smart-pi-think",
		"satellite_id": "assist_satellite.kitchen",
		"force":        true,
	})
	if code != http.StatusOK {
		t.Fatalf("force ask: got %d (%s)", code, raw)
	}
	var forcedResp struct {
		TaskID         string `json:"task_id"`
		ConversationID string `json:"conversation_id"`
		Status         string `json:"status"`
	}
	_ = json.Unmarshal([]byte(raw), &forcedResp)
	if forcedResp.Status != "waiting_for_model" || forcedResp.TaskID == "" || forcedResp.ConversationID == "" {
		t.Fatalf("expected waiting_for_model response, got %+v", forcedResp)
	}

	ann := env.waitAnnouncement(t, 5*time.Second)
	if !strings.Contains(ann.Message, "Analyze our solar output") {
		t.Fatalf("unexpected announcement after delayed swap: %q", ann.Message)
	}

	env.switchMu.Lock()
	if len(env.switchTimes) != 1 {
		t.Fatalf("expected 1 smart-proxy switch, got %d", len(env.switchTimes))
	}
	elapsed := env.switchTimes[0].Sub(start)
	env.switchMu.Unlock()
	if elapsed < 30*time.Millisecond {
		t.Fatalf("expected delayed swap (>= 30ms), happened after %v", elapsed)
	}
}

func TestVoiceModelEndpointBusyDelayedAndFailureFallback(t *testing.T) {
	env := newVoiceTestEnv(t, 60*time.Millisecond)
	env.proxy.mu.Lock()
	env.proxy.slotsBusy = true
	env.proxy.mu.Unlock()

	// Busy with force=false returns HTTP 200 model_switch_needs_confirmation.
	code, raw := env.doVoice(t, http.MethodPost, "/api/v1/voice/model", env.haSecret, "", map[string]any{
		"model":        "smart-pi-think",
		"satellite_id": "assist_satellite.kitchen",
		"force":        false,
	})
	if code != http.StatusOK {
		t.Fatalf("busy model switch: got %d (%s)", code, raw)
	}
	var busyResp struct {
		Status  string `json:"status"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal([]byte(raw), &busyResp)
	if busyResp.Status != "model_switch_needs_confirmation" {
		t.Fatalf("expected model_switch_needs_confirmation, got %+v", busyResp)
	}

	// Idle switch returns HTTP 200 immediately, waits swap delay before calling smart-proxy, and announces readiness.
	env.proxy.mu.Lock()
	env.proxy.slotsBusy = false
	env.proxy.mu.Unlock()

	start := time.Now()
	code, raw = env.doVoice(t, http.MethodPost, "/api/v1/voice/model", env.haSecret, "", map[string]any{
		"model":        "smart-pi-think",
		"satellite_id": "assist_satellite.kitchen",
	})
	callDur := time.Since(start)
	if code != http.StatusOK {
		t.Fatalf("model switch: got %d (%s)", code, raw)
	}
	if callDur > 50*time.Millisecond {
		t.Fatalf("POST /api/v1/voice/model should return immediately before swap delay, took %v", callDur)
	}

	ann := env.waitAnnouncement(t, 5*time.Second)
	if ann.EntityID != "assist_satellite.kitchen" || !strings.Contains(ann.Message, "Smart") || !strings.Contains(strings.ToLower(ann.Message), "ready") {
		t.Fatalf("unexpected readiness announcement: %+v", ann)
	}

	env.switchMu.Lock()
	if len(env.switchTimes) != 1 {
		t.Fatalf("expected 1 switch call, got %d", len(env.switchTimes))
	}
	if env.switchTimes[0].Sub(start) < 45*time.Millisecond {
		t.Fatalf("expected switch delayed by ~60ms, happened at %v", env.switchTimes[0].Sub(start))
	}
	env.switchMu.Unlock()

	// Failure triggers fallback to default model ("medium") and announces failure/fallback.
	env.proxy.mu.Lock()
	env.proxy.target = "medium"
	env.proxy.candidates["medium"] = "loaded"
	env.proxy.candidates["smart-pi-think"] = "unloaded"
	env.proxy.mu.Unlock()
	env.switchMu.Lock()
	env.failTargetModel = "smart-pi-think"
	env.switchMu.Unlock()

	code, raw = env.doVoice(t, http.MethodPost, "/api/v1/voice/model", env.haSecret, "", map[string]any{
		"model":        "smart-pi-think",
		"satellite_id": "assist_satellite.kitchen",
		"force":        true,
	})
	if code != http.StatusOK {
		t.Fatalf("failing model switch request: got %d (%s)", code, raw)
	}
	failAnn := env.waitAnnouncement(t, 5*time.Second)
	lowerMsg := strings.ToLower(failAnn.Message)
	if !strings.Contains(lowerMsg, "couldn't") || !strings.Contains(lowerMsg, "medium") {
		t.Fatalf("expected failure/fallback announcement mentioning Medium, got %q", failAnn.Message)
	}
}

func TestVoiceStatusReportsModelAndSpeakerScopedActiveTasks(t *testing.T) {
	env := newVoiceTestEnv(t, 20*time.Millisecond)

	// Start a SLOW task for alice so it remains active while we check /api/v1/voice/status.
	code, raw := env.doVoice(t, http.MethodPost, "/api/v1/voice/ask", env.haSecret, "alice", map[string]any{
		"task":         "SLOW background research",
		"satellite_id": "assist_satellite.kitchen",
	})
	if code != http.StatusOK {
		t.Fatalf("start slow task: got %d (%s)", code, raw)
	}
	var slowResp struct {
		TaskID         string `json:"task_id"`
		ConversationID string `json:"conversation_id"`
	}
	_ = json.Unmarshal([]byte(raw), &slowResp)

	// Alice sees her active task in /api/v1/voice/status.
	code, raw = env.doVoice(t, http.MethodGet, "/api/v1/voice/status", env.haSecret, "alice", nil)
	if code != http.StatusOK {
		t.Fatalf("alice voice status: got %d (%s)", code, raw)
	}
	var aliceStatus struct {
		Speaker                string            `json:"speaker"`
		SharedModel            string            `json:"shared_model"`
		SharedModelDisplayName string            `json:"shared_model_display_name"`
		Switching              bool              `json:"switching"`
		ActiveTasks            []store.VoiceTask `json:"active_tasks"`
		ActiveTaskCount        int               `json:"active_task_count"`
	}
	_ = json.Unmarshal([]byte(raw), &aliceStatus)
	if aliceStatus.Speaker != "alice" || aliceStatus.SharedModel != "medium" || aliceStatus.ActiveTaskCount != 1 || len(aliceStatus.ActiveTasks) != 1 || aliceStatus.ActiveTasks[0].ID != slowResp.TaskID {
		t.Fatalf("unexpected alice voice status: %+v", aliceStatus)
	}

	// Household speaker and bob see 0 active tasks (alice's task is private to alice).
	for _, sp := range []string{"", "bob"} {
		code, raw = env.doVoice(t, http.MethodGet, "/api/v1/voice/status", env.haSecret, sp, nil)
		if code != http.StatusOK {
			t.Fatalf("voice status (%q): got %d (%s)", sp, code, raw)
		}
		var otherStatus struct {
			ActiveTasks     []store.VoiceTask `json:"active_tasks"`
			ActiveTaskCount int               `json:"active_task_count"`
		}
		_ = json.Unmarshal([]byte(raw), &otherStatus)
		if otherStatus.ActiveTaskCount != 0 || len(otherStatus.ActiveTasks) != 0 {
			t.Fatalf("speaker %q should see 0 active tasks, got %+v", sp, otherStatus)
		}
	}

	// Wait for the agent turn to begin streaming before aborting.
	startDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(startDeadline) && !env.agent.IsStreaming(slowResp.ConversationID) {
		time.Sleep(15 * time.Millisecond)
	}
	if !env.agent.IsStreaming(slowResp.ConversationID) {
		t.Fatal("timed out waiting for slow voice task to begin streaming")
	}

	// Abort alice's slow task so cleanup is fast and verify task status becomes aborted.
	_ = env.agent.Stop(context.Background(), slowResp.ConversationID)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		vt, err := env.store.GetVoiceTask(context.Background(), slowResp.TaskID)
		if err == nil && vt.Status == "aborted" {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	vt, _ := env.store.GetVoiceTask(context.Background(), slowResp.TaskID)
	t.Fatalf("expected aborted voice_task status after stop, got %+v", vt)
}

func TestVoiceAskLongReplyCapAndPerConversationModel(t *testing.T) {
	env := newVoiceTestEnv(t, 20*time.Millisecond)
	env.proxy.mu.Lock()
	env.proxy.slotsBusy = true
	env.proxy.mu.Unlock()

	longTask := strings.Join([]string{
		"Sentence one describes the pantry inventory after Saturday shopping with plenty of pasta and canned tomatoes.",
		"Sentence two covers the freezer items including frozen berries, peas, chicken stock, and homemade bread loaves.",
		"Sentence three lists dairy staples such as milk, plain yogurt, sharp cheddar, and unsalted butter for baking.",
		"Sentence four summarizes produce on the counter like apples, bananas, onions, garlic, and fresh cilantro.",
		"Sentence five adds household reminders about dishwasher pods, paper towels, and replacement water filters.",
		"Sentence six includes the full weekly dinner rotation from Monday tacos through Friday homemade pizza night.",
	}, " ")

	// Requesting a per-Conversation model ("fast") should not trigger a Shared Model swap
	// even when slotsBusy is true.
	code, raw := env.doVoice(t, http.MethodPost, "/api/v1/voice/ask", env.haSecret, "alice", map[string]any{
		"task":         longTask,
		"model":        "fast",
		"satellite_id": "assist_satellite.kitchen",
		"force":        false,
	})
	if code != http.StatusOK {
		t.Fatalf("per-conversation ask: got %d (%s)", code, raw)
	}
	var askResp struct {
		TaskID         string `json:"task_id"`
		ConversationID string `json:"conversation_id"`
		Status         string `json:"status"`
	}
	_ = json.Unmarshal([]byte(raw), &askResp)
	if askResp.Status != "running" {
		t.Fatalf("expected immediate running status for per-Conversation model, got %+v", askResp)
	}

	ann := env.waitAnnouncement(t, 5*time.Second)
	if len([]rune(ann.Message)) > 500 {
		t.Fatalf("expected capped announcement <= 500 runes, got %d: %q", len([]rune(ann.Message)), ann.Message)
	}
	if !strings.HasSuffix(ann.Message, " "+voice.AnnouncementSuffix) {
		t.Fatalf("expected capped announcement suffix, got %q", ann.Message)
	}

	// Verify zero smart-proxy swaps occurred and full untruncated reply is stored in SQLite.
	env.switchMu.Lock()
	switches := len(env.switchTimes)
	env.switchMu.Unlock()
	if switches != 0 {
		t.Fatalf("expected 0 smart-proxy switches for per-Conversation model, got %d", switches)
	}

	msgs, err := env.store.ListAllMessages(context.Background(), askResp.ConversationID)
	if err != nil {
		t.Fatal(err)
	}
	var foundFull bool
	for _, m := range msgs {
		if m.SenderKind == "agent" && strings.Contains(m.BodyMarkdown, "Sentence six includes") {
			foundFull = true
		}
	}
	if !foundFull {
		t.Fatalf("expected full untruncated reply in SQLite, got %+v", msgs)
	}
}
