package web_test

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bowmanjd/attache/internal/auth"
	"github.com/bowmanjd/attache/internal/browser"
	"github.com/bowmanjd/attache/internal/chat"
	"github.com/bowmanjd/attache/internal/config"
	"github.com/bowmanjd/attache/internal/events"
	"github.com/bowmanjd/attache/internal/store"
	"github.com/bowmanjd/attache/internal/web"
)

func TestBrowserHelpRequestRendersDriveActionOnlyWhenProfilesConfigured(t *testing.T) {
	setup := func(t *testing.T, withBrowser bool) (*httptest.Server, string) {
		t.Helper()
		cfg := config.Default()
		cfg.StateDir = t.TempDir()
		cfg.Members.Names = []string{"alice"}
		if withBrowser {
			cfg.Browser.Profiles = map[string]config.BrowserProfileConfig{
				"alice": {
					RestURL: "http://127.0.0.1:9401",
					UserID:  "uid-alice",
				},
			}
		}

		st, err := store.Open(cfg.DBPath())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })

		roster, err := config.NewStaticMemberRoster([]string{"alice"})
		if err != nil {
			t.Fatal(err)
		}
		authSvc, err := auth.New(context.Background(), auth.Options{
			Config:    cfg,
			Store:     st,
			Roster:    roster,
			DevMember: "alice",
		})
		if err != nil {
			t.Fatal(err)
		}

		hub := events.NewHub(64)
		t.Cleanup(hub.Close)

		chatSvc := chat.NewService(cfg, st, nil, hub)
		chatSvc.SetRoster(roster)
		t.Cleanup(chatSvc.Close)

		var browserSvc *browser.Service
		if withBrowser {
			browserSvc = browser.NewService(browser.Options{
				Config: cfg,
				Roster: roster,
				Store:  st,
				Chat:   chatSvc,
				Hub:    hub,
			})
			t.Cleanup(browserSvc.Close)
		}

		ui, err := web.New(web.Options{
			Auth:    authSvc,
			Chat:    chatSvc,
			Hub:     hub,
			Browser: browserSvc,
		})
		if err != nil {
			t.Fatal(err)
		}

		mux := http.NewServeMux()
		ui.Register(mux)
		srv := httptest.NewServer(authSvc.Wrap(mux))
		t.Cleanup(srv.Close)

		conv, err := chatSvc.CreateConversation(context.Background(), "alice", "Bank Help", "web")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := chatSvc.NotifyBrowserHelpRequest(context.Background(), conv.ID, "Please sign in to continue."); err != nil {
			t.Fatal(err)
		}
		return srv, conv.ID
	}

	// 1. With Browser Profiles configured: "Drive the browser" button renders cleanly.
	srvEnabled, convID := setup(t, true)
	resp, err := http.Get(srvEnabled.URL + "/c/" + convID)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /c/%s status = %d, want 200", convID, resp.StatusCode)
	}
	bodyBytes := make([]byte, 0, 16384)
	buf := make([]byte, 4096)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			bodyBytes = append(bodyBytes, buf[:n]...)
		}
		if rerr != nil {
			break
		}
	}
	html := string(bodyBytes)
	if !strings.Contains(html, "Drive the browser") {
		t.Fatalf("expected rendered page to include 'Drive the browser' action button")
	}
	if !strings.Contains(html, `data-browser-drive="alice"`) {
		t.Fatalf("expected rendered button to include data-browser-drive=\"alice\"")
	}

	// 2. Without Browser Profiles configured: browser controls stay hidden.
	srvDisabled, convID2 := setup(t, false)
	resp2, err := http.Get(srvDisabled.URL + "/c/" + convID2)
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	bodyBytes2 := make([]byte, 0, 16384)
	for {
		n, rerr := resp2.Body.Read(buf)
		if n > 0 {
			bodyBytes2 = append(bodyBytes2, buf[:n]...)
		}
		if rerr != nil {
			break
		}
	}
	html2 := string(bodyBytes2)
	if strings.Contains(html2, "Drive the browser") || strings.Contains(html2, "data-browser-drive") {
		t.Fatalf("expected browser controls to stay hidden when no Browser Profiles are configured")
	}
	if strings.Contains(html2, `href="/browser"`) || strings.Contains(html2, "attache-novnc") || strings.Contains(html2, "novnc-panel.js") {
		t.Fatalf("expected /browser link and noVNC panel to stay hidden when no Browser Profiles are configured")
	}
}

func setupBrowserWebEnv(t *testing.T, withBrowser bool) (*httptest.Server, *chat.Service, *browser.Service, *events.Hub) {
	t.Helper()
	cfg := config.Default()
	cfg.StateDir = t.TempDir()
	cfg.Members.Names = []string{"alice", "bob"}
	if withBrowser {
		camofox := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, `{"tabId": "tab-1", "tabs": []}`)
		}))
		t.Cleanup(camofox.Close)
		cfg.Browser.Profiles = map[string]config.BrowserProfileConfig{
			"alice": {
				RestURL:     camofox.URL,
				VNCSocket:   "/tmp/alice.sock",
				VNCPassword: "secret-vnc-password",
				UserID:      "uid-alice",
			},
			"bob": {
				RestURL:   "http://127.0.0.1:9402",
				VNCSocket: "/tmp/bob.sock",
				UserID:    "uid-bob",
			},
			"household": {
				RestURL:   camofox.URL,
				VNCSocket: "/tmp/household.sock",
				UserID:    "uid-household",
			},
		}
	}

	st, err := store.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	roster, err := config.NewStaticMemberRoster([]string{"alice", "bob"})
	if err != nil {
		t.Fatal(err)
	}
	authSvc, err := auth.New(context.Background(), auth.Options{
		Config:    cfg,
		Store:     st,
		Roster:    roster,
		DevMember: "alice",
	})
	if err != nil {
		t.Fatal(err)
	}

	hub := events.NewHub(64)
	t.Cleanup(hub.Close)

	chatSvc := chat.NewService(cfg, st, nil, hub)
	chatSvc.SetRoster(roster)
	t.Cleanup(chatSvc.Close)

	var browserSvc *browser.Service
	if withBrowser {
		browserSvc = browser.NewService(browser.Options{
			Config: cfg,
			Roster: roster,
			Store:  st,
			Chat:   chatSvc,
			Hub:    hub,
		})
		t.Cleanup(browserSvc.Close)
	}

	ui, err := web.New(web.Options{
		Auth:    authSvc,
		Chat:    chatSvc,
		Hub:     hub,
		Browser: browserSvc,
	})
	if err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	ui.Register(mux)
	srv := httptest.NewServer(authSvc.Wrap(mux))
	t.Cleanup(srv.Close)
	return srv, chatSvc, browserSvc, hub
}

func readBody(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return string(b)
}

func TestConversationBrowserPanelAndSSEStatusUpdates(t *testing.T) {
	srv, chatSvc, _, hub := setupBrowserWebEnv(t, true)

	conv, err := chatSvc.CreateConversation(context.Background(), "alice", "Portal Checkout", "web")
	if err != nil {
		t.Fatal(err)
	}

	resp, err := http.Get(srv.URL + "/c/" + conv.ID)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /c/%s status = %d, want 200", conv.ID, resp.StatusCode)
	}
	html := readBody(t, resp)

	for _, want := range []string{
		`href="/browser?profile=alice"`,
		`src="/static/js/novnc-panel.js"`,
		`Watch browser`,
		`id="browser-panel"`,
		`id="browser-status-controls"`,
		`<attache-novnc`,
		`profile="alice"`,
		`conversation-id="` + conv.ID + `"`,
		`Drive the browser`,
		`data-vnc-zoom`,
		`data-vnc-keyboard`,
		`data-vnc-copy`,
		`data-vnc-paste`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("expected Conversation HTML to contain %q", want)
		}
	}

	// Open /ui/events SSE stream for this Conversation and publish a browser_status event.
	// It must swap ONLY #browser-status-controls (never #browser-panel or <attache-novnc>).
	sseCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, srv.URL+"/ui/events?conversation_id="+conv.ID, nil)
	sseResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /ui/events: %v", err)
	}
	defer sseResp.Body.Close()

	lineCh := make(chan string, 64)
	go func() {
		sc := bufio.NewScanner(sseResp.Body)
		for sc.Scan() {
			lineCh <- sc.Text()
		}
		close(lineCh)
	}()

	// Wait for initial connected event.
	for line := range lineCh {
		if strings.HasPrefix(line, "event: connected") {
			break
		}
	}

	hub.Publish(events.Event{
		Type:           events.TypeBrowserStatus,
		ConversationID: conv.ID,
		Global:         true,
		Data: browser.ProfileStatus{
			Profile:           "alice",
			Mode:              "driving",
			Driving:           true,
			Driver:            "alice",
			DriverDisplayName: "alice",
			ConversationID:    conv.ID,
			DriverConnected:   true,
		},
	})

	var collected strings.Builder
	for line := range lineCh {
		collected.WriteString(line)
		collected.WriteByte('\n')
		if strings.Contains(collected.String(), "Hand back to Atty") {
			break
		}
	}
	ssePayload := collected.String()
	if !strings.Contains(ssePayload, `hx-target="#browser-status-controls"`) {
		t.Fatalf("expected browser_status SSE partial to target #browser-status-controls, got:\n%s", ssePayload)
	}
	if !strings.Contains(ssePayload, "Hand back to Atty") {
		t.Fatalf("expected driving browser_status SSE partial to show 'Hand back to Atty', got:\n%s", ssePayload)
	}
	if strings.Contains(ssePayload, `hx-target="#browser-panel"`) || strings.Contains(ssePayload, "<attache-novnc") {
		t.Fatalf("browser_status SSE partial must NEVER swap #browser-panel or <attache-novnc>, got:\n%s", ssePayload)
	}
}

func TestStandaloneBrowserPageAndStaticAssets(t *testing.T) {
	// 1. Disabled when no Browser Profiles configured.
	srvDisabled, _, _, _ := setupBrowserWebEnv(t, false)
	respDis, err := http.Get(srvDisabled.URL + "/browser")
	if err != nil {
		t.Fatal(err)
	}
	respDis.Body.Close()
	if respDis.StatusCode != http.StatusNotFound {
		t.Fatalf("GET /browser when disabled status = %d, want 404", respDis.StatusCode)
	}

	// Settings page must also omit /browser link when disabled.
	respSettingsDis, err := http.Get(srvDisabled.URL + "/settings")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(readBody(t, respSettingsDis), `href="/browser"`) {
		t.Fatalf("expected /settings to omit /browser link when Browser Profiles are unconfigured")
	}

	// 2. Enabled: /browser shows alice (own) and household by default, not bob.
	srv, _, _, _ := setupBrowserWebEnv(t, true)
	resp, err := http.Get(srv.URL + "/browser")
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /browser status = %d, want 200", resp.StatusCode)
	}
	html := readBody(t, resp)
	for _, want := range []string{
		`/browser?profile=alice`,
		`/browser?profile=household`,
		`<attache-novnc`,
		`profile="alice"`,
		`Drive the browser`,
		`src="/static/js/novnc-panel.js"`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("expected GET /browser HTML to contain %q", want)
		}
	}
	if strings.Contains(html, `/browser?profile=bob`) {
		t.Errorf("expected GET /browser default profile list to exclude bob for alice")
	}

	// Switching to household profile works.
	respHouse, err := http.Get(srv.URL + "/browser?profile=household")
	if err != nil {
		t.Fatal(err)
	}
	if respHouse.StatusCode != http.StatusOK {
		t.Fatalf("GET /browser?profile=household status = %d, want 200", respHouse.StatusCode)
	}
	if !strings.Contains(readBody(t, respHouse), `profile="household"`) {
		t.Errorf("expected household profile to be active on /browser?profile=household")
	}

	// Accessing another Member's profile without shared Conversation is forbidden.
	respBob, err := http.Get(srv.URL + "/browser?profile=bob")
	if err != nil {
		t.Fatal(err)
	}
	respBob.Body.Close()
	if respBob.StatusCode != http.StatusForbidden {
		t.Fatalf("GET /browser?profile=bob status = %d, want 403", respBob.StatusCode)
	}

	// Unknown profile returns 404.
	respMissing, err := http.Get(srv.URL + "/browser?profile=unknown")
	if err != nil {
		t.Fatal(err)
	}
	respMissing.Body.Close()
	if respMissing.StatusCode != http.StatusNotFound {
		t.Fatalf("GET /browser?profile=unknown status = %d, want 404", respMissing.StatusCode)
	}

	// Vendored noVNC core/rfb.js and novnc-panel.js are served cleanly via embed.FS.
	for _, asset := range []string{"/static/vendor/novnc/core/rfb.js", "/static/js/novnc-panel.js"} {
		ar, err := http.Get(srv.URL + asset)
		if err != nil {
			t.Fatalf("GET %s: %v", asset, err)
		}
		body := readBody(t, ar)
		if ar.StatusCode != http.StatusOK || len(body) == 0 {
			t.Fatalf("GET %s status=%d len=%d, want 200 non-empty", asset, ar.StatusCode, len(body))
		}
	}
}

func TestBrowserUIDriveHandBackAndVNCPassword(t *testing.T) {
	srv, chatSvc, browserSvc, _ := setupBrowserWebEnv(t, true)

	conv, err := chatSvc.CreateConversation(context.Background(), "alice", "Portal Sign-in", "web")
	if err != nil {
		t.Fatal(err)
	}

	// 1. Authorized Member sees data-vnc-password on /c/{id} and /browser?profile=alice,
	// and does not see it on profiles without a VNC password (household).
	convResp, err := http.Get(srv.URL + "/c/" + conv.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(readBody(t, convResp), `data-vnc-password="secret-vnc-password"`) {
		t.Fatalf("expected /c/%s to render data-vnc-password for authorized profile", conv.ID)
	}

	browserAliceResp, err := http.Get(srv.URL + "/browser?profile=alice")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(readBody(t, browserAliceResp), `data-vnc-password="secret-vnc-password"`) {
		t.Fatalf("expected /browser?profile=alice to render data-vnc-password")
	}

	browserHouseResp, err := http.Get(srv.URL + "/browser?profile=household")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(readBody(t, browserHouseResp), "data-vnc-password") {
		t.Fatalf("expected /browser?profile=household to omit data-vnc-password when empty")
	}

	// 2. POST /ui/browser/alice/drive succeeds and returns rendered browser_status_controls partial.
	driveResp, err := http.Post(
		srv.URL+"/ui/browser/alice/drive",
		"application/json",
		strings.NewReader(`{"conversation_id":"`+conv.ID+`"}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	driveHTML := readBody(t, driveResp)
	if driveResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /ui/browser/alice/drive status = %d, want 200 (body=%s)", driveResp.StatusCode, driveHTML)
	}
	if !strings.Contains(driveHTML, `id="browser-status-controls"`) || !strings.Contains(driveHTML, "Hand back to Atty") || !strings.Contains(driveHTML, `data-self-driving="true"`) {
		t.Fatalf("unexpected drive partial HTML:\n%s", driveHTML)
	}

	// 3. POST /ui/browser/alice/hand-back succeeds and returns idle browser_status_controls partial.
	hbResp, err := http.Post(
		srv.URL+"/ui/browser/alice/hand-back",
		"application/json",
		strings.NewReader(`{"conversation_id":"`+conv.ID+`","note":"Signed in"}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	hbHTML := readBody(t, hbResp)
	if hbResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /ui/browser/alice/hand-back status = %d, want 200 (body=%s)", hbResp.StatusCode, hbHTML)
	}
	if !strings.Contains(hbHTML, `id="browser-status-controls"`) || !strings.Contains(hbHTML, "Drive the browser") || !strings.Contains(hbHTML, `data-self-driving="false"`) {
		t.Fatalf("unexpected hand-back partial HTML:\n%s", hbHTML)
	}

	// 4. Unauthorized profile returns 403, unknown profile returns 404, conflicting driver returns 409.
	forbResp, err := http.Post(srv.URL+"/ui/browser/bob/drive", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	forbResp.Body.Close()
	if forbResp.StatusCode != http.StatusForbidden {
		t.Fatalf("POST /ui/browser/bob/drive status = %d, want 403", forbResp.StatusCode)
	}

	notFoundResp, err := http.Post(srv.URL+"/ui/browser/unknown/drive", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	notFoundResp.Body.Close()
	if notFoundResp.StatusCode != http.StatusNotFound {
		t.Fatalf("POST /ui/browser/unknown/drive status = %d, want 404", notFoundResp.StatusCode)
	}

	if _, err := browserSvc.StartDriving(context.Background(), "household", "bob", ""); err != nil {
		t.Fatalf("bob StartDriving household: %v", err)
	}
	conflictResp, err := http.Post(srv.URL+"/ui/browser/household/drive", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	conflictBody := readBody(t, conflictResp)
	if conflictResp.StatusCode != http.StatusConflict || !strings.Contains(conflictBody, "bob") {
		t.Fatalf("POST /ui/browser/household/drive conflict = %d (%s), want 409 naming bob", conflictResp.StatusCode, conflictBody)
	}
}
