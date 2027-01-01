package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bowmanjd/attache/internal/agent"
	"github.com/bowmanjd/attache/internal/agent/fakepi"
	"github.com/bowmanjd/attache/internal/auth"
	"github.com/bowmanjd/attache/internal/chat"
	"github.com/bowmanjd/attache/internal/config"
	"github.com/bowmanjd/attache/internal/events"
	"github.com/bowmanjd/attache/internal/httpapi"
	"github.com/bowmanjd/attache/internal/store"
)

func TestMain(m *testing.M) {
	fakepi.MaybeRun()
	// Lets a sandboxed command run this test binary as if it were attache.
	if os.Getenv("ATTACHE_TEST_CLI") != "" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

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

func TestTokenCLICreateBridgeListAndRevokeAgainstLiveServer(t *testing.T) {
	dir := t.TempDir()
	stateDir := filepath.Join(dir, "state")
	cfgPath := filepath.Join(dir, "attache.json")
	cfgJSON := `{"listen":"127.0.0.1:8085","state_dir":"` + stateDir + `"}`
	if err := os.WriteFile(cfgPath, []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Create bridge token via CLI.
	var createOut, createErr bytes.Buffer
	err := runWithIO([]string{
		"token", "create-bridge",
		"--config", cfgPath,
		"--platform", "discord",
		"--name", "discord-primary",
		"--json",
	}, strings.NewReader(""), &createOut, &createErr)
	if err != nil {
		t.Fatalf("token create-bridge failed: %v (stderr: %s)", err, createErr.String())
	}

	var created struct {
		Token  store.APIToken `json:"token"`
		Secret string         `json:"secret"`
	}
	if err := json.Unmarshal(createOut.Bytes(), &created); err != nil {
		t.Fatalf("parse create-bridge JSON: %v (raw: %s)", err, createOut.String())
	}
	if created.Token.ID == "" || created.Secret == "" || !strings.HasPrefix(created.Secret, "att_b_") {
		t.Fatalf("unexpected create-bridge output: %+v", created)
	}

	// 2. List tokens via CLI -> shows bridge token, never prints secret.
	var listOut, listErr bytes.Buffer
	err = runWithIO([]string{
		"token", "list",
		"--config", cfgPath,
		"--kind", "bridge",
	}, strings.NewReader(""), &listOut, &listErr)
	if err != nil {
		t.Fatalf("token list failed: %v", err)
	}
	if !strings.Contains(listOut.String(), created.Token.ID) || !strings.Contains(listOut.String(), "discord") {
		t.Fatalf("token list output missing bridge token: %s", listOut.String())
	}
	if strings.Contains(listOut.String(), created.Secret) {
		t.Fatalf("token list leaked plaintext secret: %s", listOut.String())
	}

	// 3. Start test server against the same SQLite DB and confirm bridge token authenticates.
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	hub := events.NewHub(64)
	chatSvc := chat.NewService(cfg, st, nil, hub)
	authSvc, err := auth.New(context.Background(), auth.Options{Config: cfg, Store: st})
	if err != nil {
		t.Fatal(err)
	}
	api := httpapi.New(httpapi.Options{Auth: authSvc, Chat: chatSvc, Hub: hub})
	mux := http.NewServeMux()
	api.Register(mux)
	srv := httptest.NewServer(api.Wrap(mux))
	defer srv.Close()

	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/v1/me", nil)
	req.Header.Set("Authorization", "Bearer "+created.Secret)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var me map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&me)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || me["kind"] != "bridge" || me["platform"] != "discord" {
		t.Fatalf("GET /api/v1/me with CLI bridge token = %d %+v", resp.StatusCode, me)
	}

	// 4. Revoke bridge token via CLI and confirm immediate 401.
	var revOut, revErr bytes.Buffer
	err = runWithIO([]string{
		"token", "revoke",
		"--config", cfgPath,
		created.Token.ID,
	}, strings.NewReader(""), &revOut, &revErr)
	if err != nil {
		t.Fatalf("token revoke failed: %v", err)
	}

	req2, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/v1/me", nil)
	req2.Header.Set("Authorization", "Bearer "+created.Secret)
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusUnauthorized {
		t.Fatalf("revoked bridge token status = %d, want 401", resp2.StatusCode)
	}
}

func TestAPIClientCLISubcommands(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.StateDir = dir
	cfg.Models.DefaultShared = "medium"
	cfg.Models.Catalog = []config.ModelCatalogEntry{
		{Alias: "medium", DisplayName: "Medium", Provider: "local", ModelID: "medium", Kind: "shared"},
		{Alias: "smart-glimmer", DisplayName: "Glimmer", Provider: "local", ModelID: "smart-glimmer", Kind: "shared"},
		{Alias: "fast", DisplayName: "Fast", Provider: "local", ModelID: "fast", Kind: "conversation"},
	}

	roster, err := config.NewStaticMemberRoster([]string{"alice"})
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	hub := events.NewHub(128)
	chatSvc := chat.NewService(cfg, st, nil, hub)
	chatSvc.SetRoster(roster)

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	mgr := agent.NewManager(agent.ManagerConfig{
		Binary:        exe,
		SessionsDir:   cfg.SessionsDir(),
		IdleTimeout:   5 * time.Minute,
		ShutdownGrace: 2 * time.Second,
		ExtraEnv:      []string{fakepi.EnvHelperMode + "=1"},
		OnEvent:       chatSvc.HandleAgentEvent,
	})
	defer mgr.Shutdown(context.Background())
	chatSvc.SetAgentManager(mgr)

	authSvc, err := auth.New(context.Background(), auth.Options{
		Config: cfg,
		Store:  st,
		Roster: roster,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, aliceSecret, err := authSvc.CreateMemberToken(context.Background(), "alice", "cli-test")
	if err != nil {
		t.Fatal(err)
	}

	api := httpapi.New(httpapi.Options{Auth: authSvc, Chat: chatSvc, Hub: hub})
	mux := http.NewServeMux()
	api.Register(mux)
	srv := httptest.NewServer(api.Wrap(mux))
	defer srv.Close()

	// Missing credentials error cleanly.
	t.Setenv("ATTACHE_URL", "")
	t.Setenv("ATTACHE_TOKEN", "")
	var out, errBuf bytes.Buffer
	if err := runWithIO([]string{"status"}, strings.NewReader(""), &out, &errBuf); err == nil {
		t.Fatal("expected error when ATTACHE_URL / ATTACHE_TOKEN unset")
	}

	t.Setenv("ATTACHE_URL", srv.URL)
	t.Setenv("ATTACHE_TOKEN", aliceSecret)

	// 1. attache status
	out.Reset()
	errBuf.Reset()
	if err := runWithIO([]string{"status"}, strings.NewReader(""), &out, &errBuf); err != nil {
		t.Fatalf("attache status: %v", err)
	}
	if !strings.Contains(out.String(), "alice") || !strings.Contains(out.String(), "medium") {
		t.Fatalf("unexpected attache status output: %s", out.String())
	}

	// 2. attache ask (new conversation, streaming reply)
	out.Reset()
	errBuf.Reset()
	if err := runWithIO([]string{"ask", "--json", "Hello", "from", "CLI"}, strings.NewReader(""), &out, &errBuf); err != nil {
		t.Fatalf("attache ask: %v (stderr: %s)", err, errBuf.String())
	}
	var askRes struct {
		ConversationID string        `json:"conversation_id"`
		Message        store.Message `json:"message"`
	}
	if err := json.Unmarshal(out.Bytes(), &askRes); err != nil {
		t.Fatalf("parse ask --json: %v (raw: %s)", err, out.String())
	}
	if askRes.ConversationID == "" || askRes.Message.BodyMarkdown != "Echo: Hello from CLI" {
		t.Fatalf("unexpected ask result: %+v", askRes)
	}

	// Follow-up in same conversation with streaming stdout.
	out.Reset()
	errBuf.Reset()
	if err := runWithIO([]string{"ask", "-c", askRes.ConversationID, "Second turn"}, strings.NewReader(""), &out, &errBuf); err != nil {
		t.Fatalf("attache ask follow-up: %v", err)
	}
	if !strings.Contains(out.String(), "Echo: Second turn") {
		t.Fatalf("unexpected follow-up stdout: %q", out.String())
	}

	// 3. attache conversations
	out.Reset()
	errBuf.Reset()
	if err := runWithIO([]string{"conversations", "--q", "CLI"}, strings.NewReader(""), &out, &errBuf); err != nil {
		t.Fatalf("attache conversations: %v", err)
	}
	if !strings.Contains(out.String(), askRes.ConversationID) {
		t.Fatalf("attache conversations missing %s: %s", askRes.ConversationID, out.String())
	}

	// 4. attache model (list, set conversation model/thinking, set shared model)
	out.Reset()
	errBuf.Reset()
	if err := runWithIO([]string{"model"}, strings.NewReader(""), &out, &errBuf); err != nil {
		t.Fatalf("attache model: %v", err)
	}
	if !strings.Contains(out.String(), "medium") || !strings.Contains(out.String(), "fast") {
		t.Fatalf("unexpected attache model output: %s", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if err := runWithIO([]string{"model", "-c", askRes.ConversationID, "--thinking", "high", "fast"}, strings.NewReader(""), &out, &errBuf); err != nil {
		t.Fatalf("attache model -c: %v", err)
	}
	if !strings.Contains(out.String(), "fast") || !strings.Contains(out.String(), "high") {
		t.Fatalf("unexpected attache model -c output: %s", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if err := runWithIO([]string{"model", "smart-glimmer"}, strings.NewReader(""), &out, &errBuf); err != nil {
		t.Fatalf("attache model shared switch: %v", err)
	}
	if !strings.Contains(out.String(), "smart-glimmer") {
		t.Fatalf("unexpected shared model switch output: %s", out.String())
	}
}
