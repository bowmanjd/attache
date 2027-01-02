package jail_test

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bowmanjd/attache/internal/config"
	"github.com/bowmanjd/attache/internal/jail"
)

type workerFixture struct {
	cfg     *config.Config
	policy  *jail.Policy
	workDir string
	// secrets are files that hold the text SECRET and must stay out of reach.
	secrets []string
}

func newWorkerFixture(t *testing.T) workerFixture {
	t.Helper()
	root := t.TempDir()
	lake, state, scripts := filepath.Join(root, "lake"), filepath.Join(root, "state"), filepath.Join(root, "scripts")
	cfg := config.Default()
	cfg.StateDir = state
	cfg.Members.Names = []string{"alice"}
	cfg.Pi.ProxyURL = "http://127.0.0.1:1"
	cfg.Transcripts.MemberDirTemplate = filepath.Join(root, "transcripts", "{member}")
	cfg.Sandbox.WritablePaths = []string{filepath.Join(lake, "{member}", "documents"), scripts}
	cfg.Sandbox.WorkerHiddenPaths = []string{lake}
	cfg.Sandbox.WorkerTasksDir = filepath.Join(scripts, "worker-tasks")
	cfg.Sandbox.ProxyTokenFile = filepath.Join(root, "tokens", "scripts")
	cfg.Sandbox.Env = map[string]string{
		"PATH": os.Getenv("PATH"), "SSL_CERT_FILE": "/ca.pem", "UV_EXCLUDE_NEWER": "7 days",
		"HAB_TOKEN": "placeholder", "HA_URL": "https://ha.test", "ATTACHE_NOTIFY_SOCKET": filepath.Join(state, "runtime", "notify.sock"),
		"HOME": filepath.Join(scripts, "home"), "SOMETHING_NEW": "1",
	}
	f := workerFixture{cfg: cfg, workDir: filepath.Join(cfg.Sandbox.WorkerTasksDir, "task_1")}
	f.secrets = []string{
		filepath.Join(lake, "alice", "documents", "diary.md"),
		filepath.Join(lake, "alice", "photos", "list.txt"),
		filepath.Join(scripts, "cron", "crontab"),
		filepath.Join(state, "attache.db"),
		filepath.Join(state, "pi-sessions", "a.jsonl"),
		filepath.Join(state, "runtime", "notify.sock"),
		filepath.Join(root, "transcripts", "alice", "chat.md"),
		filepath.Join(cfg.Sandbox.WorkerTasksDir, "task_2", "other.txt"),
		cfg.Sandbox.ProxyTokenFile,
	}
	for _, path := range f.secrets {
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, path, "SECRET")
	}
	for _, dir := range []string{f.workDir, filepath.Join(state, "runtime", "conversations")} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	writeTestFile(t, filepath.Join(f.workDir, "page.html"), "a page\n")
	f.policy = jail.WorkerPolicy(cfg, filepath.Join(root, "attache.json"), jail.WorkerPolicyOptions{WorkDir: f.workDir})
	return f
}

func TestWorkerPolicyAllowsOnlyTheWorkDir(t *testing.T) {
	f := newWorkerFixture(t)
	for i, path := range f.secrets {
		if err := f.policy.CheckPath(jail.ModeRead, f.workDir, path); err == nil {
			t.Errorf("a worker can read %s", path)
		}
		if err := f.policy.CheckPath(jail.ModeWrite, f.workDir, path); err == nil {
			t.Errorf("a worker can write %s", path)
		}
		link := filepath.Join(f.workDir, "link"+string(rune('a'+i)))
		if err := os.Symlink(path, link); err != nil {
			t.Fatal(err)
		}
		if err := f.policy.CheckPath(jail.ModeRead, f.workDir, link); err == nil {
			t.Errorf("a worker can read %s through a link", path)
		}
	}
	for _, dir := range []string{f.cfg.StateDir, f.cfg.Sandbox.WorkerTasksDir, filepath.Dir(f.cfg.StateDir), "/"} {
		if err := f.policy.CheckPath(jail.ModeTree, f.workDir, dir); err == nil {
			t.Errorf("a worker can search %s", dir)
		}
	}
	for mode, path := range map[jail.Mode]string{
		jail.ModeRead: "page.html", jail.ModeWrite: "new/file.txt", jail.ModeTree: ".",
	} {
		if err := f.policy.CheckPath(mode, f.workDir, path); err != nil {
			t.Errorf("a worker cannot %s its own %s: %v", mode, path, err)
		}
	}
	if err := f.policy.CheckPath(jail.ModeWrite, f.workDir, "/etc/hosts"); err == nil {
		t.Error("a worker can write outside its directory")
	}

	// Atty still reads the results.
	if err := jail.PolicyFromConfig(f.cfg, "").CheckPath(jail.ModeRead, "/", filepath.Join(f.workDir, "page.html")); err != nil {
		t.Errorf("Atty cannot read a worker's file: %v", err)
	}
}

func TestWorkerPolicyKeepsOnlyHarmlessEnv(t *testing.T) {
	f := newWorkerFixture(t)
	want := map[string]string{
		"PATH": os.Getenv("PATH"), "SSL_CERT_FILE": "/ca.pem", "UV_EXCLUDE_NEWER": "7 days",
		"HOME": filepath.Join(f.workDir, ".home"), "TMPDIR": filepath.Join(f.workDir, ".tmp"),
	}
	for name, value := range f.policy.Env {
		if want[name] != value {
			t.Errorf("env has %s=%s", name, value)
		}
	}
	if len(f.policy.Env) != len(want) || f.policy.ProxyURL != "" || f.policy.ProxyTokenFile != "" {
		t.Errorf("policy = %+v", f.policy)
	}
}

func TestUnshareNetIsOptional(t *testing.T) {
	f := newWorkerFixture(t)
	if slices.Contains(f.policy.BuildBwrapArgs(f.workDir, "", []string{"true"}), "--unshare-net") {
		t.Error("the network is gone without asking")
	}
	offline := jail.WorkerPolicy(f.cfg, "", jail.WorkerPolicyOptions{WorkDir: f.workDir, UnshareNet: true})
	if !slices.Contains(offline.BuildBwrapArgs(f.workDir, "", []string{"true"}), "--unshare-net") {
		t.Error("the network is still there")
	}
}

func TestWorkerShellSeesOnlyTheWorkDir(t *testing.T) {
	bwrap, err := exec.LookPath("bwrap")
	if err != nil {
		t.Skip("bwrap not available on PATH")
	}
	if out, err := exec.Command(bwrap, "--ro-bind", "/", "/", "--unshare-user", "--unshare-pid", "--proc", "/proc", "--", "true").CombinedOutput(); err != nil {
		t.Skipf("bwrap user namespaces unavailable: %v (%s)", err, out)
	}
	f := newWorkerFixture(t)
	var script strings.Builder
	for _, path := range f.secrets {
		script.WriteString("cat '" + path + "' 2>/dev/null\n")
		script.WriteString("echo changed 2>/dev/null > '" + path + "'\n")
	}
	script.WriteString("cat page.html; echo saved > result.txt; ls '" + f.cfg.Sandbox.WorkerTasksDir + "'\n")
	script.WriteString("touch /etc/worker 2>/dev/null && echo WROTE_OUTSIDE; true\n")
	var out bytes.Buffer
	code, err := f.policy.RunShell(context.Background(), jail.ShellRequest{
		Cwd: f.workDir, Command: script.String(), Stdout: &out, Stderr: &out, Environ: []string{"PATH=" + os.Getenv("PATH")},
	})
	if err != nil || code != 0 {
		t.Fatalf("RunShell = %d, %v\n%s", code, err, out.String())
	}
	if got := strings.Join(strings.Fields(out.String()), " "); got != "a page task_1" {
		t.Errorf("the worker printed %q", got)
	}
	if raw, err := os.ReadFile(filepath.Join(f.workDir, "result.txt")); err != nil || string(raw) != "saved\n" {
		t.Errorf("result.txt = %q, %v", raw, err)
	}
	for _, path := range f.secrets {
		if raw, err := os.ReadFile(path); err != nil || string(raw) != "SECRET" {
			t.Errorf("%s = %q, %v after the worker ran", path, raw, err)
		}
	}
}
