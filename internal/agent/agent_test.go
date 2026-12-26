package agent_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bowmanjd/attache/internal/agent"
	"github.com/bowmanjd/attache/internal/agent/fakepi"
)

func TestMain(m *testing.M) {
	fakepi.MaybeRun()
	os.Exit(m.Run())
}

func newTestManager(t *testing.T, logPath string, idleTimeout, shutdownGrace time.Duration, onEvent func(agent.Event)) *agent.Manager {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	sessionsDir := filepath.Join(t.TempDir(), "sessions")
	return agent.NewManager(agent.ManagerConfig{
		Binary:        exe,
		SessionsDir:   sessionsDir,
		IdleTimeout:   idleTimeout,
		ShutdownGrace: shutdownGrace,
		ExtraEnv: []string{
			fakepi.EnvHelperMode + "=1",
			"FAKE_PI_LOG=" + logPath,
		},
		OnEvent: onEvent,
	})
}

func TestPromptStreamingHugeLineAndToolStatus(t *testing.T) {
	ctx := context.Background()
	logPath := filepath.Join(t.TempDir(), "pi.log")

	var mu sync.Mutex
	var events []agent.Event
	doneCh := make(chan agent.Event, 4)

	mgr := newTestManager(t, logPath, 5*time.Minute, 2*time.Second, func(e agent.Event) {
		mu.Lock()
		events = append(events, e)
		mu.Unlock()
		if e.Kind == agent.EventTurnCompleted || e.Kind == agent.EventTurnError {
			doneCh <- e
		}
	})
	defer mgr.Shutdown(ctx)

	spec := agent.ConversationSpec{ConversationID: "conv_1", Owner: "alice", Origin: "web"}
	if err := mgr.SendPrompt(ctx, spec, "TOOL hello", agent.DeliveryDefault); err != nil {
		t.Fatalf("SendPrompt: %v", err)
	}

	ev := waitEvent(t, doneCh)
	if ev.Kind != agent.EventTurnCompleted {
		t.Fatalf("got event %q, want %q", ev.Kind, agent.EventTurnCompleted)
	}
	if ev.FinalText != "Echo: TOOL hello" {
		t.Fatalf("FinalText = %q, want %q", ev.FinalText, "Echo: TOOL hello")
	}
	if ev.ToolSummary == nil || ev.ToolSummary.Count != 1 {
		t.Fatalf("ToolSummary = %+v, want count 1", ev.ToolSummary)
	}

	// Verify >128 KiB line does not stall or fail.
	if err := mgr.SendPrompt(ctx, spec, "HUGE", agent.DeliveryDefault); err != nil {
		t.Fatalf("SendPrompt HUGE: %v", err)
	}
	evHuge := waitEvent(t, doneCh)
	if evHuge.Kind != agent.EventTurnCompleted || len(evHuge.FinalText) < 128*1024 {
		t.Fatalf("HUGE response len = %d, kind = %q", len(evHuge.FinalText), evHuge.Kind)
	}
}

func TestSteerStopAndCompact(t *testing.T) {
	ctx := context.Background()
	logPath := filepath.Join(t.TempDir(), "pi.log")

	deltaCh := make(chan string, 64)
	doneCh := make(chan agent.Event, 8)

	mgr := newTestManager(t, logPath, 5*time.Minute, 2*time.Second, func(e agent.Event) {
		switch e.Kind {
		case agent.EventAnswerDelta:
			deltaCh <- e.Delta
		case agent.EventTurnCompleted, agent.EventTurnAborted, agent.EventTurnError:
			doneCh <- e
		}
	})
	defer mgr.Shutdown(ctx)

	spec := agent.ConversationSpec{ConversationID: "conv_steer", Owner: "alice", Origin: "web"}

	// Start slow turn, wait for first delta, then steer.
	if err := mgr.SendPrompt(ctx, spec, "SLOW", agent.DeliveryDefault); err != nil {
		t.Fatalf("SendPrompt SLOW: %v", err)
	}
	select {
	case <-deltaCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for initial delta")
	}

	if err := mgr.SendPrompt(ctx, spec, "change direction", agent.DeliverySteer); err != nil {
		t.Fatalf("SendPrompt steer: %v", err)
	}
	ev := waitEvent(t, doneCh)
	if ev.Kind != agent.EventTurnCompleted || !strings.Contains(ev.FinalText, "Steered to: change direction") {
		t.Fatalf("steered completion = %+v", ev)
	}

	// Start another slow turn, then Stop -> must send clear_queue before abort.
	if err := mgr.SendPrompt(ctx, spec, "SLOW", agent.DeliveryDefault); err != nil {
		t.Fatalf("SendPrompt SLOW 2: %v", err)
	}
	select {
	case <-deltaCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for second initial delta")
	}

	if err := mgr.Stop(ctx, spec.ConversationID); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	abortedEv := waitEvent(t, doneCh)
	if abortedEv.Kind != agent.EventTurnAborted {
		t.Fatalf("after Stop got %q, want %q", abortedEv.Kind, agent.EventTurnAborted)
	}

	// Compact succeeds.
	if err := mgr.Compact(ctx, spec); err != nil {
		t.Fatalf("Compact: %v", err)
	}

	logBytes, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	logText := string(logBytes)
	cqIdx := strings.Index(logText, "cmd clear_queue")
	abIdx := strings.Index(logText, "cmd abort")
	if cqIdx < 0 || abIdx < 0 || cqIdx >= abIdx {
		t.Fatalf("expected clear_queue before abort in log:\n%s", logText)
	}
}

func TestActorStateIdleShutdownAndSessionResume(t *testing.T) {
	ctx := context.Background()
	logPath := filepath.Join(t.TempDir(), "pi.log")

	var mu sync.Mutex
	var sessionFile string
	doneCh := make(chan agent.Event, 8)

	mgr := newTestManager(t, logPath, 120*time.Millisecond, 250*time.Millisecond, func(e agent.Event) {
		if e.Kind == agent.EventConversationFile {
			mu.Lock()
			sessionFile = e.ConversationFilePath
			mu.Unlock()
		}
		if e.Kind == agent.EventTurnCompleted || e.Kind == agent.EventTurnError {
			doneCh <- e
		}
	})
	defer mgr.Shutdown(ctx)

	spec := agent.ConversationSpec{ConversationID: "conv_idle", Owner: "alice", Origin: "web"}
	if err := mgr.SendPrompt(ctx, spec, "SPAWN_HELPER hello", agent.DeliveryDefault); err != nil {
		t.Fatalf("SendPrompt: %v", err)
	}
	ev := waitEvent(t, doneCh)
	if ev.Kind != agent.EventTurnCompleted {
		t.Fatalf("got %q, want completed", ev.Kind)
	}

	// Hold an active internal callback longer than idleTimeout; actor must stay alive.
	token, ok := mgr.ActiveTokenForTest(spec.ConversationID)
	if !ok {
		t.Fatal("expected active callback token for running actor")
	}
	if _, err := mgr.BeginCallback(token); err != nil {
		t.Fatalf("BeginCallback: %v", err)
	}
	time.Sleep(200 * time.Millisecond)
	if !mgr.IsRunning(spec.ConversationID) {
		t.Fatal("actor shut down while internal callback was in flight")
	}
	mgr.EndCallback(token)

	// After callback ends and idleTimeout elapses, actor stops cleanly even though SPAWN_HELPER spawned sleep.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if !mgr.IsRunning(spec.ConversationID) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if mgr.IsRunning(spec.ConversationID) {
		t.Fatal("actor failed to shut down after idle timeout")
	}

	mu.Lock()
	sf := sessionFile
	mu.Unlock()
	if sf == "" {
		t.Fatal("expected ConversationFilePath event")
	}

	// Next prompt resumes from disk using --session <file>.
	spec.ConversationFilePath = sf
	if err := mgr.SendPrompt(ctx, spec, "after resume", agent.DeliveryDefault); err != nil {
		t.Fatalf("SendPrompt after resume: %v", err)
	}
	ev2 := waitEvent(t, doneCh)
	if ev2.Kind != agent.EventTurnCompleted {
		t.Fatalf("resume turn got %q", ev2.Kind)
	}

	logBytes, _ := os.ReadFile(logPath)
	if !strings.Contains(string(logBytes), "--session "+sf) {
		t.Fatalf("expected --session %s on resume, log:\n%s", sf, string(logBytes))
	}
}

func TestIdleShutdownFallsBackToSIGTERMOnHang(t *testing.T) {
	ctx := context.Background()
	logPath := filepath.Join(t.TempDir(), "pi.log")
	doneCh := make(chan agent.Event, 4)

	mgr := newTestManager(t, logPath, 80*time.Millisecond, 120*time.Millisecond, func(e agent.Event) {
		if e.Kind == agent.EventTurnCompleted {
			doneCh <- e
		}
	})
	defer mgr.Shutdown(ctx)

	spec := agent.ConversationSpec{ConversationID: "conv_hang", Owner: "alice", Origin: "web"}
	if err := mgr.SendPrompt(ctx, spec, "HANG_ON_EOF", agent.DeliveryDefault); err != nil {
		t.Fatalf("SendPrompt: %v", err)
	}
	waitEvent(t, doneCh)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if !mgr.IsRunning(spec.ConversationID) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if mgr.IsRunning(spec.ConversationID) {
		t.Fatal("actor ignoring EOF was not terminated via SIGTERM fallback")
	}
}

func TestCrashPostsErrorWithoutRetrying(t *testing.T) {
	ctx := context.Background()
	logPath := filepath.Join(t.TempDir(), "pi.log")
	doneCh := make(chan agent.Event, 4)

	mgr := newTestManager(t, logPath, 5*time.Minute, 2*time.Second, func(e agent.Event) {
		if e.Kind == agent.EventTurnCompleted || e.Kind == agent.EventTurnError {
			doneCh <- e
		}
	})
	defer mgr.Shutdown(ctx)

	spec := agent.ConversationSpec{ConversationID: "conv_crash", Owner: "alice", Origin: "web"}
	if err := mgr.SendPrompt(ctx, spec, "CRASH", agent.DeliveryDefault); err != nil {
		t.Fatalf("SendPrompt CRASH: %v", err)
	}

	ev := waitEvent(t, doneCh)
	if ev.Kind != agent.EventTurnError {
		t.Fatalf("expected EventTurnError on crash, got %q", ev.Kind)
	}

	// Ensure no automatic retry occurred (only one start in log).
	time.Sleep(100 * time.Millisecond)
	logBytes, _ := os.ReadFile(logPath)
	if count := strings.Count(string(logBytes), "start "); count != 1 {
		t.Fatalf("expected 1 start (no retry), got %d:\n%s", count, string(logBytes))
	}
}

func TestGracefulShutdownClearsQueueAbortsAndClosesStdin(t *testing.T) {
	ctx := context.Background()
	logPath := filepath.Join(t.TempDir(), "pi.log")
	deltaCh := make(chan string, 16)

	mgr := newTestManager(t, logPath, 5*time.Minute, 2*time.Second, func(e agent.Event) {
		if e.Kind == agent.EventAnswerDelta {
			deltaCh <- e.Delta
		}
	})

	spec := agent.ConversationSpec{ConversationID: "conv_shutdown", Owner: "alice", Origin: "web"}
	if err := mgr.SendPrompt(ctx, spec, "SLOW", agent.DeliveryDefault); err != nil {
		t.Fatalf("SendPrompt SLOW: %v", err)
	}
	select {
	case <-deltaCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for delta before shutdown")
	}

	if err := mgr.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if mgr.IsRunning(spec.ConversationID) {
		t.Fatal("actor still running after Shutdown")
	}

	logBytes, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	logText := string(logBytes)
	cq := strings.Index(logText, "cmd clear_queue")
	ab := strings.Index(logText, "cmd abort")
	eof := strings.Index(logText, "eof ")
	if cq < 0 || ab < 0 || eof < 0 || !(cq < ab && ab < eof) {
		t.Fatalf("expected clear_queue -> abort -> eof in shutdown log:\n%s", logText)
	}
}

func TestReadTurnStepsActiveBranchAndMultiTurn(t *testing.T) {
	jsonlPath := filepath.Join(t.TempDir(), "session.jsonl")
	lines := []string{
		`{"type":"session","version":3,"id":"sess-1","timestamp":"2026-12-26T16:00:00Z","cwd":"/tmp"}`,
		`{"type":"message","id":"e1","parentId":null,"timestamp":"2026-12-26T16:00:01Z","message":{"role":"user","content":[{"type":"text","text":"Check the forecast"}]}}`,
		`{"type":"model_change","id":"e2","parentId":"e1","timestamp":"2026-12-26T16:00:01Z","provider":"local","modelId":"medium"}`,
		// Abandoned branch off e2 that must NOT appear in active-branch results.
		`{"type":"message","id":"e_dead_1","parentId":"e2","timestamp":"2026-12-26T16:00:02Z","message":{"role":"assistant","content":[{"type":"thinking","thinking":"Abandoned thought"},{"type":"toolCall","id":"call_dead","name":"old_tool","arguments":{"q":"dead"}}]}}`,
		`{"type":"message","id":"e_dead_2","parentId":"e_dead_1","timestamp":"2026-12-26T16:00:03Z","message":{"role":"toolResult","toolCallId":"call_dead","toolName":"old_tool","content":[{"type":"text","text":"abandoned output"}],"isError":false}}`,
		// Active branch off e2.
		`{"type":"message","id":"e3","parentId":"e2","timestamp":"2026-12-26T16:00:04Z","message":{"role":"assistant","content":[{"type":"thinking","thinking":"Need to search weather."},{"type":"toolCall","id":"call_1","name":"web_search","arguments":{"query":"weather tomorrow"}}]}}`,
		`{"type":"message","id":"e4","parentId":"e3","timestamp":"2026-12-26T16:00:05Z","message":{"role":"toolResult","toolCallId":"call_1","toolName":"web_search","content":[{"type":"text","text":"Sunny and 72F"}],"isError":false}}`,
		`{"type":"message","id":"e5","parentId":"e4","timestamp":"2026-12-26T16:00:06Z","message":{"role":"assistant","content":[{"type":"text","text":"Tomorrow will be sunny and 72F."}]}}`,
		// Turn 2 on active branch with a failing tool call.
		`{"type":"message","id":"e6","parentId":"e5","timestamp":"2026-12-26T16:01:00Z","message":{"role":"user","content":[{"type":"text","text":"Turn on porch light"}]}}`,
		`{"type":"message","id":"e7","parentId":"e6","timestamp":"2026-12-26T16:01:01Z","message":{"role":"assistant","content":[{"type":"toolCall","id":"call_2","name":"ha_call_service","arguments":{"entity":"light.porch"}}]}}`,
		`{"type":"message","id":"e8","parentId":"e7","timestamp":"2026-12-26T16:01:02Z","message":{"role":"toolResult","toolCallId":"call_2","toolName":"ha_call_service","content":[{"type":"text","text":"entity unavailable"}],"isError":true}}`,
		`{"type":"message","id":"e9","parentId":"e8","timestamp":"2026-12-26T16:01:03Z","message":{"role":"assistant","content":[{"type":"text","text":"The porch light is unavailable."}]}}`,
	}
	if err := os.WriteFile(jsonlPath, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatalf("write jsonl: %v", err)
	}

	// Turn 1: thinking + web_search tool call (must exclude abandoned branch e_dead_*).
	steps1, err := agent.ReadTurnSteps(jsonlPath, "", 1)
	if err != nil {
		t.Fatalf("ReadTurnSteps(turn 1): %v", err)
	}
	if len(steps1) != 2 {
		t.Fatalf("turn 1 steps = %+v, want 2", steps1)
	}
	if steps1[0].Kind != agent.StepThinking || steps1[0].Text != "Need to search weather." {
		t.Errorf("turn 1 step 0 = %+v", steps1[0])
	}
	if steps1[1].Kind != agent.StepToolCall || steps1[1].ToolName != "web_search" || steps1[1].Output != "Sunny and 72F" || steps1[1].IsError {
		t.Errorf("turn 1 step 1 = %+v", steps1[1])
	}

	// Turn 2: ha_call_service with isError = true.
	steps2, err := agent.ReadTurnSteps(jsonlPath, "", 2)
	if err != nil {
		t.Fatalf("ReadTurnSteps(turn 2): %v", err)
	}
	if len(steps2) != 1 {
		t.Fatalf("turn 2 steps = %+v, want 1", steps2)
	}
	if steps2[0].ToolName != "ha_call_service" || steps2[0].Output != "entity unavailable" || !steps2[0].IsError {
		t.Errorf("turn 2 step 0 = %+v", steps2[0])
	}
}

func TestToolExecutionTraceTokenAndCloseConversation(t *testing.T) {
	ctx := context.Background()
	logPath := filepath.Join(t.TempDir(), "pi.log")

	var mu sync.Mutex
	var statuses []string
	var filePath string
	doneCh := make(chan agent.Event, 4)

	mgr := newTestManager(t, logPath, 5*time.Minute, 2*time.Second, func(e agent.Event) {
		mu.Lock()
		if e.Kind == agent.EventAnswerStatus {
			statuses = append(statuses, e.StatusText)
		}
		if e.Kind == agent.EventConversationFile && e.ConversationFilePath != "" {
			filePath = e.ConversationFilePath
		}
		mu.Unlock()
		if e.Kind == agent.EventTurnCompleted || e.Kind == agent.EventTurnError {
			doneCh <- e
		}
	})
	defer mgr.Shutdown(ctx)

	spec := agent.ConversationSpec{ConversationID: "conv_trace", Owner: "alice", Origin: "web"}
	if err := mgr.SendPrompt(ctx, spec, "TOOL find soup recipe", agent.DeliveryDefault); err != nil {
		t.Fatalf("SendPrompt: %v", err)
	}
	ev := waitEvent(t, doneCh)
	if ev.Kind != agent.EventTurnCompleted {
		t.Fatalf("event kind = %q, want turn_completed", ev.Kind)
	}
	if ev.ToolSummary == nil || ev.ToolSummary.Count != 1 || ev.ToolSummary.TraceToken == "" {
		t.Fatalf("ToolSummary = %+v, want count=1 and non-empty TraceToken", ev.ToolSummary)
	}

	// Close the process cleanly and confirm we can read steps from disk with no running process.
	closedPath, err := mgr.CloseConversation(ctx, spec.ConversationID)
	if err != nil {
		t.Fatalf("CloseConversation: %v", err)
	}
	if mgr.IsRunning(spec.ConversationID) {
		t.Fatal("actor still running after CloseConversation")
	}
	mu.Lock()
	if filePath == "" {
		filePath = closedPath
	}
	gotStatuses := append([]string(nil), statuses...)
	mu.Unlock()
	if filePath == "" {
		t.Fatal("expected JSONL session file path")
	}
	if len(gotStatuses) == 0 {
		t.Fatal("expected at least one EventAnswerStatus during tool execution")
	}

	steps, err := agent.ReadTurnSteps(filePath, ev.ToolSummary.TraceToken, 1)
	if err != nil {
		t.Fatalf("ReadTurnSteps: %v", err)
	}
	var sawThinking, sawTool bool
	for _, st := range steps {
		if st.Kind == agent.StepThinking && st.Text != "" {
			sawThinking = true
		}
		if st.Kind == agent.StepToolCall && st.ToolName == "web_search" && st.Output != "" {
			sawTool = true
		}
	}
	if !sawThinking || !sawTool {
		t.Fatalf("expected thinking and web_search tool call steps, got %+v", steps)
	}
}

func waitEvent(t *testing.T, ch <-chan agent.Event) agent.Event {
	t.Helper()
	select {
	case e := <-ch:
		return e
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for agent event")
		return agent.Event{}
	}
}
