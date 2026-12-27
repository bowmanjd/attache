package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/bowmanjd/attache/internal/agent"
	"github.com/bowmanjd/attache/internal/agent/fakepi"
	"github.com/bowmanjd/attache/internal/chat"
	"github.com/bowmanjd/attache/internal/config"
	"github.com/bowmanjd/attache/internal/events"
	"github.com/bowmanjd/attache/internal/httpapi"
	"github.com/bowmanjd/attache/internal/models"
	"github.com/bowmanjd/attache/internal/store"
)

func boolPtr(v bool) *bool { return &v }

type mockSmartProxy struct {
	mu         sync.Mutex
	target     string
	switching  bool
	candidates map[string]string
	slotsBusy  bool
	modalities map[string][]string
	switches   []string
}

func newMockSmartProxy() *mockSmartProxy {
	return &mockSmartProxy{
		target: "smart-pi",
		candidates: map[string]string{
			"medium":         "unloaded",
			"smart-pi":       "loaded",
			"smart-pi-think": "unloaded",
		},
		modalities: map[string][]string{
			"medium":         {"text", "image"},
			"smart-pi":       {"text"},
			"smart-pi-think": {"text"},
			"fast":           {"text"},
		},
	}
}

func (m *mockSmartProxy) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /smart-proxy/status", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.switching {
			m.switching = false
			m.candidates[m.target] = "loaded"
		}
		cands := make(map[string]string, len(m.candidates))
		for k, v := range m.candidates {
			cands[k] = v
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"alias":      "smart",
			"target":     m.target,
			"fallback":   "medium",
			"switching":  m.switching,
			"candidates": cands,
			"models":     cands,
		})
	})
	mux.HandleFunc("POST /smart-proxy/switch", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		m.mu.Lock()
		defer m.mu.Unlock()
		m.switches = append(m.switches, req.Model)
		for k := range m.candidates {
			m.candidates[k] = "unloaded"
		}
		m.target = req.Model
		m.candidates[req.Model] = "loading"
		m.switching = true
		_ = json.NewEncoder(w).Encode(map[string]any{"target": req.Model})
	})
	mux.HandleFunc("GET /slots", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		busy := m.slotsBusy
		m.mu.Unlock()
		_ = json.NewEncoder(w).Encode([]map[string]any{{"id": 0, "is_processing": busy}})
	})
	mux.HandleFunc("GET /models", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()
		data := make([]map[string]any, 0, len(m.modalities))
		for id, mods := range m.modalities {
			data = append(data, map[string]any{
				"id":           id,
				"architecture": map[string]any{"input_modalities": mods},
			})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	})
	return mux
}

func newModelTestEnv(t *testing.T, proxy *mockSmartProxy) (*httptest.Server, *chat.Service, *agent.Manager, *events.Hub, func()) {
	t.Helper()
	proxySrv := httptest.NewServer(proxy.handler())

	dir := t.TempDir()
	cfg := config.Default()
	cfg.StateDir = dir
	cfg.Models = config.ModelsConfig{
		SmartProxyURL: proxySrv.URL,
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
				Alias:       "smart-pi",
				DisplayName: "Smart-no-think",
				Provider:    "local",
				ModelID:     "smart",
				Preset:      "smart-pi",
				Kind:        "shared",
				ThinkingMap: map[string]string{"off": "off"},
			},
			{
				Alias:       "smart-pi-think",
				DisplayName: "Smart",
				Provider:    "local",
				ModelID:     "smart",
				Preset:      "smart-pi-think",
				Kind:        "shared",
				ThinkingMap: map[string]string{"low": "low", "medium": "medium", "high": "high", "off": "off"},
			},
			{
				Alias:          "fast",
				DisplayName:    "Fast",
				Provider:       "local",
				ModelID:        "fast",
				Kind:           "conversation",
				SupportsImages: boolPtr(false),
				ThinkingMap:    map[string]string{"off": "off"},
			},
		},
	}

	st, err := store.Open(cfg.DBPath())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	hub := events.NewHub(64)
	chatSvc := chat.NewService(cfg, st, nil, hub)
	modelsMgr := models.NewManager(cfg.Models, models.Options{
		Hub:          hub,
		PollInterval: 10 * time.Millisecond,
	})
	chatSvc.SetModelsManager(modelsMgr)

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
			"FAKE_PI_LOG=" + filepath.Join(dir, "fake-pi.log"),
		},
		OnEvent: chatSvc.HandleAgentEvent,
	})
	chatSvc.SetAgentManager(mgr)

	api := httpapi.New(httpapi.Options{
		DevMember:      "alice",
		Chat:           chatSvc,
		Hub:            hub,
		AgentCallbacks: mgr,
	})
	mux := http.NewServeMux()
	api.Register(mux)
	srv := httptest.NewServer(api.Wrap(mux))

	cleanup := func() {
		srv.Close()
		chatSvc.Close()
		_ = mgr.Shutdown(context.Background())
		_ = st.Close()
		proxySrv.Close()
	}
	return srv, chatSvc, mgr, hub, cleanup
}

func makeSmallPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func TestModelsEndpointMergesExtensionModelsAndBusy409Flow(t *testing.T) {
	proxy := newMockSmartProxy()
	srv, _, _, _, cleanup := newModelTestEnv(t, proxy)
	defer cleanup()

	// Create Conversation.
	resp, err := http.Post(srv.URL+"/api/v1/conversations", "application/json", bytes.NewBufferString(`{"title":"Model test"}`))
	if err != nil {
		t.Fatalf("create conv: %v", err)
	}
	var conv store.Conversation
	_ = json.NewDecoder(resp.Body).Decode(&conv)
	resp.Body.Close()

	// GET /api/v1/models?conversation_id= must include owner's extension model from pi.
	resp, err = http.Get(srv.URL + "/api/v1/models?conversation_id=" + conv.ID)
	if err != nil {
		t.Fatalf("GET /api/v1/models: %v", err)
	}
	var ms models.StatusSnapshot
	_ = json.NewDecoder(resp.Body).Decode(&ms)
	resp.Body.Close()

	if ms.SharedModel != "smart-pi" {
		t.Fatalf("SharedModel = %q, want smart-pi", ms.SharedModel)
	}
	if ms.SupportsImages {
		t.Fatal("expected smart-pi SupportsImages=false")
	}
	var foundExt bool
	for _, entry := range ms.Catalog {
		if entry.Kind == "extension" && entry.ModelID == "ext-vision" && entry.SupportsImages {
			foundExt = true
		}
	}
	if !foundExt {
		t.Fatalf("expected owner extension model ext-vision in catalog, got %+v", ms.Catalog)
	}

	// Mark GPU slots busy -> PUT /api/v1/shared-model without force returns 409 shared_model_busy.
	proxy.mu.Lock()
	proxy.slotsBusy = true
	proxy.mu.Unlock()

	req, _ := http.NewRequest(http.MethodPut, srv.URL+"/api/v1/shared-model", bytes.NewBufferString(`{"model":"medium","force":false}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("PUT shared-model: %v", err)
	}
	var errEnv struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&errEnv)
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict || errEnv.Error.Code != "shared_model_busy" {
		t.Fatalf("got HTTP %d (%+v), want 409 shared_model_busy", resp.StatusCode, errEnv)
	}
	if errEnv.Error.Message != "The current model is busy. Switching now will interrupt it." {
		t.Fatalf("unexpected busy message: %q", errEnv.Error.Message)
	}

	// PUT /api/v1/conversations/{id}/model with force: true succeeds and switches Shared Model.
	req, _ = http.NewRequest(http.MethodPut, srv.URL+"/api/v1/conversations/"+conv.ID+"/model", bytes.NewBufferString(`{"model":"medium","thinking":"high","force":true}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("PUT conv model force: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT conv model force status = %d, want 200", resp.StatusCode)
	}
	var updated store.Conversation
	_ = json.NewDecoder(resp.Body).Decode(&updated)
	resp.Body.Close()
	if updated.ModelOverride != nil {
		t.Fatalf("selecting Shared Model should clear ModelOverride, got %v", *updated.ModelOverride)
	}
	if updated.ThinkingLevel != "high" {
		t.Fatalf("ThinkingLevel = %q, want high", updated.ThinkingLevel)
	}
}

func TestVisionGate409KeepsAttachmentsIntactForRetry(t *testing.T) {
	proxy := newMockSmartProxy() // Starts on text-only smart-pi.
	srv, _, _, _, cleanup := newModelTestEnv(t, proxy)
	defer cleanup()

	// Create Conversation.
	resp, err := http.Post(srv.URL+"/api/v1/conversations", "application/json", bytes.NewBufferString(`{"title":"Vision test"}`))
	if err != nil {
		t.Fatalf("create conv: %v", err)
	}
	var conv store.Conversation
	_ = json.NewDecoder(resp.Body).Decode(&conv)
	resp.Body.Close()

	// Upload PNG attachment.
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/attachments", bytes.NewReader(makeSmallPNG(t)))
	req.Header.Set("Content-Type", "image/png")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("upload attachment: %v", err)
	}
	var att struct {
		ID string `json:"id"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&att)
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated || att.ID == "" {
		t.Fatalf("upload failed: status=%d id=%q", resp.StatusCode, att.ID)
	}

	// Sending with attachment while on text-only smart-pi must return 409 model_lacks_vision.
	payload, _ := json.Marshal(map[string]any{
		"body":           "What is in this photo?",
		"attachment_ids": []string{att.ID},
	})
	resp, err = http.Post(srv.URL+"/api/v1/conversations/"+conv.ID+"/messages", "application/json", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("send message: %v", err)
	}
	var errEnv struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
			Details struct {
				VisionModels []models.CatalogModel `json:"vision_models"`
			} `json:"details"`
		} `json:"error"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&errEnv)
	resp.Body.Close()

	if resp.StatusCode != http.StatusConflict || errEnv.Error.Code != "model_lacks_vision" {
		t.Fatalf("got HTTP %d (%+v), want 409 model_lacks_vision", resp.StatusCode, errEnv)
	}
	if len(errEnv.Error.Details.VisionModels) == 0 {
		t.Fatalf("expected non-empty details.vision_models, got %+v", errEnv.Error.Details)
	}

	// Switch to vision-capable medium and wait until ready, then retry with SAME attachment_ids!
	switchReq, _ := http.NewRequest(http.MethodPut, srv.URL+"/api/v1/shared-model", bytes.NewBufferString(`{"model":"medium"}`))
	switchReq.Header.Set("Content-Type", "application/json")
	switchResp, err := http.DefaultClient.Do(switchReq)
	if err != nil {
		t.Fatalf("switch to medium: %v", err)
	}
	switchResp.Body.Close()
	if switchResp.StatusCode != http.StatusOK {
		t.Fatalf("switch to medium status = %d", switchResp.StatusCode)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		r, err := http.Get(srv.URL + "/api/v1/models")
		if err == nil {
			var ms models.StatusSnapshot
			_ = json.NewDecoder(r.Body).Decode(&ms)
			r.Body.Close()
			if ms.SharedModel == "medium" && !ms.Switching && ms.SupportsImages {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Retry sending the exact same attachment_ids -> must succeed 201 Created!
	resp, err = http.Post(srv.URL+"/api/v1/conversations/"+conv.ID+"/messages", "application/json", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("retry send message: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("retry after switching to vision model status = %d, want 201", resp.StatusCode)
	}
}

func TestInternalAgentBootstrapAndSwitchModelRoutes(t *testing.T) {
	proxy := newMockSmartProxy()
	srv, _, mgr, _, cleanup := newModelTestEnv(t, proxy)
	defer cleanup()

	// Create Conversation and trigger a turn so an ephemeral agent token is active.
	resp, err := http.Post(srv.URL+"/api/v1/conversations", "application/json", bytes.NewBufferString(`{"title":"Internal agent test"}`))
	if err != nil {
		t.Fatalf("create conv: %v", err)
	}
	var conv store.Conversation
	_ = json.NewDecoder(resp.Body).Decode(&conv)
	resp.Body.Close()

	// Trigger model listing so fake agent spawns and holds an active token.
	resp, err = http.Get(srv.URL + "/api/v1/models?conversation_id=" + conv.ID)
	if err != nil {
		t.Fatalf("GET /api/v1/models: %v", err)
	}
	resp.Body.Close()

	token, ok := mgr.ActiveTokenForTest(conv.ID)
	if !ok {
		t.Fatal("expected active agent token for conversation")
	}

	// GET /internal/agent/bootstrap
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/internal/agent/bootstrap", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /internal/agent/bootstrap: %v", err)
	}
	var boot models.BootstrapPayload
	_ = json.NewDecoder(resp.Body).Decode(&boot)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("bootstrap status = %d, want 200", resp.StatusCode)
	}
	if boot.SharedModelID != "smart" || boot.SharedSupportsImages {
		t.Fatalf("unexpected bootstrap payload: %+v", boot)
	}

	// POST /internal/agent/switch-model for busy Shared Model returns 409 shared_model_busy.
	proxy.mu.Lock()
	proxy.slotsBusy = true
	proxy.mu.Unlock()

	req, _ = http.NewRequest(http.MethodPost, srv.URL+"/internal/agent/switch-model", bytes.NewBufferString(`{"model":"medium","force":false}`))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST switch-model busy: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("switch-model busy status = %d, want 409", resp.StatusCode)
	}

	// POST /internal/agent/switch-model for per-Conversation model (fast) succeeds without swap.
	req, _ = http.NewRequest(http.MethodPost, srv.URL+"/internal/agent/switch-model", bytes.NewBufferString(`{"model":"fast"}`))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST switch-model fast: %v", err)
	}
	var swRes map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&swRes)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("switch-model fast status = %d, want 200", resp.StatusCode)
	}
	if swRes["apply_in_agent"] != true || swRes["model_id"] != "fast" {
		t.Fatalf("unexpected switch-model fast result: %+v", swRes)
	}
}

func TestModelSlashCommandAndVoiceDelayedSwitch(t *testing.T) {
	proxy := newMockSmartProxy()
	srv, chatSvc, _, hub, cleanup := newModelTestEnv(t, proxy)
	defer cleanup()

	// Create Conversation.
	resp, err := http.Post(srv.URL+"/api/v1/conversations", "application/json", bytes.NewBufferString(`{"title":"Slash model test"}`))
	if err != nil {
		t.Fatalf("create conv: %v", err)
	}
	var conv store.Conversation
	_ = json.NewDecoder(resp.Body).Decode(&conv)
	resp.Body.Close()

	// Busy check applies to /model <shared-model>.
	proxy.mu.Lock()
	proxy.slotsBusy = true
	proxy.mu.Unlock()

	resp, err = http.Post(srv.URL+"/api/v1/conversations/"+conv.ID+"/messages", "application/json", bytes.NewBufferString(`{"body":"/model medium"}`))
	if err != nil {
		t.Fatalf("/model medium: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("/model medium while busy status = %d, want 409", resp.StatusCode)
	}

	// /model fast (per-Conversation) succeeds without swapping even while Shared Model is busy.
	resp, err = http.Post(srv.URL+"/api/v1/conversations/"+conv.ID+"/messages", "application/json", bytes.NewBufferString(`{"body":"/model fast"}`))
	if err != nil {
		t.Fatalf("/model fast: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/model fast status = %d, want 200", resp.StatusCode)
	}

	// /thinking changes the level, offers only levels the model supports, and leaves the model alone.
	// /model accepts only a model.
	for _, tc := range []struct {
		body, wantThinking string
		wantStatus         int
	}{
		{"/model high", "medium", http.StatusBadRequest},
		{"/model fast high", "medium", http.StatusBadRequest},
		{"/thinking high", "medium", http.StatusBadRequest},
		{"/thinking off", "off", http.StatusOK},
		{"/thinking", "off", http.StatusOK},
	} {
		raw, _ := json.Marshal(map[string]string{"body": tc.body})
		resp, err = http.Post(srv.URL+"/api/v1/conversations/"+conv.ID+"/messages", "application/json", bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("%s: %v", tc.body, err)
		}
		reply, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != tc.wantStatus {
			t.Fatalf("%s status = %d, want %d: %s", tc.body, resp.StatusCode, tc.wantStatus, reply)
		}
		got, err := chatSvc.GetConversation(context.Background(), "alice", conv.ID)
		if err != nil || got.ThinkingLevel != tc.wantThinking || got.ModelOverride == nil || *got.ModelOverride != "fast" {
			t.Fatalf("after %s: %+v, %v; want thinking %s and model fast", tc.body, got, err, tc.wantThinking)
		}
	}

	// voice_live delayed switch via SwitchModelForAgent returns delayed=true immediately.
	proxy.mu.Lock()
	proxy.slotsBusy = false
	proxy.mu.Unlock()
	sub := hub.Subscribe(context.Background(), "alice", events.SubscribeOptions{})
	defer sub.Close()

	voiceConv, err := chatSvc.CreateConversation(context.Background(), "alice", "Voice", "voice_live")
	if err != nil {
		t.Fatalf("CreateConversation voice: %v", err)
	}
	swRes, err := chatSvc.SwitchModelForAgent(context.Background(), agent.CallbackScope{
		ConversationID: voiceConv.ID,
		Owner:          "alice",
		Origin:         "voice_live",
	}, chat.AgentSwitchModelRequest{Model: "medium", Force: true})
	if err != nil {
		t.Fatalf("SwitchModelForAgent voice_live: %v", err)
	}
	if !swRes.Delayed {
		t.Fatalf("expected delayed=true for voice_live Shared Model switch, got %+v", swRes)
	}
}

func TestSwitchModelDoesNotSelfBlockCallingConversation(t *testing.T) {
	proxy := newMockSmartProxy() // Starts on smart-pi, slots idle.
	srv, _, mgr, _, cleanup := newModelTestEnv(t, proxy)
	defer cleanup()

	createConv := func(title string) store.Conversation {
		t.Helper()
		resp, err := http.Post(srv.URL+"/api/v1/conversations", "application/json", bytes.NewBufferString(`{"title":"`+title+`"}`))
		if err != nil {
			t.Fatalf("create conv %s: %v", title, err)
		}
		var c store.Conversation
		_ = json.NewDecoder(resp.Body).Decode(&c)
		resp.Body.Close()
		return c
	}

	conv1 := createConv("Calling Conv")
	conv2 := createConv("Other Active Conv")

	// Start a SLOW turn in conv1 so conv1 itself is actively streaming.
	resp, err := http.Post(srv.URL+"/api/v1/conversations/"+conv1.ID+"/messages", "application/json", bytes.NewBufferString(`{"body":"SLOW turn in conv1"}`))
	if err != nil {
		t.Fatalf("post conv1 SLOW: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("post conv1 SLOW status = %d, want 201", resp.StatusCode)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && !mgr.IsStreaming(conv1.ID) {
		time.Sleep(15 * time.Millisecond)
	}
	if !mgr.IsStreaming(conv1.ID) {
		t.Fatal("timed out waiting for conv1 to enter streaming state")
	}

	tok1, ok := mgr.ActiveTokenForTest(conv1.ID)
	if !ok || tok1 == "" {
		t.Fatal("expected active agent token for conv1")
	}

	// Calling POST /internal/agent/switch-model with force=false from conv1 while ONLY conv1 is active must succeed!
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/internal/agent/switch-model", bytes.NewBufferString(`{"model":"medium","force":false}`))
	req.Header.Set("Authorization", "Bearer "+tok1)
	req.Header.Set("Content-Type", "application/json")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST switch-model (only caller active): %v", err)
	}
	var okBody map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&okBody)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("switch-model with only calling conv active status = %d, want 200 (body=%+v)", resp.StatusCode, okBody)
	}

	// Now start a second active Conversation (conv2) and attempt another Shared Model switch with force=false from conv1.
	resp, err = http.Post(srv.URL+"/api/v1/conversations/"+conv2.ID+"/messages", "application/json", bytes.NewBufferString(`{"body":"SLOW turn in conv2"}`))
	if err != nil {
		t.Fatalf("post conv2 SLOW: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("post conv2 SLOW status = %d, want 201", resp.StatusCode)
	}

	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && !mgr.IsStreaming(conv2.ID) {
		time.Sleep(15 * time.Millisecond)
	}
	if !mgr.IsStreaming(conv2.ID) {
		t.Fatal("timed out waiting for conv2 to enter streaming state")
	}

	req, _ = http.NewRequest(http.MethodPost, srv.URL+"/internal/agent/switch-model", bytes.NewBufferString(`{"model":"smart-pi-think","force":false}`))
	req.Header.Set("Authorization", "Bearer "+tok1)
	req.Header.Set("Content-Type", "application/json")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST switch-model (second conv active): %v", err)
	}
	var errEnv struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&errEnv)
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict || errEnv.Error.Code != "shared_model_busy" {
		t.Fatalf("switch-model with second active conv = HTTP %d (%+v), want 409 shared_model_busy", resp.StatusCode, errEnv)
	}

	_ = mgr.Stop(context.Background(), conv1.ID)
	_ = mgr.Stop(context.Background(), conv2.ID)
}
