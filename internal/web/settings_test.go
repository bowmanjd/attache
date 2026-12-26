package web_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/bowmanjd/attache/internal/auth"
	"github.com/bowmanjd/attache/internal/chat"
	"github.com/bowmanjd/attache/internal/config"
	"github.com/bowmanjd/attache/internal/events"
	"github.com/bowmanjd/attache/internal/httpapi"
	"github.com/bowmanjd/attache/internal/store"
	"github.com/bowmanjd/attache/internal/web"
)

func TestSettingsPageTokenLifecycleAndWebScoping(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.StateDir = dir

	roster, err := config.NewStaticMemberRoster([]string{"alice", "bob"})
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	hub := events.NewHub(64)
	chatSvc := chat.NewService(cfg, st, nil, hub)
	chatSvc.SetRoster(roster)

	haSecret := "ha-voice-web-test-secret"
	authSvc, err := auth.New(context.Background(), auth.Options{
		Config:       cfg,
		Store:        st,
		Roster:       roster,
		HAVoiceToken: haSecret,
	})
	if err != nil {
		t.Fatalf("auth.New: %v", err)
	}

	_, aliceSecret, err := authSvc.CreateMemberToken(context.Background(), "alice", "alice-existing")
	if err != nil {
		t.Fatal(err)
	}
	_, bobSecret, err := authSvc.CreateMemberToken(context.Background(), "bob", "bob-existing")
	if err != nil {
		t.Fatal(err)
	}
	_, bridgeSecret, err := auth.CreateBridgeToken(context.Background(), st, "discord", "discord-bridge-secret-name", time.Now())
	if err != nil {
		t.Fatal(err)
	}

	api := httpapi.New(httpapi.Options{Auth: authSvc, Chat: chatSvc, Hub: hub})
	ui, err := web.New(web.Options{Auth: authSvc, Chat: chatSvc, Hub: hub})
	if err != nil {
		t.Fatalf("web.New: %v", err)
	}

	mux := http.NewServeMux()
	authSvc.Register(mux)
	api.Register(mux)
	ui.Register(mux)
	srv := httptest.NewServer(api.Wrap(mux))
	defer srv.Close()

	doReq := func(method, path, bearer string, form url.Values, htmx bool) (int, string) {
		t.Helper()
		var body io.Reader
		if form != nil {
			body = strings.NewReader(form.Encode())
		}
		req, err := http.NewRequest(method, srv.URL+path, body)
		if err != nil {
			t.Fatal(err)
		}
		if form != nil {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		if htmx {
			req.Header.Set("HX-Request", "true")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}

	// 1. Bridge and HA voice tokens are rejected on /settings and /.
	for _, secret := range []string{bridgeSecret, haSecret} {
		for _, p := range []string{"/", "/settings"} {
			code, _ := doReq(http.MethodGet, p, secret, nil, false)
			if code != http.StatusForbidden && code != http.StatusUnauthorized {
				t.Fatalf("GET %s with disallowed token returned %d, want 401/403", p, code)
			}
		}
	}

	// 2. GET /settings renders Alice's tokens, never Bob's or bridge tokens.
	code, html := doReq(http.MethodGet, "/settings", aliceSecret, nil, false)
	if code != http.StatusOK {
		t.Fatalf("GET /settings = %d, want 200", code)
	}
	if !strings.Contains(html, "alice-existing") {
		t.Fatalf("GET /settings missing alice-existing token: %s", html)
	}
	if strings.Contains(html, "bob-existing") || strings.Contains(html, "discord-bridge-secret-name") {
		t.Fatalf("GET /settings leaked bob or bridge token: %s", html)
	}

	// 3. POST /ui/tokens creates a new member token and displays the plaintext secret once.
	code, createdHTML := doReq(http.MethodPost, "/ui/tokens", aliceSecret, url.Values{"name": {"phone-shortcut"}}, true)
	if code != http.StatusOK {
		t.Fatalf("POST /ui/tokens = %d, body=%s", code, createdHTML)
	}
	if !strings.Contains(createdHTML, "phone-shortcut") || !strings.Contains(createdHTML, "att_m_") {
		t.Fatalf("POST /ui/tokens did not display new token secret: %s", createdHTML)
	}

	// Extract the one-time secret from <code>att_m_...</code>.
	start := strings.Index(createdHTML, "att_m_")
	end := strings.Index(createdHTML[start:], "<")
	newSecret := strings.TrimSpace(createdHTML[start : start+end])

	// Subsequent GET /settings must NOT show the secret again.
	code, afterHTML := doReq(http.MethodGet, "/settings", aliceSecret, nil, false)
	if code != http.StatusOK || strings.Contains(afterHTML, newSecret) || !strings.Contains(afterHTML, "phone-shortcut") {
		t.Fatalf("GET /settings after creation leaked secret or missed name (code=%d)", code)
	}

	// New secret works on /api/v1/me.
	code, meJSON := doReq(http.MethodGet, "/api/v1/me", newSecret, nil, false)
	if code != http.StatusOK || !strings.Contains(meJSON, `"alice"`) {
		t.Fatalf("new UI-created token failed /api/v1/me: %d %s", code, meJSON)
	}

	// 4. Find the created token ID and revoke via POST /ui/tokens/{id}/revoke.
	tokens, err := st.ListMemberAPITokens(context.Background(), "alice")
	if err != nil {
		t.Fatal(err)
	}
	var newID string
	for _, tok := range tokens {
		if tok.Name == "phone-shortcut" {
			newID = tok.ID
		}
	}
	if newID == "" {
		t.Fatal("could not find phone-shortcut token in store")
	}

	code, revokeHTML := doReq(http.MethodPost, "/ui/tokens/"+newID+"/revoke", aliceSecret, url.Values{}, true)
	if code != http.StatusOK || !strings.Contains(revokeHTML, "Revoked") {
		t.Fatalf("POST /ui/tokens/{id}/revoke = %d, body=%s", code, revokeHTML)
	}
	code, _ = doReq(http.MethodGet, "/api/v1/me", newSecret, nil, false)
	if code != http.StatusUnauthorized {
		t.Fatalf("revoked UI token still worked: status=%d, want 401", code)
	}

	// 5. Web Participant scoping: Bob gets 404 on Alice's Conversation routes.
	aliceConv, err := chatSvc.CreateConversation(context.Background(), "alice", "Private Web Chat", "web")
	if err != nil {
		t.Fatal(err)
	}
	for _, check := range []struct {
		method string
		path   string
		form   url.Values
	}{
		{http.MethodGet, "/c/" + aliceConv.ID, nil},
		{http.MethodPost, "/ui/conversations/" + aliceConv.ID + "/messages", url.Values{"body": {"sneak"}}},
		{http.MethodPost, "/ui/conversations/" + aliceConv.ID + "/abort", url.Values{}},
		{http.MethodGet, "/ui/events?conversation_id=" + aliceConv.ID, nil},
	} {
		code, _ := doReq(check.method, check.path, bobSecret, check.form, false)
		if code != http.StatusNotFound {
			t.Fatalf("bob %s %s = %d, want 404", check.method, check.path, code)
		}
	}
}
