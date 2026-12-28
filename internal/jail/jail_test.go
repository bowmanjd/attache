package jail_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bowmanjd/attache/internal/config"
	"github.com/bowmanjd/attache/internal/jail"
)

func TestCheckPathEnforcesHiddenReadOnlyWritableAndSymlinks(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	dataDir := filepath.Join(root, "family-data")
	writableDir := filepath.Join(dataDir, "alice", "home", "documents")
	importedDir := filepath.Join(dataDir, "alice", "imported")
	sessionsDir := filepath.Join(stateDir, "pi-sessions")
	aliceAgentDir := filepath.Join(stateDir, "members", "alice", "pi-agent")
	bobAgentDir := filepath.Join(stateDir, "members", "bob", "pi-agent")
	householdAgentDir := filepath.Join(stateDir, "household-agent")
	customSecretDir := filepath.Join(root, "custom-secrets")

	for _, d := range []string{
		writableDir,
		importedDir,
		sessionsDir,
		aliceAgentDir,
		bobAgentDir,
		householdAgentDir,
		customSecretDir,
	} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	cfgPath := filepath.Join(root, "attache.json")
	writeTestFile(t, cfgPath, "{}")
	writeTestFile(t, filepath.Join(stateDir, "attache.db"), "sqlite")
	writeTestFile(t, filepath.Join(stateDir, "attache.db-wal"), "wal")
	writeTestFile(t, filepath.Join(stateDir, "attache.db-shm"), "shm")
	writeTestFile(t, filepath.Join(aliceAgentDir, "auth.json"), `{"token":"secret"}`)
	writeTestFile(t, filepath.Join(aliceAgentDir, "models.json"), `{"providers":{}}`)
	writeTestFile(t, filepath.Join(bobAgentDir, "auth.json"), `{"token":"bob-secret"}`)
	writeTestFile(t, filepath.Join(householdAgentDir, "auth.json"), `{"token":"house-secret"}`)
	writeTestFile(t, filepath.Join(sessionsDir, "conv1.jsonl"), `{"type":"session"}`)
	writeTestFile(t, filepath.Join(importedDir, "archive.txt"), "family archive")
	writeTestFile(t, filepath.Join(writableDir, "notes.md"), "my notes")
	writeTestFile(t, filepath.Join(customSecretDir, "api.key"), "key")

	// Symlink traps:
	// 1. Symlink inside writable dir pointing to attache.db.
	linkToDB := filepath.Join(writableDir, "sneaky-db")
	if err := os.Symlink(filepath.Join(stateDir, "attache.db"), linkToDB); err != nil {
		t.Fatalf("symlink db: %v", err)
	}
	// 2. Symlink inside writable dir pointing to bob's auth.json.
	linkToAuth := filepath.Join(writableDir, "sneaky-auth")
	if err := os.Symlink(filepath.Join(bobAgentDir, "auth.json"), linkToAuth); err != nil {
		t.Fatalf("symlink auth: %v", err)
	}
	// 3. Directory symlink inside writable dir pointing to read-only importedDir.
	linkToRODir := filepath.Join(writableDir, "escape-dir")
	if err := os.Symlink(importedDir, linkToRODir); err != nil {
		t.Fatalf("symlink ro dir: %v", err)
	}
	// 4. Dangling symlink inside writable dir pointing to a non-existent file in read-only importedDir.
	danglingLink := filepath.Join(writableDir, "dangling-escape")
	if err := os.Symlink(filepath.Join(importedDir, "does-not-exist-yet.txt"), danglingLink); err != nil {
		t.Fatalf("symlink dangling: %v", err)
	}

	cfg := config.Default()
	cfg.StateDir = stateDir
	cfg.Members.Names = []string{"alice"}
	cfg.Members.AgentDirTemplate = filepath.Join(stateDir, "members", "{member}", "pi-agent")
	cfg.Members.HouseholdAgentDir = householdAgentDir
	cfg.Sandbox.Enabled = false // check-path must still enforce rules even when sandbox.enabled is false
	cfg.Sandbox.WritablePaths = []string{
		filepath.Join(dataDir, "{member}", "home", "documents"),
	}
	cfg.Sandbox.HiddenPaths = []string{
		customSecretDir,
	}

	policy := jail.PolicyFromConfig(cfg, cfgPath)

	cases := []struct {
		name      string
		mode      jail.Mode
		cwd       string
		target    string
		wantAllow bool
	}{
		// Allowed reads: family data, conversation session files, non-secret models.json.
		{"read writable family note", jail.ModeRead, writableDir, "notes.md", true},
		{"read read-only family archive", jail.ModeRead, dataDir, filepath.Join("alice", "imported", "archive.txt"), true},
		{"read conversation jsonl", jail.ModeRead, dataDir, filepath.Join(sessionsDir, "conv1.jsonl"), true},
		{"read member models.json", jail.ModeRead, dataDir, filepath.Join(aliceAgentDir, "models.json"), true},

		// Hidden files & directories blocked on read.
		{"read config file denied", jail.ModeRead, root, cfgPath, false},
		{"read sqlite db denied", jail.ModeRead, root, filepath.Join(stateDir, "attache.db"), false},
		{"read sqlite wal denied", jail.ModeRead, root, filepath.Join(stateDir, "attache.db-wal"), false},
		{"read sqlite shm denied", jail.ModeRead, root, filepath.Join(stateDir, "attache.db-shm"), false},
		{"read alice auth.json denied", jail.ModeRead, root, filepath.Join(aliceAgentDir, "auth.json"), false},
		{"read unenumerated bob auth.json denied", jail.ModeRead, root, filepath.Join(bobAgentDir, "auth.json"), false},
		{"read household auth.json denied", jail.ModeRead, root, filepath.Join(householdAgentDir, "auth.json"), false},
		{"read custom secret dir denied", jail.ModeRead, root, customSecretDir, false},
		{"read file in custom secret dir denied", jail.ModeRead, root, filepath.Join(customSecretDir, "api.key"), false},
		{"read /var/secrets denied", jail.ModeRead, root, "/var/secrets/attache-env", false},
		{"read /run/credentials denied", jail.ModeRead, root, "/run/credentials/attache.service/members.json", false},
		{"read /proc/self/environ denied", jail.ModeRead, root, "/proc/self/environ", false},
		{"read /proc/1/environ denied", jail.ModeRead, root, "/proc/1/environ", false},
		{"read /proc/123/task/123/environ denied", jail.ModeRead, root, "/proc/123/task/123/environ", false},
		{"read /proc/123/mem denied", jail.ModeRead, root, "/proc/123/mem", false},
		{"read /proc/self/fd/3 denied", jail.ModeRead, root, "/proc/self/fd/3", false},

		// Symlink escapes denied on read.
		{"read symlink to db denied", jail.ModeRead, writableDir, "sneaky-db", false},
		{"read symlink to bob auth.json denied", jail.ModeRead, writableDir, "sneaky-auth", false},

		// Writes: allowed inside configured writable paths (existing and new files), denied elsewhere.
		{"write existing file in writable dir allowed", jail.ModeWrite, writableDir, "notes.md", true},
		{"write new nested file in writable dir allowed", jail.ModeWrite, writableDir, filepath.Join("sub", "brand-new.md"), true},
		{"write into read-only imported dir denied", jail.ModeWrite, importedDir, "new.txt", false},
		{"write into conversation jsonl dir denied", jail.ModeWrite, sessionsDir, "conv2.jsonl", false},
		{"write into hidden auth.json denied", jail.ModeWrite, aliceAgentDir, "auth.json", false},
		{"write via parent symlink to read-only dir denied", jail.ModeWrite, writableDir, filepath.Join("escape-dir", "pwn.txt"), false},
		{"write via dangling symlink to read-only dir denied", jail.ModeWrite, writableDir, "dangling-escape", false},
		{"write via symlink to db denied", jail.ModeWrite, writableDir, "sneaky-db", false},

		// Tree traversal: allowed on family data & pi-sessions, denied on ancestors of hidden paths.
		{"tree on family data dir allowed", jail.ModeTree, dataDir, ".", true},
		{"tree on pi-sessions allowed", jail.ModeTree, sessionsDir, ".", true},
		{"tree on state dir denied (contains attache.db)", jail.ModeTree, stateDir, ".", false},
		{"tree on root dir denied (contains custom-secrets and state)", jail.ModeTree, root, ".", false},
		{"tree on custom secret dir denied", jail.ModeTree, root, customSecretDir, false},
		{"tree on /var denied (contains /var/secrets)", jail.ModeTree, root, "/var", false},
		{"tree on /proc denied", jail.ModeTree, root, "/proc", false},
		{"tree on /proc/self denied", jail.ModeTree, root, "/proc/self", false},
		{"tree on alice pi-agent denied (contains auth.json)", jail.ModeTree, root, aliceAgentDir, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := policy.CheckPath(tc.mode, tc.cwd, tc.target)
			if tc.wantAllow && err != nil {
				t.Errorf("CheckPath(%s, %q, %q) unexpected error: %v", tc.mode, tc.cwd, tc.target, err)
			}
			if !tc.wantAllow && err == nil {
				t.Errorf("CheckPath(%s, %q, %q) allowed, want denied", tc.mode, tc.cwd, tc.target)
			}
		})
	}
}

func TestPolicyRoundTripFile(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.StateDir = filepath.Join(dir, "state")
	cfg.Sandbox.WritablePaths = []string{filepath.Join(dir, "work")}
	cfg.Sandbox.HiddenPaths = []string{filepath.Join(dir, "secret")}

	p := jail.PolicyFromConfig(cfg, filepath.Join(dir, "attache.json"))
	policyFile := filepath.Join(dir, "jail-policy.json")
	if err := jail.WritePolicyFile(policyFile, p); err != nil {
		t.Fatalf("WritePolicyFile: %v", err)
	}
	loaded, err := jail.LoadPolicyFile(policyFile)
	if err != nil {
		t.Fatalf("LoadPolicyFile: %v", err)
	}
	if err := loaded.CheckPath(jail.ModeRead, dir, filepath.Join(dir, "attache.json")); err == nil {
		t.Error("expected loaded policy to hide config file")
	}
	if err := loaded.CheckPath(jail.ModeWrite, dir, filepath.Join(dir, "work", "file.txt")); err != nil {
		t.Errorf("expected loaded policy to allow writable path, got: %v", err)
	}
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestFilterEnvStripsSecretsAndProxyVars(t *testing.T) {
	input := []string{
		"PATH=/usr/bin:/bin",
		"HOME=/home/tester",
		"LANG=en_US.UTF-8",
		"LC_ALL=C.UTF-8",
		"LC_TIME=en_US.UTF-8",
		"TZ=UTC",
		"TMPDIR=/tmp",
		"ATTACHE_MEMBER=alice",
		"HTTPS_PROXY=http://attache:tok@127.0.0.1:8119",
		"https_proxy=http://attache:tok@127.0.0.1:8119",
		"NODE_USE_ENV_PROXY=1",
		"NODE_EXTRA_CA_CERTS=/run/oblivigate/ca.pem",
		"SSL_CERT_FILE=/run/oblivigate/ca-bundle.pem",
		"NO_PROXY=localhost,127.0.0.1,::1",
		"no_proxy=localhost,127.0.0.1,::1",
		// Forbidden secrets and internal callback credentials:
		"ATTACHE_AGENT_TOKEN=ephemeral-secret",
		"ATTACHE_INTERNAL_URL=http://127.0.0.1:8085",
		"CREDENTIALS_DIRECTORY=/run/credentials/attache.service",
		"ATTACHE_OIDC_CLIENT_SECRET=oidc-secret",
		"ATTACHE_HA_VOICE_TOKEN=ha-voice-secret",
		"CAMOFOX_ACCESS_KEY=camofox-access",
		"CAMOFOX_API_KEY=camofox-api",
		"CAMOFOX_ADMIN_KEY=camofox-admin",
		"ATTACHE_CONFIG=/etc/attache.json",
		"ATTACHE_JAIL_POLICY=/var/lib/attache/runtime/jail-policy.json",
		"ATTACHE_BIN=/usr/bin/attache",
		"AWS_SECRET_ACCESS_KEY=should-not-leak",
	}

	got := jail.FilterEnv(input)
	gotMap := make(map[string]string, len(got))
	for _, entry := range got {
		k, v, ok := strings.Cut(entry, "=")
		if ok {
			gotMap[k] = v
		}
	}

	wantPresent := []string{
		"PATH", "HOME", "LANG", "LC_ALL", "LC_TIME", "TZ", "TMPDIR",
		"ATTACHE_MEMBER", "SSL_CERT_FILE",
	}
	for _, k := range wantPresent {
		if _, ok := gotMap[k]; !ok {
			t.Errorf("expected %s to be preserved in filtered env", k)
		}
	}

	wantStripped := []string{
		"HTTPS_PROXY", "https_proxy", "NODE_USE_ENV_PROXY",
		"NODE_EXTRA_CA_CERTS", "NO_PROXY", "no_proxy",
		"ATTACHE_AGENT_TOKEN",
		"ATTACHE_INTERNAL_URL",
		"CREDENTIALS_DIRECTORY",
		"ATTACHE_OIDC_CLIENT_SECRET",
		"ATTACHE_HA_VOICE_TOKEN",
		"CAMOFOX_ACCESS_KEY",
		"CAMOFOX_API_KEY",
		"CAMOFOX_ADMIN_KEY",
		"ATTACHE_CONFIG",
		"ATTACHE_JAIL_POLICY",
		"ATTACHE_BIN",
		"AWS_SECRET_ACCESS_KEY",
	}
	for _, k := range wantStripped {
		if v, ok := gotMap[k]; ok {
			t.Errorf("expected %s to be stripped, got %q", k, v)
		}
	}
}

func TestRunShellDisabledSandboxStillFiltersEnvAndRejectsHiddenCwd(t *testing.T) {
	dir := t.TempDir()
	secretDir := filepath.Join(dir, "secrets")
	if err := os.MkdirAll(secretDir, 0o750); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.StateDir = filepath.Join(dir, "state")
	cfg.Sandbox.Enabled = false
	cfg.Sandbox.HiddenPaths = []string{secretDir}
	policy := jail.PolicyFromConfig(cfg, "")

	var stdout, stderr bytes.Buffer
	code, err := policy.RunShell(context.Background(), jail.ShellRequest{
		Cwd:     dir,
		Command: `printf "member=%s proxy=%s token=%s internal=%s cred=%s\n" "$ATTACHE_MEMBER" "$HTTPS_PROXY" "$ATTACHE_AGENT_TOKEN" "$ATTACHE_INTERNAL_URL" "$CREDENTIALS_DIRECTORY"`,
		Stdout:  &stdout,
		Stderr:  &stderr,
		Environ: []string{
			"PATH=" + os.Getenv("PATH"),
			"ATTACHE_MEMBER=alice",
			"HTTPS_PROXY=http://attache:tok@127.0.0.1:8119",
			"ATTACHE_AGENT_TOKEN=must-strip",
			"ATTACHE_INTERNAL_URL=http://127.0.0.1:8085",
			"CREDENTIALS_DIRECTORY=/run/credentials/x",
		},
	})
	if err != nil {
		t.Fatalf("RunShell error = %v (stderr=%s)", err, stderr.String())
	}
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr=%s)", code, stderr.String())
	}
	want := "member=alice proxy= token= internal= cred=\n"
	if stdout.String() != want {
		t.Fatalf("stdout = %q, want %q", stdout.String(), want)
	}

	// Hidden cwd must still be rejected.
	_, err = policy.RunShell(context.Background(), jail.ShellRequest{
		Cwd:     secretDir,
		Command: "pwd",
		Stdout:  &stdout,
		Stderr:  &stderr,
	})
	if err == nil {
		t.Fatal("expected error when cwd is a hidden directory")
	}
}

func TestRunShellWithBwrapEnforcesContainmentAndKillsBackgroundJobs(t *testing.T) {
	bwrapBin, err := exec.LookPath("bwrap")
	if err != nil {
		t.Skip("bwrap not available on PATH")
	}
	probe := exec.Command(bwrapBin, "--ro-bind", "/", "/", "--unshare-user", "--unshare-pid", "--proc", "/proc", "--", "true")
	if out, err := probe.CombinedOutput(); err != nil {
		t.Skipf("bwrap user namespaces unavailable in this environment: %v (%s)", err, strings.TrimSpace(string(out)))
	}

	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	dataDir := filepath.Join(root, "family")
	writableDir := filepath.Join(dataDir, "alice", "home", "documents")
	roDir := filepath.Join(dataDir, "alice", "imported")
	sessionsDir := filepath.Join(stateDir, "pi-sessions")
	aliceAgentDir := filepath.Join(stateDir, "members", "alice", "pi-agent")
	secretDir := filepath.Join(root, "secret-dir")

	for _, d := range []string{writableDir, roDir, sessionsDir, aliceAgentDir, secretDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}

	cfgPath := filepath.Join(root, "attache.json")
	writeTestFile(t, cfgPath, `{"secret":"config"}`)
	writeTestFile(t, filepath.Join(stateDir, "attache.db"), "SECRET_DB_CONTENT")
	writeTestFile(t, filepath.Join(aliceAgentDir, "auth.json"), "SECRET_AUTH_CONTENT")
	writeTestFile(t, filepath.Join(secretDir, "private.key"), "SECRET_DIR_CONTENT")
	writeTestFile(t, filepath.Join(sessionsDir, "conv.jsonl"), "VISIBLE_SESSION")
	writeTestFile(t, filepath.Join(roDir, "archive.txt"), "VISIBLE_ARCHIVE")

	cfg := config.Default()
	cfg.StateDir = stateDir
	cfg.Members.Names = []string{"alice"}
	cfg.Members.AgentDirTemplate = filepath.Join(stateDir, "members", "{member}", "pi-agent")
	cfg.Sandbox.Enabled = true
	cfg.Sandbox.WritablePaths = []string{filepath.Join(dataDir, "{member}", "home", "documents")}
	cfg.Sandbox.HiddenPaths = []string{secretDir}

	policy := jail.PolicyFromConfig(cfg, cfgPath)

	marker := "attache_bg_test_" + filepath.Base(root)
	script := `
set -u
# 1. Writable path succeeds
echo "written-ok" > "` + filepath.Join(writableDir, "out.txt") + `"
echo "WRITE_OK=$(cat "` + filepath.Join(writableDir, "out.txt") + `")"

# 2. Read-only path fails
if touch "` + filepath.Join(roDir, "nope.txt") + `" 2>/dev/null; then
  echo "RO_FAIL=BAD"
else
  echo "RO_FAIL=BLOCKED"
fi

# 3. Family archive and conversation jsonl remain readable
echo "ARCHIVE=$(cat "` + filepath.Join(roDir, "archive.txt") + `")"
echo "SESSION=$(cat "` + filepath.Join(sessionsDir, "conv.jsonl") + `")"

# 4. Hidden files are unreadable / contain zero secret bytes
for f in "` + filepath.Join(stateDir, "attache.db") + `" "` + filepath.Join(aliceAgentDir, "auth.json") + `" "` + cfgPath + `"; do
  if content=$(cat "$f" 2>/dev/null) && [ -n "$content" ]; then
    echo "HIDDEN_LEAK=$f"
  else
    echo "HIDDEN_OK=$(basename "$f")"
  fi
done

# 5. Hidden dir is empty 0700 tmpfs
echo "SECRET_DIR_COUNT=$(ls -A "` + secretDir + `" | wc -l)"
echo "SECRET_DIR_MODE=$(stat -c '%a' "` + secretDir + `")"

# 6. Env filtering
echo "ENV_MEMBER=${ATTACHE_MEMBER:-}"
echo "ENV_PROXY=${HTTPS_PROXY:-}"
echo "ENV_TOKEN=${ATTACHE_AGENT_TOKEN:-}"
echo "ENV_CAMOFOX=${CAMOFOX_ACCESS_KEY:-}"

# 7. Background process must die when jail-shell exits
(exec -a "` + marker + `" sleep 30 >/dev/null 2>&1 &)
`

	var stdout, stderr bytes.Buffer
	code, err := policy.RunShell(context.Background(), jail.ShellRequest{
		Cwd:     writableDir,
		Command: script,
		Stdout:  &stdout,
		Stderr:  &stderr,
		Environ: []string{
			"PATH=" + os.Getenv("PATH"),
			"ATTACHE_MEMBER=alice",
			"HTTPS_PROXY=http://attache:tok@127.0.0.1:8119",
			"NODE_USE_ENV_PROXY=1",
			"ATTACHE_AGENT_TOKEN=top-secret-agent-token",
			"ATTACHE_INTERNAL_URL=http://127.0.0.1:8085",
			"CAMOFOX_ACCESS_KEY=top-secret-camofox",
		},
	})
	if err != nil {
		t.Fatalf("RunShell error = %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
	}
	if code != 0 {
		t.Fatalf("RunShell exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, stdout.String(), stderr.String())
	}

	out := stdout.String()
	for _, want := range []string{
		"WRITE_OK=written-ok",
		"RO_FAIL=BLOCKED",
		"ARCHIVE=VISIBLE_ARCHIVE",
		"SESSION=VISIBLE_SESSION",
		"HIDDEN_OK=attache.db",
		"HIDDEN_OK=auth.json",
		"HIDDEN_OK=attache.json",
		"SECRET_DIR_COUNT=0",
		"SECRET_DIR_MODE=700",
		"ENV_MEMBER=alice",
		"ENV_PROXY=\n",
		"ENV_TOKEN=\n",
		"ENV_CAMOFOX=\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in stdout:\n%s", want, out)
		}
	}
	if strings.Contains(out, "HIDDEN_LEAK") {
		t.Errorf("hidden file leaked:\n%s", out)
	}

	// Confirm the detached sleep job terminated with the PID namespace.
	time.Sleep(150 * time.Millisecond)
	if pgrepOut, err := exec.Command("pgrep", "-f", marker).CombinedOutput(); err == nil && len(bytes.TrimSpace(pgrepOut)) > 0 {
		t.Errorf("background job %q survived jail-shell exit: %s", marker, string(pgrepOut))
	}
}

func TestRunShellAppliesConfiguredEnvFromPolicyFile(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.StateDir = filepath.Join(dir, "state")
	cfg.Sandbox.Enabled = false
	cfg.Sandbox.Env = map[string]string{"TMPDIR": "/scratch/tmp", "PIP_NO_INDEX": "1"}

	policyFile := filepath.Join(dir, "jail-policy.json")
	if err := jail.WritePolicyFile(policyFile, jail.PolicyFromConfig(cfg, "")); err != nil {
		t.Fatal(err)
	}
	policy, err := jail.LoadPolicyFile(policyFile)
	if err != nil {
		t.Fatal(err)
	}

	var stdout bytes.Buffer
	code, err := policy.RunShell(context.Background(), jail.ShellRequest{
		Cwd:     dir,
		Command: `echo "$TMPDIR $PIP_NO_INDEX"`,
		Stdout:  &stdout,
		Environ: []string{"PATH=" + os.Getenv("PATH"), "TMPDIR=/tmp"},
	})
	if err != nil || code != 0 {
		t.Fatalf("RunShell = %d, %v", code, err)
	}
	if got, want := stdout.String(), "/scratch/tmp 1\n"; got != want {
		t.Fatalf("stdout = %q, want %q", got, want)
	}
}

func TestRunShellUsesOnlyTheScriptProxyToken(t *testing.T) {
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "scripts-token")
	writeTestFile(t, tokenFile, "script-token\n")

	cfg := config.Default()
	cfg.StateDir = filepath.Join(dir, "state")
	cfg.Sandbox.Enabled = false
	cfg.Sandbox.ProxyTokenFile = tokenFile
	cfg.Pi.ProxyURL = "http://127.0.0.1:8119"
	cfg.Pi.NoProxy = "localhost"
	policy := jail.PolicyFromConfig(cfg, "")

	if err := policy.CheckPath(jail.ModeRead, dir, tokenFile); err == nil {
		t.Error("the script proxy token file is readable by file tools")
	}

	run := func() (string, string) {
		var stdout, stderr bytes.Buffer
		code, err := policy.RunShell(context.Background(), jail.ShellRequest{
			Cwd:     dir,
			Command: `echo "$HTTPS_PROXY $https_proxy $NO_PROXY"`,
			Stdout:  &stdout,
			Stderr:  &stderr,
			Environ: []string{"PATH=" + os.Getenv("PATH"), "HTTPS_PROXY=http://attache:agent-token@127.0.0.1:8119"},
		})
		if err != nil || code != 0 {
			t.Fatalf("RunShell = %d, %v", code, err)
		}
		return stdout.String(), stderr.String()
	}

	const proxy = "http://attache:script-token@127.0.0.1:8119"
	if got, _ := run(); got != proxy+" "+proxy+" localhost\n" {
		t.Errorf("proxy variables = %q", got)
	}

	if err := os.Remove(tokenFile); err != nil {
		t.Fatal(err)
	}
	out, stderr := run()
	if strings.Contains(out, "token") {
		t.Errorf("a token was passed without the script token file: %q", out)
	}
	if !strings.Contains(stderr, "without the credential proxy") {
		t.Errorf("stderr = %q", stderr)
	}
}

func TestRunShellStopsCommandAtTimeout(t *testing.T) {
	bwrapErr := exec.Command("bwrap", "--ro-bind", "/", "/", "--unshare-user", "--unshare-pid", "--proc", "/proc", "--", "true").Run()
	for _, sandboxed := range []bool{false, true} {
		t.Run(fmt.Sprintf("sandboxed=%t", sandboxed), func(t *testing.T) {
			if sandboxed && bwrapErr != nil {
				t.Skipf("bwrap unavailable: %v", bwrapErr)
			}
			dir := t.TempDir()
			cfg := config.Default()
			cfg.StateDir = filepath.Join(dir, "state")
			cfg.Sandbox.Enabled = sandboxed
			cfg.Sandbox.CommandTimeout = config.Duration{Duration: 300 * time.Millisecond}
			policy := jail.PolicyFromConfig(cfg, "")

			var stdout, stderr bytes.Buffer
			start := time.Now()
			code, err := policy.RunShell(context.Background(), jail.ShellRequest{
				Cwd:     dir,
				Command: "echo started; exec sleep 30",
				Stdout:  &stdout,
				Stderr:  &stderr,
			})
			if err != nil {
				t.Fatalf("RunShell error = %v", err)
			}
			if code != 124 {
				t.Errorf("exit code = %d, want 124", code)
			}
			if elapsed := time.Since(start); elapsed > 10*time.Second {
				t.Errorf("command ran for %s after a 300ms limit", elapsed)
			}
			if !strings.Contains(stdout.String(), "started") || !strings.Contains(stderr.String(), "300ms limit") {
				t.Errorf("stdout = %q, stderr = %q", stdout.String(), stderr.String())
			}
		})
	}
}

func TestPolicyExpandsMembersFromCredentialsDirectoryRoster(t *testing.T) {
	root := t.TempDir()
	credDir := filepath.Join(root, "creds")
	stateDir := filepath.Join(root, "state")
	dataDir := filepath.Join(root, "family-data")

	for _, d := range []string{
		credDir,
		filepath.Join(dataDir, "alice", "home", "documents"),
		filepath.Join(dataDir, "bob", "home", "documents"),
		filepath.Join(dataDir, "alice", "private"),
		filepath.Join(dataDir, "bob", "private"),
		filepath.Join(stateDir, "members", "alice", "pi-agent"),
		filepath.Join(stateDir, "members", "bob", "pi-agent"),
	} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	rosterPath := filepath.Join(credDir, "members.json")
	writeTestFile(t, rosterPath, `{
		"members": [
			{"name": "alice", "oidc_username": "alice@example.test"},
			{"name": "bob", "oidc_username": "bob@example.test"}
		]
	}`)
	writeTestFile(t, filepath.Join(stateDir, "members", "alice", "pi-agent", "auth.json"), `{"k":"a"}`)
	writeTestFile(t, filepath.Join(stateDir, "members", "bob", "pi-agent", "auth.json"), `{"k":"b"}`)
	writeTestFile(t, filepath.Join(dataDir, "alice", "private", "secret.txt"), "alice-secret")
	writeTestFile(t, filepath.Join(dataDir, "bob", "private", "secret.txt"), "bob-secret")

	t.Setenv("CREDENTIALS_DIRECTORY", credDir)

	cfg := config.Default()
	cfg.StateDir = stateDir
	// Intentionally leave cfg.Members.Names and cfg.Members.File empty so Member names
	// come exclusively from $CREDENTIALS_DIRECTORY/members.json.
	cfg.Members.Names = nil
	cfg.Members.File = ""
	cfg.Members.AgentDirTemplate = filepath.Join(stateDir, "members", "{member}", "pi-agent")
	cfg.Sandbox.WritablePaths = []string{
		filepath.Join(dataDir, "{member}", "home", "documents"),
	}
	cfg.Sandbox.HiddenPaths = []string{
		filepath.Join(dataDir, "{member}", "private"),
	}

	policy := jail.PolicyFromConfig(cfg, "")

	for _, member := range []string{"alice", "bob"} {
		docFile := filepath.Join(dataDir, member, "home", "documents", "note.md")
		if err := policy.CheckPath(jail.ModeWrite, root, docFile); err != nil {
			t.Errorf("expected writable path for %s (%s) to allow write, got: %v", member, docFile, err)
		}
		privFile := filepath.Join(dataDir, member, "private", "secret.txt")
		if err := policy.CheckPath(jail.ModeRead, root, privFile); err == nil {
			t.Errorf("expected hidden path for %s (%s) to deny read", member, privFile)
		}
		authFile := filepath.Join(stateDir, "members", member, "pi-agent", "auth.json")
		if err := policy.CheckPath(jail.ModeRead, root, authFile); err == nil {
			t.Errorf("expected auth.json for %s (%s) to deny read", member, authFile)
		}
	}

	if err := policy.CheckPath(jail.ModeRead, root, rosterPath); err == nil {
		t.Errorf("expected resolved members file %s to deny read", rosterPath)
	}
	var foundRosterInHiddenFiles bool
	for _, hf := range policy.HiddenFiles {
		if hf == rosterPath {
			foundRosterInHiddenFiles = true
			break
		}
	}
	if !foundRosterInHiddenFiles {
		t.Errorf("expected %s in policy.HiddenFiles, got %v", rosterPath, policy.HiddenFiles)
	}
}
