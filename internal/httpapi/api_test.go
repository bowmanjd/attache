package httpapi_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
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
)

func TestMain(m *testing.M) {
	fakepi.MaybeRun()
	os.Exit(m.Run())
}

type testEnv struct {
	server        *httptest.Server
	cfg           *config.Config
	store         *store.Store
	hub           *events.Hub
	agent         *agent.Manager
	chat          *chat.Service
	logPath       string
	transcriptDir string
}

func newTestEnv(t *testing.T, ringCap int, cfgMods ...func(*config.Config)) *testEnv {
	t.Helper()
	dir := t.TempDir()
	transcriptDir := filepath.Join(dir, "transcripts")
	cfg := config.Default()
	cfg.StateDir = dir
	cfg.Transcripts = config.TranscriptsConfig{
		MemberDirTemplate: filepath.Join(transcriptDir, "{member}", "conversations"),
		HouseholdDir:      filepath.Join(transcriptDir, "shared", "conversations"),
	}
	for _, mod := range cfgMods {
		if mod != nil {
			mod(cfg)
		}
	}
	logPath := filepath.Join(dir, "fake-pi.log")

	st, err := store.Open(cfg.DBPath())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	hub := events.NewHub(ringCap)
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

	api := httpapi.New(httpapi.Options{
		DevMember:      "alice",
		Chat:           chatSvc,
		Hub:            hub,
		AgentCallbacks: mgr,
	})
	mux := http.NewServeMux()
	api.Register(mux)
	srv := httptest.NewServer(api.Wrap(mux))

	t.Cleanup(func() {
		srv.Close()
		chatSvc.Close()
		_ = mgr.Shutdown(context.Background())
		_ = st.Close()
	})

	return &testEnv{
		server:        srv,
		cfg:           cfg,
		store:         st,
		hub:           hub,
		agent:         mgr,
		chat:          chatSvc,
		logPath:       logPath,
		transcriptDir: transcriptDir,
	}
}

func TestDevModeRejectsProxyForwardingHeaders(t *testing.T) {
	env := newTestEnv(t, 64)

	headers := []string{
		"Forwarded",
		"X-Forwarded-For",
		"X-Forwarded-Host",
		"X-Forwarded-Proto",
		"X-Real-IP",
		"X-Authentik-Username",
		"X-Authentik-Groups",
	}

	for _, h := range headers {
		t.Run(h, func(t *testing.T) {
			req, _ := http.NewRequest(http.MethodGet, env.server.URL+"/api/v1/me", nil)
			req.Header.Set(h, "spoofed")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("Do: %v", err)
			}
			defer resp.Body.Close()

			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf("header %s status = %d, want 403", h, resp.StatusCode)
			}
			var body struct {
				Error struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
				t.Fatalf("decode error envelope: %v", err)
			}
			if body.Error.Code == "" || body.Error.Message == "" {
				t.Fatalf("incomplete error envelope: %+v", body)
			}
		})
	}
}

func TestEndToEndChatStreamingSlashCommandsAndSSEReplay(t *testing.T) {
	env := newTestEnv(t, 4)

	// 1. Check /api/v1/me.
	resp, err := http.Get(env.server.URL + "/api/v1/me")
	if err != nil {
		t.Fatalf("GET /api/v1/me: %v", err)
	}
	var me struct {
		Member string `json:"member"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&me)
	resp.Body.Close()
	if me.Member != "alice" {
		t.Fatalf("me.Member = %q, want alice", me.Member)
	}

	// 2. Create a Conversation.
	conv := createConversation(t, env.server.URL)

	// 3. Unknown slash command must return 400 "unknown command" without spawning pi.
	badStatus, badBody := postJSON(t, env.server.URL+"/api/v1/conversations/"+conv.ID+"/messages", map[string]any{
		"body": "/bogus arg",
	})
	if badStatus != http.StatusBadRequest {
		t.Fatalf("unknown command status = %d, want 400 (body: %s)", badStatus, badBody)
	}
	if !strings.Contains(strings.ToLower(badBody), "unknown command") {
		t.Fatalf("expected 'unknown command' in error body, got %s", badBody)
	}
	if _, err := os.Stat(env.logPath); err == nil {
		t.Fatalf("fake-pi was spawned for unknown slash command")
	}

	// 4. Open SSE stream on /api/v1/events.
	sseCtx, sseCancel := context.WithCancel(context.Background())
	defer sseCancel()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, env.server.URL+"/api/v1/events", nil)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("GET /api/v1/events: %v", err)
	}
	defer sseResp.Body.Close()
	reader := bufio.NewReader(sseResp.Body)

	connEv := readSSEFrame(t, reader)
	if connEv.Event != events.TypeConnected {
		t.Fatalf("first SSE event = %q, want connected", connEv.Event)
	}

	// 5. Send a normal message and watch streaming deltas + completion.
	stCode, _ := postJSON(t, env.server.URL+"/api/v1/conversations/"+conv.ID+"/messages", map[string]any{
		"body": "Hello Atty, how are you doing today?",
	})
	if stCode != http.StatusCreated && stCode != http.StatusOK {
		t.Fatalf("send message status = %d", stCode)
	}

	var sawDelta, sawCompleted bool
	var firstEventID, completedEventID string
	for !sawCompleted {
		ev := readSSEFrame(t, reader)
		if firstEventID == "" && ev.ID != "" {
			firstEventID = ev.ID
		}
		if ev.Event == events.TypeAnswerDelta {
			sawDelta = true
		}
		if ev.Event == events.TypeMessageCompleted {
			sawCompleted = true
			completedEventID = ev.ID
		}
	}
	if !sawDelta {
		t.Error("expected at least one answer_delta SSE event")
	}

	// 6. Verify persisted messages & immediate snippet title.
	msgResp, err := http.Get(env.server.URL + "/api/v1/conversations/" + conv.ID + "/messages")
	if err != nil {
		t.Fatalf("GET messages: %v", err)
	}
	var msgList struct {
		Messages []store.Message `json:"messages"`
	}
	_ = json.NewDecoder(msgResp.Body).Decode(&msgList)
	msgResp.Body.Close()
	if len(msgList.Messages) != 2 {
		t.Fatalf("expected 2 persisted messages, got %d", len(msgList.Messages))
	}
	if msgList.Messages[1].BodyMarkdown != "Echo: Hello Atty, how are you doing today?" {
		t.Fatalf("assistant reply = %q", msgList.Messages[1].BodyMarkdown)
	}

	// 7. Slash command /new creates a fresh Conversation without sending to pi.
	newStatus, newBody := postJSON(t, env.server.URL+"/api/v1/conversations/"+conv.ID+"/messages", map[string]any{
		"body": "/new",
	})
	if newStatus != http.StatusCreated && newStatus != http.StatusOK {
		t.Fatalf("/new status = %d body = %s", newStatus, newBody)
	}
	var newRes chat.SendMessageResult
	_ = json.Unmarshal([]byte(newBody), &newRes)
	if newRes.Action != "new_conversation" || newRes.Conversation == nil || newRes.Conversation.ID == conv.ID {
		t.Fatalf("/new result = %+v", newRes)
	}

	// 8. Slash command /compact succeeds.
	compStatus, compBody := postJSON(t, env.server.URL+"/api/v1/conversations/"+conv.ID+"/messages", map[string]any{
		"body": "/compact",
	})
	if compStatus != http.StatusOK {
		t.Fatalf("/compact status = %d body = %s", compStatus, compBody)
	}

	// 9. Reconnect with expired Last-Event-ID (ringCap=4) must emit resync.
	resyncCtx, resyncCancel := context.WithCancel(context.Background())
	defer resyncCancel()
	resyncReq, _ := http.NewRequestWithContext(resyncCtx, http.MethodGet, env.server.URL+"/api/v1/events", nil)
	resyncReq.Header.Set("Last-Event-ID", firstEventID)
	resyncResp, err := http.DefaultClient.Do(resyncReq)
	if err != nil {
		t.Fatalf("resync SSE request: %v", err)
	}
	defer resyncResp.Body.Close()
	resyncReader := bufio.NewReader(resyncResp.Body)
	_ = readSSEFrame(t, resyncReader) // connected
	next := readSSEFrame(t, resyncReader)
	if next.Event != events.TypeResync {
		t.Fatalf("expected resync on expired Last-Event-ID (%s, completed=%s), got %q", firstEventID, completedEventID, next.Event)
	}
}

func TestSteerAndAbortOverHTTP(t *testing.T) {
	env := newTestEnv(t, 64)
	conv := createConversation(t, env.server.URL)

	sseCtx, sseCancel := context.WithCancel(context.Background())
	defer sseCancel()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, env.server.URL+"/api/v1/events?conversation_id="+conv.ID, nil)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("SSE: %v", err)
	}
	defer sseResp.Body.Close()
	reader := bufio.NewReader(sseResp.Body)
	_ = readSSEFrame(t, reader) // connected

	// Start SLOW turn, wait for answer_delta, then send another message -> steers.
	postJSON(t, env.server.URL+"/api/v1/conversations/"+conv.ID+"/messages", map[string]any{"body": "SLOW"})
	for {
		ev := readSSEFrame(t, reader)
		if ev.Event == events.TypeAnswerDelta {
			break
		}
	}
	postJSON(t, env.server.URL+"/api/v1/conversations/"+conv.ID+"/messages", map[string]any{"body": "focus on soup"})
	for {
		ev := readSSEFrame(t, reader)
		if ev.Event == events.TypeMessageCompleted {
			if !strings.Contains(ev.Data, "Steered to: focus on soup") {
				t.Fatalf("expected steered reply, got %s", ev.Data)
			}
			break
		}
	}

	// Start SLOW turn again, then POST /abort -> emits turn_aborted.
	postJSON(t, env.server.URL+"/api/v1/conversations/"+conv.ID+"/messages", map[string]any{"body": "SLOW"})
	for {
		ev := readSSEFrame(t, reader)
		if ev.Event == events.TypeAnswerDelta {
			break
		}
	}
	abortStatus, _ := postJSON(t, env.server.URL+"/api/v1/conversations/"+conv.ID+"/abort", map[string]any{})
	if abortStatus != http.StatusOK && abortStatus != http.StatusNoContent {
		t.Fatalf("abort status = %d", abortStatus)
	}
	for {
		ev := readSSEFrame(t, reader)
		if ev.Event == events.TypeTurnAborted {
			break
		}
	}
}

func TestSearchPaginationArchiveAndHardDeleteCleanup(t *testing.T) {
	env := newTestEnv(t, 128)
	conv := createConversation(t, env.server.URL)

	// Open SSE stream to observe turn completions and conversation_updated broadcasts.
	sseCtx, sseCancel := context.WithCancel(context.Background())
	defer sseCancel()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, env.server.URL+"/api/v1/events?conversation_id="+conv.ID, nil)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("SSE: %v", err)
	}
	defer sseResp.Body.Close()
	reader := bufio.NewReader(sseResp.Body)
	_ = readSSEFrame(t, reader) // connected

	// Send two turns (4 messages total) to populate FTS5, session file, and Markdown transcript.
	for _, body := range []string{
		"How do I roast root parsnips for winter supper?",
		"What temperature works best for carrots too?",
	} {
		st, respBody := postJSON(t, env.server.URL+"/api/v1/conversations/"+conv.ID+"/messages", map[string]any{"body": body})
		if st != http.StatusCreated {
			t.Fatalf("POST message status = %d body = %s", st, respBody)
		}
		for {
			ev := readSSEFrame(t, reader)
			if ev.Event == events.TypeMessageCompleted {
				break
			}
		}
	}

	// Verify pagination: limit=2 returns latest 2 with has_more=true and next_before.
	var page1 struct {
		Messages   []store.Message `json:"messages"`
		HasMore    bool            `json:"has_more"`
		NextBefore int64           `json:"next_before"`
	}
	getJSON(t, env.server.URL+"/api/v1/conversations/"+conv.ID+"/messages?limit=2", &page1)
	if !page1.HasMore || len(page1.Messages) != 2 || page1.NextBefore != page1.Messages[0].ID {
		t.Fatalf("page1 = %+v, want 2 messages with has_more=true and next_before=%d", page1, page1.Messages[0].ID)
	}

	var page2 struct {
		Messages []store.Message `json:"messages"`
		HasMore  bool            `json:"has_more"`
	}
	getJSON(t, env.server.URL+"/api/v1/conversations/"+conv.ID+"/messages?before="+strconv.FormatInt(page1.NextBefore, 10)+"&limit=2", &page2)
	if page2.HasMore || len(page2.Messages) != 2 || page2.Messages[1].ID >= page1.Messages[0].ID {
		t.Fatalf("page2 = %+v, want older 2 messages with has_more=false", page2)
	}

	// Verify FTS5 prefix search finds conversation by body text.
	var searchRes struct {
		Conversations []store.Conversation `json:"conversations"`
	}
	getJSON(t, env.server.URL+"/api/v1/conversations?q=parsn", &searchRes)
	if len(searchRes.Conversations) != 1 || searchRes.Conversations[0].ID != conv.ID {
		t.Fatalf("search q=parsn = %+v", searchRes.Conversations)
	}

	// Verify derived Markdown transcript exists with immutable filename.
	transcriptDir := filepath.Join(env.transcriptDir, "alice", "conversations")
	transcriptPath := filepath.Join(transcriptDir, conv.CreatedAt[:10]+"_"+conv.ID+".md")
	rawTranscript, err := os.ReadFile(transcriptPath)
	if err != nil {
		t.Fatalf("expected transcript at %s: %v", transcriptPath, err)
	}
	if !strings.Contains(string(rawTranscript), "member: alice") || !strings.Contains(string(rawTranscript), "parsnips") {
		t.Fatalf("unexpected transcript contents:\n%s", string(rawTranscript))
	}

	// Manual rename sets title_source=manual and updates transcript in place (same filename).
	patchStatus, patchBody := patchJSON(t, env.server.URL+"/api/v1/conversations/"+conv.ID, map[string]any{
		"title": "Root Vegetable Roasting",
	})
	if patchStatus != http.StatusOK {
		t.Fatalf("PATCH title status = %d body = %s", patchStatus, patchBody)
	}
	var renamed store.Conversation
	_ = json.Unmarshal([]byte(patchBody), &renamed)
	if renamed.Title != "Root Vegetable Roasting" || renamed.TitleSource != "manual" {
		t.Fatalf("renamed conv = %+v", renamed)
	}
	rawRenamed, _ := os.ReadFile(transcriptPath)
	if !strings.Contains(string(rawRenamed), "title: Root Vegetable Roasting") {
		t.Fatalf("transcript title not updated after rename:\n%s", string(rawRenamed))
	}

	// Archive hides from default list, keeps searchable under archived=true and archived=all.
	archStatus, _ := patchJSON(t, env.server.URL+"/api/v1/conversations/"+conv.ID, map[string]any{"archived": true})
	if archStatus != http.StatusOK {
		t.Fatalf("archive status = %d", archStatus)
	}
	var activeAfterArch struct {
		Conversations []store.Conversation `json:"conversations"`
	}
	getJSON(t, env.server.URL+"/api/v1/conversations", &activeAfterArch)
	if len(activeAfterArch.Conversations) != 0 {
		t.Fatalf("archived conv leaked into default list: %+v", activeAfterArch.Conversations)
	}
	var onlyArch struct {
		Conversations []store.Conversation `json:"conversations"`
	}
	getJSON(t, env.server.URL+"/api/v1/conversations?archived=true", &onlyArch)
	if len(onlyArch.Conversations) != 1 || onlyArch.Conversations[0].ID != conv.ID {
		t.Fatalf("archived=true = %+v", onlyArch.Conversations)
	}
	var allArchSearch struct {
		Conversations []store.Conversation `json:"conversations"`
	}
	getJSON(t, env.server.URL+"/api/v1/conversations?q=Roasting&archived=all", &allArchSearch)
	if len(allArchSearch.Conversations) != 1 || allArchSearch.Conversations[0].ID != conv.ID {
		t.Fatalf("archived=all search = %+v", allArchSearch.Conversations)
	}

	// New message automatically unarchives the Conversation.
	st, _ := postJSON(t, env.server.URL+"/api/v1/conversations/"+conv.ID+"/messages", map[string]any{"body": "Add thyme too?"})
	if st != http.StatusCreated {
		t.Fatalf("unarchive send status = %d", st)
	}
	for {
		ev := readSSEFrame(t, reader)
		if ev.Event == events.TypeMessageCompleted {
			break
		}
	}
	var unarchivedList struct {
		Conversations []store.Conversation `json:"conversations"`
	}
	getJSON(t, env.server.URL+"/api/v1/conversations", &unarchivedList)
	if len(unarchivedList.Conversations) != 1 || unarchivedList.Conversations[0].ArchivedAt != nil {
		t.Fatalf("expected auto-unarchived conv in default list: %+v", unarchivedList.Conversations)
	}

	// Attach a dummy file in attachments table to verify hard Delete cleans up attachment files too.
	attFile := filepath.Join(env.cfg.AttachmentsDir(), "att_test1")
	_ = os.MkdirAll(filepath.Dir(attFile), 0o750)
	if err := os.WriteFile(attFile, []byte("png-bytes"), 0o600); err != nil {
		t.Fatalf("write dummy attachment: %v", err)
	}
	if _, err := env.store.DB().Exec(
		`INSERT INTO attachments(id, conversation_id, uploaded_by, mime_type, size_bytes, storage_path, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		"att_test1", conv.ID, "alice", "image/png", 9, attFile, store.NowRFC3339(),
	); err != nil {
		t.Fatalf("insert attachment row: %v", err)
	}

	// Capture agent session file path before hard Delete.
	dbConv, err := env.store.GetConversation(context.Background(), conv.ID)
	if err != nil || dbConv.AgentFilePath == nil || *dbConv.AgentFilePath == "" {
		t.Fatalf("expected non-empty AgentFilePath on dbConv, got %+v err=%v", dbConv, err)
	}
	sessionFilePath := *dbConv.AgentFilePath
	if _, err := os.Stat(sessionFilePath); err != nil {
		t.Fatalf("expected session file at %s before delete: %v", sessionFilePath, err)
	}

	// Hard Delete removes SQLite rows, agent session file, attachment file, and Markdown transcript.
	delReq, _ := http.NewRequest(http.MethodDelete, env.server.URL+"/api/v1/conversations/"+conv.ID, nil)
	delResp, err := http.DefaultClient.Do(delReq)
	if err != nil {
		t.Fatalf("DELETE conversation: %v", err)
	}
	delResp.Body.Close()
	if delResp.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE status = %d, want 204", delResp.StatusCode)
	}

	if env.agent.IsRunning(conv.ID) {
		t.Fatal("agent process still running after hard Delete")
	}
	if _, err := os.Stat(sessionFilePath); !os.IsNotExist(err) {
		t.Fatalf("expected session file %s deleted, stat err = %v", sessionFilePath, err)
	}
	if _, err := os.Stat(transcriptPath); !os.IsNotExist(err) {
		t.Fatalf("expected transcript %s deleted, stat err = %v", transcriptPath, err)
	}
	if _, err := os.Stat(attFile); !os.IsNotExist(err) {
		t.Fatalf("expected attachment %s deleted, stat err = %v", attFile, err)
	}
	getResp, _ := http.Get(env.server.URL + "/api/v1/conversations/" + conv.ID)
	getResp.Body.Close()
	if getResp.StatusCode != http.StatusNotFound {
		t.Fatalf("GET after delete status = %d, want 404", getResp.StatusCode)
	}
}

func TestOnDemandToolStepsEndpointWithoutLiveAgent(t *testing.T) {
	env := newTestEnv(t, 64)
	conv := createConversation(t, env.server.URL)

	sseCtx, sseCancel := context.WithCancel(context.Background())
	defer sseCancel()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, env.server.URL+"/api/v1/events?conversation_id="+conv.ID, nil)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("SSE: %v", err)
	}
	defer sseResp.Body.Close()
	reader := bufio.NewReader(sseResp.Body)
	_ = readSSEFrame(t, reader) // connected

	postJSON(t, env.server.URL+"/api/v1/conversations/"+conv.ID+"/messages", map[string]any{"body": "TOOL weather check"})

	var assistantMsgID int64
	var sawStatus bool
	for {
		ev := readSSEFrame(t, reader)
		if ev.Event == events.TypeAnswerStatus {
			sawStatus = true
		}
		if ev.Event == events.TypeMessageCompleted {
			var payload struct {
				Data store.Message `json:"data"`
			}
			_ = json.Unmarshal([]byte(ev.Data), &payload)
			assistantMsgID = payload.Data.ID
			break
		}
	}
	if !sawStatus {
		t.Fatal("expected answer_status SSE event during tool execution")
	}
	if assistantMsgID == 0 {
		t.Fatal("missing assistant message ID from message_completed")
	}

	// Shut down the agent process so /steps proves on-demand disk session reading without launching a subprocess.
	if _, err := env.agent.CloseConversation(context.Background(), conv.ID); err != nil {
		t.Fatalf("CloseConversation: %v", err)
	}

	var stepsResp struct {
		Steps []agent.Step `json:"steps"`
	}
	getJSON(t, env.server.URL+"/api/v1/conversations/"+conv.ID+"/messages/"+strconv.FormatInt(assistantMsgID, 10)+"/steps", &stepsResp)
	if env.agent.IsRunning(conv.ID) {
		t.Fatal("GET /steps must not spawn a pi process")
	}

	var sawThinking, sawTool bool
	for _, st := range stepsResp.Steps {
		if st.Kind == agent.StepThinking && st.Text != "" {
			sawThinking = true
		}
		if st.Kind == agent.StepToolCall && st.ToolName == "web_search" && strings.Contains(st.Output, "TOOL weather check") {
			sawTool = true
		}
	}
	if !sawThinking || !sawTool {
		t.Fatalf("expected thinking and web_search steps, got %+v", stepsResp.Steps)
	}

	// Non-agent message returns empty steps; unknown message returns 404.
	var userSteps struct {
		Steps []agent.Step `json:"steps"`
	}
	getJSON(t, env.server.URL+"/api/v1/conversations/"+conv.ID+"/messages/"+strconv.FormatInt(assistantMsgID-1, 10)+"/steps", &userSteps)
	if len(userSteps.Steps) != 0 {
		t.Fatalf("expected 0 steps for user message, got %+v", userSteps.Steps)
	}
	notFoundResp, err := http.Get(env.server.URL + "/api/v1/conversations/" + conv.ID + "/messages/999999/steps")
	if err != nil {
		t.Fatalf("GET unknown message steps: %v", err)
	}
	notFoundResp.Body.Close()
	if notFoundResp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown message steps status = %d, want 404", notFoundResp.StatusCode)
	}
}

func TestAutoTitlingBackgroundAndManualRenameGuard(t *testing.T) {
	var titleCalls int
	blockSecond := make(chan struct{})
	secondStarted := make(chan struct{})

	titleSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		titleCalls++
		callNum := titleCalls
		if callNum == 2 {
			close(secondStarted)
			<-blockSecond
		}
		title := `"Roasted Parsnips Recipe"`
		if callNum == 2 {
			title = "Should Not Overwrite Manual"
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]any{"role": "assistant", "content": title}},
			},
		})
	}))
	defer titleSrv.Close()

	env := newTestEnv(t, 64, func(cfg *config.Config) {
		cfg.Models.TitleModel = "fast"
		cfg.Models.TitleURL = titleSrv.URL
	})

	// Conversation 1: auto-title upgrades immediate snippet after turn 1 completes.
	conv1 := createConversation(t, env.server.URL)
	sseCtx, sseCancel := context.WithCancel(context.Background())
	defer sseCancel()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, env.server.URL+"/api/v1/events?conversation_id="+conv1.ID, nil)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("SSE: %v", err)
	}
	defer sseResp.Body.Close()
	reader := bufio.NewReader(sseResp.Body)
	_ = readSSEFrame(t, reader) // connected

	longPrompt := "Can you give me a detailed recipe for roasting parsnips and carrots with olive oil and rosemary for dinner tonight?"
	postJSON(t, env.server.URL+"/api/v1/conversations/"+conv1.ID+"/messages", map[string]any{"body": longPrompt})

	// Wait for conversation_updated carrying the background auto-generated title.
	var gotAutoTitle bool
	deadline := time.Now().Add(5 * time.Second)
	for !gotAutoTitle && time.Now().Before(deadline) {
		ev := readSSEFrame(t, reader)
		if ev.Event == events.TypeConversationUpdated && strings.Contains(ev.Data, "Roasted Parsnips Recipe") {
			gotAutoTitle = true
		}
	}
	if !gotAutoTitle {
		t.Fatal("did not receive conversation_updated with background generated title")
	}

	var gotConv store.Conversation
	getJSON(t, env.server.URL+"/api/v1/conversations/"+conv1.ID, &gotConv)
	if gotConv.Title != "Roasted Parsnips Recipe" || gotConv.TitleSource != "auto" {
		t.Fatalf("conv1 after auto-title = %+v", gotConv)
	}

	// Transcript file reflects the updated auto-title at the same immutable path.
	transcriptPath := filepath.Join(env.transcriptDir, "alice", "conversations", conv1.CreatedAt[:10]+"_"+conv1.ID+".md")
	rawT, err := os.ReadFile(transcriptPath)
	if err != nil || !strings.Contains(string(rawT), "title: Roasted Parsnips Recipe") {
		t.Fatalf("expected updated transcript title at %s, err=%v content=%s", transcriptPath, err, string(rawT))
	}

	// Second turn on conv1 must NOT call the title model again.
	postJSON(t, env.server.URL+"/api/v1/conversations/"+conv1.ID+"/messages", map[string]any{"body": "Second question"})
	for {
		ev := readSSEFrame(t, reader)
		if ev.Event == events.TypeMessageCompleted {
			break
		}
	}
	time.Sleep(100 * time.Millisecond)
	if titleCalls != 1 {
		t.Fatalf("titleCalls after turn 2 = %d, want 1", titleCalls)
	}

	// Conversation 2: manual rename during in-flight background title call must win.
	conv2 := createConversation(t, env.server.URL)
	postJSON(t, env.server.URL+"/api/v1/conversations/"+conv2.ID+"/messages", map[string]any{"body": "Help me plan a weekend hike"})

	select {
	case <-secondStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for background title request on conv2")
	}

	patchStatus, _ := patchJSON(t, env.server.URL+"/api/v1/conversations/"+conv2.ID, map[string]any{"title": "Manual Hike Plan"})
	if patchStatus != http.StatusOK {
		t.Fatalf("manual rename status = %d", patchStatus)
	}
	close(blockSecond)
	time.Sleep(150 * time.Millisecond)

	var gotConv2 store.Conversation
	getJSON(t, env.server.URL+"/api/v1/conversations/"+conv2.ID, &gotConv2)
	if gotConv2.Title != "Manual Hike Plan" || gotConv2.TitleSource != "manual" {
		t.Fatalf("manual rename was overwritten: %+v", gotConv2)
	}
}

func getJSON(t *testing.T, url string, out any) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("GET %s status = %d body = %s", url, resp.StatusCode, string(raw))
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		t.Fatalf("decode %s: %v", url, err)
	}
}

func patchJSON(t *testing.T, url string, payload any) (int, string) {
	t.Helper()
	b, _ := json.Marshal(payload)
	req, _ := http.NewRequest(http.MethodPatch, url, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("PATCH %s: %v", url, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

func createConversation(t *testing.T, baseURL string) store.Conversation {
	t.Helper()
	status, body := postJSON(t, baseURL+"/api/v1/conversations", map[string]any{})
	if status != http.StatusCreated {
		t.Fatalf("POST /api/v1/conversations status = %d body = %s", status, body)
	}
	var conv store.Conversation
	if err := json.Unmarshal([]byte(body), &conv); err != nil {
		t.Fatalf("unmarshal conv: %v", err)
	}
	return conv
}

func postJSON(t *testing.T, url string, payload any) (int, string) {
	t.Helper()
	b, _ := json.Marshal(payload)
	resp, err := http.Post(url, "application/json", bytes.NewReader(b))
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

type sseFrame struct {
	ID    string
	Event string
	Data  string
}

func readSSEFrame(t *testing.T, r *bufio.Reader) sseFrame {
	t.Helper()
	type result struct {
		frame sseFrame
		err   error
	}
	ch := make(chan result, 1)
	go func() {
		var f sseFrame
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				ch <- result{err: err}
				return
			}
			line = strings.TrimRight(line, "\r\n")
			if line == "" {
				if f.Event != "" || f.Data != "" || f.ID != "" {
					ch <- result{frame: f}
					return
				}
				continue
			}
			if strings.HasPrefix(line, ":") {
				continue
			}
			k, v, _ := strings.Cut(line, ":")
			v = strings.TrimPrefix(v, " ")
			switch k {
			case "id":
				f.ID = v
			case "event":
				f.Event = v
			case "data":
				if f.Data != "" {
					f.Data += "\n"
				}
				f.Data += v
			}
		}
	}()

	select {
	case res := <-ch:
		if res.err != nil {
			t.Fatalf("read SSE frame: %v", res.err)
		}
		return res.frame
	case <-time.After(5 * time.Second):
		t.Fatal("timed out reading SSE frame")
		return sseFrame{}
	}
}

func TestInternalAgentAuthLoopbackAndInFlightIdleTracking(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.StateDir = dir
	cfg.Members.AgentDirTemplate = filepath.Join(dir, "members", "{member}", "pi-agent")
	cfg.Members.HouseholdAgentDir = filepath.Join(dir, "household-agent")
	logPath := filepath.Join(dir, "fake-pi.log")

	st, err := store.Open(cfg.DBPath())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	hub := events.NewHub(64)
	chatSvc := chat.NewService(cfg, st, nil, hub)

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	// Short idle timeout to verify in-flight /internal/agent/... requests hold the actor alive.
	mgr := agent.NewManager(agent.ManagerConfig{
		Binary:        exe,
		SessionsDir:   cfg.SessionsDir(),
		IdleTimeout:   140 * time.Millisecond,
		ShutdownGrace: 500 * time.Millisecond,
		ExtraEnv: []string{
			fakepi.EnvHelperMode + "=1",
			"FAKE_PI_LOG=" + logPath,
		},
		OnEvent: chatSvc.HandleAgentEvent,
	})
	t.Cleanup(func() { _ = mgr.Shutdown(context.Background()) })
	chatSvc.SetAgentManager(mgr)

	api := httpapi.New(httpapi.Options{
		DevMember:      "alice",
		Chat:           chatSvc,
		Hub:            hub,
		AgentCallbacks: mgr,
	})
	mux := http.NewServeMux()
	api.Register(mux)

	// Register a blocking test callback route using the public RegisterAgentRoute helper.
	enteredCh := make(chan struct{}, 1)
	releaseCh := make(chan struct{})
	api.RegisterAgentRoute(mux, "POST /internal/agent/test-hold", func(w http.ResponseWriter, r *http.Request) {
		scope, ok := httpapi.AgentScopeFromContext(r.Context())
		if !ok {
			httpapi.WriteError(w, http.StatusInternalServerError, "missing_scope", "scope missing", nil)
			return
		}
		enteredCh <- struct{}{}
		<-releaseCh
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(scope)
	})

	handler := api.Wrap(mux)
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	// 1. Non-loopback RemoteAddr must be rejected with 403 even before token check.
	nonLoopReq := httptest.NewRequest(http.MethodGet, "/internal/agent/context", nil)
	nonLoopReq.RemoteAddr = "192.0.2.50:44321"
	nonLoopRec := httptest.NewRecorder()
	handler.ServeHTTP(nonLoopRec, nonLoopReq)
	if nonLoopRec.Code != http.StatusForbidden {
		t.Fatalf("non-loopback status = %d, want 403 (body=%s)", nonLoopRec.Code, nonLoopRec.Body.String())
	}

	// 2. Missing bearer token on loopback returns 401 (even in --dev-member mode).
	resp, err := http.Get(srv.URL + "/internal/agent/context")
	if err != nil {
		t.Fatalf("GET without token: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("missing token status = %d, want 401", resp.StatusCode)
	}

	// 3. Invalid bearer token on loopback returns 401.
	badReq, _ := http.NewRequest(http.MethodGet, srv.URL+"/internal/agent/context", nil)
	badReq.Header.Set("Authorization", "Bearer not-a-real-token")
	badResp, err := http.DefaultClient.Do(badReq)
	if err != nil {
		t.Fatalf("GET bad token: %v", err)
	}
	badResp.Body.Close()
	if badResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("invalid token status = %d, want 401", badResp.StatusCode)
	}

	// 4. Create a household Conversation and start its agent process.
	conv, err := st.CreateConversation(context.Background(), store.CreateConversationParams{
		Owner:        "household",
		Title:        "Family chat",
		Origin:       "web",
		Participants: []string{"alice"},
		AddedBy:      "alice",
	})
	if err != nil {
		t.Fatalf("CreateConversation household: %v", err)
	}

	status, body := postJSON(t, srv.URL+"/api/v1/conversations/"+conv.ID+"/messages", map[string]any{
		"body": "Hello household",
	})
	if status != http.StatusCreated {
		t.Fatalf("send household message status = %d body = %s", status, body)
	}

	// Wait briefly for turn to complete while process is still running.
	var token string
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if tok, ok := mgr.ActiveTokenForTest(conv.ID); ok {
			token = tok
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if token == "" {
		t.Fatal("expected active agent token for household conversation")
	}

	// 5. Valid loopback bearer token on /internal/agent/context returns bound scope.
	ctxReq, _ := http.NewRequest(http.MethodGet, srv.URL+"/internal/agent/context", nil)
	ctxReq.Header.Set("Authorization", "Bearer "+token)
	ctxResp, err := http.DefaultClient.Do(ctxReq)
	if err != nil {
		t.Fatalf("GET /internal/agent/context: %v", err)
	}
	defer ctxResp.Body.Close()
	if ctxResp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(ctxResp.Body)
		t.Fatalf("GET /internal/agent/context status = %d body = %s", ctxResp.StatusCode, string(raw))
	}
	var ctxBody struct {
		OK             bool   `json:"ok"`
		ConversationID string `json:"conversation_id"`
		Owner          string `json:"owner"`
		BrowserProfile string `json:"browser_profile"`
		Origin         string `json:"origin"`
	}
	if err := json.NewDecoder(ctxResp.Body).Decode(&ctxBody); err != nil {
		t.Fatalf("decode /internal/agent/context: %v", err)
	}
	if !ctxBody.OK || ctxBody.ConversationID != conv.ID || ctxBody.Owner != "household" || ctxBody.BrowserProfile != "household" || ctxBody.Origin != "web" {
		t.Fatalf("unexpected context payload: %+v", ctxBody)
	}

	// Verify household Conversation launched with --agent-dir <household-agent-dir>.
	logRaw, _ := os.ReadFile(logPath)
	if !strings.Contains(string(logRaw), "--agent-dir "+cfg.Members.HouseholdAgentDir) {
		t.Fatalf("expected household --agent-dir %q in log:\n%s", cfg.Members.HouseholdAgentDir, string(logRaw))
	}

	// 6. Start a blocking callback request and hold it longer than IdleTimeout; actor must stay running.
	holdDone := make(chan int, 1)
	go func() {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/internal/agent/test-hold", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			holdDone <- 0
			return
		}
		defer r.Body.Close()
		holdDone <- r.StatusCode
	}()

	select {
	case <-enteredCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for callback handler entry")
	}

	time.Sleep(240 * time.Millisecond)
	if !mgr.IsRunning(conv.ID) {
		t.Fatal("pi actor shut down while /internal/agent/test-hold callback was in flight")
	}

	close(releaseCh)
	if code := <-holdDone; code != http.StatusOK {
		t.Fatalf("held callback status = %d, want 200", code)
	}

	// After callback finishes, idle timeout must shut down the actor cleanly.
	shutdownDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(shutdownDeadline) {
		if !mgr.IsRunning(conv.ID) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if mgr.IsRunning(conv.ID) {
		t.Fatal("pi actor did not shut down after callback completed and idle timeout elapsed")
	}
}
