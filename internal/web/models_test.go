package web_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bowmanjd/attache/extensions"
	"github.com/bowmanjd/attache/internal/agent"
	"github.com/bowmanjd/attache/internal/agent/fakepi"
	"github.com/bowmanjd/attache/internal/chat"
	"github.com/bowmanjd/attache/internal/config"
	"github.com/bowmanjd/attache/internal/events"
	"github.com/bowmanjd/attache/internal/httpapi"
	"github.com/bowmanjd/attache/internal/models"
	"github.com/bowmanjd/attache/internal/store"
	"github.com/bowmanjd/attache/internal/web"
)

func boolPtr(v bool) *bool { return &v }

func makeTinyPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{G: 200, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

type webMockProxy struct {
	mu           sync.Mutex
	target       string
	switching    bool
	candidates   map[string]string
	slotsBusy    bool
	modalities   map[string][]string
	polls        int
	pollsToReady int
	agentLog     string
	agentBinary  string // a real pi, in place of the fake one
	requests     []modelRequest
	configure    func(*config.ModelsConfig)
}

func newWebMockProxy() *webMockProxy {
	return &webMockProxy{
		target: "smart-pi",
		candidates: map[string]string{
			"medium":   "unloaded",
			"smart-pi": "loaded",
		},
		modalities: map[string][]string{
			"medium":   {"text", "image"},
			"smart-pi": {"text"},
			"fast":     {"text"},
		},
		pollsToReady: 2,
	}
}

func (p *webMockProxy) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /smart-proxy/status", func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.switching {
			p.polls++
			if p.polls >= p.pollsToReady {
				p.switching = false
				p.candidates[p.target] = "loaded"
			}
		}
		cands := make(map[string]string, len(p.candidates))
		for k, v := range p.candidates {
			cands[k] = v
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"alias":      "smart",
			"target":     p.target,
			"fallback":   "medium",
			"switching":  p.switching,
			"candidates": cands,
			"models":     cands,
		})
	})
	mux.HandleFunc("POST /smart-proxy/switch", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		p.mu.Lock()
		defer p.mu.Unlock()
		for k := range p.candidates {
			p.candidates[k] = "unloaded"
		}
		p.target = req.Model
		p.candidates[req.Model] = "loading"
		p.switching = true
		p.polls = 0
		_ = json.NewEncoder(w).Encode(map[string]any{"target": req.Model})
	})
	mux.HandleFunc("POST /v1/chat/completions", p.recordRequest)
	mux.HandleFunc("GET /slots", func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		busy := p.slotsBusy
		p.mu.Unlock()
		_ = json.NewEncoder(w).Encode([]map[string]any{{"id": 0, "is_processing": busy}})
	})
	mux.HandleFunc("GET /models", func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		defer p.mu.Unlock()
		data := make([]map[string]any, 0, len(p.modalities))
		for id, mods := range p.modalities {
			data = append(data, map[string]any{
				"id":           id,
				"architecture": map[string]any{"input_modalities": mods},
			})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	})
	return mux
}

func newWebModelsTestServer(t *testing.T, proxy *webMockProxy) (*httptest.Server, *chat.Service, func()) {
	t.Helper()
	proxySrv := httptest.NewServer(proxy.handler())
	dir := t.TempDir()
	cfg := config.Default()
	cfg.StateDir = dir
	cfg.Models = config.ModelsConfig{
		SmartProxyURL: proxySrv.URL,
		DefaultShared: "medium",
		Providers:     []config.ModelProviderConfig{{ID: "local", Compat: llamaServerCompat}},
		Catalog: []config.ModelCatalogEntry{
			{
				Alias:       "medium",
				DisplayName: "Medium",
				Provider:    "local",
				ModelID:     "smart",
				Preset:      "medium",
				Kind:        "shared",
			},
			{
				Alias:       "smart-pi",
				DisplayName: "Smart-no-think",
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
		},
	}

	if proxy.configure != nil {
		proxy.configure(&cfg.Models)
	}

	st, err := store.Open(cfg.DBPath())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	hub := events.NewHub(64)
	chatSvc := chat.NewService(cfg, st, nil, hub)
	modelsMgr := models.NewManager(cfg.Models, models.Options{
		Hub:          hub,
		PollInterval: 15 * time.Millisecond,
	})
	chatSvc.SetModelsManager(modelsMgr)

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	srv := httptest.NewUnstartedServer(nil)
	agentCfg := agent.ManagerConfig{
		Binary:        exe,
		SessionsDir:   cfg.SessionsDir(),
		IdleTimeout:   5 * time.Minute,
		ShutdownGrace: 2 * time.Second,
		ExtraEnv: []string{
			fakepi.EnvHelperMode + "=1",
			"FAKE_PI_LOG=" + filepath.Join(dir, "fake-pi.log"),
		},
		OnEvent: chatSvc.HandleAgentEvent,
	}
	if proxy.agentBinary != "" {
		agentCfg.Binary = proxy.agentBinary
		agentCfg.ExtraEnv = []string{"HOME=" + dir}
		agentCfg.InternalURL = "http://" + srv.Listener.Addr().String()
		if agentCfg.Extensions, err = extensions.Materialize(filepath.Join(dir, "extensions")); err != nil {
			t.Fatal(err)
		}
	}
	mgr := agent.NewManager(agentCfg)
	chatSvc.SetAgentManager(mgr)
	proxy.agentLog = filepath.Join(dir, "fake-pi.log")

	api := httpapi.New(httpapi.Options{DevMember: "alice", Chat: chatSvc, Hub: hub, AgentCallbacks: mgr})
	ui, err := web.New(web.Options{Chat: chatSvc, Hub: hub})
	if err != nil {
		t.Fatalf("web.New: %v", err)
	}
	mux := http.NewServeMux()
	api.Register(mux)
	ui.Register(mux)
	srv.Config.Handler = api.Wrap(mux)
	srv.Start()

	cleanup := func() {
		srv.Close()
		chatSvc.Close()
		_ = mgr.Shutdown(context.Background())
		_ = st.Close()
		proxySrv.Close()
	}
	return srv, chatSvc, cleanup
}

func TestWebModelControlsThinkingVisibilityBannerAnd409Dialogs(t *testing.T) {
	proxy := newWebMockProxy() // Starts on smart-pi (text-only).
	srv, chatSvc, cleanup := newWebModelsTestServer(t, proxy)
	defer cleanup()

	conv, err := chatSvc.CreateConversation(context.Background(), "alice", "Model UI Test", "web")
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}

	// 1) Page renders model controls, hx-status:409, and the thinking levels.
	resp, err := http.Get(srv.URL + "/c/" + conv.ID)
	if err != nil {
		t.Fatalf("GET /c/%s: %v", conv.ID, err)
	}
	var pageBuf bytes.Buffer
	_, _ = pageBuf.ReadFrom(resp.Body)
	resp.Body.Close()
	html := pageBuf.String()

	if !strings.Contains(html, `id="model-controls"`) {
		t.Fatal("expected #model-controls in page HTML")
	}
	if !strings.Contains(html, `id="shared-model-banner"`) {
		t.Fatal("expected #shared-model-banner in page HTML")
	}
	if !strings.Contains(html, `id="confirm-dialog"`) {
		t.Fatal("expected #confirm-dialog in page HTML")
	}
	if !strings.Contains(html, `hx-status:409=`) {
		t.Fatal("expected hx-status:409 attribute on forms")
	}
	if !strings.Contains(html, "<h2>Thinking</h2>") || !strings.Contains(html, `aria-label="Model: Smart-no-think. Thinking: Medium"`) {
		t.Fatal("expected the thinking level and choices for the active model")
	}
	composer := html[strings.Index(html, `id="composer-form"`):]
	if !strings.Contains(composer, `id="model-controls"`) {
		t.Fatal("expected #model-controls inside the composer form")
	}
	for _, label := range []string{"Medium", "Smart-no-think", "Fast"} {
		if !strings.Contains(composer, ">"+label+"</button>") && !strings.Contains(composer, ">"+label+` <small data-variant="loaded">● Loaded</small></button>`) {
			t.Errorf("model menu lacks %s", label)
		}
	}

	// 2) Open /ui/events SSE stream before triggering swap to observe shared_model_status banner partials.
	sseCtx, sseCancel := context.WithCancel(context.Background())
	defer sseCancel()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, srv.URL+"/ui/events?conversation_id="+conv.ID, nil)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("GET /ui/events: %v", err)
	}
	defer sseResp.Body.Close()
	sseCh := make(chan string, 32)
	go func() {
		r := bufio.NewReader(sseResp.Body)
		var frame []string
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			trimmed := strings.TrimRight(line, "\r\n")
			if trimmed == "" {
				if len(frame) > 0 {
					sseCh <- strings.Join(frame, "\n")
					frame = nil
				}
				continue
			}
			if strings.HasPrefix(trimmed, "data: ") {
				frame = append(frame, strings.TrimPrefix(trimmed, "data: "))
			}
		}
	}()

	// 3) Upload an image attachment and try sending on text-only smart-pi -> 409 vision dialog.
	upReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/attachments", bytes.NewReader(makeTinyPNG(t)))
	upReq.Header.Set("Content-Type", "image/png")
	upResp, err := http.DefaultClient.Do(upReq)
	if err != nil {
		t.Fatalf("upload attachment: %v", err)
	}
	var att struct {
		ID string `json:"id"`
	}
	_ = json.NewDecoder(upResp.Body).Decode(&att)
	upResp.Body.Close()

	form := url.Values{
		"body":           {"Describe this image"},
		"attachment_ids": {att.ID},
	}
	postReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/ui/conversations/"+conv.ID+"/messages", strings.NewReader(form.Encode()))
	postReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	postReq.Header.Set("HX-Request", "true")
	postResp, err := http.DefaultClient.Do(postReq)
	if err != nil {
		t.Fatalf("POST /ui/messages: %v", err)
	}
	var visionBuf bytes.Buffer
	_, _ = visionBuf.ReadFrom(postResp.Body)
	postResp.Body.Close()
	if postResp.StatusCode != http.StatusConflict {
		t.Fatalf("vision mismatch status = %d, want 409", postResp.StatusCode)
	}
	visionHTML := visionBuf.String()
	if !strings.Contains(visionHTML, "Medium") || !strings.Contains(visionHTML, "Send without images") || !strings.Contains(visionHTML, att.ID) {
		t.Fatalf("unexpected vision 409 dialog HTML: %s", visionHTML)
	}

	// 4) Busy Shared Model switch via /ui/conversations/{id}/model -> 409 busy confirmation dialog.
	proxy.mu.Lock()
	proxy.slotsBusy = true
	proxy.mu.Unlock()

	modelForm := url.Values{"model": {"medium"}}
	mReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/ui/conversations/"+conv.ID+"/model", strings.NewReader(modelForm.Encode()))
	mReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	mReq.Header.Set("HX-Request", "true")
	mResp, err := http.DefaultClient.Do(mReq)
	if err != nil {
		t.Fatalf("POST /ui/model busy: %v", err)
	}
	var busyBuf bytes.Buffer
	_, _ = busyBuf.ReadFrom(mResp.Body)
	mResp.Body.Close()
	if mResp.StatusCode != http.StatusConflict {
		t.Fatalf("busy model switch status = %d, want 409", mResp.StatusCode)
	}
	busyHTML := busyBuf.String()
	if !strings.Contains(busyHTML, "The current model is busy. Switching now will interrupt it.") || !strings.Contains(busyHTML, `name="force" value="true"`) {
		t.Fatalf("unexpected busy 409 dialog HTML: %s", busyHTML)
	}

	// 5) Confirm force switch -> 200 OK, SSE emits Loading Medium banner partial and ready partial!
	forceForm := url.Values{"model": {"medium"}, "force": {"true"}}
	fReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/ui/conversations/"+conv.ID+"/model", strings.NewReader(forceForm.Encode()))
	fReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	fReq.Header.Set("HX-Request", "true")
	fResp, err := http.DefaultClient.Do(fReq)
	if err != nil {
		t.Fatalf("POST /ui/model force: %v", err)
	}
	fResp.Body.Close()
	if fResp.StatusCode != http.StatusOK {
		t.Fatalf("force model switch status = %d, want 200", fResp.StatusCode)
	}

	var sawLoadingBanner, sawReadyControls bool
	deadline := time.After(3 * time.Second)
	for !(sawLoadingBanner && sawReadyControls) {
		select {
		case data := <-sseCh:
			if strings.Contains(data, "Loading Medium") && strings.Contains(data, "#shared-model-banner") {
				sawLoadingBanner = true
			}
			if strings.Contains(data, "#model-controls") && strings.Contains(data, "<h2>Thinking</h2>") {
				sawReadyControls = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for SSE banner/controls (sawLoadingBanner=%v, sawReadyControls=%v)", sawLoadingBanner, sawReadyControls)
		}
	}

	// 6) Retry sending the exact same attachment_ids now that Medium is loaded -> 200 OK!
	retryReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/ui/conversations/"+conv.ID+"/messages", strings.NewReader(form.Encode()))
	retryReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	retryReq.Header.Set("HX-Request", "true")
	retryResp, err := http.DefaultClient.Do(retryReq)
	if err != nil {
		t.Fatalf("retry POST /ui/messages: %v", err)
	}
	retryResp.Body.Close()
	if retryResp.StatusCode != http.StatusOK {
		t.Fatalf("retry after switching to Medium status = %d, want 200", retryResp.StatusCode)
	}

	// 7) Switch back to text-only fast (per-Conversation), upload a new image, and use "Switch model and send" directly.
	fastForm := url.Values{"model": {"fast"}}
	fastReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/ui/conversations/"+conv.ID+"/model", strings.NewReader(fastForm.Encode()))
	fastReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	fastReq.Header.Set("HX-Request", "true")
	fastResp, err := http.DefaultClient.Do(fastReq)
	if err != nil {
		t.Fatalf("switch to fast: %v", err)
	}
	fastResp.Body.Close()

	upReq2, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/attachments", bytes.NewReader(makeTinyPNG(t)))
	upReq2.Header.Set("Content-Type", "image/png")
	upResp2, err := http.DefaultClient.Do(upReq2)
	if err != nil {
		t.Fatalf("upload attachment 2: %v", err)
	}
	var att2 struct {
		ID string `json:"id"`
	}
	_ = json.NewDecoder(upResp2.Body).Decode(&att2)
	upResp2.Body.Close()

	switchSendForm := url.Values{
		"switch_model":   {"medium"},
		"body":           {"Second photo"},
		"attachment_ids": {att2.ID},
	}
	ssReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/ui/conversations/"+conv.ID+"/messages", strings.NewReader(switchSendForm.Encode()))
	ssReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	ssReq.Header.Set("HX-Request", "true")
	ssResp, err := http.DefaultClient.Do(ssReq)
	if err != nil {
		t.Fatalf("switch_model + send: %v", err)
	}
	ssResp.Body.Close()
	if ssResp.StatusCode != http.StatusOK {
		t.Fatalf("switch_model + send status = %d, want 200", ssResp.StatusCode)
	}
}

func TestNewChatModelMenuRemembersTheChoice(t *testing.T) {
	srv, _, cleanup := newWebModelsTestServer(t, newWebMockProxy()) // smart-pi is loaded.
	defer cleanup()

	for _, tc := range []struct {
		name, query string
		want, not   []string
	}{
		{"another model", "model=fast&thinking=low", []string{"<span>Fast</span>", `aria-label="Model: Fast. Thinking: Low"`, `name="model" value="fast"`, `name="thinking" value="low"`, `data-variant="chosen"`}, nil},
		{"thinking switched off", "model=medium&thinking=off", []string{`aria-label="Model: Medium"`, `aria-current="true">Off</button>`, `name="thinking" value="off"`}, []string{"<small>"}},
		{"thinking switched on", "model=medium&thinking=high", []string{"<span>Medium</span>", "<small>High</small>", `name="model" value="medium"`, `name="thinking" value="high"`, "<h2>Thinking</h2>"}, nil},
		{"the loaded model", "model=smart-pi", []string{"<span>Smart-no-think</span>", `name="model" value=""`}, []string{`data-variant="chosen"`}},
		{"unknown values", "model=nope&thinking=nope", []string{"<span>Smart-no-think</span>", `name="model" value=""`, `name="thinking" value="medium"`}, nil},
	} {
		resp, err := http.Get(srv.URL + "/ui/new-chat/model?" + tc.query)
		if err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(resp.Body)
		resp.Body.Close()
		for _, s := range tc.want {
			if !strings.Contains(buf.String(), s) {
				t.Errorf("%s: response lacks %q:\n%s", tc.name, s, buf.String())
			}
		}
		for _, s := range tc.not {
			if strings.Contains(buf.String(), s) {
				t.Errorf("%s: response contains %q", tc.name, s)
			}
		}
	}
}
