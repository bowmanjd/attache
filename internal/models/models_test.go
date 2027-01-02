package models_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/bowmanjd/attache/internal/config"
	"github.com/bowmanjd/attache/internal/events"
	"github.com/bowmanjd/attache/internal/models"
)

func boolPtr(v bool) *bool { return &v }

type fakeSmartProxy struct {
	mu           sync.Mutex
	target       string
	fallback     string
	switching    bool
	candidates   map[string]string
	slotsBusy    bool
	slotsErr     bool
	switchErr    bool
	failAfter    bool // transition requested model to unloaded instead of loaded
	modalities   map[string][]string
	switchCalls  []string
	loadPolls    int
	pollsToReady int
}

func newFakeSmartProxy() *fakeSmartProxy {
	return &fakeSmartProxy{
		target:   "medium",
		fallback: "medium",
		candidates: map[string]string{
			"medium":         "loaded",
			"smart-pi":       "unloaded",
			"smart-pi-think": "unloaded",
			"smart-glimmer":  "unloaded",
		},
		modalities: map[string][]string{
			"medium":         {"text", "image"},
			"smart-pi":       {"text"},
			"smart-pi-think": {"text"},
			"smart-glimmer":  {"text", "image"},
			"fast":           {"text"},
		},
		pollsToReady: 1,
	}
}

func (f *fakeSmartProxy) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /smart-proxy/status", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.switching {
			f.loadPolls++
			if f.loadPolls >= f.pollsToReady {
				f.switching = false
				if f.failAfter {
					f.candidates[f.target] = "unloaded"
					f.failAfter = false
				} else {
					f.candidates[f.target] = "loaded"
				}
			}
		}
		cands := make(map[string]string, len(f.candidates))
		for k, v := range f.candidates {
			cands[k] = v
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"alias":      "smart",
			"target":     f.target,
			"fallback":   f.fallback,
			"switching":  f.switching,
			"candidates": cands,
			"models":     cands,
		})
	})

	mux.HandleFunc("POST /smart-proxy/switch", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model string `json:"model"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		f.switchCalls = append(f.switchCalls, req.Model)
		if f.switchErr && req.Model != f.fallback {
			http.Error(w, "upstream failure", http.StatusBadGateway)
			return
		}
		for k := range f.candidates {
			f.candidates[k] = "unloaded"
		}
		f.target = req.Model
		f.candidates[req.Model] = "loading"
		f.switching = true
		f.loadPolls = 0
		_ = json.NewEncoder(w).Encode(map[string]any{"target": req.Model})
	})

	mux.HandleFunc("GET /slots", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		errMode := f.slotsErr
		busy := f.slotsBusy
		f.mu.Unlock()
		if errMode {
			http.Error(w, "slots unavailable", http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"id": 0, "is_processing": busy},
		})
	})

	mux.HandleFunc("GET /models", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		data := make([]map[string]any, 0, len(f.modalities))
		for id, mods := range f.modalities {
			entry := map[string]any{
				"id": id,
			}
			if mods != nil {
				entry["architecture"] = map[string]any{
					"input_modalities": mods,
				}
			}
			data = append(data, entry)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	})
	return mux
}

func sampleCatalog() []config.ModelCatalogEntry {
	return []config.ModelCatalogEntry{
		{
			Alias:          "medium",
			DisplayName:    "Medium",
			Synonyms:       []string{"everyday"},
			Provider:       "local",
			ModelID:        "smart",
			Preset:         "medium",
			Kind:           "shared",
			SupportsImages: boolPtr(false), // Intentionally false to verify dynamic /models overrides it to true.
		},
		{
			Alias:          "smart-pi-think",
			DisplayName:    "Smart",
			Synonyms:       []string{"thinking", "smart"},
			Provider:       "local",
			ModelID:        "smart",
			Preset:         "smart-pi-think",
			Kind:           "shared",
			SupportsImages: boolPtr(true), // Intentionally true to verify dynamic /models overrides it to false.
		},
		{
			Alias:       "smart-pi",
			DisplayName: "Smart-no-think",
			Synonyms:    []string{"no think"},
			Provider:    "local",
			ModelID:     "smart",
			Preset:      "smart-pi",
			Kind:        "shared",
		},
		{
			Alias:          "fast",
			DisplayName:    "Fast",
			Provider:       "local",
			ModelID:        "fast",
			Kind:           "conversation",
			SupportsImages: boolPtr(false),
		},
		{
			Alias:          "hosted-vision",
			DisplayName:    "Hosted Vision",
			Provider:       "hosted",
			ModelID:        "vision-1",
			Kind:           "conversation",
			SupportsImages: boolPtr(true),
		},
	}
}

func TestNoSmartProxyTreatsAllModelsAsPerConversation(t *testing.T) {
	hub := events.NewHub(32)
	cfg := config.ModelsConfig{
		DefaultShared: "medium",
		Catalog: []config.ModelCatalogEntry{
			{
				Alias:          "medium",
				DisplayName:    "Medium",
				Synonyms:       []string{"main"},
				Provider:       "hosted",
				ModelID:        "model-a",
				Kind:           "shared",
				SupportsImages: boolPtr(true),
			},
			{
				Alias:          "fast",
				DisplayName:    "Fast",
				Provider:       "hosted",
				ModelID:        "model-b",
				Kind:           "conversation",
				SupportsImages: boolPtr(false),
			},
		},
	}
	mgr := models.NewManager(cfg, models.Options{Hub: hub})
	defer mgr.Close()

	st, err := mgr.Status(context.Background())
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if st.SmartProxyConfigured {
		t.Fatal("expected SmartProxyConfigured=false")
	}
	for _, m := range st.Catalog {
		if m.Kind != "conversation" {
			t.Errorf("model %s kind = %q, want conversation when smart-proxy is unconfigured", m.Alias, m.Kind)
		}
	}
	if !st.SupportsImages {
		t.Error("expected config fallback SupportsImages=true for medium")
	}
	resolved, ok := mgr.ResolveModel("main", nil)
	if !ok || resolved.Alias != "medium" {
		t.Fatalf("ResolveModel synonym 'main' = (%+v, %v), want medium", resolved, ok)
	}
}

func TestDynamicModalitiesAndUnlistedPreset(t *testing.T) {
	proxy := newFakeSmartProxy()
	srv := httptest.NewServer(proxy.handler())
	defer srv.Close()

	hub := events.NewHub(32)
	mgr := models.NewManager(config.ModelsConfig{
		SmartProxyURL: srv.URL,
		DefaultShared: "medium",
		Catalog:       sampleCatalog(),
	}, models.Options{Hub: hub})
	defer mgr.Close()

	st, err := mgr.Status(context.Background())
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if st.SharedModel != "medium" {
		t.Fatalf("SharedModel = %q, want medium", st.SharedModel)
	}
	if !st.SupportsImages {
		t.Fatal("expected dynamic /models input_modalities to report SupportsImages=true for medium")
	}

	var thinkModel, hostedModel *models.CatalogModel
	for i := range st.Catalog {
		switch st.Catalog[i].Alias {
		case "smart-pi-think":
			thinkModel = &st.Catalog[i]
		case "hosted-vision":
			hostedModel = &st.Catalog[i]
		}
	}
	if thinkModel == nil || thinkModel.SupportsImages {
		t.Fatalf("smart-pi-think should dynamically report SupportsImages=false, got %+v", thinkModel)
	}
	if hostedModel == nil || !hostedModel.SupportsImages {
		t.Fatalf("hosted-vision should fall back to config SupportsImages=true, got %+v", hostedModel)
	}

	// Unlisted preset loaded in smart-proxy must be reported by its raw preset name.
	proxy.mu.Lock()
	proxy.target = "custom-experimental-70b"
	proxy.candidates["custom-experimental-70b"] = "loaded"
	proxy.modalities["custom-experimental-70b"] = []string{"text"}
	proxy.mu.Unlock()

	st2, err := mgr.Status(context.Background())
	if err != nil {
		t.Fatalf("Status unlisted: %v", err)
	}
	if st2.SharedModel != "custom-experimental-70b" {
		t.Fatalf("unlisted SharedModel = %q, want raw preset name custom-experimental-70b", st2.SharedModel)
	}
	if st2.SupportsImages {
		t.Fatal("expected unlisted text-only model to report SupportsImages=false")
	}
}

func TestBusyDetectionAcrossAllThreeSourcesAndSlotsFallback(t *testing.T) {
	proxy := newFakeSmartProxy()
	srv := httptest.NewServer(proxy.handler())
	defer srv.Close()

	now := time.Date(2026, 12, 26, 18, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	clock := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		nowMu.Lock()
		now = now.Add(d)
		nowMu.Unlock()
	}

	activeConv := false
	mgr := models.NewManager(config.ModelsConfig{
		SmartProxyURL: srv.URL,
		DefaultShared: "medium",
		Catalog:       sampleCatalog(),
	}, models.Options{
		Hub:                 events.NewHub(32),
		ActiveConversations: func() bool { return activeConv },
		Now:                 clock,
		VoiceBusyCooldown:   30 * time.Second,
	})
	defer mgr.Close()

	// Initially idle.
	if mgr.IsBusy(context.Background()) {
		t.Fatal("expected idle initially")
	}

	// 1) GPU /slots?model=smart reports is_processing: true.
	proxy.mu.Lock()
	proxy.slotsBusy = true
	proxy.mu.Unlock()
	if !mgr.IsBusy(context.Background()) {
		t.Fatal("expected busy when /slots reports is_processing=true")
	}

	// Switch without force must return ErrSharedModelBusy and NOT call /smart-proxy/switch.
	_, err := mgr.SwitchSharedModel(context.Background(), "smart-pi", false)
	if !errors.Is(err, models.ErrSharedModelBusy) {
		t.Fatalf("SwitchSharedModel while busy err = %v, want ErrSharedModelBusy", err)
	}
	if err.Error() != "The current model is busy. Switching now will interrupt it." {
		t.Fatalf("busy error message = %q", err.Error())
	}
	proxy.mu.Lock()
	if len(proxy.switchCalls) != 0 {
		t.Fatalf("expected zero switch calls when rejected for busy, got %v", proxy.switchCalls)
	}
	proxy.slotsBusy = false
	proxy.slotsErr = true // Simulate /slots error -> graceful fallback.
	proxy.mu.Unlock()

	if mgr.IsBusy(context.Background()) {
		t.Fatal("expected idle when /slots errors and no in-process/voice activity")
	}

	// 2) Active Attaché Conversation while /slots is unavailable.
	activeConv = true
	if !mgr.IsBusy(context.Background()) {
		t.Fatal("expected busy when active Attaché Conversation is working")
	}
	activeConv = false
	if mgr.IsBusy(context.Background()) {
		t.Fatal("expected idle once active Conversation completes")
	}

	// 3) Spoken Conversation within 30 seconds of last answer.
	mgr.RecordVoiceActivity(clock())
	if !mgr.IsBusy(context.Background()) {
		t.Fatal("expected busy immediately after voice answer")
	}
	advance(29 * time.Second)
	if !mgr.IsBusy(context.Background()) {
		t.Fatal("expected still busy 29s after voice answer")
	}
	advance(2 * time.Second)
	if mgr.IsBusy(context.Background()) {
		t.Fatal("expected idle 31s after voice answer")
	}
}

func TestSwitchSharedModelForceAndSSELifecycle(t *testing.T) {
	proxy := newFakeSmartProxy()
	proxy.slotsBusy = true
	proxy.pollsToReady = 2
	srv := httptest.NewServer(proxy.handler())
	defer srv.Close()

	hub := events.NewHub(64)
	sub := hub.Subscribe(context.Background(), "alice", events.SubscribeOptions{})
	defer sub.Close()

	mgr := models.NewManager(config.ModelsConfig{
		SmartProxyURL: srv.URL,
		DefaultShared: "medium",
		Catalog:       sampleCatalog(),
	}, models.Options{
		Hub:          hub,
		PollInterval: 10 * time.Millisecond,
	})
	defer mgr.Close()

	// Force switch overrides busy state.
	st, err := mgr.SwitchSharedModel(context.Background(), "smart-pi", true)
	if err != nil {
		t.Fatalf("SwitchSharedModel force: %v", err)
	}
	if !st.Switching {
		t.Logf("note: switch completed before return (switching=%v)", st.Switching)
	}

	var gotLoading, gotReady bool
	deadline := time.After(3 * time.Second)
	for !(gotLoading && gotReady) {
		select {
		case evt := <-sub.Events:
			if evt.Type != events.TypeSharedModelStatus {
				continue
			}
			m, _ := evt.Data.(map[string]any)
			switch m["status"] {
			case "loading":
				if m["model"] == "smart-pi" {
					gotLoading = true
				}
			case "ready":
				if m["model"] == "smart-pi" {
					gotReady = true
				}
			}
		case <-deadline:
			t.Fatalf("timed out waiting for shared_model_status loading & ready (gotLoading=%v, gotReady=%v)", gotLoading, gotReady)
		}
	}

	finalSt, err := mgr.Status(context.Background())
	if err != nil {
		t.Fatalf("final Status: %v", err)
	}
	if finalSt.SharedModel != "smart-pi" || finalSt.Switching {
		t.Fatalf("final status = %+v, want smart-pi and switching=false", finalSt)
	}
	if finalSt.SupportsImages {
		t.Fatal("smart-pi must report SupportsImages=false")
	}

	// Switching to already-loaded model is a no-op even when busy.
	proxy.mu.Lock()
	callsBefore := len(proxy.switchCalls)
	proxy.mu.Unlock()
	if _, err := mgr.SwitchSharedModel(context.Background(), "smart-pi", false); err != nil {
		t.Fatalf("no-op switch to already loaded model failed: %v", err)
	}
	proxy.mu.Lock()
	if len(proxy.switchCalls) != callsBefore {
		t.Fatalf("expected no switch call when already loaded, got %v", proxy.switchCalls)
	}
	proxy.mu.Unlock()
}

func TestFailedSwitchLoadsTheFallbackFromSmartProxy(t *testing.T) {
	proxy := newFakeSmartProxy()
	proxy.failAfter = true
	proxy.pollsToReady = 1
	srv := httptest.NewServer(proxy.handler())
	defer srv.Close()

	hub := events.NewHub(64)
	sub := hub.Subscribe(context.Background(), "alice", events.SubscribeOptions{})
	defer sub.Close()

	mgr := models.NewManager(config.ModelsConfig{
		SmartProxyURL: srv.URL,
		DefaultShared: "smart-glimmer",
		Catalog:       sampleCatalog(),
	}, models.Options{
		Hub:          hub,
		PollInterval: 10 * time.Millisecond,
	})
	defer mgr.Close()

	if _, err := mgr.SwitchSharedModel(context.Background(), "smart-pi-think", true); err != nil {
		t.Fatalf("SwitchSharedModel: %v", err)
	}

	var gotFailed, gotFallbackReady bool
	deadline := time.After(3 * time.Second)
	for !(gotFailed && gotFallbackReady) {
		select {
		case evt := <-sub.Events:
			if evt.Type != events.TypeSharedModelStatus {
				continue
			}
			m, _ := evt.Data.(map[string]any)
			if m["status"] == "failed" && m["model"] == "smart-pi-think" {
				gotFailed = true
			}
			if m["status"] == "ready" && m["model"] == "medium" {
				gotFallbackReady = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for failed + fallback ready (gotFailed=%v, gotFallbackReady=%v)", gotFailed, gotFallbackReady)
		}
	}

	proxy.mu.Lock()
	calls := append([]string(nil), proxy.switchCalls...)
	proxy.mu.Unlock()
	if len(calls) < 2 || calls[0] != "smart-pi-think" || calls[1] != "medium" {
		t.Fatalf("switchCalls = %v, want [smart-pi-think, medium]", calls)
	}
}

func TestBootstrapPayloadProvidesSharedProvidersAndVisionFlag(t *testing.T) {
	proxy := newFakeSmartProxy()
	srv := httptest.NewServer(proxy.handler())
	defer srv.Close()

	mgr := models.NewManager(config.ModelsConfig{
		SmartProxyURL: srv.URL,
		DefaultShared: "medium",
		Catalog:       sampleCatalog(),
	}, models.Options{
		Hub: events.NewHub(16),
	})
	defer mgr.Close()

	boot := mgr.Bootstrap(context.Background())
	if !boot.SmartProxyConfigured {
		t.Fatal("expected SmartProxyConfigured=true")
	}
	if boot.SharedModelID != "smart" {
		t.Fatalf("SharedModelID = %q, want smart", boot.SharedModelID)
	}
	if !boot.SharedSupportsImages {
		t.Fatal("expected SharedSupportsImages=true for medium")
	}
	if len(boot.Providers) == 0 {
		t.Fatal("expected at least one bootstrap provider")
	}
	var foundSmart, foundFast bool
	for _, p := range boot.Providers {
		for _, m := range p.Models {
			if m.ID == "smart" {
				foundSmart = true
			}
			if m.ID == "fast" {
				foundFast = true
			}
		}
	}
	if !foundSmart || !foundFast {
		t.Fatalf("expected smart and fast in bootstrap providers, got %+v", boot.Providers)
	}
}

func TestBootstrapDescribesTheLoadedSharedModel(t *testing.T) {
	proxy := newFakeSmartProxy()
	srv := httptest.NewServer(proxy.handler())
	defer srv.Close()

	shared := func(alias string, window, maxTokens int) config.ModelCatalogEntry {
		return config.ModelCatalogEntry{Alias: alias, Provider: "local", ModelID: "smart", Preset: alias, Kind: "shared", ContextWindow: window, MaxTokens: maxTokens}
	}
	mgr := models.NewManager(config.ModelsConfig{
		SmartProxyURL: srv.URL,
		DefaultShared: "medium",
		Providers:     []config.ModelProviderConfig{{ID: "local", Compat: map[string]any{"thinkingFormat": "chat-template"}}},
		Catalog:       []config.ModelCatalogEntry{shared("medium", 65536, 8192), shared("smart-pi-think", 131072, 32768)},
	}, models.Options{Hub: events.NewHub(16)})
	defer mgr.Close()

	check := func(alias string, window, maxTokens int) {
		t.Helper()
		boot := mgr.Bootstrap(context.Background())
		if boot.SharedModelAlias != alias {
			t.Errorf("SharedModelAlias = %q, want %q", boot.SharedModelAlias, alias)
		}
		if len(boot.Providers) != 1 || len(boot.Providers[0].Models) != 1 {
			t.Fatalf("providers = %+v, want one with the model smart", boot.Providers)
		}
		p := boot.Providers[0]
		if p.Compat["thinkingFormat"] != "chat-template" {
			t.Errorf("provider compat = %v", p.Compat)
		}
		if m := p.Models[0]; m.ID != "smart" || m.ContextWindow != window || m.MaxTokens != maxTokens {
			t.Errorf("with %s loaded, the agent gets %+v", alias, m)
		}
	}
	check("medium", 65536, 8192)

	proxy.mu.Lock()
	proxy.target = "smart-pi-think"
	proxy.candidates["medium"] = "unloaded"
	proxy.candidates["smart-pi-think"] = "loaded"
	proxy.mu.Unlock()
	check("smart-pi-think", 131072, 32768)
}

func TestRejectedSwitchLoadsTheFallbackFromSmartProxy(t *testing.T) {
	proxy := newFakeSmartProxy()
	proxy.switchErr = true
	srv := httptest.NewServer(proxy.handler())
	defer srv.Close()

	hub := events.NewHub(64)
	sub := hub.Subscribe(context.Background(), "alice", events.SubscribeOptions{})
	defer sub.Close()

	mgr := models.NewManager(config.ModelsConfig{
		SmartProxyURL: srv.URL,
		DefaultShared: "smart-glimmer",
		Catalog:       sampleCatalog(),
	}, models.Options{
		Hub:          hub,
		PollInterval: 10 * time.Millisecond,
	})
	defer mgr.Close()

	_, err := mgr.SwitchSharedModel(context.Background(), "smart-pi", true)
	if !errors.Is(err, models.ErrSwitchFailed) {
		t.Fatalf("expected ErrSwitchFailed on HTTP 502, got %v", err)
	}

	var gotFailed, gotFallbackReady bool
	deadline := time.After(3 * time.Second)
	for !(gotFailed && gotFallbackReady) {
		select {
		case evt := <-sub.Events:
			if evt.Type != events.TypeSharedModelStatus {
				continue
			}
			m, _ := evt.Data.(map[string]any)
			if m["status"] == "failed" && m["model"] == "smart-pi" {
				gotFailed = true
			}
			if m["status"] == "ready" && m["model"] == "medium" {
				gotFallbackReady = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for failed + fallback ready (gotFailed=%v, gotFallbackReady=%v)", gotFailed, gotFallbackReady)
		}
	}
}

func TestDefaultMeansTheFallbackSmartProxyReports(t *testing.T) {
	proxy := newFakeSmartProxy()
	proxy.fallback = "smart-pi-think"
	srv := httptest.NewServer(proxy.handler())
	defer srv.Close()

	newManager := func(defaultShared string) *models.Manager {
		mgr := models.NewManager(config.ModelsConfig{
			SmartProxyURL: srv.URL,
			DefaultShared: defaultShared,
			Catalog:       sampleCatalog(),
		}, models.Options{Hub: events.NewHub(16)})
		t.Cleanup(mgr.Close)
		return mgr
	}
	check := func(mgr *models.Manager, want string) {
		t.Helper()
		if got, _ := mgr.ResolveModel("default", nil); got.Alias != want {
			t.Errorf("default = %q, want %q", got.Alias, want)
		}
	}

	mgr := newManager("medium")
	check(mgr, "smart-pi-think")

	proxy.mu.Lock()
	proxy.fallback = "unlisted-preset"
	proxy.mu.Unlock()
	check(mgr, "unlisted-preset")

	srv.Close()
	check(mgr, "unlisted-preset")
	check(newManager("medium"), "medium")
	if got, ok := newManager("").ResolveModel("default", nil); ok {
		t.Errorf("default = %q with no fallback known", got.Alias)
	}
}
