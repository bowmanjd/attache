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

func TestSpawnPassesAgentDirExtensionsSkillsProxyEnvAndStripsGatewaySecrets(t *testing.T) {
	// Inject gateway secrets into the parent process environment; none may reach the spawned pi child.
	t.Setenv("ATTACHE_OIDC_CLIENT_SECRET", "super-secret-oidc")
	t.Setenv("ATTACHE_HA_VOICE_TOKEN", "super-secret-ha-voice")
	t.Setenv("CAMOFOX_ACCESS_KEY", "super-secret-camofox-access")
	t.Setenv("CAMOFOX_API_KEY", "super-secret-camofox-api")
	t.Setenv("CAMOFOX_ADMIN_KEY", "super-secret-camofox-admin")
	t.Setenv("CREDENTIALS_DIRECTORY", "/run/credentials/attache.service")

	dir := t.TempDir()
	logPath := filepath.Join(dir, "pi.log")
	envOutPath := filepath.Join(dir, "pi.env")
	tokenFile := filepath.Join(dir, "attache-pi-token")
	if err := os.WriteFile(tokenFile, []byte("ogt1.test.token\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	doneCh := make(chan agent.Event, 4)
	mgr := agent.NewManager(agent.ManagerConfig{
		Binary:           exe,
		SessionsDir:      filepath.Join(dir, "sessions"),
		Extensions:       []string{filepath.Join(dir, "ext1.ts"), filepath.Join(dir, "ext2.ts")},
		Skills:           []string{filepath.Join(dir, "skills")},
		Tools:            "read,bash,edit,write,grep,find,ls",
		InternalURL:      "http://127.0.0.1:8085",
		AttacheBinary:    "/usr/local/bin/attache",
		JailPolicyPath:   filepath.Join(dir, "jail-policy.json"),
		WebSearchURL:     "http://127.0.0.1:5335",
		WebSearchMode:    "tavily",
		HomeAssistantURL: "https://ha.example.test",
		ProxyURL:         "http://127.0.0.1:8119",
		ProxyTokenFile:   tokenFile,
		CAFile:           "/run/oblivigate/ca.pem",
		CABundleFile:     "/run/oblivigate/ca-bundle.pem",
		NoProxy:          "localhost,127.0.0.1,::1",
		IdleTimeout:      5 * time.Minute,
		ShutdownGrace:    2 * time.Second,
		ExtraEnv: []string{
			fakepi.EnvHelperMode + "=1",
			"FAKE_PI_LOG=" + logPath,
			"FAKE_PI_ENV_OUT=" + envOutPath,
		},
		OnEvent: func(e agent.Event) {
			if e.Kind == agent.EventTurnCompleted {
				doneCh <- e
			}
		},
	})
	defer mgr.Shutdown(context.Background())

	aliceAgentDir := filepath.Join(dir, "members", "alice", "pi-agent")
	spec := agent.ConversationSpec{
		ConversationID:   "conv_spawn",
		Owner:            "alice",
		BrowserProfile:   "alice",
		Origin:           "web",
		VoiceSatelliteID: "assist_satellite.kitchen",
		AgentDir:         aliceAgentDir,
	}
	if err := mgr.SendPrompt(context.Background(), spec, "hello", agent.DeliveryDefault); err != nil {
		t.Fatalf("SendPrompt: %v", err)
	}
	waitEvent(t, doneCh)

	// Verify CLI flags in fake-pi log.
	logRaw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	logText := string(logRaw)
	for _, wantArg := range []string{
		"--mode rpc",
		"--agent-dir " + aliceAgentDir,
		"--tools +read,+bash,+edit,+write,+grep,+find,+ls",
		"--extension " + filepath.Join(dir, "ext1.ts"),
		"--extension " + filepath.Join(dir, "ext2.ts"),
		"--skill " + filepath.Join(dir, "skills"),
	} {
		if !strings.Contains(logText, wantArg) {
			t.Errorf("missing %q in spawn args:\n%s", wantArg, logText)
		}
	}

	// Verify callback token binding includes BrowserProfile and all scope fields.
	tok, ok := mgr.ActiveTokenForTest(spec.ConversationID)
	if !ok || len(tok) < 32 {
		t.Fatalf("ActiveTokenForTest = %q, %v", tok, ok)
	}
	scope, err := mgr.BeginCallback(tok)
	if err != nil {
		t.Fatalf("BeginCallback: %v", err)
	}
	defer mgr.EndCallback(tok)
	if scope.ConversationID != "conv_spawn" || scope.Owner != "alice" || scope.BrowserProfile != "alice" || scope.Origin != "web" || scope.VoiceSatelliteID != "assist_satellite.kitchen" {
		t.Fatalf("unexpected callback scope: %+v", scope)
	}

	// Verify child environment variables.
	envRaw, err := os.ReadFile(envOutPath)
	if err != nil {
		t.Fatalf("read env out: %v", err)
	}
	childEnv := make(map[string]string)
	for _, line := range strings.Split(strings.TrimSpace(string(envRaw)), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			childEnv[k] = v
		}
	}

	if childEnv["ATTACHE_AGENT_TOKEN"] != tok {
		t.Errorf("ATTACHE_AGENT_TOKEN = %q, want %q", childEnv["ATTACHE_AGENT_TOKEN"], tok)
	}
	if childEnv["ATTACHE_INTERNAL_URL"] != "http://127.0.0.1:8085" {
		t.Errorf("ATTACHE_INTERNAL_URL = %q", childEnv["ATTACHE_INTERNAL_URL"])
	}
	if childEnv["ATTACHE_MEMBER"] != "alice" {
		t.Errorf("ATTACHE_MEMBER = %q", childEnv["ATTACHE_MEMBER"])
	}
	if childEnv["ATTACHE_ORIGIN"] != "web" {
		t.Errorf("ATTACHE_ORIGIN = %q", childEnv["ATTACHE_ORIGIN"])
	}
	if childEnv["ATTACHE_BIN"] != "/usr/local/bin/attache" {
		t.Errorf("ATTACHE_BIN = %q", childEnv["ATTACHE_BIN"])
	}
	if childEnv["ATTACHE_JAIL_POLICY"] != filepath.Join(dir, "jail-policy.json") {
		t.Errorf("ATTACHE_JAIL_POLICY = %q", childEnv["ATTACHE_JAIL_POLICY"])
	}
	if childEnv["ATTACHE_WEB_SEARCH_URL"] != "http://127.0.0.1:5335" || childEnv["ATTACHE_WEB_SEARCH_MODE"] != "tavily" {
		t.Errorf("web search env = %q / %q", childEnv["ATTACHE_WEB_SEARCH_URL"], childEnv["ATTACHE_WEB_SEARCH_MODE"])
	}
	if childEnv["ATTACHE_HA_URL"] != "https://ha.example.test" {
		t.Errorf("ATTACHE_HA_URL = %q", childEnv["ATTACHE_HA_URL"])
	}
	wantProxy := "http://attache:ogt1.test.token@127.0.0.1:8119"
	if childEnv["HTTPS_PROXY"] != wantProxy || childEnv["https_proxy"] != wantProxy {
		t.Errorf("HTTPS_PROXY = %q, https_proxy = %q, want %q", childEnv["HTTPS_PROXY"], childEnv["https_proxy"], wantProxy)
	}
	if childEnv["NODE_USE_ENV_PROXY"] != "1" {
		t.Errorf("NODE_USE_ENV_PROXY = %q", childEnv["NODE_USE_ENV_PROXY"])
	}
	if childEnv["NODE_EXTRA_CA_CERTS"] != "/run/oblivigate/ca.pem" || childEnv["SSL_CERT_FILE"] != "/run/oblivigate/ca-bundle.pem" {
		t.Errorf("CA env = %q / %q", childEnv["NODE_EXTRA_CA_CERTS"], childEnv["SSL_CERT_FILE"])
	}
	if childEnv["NO_PROXY"] != "localhost,127.0.0.1,::1" || childEnv["no_proxy"] != "localhost,127.0.0.1,::1" {
		t.Errorf("NO_PROXY = %q / %q", childEnv["NO_PROXY"], childEnv["no_proxy"])
	}

	for _, secretKey := range []string{
		"ATTACHE_OIDC_CLIENT_SECRET",
		"ATTACHE_HA_VOICE_TOKEN",
		"CAMOFOX_ACCESS_KEY",
		"CAMOFOX_API_KEY",
		"CAMOFOX_ADMIN_KEY",
		"CREDENTIALS_DIRECTORY",
	} {
		if val, present := childEnv[secretKey]; present {
			t.Errorf("gateway secret %s leaked to pi child process: %q", secretKey, val)
		}
	}
}

func TestAvailableModelsSetModelTelemetryAndHasActiveTurns(t *testing.T) {
	ctx := context.Background()
	logPath := filepath.Join(t.TempDir(), "pi-models.log")

	modelEvents := make(chan agent.Event, 8)
	deltaCh := make(chan string, 16)
	doneCh := make(chan agent.Event, 8)

	mgr := newTestManager(t, logPath, 5*time.Minute, 2*time.Second, func(e agent.Event) {
		switch e.Kind {
		case agent.EventModelChanged:
			modelEvents <- e
		case agent.EventAnswerDelta:
			deltaCh <- e.Delta
		case agent.EventTurnCompleted, agent.EventTurnAborted, agent.EventTurnError:
			doneCh <- e
		}
	})
	defer mgr.Shutdown(ctx)

	spec := agent.ConversationSpec{
		ConversationID: "conv_models",
		Owner:          "alice",
		Origin:         "web",
		Provider:       "local",
		ModelID:        "smart",
		ThinkingLevel:  "medium",
	}

	avail, err := mgr.ListAvailableModels(ctx, spec)
	if err != nil {
		t.Fatalf("ListAvailableModels: %v", err)
	}
	if len(avail) == 0 {
		t.Fatal("expected at least one available model from fake-pi")
	}
	var foundExt bool
	for _, m := range avail {
		if m.Provider == "member-ext" && m.ModelID == "ext-vision" && m.SupportsImages {
			foundExt = true
		}
	}
	if !foundExt {
		t.Fatalf("expected member-ext/ext-vision with SupportsImages=true, got %+v", avail)
	}

	// SetModel and SetThinkingLevel should emit EventModelChanged via extension_ui_request setStatus.
	if err := mgr.SetModel(ctx, spec.ConversationID, "member-ext", "ext-vision"); err != nil {
		t.Fatalf("SetModel: %v", err)
	}
	select {
	case ev := <-modelEvents:
		if ev.ModelProvider != "member-ext" || ev.ModelID != "ext-vision" {
			t.Fatalf("EventModelChanged = %+v, want member-ext/ext-vision", ev)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for EventModelChanged from setStatus")
	}

	if err := mgr.SetThinkingLevel(ctx, spec.ConversationID, "high"); err != nil {
		t.Fatalf("SetThinkingLevel: %v", err)
	}
	select {
	case ev := <-modelEvents:
		if ev.ThinkingLevel != "high" {
			t.Fatalf("EventModelChanged thinking = %q, want high", ev.ThinkingLevel)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for EventModelChanged after SetThinkingLevel")
	}

	// HasActiveTurns reflects active work accurately.
	if mgr.HasActiveTurns() {
		t.Fatal("expected HasActiveTurns=false before sending prompt")
	}
	if err := mgr.SendPrompt(ctx, spec, "SLOW", agent.DeliveryDefault); err != nil {
		t.Fatalf("SendPrompt SLOW: %v", err)
	}
	select {
	case <-deltaCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for SLOW delta")
	}
	if !mgr.HasActiveTurns() {
		t.Fatal("expected HasActiveTurns=true while turn is active")
	}
	if err := mgr.Stop(ctx, spec.ConversationID); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	_ = waitEvent(t, doneCh)
	if mgr.HasActiveTurns() {
		t.Fatal("expected HasActiveTurns=false after turn settled")
	}
}

func TestVoiceLiveExtensionAndAppendSystemPrompt(t *testing.T) {
	ctx := context.Background()
	logPath := filepath.Join(t.TempDir(), "pi-voice.log")
	voiceExtPath := filepath.Join(t.TempDir(), "attache-voice.ts")
	if err := os.WriteFile(voiceExtPath, []byte("// stub"), 0o644); err != nil {
		t.Fatal(err)
	}

	doneCh := make(chan agent.Event, 8)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	mgr := agent.NewManager(agent.ManagerConfig{
		Binary:         exe,
		SessionsDir:    filepath.Join(t.TempDir(), "sessions"),
		VoiceExtension: voiceExtPath,
		IdleTimeout:    5 * time.Minute,
		ShutdownGrace:  2 * time.Second,
		ExtraEnv: []string{
			fakepi.EnvHelperMode + "=1",
			"FAKE_PI_LOG=" + logPath,
		},
		OnEvent: func(e agent.Event) {
			if e.Kind == agent.EventTurnCompleted || e.Kind == agent.EventTurnError {
				doneCh <- e
			}
		},
	})
	defer mgr.Shutdown(ctx)

	// Non-voice_live Conversation must NOT pass attache-voice.ts.
	webSpec := agent.ConversationSpec{
		ConversationID: "conv_web_only",
		Owner:          "alice",
		Origin:         "web",
	}
	if err := mgr.SendPrompt(ctx, webSpec, "hello web", agent.DeliveryDefault); err != nil {
		t.Fatalf("SendPrompt web: %v", err)
	}
	_ = waitEvent(t, doneCh)

	delegSpec := agent.ConversationSpec{
		ConversationID:     "conv_deleg_only",
		Owner:              "household",
		Origin:             "voice_delegation",
		AppendSystemPrompt: "Lead with a short spoken summary.",
	}
	if err := mgr.SendPrompt(ctx, delegSpec, "hello delegation", agent.DeliveryDefault); err != nil {
		t.Fatalf("SendPrompt delegation: %v", err)
	}
	_ = waitEvent(t, doneCh)

	// voice_live Conversation MUST pass attache-voice.ts and --append-system-prompt.
	liveSpec := agent.ConversationSpec{
		ConversationID:     "conv_live_only",
		Owner:              "household",
		Origin:             "voice_live",
		ThinkingLevel:      "off",
		AppendSystemPrompt: "Speak in two plain sentences.",
	}
	if err := mgr.SendPrompt(ctx, liveSpec, "hello live", agent.DeliveryDefault); err != nil {
		t.Fatalf("SendPrompt live: %v", err)
	}
	_ = waitEvent(t, doneCh)

	rawLog, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	var startLines []string
	for _, line := range strings.Split(string(rawLog), "\n") {
		if strings.HasPrefix(line, "start ") {
			startLines = append(startLines, line)
		}
	}
	if len(startLines) != 3 {
		t.Fatalf("expected 3 start lines, got %d:\n%s", len(startLines), string(rawLog))
	}
	if strings.Contains(startLines[0], "attache-voice.ts") {
		t.Errorf("web Conversation must not load attache-voice.ts: %s", startLines[0])
	}
	if strings.Contains(startLines[1], "attache-voice.ts") {
		t.Errorf("voice_delegation Conversation must not load attache-voice.ts: %s", startLines[1])
	}
	if !strings.Contains(startLines[1], "--append-system-prompt Lead with a short spoken summary.") {
		t.Errorf("voice_delegation should pass --append-system-prompt: %s", startLines[1])
	}
	if !strings.Contains(startLines[2], "--extension "+voiceExtPath) {
		t.Errorf("voice_live Conversation must pass --extension %s: %s", voiceExtPath, startLines[2])
	}
	if !strings.Contains(startLines[2], "--thinking off") {
		t.Errorf("voice_live Conversation must pass --thinking off: %s", startLines[2])
	}
	if !strings.Contains(startLines[2], "--append-system-prompt Speak in two plain sentences.") {
		t.Errorf("voice_live Conversation must pass --append-system-prompt: %s", startLines[2])
	}
}

func TestAvailableModelsReportSupportedThinkingLevels(t *testing.T) {
	const fakeModels = `[
		{"id": "plain", "provider": "p", "reasoning": true},
		{"id": "mapped", "provider": "p", "reasoning": true, "thinkingLevelMap": {"off": null, "minimal": null, "xhigh": "xhigh"}},
		{"id": "none", "provider": "p", "reasoning": false}
	]`
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	mgr := agent.NewManager(agent.ManagerConfig{
		Binary:        exe,
		SessionsDir:   t.TempDir(),
		IdleTimeout:   time.Minute,
		ShutdownGrace: 2 * time.Second,
		ExtraEnv:      []string{fakepi.EnvHelperMode + "=1", "FAKE_PI_MODELS=" + fakeModels},
	})
	defer mgr.Shutdown(context.Background())

	avail, err := mgr.ListAvailableModels(context.Background(), agent.ConversationSpec{ConversationID: "conv", Owner: "alice", Origin: "web"})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, m := range avail {
		got[m.ModelID] = strings.Join(m.ThinkingLevels, " ")
	}
	for id, want := range map[string]string{
		"plain":  "off minimal low medium high",
		"mapped": "low medium high xhigh",
		"none":   "off",
	} {
		if got[id] != want {
			t.Errorf("%s levels = %q, want %q", id, got[id], want)
		}
	}
}
