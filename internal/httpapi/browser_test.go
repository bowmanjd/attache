package httpapi_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/bowmanjd/attache/internal/agent"
	"github.com/bowmanjd/attache/internal/agent/fakepi"
	"github.com/bowmanjd/attache/internal/auth"
	"github.com/bowmanjd/attache/internal/browser"
	"github.com/bowmanjd/attache/internal/chat"
	"github.com/bowmanjd/attache/internal/config"
	"github.com/bowmanjd/attache/internal/events"
	"github.com/bowmanjd/attache/internal/httpapi"
	"github.com/bowmanjd/attache/internal/localsocket"
	"github.com/bowmanjd/attache/internal/push"
	"github.com/bowmanjd/attache/internal/research"
	"github.com/bowmanjd/attache/internal/store"
	"github.com/bowmanjd/attache/internal/voice"
	"github.com/bowmanjd/attache/internal/worker"
)

// mockCamofox implements Camofox v1.19.0 REST endpoints for deterministic tests.
type mockCamofox struct {
	mu           sync.Mutex
	accessKey    string
	expectedUser string
	nextTabSeq   int
	tabs         map[string]*mockCamofoxTab
	pngBytes     []byte

	snapshotPollsUntilMatch int
	snapshotMatchText       string
	evaluateSupported       bool
	evaluateMatchAfter      int
	evaluateCalls           int

	screenshotCalls     int
	frontCalls          []string
	frontStatus         int
	frontActivateOrder  []string
	activateCalls       []string
	keepAliveCalls      []string
	storageStateCalls   []string
	selectPayloads      []map[string]any
	waitPayloads        []map[string]any
	clickPayloads       []map[string]any
	typePayloads        []map[string]any
	pressPayloads       []map[string]any
	scrollPayloads      []map[string]any
	backCalls           []string
	createTabPayloads   []map[string]any
	navigatePayloads    []map[string]any
	closeTabCalls       []string
	unauthorizedAttempt int
}

type mockCamofoxTab struct {
	TabID      string `json:"tabId"`
	TargetID   string `json:"targetId"`
	URL        string `json:"url"`
	Title      string `json:"title"`
	ListItemID string `json:"listItemId"`
	UserID     string `json:"-"`
	Snapshot   string `json:"-"`
	SnapCount  int    `json:"-"`
}

func newMockCamofox(accessKey, expectedUser string) *mockCamofox {
	// Valid 1x1 PNG header + bytes so raw PNG verification is concrete.
	pngBytes := []byte{
		0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a,
		0x00, 0x00, 0x00, 0x0d, 'I', 'H', 'D', 'R',
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x02, 0x00, 0x00, 0x00, 0x90, 0x77, 0x53, 0xde,
	}
	return &mockCamofox{
		accessKey:    accessKey,
		expectedUser: expectedUser,
		tabs:         make(map[string]*mockCamofoxTab),
		pngBytes:     pngBytes,
	}
}

func (m *mockCamofox) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" && r.Method == http.MethodGet {
			writeMockJSON(w, http.StatusOK, map[string]any{"ok": true, "browserRunning": true})
			return
		}

		if m.accessKey != "" && r.Header.Get("Authorization") != "Bearer "+m.accessKey {
			m.mu.Lock()
			m.unauthorizedAttempt++
			m.mu.Unlock()
			writeMockJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
			return
		}

		path := r.URL.Path
		switch {
		case r.Method == http.MethodPost && path == "/tabs":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			userID, _ := body["userId"].(string)
			sessionKey, _ := body["sessionKey"].(string)
			urlStr, _ := body["url"].(string)
			if urlStr == "" {
				urlStr = "about:blank"
			}
			m.mu.Lock()
			m.createTabPayloads = append(m.createTabPayloads, body)
			m.nextTabSeq++
			tabID := fmt.Sprintf("tab-%d", m.nextTabSeq)
			m.tabs[tabID] = &mockCamofoxTab{
				TabID:      tabID,
				TargetID:   tabID,
				URL:        urlStr,
				Title:      "Page " + urlStr,
				ListItemID: sessionKey,
				UserID:     userID,
				Snapshot:   fmt.Sprintf("- heading %q [e1]\n- textbox \"Search\" [e2]\n- button \"Go\" [e3]", urlStr),
			}
			m.mu.Unlock()
			writeMockJSON(w, http.StatusOK, map[string]any{
				"tabId":        tabID,
				"url":          urlStr,
				"httpStatus":   200,
				"navigationOk": true,
			})
			return

		case r.Method == http.MethodGet && path == "/tabs":
			userID := r.URL.Query().Get("userId")
			m.mu.Lock()
			list := make([]mockCamofoxTab, 0, len(m.tabs))
			for _, tab := range m.tabs {
				if userID == "" || tab.UserID == userID {
					list = append(list, *tab)
				}
			}
			m.mu.Unlock()
			writeMockJSON(w, http.StatusOK, map[string]any{
				"running": true,
				"tabs":    list,
			})
			return

		case strings.HasPrefix(path, "/sessions/") && strings.HasSuffix(path, "/front") && r.Method == http.MethodPost:
			userID := strings.TrimSuffix(strings.TrimPrefix(path, "/sessions/"), "/front")
			m.mu.Lock()
			m.frontCalls = append(m.frontCalls, userID)
			m.frontActivateOrder = append(m.frontActivateOrder, "front:"+userID)
			status := m.frontStatus
			m.mu.Unlock()
			if status != 0 {
				writeMockJSON(w, status, map[string]any{"error": "front unsupported"})
				return
			}
			writeMockJSON(w, http.StatusOK, map[string]any{"ok": true})
			return

		case strings.HasPrefix(path, "/sessions/") && strings.HasSuffix(path, "/storage_state") && r.Method == http.MethodGet:
			userID := strings.TrimSuffix(strings.TrimPrefix(path, "/sessions/"), "/storage_state")
			m.mu.Lock()
			m.storageStateCalls = append(m.storageStateCalls, userID)
			m.mu.Unlock()
			writeMockJSON(w, http.StatusOK, map[string]any{
				"cookies": []map[string]any{{"name": "sid", "value": "secret-cookie-value"}},
				"origins": []any{},
			})
			return

		case strings.HasPrefix(path, "/tabs/"):
			rest := strings.TrimPrefix(path, "/tabs/")
			parts := strings.Split(rest, "/")
			tabID := parts[0]

			if len(parts) == 1 && r.Method == http.MethodDelete {
				m.mu.Lock()
				_, exists := m.tabs[tabID]
				if exists {
					delete(m.tabs, tabID)
					m.closeTabCalls = append(m.closeTabCalls, tabID)
				}
				m.mu.Unlock()
				if !exists {
					writeMockJSON(w, http.StatusNotFound, map[string]any{"error": "tab not found"})
					return
				}
				writeMockJSON(w, http.StatusOK, map[string]any{"ok": true})
				return
			}

			if len(parts) != 2 {
				writeMockJSON(w, http.StatusNotFound, map[string]any{"error": "unknown route"})
				return
			}
			action := parts[1]

			m.mu.Lock()
			tab, exists := m.tabs[tabID]
			m.mu.Unlock()
			if !exists && action != "navigate" {
				writeMockJSON(w, http.StatusNotFound, map[string]any{"error": "tab not found"})
				return
			}

			switch action {
			case "navigate":
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				urlStr, _ := body["url"].(string)
				userID, _ := body["userId"].(string)
				sessionKey, _ := body["sessionKey"].(string)
				m.mu.Lock()
				m.navigatePayloads = append(m.navigatePayloads, body)
				if !exists {
					tab = &mockCamofoxTab{
						TabID:      tabID,
						TargetID:   tabID,
						ListItemID: sessionKey,
						UserID:     userID,
					}
					m.tabs[tabID] = tab
				}
				tab.URL = urlStr
				tab.Title = "Page " + urlStr
				tab.Snapshot = fmt.Sprintf("- heading %q [e1]\n- button \"Continue\" [e2]", urlStr)
				m.mu.Unlock()
				writeMockJSON(w, http.StatusOK, map[string]any{
					"ok":           true,
					"tabId":        tabID,
					"url":          urlStr,
					"httpStatus":   200,
					"navigationOk": true,
				})
				return

			case "snapshot":
				m.mu.Lock()
				tab.SnapCount++
				snap := tab.Snapshot
				if m.snapshotMatchText != "" && tab.SnapCount >= m.snapshotPollsUntilMatch {
					snap = snap + "\n- text " + m.snapshotMatchText
				}
				urlStr := tab.URL
				m.mu.Unlock()
				writeMockJSON(w, http.StatusOK, map[string]any{
					"url":        urlStr,
					"snapshot":   snap,
					"refsCount":  3,
					"truncated":  false,
					"totalChars": len(snap),
					"hasMore":    false,
					"nextOffset": 0,
				})
				return

			case "click":
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				m.mu.Lock()
				m.clickPayloads = append(m.clickPayloads, body)
				m.mu.Unlock()
				writeMockJSON(w, http.StatusOK, map[string]any{"ok": true})
				return

			case "type":
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				m.mu.Lock()
				m.typePayloads = append(m.typePayloads, body)
				m.mu.Unlock()
				writeMockJSON(w, http.StatusOK, map[string]any{"ok": true})
				return

			case "press":
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				m.mu.Lock()
				m.pressPayloads = append(m.pressPayloads, body)
				m.mu.Unlock()
				writeMockJSON(w, http.StatusOK, map[string]any{"ok": true})
				return

			case "select":
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				m.mu.Lock()
				m.selectPayloads = append(m.selectPayloads, body)
				m.mu.Unlock()
				// Camofox v1.19.0 strictly requires "option" (non-empty string), NOT "value".
				opt, _ := body["option"].(string)
				if strings.TrimSpace(opt) == "" {
					writeMockJSON(w, http.StatusBadRequest, map[string]any{"error": "option is required"})
					return
				}
				if _, hasValue := body["value"]; hasValue {
					writeMockJSON(w, http.StatusBadRequest, map[string]any{"error": "unexpected value field"})
					return
				}
				writeMockJSON(w, http.StatusOK, map[string]any{"ok": true})
				return

			case "scroll":
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				m.mu.Lock()
				m.scrollPayloads = append(m.scrollPayloads, body)
				m.mu.Unlock()
				writeMockJSON(w, http.StatusOK, map[string]any{"ok": true})
				return

			case "back":
				m.mu.Lock()
				m.backCalls = append(m.backCalls, tabID)
				tab.URL = "https://example.test/previous"
				u := tab.URL
				m.mu.Unlock()
				writeMockJSON(w, http.StatusOK, map[string]any{"ok": true, "url": u})
				return

			case "wait":
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				m.mu.Lock()
				m.waitPayloads = append(m.waitPayloads, body)
				m.mu.Unlock()
				writeMockJSON(w, http.StatusOK, map[string]any{"ok": true, "ready": true})
				return

			case "evaluate":
				m.mu.Lock()
				supported := m.evaluateSupported
				m.evaluateCalls++
				calls := m.evaluateCalls
				matchAfter := m.evaluateMatchAfter
				m.mu.Unlock()
				if !supported {
					writeMockJSON(w, http.StatusNotFound, map[string]any{"error": "evaluate disabled"})
					return
				}
				matched := matchAfter <= 0 || calls >= matchAfter
				writeMockJSON(w, http.StatusOK, map[string]any{"ok": true, "result": matched})
				return

			case "screenshot":
				m.mu.Lock()
				m.screenshotCalls++
				data := append([]byte(nil), m.pngBytes...)
				m.mu.Unlock()
				// Verified v1.19.0 behavior: raw image/png binary bytes (NOT JSON).
				w.Header().Set("Content-Type", "image/png")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(data)
				return

			case "activate":
				m.mu.Lock()
				m.activateCalls = append(m.activateCalls, tabID)
				m.frontActivateOrder = append(m.frontActivateOrder, "activate:"+tabID)
				m.mu.Unlock()
				writeMockJSON(w, http.StatusOK, map[string]any{"ok": true, "tabId": tabID})
				return

			case "downloads":
				if r.URL.Query().Get("consume") != "" {
					writeMockJSON(w, http.StatusBadRequest, map[string]any{"error": "keep-alive must not pass consume"})
					return
				}
				m.mu.Lock()
				m.keepAliveCalls = append(m.keepAliveCalls, tabID)
				m.mu.Unlock()
				writeMockJSON(w, http.StatusOK, map[string]any{"downloads": []any{}})
				return
			}
		}

		writeMockJSON(w, http.StatusNotFound, map[string]any{"error": "unhandled route " + r.Method + " " + path})
	})
}

func writeMockJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

type browserTestEnv struct {
	api           *httpapi.Server
	cfg           *config.Config
	scripts       http.Handler
	server        *httptest.Server
	auth          *auth.Service
	store         *store.Store
	hub           *events.Hub
	agent         *agent.Manager
	chat          *chat.Service
	push          *push.Service
	browser       *browser.Service
	voice         *voice.Service
	proxy         *mockSmartProxy
	proxySrv      *httptest.Server
	aliceCamofox  *mockCamofox
	aliceCamoSrv  *httptest.Server
	bobCamofox    *mockCamofox
	bobCamoSrv    *httptest.Server
	houseCamofox  *mockCamofox
	houseCamoSrv  *httptest.Server
	haSrv         *httptest.Server
	pushSrv       *httptest.Server
	aliceSecret   string
	bobSecret     string
	charlieSecret string
	haSecret      string
	envOutPath    string

	annMu         sync.Mutex
	announcements []recordedAnnouncement
	announceCh    chan recordedAnnouncement

	pushMu      sync.Mutex
	pushBatches map[string]int
	pushCh      chan string
}

type browserTestOpts struct {
	driveExpiry    time.Duration
	keepAlive      time.Duration
	aliceVNCSocket string
	bobVNCTCPAddr  string
}

func newBrowserTestEnv(t *testing.T, opts browserTestOpts) *browserTestEnv {
	t.Helper()

	accessKey := "camofox-secret-key-xyz"
	t.Setenv("CAMOFOX_ACCESS_KEY", accessKey)

	env := &browserTestEnv{
		proxy:        newMockSmartProxy(),
		aliceCamofox: newMockCamofox(accessKey, "uid-alice"),
		bobCamofox:   newMockCamofox(accessKey, "uid-bob"),
		houseCamofox: newMockCamofox(accessKey, "uid-household"),
		haSecret:     "ha-browser-test-secret",
		announceCh:   make(chan recordedAnnouncement, 16),
		pushBatches:  make(map[string]int),
		pushCh:       make(chan string, 16),
	}
	env.proxy.target = "medium"
	env.proxy.candidates = map[string]string{
		"medium":   "loaded",
		"smart-pi": "unloaded",
	}

	env.proxySrv = httptest.NewServer(env.proxy.handler())
	env.aliceCamoSrv = httptest.NewServer(env.aliceCamofox.handler())
	env.bobCamoSrv = httptest.NewServer(env.bobCamofox.handler())
	env.houseCamoSrv = httptest.NewServer(env.houseCamofox.handler())

	env.haSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			EntityID    string `json:"entity_id"`
			Message     string `json:"message"`
			Preannounce bool   `json:"preannounce"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		rec := recordedAnnouncement{
			EntityID:    body.EntityID,
			Message:     body.Message,
			Preannounce: body.Preannounce,
			Query:       r.URL.RawQuery,
			ReceivedAt:  time.Now(),
		}
		env.annMu.Lock()
		env.announcements = append(env.announcements, rec)
		env.annMu.Unlock()
		env.announceCh <- rec
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`[]`))
	}))

	env.pushSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		deviceKey := strings.TrimPrefix(r.URL.Path, "/push/")
		env.pushMu.Lock()
		env.pushBatches[deviceKey]++
		env.pushMu.Unlock()
		env.pushCh <- deviceKey
		w.WriteHeader(http.StatusCreated)
	}))

	dir := t.TempDir()
	env.envOutPath = filepath.Join(dir, "pi-env.txt")

	driveExpiry := opts.driveExpiry
	if driveExpiry <= 0 {
		driveExpiry = 200 * time.Millisecond
	}
	keepAlive := opts.keepAlive
	if keepAlive <= 0 {
		keepAlive = 50 * time.Millisecond
	}

	visionTrue := true
	visionFalse := false
	cfg := config.Default()
	cfg.StateDir = dir
	cfg.Members.Names = []string{"alice", "bob", "charlie"}
	cfg.HomeAssistant.URL = env.haSrv.URL
	cfg.Voice.DefaultSatelliteID = "assist_satellite.kitchen_default"
	cfg.Models = config.ModelsConfig{
		SmartProxyURL: env.proxySrv.URL,
		DefaultShared: "medium",
		Catalog: []config.ModelCatalogEntry{
			{
				Alias:          "medium",
				DisplayName:    "Medium Vision",
				Provider:       "local",
				ModelID:        "smart",
				Preset:         "medium",
				Kind:           "shared",
				SupportsImages: &visionTrue,
			},
			{
				Alias:          "smart-pi",
				DisplayName:    "Coding Text-Only",
				Provider:       "local",
				ModelID:        "smart",
				Preset:         "smart-pi",
				Kind:           "shared",
				SupportsImages: &visionFalse,
			},
			{
				Alias:          "fast",
				DisplayName:    "Fast Text-Only",
				Provider:       "local",
				ModelID:        "fast",
				Kind:           "conversation",
				SupportsImages: &visionFalse,
			},
		},
	}
	cfg.Browser = config.BrowserConfig{
		AccessKeyEnv:          "CAMOFOX_ACCESS_KEY",
		DriveDisconnectExpiry: config.Duration{Duration: driveExpiry},
		KeepAliveInterval:     config.Duration{Duration: keepAlive},
		Profiles: map[string]config.BrowserProfileConfig{
			"alice": {
				RestURL:   env.aliceCamoSrv.URL,
				VNCSocket: opts.aliceVNCSocket,
				UserID:    "uid-alice",
			},
			"bob": {
				RestURL:    env.bobCamoSrv.URL,
				VNCTCPAddr: opts.bobVNCTCPAddr,
				UserID:     "uid-bob",
			},
			"household": {
				RestURL: env.houseCamoSrv.URL,
				UserID:  "uid-household",
			},
		},
	}

	st, err := store.Open(cfg.DBPath())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	env.store = st

	roster, err := config.NewStaticMemberRoster([]string{"alice", "bob", "charlie"})
	if err != nil {
		t.Fatalf("NewStaticMemberRoster: %v", err)
	}

	t.Setenv("ATTACHE_HA_VOICE_TOKEN", env.haSecret)
	authSvc, err := auth.New(context.Background(), auth.Options{
		Config: cfg,
		Store:  st,
		Roster: roster,
	})
	if err != nil {
		t.Fatalf("auth.New: %v", err)
	}
	env.auth = authSvc
	_, env.aliceSecret, err = authSvc.CreateMemberToken(context.Background(), "alice", "alice-cli")
	if err != nil {
		t.Fatal(err)
	}
	_, env.bobSecret, err = authSvc.CreateMemberToken(context.Background(), "bob", "bob-cli")
	if err != nil {
		t.Fatal(err)
	}
	_, env.charlieSecret, err = authSvc.CreateMemberToken(context.Background(), "charlie", "charlie-cli")
	if err != nil {
		t.Fatal(err)
	}

	env.hub = events.NewHub(256)
	pushSvc, err := push.New(context.Background(), push.Options{
		Store:      st,
		Hub:        env.hub,
		HTTPClient: env.pushSrv.Client(),
	})
	if err != nil {
		t.Fatalf("push.New: %v", err)
	}
	env.push = pushSvc

	env.chat = chat.NewService(cfg, st, nil, env.hub)
	env.chat.SetRoster(roster)
	env.chat.SetPushService(pushSvc)

	announcer := voice.NewAnnouncer(voice.AnnouncerConfig{
		HomeAssistantURL:   env.haSrv.URL,
		DefaultSatelliteID: cfg.Voice.DefaultSatelliteID,
		HTTPClient:         env.haSrv.Client(),
	})
	env.voice = voice.NewService(voice.ServiceOptions{
		Config:         cfg,
		Store:          st,
		Chat:           env.chat,
		Hub:            env.hub,
		Announcer:      announcer,
		ModelSwapDelay: 10 * time.Millisecond,
	})

	env.browser = browser.NewService(browser.Options{
		Config:                cfg,
		Roster:                roster,
		Store:                 st,
		Chat:                  env.chat,
		Hub:                   env.hub,
		Announcer:             announcer,
		DriveDisconnectExpiry: driveExpiry,
		KeepAliveInterval:     keepAlive,
		TextPollInterval:      15 * time.Millisecond,
	})

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	// Start HTTP server with a late-bound mux so InternalURL is known before agent.Manager spawns fake pi.
	mux := http.NewServeMux()
	srv := httptest.NewUnstartedServer(nil)
	srv.Start()
	env.server = srv

	// Socket paths have a short length limit, which t.TempDir can exceed.
	socketsDir, err := os.MkdirTemp("", "browser")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(socketsDir) })

	env.agent = agent.NewManager(agent.ManagerConfig{
		Binary:        exe,
		SessionsDir:   cfg.SessionsDir(),
		SocketsDir:    socketsDir,
		InternalURL:   srv.URL,
		IdleTimeout:   5 * time.Minute,
		ShutdownGrace: 500 * time.Millisecond,
		ExtraEnv: []string{
			fakepi.EnvHelperMode + "=1",
			"FAKE_PI_ENV_OUT=" + env.envOutPath,
		},
		OnEvent: env.chat.HandleAgentEvent,
	})
	env.chat.SetAgentManager(env.agent)

	researchSvc := research.New(research.Options{Config: cfg, Roster: roster, Store: st, Chat: env.chat})
	t.Cleanup(researchSvc.Close)

	api := httpapi.New(httpapi.Options{
		Research:       researchSvc,
		Auth:           authSvc,
		Chat:           env.chat,
		Hub:            env.hub,
		Push:           env.push,
		Voice:          env.voice,
		Browser:        env.browser,
		Worker:         worker.New(worker.Options{Config: cfg, Agent: env.agent, Chat: env.chat}),
		AgentCallbacks: env.agent,
	})
	env.agent.SetCommandHandler(api.ServeAgentCommand)
	env.scripts = api.ScriptCommands()
	env.api, env.cfg = api, cfg
	api.Register(mux)
	srv.Config.Handler = api.Wrap(mux)

	t.Cleanup(func() {
		env.browser.Close()
		env.voice.Close()
		announcer.Close()
		env.hub.Close()
		env.chat.Close()
		_ = env.agent.Shutdown(context.Background())
		env.server.Close()
		env.proxySrv.Close()
		env.aliceCamoSrv.Close()
		env.bobCamoSrv.Close()
		env.houseCamoSrv.Close()
		env.haSrv.Close()
		env.pushSrv.Close()
		_ = env.store.Close()
	})

	return env
}

func (e *browserTestEnv) doJSON(t *testing.T, method, path, bearer string, body any) (int, map[string]any) {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, e.server.URL+path, r)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	if len(bytes.TrimSpace(raw)) > 0 {
		_ = json.Unmarshal(raw, &out)
	}
	return resp.StatusCode, out
}

// browse sends a browser command as a worker's shell does.
func (e *browserTestEnv) browse(t *testing.T, action, socket string, body any) (int, map[string]any) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := localsocket.Client(socket, 0).Post("http://attache/browser/"+action, "application/json", bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("browser %s: %v", action, err)
	}
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("browser %s: %v", action, err)
	}
	return resp.StatusCode, out
}

// workerSocket opens a socket like the one of a worker for a Conversation of owner.
func (e *browserTestEnv) workerSocket(t *testing.T, convID, owner string, askedPerson func(string)) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "worker")
	if err != nil {
		t.Fatal(err)
	}
	commands := e.api.WorkerBrowserCommands(askedPerson)
	scope := agent.CallbackScope{ConversationID: convID, Owner: owner, BrowserProfile: owner, Origin: "web"}
	socket := filepath.Join(dir, "w.sock")
	srv, err := localsocket.Listen(socket, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { commands(w, r, scope) }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = srv.Close()
		_ = os.RemoveAll(dir)
	})
	return socket
}

// startConvAndGetSocket starts a Conversation with a running agent process, and
// returns its ID and the socket of a worker for it.
func (e *browserTestEnv) startConvAndGetSocket(t *testing.T, ownerSecret, prompt string) (string, string) {
	t.Helper()
	status, conv := e.doJSON(t, http.MethodPost, "/api/v1/conversations", ownerSecret, map[string]any{
		"title": "Browser Session",
	})
	if status != http.StatusCreated {
		t.Fatalf("create conversation status = %d, body = %v", status, conv)
	}
	convID := conv["id"].(string)

	status, msgResp := e.doJSON(t, http.MethodPost, "/api/v1/conversations/"+convID+"/messages", ownerSecret, map[string]any{
		"body": prompt,
	})
	if status != http.StatusCreated {
		t.Fatalf("post message status = %d, body = %v", status, msgResp)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if socket, ok := e.agent.SocketForTest(convID); ok && socket != "" {
			return convID, e.workerSocket(t, convID, conv["owner"].(string), func(string) {})
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for the agent process of %s", convID)
	return "", ""
}

func TestBrowserCommandsAndTabIsolation(t *testing.T) {
	env := newBrowserTestEnv(t, browserTestOpts{})

	convID, socket1 := env.startConvAndGetSocket(t, env.aliceSecret, "Start browser test")

	// Verify CAMOFOX_ACCESS_KEY was stripped from the spawned pi child process environment.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if raw, err := os.ReadFile(env.envOutPath); err == nil && len(raw) > 0 {
			if strings.Contains(string(raw), "CAMOFOX_ACCESS_KEY") || strings.Contains(string(raw), "camofox-secret-key-xyz") {
				t.Fatalf("CAMOFOX_ACCESS_KEY leaked into pi child environment:\n%s", string(raw))
			}
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	// 1. open auto-creates a tab with sessionKey = conversation_id.
	status, nav := env.browse(t, "open", socket1, map[string]any{
		"url": "https://example.test/start",
	})
	if status != http.StatusOK {
		t.Fatalf("navigate status = %d, body = %v", status, nav)
	}
	tab1, _ := nav["tab_id"].(string)
	if tab1 == "" {
		t.Fatalf("expected tab_id from navigate, got %v", nav)
	}
	env.aliceCamofox.mu.Lock()
	if len(env.aliceCamofox.createTabPayloads) != 1 {
		t.Fatalf("expected 1 POST /tabs call, got %d", len(env.aliceCamofox.createTabPayloads))
	}
	if gotSK := env.aliceCamofox.createTabPayloads[0]["sessionKey"]; gotSK != convID {
		t.Fatalf("sessionKey = %v, want %q", gotSK, convID)
	}
	if gotUID := env.aliceCamofox.createTabPayloads[0]["userId"]; gotUID != "uid-alice" {
		t.Fatalf("userId = %v, want uid-alice", gotUID)
	}
	env.aliceCamofox.mu.Unlock()

	// 2. snapshot defaults to the Conversation's active tab.
	status, snap := env.browse(t, "snapshot", socket1, map[string]any{})
	if status != http.StatusOK || !strings.Contains(fmt.Sprint(snap["snapshot"]), "https://example.test/start") {
		t.Fatalf("snapshot status = %d, body = %v", status, snap)
	}

	// 3. click, type, press, scroll, back.
	if st, body := env.browse(t, "click", socket1, map[string]any{"ref": "e3"}); st != http.StatusOK {
		t.Fatalf("click status = %d, body = %v", st, body)
	}
	if st, body := env.browse(t, "type", socket1, map[string]any{"ref": "e2", "text": "hello"}); st != http.StatusOK {
		t.Fatalf("type status = %d, body = %v", st, body)
	}
	if st, body := env.browse(t, "press", socket1, map[string]any{"key": "Enter"}); st != http.StatusOK {
		t.Fatalf("press status = %d, body = %v", st, body)
	}
	if st, body := env.browse(t, "scroll", socket1, map[string]any{"direction": "down", "amount": 300}); st != http.StatusOK {
		t.Fatalf("scroll status = %d, body = %v", st, body)
	}
	if st, body := env.browse(t, "back", socket1, map[string]any{}); st != http.StatusOK || body["url"] != "https://example.test/previous" {
		t.Fatalf("back status = %d, body = %v", st, body)
	}

	// 4. select maps "value" -> Camofox "option".
	if st, body := env.browse(t, "select", socket1, map[string]any{"ref": "e4", "value": "monthly"}); st != http.StatusOK {
		t.Fatalf("select status = %d, body = %v", st, body)
	}
	env.aliceCamofox.mu.Lock()
	if len(env.aliceCamofox.selectPayloads) != 1 || env.aliceCamofox.selectPayloads[0]["option"] != "monthly" {
		t.Fatalf("expected Camofox select payload option=monthly, got %+v", env.aliceCamofox.selectPayloads)
	}
	env.aliceCamofox.mu.Unlock()

	// 5. wait for the page, and for a text on it.
	if st, body := env.browse(t, "wait", socket1, map[string]any{"ms": 20}); st != http.StatusOK {
		t.Fatalf("wait ms status = %d, body = %v", st, body)
	}
	env.aliceCamofox.mu.Lock()
	env.aliceCamofox.snapshotPollsUntilMatch = 2
	env.aliceCamofox.snapshotMatchText = "Dashboard Ready"
	env.aliceCamofox.mu.Unlock()
	if st, body := env.browse(t, "wait", socket1, map[string]any{"text": "Dashboard Ready", "ms": 1000}); st != http.StatusOK || body["ready"] != true {
		t.Fatalf("wait selector status = %d, body = %v", st, body)
	}

	// 6. screenshot on vision-capable active model reads raw image/png bytes and returns base64.
	st, shot := env.browse(t, "screenshot", socket1, map[string]any{})
	if st != http.StatusOK {
		t.Fatalf("screenshot (vision model) status = %d, body = %v", st, shot)
	}
	rawDecoded, err := base64.StdEncoding.DecodeString(fmt.Sprint(shot["data"]))
	if err != nil || !bytes.Equal(rawDecoded, env.aliceCamofox.pngBytes) {
		t.Fatalf("screenshot decoded bytes mismatch (err=%v, len=%d)", err, len(rawDecoded))
	}
	if shot["mime_type"] != "image/png" {
		t.Fatalf("screenshot mime_type = %v, want image/png", shot["mime_type"])
	}

	if shot["warning"] != nil {
		t.Fatalf("warning for a model that reads images: %v", shot["warning"])
	}

	// 7. With a text-only model the picture is still saved, with a warning.
	swStatus, swBody := env.doJSON(t, http.MethodPut, "/api/v1/conversations/"+convID+"/model", env.aliceSecret, map[string]any{
		"model": "fast",
	})
	if swStatus != http.StatusOK {
		t.Fatalf("switch model to fast status = %d, body = %v", swStatus, swBody)
	}
	st, shot = env.browse(t, "screenshot", socket1, map[string]any{})
	if st != http.StatusOK || shot["data"] == "" || !strings.Contains(fmt.Sprint(shot["warning"]), "Fast Text-Only") {
		t.Fatalf("screenshot (text-only model) status = %d, warning = %v", st, shot["warning"])
	}

	// 8. tabs list/open/activate/close scoped strictly to Conversation's tab group.
	conv2ID, socket2 := env.startConvAndGetSocket(t, env.aliceSecret, "Second conversation")
	st, nav2 := env.browse(t, "open", socket2, map[string]any{
		"url": "https://other.test/page",
	})
	if st != http.StatusOK {
		t.Fatalf("conv2 navigate status = %d, body = %v", st, nav2)
	}
	conv2Tab := nav2["tab_id"].(string)

	// Open a second tab in conv1.
	st, opened := env.browse(t, "tabs", socket1, map[string]any{
		"action": "open",
		"url":    "https://example.test/second",
	})
	if st != http.StatusOK {
		t.Fatalf("tabs open status = %d, body = %v", st, opened)
	}
	tab2 := opened["tab_id"].(string)

	// Listing tabs in conv1 returns only conv1's 2 tabs, never conv2's tab.
	st, listed := env.browse(t, "tabs", socket1, map[string]any{
		"action": "list",
	})
	if st != http.StatusOK {
		t.Fatalf("tabs list status = %d, body = %v", st, listed)
	}
	tabsArr, _ := listed["tabs"].([]any)
	if len(tabsArr) != 2 {
		t.Fatalf("conv1 tabs count = %d (%v), want 2", len(tabsArr), tabsArr)
	}
	for _, rawTab := range tabsArr {
		tm := rawTab.(map[string]any)
		if tm["tab_id"] == conv2Tab {
			t.Fatalf("conv1 tabs list leaked conv2 tab %s", conv2Tab)
		}
	}

	// conv1 cannot activate or close conv2's tab.
	st, _ = env.browse(t, "tabs", socket1, map[string]any{
		"action": "activate",
		"tab_id": conv2Tab,
	})
	if st != http.StatusForbidden && st != http.StatusNotFound {
		t.Fatalf("activating another conversation's tab status = %d, want 403 or 404", st)
	}
	_ = conv2ID

	// Activate tab1, then close tab2.
	if st, body := env.browse(t, "tabs", socket1, map[string]any{"action": "activate", "tab_id": tab1}); st != http.StatusOK {
		t.Fatalf("tabs activate status = %d, body = %v", st, body)
	}
	if st, body := env.browse(t, "tabs", socket1, map[string]any{"action": "close", "tab_id": tab2}); st != http.StatusOK {
		t.Fatalf("tabs close status = %d, body = %v", st, body)
	}
}

func TestBrowserDrivingLockKeepAliveStorageStateAndResume(t *testing.T) {
	env := newBrowserTestEnv(t, browserTestOpts{
		driveExpiry: 5 * time.Second,
		keepAlive:   25 * time.Millisecond,
	})

	// Create Alice's group Conversation with Bob as a Participant, and a second Alice Conversation, plus Bob's own Conversation.
	status, conv1 := env.doJSON(t, http.MethodPost, "/api/v1/conversations", env.aliceSecret, map[string]any{
		"title":        "Alice Group",
		"participants": []string{"bob"},
	})
	if status != http.StatusCreated {
		t.Fatalf("create conv1 status = %d, body = %v", status, conv1)
	}
	conv1ID := conv1["id"].(string)

	// Trigger fake pi in conv1 and navigate so conv1 has an active tab.
	status, _ = env.doJSON(t, http.MethodPost, "/api/v1/conversations/"+conv1ID+"/messages", env.aliceSecret, map[string]any{
		"body": "@atty open portal",
	})
	if status != http.StatusCreated {
		t.Fatalf("post conv1 msg status = %d", status)
	}
	var aliceSocket1 string
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if socket, ok := env.agent.SocketForTest(conv1ID); ok && socket != "" {
			aliceSocket1 = env.workerSocket(t, conv1ID, "alice", func(string) {})
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if aliceSocket1 == "" {
		t.Fatal("timed out waiting for conv1 agent token")
	}

	st, nav1 := env.browse(t, "open", aliceSocket1, map[string]any{"url": "https://bank.test/login"})
	if st != http.StatusOK {
		t.Fatalf("navigate conv1 status = %d, body = %v", st, nav1)
	}
	tab1 := nav1["tab_id"].(string)

	// Second Conversation owned by Alice (shares Alice's Browser Profile) + Conversation owned by Bob.
	_, aliceSocket2 := env.startConvAndGetSocket(t, env.aliceSecret, "Alice second conversation")
	_, bobSocket := env.startConvAndGetSocket(t, env.bobSecret, "Bob conversation")

	// Profile access checks: Alice (owner), Bob (Participant in Alice's conv), household allowed; Charlie forbidden; unknown 404.
	if st, _ := env.doJSON(t, http.MethodGet, "/api/v1/browser/alice/status", env.aliceSecret, nil); st != http.StatusOK {
		t.Fatalf("alice own status = %d, want 200", st)
	}
	if st, _ := env.doJSON(t, http.MethodGet, "/api/v1/browser/alice/status?conversation_id="+conv1ID, env.bobSecret, nil); st != http.StatusOK {
		t.Fatalf("bob participant status = %d, want 200", st)
	}
	if st, _ := env.doJSON(t, http.MethodGet, "/api/v1/browser/household/status", env.charlieSecret, nil); st != http.StatusOK {
		t.Fatalf("charlie household status = %d, want 200", st)
	}
	if st, _ := env.doJSON(t, http.MethodGet, "/api/v1/browser/alice/status", env.charlieSecret, nil); st != http.StatusForbidden {
		t.Fatalf("charlie non-participant status = %d, want 403", st)
	}
	if st, _ := env.doJSON(t, http.MethodGet, "/api/v1/browser/nonexistent/status", env.aliceSecret, nil); st != http.StatusNotFound {
		t.Fatalf("unknown profile status = %d, want 404", st)
	}

	// Subscribe to SSE events to observe browser_status broadcasts.
	sseSub := env.hub.Subscribe(context.Background(), "alice", events.SubscribeOptions{ConversationID: conv1ID})
	defer sseSub.Close()

	// Bob (Participant in Alice's group Conversation) starts driving Alice's Browser Profile.
	st, driveResp := env.doJSON(t, http.MethodPost, "/api/v1/browser/alice/drive", env.bobSecret, map[string]any{
		"conversation_id": conv1ID,
	})
	if st != http.StatusOK {
		t.Fatalf("POST /drive status = %d, body = %v", st, driveResp)
	}
	if driveResp["mode"] != "driving" || driveResp["driver"] != "bob" {
		t.Fatalf("unexpected drive status: %+v", driveResp)
	}

	// Verify POST /sessions/uid-alice/front ran right before POST /tabs/:tabId/activate on drive start.
	env.aliceCamofox.mu.Lock()
	activated := append([]string(nil), env.aliceCamofox.activateCalls...)
	frontOrder := append([]string(nil), env.aliceCamofox.frontActivateOrder...)
	env.aliceCamofox.mu.Unlock()
	if len(activated) == 0 || activated[len(activated)-1] != tab1 {
		t.Fatalf("expected POST /tabs/%s/activate on drive start, got %v", tab1, activated)
	}
	if len(frontOrder) < 2 || frontOrder[len(frontOrder)-2] != "front:uid-alice" || frontOrder[len(frontOrder)-1] != "activate:"+tab1 {
		t.Fatalf("expected front:uid-alice immediately before activate:%s, got %v", tab1, frontOrder)
	}

	// Verify browser_status SSE event was broadcast.
	waitForEventType(t, sseSub.Events, events.TypeBrowserStatus, 2*time.Second)

	// Another Member (Alice) cannot start driving while Bob holds the lock.
	if st, body := env.doJSON(t, http.MethodPost, "/api/v1/browser/alice/drive", env.aliceSecret, map[string]any{"conversation_id": conv1ID}); st != http.StatusConflict {
		t.Fatalf("second driver status = %d, want 409 (body=%v)", st, body)
	}

	// Verify every browser command on Alice's profile fails with 409 browser_in_user_driven_mode naming "bob",
	// both in conv1 AND in Alice's second Conversation!
	agentRoutes := []struct {
		path string
		body map[string]any
	}{
		{"open", map[string]any{"url": "https://example.test"}},
		{"snapshot", map[string]any{}},
		{"click", map[string]any{"ref": "e1"}},
		{"type", map[string]any{"ref": "e1", "text": "x"}},
		{"press", map[string]any{"key": "Enter"}},
		{"select", map[string]any{"ref": "e1", "value": "a"}},
		{"scroll", map[string]any{"direction": "down"}},
		{"back", map[string]any{}},
		{"wait", map[string]any{"ms": 10}},
		{"screenshot", map[string]any{}},
		{"tabs", map[string]any{"action": "list"}},
		{"ask-person", map[string]any{"reason": "stuck"}},
	}
	wantMsg := "bob is driving the browser right now. Wait until they hand it back before using the browser."
	for _, rt := range agentRoutes {
		st, body := env.browse(t, rt.path, aliceSocket1, rt.body)
		if st != http.StatusConflict {
			t.Fatalf("%s during driving status = %d, want 409 (body=%v)", rt.path, st, body)
		}
		errObj, _ := body["error"].(map[string]any)
		if errObj["code"] != "browser_in_user_driven_mode" || errObj["message"] != wantMsg {
			t.Fatalf("%s error = %+v, want code=browser_in_user_driven_mode message=%q", rt.path, errObj, wantMsg)
		}
	}
	// Second Alice Conversation sharing Alice's Browser Profile is also locked.
	if st, body := env.browse(t, "open", aliceSocket2, map[string]any{"url": "https://a2.test"}); st != http.StatusConflict {
		t.Fatalf("alice conv2 during driving status = %d, want 409 (body=%v)", st, body)
	}
	// Bob's own Browser Profile is completely unaffected!
	if st, body := env.browse(t, "open", bobSocket, map[string]any{"url": "https://bob.test"}); st != http.StatusOK {
		t.Fatalf("bob profile navigate while alice profile locked status = %d, want 200 (body=%v)", st, body)
	}

	// Wait for at least 2 keep-alive pings to GET /tabs/:tabId/downloads?userId=uid-alice.
	kaDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(kaDeadline) {
		env.aliceCamofox.mu.Lock()
		n := len(env.aliceCamofox.keepAliveCalls)
		env.aliceCamofox.mu.Unlock()
		if n >= 2 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	env.aliceCamofox.mu.Lock()
	if len(env.aliceCamofox.keepAliveCalls) < 2 || env.aliceCamofox.keepAliveCalls[0] != tab1 {
		t.Fatalf("expected >=2 keep-alive pings for %s, got %v", tab1, env.aliceCamofox.keepAliveCalls)
	}
	env.aliceCamofox.mu.Unlock()

	// Alice cannot hand back Bob's active driving session.
	if st, _ := env.doJSON(t, http.MethodPost, "/api/v1/browser/alice/hand-back", env.aliceSecret, map[string]any{
		"conversation_id": conv1ID,
	}); st != http.StatusForbidden {
		t.Fatalf("non-driver hand-back status = %d, want 403", st)
	}

	// Bob hands back with an optional note.
	st, hbResp := env.doJSON(t, http.MethodPost, "/api/v1/browser/alice/hand-back", env.bobSecret, map[string]any{
		"conversation_id": conv1ID,
		"note":            "Signed in and passed 2FA",
	})
	if st != http.StatusOK {
		t.Fatalf("POST /hand-back status = %d, body = %v", st, hbResp)
	}
	if hbResp["mode"] != "idle" || hbResp["driving"] != false {
		t.Fatalf("unexpected status after hand-back: %+v", hbResp)
	}

	// Verify GET /sessions/uid-alice/storage_state was called on hand-back.
	env.aliceCamofox.mu.Lock()
	savedUsers := append([]string(nil), env.aliceCamofox.storageStateCalls...)
	env.aliceCamofox.mu.Unlock()
	if len(savedUsers) != 1 || savedUsers[0] != "uid-alice" {
		t.Fatalf("expected 1 storage_state call for uid-alice, got %v", savedUsers)
	}

	// Verify keep-alive stops after hand-back.
	time.Sleep(80 * time.Millisecond)
	env.aliceCamofox.mu.Lock()
	kaAfter1 := len(env.aliceCamofox.keepAliveCalls)
	env.aliceCamofox.mu.Unlock()
	time.Sleep(80 * time.Millisecond)
	env.aliceCamofox.mu.Lock()
	kaAfter2 := len(env.aliceCamofox.keepAliveCalls)
	env.aliceCamofox.mu.Unlock()
	if kaAfter2 != kaAfter1 {
		t.Fatalf("keep-alive continued after hand-back: %d -> %d", kaAfter1, kaAfter2)
	}

	// Verify browser_drive_started, browser_drive_ended, and Atty's resumed reply containing Bob's note appear in messages!
	var sawStart, sawEnd, sawResume bool
	msgDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(msgDeadline) {
		msgs, err := env.store.ListAllMessages(context.Background(), conv1ID)
		if err == nil {
			for _, m := range msgs {
				if m.EventKind != nil && *m.EventKind == "browser_drive_started" {
					sawStart = true
				}
				if m.EventKind != nil && *m.EventKind == "browser_drive_ended" {
					sawEnd = true
				}
				if m.SenderKind == "agent" && strings.Contains(m.BodyMarkdown, "Signed in and passed 2FA") {
					sawResume = true
				}
			}
			if sawStart && sawEnd && sawResume {
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !sawStart || !sawEnd || !sawResume {
		t.Fatalf("expected browser_drive_started (%v), browser_drive_ended (%v), and resumed Atty message with note (%v)", sawStart, sawEnd, sawResume)
	}

	// Agent browser tools work again after hand-back.
	if st, body := env.browse(t, "snapshot", aliceSocket1, map[string]any{}); st != http.StatusOK {
		t.Fatalf("snapshot after hand-back status = %d, want 200 (body=%v)", st, body)
	}
}

func TestBrowserDisconnectExpiryAutoHandBackAndReconnectCancel(t *testing.T) {
	env := newBrowserTestEnv(t, browserTestOpts{
		driveExpiry: 120 * time.Millisecond,
		keepAlive:   500 * time.Millisecond,
	})

	convID, socket := env.startConvAndGetSocket(t, env.aliceSecret, "Disconnect expiry test")
	if st, body := env.browse(t, "open", socket, map[string]any{"url": "https://expiry.test"}); st != http.StatusOK {
		t.Fatalf("navigate status = %d, body = %v", st, body)
	}

	if st, body := env.doJSON(t, http.MethodPost, "/api/v1/browser/alice/drive", env.aliceSecret, map[string]any{"conversation_id": convID}); st != http.StatusOK {
		t.Fatalf("drive status = %d, body = %v", st, body)
	}

	// Disconnect then reconnect BEFORE expiry: timer must cancel and lock must remain held.
	env.browser.NotifyDriverDisconnected("alice", "alice")
	time.Sleep(40 * time.Millisecond)
	env.browser.NotifyDriverConnected("alice", "alice")
	time.Sleep(150 * time.Millisecond)

	stObj, err := env.browser.Status("alice")
	if err != nil || !stObj.Driving {
		t.Fatalf("expected driving lock to remain active after reconnect before expiry, got %+v (err=%v)", stObj, err)
	}

	// Now disconnect and let expiry elapse: auto-hand-back runs storage_state, releases lock, posts notice, resumes Atty.
	env.browser.NotifyDriverDisconnected("alice", "alice")

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		stObj, _ = env.browser.Status("alice")
		if !stObj.Driving {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if stObj.Driving {
		t.Fatalf("expected driving lock to auto-release after disconnect expiry, still %+v", stObj)
	}

	env.aliceCamofox.mu.Lock()
	saved := append([]string(nil), env.aliceCamofox.storageStateCalls...)
	env.aliceCamofox.mu.Unlock()
	if len(saved) != 1 || saved[0] != "uid-alice" {
		t.Fatalf("expected storage_state save on disconnect expiry, got %v", saved)
	}

	// Verify browser_drive_ended notice and agent tool unlocked.
	msgs, err := env.store.ListAllMessages(context.Background(), convID)
	if err != nil {
		t.Fatal(err)
	}
	var sawEnd bool
	for _, m := range msgs {
		if m.EventKind != nil && *m.EventKind == "browser_drive_ended" {
			sawEnd = true
		}
	}
	if !sawEnd {
		t.Fatalf("expected browser_drive_ended notice after disconnect expiry")
	}
	if st, body := env.browse(t, "snapshot", socket, map[string]any{}); st != http.StatusOK {
		t.Fatalf("snapshot after disconnect expiry status = %d, want 200 (body=%v)", st, body)
	}
}

func waitForEventType(t *testing.T, ch <-chan events.Event, wantType string, timeout time.Duration) events.Event {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case evt, ok := <-ch:
			if !ok {
				t.Fatalf("event channel closed waiting for %s", wantType)
			}
			if evt.Type == wantType {
				return evt
			}
		case <-timer.C:
			t.Fatalf("timed out waiting for SSE event %s", wantType)
		}
	}
}

func TestBrowserRequestHelpPushNotificationsVoiceExceptionAndSingleAnnouncement(t *testing.T) {
	env := newBrowserTestEnv(t, browserTestOpts{})

	// Subscribe Alice and Bob push devices using valid P-256 keys from apiPushDevice helper.
	aliceDev := newAPIPushDevice(t, "Alice Phone", "/push/alice-phone")
	bobDev := newAPIPushDevice(t, "Bob Phone", "/push/bob-phone")

	if st, body := env.doJSON(t, http.MethodPost, "/api/v1/push/subscriptions", env.aliceSecret, map[string]any{
		"label":    aliceDev.label,
		"endpoint": env.pushSrv.URL + aliceDev.path,
		"p256dh":   aliceDev.p256dhB64,
		"auth":     aliceDev.authB64,
	}); st != http.StatusCreated {
		t.Fatalf("subscribe alice push status = %d, body = %v", st, body)
	}
	if st, body := env.doJSON(t, http.MethodPost, "/api/v1/push/subscriptions", env.bobSecret, map[string]any{
		"label":    bobDev.label,
		"endpoint": env.pushSrv.URL + bobDev.path,
		"p256dh":   bobDev.p256dhB64,
		"auth":     bobDev.authB64,
	}); st != http.StatusCreated {
		t.Fatalf("subscribe bob push status = %d, body = %v", st, body)
	}

	// --- Case 1: Web Conversation -> raises tab, persists browser_help_request, pushes to Participant, suppresses turn's Atty-answer push. ---
	convID, socket := env.startConvAndGetSocket(t, env.aliceSecret, "Open site")
	// Drain the push from the initial "Open site" answer.
	select {
	case <-env.pushCh:
	case <-time.After(2 * time.Second):
		t.Fatal("expected initial answer push for alice")
	}

	st, nav := env.browse(t, "open", socket, map[string]any{"url": "https://shop.test/checkout"})
	if st != http.StatusOK {
		t.Fatalf("navigate status = %d, body = %v", st, nav)
	}
	tabID := nav["tab_id"].(string)

	// Send message that makes fake pi ask for help through its socket.
	if st, body := env.doJSON(t, http.MethodPost, "/api/v1/conversations/"+convID+"/messages", env.aliceSecret, map[string]any{
		"body": "BROWSER_HELP:Solve the checkout CAPTCHA",
	}); st != http.StatusCreated {
		t.Fatalf("post BROWSER_HELP status = %d, body = %v", st, body)
	}

	// Wait for push delivery from browser_help_request.
	select {
	case got := <-env.pushCh:
		if got != "alice-phone" {
			t.Fatalf("unexpected push recipient %q, want alice-phone", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for browser_help_request push")
	}

	// Confirm the turn's Atty-answer push was suppressed (no second push arrives after turn completes).
	time.Sleep(150 * time.Millisecond)
	select {
	case extra := <-env.pushCh:
		t.Fatalf("expected Atty-answer push to be suppressed after browser_help_request, got extra push for %q", extra)
	default:
	}

	// Confirm /sessions/uid-alice/front ran right before /tabs/:tabId/activate and browser_help_request system message was persisted.
	env.aliceCamofox.mu.Lock()
	acts := append([]string(nil), env.aliceCamofox.activateCalls...)
	helpOrder := append([]string(nil), env.aliceCamofox.frontActivateOrder...)
	env.aliceCamofox.mu.Unlock()
	if len(acts) == 0 || acts[len(acts)-1] != tabID {
		t.Fatalf("expected tab %s to be raised on request-help, got %v", tabID, acts)
	}
	if len(helpOrder) < 2 || helpOrder[len(helpOrder)-2] != "front:uid-alice" || helpOrder[len(helpOrder)-1] != "activate:"+tabID {
		t.Fatalf("expected front:uid-alice immediately before activate:%s on request-help, got %v", tabID, helpOrder)
	}
	msgs, err := env.store.ListAllMessages(context.Background(), convID)
	if err != nil {
		t.Fatal(err)
	}
	var sawHelpMsg bool
	for _, m := range msgs {
		if m.EventKind != nil && *m.EventKind == "browser_help_request" && strings.Contains(m.BodyMarkdown, "Solve the checkout CAPTCHA") {
			sawHelpMsg = true
		}
	}
	if !sawHelpMsg {
		t.Fatalf("expected browser_help_request message in SQLite, got %+v", msgs)
	}

	// Confirm web Conversation triggered ZERO satellite announcements.
	env.annMu.Lock()
	webAnns := len(env.announcements)
	env.annMu.Unlock()
	if webAnns != 0 {
		t.Fatalf("expected 0 satellite announcements for web conversation, got %d", webAnns)
	}

	// --- Case 2: Member-owned voice_delegation Conversation -> updates voice_tasks to needs_browser,
	// sends Web Push to owner Member (exception!), AND announces ONCE on originating satellite. ---
	reqVoiceMember, _ := http.NewRequest(http.MethodPost, env.server.URL+"/api/v1/voice/ask", bytes.NewBufferString(`{
		"task": "BROWSER_HELP:Sign into Alice's library account",
		"satellite_id": "assist_satellite.office_dot"
	}`))
	reqVoiceMember.Header.Set("Authorization", "Bearer "+env.haSecret)
	reqVoiceMember.Header.Set("Content-Type", "application/json")
	reqVoiceMember.Header.Set("X-Attache-Speaker", "alice")
	respVM, err := http.DefaultClient.Do(reqVoiceMember)
	if err != nil {
		t.Fatalf("POST /api/v1/voice/ask (member): %v", err)
	}
	var vmBody map[string]any
	_ = json.NewDecoder(respVM.Body).Decode(&vmBody)
	respVM.Body.Close()
	if respVM.StatusCode != http.StatusOK {
		t.Fatalf("voice ask member status = %d, body = %v", respVM.StatusCode, vmBody)
	}
	memberTaskID := vmBody["task_id"].(string)

	// Expect Web Push to Alice (Member-owned voice Conversation exception!).
	select {
	case got := <-env.pushCh:
		if got != "alice-phone" {
			t.Fatalf("member voice help push went to %q, want alice-phone", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Member-owned voice browser_help_request push")
	}

	// Expect satellite announcement on assist_satellite.office_dot.
	select {
	case ann := <-env.announceCh:
		if ann.EntityID != "assist_satellite.office_dot" {
			t.Fatalf("announcement entity = %q, want assist_satellite.office_dot", ann.EntityID)
		}
		if !strings.Contains(ann.Message, "library account") {
			t.Fatalf("announcement message = %q, want reference to library account", ann.Message)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for satellite announcement on member voice help request")
	}

	// Wait briefly to confirm ONLY ONE announcement was emitted (not repeated on turn completion!).
	time.Sleep(200 * time.Millisecond)
	select {
	case dup := <-env.announceCh:
		t.Fatalf("expected only ONE satellite announcement for browser_help_request, got duplicate: %+v", dup)
	default:
	}

	// Confirm voice_tasks row transitioned to needs_browser.
	vt, err := env.store.GetVoiceTask(context.Background(), memberTaskID)
	if err != nil || vt.Status != "needs_browser" {
		t.Fatalf("member voice task status = %q (err=%v), want needs_browser", vt.Status, err)
	}

	// --- Case 3: household voice_delegation Conversation -> updates voice_tasks to needs_browser,
	// announces ONCE on satellite, and sends ZERO Web Push notifications! ---
	reqVoiceHouse, _ := http.NewRequest(http.MethodPost, env.server.URL+"/api/v1/voice/ask", bytes.NewBufferString(`{
		"task": "BROWSER_HELP:Log into the shared grocery store",
		"satellite_id": "assist_satellite.kitchen_dot"
	}`))
	reqVoiceHouse.Header.Set("Authorization", "Bearer "+env.haSecret)
	reqVoiceHouse.Header.Set("Content-Type", "application/json")
	respVH, err := http.DefaultClient.Do(reqVoiceHouse)
	if err != nil {
		t.Fatalf("POST /api/v1/voice/ask (household): %v", err)
	}
	var vhBody map[string]any
	_ = json.NewDecoder(respVH.Body).Decode(&vhBody)
	respVH.Body.Close()
	if respVH.StatusCode != http.StatusOK {
		t.Fatalf("voice ask household status = %d, body = %v", respVH.StatusCode, vhBody)
	}
	houseTaskID := vhBody["task_id"].(string)

	// Expect satellite announcement on assist_satellite.kitchen_dot.
	select {
	case ann := <-env.announceCh:
		if ann.EntityID != "assist_satellite.kitchen_dot" {
			t.Fatalf("household announcement entity = %q, want assist_satellite.kitchen_dot", ann.EntityID)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for household voice browser help announcement")
	}

	// Confirm NO duplicate announcement and ZERO Web Push notifications for household voice Conversation!
	time.Sleep(200 * time.Millisecond)
	select {
	case dup := <-env.announceCh:
		t.Fatalf("expected only ONE satellite announcement for household voice help request, got duplicate: %+v", dup)
	default:
	}
	select {
	case leakedPush := <-env.pushCh:
		t.Fatalf("household voice browser_help_request must stay silent on phones, got push for %q", leakedPush)
	default:
	}

	vhTask, err := env.store.GetVoiceTask(context.Background(), houseTaskID)
	if err != nil || vhTask.Status != "needs_browser" {
		t.Fatalf("household voice task status = %q (err=%v), want needs_browser", vhTask.Status, err)
	}
}

func startFakeVNCListener(t *testing.T, network, addr string) net.Listener {
	t.Helper()
	ln, err := net.Listen(network, addr)
	if err != nil {
		t.Fatalf("listen %s %s: %v", network, addr, err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				// Send standard RFB protocol greeting then echo all client bytes back verbatim.
				_, _ = c.Write([]byte("RFB 003.008\n"))
				buf := make([]byte, 4096)
				for {
					n, rerr := c.Read(buf)
					if n > 0 {
						if _, werr := c.Write(buf[:n]); werr != nil {
							return
						}
					}
					if rerr != nil {
						return
					}
				}
			}(conn)
		}
	}()
	return ln
}

func wsURLFromHTTP(base, path string) string {
	return "ws" + strings.TrimPrefix(base, "http") + path
}

func TestBrowserWebSocketVNCBridgeAuthAndBinaryFraming(t *testing.T) {
	// Use a short socket path so Unix-domain sun_path stays well under 104 bytes.
	sockDir := t.TempDir()
	aliceSock := filepath.Join(sockDir, "alice.sock")
	startFakeVNCListener(t, "unix", aliceSock)
	bobTCPLn := startFakeVNCListener(t, "tcp", "127.0.0.1:0")

	env := newBrowserTestEnv(t, browserTestOpts{
		aliceVNCSocket: aliceSock,
		bobVNCTCPAddr:  bobTCPLn.Addr().String(),
	})

	// Create Alice's group Conversation with Bob so Bob is authorized via conversation_id.
	stCode, conv := env.doJSON(t, http.MethodPost, "/api/v1/conversations", env.aliceSecret, map[string]any{
		"title":        "Shared VNC Session",
		"participants": []string{"bob"},
	})
	if stCode != http.StatusCreated {
		t.Fatalf("create conversation status = %d, body = %v", stCode, conv)
	}
	convID := conv["id"].(string)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1. Unauthenticated WebSocket request -> 401.
	_, resp, err := websocket.Dial(ctx, wsURLFromHTTP(env.server.URL, "/ws/browser/alice"), nil)
	if err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated WS dial err=%v resp=%+v, want 401", err, resp)
	}

	// 2. Unauthorized Member (Charlie) -> 403.
	_, resp, err = websocket.Dial(ctx, wsURLFromHTTP(env.server.URL, "/ws/browser/alice"), &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + env.charlieSecret}},
	})
	if err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("charlie WS dial err=%v resp=%+v, want 403", err, resp)
	}

	// 3. Unknown profile -> 404.
	_, resp, err = websocket.Dial(ctx, wsURLFromHTTP(env.server.URL, "/ws/browser/nonexistent"), &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + env.aliceSecret}},
	})
	if err == nil || resp == nil || resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown profile WS dial err=%v resp=%+v, want 404", err, resp)
	}

	// 4. Cross-origin WebSocket request must be rejected.
	_, resp, err = websocket.Dial(ctx, wsURLFromHTTP(env.server.URL, "/ws/browser/alice"), &websocket.DialOptions{
		HTTPHeader: http.Header{
			"Authorization": []string{"Bearer " + env.aliceSecret},
			"Origin":        []string{"https://evil.example"},
		},
	})
	if err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin WS dial err=%v resp=%+v, want 403", err, resp)
	}

	// 5. Authorized Member (Alice via API token) over Unix-domain VNC socket with "binary" subprotocol.
	conn, resp, err := websocket.Dial(ctx, wsURLFromHTTP(env.server.URL, "/ws/browser/alice"), &websocket.DialOptions{
		Subprotocols: []string{"binary"},
		HTTPHeader:   http.Header{"Authorization": []string{"Bearer " + env.aliceSecret}},
	})
	if err != nil {
		t.Fatalf("alice WS dial failed: %v (resp=%+v)", err, resp)
	}
	if conn.Subprotocol() != "binary" {
		t.Fatalf("negotiated subprotocol = %q, want binary", conn.Subprotocol())
	}

	// Receive RFB greeting as binary frame.
	msgType, greeting, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read RFB greeting: %v", err)
	}
	if msgType != websocket.MessageBinary || string(greeting) != "RFB 003.008\n" {
		t.Fatalf("greeting = (%v, %q), want (Binary, RFB 003.008\\n)", msgType, string(greeting))
	}

	// Send arbitrary binary RFB payload (including NUL and high bytes) and confirm exact echo.
	payload := []byte{0x04, 0x01, 0x00, 0x00, 0x00, 0xff, 0xfe, 0x7f, 0x00, 'A', 'B'}
	if err := conn.Write(ctx, websocket.MessageBinary, payload); err != nil {
		t.Fatalf("write binary payload: %v", err)
	}
	msgType, echoed, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read echoed payload: %v", err)
	}
	if msgType != websocket.MessageBinary || !bytes.Equal(echoed, payload) {
		t.Fatalf("echoed = (%v, %x), want (Binary, %x)", msgType, echoed, payload)
	}

	// While connected, profile status reports watched with 1 watcher.
	stCode, statusBody := env.doJSON(t, http.MethodGet, "/api/v1/browser/alice/status", env.aliceSecret, nil)
	if stCode != http.StatusOK || statusBody["mode"] != "watched" || statusBody["watchers"] != float64(1) {
		t.Fatalf("status while watching = (%d, %+v), want watched with 1 watcher", stCode, statusBody)
	}
	for start := time.Now(); statusBody["no_tabs"] != true; time.Sleep(10 * time.Millisecond) {
		if time.Since(start) > 2*time.Second {
			t.Fatalf("status = %+v, want no_tabs while no browser window is open", statusBody)
		}
		_, statusBody = env.doJSON(t, http.MethodGet, "/api/v1/browser/alice/status", env.aliceSecret, nil)
	}

	_ = conn.Close(websocket.StatusNormalClosure, "done")

	// Wait briefly for server cleanup and confirm watchers drops back to 0 / idle.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		stObj, err := env.browser.Status("alice")
		if err == nil && stObj.Mode == "idle" && stObj.Watchers == 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if stObj, err := env.browser.Status("alice"); err != nil || stObj.Mode != "idle" || stObj.Watchers != 0 {
		t.Fatalf("status after close = %+v (err=%v), want idle with 0 watchers", stObj, err)
	}

	// 6. Auth Session cookie works for /ws/browser/alice.
	rawSession := "sess-token-for-alice-vnc"
	now := time.Now().UTC()
	if err := env.store.CreateAuthSession(ctx, auth.HashSecret(rawSession), "alice", now, now, now.Add(time.Hour)); err != nil {
		t.Fatalf("CreateAuthSession: %v", err)
	}
	cookieConn, _, err := websocket.Dial(ctx, wsURLFromHTTP(env.server.URL, "/ws/browser/alice"), &websocket.DialOptions{
		Subprotocols: []string{"binary"},
		HTTPHeader:   http.Header{"Cookie": []string{auth.SessionCookieName + "=" + rawSession}},
	})
	if err != nil {
		t.Fatalf("cookie auth WS dial failed: %v", err)
	}
	_, greet2, err := cookieConn.Read(ctx)
	if err != nil || string(greet2) != "RFB 003.008\n" {
		t.Fatalf("cookie auth greeting = %q (err=%v)", string(greet2), err)
	}
	_ = cookieConn.Close(websocket.StatusNormalClosure, "done")

	// 7. Participant (Bob) connects to Alice's profile with ?conversation_id=<convID>.
	bobConn, _, err := websocket.Dial(ctx, wsURLFromHTTP(env.server.URL, "/ws/browser/alice?conversation_id="+convID), &websocket.DialOptions{
		Subprotocols: []string{"binary"},
		HTTPHeader:   http.Header{"Authorization": []string{"Bearer " + env.bobSecret}},
	})
	if err != nil {
		t.Fatalf("bob participant WS dial failed: %v", err)
	}
	_, greetBob, err := bobConn.Read(ctx)
	if err != nil || string(greetBob) != "RFB 003.008\n" {
		t.Fatalf("bob participant greeting = %q (err=%v)", string(greetBob), err)
	}
	_ = bobConn.Close(websocket.StatusNormalClosure, "done")

	// 8. TCP fallback works when VNCSocket is empty and VNCTCPAddr is configured (Bob's profile).
	tcpConn, _, err := websocket.Dial(ctx, wsURLFromHTTP(env.server.URL, "/ws/browser/bob"), &websocket.DialOptions{
		Subprotocols: []string{"binary"},
		HTTPHeader:   http.Header{"Authorization": []string{"Bearer " + env.bobSecret}},
	})
	if err != nil {
		t.Fatalf("bob TCP fallback WS dial failed: %v", err)
	}
	_, greetTCP, err := tcpConn.Read(ctx)
	if err != nil || string(greetTCP) != "RFB 003.008\n" {
		t.Fatalf("tcp fallback greeting = %q (err=%v)", string(greetTCP), err)
	}
	_ = tcpConn.Close(websocket.StatusNormalClosure, "done")
}

func TestBrowserWebSocketDisconnectExpiryAndReconnectCancel(t *testing.T) {
	sockDir := t.TempDir()
	aliceSock := filepath.Join(sockDir, "alice.sock")
	startFakeVNCListener(t, "unix", aliceSock)

	env := newBrowserTestEnv(t, browserTestOpts{
		driveExpiry:    150 * time.Millisecond,
		keepAlive:      500 * time.Millisecond,
		aliceVNCSocket: aliceSock,
	})

	convID, socket := env.startConvAndGetSocket(t, env.aliceSecret, "WS disconnect expiry test")
	if st, body := env.browse(t, "open", socket, map[string]any{"url": "https://ws-expiry.test"}); st != http.StatusOK {
		t.Fatalf("navigate status = %d, body = %v", st, body)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Connect VNC WebSocket and start driving.
	ws1, _, err := websocket.Dial(ctx, wsURLFromHTTP(env.server.URL, "/ws/browser/alice?conversation_id="+convID), &websocket.DialOptions{
		Subprotocols: []string{"binary"},
		HTTPHeader:   http.Header{"Authorization": []string{"Bearer " + env.aliceSecret}},
	})
	if err != nil {
		t.Fatalf("ws1 dial: %v", err)
	}
	if _, _, err := ws1.Read(ctx); err != nil {
		t.Fatalf("ws1 read greeting: %v", err)
	}

	if st, body := env.doJSON(t, http.MethodPost, "/api/v1/browser/alice/drive", env.aliceSecret, map[string]any{
		"conversation_id": convID,
	}); st != http.StatusOK {
		t.Fatalf("drive status = %d, body = %v", st, body)
	}

	// Disconnect ws1, then reconnect ws2 BEFORE the 150ms expiry elapses -> timer must cancel!
	_ = ws1.Close(websocket.StatusNormalClosure, "drop")
	time.Sleep(40 * time.Millisecond)

	ws2, _, err := websocket.Dial(ctx, wsURLFromHTTP(env.server.URL, "/ws/browser/alice?conversation_id="+convID), &websocket.DialOptions{
		Subprotocols: []string{"binary"},
		HTTPHeader:   http.Header{"Authorization": []string{"Bearer " + env.aliceSecret}},
	})
	if err != nil {
		t.Fatalf("ws2 reconnect dial: %v", err)
	}
	if _, _, err := ws2.Read(ctx); err != nil {
		t.Fatalf("ws2 read greeting: %v", err)
	}

	// Wait past the original 150ms expiry window: lock must STILL be held.
	time.Sleep(220 * time.Millisecond)
	stObj, err := env.browser.Status("alice")
	if err != nil || !stObj.Driving || !stObj.DriverConnected {
		t.Fatalf("expected driving lock to stay active after WS reconnect, got %+v (err=%v)", stObj, err)
	}

	// Now disconnect ws2 and do NOT reconnect -> auto-hand-back must run after expiry!
	_ = ws2.Close(websocket.StatusNormalClosure, "leave")

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		stObj, _ = env.browser.Status("alice")
		if !stObj.Driving {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if stObj.Driving {
		t.Fatalf("expected driving lock to expire automatically after WS disconnect, still %+v", stObj)
	}

	// Verify storage_state saved, notice recorded, and agent tools unlocked.
	env.aliceCamofox.mu.Lock()
	saved := append([]string(nil), env.aliceCamofox.storageStateCalls...)
	env.aliceCamofox.mu.Unlock()
	if len(saved) != 1 || saved[0] != "uid-alice" {
		t.Fatalf("expected storage_state save on WS disconnect expiry, got %v", saved)
	}
	if st, body := env.browse(t, "snapshot", socket, map[string]any{}); st != http.StatusOK {
		t.Fatalf("snapshot after WS disconnect expiry status = %d, want 200 (body=%v)", st, body)
	}
}

func TestBrowserDrivingOpensMissingTab(t *testing.T) {
	env := newBrowserTestEnv(t, browserTestOpts{})
	_, conv := env.doJSON(t, http.MethodPost, "/api/v1/conversations", env.aliceSecret, map[string]any{"title": "Sign in"})
	convID, _ := conv["id"].(string)
	tabGroups := func() []string {
		env.aliceCamofox.mu.Lock()
		defer env.aliceCamofox.mu.Unlock()
		var groups []string
		for _, tab := range env.aliceCamofox.tabs {
			groups = append(groups, tab.ListItemID)
		}
		return groups
	}
	drive := func(body map[string]any) {
		t.Helper()
		if st, resp := env.doJSON(t, http.MethodPost, "/api/v1/browser/alice/drive", env.aliceSecret, body); st != http.StatusOK {
			t.Fatalf("drive status = %d, body = %v", st, resp)
		}
		if st, resp := env.doJSON(t, http.MethodPost, "/api/v1/browser/alice/hand-back", env.aliceSecret, body); st != http.StatusOK {
			t.Fatalf("hand-back status = %d, body = %v", st, resp)
		}
	}

	// Outside a Conversation, the first drive opens a tab and the second reuses it.
	drive(map[string]any{})
	drive(map[string]any{})
	if got := tabGroups(); len(got) != 1 {
		t.Fatalf("tabs after driving twice = %v, want one", got)
	}

	// In a Conversation, that Conversation gets its own tab.
	inConv := map[string]any{"conversation_id": convID}
	drive(inConv)
	if got := tabGroups(); len(got) != 2 || !slices.Contains(got, convID) {
		t.Fatalf("tab groups = %v, want one belonging to %s", got, convID)
	}

	// Camofox closes idle tabs. Driving again must replace the closed tab.
	env.aliceCamofox.mu.Lock()
	clear(env.aliceCamofox.tabs)
	env.aliceCamofox.mu.Unlock()
	drive(inConv)
	if got := tabGroups(); len(got) != 1 || got[0] != convID {
		t.Fatalf("tab groups after idle close = %v, want [%s]", got, convID)
	}
}

func TestBrowserFrontUnsupportedIgnoredGracefully(t *testing.T) {
	env := newBrowserTestEnv(t, browserTestOpts{})
	env.aliceCamofox.mu.Lock()
	env.aliceCamofox.frontStatus = http.StatusNotFound
	env.aliceCamofox.mu.Unlock()

	convID, socket := env.startConvAndGetSocket(t, env.aliceSecret, "Front 404 test")
	st, nav := env.browse(t, "open", socket, map[string]any{"url": "https://legacy.test"})
	if st != http.StatusOK {
		t.Fatalf("navigate status = %d, body = %v", st, nav)
	}
	tabID := nav["tab_id"].(string)

	if st, body := env.doJSON(t, http.MethodPost, "/api/v1/browser/alice/drive", env.aliceSecret, map[string]any{
		"conversation_id": convID,
	}); st != http.StatusOK {
		t.Fatalf("drive with 404 /front status = %d, want 200 (body=%v)", st, body)
	}

	env.aliceCamofox.mu.Lock()
	order := append([]string(nil), env.aliceCamofox.frontActivateOrder...)
	env.aliceCamofox.mu.Unlock()
	if len(order) < 2 || order[len(order)-2] != "front:uid-alice" || order[len(order)-1] != "activate:"+tabID {
		t.Fatalf("expected front then activate even when /front returns 404, got %v", order)
	}
}

func TestDelegatedVoiceTaskCompletesAndAnnouncesAfterBrowserHandBack(t *testing.T) {
	env := newBrowserTestEnv(t, browserTestOpts{})

	reqVoice, _ := http.NewRequest(http.MethodPost, env.server.URL+"/api/v1/voice/ask", bytes.NewBufferString(`{
		"task": "BROWSER_HELP:Sign into Alice's utility portal",
		"satellite_id": "assist_satellite.office_dot"
	}`))
	reqVoice.Header.Set("Authorization", "Bearer "+env.haSecret)
	reqVoice.Header.Set("Content-Type", "application/json")
	reqVoice.Header.Set("X-Attache-Speaker", "alice")
	resp, err := http.DefaultClient.Do(reqVoice)
	if err != nil {
		t.Fatalf("POST /api/v1/voice/ask: %v", err)
	}
	var askBody map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&askBody)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("voice ask status = %d, body = %v", resp.StatusCode, askBody)
	}
	taskID := askBody["task_id"].(string)
	convID := askBody["conversation_id"].(string)

	// 1. Wait for initial browser-help announcement and needs_browser status.
	select {
	case ann := <-env.announceCh:
		if ann.EntityID != "assist_satellite.office_dot" || !strings.Contains(ann.Message, "utility portal") {
			t.Fatalf("unexpected help announcement: %+v", ann)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for browser help announcement")
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		vt, err := env.store.GetVoiceTask(context.Background(), taskID)
		if err == nil && vt.Status == "needs_browser" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	vt, err := env.store.GetVoiceTask(context.Background(), taskID)
	if err != nil || vt.Status != "needs_browser" {
		t.Fatalf("voice task after help request = %+v (err=%v), want needs_browser", vt, err)
	}

	// Wait briefly for turn 1 to finish before driving & handing back.
	turn1Deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(turn1Deadline) && env.agent.IsStreaming(convID) {
		time.Sleep(15 * time.Millisecond)
	}

	// 2. Alice drives and then hands back with a note; Atty resumes and finishes the delegated task.
	if st, body := env.doJSON(t, http.MethodPost, "/api/v1/browser/alice/drive", env.aliceSecret, map[string]any{
		"conversation_id": convID,
	}); st != http.StatusOK {
		t.Fatalf("drive status = %d, body = %v", st, body)
	}
	if st, body := env.doJSON(t, http.MethodPost, "/api/v1/browser/alice/hand-back", env.aliceSecret, map[string]any{
		"conversation_id": convID,
		"note":            "Signed in to utility portal",
	}); st != http.StatusOK {
		t.Fatalf("hand-back status = %d, body = %v", st, body)
	}

	// 3. Delegated task must announce final answer on the originating satellite and mark completed.
	select {
	case finalAnn := <-env.announceCh:
		if finalAnn.EntityID != "assist_satellite.office_dot" {
			t.Fatalf("final announcement satellite = %q, want assist_satellite.office_dot", finalAnn.EntityID)
		}
		if !strings.Contains(finalAnn.Message, "Signed in to utility portal") {
			t.Fatalf("final announcement = %q, expected reference to resumed task output", finalAnn.Message)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for final completion announcement after browser hand-back")
	}

	compDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(compDeadline) {
		vt, err = env.store.GetVoiceTask(context.Background(), taskID)
		if err == nil && vt.Status == "completed" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if err != nil || vt.Status != "completed" || vt.CompletedAt == nil || *vt.CompletedAt == "" {
		t.Fatalf("voice task after hand-back = %+v (err=%v), want status=completed with completed_at", vt, err)
	}
}

func TestScheduledScriptsNameWhoseBrowserToUse(t *testing.T) {
	env := newBrowserTestEnv(t, browserTestOpts{})
	run := func(action, forName, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		env.scripts.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/browser/"+action+"?for="+forName, strings.NewReader(body)))
		return w
	}
	tabs := func(m *mockCamofox) int {
		m.mu.Lock()
		defer m.mu.Unlock()
		return len(m.createTabPayloads)
	}
	if w := run("open", "", `{"url":"https://weather.test"}`); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "--for") {
		t.Fatalf("open for nobody = %d %s", w.Code, w.Body)
	}
	if w := run("open", "household", `{"url":"https://weather.test"}`); w.Code != http.StatusOK || tabs(env.aliceCamofox) != 0 {
		t.Fatalf("open for household = %d %s, with %d tabs in alice's browser", w.Code, w.Body, tabs(env.aliceCamofox))
	}
	if w := run("open", "Alice", `{"url":"https://mail.test"}`); w.Code != http.StatusOK || tabs(env.aliceCamofox) != 1 {
		t.Fatalf("open for alice = %d %s, with %d tabs in alice's browser", w.Code, w.Body, tabs(env.aliceCamofox))
	}
	if w := run("screenshot", "alice", `{}`); w.Code != http.StatusOK {
		t.Fatalf("screenshot = %d %s", w.Code, w.Body)
	}
	if w := run("ask-person", "alice", `{"reason":"Please sign in"}`); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "scheduled script") {
		t.Fatalf("ask-person = %d %s", w.Code, w.Body)
	}
}

// call posts to a socket and returns the HTTP status and the body.
func call(t *testing.T, socket, path, body string) (int, string) {
	t.Helper()
	resp, err := localsocket.Client(socket, 0).Post("http://attache"+path, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

func TestOnlyWorkersAndScriptsUseTheBrowserDirectly(t *testing.T) {
	env := newBrowserTestEnv(t, browserTestOpts{})
	convID, workers := env.startConvAndGetSocket(t, env.aliceSecret, "hello")
	attys, _ := env.agent.SocketForTest(convID)

	for _, action := range []string{"open", "tabs", "ask-person"} {
		if status, body := call(t, attys, "/browser/"+action, `{"url":"https://a.test","action":"list","reason":"x"}`); status != http.StatusBadRequest || !strings.Contains(body, "attache browse ") {
			t.Errorf("Atty's %s = %d %s, want a pointer to attache browse", action, status, body)
		}
	}
	for _, path := range []string{"/history/search", "/research/start", "/web/search", "/worker/run", "/send"} {
		if status, body := call(t, workers, path, `{}`); status != http.StatusForbidden {
			t.Errorf("a worker's %s = %d %s, want it refused", path, status, body)
		}
	}
	if status, body := call(t, workers, "/browser/open?for=alice", `{"url":"https://a.test"}`); status != http.StatusOK {
		t.Errorf("--for with the worker's own person = %d %s", status, body)
	}
	if status, body := call(t, workers, "/browser/open?for=bob", `{"url":"https://a.test"}`); status != http.StatusBadRequest {
		t.Errorf("--for with somebody else = %d %s", status, body)
	}

	w := httptest.NewRecorder()
	env.scripts.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/worker/run?for=alice", strings.NewReader(`{}`)))
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "--for NAME") {
		t.Errorf("a script's worker = %d %s", w.Code, w.Body)
	}
}

func TestWorkerStopsOncePersonIsAsked(t *testing.T) {
	env := newBrowserTestEnv(t, browserTestOpts{})
	convID, _ := env.startConvAndGetSocket(t, env.aliceSecret, "hello")
	reason := ""
	socket := env.workerSocket(t, convID, "alice", func(r string) { reason = r })
	if status, body := call(t, socket, "/browser/ask-person", `{"reason":"Please sign in"}`); status != http.StatusOK || reason != "Please sign in" {
		t.Fatalf("ask-person = %d %s, reported %q", status, body, reason)
	}
	if status, body := call(t, socket, "/browser/open", `{"url":"https://a.test"}`); status != http.StatusConflict || !strings.Contains(body, "end your turn") {
		t.Fatalf("open after asking = %d %s", status, body)
	}
}

func TestWorkerAsksInTheConversationAndContinuesAfterwards(t *testing.T) {
	env := newBrowserTestEnv(t, browserTestOpts{})
	convID, _ := env.startConvAndGetSocket(t, env.aliceSecret, "hello")
	attys, _ := env.agent.SocketForTest(convID)
	run := func(body string) worker.RunResult {
		t.Helper()
		status, raw := call(t, attys, "/worker/run", body)
		var res worker.RunResult
		if err := json.Unmarshal([]byte(raw), &res); status != http.StatusOK || err != nil {
			t.Fatalf("run = %d %s", status, raw)
		}
		return res
	}

	first := run(`{"profile":"browser","task":"BROWSER_HELP:Please sign in"}`)
	if first.AskedPerson != "Please sign in" {
		t.Fatalf("result = %+v, want the reason", first)
	}
	msgs, err := env.store.ListAllMessages(context.Background(), convID)
	if err != nil || !slices.ContainsFunc(msgs, func(m store.Message) bool {
		return m.EventKind != nil && *m.EventKind == "browser_help_request"
	}) {
		t.Fatalf("the Conversation shows no request for help: %v", err)
	}
	second := run(fmt.Sprintf(`{"profile":"browser","task":"Continue","task_id":%q}`, first.TaskID))
	if second.TaskID != first.TaskID || second.WorkDir != first.WorkDir || second.AskedPerson != "" || second.Answer != "Echo: \nContinue" && second.Answer != "Echo: Continue" {
		t.Fatalf("continued result = %+v", second)
	}
}
