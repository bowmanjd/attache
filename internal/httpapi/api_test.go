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
	server  *httptest.Server
	store   *store.Store
	hub     *events.Hub
	agent   *agent.Manager
	chat    *chat.Service
	logPath string
}

func newTestEnv(t *testing.T, ringCap int) *testEnv {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Default()
	cfg.StateDir = dir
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
		DevMember: "alice",
		Chat:      chatSvc,
		Hub:       hub,
	})
	mux := http.NewServeMux()
	api.Register(mux)
	srv := httptest.NewServer(api.Wrap(mux))

	t.Cleanup(func() {
		srv.Close()
		_ = mgr.Shutdown(context.Background())
		_ = st.Close()
	})

	return &testEnv{
		server:  srv,
		store:   st,
		hub:     hub,
		agent:   mgr,
		chat:    chatSvc,
		logPath: logPath,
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
