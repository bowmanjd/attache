package web_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/bowmanjd/attache/internal/auth"
	"github.com/bowmanjd/attache/internal/chat"
	"github.com/bowmanjd/attache/internal/config"
	"github.com/bowmanjd/attache/internal/events"
	"github.com/bowmanjd/attache/internal/notify"
	"github.com/bowmanjd/attache/internal/push"
	"github.com/bowmanjd/attache/internal/store"
	"github.com/bowmanjd/attache/internal/web"
)

type fakeHome struct{ state string }

func (f *fakeHome) CallService(context.Context, string, string, map[string]any) error { return nil }
func (f *fakeHome) SatelliteState(context.Context, string) (string, error)            { return f.state, nil }
func (f *fakeHome) AnnounceWhenIdle(string, string)                                   {}
func (f *fakeHome) DefaultSatelliteID() string                                        { return "assist_satellite.kitchen_dot" }

func TestNotificationChoiceForm(t *testing.T) {
	cfg := config.Default()
	cfg.StateDir = t.TempDir()
	roster, err := config.NewStaticMemberRoster([]string{"alice", "bob"})
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	hub := events.NewHub(16)
	defer hub.Close()
	chatSvc := chat.NewService(cfg, st, nil, hub)
	defer chatSvc.Close()
	chatSvc.SetRoster(roster)
	authSvc, err := auth.New(context.Background(), auth.Options{Config: cfg, Store: st, Roster: roster})
	if err != nil {
		t.Fatal(err)
	}
	_, secret, err := authSvc.CreateMemberToken(context.Background(), "alice", "test")
	if err != nil {
		t.Fatal(err)
	}
	pushSvc, err := push.New(context.Background(), push.Options{Store: st, Hub: hub})
	if err != nil {
		t.Fatal(err)
	}
	home := &fakeHome{state: "idle"}
	notifySvc := notify.New(notify.Options{Config: cfg, Roster: roster, Store: st, Chat: chatSvc, Push: pushSvc, HomeAssistant: home})
	ui, err := web.New(web.Options{Auth: authSvc, Chat: chatSvc, Hub: hub, Push: pushSvc, Notify: notifySvc})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	ui.Register(mux)
	srv := httptest.NewServer(authSvc.Wrap(mux))
	defer srv.Close()

	request := func(method, path string, form url.Values) (int, string) {
		t.Helper()
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(form.Encode()))
		req.Header.Set("Authorization", "Bearer "+secret)
		if form != nil {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("HX-Request", "true")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(raw)
	}
	checked := func(html string) string {
		var out []string
		for _, m := range regexp.MustCompile(`name="channel" value="([a-z-]+)" checked`).FindAllStringSubmatch(html, -1) {
			out = append(out, m[1])
		}
		return strings.Join(out, ",")
	}

	code, html := request(http.MethodGet, "/settings", nil)
	if code != http.StatusOK || checked(html) != "app,home-assistant" || !strings.Contains(html, ">kitchen dot</option>") {
		t.Fatalf("settings page = %d, checked %q", code, checked(html))
	}

	code, html = request(http.MethodPost, "/ui/notification-settings", url.Values{
		"channel": {"home-assistant", "satellite"}, "satellite": {"assist_satellite.kitchen_dot"},
	})
	if code != http.StatusOK || checked(html) != "home-assistant,satellite" || !strings.Contains(html, "Saved.") {
		t.Fatalf("save = %d, checked %q: %s", code, checked(html), html)
	}
	if _, html = request(http.MethodGet, "/settings", nil); checked(html) != "home-assistant,satellite" {
		t.Fatalf("the choice was not kept: %q", checked(html))
	}

	// Nothing chosen is refused with an explanation, and the old choice stays.
	if code, html = request(http.MethodPost, "/ui/notification-settings", url.Values{}); code != http.StatusOK ||
		!strings.Contains(html, "choose at least one") || checked(html) != "home-assistant,satellite" {
		t.Fatalf("empty choice = %d: %s", code, html)
	}
	if bob, _ := notifySvc.Settings(context.Background(), "bob"); bob.Chosen {
		t.Fatal("alice's choice changed bob's")
	}
}
