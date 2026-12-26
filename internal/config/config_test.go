package config_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bowmanjd/attache/internal/config"
)

func TestLoadAppliesDefaultsAndExpandsMemberPaths(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "attache.json")
	raw := `{
		"state_dir": "` + filepath.Join(dir, "state") + `",
		"members": {
			"agent_dir_template": "/var/lib/attache/members/{member}/pi-agent"
		},
		"pi": {
			"binary": "/usr/bin/pi",
			"idle_timeout": "20m",
			"extra_slash_commands": ["/export", "summary"]
		}
	}`
	if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	if cfg.Listen != "127.0.0.1:8085" {
		t.Errorf("Listen = %q, want 127.0.0.1:8085", cfg.Listen)
	}
	if cfg.Pi.IdleTimeout.Duration != 20*time.Minute {
		t.Errorf("IdleTimeout = %v, want 20m", cfg.Pi.IdleTimeout.Duration)
	}
	extra := cfg.Pi.AllExtraSlashCommands()
	if len(extra) != 2 || extra[0] != "/export" || extra[1] != "summary" {
		t.Errorf("AllExtraSlashCommands() = %v, want [/export summary]", extra)
	}
	if got := config.ExpandMemberPath(cfg.Members.AgentDirTemplate, "alice"); got != "/var/lib/attache/members/alice/pi-agent" {
		t.Errorf("ExpandMemberPath = %q, want /var/lib/attache/members/alice/pi-agent", got)
	}
	if cfg.Attachments.MaxBytes != 20*1024*1024 {
		t.Errorf("Attachments.MaxBytes = %d, want %d", cfg.Attachments.MaxBytes, 20*1024*1024)
	}
	if !cfg.Sandbox.Enabled {
		t.Errorf("Sandbox.Enabled = false, want default true")
	}
}

func TestValidateDevMemberGuards(t *testing.T) {
	tests := []struct {
		name      string
		listen    string
		oidc      config.OIDCConfig
		devMember string
		wantErr   bool
	}{
		{
			name:      "loopback ipv4 without oidc succeeds",
			listen:    "127.0.0.1:8085",
			devMember: "alice",
			wantErr:   false,
		},
		{
			name:      "loopback ipv6 without oidc succeeds",
			listen:    "[::1]:8085",
			devMember: "alice",
			wantErr:   false,
		},
		{
			name:      "localhost without oidc succeeds",
			listen:    "localhost:8085",
			devMember: "alice",
			wantErr:   false,
		},
		{
			name:      "all interfaces refused",
			listen:    "0.0.0.0:8085",
			devMember: "alice",
			wantErr:   true,
		},
		{
			name:      "empty host refused",
			listen:    ":8085",
			devMember: "alice",
			wantErr:   true,
		},
		{
			name:      "lan ip refused",
			listen:    "192.168.1.10:8085",
			devMember: "alice",
			wantErr:   true,
		},
		{
			name:      "oidc issuer configured refused",
			listen:    "127.0.0.1:8085",
			oidc:      config.OIDCConfig{IssuerURL: "https://auth.example.test"},
			devMember: "alice",
			wantErr:   true,
		},
		{
			name:      "oidc client id configured refused",
			listen:    "127.0.0.1:8085",
			oidc:      config.OIDCConfig{ClientID: "attache"},
			devMember: "alice",
			wantErr:   true,
		},
		{
			name:      "household rejected as dev member",
			listen:    "127.0.0.1:8085",
			devMember: "household",
			wantErr:   true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Default()
			cfg.Listen = tc.listen
			cfg.OIDC = tc.oidc
			err := cfg.ValidateDevMember(tc.devMember)
			if (err != nil) != tc.wantErr {
				t.Errorf("ValidateDevMember(%q) err = %v, wantErr = %v", tc.devMember, err, tc.wantErr)
			}
		})
	}
}
