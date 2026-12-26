package web_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/bowmanjd/attache/internal/auth"
	"github.com/bowmanjd/attache/internal/chat"
	"github.com/bowmanjd/attache/internal/config"
	"github.com/bowmanjd/attache/internal/events"
	"github.com/bowmanjd/attache/internal/httpapi"
	"github.com/bowmanjd/attache/internal/push"
	"github.com/bowmanjd/attache/internal/store"
	"github.com/bowmanjd/attache/internal/web"
)

func TestWebPWAAssetsSettingsPushControlsMuteAndPresenceSubscription(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.StateDir = dir

	roster, err := config.NewStaticMemberRoster([]string{"alice", "bob"})
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	hub := events.NewHub(64)
	defer hub.Close()

	pushSvc, err := push.New(context.Background(), push.Options{
		Store: st,
		Hub:   hub,
	})
	if err != nil {
		t.Fatal(err)
	}

	chatSvc := chat.NewService(cfg, st, nil, hub)
	defer chatSvc.Close()
	chatSvc.SetRoster(roster)
	chatSvc.SetPushService(pushSvc)

	authSvc, err := auth.New(context.Background(), auth.Options{
		Config: cfg,
		Store:  st,
		Roster: roster,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, aliceTok, err := authSvc.CreateMemberToken(context.Background(), "alice", "alice-web")
	if err != nil {
		t.Fatal(err)
	}
	_, bobTok, err := authSvc.CreateMemberToken(context.Background(), "bob", "bob-web")
	if err != nil {
		t.Fatal(err)
	}

	api := httpapi.New(httpapi.Options{Auth: authSvc, Chat: chatSvc, Hub: hub, Push: pushSvc})
	ui, err := web.New(web.Options{Auth: authSvc, Chat: chatSvc, Hub: hub, Push: pushSvc})
	if err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	authSvc.Register(mux)
	api.Register(mux)
	ui.Register(mux)
	srv := httptest.NewServer(api.Wrap(mux))
	defer srv.Close()

	// 1. Public PWA assets: /sw.js, /static/manifest.webmanifest, icons, /static/offline.html work without auth.
	swResp, err := http.Get(srv.URL + "/sw.js")
	if err != nil {
		t.Fatal(err)
	}
	swBody, _ := io.ReadAll(swResp.Body)
	_ = swResp.Body.Close()
	if swResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /sw.js = %d, want 200", swResp.StatusCode)
	}
	if swResp.Header.Get("Service-Worker-Allowed") != "/" {
		t.Fatalf("Service-Worker-Allowed = %q, want /", swResp.Header.Get("Service-Worker-Allowed"))
	}
	for _, needle := range []string{"push", "notificationclick", "clear_notifications", "/static/offline.html"} {
		if !strings.Contains(string(swBody), needle) {
			t.Errorf("/sw.js missing %q", needle)
		}
	}

	manResp, err := http.Get(srv.URL + "/static/manifest.webmanifest")
	if err != nil {
		t.Fatal(err)
	}
	manBody, _ := io.ReadAll(manResp.Body)
	_ = manResp.Body.Close()
	if manResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /static/manifest.webmanifest = %d, want 200", manResp.StatusCode)
	}
	var manifest struct {
		Name     string `json:"name"`
		StartURL string `json:"start_url"`
		Display  string `json:"display"`
		Icons    []struct {
			Src string `json:"src"`
		} `json:"icons"`
	}
	if err := json.Unmarshal(manBody, &manifest); err != nil {
		t.Fatalf("invalid manifest JSON: %v", err)
	}
	if manifest.Name == "" || manifest.StartURL != "/" || manifest.Display != "standalone" || len(manifest.Icons) == 0 {
		t.Fatalf("unexpected manifest: %+v", manifest)
	}
	for _, icon := range manifest.Icons {
		r, err := http.Get(srv.URL + icon.Src)
		if err != nil {
			t.Fatal(err)
		}
		_ = r.Body.Close()
		if r.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", icon.Src, r.StatusCode)
		}
	}

	offResp, err := http.Get(srv.URL + "/static/offline.html")
	if err != nil {
		t.Fatal(err)
	}
	offBody, _ := io.ReadAll(offResp.Body)
	_ = offResp.Body.Close()
	if offResp.StatusCode != http.StatusOK || !strings.Contains(string(offBody), "VPN needed") {
		t.Fatalf("GET /static/offline.html = %d body=%s", offResp.StatusCode, string(offBody))
	}

	// 2. /settings renders opt-in Web Push button and lists only caller's subscribed devices.
	aliceSub, err := pushSvc.Subscribe(context.Background(), "alice", push.SubscribeRequest{
		Label:    "Alice Pixel",
		Endpoint: "https://push.example/alice-1",
		P256DH:   "p256dh-alice",
		Auth:     "auth-alice",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = pushSvc.Subscribe(context.Background(), "bob", push.SubscribeRequest{
		Label:    "Bob Secret Phone",
		Endpoint: "https://push.example/bob-1",
		P256DH:   "p256dh-bob",
		Auth:     "auth-bob",
	})
	if err != nil {
		t.Fatal(err)
	}

	doAuth := func(tok, method, path string, form url.Values, hx bool) (int, string) {
		t.Helper()
		var body io.Reader
		if form != nil {
			body = strings.NewReader(form.Encode())
		}
		req, err := http.NewRequest(method, srv.URL+path, body)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		if form != nil {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		if hx {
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

	code, settingsHTML := doAuth(aliceTok, http.MethodGet, "/settings", nil, false)
	if code != http.StatusOK {
		t.Fatalf("GET /settings = %d", code)
	}
	if !strings.Contains(settingsHTML, "data-push-enable") || !strings.Contains(settingsHTML, "Alice Pixel") {
		t.Fatalf("/settings missing push opt-in or Alice Pixel: %s", settingsHTML)
	}
	if strings.Contains(settingsHTML, "Bob Secret Phone") {
		t.Fatalf("/settings leaked Bob's device: %s", settingsHTML)
	}
	if !strings.Contains(settingsHTML, `manifest.webmanifest`) {
		t.Fatalf("/settings missing manifest link")
	}

	// Removing Alice's device via /ui/push/subscriptions/{id}/delete works.
	code, updatedSection := doAuth(aliceTok, http.MethodPost, "/ui/push/subscriptions/"+aliceSub.ID+"/delete", url.Values{}, true)
	if code != http.StatusOK || strings.Contains(updatedSection, "Alice Pixel") {
		t.Fatalf("delete push device via UI = %d body=%s", code, updatedSection)
	}

	// 3. Conversation page renders Mute toggle and POST /ui/conversations/{id}/mute toggles it per Member.
	conv, err := chatSvc.CreateConversationWithOptions(context.Background(), "alice", chat.CreateConversationOptions{
		Owner:        "alice",
		Title:        "Dinner Plans",
		Origin:       "web",
		Participants: []string{"alice", "bob"},
	})
	if err != nil {
		t.Fatal(err)
	}

	code, convHTML := doAuth(aliceTok, http.MethodGet, "/c/"+conv.ID, nil, false)
	if code != http.StatusOK {
		t.Fatalf("GET /c/%s = %d", conv.ID, code)
	}
	if !strings.Contains(convHTML, `id="mute-control"`) || !strings.Contains(convHTML, ">Mute<") {
		t.Fatalf("GET /c/%s missing Mute button: %s", conv.ID, convHTML)
	}
	if !strings.Contains(convHTML, `manifest.webmanifest`) {
		t.Fatalf("GET /c/%s missing manifest link", conv.ID)
	}

	code, mutePartial := doAuth(aliceTok, http.MethodPost, "/ui/conversations/"+conv.ID+"/mute", url.Values{"muted": {"true"}}, true)
	if code != http.StatusOK || !strings.Contains(mutePartial, ">Unmute<") || !strings.Contains(mutePartial, `aria-pressed="true"`) {
		t.Fatalf("POST mute = %d body=%s", code, mutePartial)
	}
	// Bob's view of the same Conversation remains unmuted.
	code, bobConvHTML := doAuth(bobTok, http.MethodGet, "/c/"+conv.ID, nil, false)
	if code != http.StatusOK || !strings.Contains(bobConvHTML, ">Mute<") {
		t.Fatalf("Bob's Conversation view should remain unmuted: code=%d", code)
	}

	// 4. POST /ui/presence binds push_subscription_id to the active /ui/events SSE stream.
	sseCtx, sseCancel := context.WithCancel(context.Background())
	defer sseCancel()
	sseReq, err := http.NewRequestWithContext(sseCtx, http.MethodGet, srv.URL+"/ui/events?conversation_id="+conv.ID+"&visible=1", nil)
	if err != nil {
		t.Fatal(err)
	}
	sseReq.Header.Set("Authorization", "Bearer "+aliceTok)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatal(err)
	}
	defer sseResp.Body.Close()

	br := bufio.NewReader(sseResp.Body)
	var streamID string
	for streamID == "" {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(line, "data:") && strings.Contains(line, "stream_id") {
			var payload struct {
				StreamID string `json:"stream_id"`
			}
			_ = json.Unmarshal([]byte(strings.TrimSpace(strings.TrimPrefix(line, "data:"))), &payload)
			streamID = payload.StreamID
		}
	}

	presBody, _ := json.Marshal(map[string]any{
		"stream_id":            streamID,
		"conversation_id":      conv.ID,
		"visible":              true,
		"push_subscription_id": "push_dev_99",
	})
	presReq, err := http.NewRequest(http.MethodPost, srv.URL+"/ui/presence", bytes.NewReader(presBody))
	if err != nil {
		t.Fatal(err)
	}
	presReq.Header.Set("Authorization", "Bearer "+aliceTok)
	presReq.Header.Set("Content-Type", "application/json")
	presResp, err := http.DefaultClient.Do(presReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = presResp.Body.Close()
	if presResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /ui/presence = %d, want 200", presResp.StatusCode)
	}

	active := hub.ActivePushSubscriptions("alice", conv.ID)
	if len(active) != 1 || active[0] != "push_dev_99" {
		t.Fatalf("ActivePushSubscriptions = %v, want [push_dev_99]", active)
	}
}
