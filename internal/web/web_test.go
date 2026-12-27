package web_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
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

func TestWebSearchPaginationArchiveDeleteAndOnDemandToolSteps(t *testing.T) {
	dir := t.TempDir()
	transcriptDir := filepath.Join(dir, "transcripts")
	cfg := config.Default()
	cfg.StateDir = dir
	cfg.Transcripts = config.TranscriptsConfig{
		MemberDirTemplate: filepath.Join(transcriptDir, "{member}", "conversations"),
		HouseholdDir:      filepath.Join(transcriptDir, "shared", "conversations"),
	}

	st, err := store.Open(cfg.DBPath())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	hub := events.NewHub(64)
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
		},
		OnEvent: chatSvc.HandleAgentEvent,
	})
	chatSvc.SetAgentManager(mgr)

	api := httpapi.New(httpapi.Options{DevMember: "alice", Chat: chatSvc, Hub: hub})
	ui, err := web.New(web.Options{Chat: chatSvc, Hub: hub, PageSize: 2})
	if err != nil {
		t.Fatalf("web.New: %v", err)
	}

	mux := http.NewServeMux()
	api.Register(mux)
	ui.Register(mux)
	srv := httptest.NewServer(api.Wrap(mux))
	defer func() {
		srv.Close()
		chatSvc.Close()
		_ = mgr.Shutdown(context.Background())
		_ = st.Close()
	}()

	// Create a Conversation and send 2 turns (1 normal + 1 TOOL = 4 messages).
	conv, err := chatSvc.CreateConversation(context.Background(), "alice", "", "web")
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}

	sseCtx, sseCancel := context.WithCancel(context.Background())
	defer sseCancel()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, srv.URL+"/ui/events?conversation_id="+conv.ID, nil)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("GET /ui/events: %v", err)
	}
	defer sseResp.Body.Close()
	reader := bufio.NewReader(sseResp.Body)
	_ = readNextSSEData(t, reader) // connected

	// Turn 1
	r1, err := http.PostForm(srv.URL+"/ui/conversations/"+conv.ID+"/messages", url.Values{"body": {"Parsnip soup ideas"}})
	if err != nil {
		t.Fatalf("POST turn 1: %v", err)
	}
	r1.Body.Close()
	for {
		data := readNextSSEData(t, reader)
		if strings.Contains(data, `hx-target="#message-list"`) && strings.Contains(data, "Echo: Parsnip soup ideas") {
			break
		}
	}

	// Turn 2 with TOOL execution: verify live status line and collapsed <details> with lazy hx-get.
	r2, err := http.PostForm(srv.URL+"/ui/conversations/"+conv.ID+"/messages", url.Values{"body": {"TOOL check rosemary"}})
	if err != nil {
		t.Fatalf("POST turn 2: %v", err)
	}
	r2.Body.Close()
	var sawStatusLine, sawCollapsedDetails bool
	for !sawCollapsedDetails {
		data := readNextSSEData(t, reader)
		if strings.Contains(data, `hx-target="#stream-status"`) && (strings.Contains(data, "Thinking...") || strings.Contains(data, "Using web_search...")) {
			sawStatusLine = true
		}
		if strings.Contains(data, `hx-target="#message-list"`) && strings.Contains(data, "Used 1 tool") {
			sawCollapsedDetails = true
			if !strings.Contains(data, "/steps") {
				t.Fatalf("expected lazy /steps hx-get in collapsed details: %s", data)
			}
		}
	}
	if !sawStatusLine {
		t.Error("expected live #stream-status partial during tool execution")
	}

	// Page load /c/{id} must paginate (PageSize=2 -> shows #history-loader and native delete <dialog>).
	pageResp, err := http.Get(srv.URL + "/c/" + conv.ID)
	if err != nil {
		t.Fatalf("GET /c/%s: %v", conv.ID, err)
	}
	pageBytes, _ := io.ReadAll(pageResp.Body)
	pageResp.Body.Close()
	pageHTML := string(pageBytes)
	if !strings.Contains(pageHTML, `id="history-loader"`) {
		t.Fatalf("expected #history-loader for paginated older messages:\n%s", pageHTML)
	}
	if !strings.Contains(pageHTML, "/ui/conversations/"+conv.ID+"/dialogs/delete") {
		t.Fatalf("expected Delete in the chat's menu:\n%s", pageHTML)
	}
	if strings.Contains(pageHTML, "Echo: Parsnip soup ideas") {
		t.Fatalf("older turn 1 message should not appear on latest page of size 2")
	}

	// Extract ?before=<id> URL and load older page.
	msgs, err := chatSvc.ListMessages(context.Background(), "alice", conv.ID, store.MessageListOptions{Limit: 10})
	if err != nil || len(msgs) != 4 {
		t.Fatalf("expected 4 messages, got %d err=%v", len(msgs), err)
	}
	beforeURL := srv.URL + "/ui/conversations/" + conv.ID + "/messages?before=" + strconv.FormatInt(msgs[2].ID, 10)
	olderResp, err := http.Get(beforeURL)
	if err != nil {
		t.Fatalf("GET older messages: %v", err)
	}
	olderBytes, _ := io.ReadAll(olderResp.Body)
	olderResp.Body.Close()
	olderHTML := string(olderBytes)
	if !strings.Contains(olderHTML, "Echo: Parsnip soup ideas") {
		t.Fatalf("older page missing turn 1 reply:\n%s", olderHTML)
	}
	if strings.Contains(olderHTML, `id="history-loader"`) {
		t.Fatalf("oldest page should not render another #history-loader:\n%s", olderHTML)
	}

	// On-demand /ui/.../steps HTML fragment works after pi process exits.
	_, _ = mgr.CloseConversation(context.Background(), conv.ID)
	stepsURL := srv.URL + "/ui/conversations/" + conv.ID + "/messages/" + strconv.FormatInt(msgs[3].ID, 10) + "/steps"
	stepsResp, err := http.Get(stepsURL)
	if err != nil {
		t.Fatalf("GET %s: %v", stepsURL, err)
	}
	stepsBytes, _ := io.ReadAll(stepsResp.Body)
	stepsResp.Body.Close()
	stepsHTML := string(stepsBytes)
	if !strings.Contains(stepsHTML, "Planning a web search.") || !strings.Contains(stepsHTML, "web_search") {
		t.Fatalf("steps HTML missing thinking or web_search details:\n%s", stepsHTML)
	}

	// Rename and Archive via UI endpoints, then verify sidebar live search finds archived Conversation.
	renResp, err := http.PostForm(srv.URL+"/ui/conversations/"+conv.ID+"/rename", url.Values{"title": {"Rosemary Soup Plan"}})
	if err != nil {
		t.Fatalf("POST rename: %v", err)
	}
	renResp.Body.Close()

	archResp, err := http.PostForm(srv.URL+"/ui/conversations/"+conv.ID+"/archive", url.Values{"archived": {"true"}})
	if err != nil {
		t.Fatalf("POST archive: %v", err)
	}
	archResp.Body.Close()

	// Default sidebar hides archived Conversation.
	defSidebarResp, _ := http.Get(srv.URL + "/ui/conversations")
	defSidebarBytes, _ := io.ReadAll(defSidebarResp.Body)
	defSidebarResp.Body.Close()
	if strings.Contains(string(defSidebarBytes), "Rosemary Soup Plan") {
		t.Fatalf("archived conversation leaked into default sidebar:\n%s", string(defSidebarBytes))
	}

	// Live search finds archived Conversation by title/body.
	searchResp, _ := http.Get(srv.URL + "/ui/conversations?q=Rosemary")
	searchBytes, _ := io.ReadAll(searchResp.Body)
	searchResp.Body.Close()
	if !strings.Contains(string(searchBytes), "Rosemary Soup Plan") {
		t.Fatalf("sidebar search did not find archived conversation:\n%s", string(searchBytes))
	}

	// Hard Delete via UI removes Conversation and redirects to /.
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	delResp, err := noRedirect.PostForm(srv.URL+"/ui/conversations/"+conv.ID+"/delete", url.Values{})
	if err != nil {
		t.Fatalf("POST delete: %v", err)
	}
	delResp.Body.Close()
	if delResp.Header.Get("Location") != "/" && delResp.Header.Get("HX-Redirect") != "/" {
		t.Fatalf("expected redirect to / after delete, got Location=%q HX-Redirect=%q status=%d",
			delResp.Header.Get("Location"), delResp.Header.Get("HX-Redirect"), delResp.StatusCode)
	}

	transcriptPath := filepath.Join(transcriptDir, "alice", "conversations", conv.CreatedAt[:10]+"_"+conv.ID+".md")
	if _, err := os.Stat(transcriptPath); !os.IsNotExist(err) {
		t.Fatalf("expected transcript deleted after UI delete, stat err=%v", err)
	}
}

func TestWebAttachmentsComposerAndSlashAutocomplete(t *testing.T) {
	dir := t.TempDir()
	skillsDir := filepath.Join(dir, "skills")
	recipeDir := filepath.Join(skillsDir, "recipes")
	if err := os.MkdirAll(recipeDir, 0o750); err != nil {
		t.Fatalf("mkdir skills: %v", err)
	}
	if err := os.WriteFile(filepath.Join(recipeDir, "SKILL.md"), []byte("---\nname: recipes\ndescription: Family recipe lookup\n---\n# Recipes\n"), 0o644); err != nil {
		t.Fatalf("write SKILL.md: %v", err)
	}

	cfg := config.Default()
	cfg.StateDir = dir
	cfg.Pi.SkillsDir = skillsDir
	cfg.Pi.ExtraSlashCommands = []string{"/export"}
	logPath := filepath.Join(dir, "fake-pi.log")

	st, err := store.Open(cfg.DBPath())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	hub := events.NewHub(64)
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
		chatSvc.Close()
		_ = mgr.Shutdown(context.Background())
		_ = st.Close()
	}()

	conv, err := chatSvc.CreateConversation(context.Background(), "alice", "Photos", "web")
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}

	// 1. Initial GET /c/{id} renders composer inputs, camera capture, and slash autocomplete menu.
	pageResp, err := http.Get(srv.URL + "/c/" + conv.ID)
	if err != nil {
		t.Fatalf("GET /c/{id}: %v", err)
	}
	pageBytes, _ := io.ReadAll(pageResp.Body)
	pageResp.Body.Close()
	pageHTML := string(pageBytes)

	for _, want := range []string{
		`accept="image/*"`,
		`capture="environment"`,
		`class="attachment-previews"`,
		`data-command="/new"`,
		`data-command="/model"`,
		`data-command="/thinking"`,
		`data-command="/compact"`,
		`data-command="/skill:recipes"`,
		`data-command="/export"`,
	} {
		if !strings.Contains(pageHTML, want) {
			t.Fatalf("page HTML missing %q", want)
		}
	}
	if strings.Contains(pageHTML, "style=") {
		t.Fatalf("rendered page HTML contains forbidden inline style attribute")
	}

	// 2. Upload PNG via /api/v1/attachments.
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	img.Set(0, 0, color.RGBA{R: 50, G: 120, B: 220, A: 255})
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	upReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/attachments", bytes.NewReader(pngBuf.Bytes()))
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
	if upResp.StatusCode != http.StatusCreated || att.ID == "" {
		t.Fatalf("upload failed: status=%d id=%q", upResp.StatusCode, att.ID)
	}

	// 3. Open /ui/events SSE stream and post message with attachment_ids via /ui/conversations/{id}/messages.
	sseCtx, sseCancel := context.WithCancel(context.Background())
	defer sseCancel()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, srv.URL+"/ui/events?conversation_id="+conv.ID, nil)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("GET /ui/events: %v", err)
	}
	defer sseResp.Body.Close()
	sseReader := bufio.NewReader(sseResp.Body)
	_ = readNextSSEData(t, sseReader) // connected

	formVals := url.Values{
		"body":           {"Check this photo"},
		"attachment_ids": {att.ID},
	}
	postReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/ui/conversations/"+conv.ID+"/messages", strings.NewReader(formVals.Encode()))
	postReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	postReq.Header.Set("HX-Request", "true")
	postResp, err := http.DefaultClient.Do(postReq)
	if err != nil {
		t.Fatalf("POST /ui/conversations/{id}/messages: %v", err)
	}
	postResp.Body.Close()
	if postResp.StatusCode != http.StatusOK {
		t.Fatalf("POST message status = %d, want 200", postResp.StatusCode)
	}

	wantImgURL := "/api/v1/conversations/" + conv.ID + "/attachments/" + att.ID
	sawLiveThumb := false
	sawReply := false
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && (!sawLiveThumb || !sawReply) {
		chunk := readNextSSEData(t, sseReader)
		if strings.Contains(chunk, "<figure") && strings.Contains(chunk, wantImgURL) {
			sawLiveThumb = true
		}
		if strings.Contains(chunk, "Echo: Check this photo") {
			sawReply = true
		}
	}
	if !sawLiveThumb {
		t.Fatalf("live SSE message_created partial did not include <figure>/<img> for %s", wantImgURL)
	}
	if !sawReply {
		t.Fatalf("did not receive assistant reply on SSE")
	}

	// 4. Reload /c/{id}: history renders thumbnail AND slash menu includes /skill:weather from running agent process.
	reloadResp, err := http.Get(srv.URL + "/c/" + conv.ID)
	if err != nil {
		t.Fatalf("reload GET /c/{id}: %v", err)
	}
	reloadBytes, _ := io.ReadAll(reloadResp.Body)
	reloadResp.Body.Close()
	reloadHTML := string(reloadBytes)
	if !strings.Contains(reloadHTML, "<figure") || !strings.Contains(reloadHTML, wantImgURL) {
		t.Fatalf("reloaded Conversation history missing attachment thumbnail %s", wantImgURL)
	}
	if !strings.Contains(reloadHTML, `data-command="/skill:weather"`) {
		t.Fatalf("reloaded slash menu missing /skill:weather from running agent process")
	}

	// 5. /model, /thinking, and configured /export succeed without error alert, while unknown /bogus returns alert.
	for _, cmd := range []string{"/model", "/thinking", "/export"} {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/ui/conversations/"+conv.ID+"/messages",
			strings.NewReader(url.Values{"body": {cmd}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("HX-Request", "true")
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST %s: %v", cmd, err)
		}
		b, _ := io.ReadAll(r.Body)
		r.Body.Close()
		if r.StatusCode != http.StatusOK || strings.Contains(string(b), `role="alert"`) {
			t.Fatalf("POST %s returned status=%d body=%s, expected success without alert", cmd, r.StatusCode, string(b))
		}
	}

	bogusReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/ui/conversations/"+conv.ID+"/messages",
		strings.NewReader(url.Values{"body": {"/bogus"}}.Encode()))
	bogusReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	bogusReq.Header.Set("HX-Request", "true")
	bogusResp, _ := http.DefaultClient.Do(bogusReq)
	bogusBytes, _ := io.ReadAll(bogusResp.Body)
	bogusResp.Body.Close()
	if !strings.Contains(string(bogusBytes), `role="alert"`) {
		t.Fatalf("expected error alert for /bogus, got: %s", string(bogusBytes))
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
