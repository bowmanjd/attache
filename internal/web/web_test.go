package web_test

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bowmanjd/attache/internal/agent"
	"github.com/bowmanjd/attache/internal/agent/fakepi"
	"github.com/bowmanjd/attache/internal/chat"
	"github.com/bowmanjd/attache/internal/config"
	"github.com/bowmanjd/attache/internal/events"
	"github.com/bowmanjd/attache/internal/httpapi"
	"github.com/bowmanjd/attache/internal/store"
	"github.com/bowmanjd/attache/internal/web"
)

func TestMain(m *testing.M) {
	fakepi.MaybeRun()
	os.Exit(m.Run())
}

func TestSplitMarkdownBlocks(t *testing.T) {
	input := "First para.\n\n```go\nfunc a() {\n\n\treturn\n}\n```\n\nTrailing line"
	finished, trailing := web.SplitMarkdownBlocks(input)

	if len(finished) != 2 {
		t.Fatalf("len(finished) = %d (%q), want 2", len(finished), finished)
	}
	if finished[0] != "First para." {
		t.Errorf("finished[0] = %q", finished[0])
	}
	if !strings.HasPrefix(finished[1], "```go") || !strings.HasSuffix(finished[1], "```") {
		t.Errorf("finished[1] = %q", finished[1])
	}
	if trailing != "Trailing line" {
		t.Errorf("trailing = %q, want %q", trailing, "Trailing line")
	}

	// Unclosed fence must remain in trailing so it is never flushed half-formed.
	unclosed := "Intro.\n\n```python\ndef x():\n\n    return 1"
	f2, tr2 := web.SplitMarkdownBlocks(unclosed)
	if len(f2) != 1 || f2[0] != "Intro." {
		t.Fatalf("unclosed finished = %q, want [Intro.]", f2)
	}
	if !strings.HasPrefix(tr2, "```python") {
		t.Fatalf("unclosed trailing = %q", tr2)
	}
}

func TestMarkdownEscapesRawHTMLAndHighlightsCode(t *testing.T) {
	r := web.NewRenderer()
	html, err := r.RenderMarkdown("Hello\n\n```go\nfunc main() {}\n```\n\n<script>alert(1)</script>")
	if err != nil {
		t.Fatalf("RenderMarkdown: %v", err)
	}
	out := string(html)
	if strings.Contains(out, "<script>") {
		t.Fatalf("raw <script> leaked into rendered HTML: %s", out)
	}
	if !strings.Contains(out, `class="chroma"`) {
		t.Fatalf("expected chroma syntax highlighting class in HTML: %s", out)
	}
	if !strings.Contains(out, "data-copy-code") {
		t.Fatalf("expected copy-code button in rendered code block: %s", out)
	}
}

func TestWebShellStreamingPartialsAndResync(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.StateDir = dir
	logPath := filepath.Join(dir, "fake-pi.log")

	st, err := store.Open(cfg.DBPath())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	hub := events.NewHub(4)
	chatSvc := chat.NewService(cfg, st, nil, hub)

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
			"FAKE_PI_LOG=" + logPath,
		},
		OnEvent: chatSvc.HandleAgentEvent,
	})
	chatSvc.SetAgentManager(mgr)

	api := httpapi.New(httpapi.Options{DevMember: "alice", Chat: chatSvc, Hub: hub})
	ui, err := web.New(web.Options{Chat: chatSvc, Hub: hub})
	if err != nil {
		t.Fatalf("web.New: %v", err)
	}

	mux := http.NewServeMux()
	api.Register(mux)
	ui.Register(mux)
	srv := httptest.NewServer(api.Wrap(mux))
	defer func() {
		srv.Close()
		_ = mgr.Shutdown(context.Background())
		_ = st.Close()
	}()

	// Verify static assets load.
	for _, asset := range []string{
		"/static/css/variables.css",
		"/static/css/app.css",
		"/static/css/chroma.css",
		"/static/vendor/htmx.min.js",
		"/static/vendor/hx-sse.min.js",
		"/static/js/composer.js",
		"/static/js/scroller.js",
		"/static/js/presence-push.js",
	} {
		r, err := http.Get(srv.URL + asset)
		if err != nil || r.StatusCode != http.StatusOK {
			t.Fatalf("GET %s failed: err=%v status=%v", asset, err, r)
		}
		r.Body.Close()
	}

	// Create a Conversation via /ui/conversations (disable auto-redirect so we can inspect HX-Redirect / Location).
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	createResp, err := noRedirect.PostForm(srv.URL+"/ui/conversations", url.Values{})
	if err != nil {
		t.Fatalf("POST /ui/conversations: %v", err)
	}
	createResp.Body.Close()
	loc := createResp.Header.Get("Location")
	if loc == "" {
		loc = createResp.Header.Get("HX-Redirect")
	}
	if !strings.HasPrefix(loc, "/c/") {
		t.Fatalf("expected redirect to /c/{id}, got %q (status %d)", loc, createResp.StatusCode)
	}
	convID := strings.TrimPrefix(loc, "/c/")

	// GET /c/{id} renders the semantic shell with htmx 4 hx-sse:connect.
	pageResp, err := http.Get(srv.URL + loc)
	if err != nil {
		t.Fatalf("GET %s: %v", loc, err)
	}
	pageBytes, _ := io.ReadAll(pageResp.Body)
	pageResp.Body.Close()
	pageHTML := string(pageBytes)
	if !strings.Contains(pageHTML, `hx-sse:connect="/ui/events?conversation_id=`+convID) {
		t.Fatalf("missing hx-sse:connect in page HTML")
	}
	if !strings.Contains(pageHTML, "<attache-scroller") || !strings.Contains(pageHTML, "<attache-composer") {
		t.Fatalf("missing custom elements in page HTML")
	}

	// Unknown slash command via /ui/conversations/{id}/messages returns "unknown command" without spawning pi.
	badResp, err := http.PostForm(srv.URL+"/ui/conversations/"+convID+"/messages", url.Values{"body": {"/nope"}})
	if err != nil {
		t.Fatalf("POST unknown command: %v", err)
	}
	badBytes, _ := io.ReadAll(badResp.Body)
	badResp.Body.Close()
	if !strings.Contains(strings.ToLower(string(badBytes)), "unknown command") {
		t.Fatalf("expected unknown command HTML feedback, got: %s", string(badBytes))
	}
	if _, err := os.Stat(logPath); err == nil {
		t.Fatal("pi process should not spawn for unknown slash command")
	}

	// Open /ui/events SSE stream and send MARKDOWN prompt.
	sseCtx, sseCancel := context.WithCancel(context.Background())
	defer sseCancel()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, srv.URL+"/ui/events?conversation_id="+convID, nil)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("GET /ui/events: %v", err)
	}
	defer sseResp.Body.Close()
	reader := bufio.NewReader(sseResp.Body)

	msgResp, err := http.PostForm(srv.URL+"/ui/conversations/"+convID+"/messages", url.Values{"body": {"MARKDOWN"}})
	if err != nil {
		t.Fatalf("POST MARKDOWN: %v", err)
	}
	msgResp.Body.Close()

	var sawFinishedPartial, sawChroma, sawFinalMessage bool
	var leakedScript bool
	deadline := time.Now().Add(5 * time.Second)
	for !sawFinalMessage && time.Now().Before(deadline) {
		data := readNextSSEData(t, reader)
		if strings.Contains(data, "<script>") {
			leakedScript = true
		}
		if strings.Contains(data, `hx-target="#stream-finished"`) {
			sawFinishedPartial = true
		}
		if strings.Contains(data, `class="chroma"`) {
			sawChroma = true
		}
		if strings.Contains(data, `hx-target="#message-list"`) && strings.Contains(data, "Trailing paragraph.") {
			sawFinalMessage = true
		}
	}
	if leakedScript {
		t.Fatal("raw <script> tag leaked into SSE HTML fragment")
	}
	if !sawFinishedPartial {
		t.Error("expected finished Markdown block flushed to #stream-finished")
	}
	if !sawChroma {
		t.Error("expected Chroma highlighted code in SSE HTML fragments")
	}
	if !sawFinalMessage {
		t.Fatal("did not receive final persisted message partial over /ui/events")
	}

	// Reconnect with stale boot Last-Event-ID -> emits resync partial replacing #message-list from SQLite.
	resyncCtx, resyncCancel := context.WithCancel(context.Background())
	defer resyncCancel()
	resyncReq, _ := http.NewRequestWithContext(resyncCtx, http.MethodGet, srv.URL+"/ui/events?conversation_id="+convID, nil)
	resyncReq.Header.Set("Last-Event-ID", "staleboot:1")
	resyncResp, err := http.DefaultClient.Do(resyncReq)
	if err != nil {
		t.Fatalf("resync GET /ui/events: %v", err)
	}
	defer resyncResp.Body.Close()
	resyncReader := bufio.NewReader(resyncResp.Body)
	_ = readNextSSEData(t, resyncReader) // connected
	resyncData := readNextSSEData(t, resyncReader)
	if !strings.Contains(resyncData, `hx-target="#message-list"`) || !strings.Contains(resyncData, "Trailing paragraph.") {
		t.Fatalf("expected resync partial with persisted messages, got: %s", resyncData)
	}
}

func readNextSSEData(t *testing.T, r *bufio.Reader) string {
	t.Helper()
	ch := make(chan string, 1)
	errCh := make(chan error, 1)
	go func() {
		var dataLines []string
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				errCh <- err
				return
			}
			line = strings.TrimRight(line, "\r\n")
			if line == "" {
				if len(dataLines) > 0 {
					ch <- strings.Join(dataLines, "\n")
					return
				}
				continue
			}
			if strings.HasPrefix(line, "data:") {
				v := strings.TrimPrefix(line, "data:")
				v = strings.TrimPrefix(v, " ")
				dataLines = append(dataLines, v)
			}
		}
	}()

	select {
	case d := <-ch:
		return d
	case err := <-errCh:
		t.Fatalf("read SSE data: %v", err)
		return ""
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for SSE data")
		return ""
	}
}
