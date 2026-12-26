package web_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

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
}
