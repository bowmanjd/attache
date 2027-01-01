package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/bowmanjd/attache/internal/agent"
	"github.com/bowmanjd/attache/internal/agent/fakepi"
	"github.com/bowmanjd/attache/internal/chat"
	"github.com/bowmanjd/attache/internal/config"
	"github.com/bowmanjd/attache/internal/events"
	"github.com/bowmanjd/attache/internal/history"
	"github.com/bowmanjd/attache/internal/httpapi"
	"github.com/bowmanjd/attache/internal/jail"
	"github.com/bowmanjd/attache/internal/localsocket"
	"github.com/bowmanjd/attache/internal/research"
	"github.com/bowmanjd/attache/internal/store"
	"github.com/bowmanjd/attache/internal/websearch"
)

type commandEnv struct {
	cfg    *config.Config
	store  *store.Store
	chat   *chat.Service
	agent  *agent.Manager
	policy *jail.Policy
}

func newCommandEnv(t *testing.T) *commandEnv {
	t.Helper()
	// Socket paths have a short length limit, which t.TempDir can exceed.
	dir, err := os.MkdirTemp("", "cmd")
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.StateDir = dir
	cfg.ExternalURL = "https://attache.example"
	cfg.Members.Names = []string{"alice", "bob"}
	cfg.Sandbox.Enabled = true
	cfg.Sandbox.Env = map[string]string{"ATTACHE_TEST_CLI": "1"}
	policy := jail.PolicyFromConfig(cfg, "")
	roster, err := config.NewStaticMemberRoster([]string{"alice", "bob"})
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	hub := events.NewHub(128)
	chatSvc := chat.NewService(cfg, st, nil, hub)
	chatSvc.SetRoster(roster)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	mgr := agent.NewManager(agent.ManagerConfig{
		Binary: exe, SessionsDir: cfg.SessionsDir(), SocketsDir: policy.ConversationSocketsDir,
		IdleTimeout: 5 * time.Minute, ShutdownGrace: 2 * time.Second,
		ExtraEnv: []string{fakepi.EnvHelperMode + "=1"}, OnEvent: chatSvc.HandleAgentEvent,
	})
	chatSvc.SetAgentManager(mgr)
	researchSvc := research.New(research.Options{
		Config: cfg, Roster: roster, Store: st, Chat: chatSvc, SettleDelay: 50 * time.Millisecond,
	})
	searchSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"results":[{"title":"Pea soup","url":"https://soup.test","content":"Boil\n the peas."}]}`)
	}))
	t.Cleanup(searchSrv.Close)
	api := httpapi.New(httpapi.Options{
		WebSearch: websearch.New(config.WebSearchConfig{URL: searchSrv.URL}),
		DevMember: "alice", Chat: chatSvc, Hub: hub, Research: researchSvc, History: history.New(st), AgentCallbacks: mgr,
	})
	mgr.SetCommandHandler(api.ServeAgentCommand)
	scripts, err := localsocket.Listen(filepath.Join(dir, "scripts.sock"), scriptRoutes(http.NotFoundHandler(), api.ScriptCommands()))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("ATTACHE_NOTIFY_SOCKET", filepath.Join(dir, "scripts.sock"))
	t.Setenv(localsocket.ConversationEnv, "")
	t.Cleanup(func() {
		_ = scripts.Close()
		researchSvc.Close()
		chatSvc.Close()
		_ = mgr.Shutdown(context.Background())
		hub.Close()
		_ = st.Close()
		_ = os.RemoveAll(dir)
	})
	return &commandEnv{cfg: cfg, store: st, chat: chatSvc, agent: mgr, policy: policy}
}

// converse starts a Conversation with a running agent process, and returns its ID and socket.
func (e *commandEnv) converse(t *testing.T, owner, title, message string) (string, string) {
	t.Helper()
	ctx := context.Background()
	conv, err := e.store.CreateConversation(ctx, store.CreateConversationParams{Owner: owner, Title: title, Origin: "web"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.chat.DispatchWithPrompt(ctx, conv.ID, owner, message, ""); err != nil {
		t.Fatal(err)
	}
	socket, ok := e.agent.SocketForTest(conv.ID)
	if !ok || socket == "" {
		t.Fatal("the agent process has no socket")
	}
	return conv.ID, socket
}

func command(stdin string, args ...string) (string, error) {
	var out, errOut bytes.Buffer
	err := runWithIO(args, strings.NewReader(stdin), &out, &errOut)
	return out.String(), err
}

func TestHistoryAndResearchCommands(t *testing.T) {
	env := newCommandEnv(t)
	otters, _ := env.converse(t, "bob", "Sea animals", "Do otters hold paws?")
	asking, socket := env.converse(t, "alice", "Asking", "What did bob ask about otters?")
	t.Setenv(localsocket.ConversationEnv, socket)

	out, err := command("", "history", "search", "otters", "--limit", "5")
	if err != nil || !strings.Contains(out, "id: "+otters) || strings.Contains(out, asking) {
		t.Fatalf("search = %v, want bob's conversation without the asking one:\n%s", err, out)
	}
	if out, err = command("", "history", "read", otters, "--steps"); err != nil || !strings.Contains(out, "Do otters hold paws?") {
		t.Fatalf("read = %v\n%s", err, out)
	}
	if _, err = command("", "history", "read", "conv_missing"); err == nil || !strings.Contains(err.Error(), "no conversation has that id") {
		t.Fatalf("read of an unknown conversation = %v", err)
	}

	out, err = command("Compare it's $5 pumps", "research", "start", "--title", "Heat pumps")
	id := regexp.MustCompile(`(?m)^id: (\S+)$`).FindStringSubmatch(out)
	if err != nil || len(id) != 2 || !strings.Contains(out, "Link: https://attache.example/c/"+id[1]) {
		t.Fatalf("start = %v\n%s", err, out)
	}
	conv, err := env.store.GetConversation(context.Background(), id[1])
	if err != nil || conv.Owner != "alice" {
		t.Fatalf("research conversation = %+v, %v; want alice's", conv, err)
	}
	deadline := time.Now().Add(8 * time.Second)
	for !strings.Contains(out, "Status: completed") && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
		if out, err = command("", "research", "check", id[1]); err != nil {
			t.Fatal(err)
		}
	}
	if !strings.Contains(out, "Compare it's $5 pumps") {
		t.Fatalf("check does not show the result:\n%s", out)
	}
	var exit *exitError
	if out, err = command("", "research", "cancel"); !errors.As(err, &exit) || !strings.Contains(out, "No running research") {
		t.Fatalf("cancel without running research = %v, %s", err, out)
	}
	if _, err = command("", "research", "check", "--for", "bob"); err == nil || !strings.Contains(err.Error(), "leave out --for") {
		t.Fatalf("--for another person inside a conversation = %v", err)
	}
	if out, err = command("", "research", "check", "--for", "Alice"); err != nil || !strings.Contains(out, id[1]) {
		t.Fatalf("--for the conversation's own person = %v\n%s", err, out)
	}
}

func TestScheduledScriptCommands(t *testing.T) {
	env := newCommandEnv(t)
	// This test environment has no browser, but the request must get as far as finding that out.
	if _, err := command("", "browser", "tabs", "--for", "alice"); err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Fatalf("browser from a script = %v", err)
	}
	otters, _ := env.converse(t, "bob", "Sea animals", "Do otters hold paws?")

	if out, err := command("", "history", "search", "otters"); err != nil || !strings.Contains(out, otters) {
		t.Fatalf("search = %v\n%s", err, out)
	}
	if _, err := command("", "research", "start", "--title", "Pumps", "Compare pumps"); err == nil || !strings.Contains(err.Error(), "--for NAME") {
		t.Fatalf("start without a person = %v", err)
	}
	if _, err := command("", "research", "start", "--for", "carol", "--title", "Pumps", "Compare pumps"); err == nil || !strings.Contains(err.Error(), "alice, bob") {
		t.Fatalf("start for an unknown person = %v", err)
	}
	if out, err := command("", "research", "start", "--for", "household", "--title", "Pumps", "SLOW"); err != nil {
		t.Fatalf("start = %v\n%s", err, out)
	}
	var exit *exitError
	if out, err := command("", "research", "start", "--for", "Alice", "--title", "Pumps", "SLOW"); !errors.As(err, &exit) || !strings.Contains(out, "still running") {
		t.Fatalf("second start = %v, %s; want a failure", err, out)
	}
	out, err := command("", "research", "check", "--for", "alice")
	if err != nil || !strings.Contains(out, "For: household") {
		t.Fatalf("check = %v\n%s", err, out)
	}
	tasks, err := env.store.ListRunningResearch(context.Background())
	if err != nil || len(tasks) != 1 {
		t.Fatalf("running tasks = %v, %v", tasks, err)
	}
	conv, err := env.store.GetConversation(context.Background(), tasks[0].ConversationID)
	if err != nil || len(conv.Participants) != 2 {
		t.Fatalf("participants = %v, %v; want everyone", conv.Participants, err)
	}
	if out, err = command("", "research", "cancel", "--for", "household"); err != nil || !strings.Contains(out, "Cancelled: Pumps") {
		t.Fatalf("cancel = %v\n%s", err, out)
	}
}

func TestSandboxedCommandReachesOnlyItsOwnConversation(t *testing.T) {
	bwrap, err := exec.LookPath("bwrap")
	if err != nil {
		t.Skip("bwrap not available on PATH")
	}
	if out, err := exec.Command(bwrap, "--ro-bind", "/", "/", "--unshare-user", "--unshare-pid", "--proc", "/proc", "--", "true").CombinedOutput(); err != nil {
		t.Skipf("bwrap user namespaces unavailable: %v (%s)", err, out)
	}
	env := newCommandEnv(t)
	otters, bobs := env.converse(t, "bob", "Sea animals", "Do otters hold paws?")
	_, alices := env.converse(t, "alice", "Asking", "hello")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	sandbox := func(socket, script string) (string, int) {
		var out bytes.Buffer
		code, err := env.policy.RunShell(context.Background(), jail.ShellRequest{
			Cwd: "/", Command: script, Stdout: &out, Stderr: &out,
			Environ: []string{"PATH=" + os.Getenv("PATH"), localsocket.ConversationEnv + "=" + socket},
		})
		if err != nil {
			t.Fatalf("RunShell: %v\n%s", err, out.String())
		}
		return out.String(), code
	}
	list := "ls " + env.policy.ConversationSocketsDir + "; "

	out, code := sandbox(alices, list+exe+" history search otters")
	if code != 0 || !strings.Contains(out, otters) || !strings.Contains(out, filepath.Base(alices)) || strings.Contains(out, filepath.Base(bobs)) {
		t.Errorf("exit %d, want alice's socket only, and a result:\n%s", code, out)
	}
	if out, code = sandbox(alices, localsocket.ConversationEnv+"="+bobs+" "+exe+" history search otters"); code == 0 {
		t.Errorf("a command reached another conversation's socket:\n%s", out)
	}
	if out, _ = sandbox("", list); strings.TrimSpace(out) != "" {
		t.Errorf("a scheduled job can see conversation sockets:\n%s", out)
	}
	if out, _ = sandbox("/etc/../"+env.cfg.DBPath(), "cat "+env.cfg.DBPath()+" 2>/dev/null | wc -c"); strings.TrimSpace(out) != "0" {
		t.Errorf("the socket variable uncovered a hidden file:\n%s", out)
	}
	if out, _ = sandbox(alices, "echo $PATH"); !strings.HasSuffix(strings.TrimSpace(out), ":"+filepath.Dir(exe)) {
		t.Errorf("attache is not on PATH: %s", out)
	}
}

func TestSocketsDirectoryExistsBeforeTheFirstConversation(t *testing.T) {
	env := newCommandEnv(t)
	if info, err := os.Stat(env.policy.ConversationSocketsDir); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("sockets directory = %v, %v; want a private directory", info, err)
	}
}

func TestConversationSocketClosesWithItsAgentProcess(t *testing.T) {
	env := newCommandEnv(t)
	id, socket := env.converse(t, "alice", "Asking", "hello")
	if _, err := env.agent.CloseConversation(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	if _, err := localsocket.Client(socket, 0).Post("http://attache/history/search", "application/json", http.NoBody); err == nil {
		t.Fatal("the socket still answers")
	}
	if _, err := os.Stat(socket); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the socket file remains: %v", err)
	}
}
