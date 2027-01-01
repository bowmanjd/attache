package main

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bowmanjd/attache/internal/localsocket"
)

func TestBrowserCommand(t *testing.T) {
	dir, err := os.MkdirTemp("", "cmd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	long := strings.Repeat("- text: a line of the page\n", 4000) + "- button \"Last\" [e9]\n"
	answers := map[string]any{
		"/browser/open":       map[string]any{"url": "https://example.org/", "tab_id": "t1", "http_status": 404},
		"/browser/snapshot":   map[string]any{"url": "https://example.org/", "tab_id": "t1", "snapshot": long},
		"/browser/screenshot": map[string]any{"data": "cGljdHVyZQ==", "warning": "The current model cannot look at images."},
		"/browser/tabs":       map[string]any{"tabs": []any{map[string]any{"tab_id": "t1", "url": "https://example.org/", "title": "Example", "active": true}}},
	}
	var path, sent string
	socket := filepath.Join(dir, "s.sock")
	srv, err := localsocket.Listen(socket, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		path, sent = r.URL.Path, string(raw)
		answer, ok := answers[path]
		if !ok {
			answer = map[string]any{"ok": true}
		}
		_ = json.NewEncoder(w).Encode(answer)
	}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	t.Setenv(localsocket.ConversationEnv, socket)
	picture := filepath.Join(dir, "page.png")
	t.Setenv("TMPDIR", dir)

	for _, tc := range []struct {
		stdin, args, path, sent, out string
	}{
		{"", "open https://example.org", "/browser/open", `{"url":"https://example.org"}`, "HTTP status 404"},
		{"", "open --new-tab https://example.org", "/browser/tabs", `{"action":"open","url":"https://example.org"}`, "URL: "},
		{"", "snapshot --tab t1", "/browser/snapshot", `{"tab_id":"t1"}`, "Lines 1 to 1481 of 4001. Continue with --start 1482"},
		{"", "snapshot --start 4001", "/browser/snapshot", `{}`, "[e9]"},
		{"", "snapshot --all", "/browser/snapshot", `{}`, "[e9]"},
		{"", "click e5 --double", "/browser/click", `{"ref":"e5","double_click":true}`, "Clicked e5."},
		{"", "type e5 pumps --submit", "/browser/type", `{"ref":"e5","text":"pumps","submit":true}`, "Typed into e5."},
		{"costs $5\n", "type e5 --clear", "/browser/type", `{"ref":"e5","text":"costs $5","clear":true}`, "Typed into e5."},
		{"", "select e7 monthly", "/browser/select", `{"ref":"e7","value":"monthly"}`, "Selected monthly in e7."},
		{"", "press Enter", "/browser/press", `{"key":"Enter"}`, "Pressed Enter."},
		{"", "scroll down 800", "/browser/scroll", `{"direction":"down","amount":800}`, "Scrolled down."},
		{"", "back", "/browser/back", `{}`, "URL: "},
		{"", "wait", "/browser/wait", `{}`, "loaded"},
		{"", "wait Results --timeout 20s", "/browser/wait", `{"text":"Results","ms":20000}`, `Found "Results"`},
		{"", "screenshot " + picture, "/browser/screenshot", `{}`, "cannot look at images"},
		{"", "screenshot --full-page", "/browser/screenshot", `{"full_page":true}`, "File: " + dir + "/browser-"},
		{"", "tabs", "/browser/tabs", `{"action":"list"}`, "t1 (current) https://example.org/ Example"},
		{"", "tab t2", "/browser/tabs", `{"action":"activate","tab_id":"t2"}`, "Switched to tab t2."},
		{"", "close", "/browser/tabs", `{"action":"close"}`, "Closed the tab."},
		{"", "ask-person Sign-in", "/browser/ask-person", `{"reason":"Sign-in"}`, ""},
	} {
		path, sent = "", ""
		out, err := command(tc.stdin, append([]string{"browser"}, strings.Fields(tc.args)...)...)
		if err != nil || path != tc.path || sent != tc.sent || !strings.Contains(out, tc.out) {
			t.Errorf("%s: %v, sent %s %s, printed:\n%.300s", tc.args, err, path, sent, out)
		}
		if len(out) > 50_000 && !strings.Contains(tc.args, "--all") {
			t.Errorf("%s printed %d bytes, more than the agent keeps", tc.args, len(out))
		}
	}
	if raw, err := os.ReadFile(picture); err != nil || string(raw) != "picture" {
		t.Errorf("picture = %q, %v", raw, err)
	}
	for _, args := range []string{"", "fly", "open", "click", "type e5", "scroll down far", "snapshot --start 5000"} {
		if out, err := command("", append([]string{"browser"}, strings.Fields(args)...)...); err == nil {
			t.Errorf("%q succeeded:\n%.300s", args, out)
		}
	}
}
