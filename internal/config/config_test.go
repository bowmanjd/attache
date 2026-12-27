package config_test

import (
	"os"
	"path/filepath"
	"strings"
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

func TestLoadRejectsUnknownThinkingLevel(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "attache.json")
	raw := `{"models": {"catalog": [{"alias": "big", "thinking_map": {"deep": "high"}}]}}`
	if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := config.Load(cfgPath)
	if err == nil || !strings.Contains(err.Error(), `"deep"`) || !strings.Contains(err.Error(), `"big"`) {
		t.Fatalf("Load() error = %v, want it to name the model and the unknown level", err)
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

func TestLoadMemberRosterFromFileAndCredentialsDirectory(t *testing.T) {
	dir := t.TempDir()
	rosterJSON := `{
		"members": [
			{
				"name": "alice",
				"oidc_username": "AliceUser",
				"display_name": "Alice",
				"browser_profile": {"instance": 1, "user_id": "alice-browser"}
			},
			{
				"name": "bob",
				"oidc_username": "bob-oidc"
			}
		],
		"household": {
			"browser_profile": {"instance": 5, "user_id": "household-browser"}
		}
	}`

	// 1. Explicit members.file path.
	rosterPath := filepath.Join(dir, "custom-members.json")
	if err := os.WriteFile(rosterPath, []byte(rosterJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Members.File = rosterPath

	roster, err := cfg.LoadMemberRoster()
	if err != nil {
		t.Fatalf("LoadMemberRoster(explicit): %v", err)
	}
	entry, ok := roster.LookupOIDCUsername("aliceuser")
	if !ok || entry.Name != "alice" || entry.DisplayName != "Alice" {
		t.Fatalf("LookupOIDCUsername(aliceuser) = %+v, %v", entry, ok)
	}
	if _, ok := roster.LookupOIDCUsername("unknown"); ok {
		t.Fatalf("expected unknown OIDC username to fail lookup")
	}
	if _, ok := roster.LookupOIDCUsername("household"); ok {
		t.Fatalf("household must never resolve as an OIDC login")
	}
	if roster.Household == nil || roster.Household.BrowserProfile == nil || roster.Household.BrowserProfile.UserID != "household-browser" {
		t.Fatalf("unexpected household profile: %+v", roster.Household)
	}

	// 2. Fallback to $CREDENTIALS_DIRECTORY/members.json.
	credDir := filepath.Join(dir, "creds")
	if err := os.MkdirAll(credDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(credDir, "members.json"), []byte(rosterJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CREDENTIALS_DIRECTORY", credDir)

	cfgCred := config.Default()
	rosterCred, err := cfgCred.LoadMemberRoster()
	if err != nil {
		t.Fatalf("LoadMemberRoster(CREDENTIALS_DIRECTORY): %v", err)
	}
	if !rosterCred.HasMember("bob") {
		t.Fatalf("expected bob from CREDENTIALS_DIRECTORY/members.json")
	}
}

func TestLoadMemberRosterRejectsHouseholdLoginAndDuplicates(t *testing.T) {
	dir := t.TempDir()

	cases := []struct {
		name string
		raw  string
	}{
		{
			name: "household in members list",
			raw:  `{"members":[{"name":"household","oidc_username":"house"}]}`,
		},
		{
			name: "duplicate member name",
			raw:  `{"members":[{"name":"alice","oidc_username":"a1"},{"name":"Alice","oidc_username":"a2"}]}`,
		},
		{
			name: "duplicate oidc username",
			raw:  `{"members":[{"name":"alice","oidc_username":"same"},{"name":"bob","oidc_username":"SAME"}]}`,
		},
		{
			name: "missing oidc username",
			raw:  `{"members":[{"name":"alice"}]}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(dir, strings.ReplaceAll(tc.name, " ", "_")+".json")
			if err := os.WriteFile(p, []byte(tc.raw), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg := config.Default()
			cfg.Members.File = p
			if _, err := cfg.LoadMemberRoster(); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}
}

func TestResolveBrowserProfilesFromRosterAndExplicitConfig(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CAMOFOX_ACCESS_KEY", "super-secret-camofox-key")

	rosterJSON := `{
		"members": [
			{
				"name": "alice",
				"oidc_username": "alice-oidc",
				"display_name": "Alice",
				"camofox_instance": 1,
				"camofox_user_id": "profile-alice"
			},
			{
				"name": "bob",
				"oidc_username": "bob-oidc",
				"browser_profile": {"instance": 2, "user_id": "profile-bob"}
			}
		],
		"household": {
			"camofox_instance": 5,
			"camofox_user_id": "profile-household"
		}
	}`
	rosterPath := filepath.Join(dir, "members.json")
	if err := os.WriteFile(rosterPath, []byte(rosterJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	cfgPath := filepath.Join(dir, "attache.json")
	cfgJSON := `{
		"state_dir": "` + filepath.Join(dir, "state") + `",
		"members": {"file": "` + rosterPath + `"},
		"browser": {
			"base_port": 9401,
			"vnc_socket_template": "/run/camofox-{instance}/vnc.sock",
			"profiles": {
				"bob": {
					"rest_url": "http://127.0.0.1:9999",
					"vnc_tcp_addr": "127.0.0.1:5902",
					"vnc_password": "secret"
				}
			}
		}
	}`
	if err := os.WriteFile(cfgPath, []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Browser.DriveDisconnectExpiry.Duration != 5*time.Minute {
		t.Errorf("DriveDisconnectExpiry = %v, want 5m", cfg.Browser.DriveDisconnectExpiry.Duration)
	}
	if cfg.Browser.KeepAliveInterval.Duration != 60*time.Second {
		t.Errorf("KeepAliveInterval = %v, want 60s", cfg.Browser.KeepAliveInterval.Duration)
	}

	roster, err := cfg.LoadMemberRoster()
	if err != nil {
		t.Fatalf("LoadMemberRoster: %v", err)
	}
	if !cfg.HasBrowserProfiles(roster) {
		t.Fatalf("expected HasBrowserProfiles == true")
	}

	profiles := cfg.ResolveBrowserProfiles(roster)
	if len(profiles) != 3 {
		t.Fatalf("len(profiles) = %d (%+v), want 3", len(profiles), profiles)
	}

	alice := profiles["alice"]
	if alice.RestURL != "http://127.0.0.1:9401" || alice.VNCSocket != "/run/camofox-1/vnc.sock" || alice.UserID != "profile-alice" || alice.AccessKey != "super-secret-camofox-key" {
		t.Errorf("unexpected alice profile: %+v", alice)
	}

	bob := profiles["bob"]
	if bob.RestURL != "http://127.0.0.1:9999" || bob.VNCSocket != "/run/camofox-2/vnc.sock" || bob.VNCTCPAddr != "127.0.0.1:5902" || bob.VNCPassword != "secret" || bob.UserID != "profile-bob" || bob.AccessKey != "super-secret-camofox-key" {
		t.Errorf("unexpected bob profile: %+v", bob)
	}

	house := profiles["household"]
	if house.RestURL != "http://127.0.0.1:9405" || house.VNCSocket != "/run/camofox-5/vnc.sock" || house.UserID != "profile-household" || house.AccessKey != "super-secret-camofox-key" {
		t.Errorf("unexpected household profile: %+v", house)
	}

	// Default config without profiles or roster browser entries reports disabled.
	emptyCfg := config.Default()
	if emptyCfg.HasBrowserProfiles(nil) {
		t.Errorf("expected HasBrowserProfiles == false when no browser profiles configured")
	}
}
