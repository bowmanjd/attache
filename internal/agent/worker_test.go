package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bowmanjd/attache/internal/agent"
	"github.com/bowmanjd/attache/internal/agent/fakepi"
)

type workerEnv struct {
	mgr     *agent.Manager
	spec    agent.WorkerSpec
	log     string
	envOut  string
	sockets string
	// scopes are the ones the worker's commands came with.
	scopes chan agent.CallbackScope
}

func newWorkerEnv(t *testing.T) *workerEnv {
	t.Helper()
	// Socket paths have a short length limit, which t.TempDir can exceed.
	dir, err := os.MkdirTemp("", "worker")
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	e := &workerEnv{
		log: filepath.Join(dir, "log"), envOut: filepath.Join(dir, "env"), sockets: filepath.Join(dir, "s"),
		scopes: make(chan agent.CallbackScope, 4),
	}
	e.mgr = agent.NewManager(agent.ManagerConfig{
		Binary: exe, SessionsDir: filepath.Join(dir, "sessions"), SocketsDir: e.sockets, ShutdownGrace: 2 * time.Second,
		JailPolicyPath: "/attys-policy.json", Extensions: []string{"/members-extension.ts"}, Skills: []string{"/attys-skills"},
		ExtraEnv: []string{fakepi.EnvHelperMode + "=1", "FAKE_PI_LOG=" + e.log, "FAKE_PI_ENV_OUT=" + e.envOut},
		OnEvent:  func(evt agent.Event) { t.Errorf("a worker's event reached the Conversations: %+v", evt) },
	})
	t.Cleanup(func() {
		_ = e.mgr.Shutdown(context.Background())
		_ = os.RemoveAll(dir)
	})
	id := agent.NewWorkerTaskID()
	e.spec = agent.WorkerSpec{
		TaskID: id, WorkDir: filepath.Join(dir, "work"), PolicyPath: "/workers-policy.json",
		SessionFile: agent.WorkerSessionFile(filepath.Join(dir, "worker-sessions"), id), AgentDir: filepath.Join(dir, "agent"),
		Extensions: []string{"/guard.ts"}, SystemPrompt: "You are a worker.", Provider: "local", ModelID: "vision", ThinkingLevel: "high",
		Scope: agent.CallbackScope{ConversationID: "conv_1", Owner: "alice", BrowserProfile: "alice", Origin: "web"},
		Commands: func(w http.ResponseWriter, r *http.Request, scope agent.CallbackScope) {
			e.scopes <- scope
			_, _ = io.WriteString(w, "{}")
		},
	}
	if err := os.MkdirAll(e.spec.WorkDir, 0o750); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *workerEnv) requireNothingLeft(t *testing.T) {
	t.Helper()
	if e.mgr.IsRunning(e.spec.TaskID) {
		t.Error("the worker is still running")
	}
	if left, _ := filepath.Glob(filepath.Join(e.sockets, "*")); len(left) > 0 {
		t.Errorf("sockets remain: %v", left)
	}
}

func TestRunWorkerIsSeparateFromTheConversation(t *testing.T) {
	e := newWorkerEnv(t)
	e.spec.Prompt = "/model SAVE_FILE:page.txt"
	answer, err := e.mgr.RunWorker(context.Background(), e.spec)
	if err != nil || !strings.Contains(answer, "Echo:") {
		t.Fatalf("RunWorker = %q, %v", answer, err)
	}
	e.requireNothingLeft(t)
	// The fake pi, like the real one, works in the directory that the session file names.
	if _, err := os.Stat(filepath.Join(e.spec.WorkDir, "page.txt")); err != nil {
		t.Errorf("the worker did not work in its directory: %v", err)
	}

	raw, _ := os.ReadFile(e.log)
	started, _, _ := strings.Cut(string(raw), "\n")
	for _, want := range []string{
		"--tools read,bash,edit,write,grep,find,ls ", "--no-extensions", "--no-approve", "--no-context-files", "--no-mcp", "--no-skills",
		"--extension /guard.ts", "--provider local", "--model vision", "--thinking high", "--append-system-prompt You are a worker.",
		"--agent-dir " + e.spec.AgentDir, "--session " + e.spec.SessionFile,
	} {
		if !strings.Contains(started, want) {
			t.Errorf("started without %q:\n%s", want, started)
		}
	}
	env, _ := os.ReadFile(e.envOut)
	if strings.Contains(started, "members-extension") || strings.Contains(started, "attys-skills") || strings.Contains(string(env), "attys-policy") {
		t.Errorf("the worker got something of Atty's:\n%s\n%s", started, env)
	}
	if !strings.Contains(string(env), "ATTACHE_JAIL_POLICY=/workers-policy.json\n") {
		t.Errorf("env = %s", env)
	}
	if !strings.Contains(string(raw), "started_in "+e.spec.AgentDir+"\n") {
		t.Error("the process started where the worker can plant files")
	}

	e.spec.Prompt = "And now?"
	if answer, err = e.mgr.RunWorker(context.Background(), e.spec); err != nil || !strings.Contains(answer, "And now?") {
		t.Fatalf("second run = %q, %v", answer, err)
	}
	steps, err := agent.ReadWorkerSteps(e.spec.SessionFile)
	kinds := make([]string, len(steps))
	for i, s := range steps {
		kinds[i] = string(s.Kind)
	}
	if got := strings.Join(kinds, " "); err != nil || got != "prompt answer prompt answer" {
		t.Errorf("steps = %q, %v", got, err)
	}
}

func TestWorkerCommandsHaveTheConversationsScope(t *testing.T) {
	e := newWorkerEnv(t)
	e.spec.Prompt = "BROWSER_HELP:Please sign in"
	if _, err := e.mgr.RunWorker(context.Background(), e.spec); err != nil {
		t.Fatal(err)
	}
	if got := <-e.scopes; got != e.spec.Scope {
		t.Errorf("scope = %+v", got)
	}
}

func TestRunWorkerStopsWithItsContext(t *testing.T) {
	e := newWorkerEnv(t)
	e.spec.Prompt = "SLOW"
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := e.mgr.RunWorker(ctx, e.spec)
		done <- err
	}()
	for deadline := time.Now().Add(5 * time.Second); !e.mgr.IsStreaming(e.spec.TaskID); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the worker did not start")
		}
	}
	if !e.mgr.HasActiveTurnsExcluding("conv_2") || e.mgr.HasActiveTurnsExcluding("conv_1") {
		t.Error("a worker must count as part of its own Conversation only")
	}
	began := time.Now()
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("RunWorker = %v", err)
	}
	if took := time.Since(began); took > 2*time.Second {
		t.Errorf("stopping took %s", took)
	}
	e.requireNothingLeft(t)
}

func TestRunWorkerReportsACrash(t *testing.T) {
	e := newWorkerEnv(t)
	e.spec.Prompt = "CRASH"
	if answer, err := e.mgr.RunWorker(context.Background(), e.spec); err == nil {
		t.Errorf("RunWorker = %q after a crash", answer)
	}
	e.requireNothingLeft(t)
}

func TestWorkerRecords(t *testing.T) {
	dir := t.TempDir()
	day := func(d int) time.Time { return time.Date(2027, 1, d, 12, 0, 0, 0, time.UTC) }
	save := func(conv string, runs ...time.Time) string {
		rec := agent.WorkerRecord{TaskID: agent.NewWorkerTaskID(), ConversationID: conv, Runs: runs}
		if err := agent.SaveWorkerRecord(dir, rec); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(agent.WorkerSessionFile(dir, rec.TaskID), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		return rec.TaskID
	}
	first, both, other := save("a", day(1)), save("a", day(1), day(3)), save("b", day(1))
	if err := agent.RemoveWorkerSessions(dir, "a", day(2), day(4)); err != nil {
		t.Fatal(err)
	}
	left := agent.WorkerSessionOwners(dir)
	if len(left) != 2 || left[agent.WorkerSessionFile(dir, first)] != "a" || left[agent.WorkerSessionFile(dir, other)] != "b" {
		raw, _ := json.Marshal(left)
		t.Errorf("left %s, want all but %s", raw, both)
	}
	if err := agent.RemoveWorkerSessions(dir, "a", time.Time{}, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if files, _ := filepath.Glob(filepath.Join(dir, "*")); len(files) != 2 {
		t.Errorf("files left: %v", files)
	}
	for _, id := range []string{"", "task_", "../task_0123456789abcdef", "task_0123456789abcdef/..", "task_0123456789ABCDEF"} {
		if agent.IsWorkerTaskID(id) {
			t.Errorf("%q passes for a task ID", id)
		}
	}
}
