package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestServeRefusesDevMemberOnNonLoopbackOrWithOIDC(t *testing.T) {
	dir := t.TempDir()

	nonLoopbackCfg := filepath.Join(dir, "nonloopback.json")
	if err := os.WriteFile(nonLoopbackCfg, []byte(`{"listen":"0.0.0.0:8085","state_dir":"`+filepath.Join(dir, "s1")+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	err := run([]string{"serve", "--config", nonLoopbackCfg, "--dev-member", "alice"})
	if err == nil || !strings.Contains(err.Error(), "loopback") {
		t.Fatalf("expected loopback error, got: %v", err)
	}

	oidcCfg := filepath.Join(dir, "oidc.json")
	if err := os.WriteFile(oidcCfg, []byte(`{"listen":"127.0.0.1:8085","state_dir":"`+filepath.Join(dir, "s2")+`","oidc":{"issuer_url":"https://auth.example.test","client_id":"attache"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	err = run([]string{"serve", "--config", oidcCfg, "--dev-member", "alice"})
	if err == nil || !strings.Contains(err.Error(), "OIDC") {
		t.Fatalf("expected OIDC error, got: %v", err)
	}
}

func TestCheckPathSubcommand(t *testing.T) {
	dir := t.TempDir()
	stateDir := filepath.Join(dir, "state")
	writableDir := filepath.Join(dir, "docs")
	roDir := filepath.Join(dir, "archive")
	aliceAgentDir := filepath.Join(stateDir, "members", "alice", "pi-agent")
	for _, d := range []string{stateDir, writableDir, roDir, aliceAgentDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(stateDir, "attache.db"), []byte("db"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(aliceAgentDir, "auth.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(roDir, "readme.txt"), []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfgPath := filepath.Join(dir, "attache.json")
	cfgJSON := `{
		"state_dir": "` + stateDir + `",
		"members": {"names": ["alice"]},
		"sandbox": {
			"enabled": false,
			"writable_paths": ["` + writableDir + `"]
		}
	}`
	if err := os.WriteFile(cfgPath, []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	// Allowed read
	if err := run([]string{"check-path", "--config", cfgPath, "--read", "--cwd", roDir, "--", "readme.txt"}); err != nil {
		t.Fatalf("allowed read failed: %v", err)
	}
	// Denied hidden db
	if err := run([]string{"check-path", "--config", cfgPath, "--read", "--cwd", dir, "--", filepath.Join(stateDir, "attache.db")}); err == nil {
		t.Fatal("expected attache.db read to be denied")
	}
	// Denied auth.json
	if err := run([]string{"check-path", "--config", cfgPath, "--read", "--cwd", dir, "--", filepath.Join(aliceAgentDir, "auth.json")}); err == nil {
		t.Fatal("expected auth.json read to be denied")
	}
	// Allowed write
	if err := run([]string{"check-path", "--config", cfgPath, "--write", "--cwd", writableDir, "--", "new.md"}); err != nil {
		t.Fatalf("allowed write failed: %v", err)
	}
	// Denied write to read-only dir
	if err := run([]string{"check-path", "--config", cfgPath, "--write", "--cwd", roDir, "--", "nope.md"}); err == nil {
		t.Fatal("expected read-only write to be denied")
	}
	// Allowed tree on archive, denied tree on stateDir
	if err := run([]string{"check-path", "--config", cfgPath, "--tree", "--cwd", roDir, "--", "."}); err != nil {
		t.Fatalf("allowed tree failed: %v", err)
	}
	if err := run([]string{"check-path", "--config", cfgPath, "--tree", "--cwd", stateDir, "--", "."}); err == nil {
		t.Fatal("expected stateDir tree to be denied")
	}
	// Invalid: multiple modes
	if err := run([]string{"check-path", "--config", cfgPath, "--read", "--write", "--cwd", dir, "--", "x"}); err == nil {
		t.Fatal("expected error when both --read and --write are passed")
	}
}

func TestJailShellSubcommandPropagatesExitCodeAndStripsEnv(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "attache.json")
	cfgJSON := `{
		"state_dir": "` + filepath.Join(dir, "state") + `",
		"sandbox": {"enabled": false}
	}`
	if err := os.WriteFile(cfgPath, []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("ATTACHE_AGENT_TOKEN", "must-not-reach-shell")
	t.Setenv("ATTACHE_MEMBER", "alice")

	outFile := filepath.Join(dir, "out.txt")
	err := run([]string{
		"jail-shell", "--config", cfgPath, "--cwd", dir, "-c",
		`printf "m=%s t=%s" "$ATTACHE_MEMBER" "${ATTACHE_AGENT_TOKEN:-}" > "` + outFile + `"`,
	})
	if err != nil {
		t.Fatalf("jail-shell failed: %v", err)
	}
	raw, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatalf("read outFile: %v", err)
	}
	if string(raw) != "m=alice t=" {
		t.Fatalf("outFile = %q, want %q", string(raw), "m=alice t=")
	}

	// Non-zero exit code is preserved via exitError.
	err = run([]string{"jail-shell", "--config", cfgPath, "--cwd", dir, "-c", "exit 7"})
	var ee *exitError
	if !errors.As(err, &ee) || ee.code != 7 {
		t.Fatalf("expected exitError(7), got %T (%v)", err, err)
	}
}
