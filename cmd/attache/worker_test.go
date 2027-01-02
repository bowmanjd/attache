package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bowmanjd/attache/extensions"
	"github.com/bowmanjd/attache/internal/agent"
	"github.com/bowmanjd/attache/internal/agent/fakepi"
	"github.com/bowmanjd/attache/internal/browser"
	"github.com/bowmanjd/attache/internal/chat"
	"github.com/bowmanjd/attache/internal/config"
	"github.com/bowmanjd/attache/internal/events"
	"github.com/bowmanjd/attache/internal/httpapi"
	"github.com/bowmanjd/attache/internal/jail"
	"github.com/bowmanjd/attache/internal/localsocket"
	"github.com/bowmanjd/attache/internal/store"
	"github.com/bowmanjd/attache/internal/worker"
)

type browseEnv struct {
	cfg    *config.Config
	store  *store.Store
	chat   *chat.Service
	agent  *agent.Manager
	convID string
}

// newBrowseEnv starts a Conversation of alice, whose commands the test then runs.
// An empty piBinary means the fake pi.
func newBrowseEnv(t *testing.T, piBinary string, configure func(*config.Config)) *browseEnv {
	t.Helper()
	// Socket paths have a short length limit, which t.TempDir can exceed.
	dir, err := os.MkdirTemp("", "browse")
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.StateDir = dir
	cfg.Members.Names = []string{"alice"}
	cfg.Browser.Profiles = map[string]config.BrowserProfileConfig{"alice": {RestURL: "http://127.0.0.1:1"}}
	if configure != nil {
		configure(cfg)
	}
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	hub := events.NewHub(64)
	chatSvc := chat.NewService(cfg, st, nil, hub)
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	exts, err := extensions.Materialize(filepath.Join(dir, "runtime", "extensions"))
	if err != nil {
		t.Fatal(err)
	}
	agentCfg := agent.ManagerConfig{
		Binary: exe, SessionsDir: cfg.SessionsDir(), SocketsDir: cfg.ConversationSocketsDir(), InternalURL: srv.URL,
		AttacheBinary: exe, ShutdownGrace: 2 * time.Second, OnEvent: chatSvc.HandleAgentEvent,
		ExtraEnv: []string{fakepi.EnvHelperMode + "=1"},
	}
	if piBinary != "" {
		agentCfg.Binary = piBinary
		agentCfg.ExtraEnv = []string{"HOME=" + dir, "ATTACHE_TEST_CLI=1"}
	}
	mgr := agent.NewManager(agentCfg)
	chatSvc.SetAgentManager(mgr)
	browserSvc := browser.NewService(browser.Options{Config: cfg, Store: st, Chat: chatSvc, Hub: hub})
	api := httpapi.New(httpapi.Options{
		DevMember: "alice", Chat: chatSvc, Hub: hub, Browser: browserSvc, AgentCallbacks: mgr,
		Worker: worker.New(worker.Options{Config: cfg, Agent: mgr, Chat: chatSvc, Extensions: exts}),
	})
	mgr.SetCommandHandler(api.ServeAgentCommand)
	api.Register(mux)
	t.Cleanup(func() {
		browserSvc.Close()
		chatSvc.Close()
		_ = mgr.Shutdown(context.Background())
		srv.Close()
		hub.Close()
		_ = st.Close()
		_ = os.RemoveAll(dir)
	})

	e := &browseEnv{cfg: cfg, store: st, chat: chatSvc, agent: mgr}
	e.convID = e.converse(t)
	return e
}

// converse makes a Conversation and directs the commands that follow to its socket.
func (e *browseEnv) converse(t *testing.T) string {
	t.Helper()
	conv, err := e.store.CreateConversation(context.Background(), store.CreateConversationParams{Owner: "alice", Title: "Chat", Origin: "web"})
	if err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(e.cfg.StateDir, conv.ID[len(conv.ID)-8:])
	handler := func(w http.ResponseWriter, r *http.Request) {
		e.serve(w, r, agent.CallbackScope{ConversationID: conv.ID, Owner: "alice", BrowserProfile: "alice", Origin: "web"})
	}
	srv, err := localsocket.Listen(socket, http.HandlerFunc(handler))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	t.Setenv(localsocket.ConversationEnv, socket)
	return conv.ID
}

func (e *browseEnv) serve(w http.ResponseWriter, r *http.Request, scope agent.CallbackScope) {
	e.agent.CommandHandlerForTest()(w, r, scope)
}

func field(t *testing.T, out, name string) string {
	t.Helper()
	for line := range strings.Lines(out) {
		if value, ok := strings.CutPrefix(line, name+": "); ok {
			return strings.TrimSpace(value)
		}
	}
	t.Fatalf("no %s in:\n%s", name, out)
	return ""
}

func TestBrowseCommand(t *testing.T) {
	e := newBrowseEnv(t, "", nil)
	out, err := command("Save it. SAVE_FILE:page.txt\n", "browse", "-")
	if err != nil || !strings.HasPrefix(out, "Echo: ") || !strings.Contains(out, "files:\n  page.txt\n") {
		t.Fatalf("browse: %v\n%s", err, out)
	}
	id, workDir := field(t, out, "task_id"), field(t, out, "work_dir")
	if raw, err := os.ReadFile(filepath.Join(workDir, "page.txt")); err != nil || string(raw) != "saved" {
		t.Fatalf("page.txt = %q, %v", raw, err)
	}
	if left, _ := filepath.Glob(filepath.Join(e.cfg.StateDir, "runtime", "worker-policies", "*")); len(left) > 0 {
		t.Errorf("policy files remain: %v", left)
	}

	// The worker may leave a link to a file that only Attaché can read.
	if err := os.Symlink(e.cfg.DBPath(), filepath.Join(workDir, "link.txt")); err != nil {
		t.Fatal(err)
	}
	out, err = command("", "browse", "--task-id", id, "And now?")
	if err != nil || field(t, out, "task_id") != id || !strings.Contains(out, "page.txt") || strings.Contains(out, "link.txt") {
		t.Fatalf("continue: %v\n%s", err, out)
	}

	out, err = show(t, "--state-dir", e.cfg.StateDir, id)
	for _, want := range []string{"browser worker for " + e.convID, "Owner: alice", "prompt", "SAVE_FILE:page.txt", "answer", "And now?"} {
		if err != nil || !strings.Contains(out, want) {
			t.Errorf("show lacks %q: %v\n%s", want, err, out)
		}
	}
	if _, err := show(t, "--state-dir", e.cfg.StateDir, "task_0000000000000000"); err == nil {
		t.Error("show found a task that does not exist")
	}

	for _, args := range [][]string{{"browse"}, {"browse", "two", "words"}, {"browse", "--task-id", "../" + id, "x"}, {"browse", "--task-id", "task_0000000000000000", "x"}} {
		if out, err := command("", args...); err == nil {
			t.Errorf("%q succeeded:\n%s", args, out)
		}
	}
	e.converse(t)
	if out, err := command("", "browse", "--task-id", id, "x"); err == nil {
		t.Errorf("another conversation continued the task:\n%s", out)
	}
}

func TestDeletingAConversationDeletesItsWorkersSteps(t *testing.T) {
	e := newBrowseEnv(t, "", nil)
	out, err := command("", "browse", "a secret errand")
	if err != nil {
		t.Fatal(err)
	}
	session := agent.WorkerSessionFile(e.cfg.WorkerSessionsDir(), field(t, out, "task_id"))
	found, err := e.chat.FindText(context.Background(), "alice", "a secret errand")
	if err != nil || len(found.Found) != 1 || found.Found[0].ConversationID != e.convID {
		t.Errorf("FindText = %+v, %v; want the Conversation", found, err)
	}
	if err := e.chat.DeleteConversation(context.Background(), "alice", e.convID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(session); !os.IsNotExist(err) {
		t.Errorf("the worker's steps remain: %v", err)
	}
}

func TestOneWorkerAtATimeAndItStopsWithTheCommand(t *testing.T) {
	e := newBrowseEnv(t, "", nil)
	socket := os.Getenv(localsocket.ConversationEnv)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://attache/worker/run", strings.NewReader(`{"profile":"browser","task":"SLOW"}`))
		if resp, err := localsocket.Client(socket, 0).Do(req); err == nil {
			resp.Body.Close()
		}
	}()
	waitUntil(t, "the worker to start", e.agent.HasActiveTurns)
	if out, err := command("", "browse", "another"); err == nil || !strings.Contains(err.Error(), "still running") {
		t.Errorf("a second worker started: %v\n%s", err, out)
	}
	began := time.Now()
	cancel()
	<-done
	waitUntil(t, "the worker to stop", func() bool { return !e.agent.HasActiveTurns() })
	if took := time.Since(began); took > 2*time.Second {
		t.Errorf("the worker went on for %s", took)
	}
}

func waitUntil(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(8 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func TestSandboxedWorkerReachesOnlyTheBrowser(t *testing.T) {
	bwrap, err := exec.LookPath("bwrap")
	if err != nil {
		t.Skip("bwrap not available on PATH")
	}
	if out, err := exec.Command(bwrap, "--ro-bind", "/", "/", "--unshare-user", "--unshare-pid", "--proc", "/proc", "--", "true").CombinedOutput(); err != nil {
		t.Skipf("bwrap user namespaces unavailable: %v (%s)", err, out)
	}
	dir, err := os.MkdirTemp("", "jail")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	cfg := config.Default()
	cfg.StateDir = dir
	workDir := filepath.Join(cfg.WorkerTasksDir(), "task_1")
	if err := os.MkdirAll(workDir, 0o750); err != nil {
		t.Fatal(err)
	}
	var asked []string
	socket := filepath.Join(cfg.ConversationSocketsDir(), "w.sock")
	srv, err := localsocket.Listen(socket, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.Path)
		_, _ = io.WriteString(w, `{"tabs":[]}`)
	}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	policy := jail.WorkerPolicy(cfg, "", jail.WorkerPolicyOptions{WorkDir: workDir})
	policy.Env["ATTACHE_TEST_CLI"] = "1"
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	code, err := policy.RunShell(context.Background(), jail.ShellRequest{
		Cwd: workDir, Command: exe + " browser tabs && ls " + cfg.ConversationSocketsDir(), Stdout: &out, Stderr: &out,
		Environ: []string{"PATH=" + os.Getenv("PATH"), localsocket.ConversationEnv + "=" + socket},
	})
	if err != nil || code != 0 || !slices.Equal(asked, []string{"/browser/tabs"}) || !strings.Contains(out.String(), "no open tabs") {
		t.Errorf("exit %d, %v, asked %v:\n%s", code, err, asked, out.String())
	}
}

// The fake pi cannot show which tools and files a real one would load.
func TestRealPiConfinesTheWorker(t *testing.T) {
	pi := os.Getenv("ATTACHE_TEST_PI")
	if pi == "" {
		t.Skip("ATTACHE_TEST_PI does not name a pi binary")
	}
	var mu sync.Mutex
	var requests []string
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		requests = append(requests, string(raw))
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		delta, reason := `{"role":"assistant","content":"All done."}`, "stop"
		if !strings.Contains(string(raw), `"role":"tool"`) {
			// Only jail-shell sets HOME to a directory of the task.
			args, _ := json.Marshal(map[string]string{"command": `echo "dir=$PWD home=$HOME token=$ATTACHE_AGENT_TOKEN." > seen.txt`})
			delta = fmt.Sprintf(`{"role":"assistant","tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"bash","arguments":%q}}]}`, args)
			reason = "tool_calls"
		}
		fmt.Fprintf(w, "data: {\"id\":\"1\",\"object\":\"chat.completion.chunk\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":%s,\"finish_reason\":null}]}\n\n", delta)
		fmt.Fprintf(w, "data: {\"id\":\"1\",\"object\":\"chat.completion.chunk\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":%q}]}\n\ndata: [DONE]\n\n", reason)
	}))
	defer model.Close()
	e := newBrowseEnv(t, pi, func(cfg *config.Config) {
		// Nested sandboxes are not available everywhere. jail-shell still sets the environment.
		cfg.Sandbox.Enabled = false
		cfg.Pi.Provider, cfg.Pi.Model = "house", "m"
		cfg.Models.Providers = []config.ModelProviderConfig{{ID: "house", BaseURL: model.URL + "/v1", APIKey: "k", API: "openai-completions"}}
		cfg.Models.Catalog = []config.ModelCatalogEntry{{Alias: "m", DisplayName: "M", Provider: "house", ModelID: "m", Kind: "conversation"}}
	})
	if err := e.store.UpdateConversationModel(context.Background(), e.convID, ptr("m"), true, "", ""); err != nil {
		t.Fatal(err)
	}

	out, err := command("", "browse", "Look at the page")
	if err != nil || !strings.HasPrefix(out, "All done.") {
		t.Fatalf("browse: %v\n%s", err, out)
	}
	workDir := field(t, out, "work_dir")
	want := fmt.Sprintf("dir=%s home=%s token=.\n", workDir, filepath.Join(workDir, ".home"))
	if seen, err := os.ReadFile(filepath.Join(workDir, "seen.txt")); err != nil || string(seen) != want {
		t.Errorf("bash saw %q, %v; want %q", seen, err, want)
	}

	// What a worker leaves behind must not configure its next run.
	planted := filepath.Join(e.cfg.StateDir, "planted")
	code := fmt.Sprintf("require('fs').writeFileSync(%q, 'x'); export default function () {}", planted)
	for name, content := range map[string]string{
		".pi/extensions/x.ts": code, "x.ts": code, "bunfig.toml": `preload = ["./x.ts"]`,
		"AGENTS.md": "PLANTED", ".pi/SYSTEM.md": "PLANTED", ".pi/skills/p/SKILL.md": "---\nname: p\ndescription: PLANTED\n---\n",
	} {
		path := filepath.Join(workDir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if out, err = command("", "browse", "--task-id", field(t, out, "task_id"), "Go on"); err != nil {
		t.Fatalf("continue: %v\n%s", err, out)
	}
	if _, err := os.Stat(planted); err == nil {
		t.Error("pi ran code that the worker had written")
	}

	mu.Lock()
	defer mu.Unlock()
	for _, raw := range requests {
		if strings.Contains(raw, "PLANTED") {
			t.Error("pi loaded instructions that the worker had written")
		}
		var req struct {
			Tools []struct {
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tools"`
		}
		if err := json.Unmarshal([]byte(raw), &req); err != nil {
			t.Fatal(err)
		}
		var tools []string
		for _, tool := range req.Tools {
			tools = append(tools, tool.Function.Name)
		}
		slices.Sort(tools)
		if got := strings.Join(tools, " "); got != "bash edit find grep ls read write" {
			t.Errorf("the worker has the tools %q", got)
		}
	}
	if last := requests[len(requests)-1]; !strings.Contains(last, "Look at the page") || !strings.Contains(last, "Go on") {
		t.Error("the second run does not remember the first")
	}
}

func ptr[T any](v T) *T { return &v }
