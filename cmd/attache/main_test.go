package main

import (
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
