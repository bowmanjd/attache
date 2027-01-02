package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	DefaultListen              = "127.0.0.1:8085"
	DefaultIdleTimeout         = 15 * time.Minute
	DefaultAttachmentMaxBytes  = 20 * 1024 * 1024
	DefaultAttachmentPurgeAge  = 24 * time.Hour
	DefaultDriveExpiry         = 5 * time.Minute
	DefaultBrowserKeepAlive    = 60 * time.Second
	DefaultVoiceSwapDelay      = 3 * time.Second
	DefaultVoiceSpillTimeout   = 60 * time.Second
	DefaultVoiceBusyCooldown   = 30 * time.Second
	DefaultVoiceProgress       = 10 * time.Second
	DefaultVoiceProgressLate   = 30 * time.Second
	DefaultAttachePipelineName = "Attaché Pipeline"
	DefaultSharedModelID       = "smart"
	DefaultGroupDebounce       = 2 * time.Second
	DefaultGroupTimeout        = 2 * time.Second
	DefaultPostAttyThreshold   = 0.6
	DefaultGeneralThreshold    = 0.9
)

// Duration marshals and unmarshals Go duration strings such as "15m" in JSON.
type Duration struct {
	time.Duration
}

func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		if strings.TrimSpace(s) == "" {
			d.Duration = 0
			return nil
		}
		parsed, err := time.ParseDuration(s)
		if err != nil {
			return fmt.Errorf("invalid duration %q: %w", s, err)
		}
		d.Duration = parsed
		return nil
	}
	var ns int64
	if err := json.Unmarshal(b, &ns); err != nil {
		return fmt.Errorf("duration must be a string or integer nanoseconds: %w", err)
	}
	d.Duration = time.Duration(ns)
	return nil
}

func (d Duration) MarshalJSON() ([]byte, error) {
	return json.Marshal(d.Duration.String())
}

type Config struct {
	Listen        string              `json:"listen"`
	ExternalURL   string              `json:"external_url,omitempty"`
	StateDir      string              `json:"state_dir"`
	PromptsDir    string              `json:"prompts_dir,omitempty"`
	OIDC          OIDCConfig          `json:"oidc,omitempty"`
	Members       MembersConfig       `json:"members,omitempty"`
	Pi            PiConfig            `json:"pi,omitempty"`
	Sandbox       SandboxConfig       `json:"sandbox,omitempty"`
	Attachments   AttachmentsConfig   `json:"attachments,omitempty"`
	Transcripts   TranscriptsConfig   `json:"transcripts,omitempty"`
	Models        ModelsConfig        `json:"models,omitempty"`
	GroupDecision GroupDecisionConfig `json:"group_decision,omitempty"`
	Voice         VoiceConfig         `json:"voice,omitempty"`
	Browser       BrowserConfig       `json:"browser,omitempty"`
	HomeAssistant HomeAssistantConfig `json:"home_assistant,omitempty"`
	WebSearch     WebSearchConfig     `json:"web_search,omitempty"`
}

type OIDCConfig struct {
	IssuerURL       string   `json:"issuer_url,omitempty"`
	ClientID        string   `json:"client_id,omitempty"`
	ClientSecretEnv string   `json:"client_secret_env,omitempty"`
	RedirectURI     string   `json:"redirect_uri,omitempty"`
	Scopes          []string `json:"scopes,omitempty"`
}

func (o OIDCConfig) IsConfigured() bool {
	return strings.TrimSpace(o.IssuerURL) != "" || strings.TrimSpace(o.ClientID) != ""
}

type MembersConfig struct {
	File              string   `json:"file,omitempty"`
	AgentDirTemplate  string   `json:"agent_dir_template,omitempty"`
	HouseholdAgentDir string   `json:"household_agent_dir,omitempty"`
	Names             []string `json:"names,omitempty"`
}

type PiConfig struct {
	Binary               string   `json:"binary,omitempty"`
	ExtensionsDir        string   `json:"extensions_dir,omitempty"`
	SkillsDir            string   `json:"skills_dir,omitempty"`
	IdleTimeout          Duration `json:"idle_timeout,omitempty"`
	ExtraSlashCommands   []string `json:"extra_slash_commands,omitempty"`
	ExtraAllowedCommands []string `json:"extra_allowed_commands,omitempty"`
	Tools                string   `json:"tools,omitempty"`
	Provider             string   `json:"provider,omitempty"`
	Model                string   `json:"model,omitempty"`
	APIKey               string   `json:"api_key,omitempty"`
	BaseURL              string   `json:"base_url,omitempty"`
	ProxyURL             string   `json:"proxy_url,omitempty"`
	ProxyTokenFile       string   `json:"proxy_token_file,omitempty"`
	CAFile               string   `json:"ca_file,omitempty"`
	CABundleFile         string   `json:"ca_bundle_file,omitempty"`
	NoProxy              string   `json:"no_proxy,omitempty"`
}

type SandboxConfig struct {
	Enabled       bool     `json:"enabled"`
	WritablePaths []string `json:"writable_paths,omitempty"`
	HiddenPaths   []string `json:"hidden_paths,omitempty"`
	// Env is set for shell commands only. Commands can read it, so never put secrets here.
	Env map[string]string `json:"env,omitempty"`
	// CommandTimeout stops any shell command that runs longer. Zero means no limit.
	CommandTimeout Duration `json:"command_timeout,omitempty"`
	// ProxyTokenFile lets shell commands use pi.proxy_url with this token. Commands can read
	// the token, so give it only the access that scripts need.
	ProxyTokenFile string `json:"proxy_token_file,omitempty"`
	// WorkerTasksDir holds one working directory for each task of an isolated worker.
	// Atty reads the results there, so do not hide it.
	WorkerTasksDir string `json:"worker_tasks_dir,omitempty"`
	// WorkerHiddenPaths are hidden from isolated workers only, besides everything
	// that Atty can write.
	WorkerHiddenPaths []string `json:"worker_hidden_paths,omitempty"`
}

type AttachmentsConfig struct {
	MaxBytes int64    `json:"max_bytes,omitempty"`
	PurgeAge Duration `json:"purge_age,omitempty"`
}

type TranscriptsConfig struct {
	MemberDirTemplate string `json:"member_dir_template,omitempty"`
	HouseholdDir      string `json:"household_dir,omitempty"`
}

type ModelsConfig struct {
	SmartProxyURL string `json:"smart_proxy_url,omitempty"`
	// SharedModelID is the model name that smart-proxy points at the loaded model. Default "smart".
	SharedModelID string `json:"shared_model_id,omitempty"`
	// DefaultShared is for installations without smart-proxy, which reports its own fallback model.
	DefaultShared string                `json:"default_shared,omitempty"`
	TitleModel    string                `json:"title_model,omitempty"`
	TitleURL      string                `json:"title_url,omitempty"`
	Providers     []ModelProviderConfig `json:"providers,omitempty"`
	Catalog       []ModelCatalogEntry   `json:"catalog,omitempty"`
}

type ModelProviderConfig struct {
	ID         string            `json:"id"`
	Name       string            `json:"name,omitempty"`
	BaseURL    string            `json:"base_url,omitempty"`
	APIKey     string            `json:"api_key,omitempty"`
	API        string            `json:"api,omitempty"`
	AuthHeader bool              `json:"auth_header,omitempty"`
	Headers    map[string]string `json:"headers,omitempty"`
	Compat     map[string]any    `json:"compat,omitempty"`
}

type ModelCatalogEntry struct {
	Alias       string `json:"alias"`
	DisplayName string `json:"display_name"`
	// Label is the friendly first line in the model menu, above DisplayName.
	Label string `json:"label,omitempty"`
	// Hidden leaves the model out of the menu until a Member chooses to show it.
	Hidden bool `json:"hidden,omitempty"`
	// FormerAliases are renamed to Alias in the database at startup, and still work in commands.
	FormerAliases  []string `json:"former_aliases,omitempty"`
	Synonyms       []string `json:"synonyms,omitempty"`
	Provider       string   `json:"provider"`
	ModelID        string   `json:"model_id"`
	Preset         string   `json:"preset,omitempty"`
	Kind           string   `json:"kind"` // "shared" or "conversation"
	SupportsImages *bool    `json:"supports_images,omitempty"`
	ContextWindow  int      `json:"context_window,omitempty"`
	MaxTokens      int      `json:"max_tokens,omitempty"`
}

// SharedID returns the model name that stands for whichever Shared Model is loaded.
func (c ModelsConfig) SharedID() string {
	if id := strings.TrimSpace(c.SharedModelID); id != "" {
		return id
	}
	return DefaultSharedModelID
}

// SmartProxyPreset returns the upstream smart-proxy preset name for a Shared Model entry.
func (c ModelsConfig) SmartProxyPreset(e ModelCatalogEntry) string {
	if p := strings.TrimSpace(e.Preset); p != "" {
		return p
	}
	if m := strings.TrimSpace(e.ModelID); m != "" && m != c.SharedID() {
		return m
	}
	return strings.TrimSpace(e.Alias)
}

type GroupDecisionConfig struct {
	URL               string   `json:"url,omitempty"`
	Model             string   `json:"model,omitempty"`
	PostAttyThreshold float64  `json:"post_atty_threshold,omitempty"`
	GeneralThreshold  float64  `json:"general_threshold,omitempty"`
	Debounce          Duration `json:"debounce,omitempty"`
	Timeout           Duration `json:"timeout,omitempty"`
}

type VoiceConfig struct {
	TokenEnv            string `json:"token_env,omitempty"`
	DefaultSatelliteID  string `json:"default_satellite_id,omitempty"`
	AttachePipelineName string `json:"attache_pipeline_name,omitempty"`
	// EndListeningScript is the Home Assistant script that keeps a satellite's
	// microphone closed after the current reply. Empty means none is called.
	EndListeningScript string   `json:"end_listening_script,omitempty"`
	ProxyURL           string   `json:"proxy_url,omitempty"`
	ProxyTokenFile     string   `json:"proxy_token_file,omitempty"`
	CABundleFile       string   `json:"ca_bundle_file,omitempty"`
	ModelSwapDelay     Duration `json:"model_swap_delay,omitempty"`
	LiveSpillTimeout   Duration `json:"live_spill_timeout,omitempty"`
	BusyCooldown       Duration `json:"busy_cooldown,omitempty"`
	// ProgressInterval is the longest silence while a spoken reply is open.
	ProgressInterval Duration `json:"progress_interval,omitempty"`
	// AnnouncedProgressInterval applies once the reply has closed and Attaché has
	// promised to announce the result.
	AnnouncedProgressInterval Duration `json:"announced_progress_interval,omitempty"`
}

type BrowserConfig struct {
	AccessKeyEnv          string                          `json:"access_key_env,omitempty"`
	AccessKey             string                          `json:"access_key,omitempty"`
	DriveDisconnectExpiry Duration                        `json:"drive_disconnect_expiry,omitempty"`
	KeepAliveInterval     Duration                        `json:"keep_alive_interval,omitempty"`
	RestURLTemplate       string                          `json:"rest_url_template,omitempty"`
	BasePort              int                             `json:"base_port,omitempty"`
	VNCSocketTemplate     string                          `json:"vnc_socket_template,omitempty"`
	Profiles              map[string]BrowserProfileConfig `json:"profiles,omitempty"`
}

type BrowserProfileConfig struct {
	RestURL     string `json:"rest_url,omitempty"`
	VNCSocket   string `json:"vnc_socket,omitempty"`
	VNCTCPAddr  string `json:"vnc_tcp_addr,omitempty"`
	VNCPassword string `json:"vnc_password,omitempty"`
	UserID      string `json:"user_id,omitempty"`
	AccessKey   string `json:"access_key,omitempty"`
}

type HomeAssistantConfig struct {
	URL string `json:"url,omitempty"`
}

type WebSearchConfig struct {
	URL  string `json:"url,omitempty"`
	Mode string `json:"mode,omitempty"`
}

func Default() *Config {
	return &Config{
		Listen:   DefaultListen,
		StateDir: "./attache-state",
		OIDC: OIDCConfig{
			ClientSecretEnv: "ATTACHE_OIDC_CLIENT_SECRET",
			Scopes:          []string{"openid", "profile", "email"},
		},
		Pi: PiConfig{
			Binary:      "pi",
			IdleTimeout: Duration{Duration: DefaultIdleTimeout},
			Tools:       "read,bash,edit,write,grep,find,ls",
		},
		Sandbox: SandboxConfig{
			Enabled: true,
		},
		Attachments: AttachmentsConfig{
			MaxBytes: DefaultAttachmentMaxBytes,
			PurgeAge: Duration{Duration: DefaultAttachmentPurgeAge},
		},
		GroupDecision: GroupDecisionConfig{
			PostAttyThreshold: DefaultPostAttyThreshold,
			GeneralThreshold:  DefaultGeneralThreshold,
			Debounce:          Duration{Duration: DefaultGroupDebounce},
			Timeout:           Duration{Duration: DefaultGroupTimeout},
		},
		Voice: VoiceConfig{
			TokenEnv:            "ATTACHE_HA_VOICE_TOKEN",
			AttachePipelineName: DefaultAttachePipelineName,
			ModelSwapDelay:      Duration{Duration: DefaultVoiceSwapDelay},
			LiveSpillTimeout:    Duration{Duration: DefaultVoiceSpillTimeout},
			BusyCooldown:        Duration{Duration: DefaultVoiceBusyCooldown},
			ProgressInterval:    Duration{Duration: DefaultVoiceProgress},

			AnnouncedProgressInterval: Duration{Duration: DefaultVoiceProgressLate},
		},
		Browser: BrowserConfig{
			AccessKeyEnv:          "CAMOFOX_ACCESS_KEY",
			DriveDisconnectExpiry: Duration{Duration: DefaultDriveExpiry},
			KeepAliveInterval:     Duration{Duration: DefaultBrowserKeepAlive},
		},
		WebSearch: WebSearchConfig{
			Mode: "tavily",
		},
	}
}

func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	cfg := Default()
	if err := json.Unmarshal(raw, cfg); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}
	cfg.applyDefaults()
	return cfg, nil
}

func (c *Config) applyDefaults() {
	if strings.TrimSpace(c.Listen) == "" {
		c.Listen = DefaultListen
	}
	if strings.TrimSpace(c.StateDir) == "" {
		c.StateDir = "./attache-state"
	}
	if strings.TrimSpace(c.Pi.Binary) == "" {
		c.Pi.Binary = "pi"
	}
	if c.Pi.IdleTimeout.Duration <= 0 {
		c.Pi.IdleTimeout.Duration = DefaultIdleTimeout
	}
	if strings.TrimSpace(c.Pi.Tools) == "" {
		c.Pi.Tools = "read,bash,edit,write,grep,find,ls"
	}
	if c.Attachments.MaxBytes <= 0 {
		c.Attachments.MaxBytes = DefaultAttachmentMaxBytes
	}
	if c.Attachments.PurgeAge.Duration <= 0 {
		c.Attachments.PurgeAge.Duration = DefaultAttachmentPurgeAge
	}
	if c.GroupDecision.PostAttyThreshold <= 0 {
		c.GroupDecision.PostAttyThreshold = DefaultPostAttyThreshold
	}
	if c.GroupDecision.GeneralThreshold <= 0 {
		c.GroupDecision.GeneralThreshold = DefaultGeneralThreshold
	}
	if c.GroupDecision.Debounce.Duration <= 0 {
		c.GroupDecision.Debounce.Duration = DefaultGroupDebounce
	}
	if c.GroupDecision.Timeout.Duration <= 0 {
		c.GroupDecision.Timeout.Duration = DefaultGroupTimeout
	}
	if c.Voice.ModelSwapDelay.Duration <= 0 {
		c.Voice.ModelSwapDelay.Duration = DefaultVoiceSwapDelay
	}
	if c.Voice.LiveSpillTimeout.Duration <= 0 {
		c.Voice.LiveSpillTimeout.Duration = DefaultVoiceSpillTimeout
	}
	if c.Voice.BusyCooldown.Duration <= 0 {
		c.Voice.BusyCooldown.Duration = DefaultVoiceBusyCooldown
	}
	if c.Voice.ProgressInterval.Duration <= 0 {
		c.Voice.ProgressInterval.Duration = DefaultVoiceProgress
	}
	if c.Voice.AnnouncedProgressInterval.Duration <= 0 {
		c.Voice.AnnouncedProgressInterval.Duration = DefaultVoiceProgressLate
	}
	if strings.TrimSpace(c.Voice.AttachePipelineName) == "" {
		c.Voice.AttachePipelineName = DefaultAttachePipelineName
	}
	if strings.TrimSpace(c.Browser.AccessKeyEnv) == "" {
		c.Browser.AccessKeyEnv = "CAMOFOX_ACCESS_KEY"
	}
	if c.Browser.DriveDisconnectExpiry.Duration <= 0 {
		c.Browser.DriveDisconnectExpiry.Duration = DefaultDriveExpiry
	}
	if c.Browser.KeepAliveInterval.Duration <= 0 {
		c.Browser.KeepAliveInterval.Duration = DefaultBrowserKeepAlive
	}
	if strings.TrimSpace(c.WebSearch.Mode) == "" {
		c.WebSearch.Mode = "tavily"
	}
}

// ExpandMemberPath replaces "{member}" placeholders in a configured path template.
func ExpandMemberPath(tmpl, member string) string {
	return strings.ReplaceAll(tmpl, "{member}", member)
}

// AllExtraSlashCommands returns configured extra slash commands from both
// extra_slash_commands and legacy extra_allowed_commands, deduplicated in order.
func (p PiConfig) AllExtraSlashCommands() []string {
	seen := make(map[string]struct{})
	var out []string
	for _, list := range [][]string{p.ExtraSlashCommands, p.ExtraAllowedCommands} {
		for _, item := range list {
			trimmed := strings.TrimSpace(item)
			if trimmed == "" {
				continue
			}
			key := strings.ToLower(strings.TrimPrefix(trimmed, "/"))
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			out = append(out, trimmed)
		}
	}
	return out
}

func (c *Config) DBPath() string {
	return filepath.Join(c.StateDir, "attache.db")
}

// ConversationSocketsDir holds one socket for each running agent process.
func (c *Config) ConversationSocketsDir() string {
	return filepath.Join(c.StateDir, "runtime", "conversations")
}

// DefaultSkillsDir is where the skills that come with Attaché are written at startup.
func (c *Config) DefaultSkillsDir() string {
	return filepath.Join(c.StateDir, "runtime", "skills")
}

func (c *Config) SessionsDir() string {
	return filepath.Join(c.StateDir, "pi-sessions")
}

// WorkerTasksDir holds one working directory for each worker task.
func (c *Config) WorkerTasksDir() string {
	if dir := strings.TrimSpace(c.Sandbox.WorkerTasksDir); dir != "" {
		return dir
	}
	return filepath.Join(c.StateDir, "runtime", "worker-tasks")
}

// WorkerSessionsDir holds the steps of every worker task, out of the workers' reach.
func (c *Config) WorkerSessionsDir() string {
	return filepath.Join(c.StateDir, "worker-sessions")
}

// WorkerAgentDir keeps workers away from the sign-ins and extensions of Members.
func (c *Config) WorkerAgentDir() string {
	return filepath.Join(c.StateDir, "worker-agent")
}

func (c *Config) AttachmentsDir() string {
	return filepath.Join(c.StateDir, "attachments")
}

// TitleEndpointURL returns the OpenAI-compatible chat completions endpoint for
// background auto-titling, or "" when no resident title model endpoint is configured.
func (c *Config) TitleEndpointURL() string {
	if strings.TrimSpace(c.Models.TitleModel) == "" {
		return ""
	}
	base := strings.TrimSpace(c.Models.TitleURL)
	if base == "" {
		base = strings.TrimSpace(c.Models.SmartProxyURL)
	}
	if base == "" {
		base = strings.TrimSpace(c.Pi.BaseURL)
	}
	if base == "" {
		return ""
	}
	base = strings.TrimRight(base, "/")
	if strings.HasSuffix(base, "/chat/completions") {
		return base
	}
	if strings.HasSuffix(base, "/v1") {
		return base + "/chat/completions"
	}
	return base + "/v1/chat/completions"
}

func (c *Config) AgentDirForOwner(owner string) string {
	if owner == "household" {
		if strings.TrimSpace(c.Members.HouseholdAgentDir) != "" {
			return c.Members.HouseholdAgentDir
		}
		return filepath.Join(c.StateDir, "household-agent")
	}
	if strings.TrimSpace(c.Members.AgentDirTemplate) != "" {
		return ExpandMemberPath(c.Members.AgentDirTemplate, owner)
	}
	return filepath.Join(c.StateDir, "members", owner, "pi-agent")
}

// ValidateDevMember ensures --dev-member can only start on loopback without OIDC.
func (c *Config) ValidateDevMember(devMember string) error {
	name := strings.TrimSpace(devMember)
	if name == "" {
		return errors.New("--dev-member must not be empty")
	}
	if strings.EqualFold(name, "household") {
		return errors.New("--dev-member cannot be \"household\"")
	}
	if c.OIDC.IsConfigured() {
		return errors.New("--dev-member cannot be used when OIDC is configured")
	}
	if !IsLoopbackListen(c.Listen) {
		return fmt.Errorf("--dev-member requires a loopback listen address, got %q", c.Listen)
	}
	return nil
}

// IsLoopbackListen reports whether listenAddr binds strictly to loopback.
func IsLoopbackListen(listenAddr string) bool {
	host, _, err := net.SplitHostPort(listenAddr)
	if err != nil {
		return false
	}
	if host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
