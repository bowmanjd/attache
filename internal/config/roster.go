package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

type BrowserProfileEntry struct {
	Instance    int    `json:"instance,omitempty"`
	RestURL     string `json:"rest_url,omitempty"`
	VNCSocket   string `json:"vnc_socket,omitempty"`
	VNCTCPAddr  string `json:"vnc_tcp_addr,omitempty"`
	VNCPassword string `json:"vnc_password,omitempty"`
	UserID      string `json:"user_id,omitempty"`
}

type MemberEntry struct {
	Name            string               `json:"name"`
	OIDCUsername    string               `json:"oidc_username"`
	DisplayName     string               `json:"display_name,omitempty"`
	BrowserProfile  *BrowserProfileEntry `json:"browser_profile,omitempty"`
	CamofoxInstance int                  `json:"camofox_instance,omitempty"`
	CamofoxUserID   string               `json:"camofox_user_id,omitempty"`
	// HomeAssistantNotify is the action that reaches this Member's phone,
	// such as "notify.mobile_app_alice_phone".
	HomeAssistantNotify string `json:"home_assistant_notify,omitempty"`
}

type HouseholdEntry struct {
	BrowserProfile  *BrowserProfileEntry `json:"browser_profile,omitempty"`
	CamofoxInstance int                  `json:"camofox_instance,omitempty"`
	CamofoxUserID   string               `json:"camofox_user_id,omitempty"`
}

type MemberRoster struct {
	Members   []MemberEntry   `json:"members"`
	Household *HouseholdEntry `json:"household,omitempty"`

	byName map[string]MemberEntry
	byOIDC map[string]MemberEntry
}

// ResolveMembersFile returns the explicit members.file path or $CREDENTIALS_DIRECTORY/members.json if present.
func (c *Config) ResolveMembersFile() string {
	if p := strings.TrimSpace(c.Members.File); p != "" {
		return p
	}
	if credDir := strings.TrimSpace(os.Getenv("CREDENTIALS_DIRECTORY")); credDir != "" {
		candidate := filepath.Join(credDir, "members.json")
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}
	return ""
}

// LoadMemberRoster loads and validates the private Member roster JSON file.
// When no file is configured and OIDC is disabled, it builds an empty or name-only roster from config.Members.Names.
func (c *Config) LoadMemberRoster() (*MemberRoster, error) {
	path := c.ResolveMembersFile()
	if path == "" {
		return NewStaticMemberRoster(c.Members.Names)
	}
	return LoadMemberRosterFile(path)
}

func LoadMemberRosterFile(path string) (*MemberRoster, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read member roster %s: %w", path, err)
	}
	var roster MemberRoster
	if err := json.Unmarshal(raw, &roster); err != nil {
		return nil, fmt.Errorf("parse member roster %s: %w", path, err)
	}
	if err := roster.validateAndIndex(true); err != nil {
		return nil, fmt.Errorf("invalid member roster %s: %w", path, err)
	}
	return &roster, nil
}

// NewStaticMemberRoster builds a roster from Member names for local dev mode without an OIDC roster file.
func NewStaticMemberRoster(names []string) (*MemberRoster, error) {
	roster := &MemberRoster{}
	for _, n := range names {
		name := strings.TrimSpace(n)
		if name == "" {
			continue
		}
		roster.Members = append(roster.Members, MemberEntry{
			Name:        name,
			DisplayName: name,
		})
	}
	if err := roster.validateAndIndex(false); err != nil {
		return nil, err
	}
	return roster, nil
}

func (r *MemberRoster) validateAndIndex(requireOIDC bool) error {
	r.byName = make(map[string]MemberEntry, len(r.Members))
	r.byOIDC = make(map[string]MemberEntry, len(r.Members))

	for i := range r.Members {
		entry := r.Members[i]
		entry.Name = strings.TrimSpace(entry.Name)
		entry.OIDCUsername = strings.TrimSpace(entry.OIDCUsername)
		entry.DisplayName = strings.TrimSpace(entry.DisplayName)

		if entry.Name == "" {
			return errors.New("member name cannot be empty")
		}
		if strings.EqualFold(entry.Name, "household") {
			return errors.New("\"household\" cannot be listed as a loginable Member")
		}
		if entry.DisplayName == "" {
			entry.DisplayName = entry.Name
		}

		nameKey := strings.ToLower(entry.Name)
		if _, dup := r.byName[nameKey]; dup {
			return fmt.Errorf("duplicate member name %q", entry.Name)
		}

		if requireOIDC && entry.OIDCUsername == "" {
			return fmt.Errorf("member %q is missing oidc_username", entry.Name)
		}
		if entry.OIDCUsername != "" {
			oidcKey := strings.ToLower(entry.OIDCUsername)
			if _, dup := r.byOIDC[oidcKey]; dup {
				return fmt.Errorf("duplicate oidc_username %q", entry.OIDCUsername)
			}
			r.byOIDC[oidcKey] = entry
		}

		r.Members[i] = entry
		r.byName[nameKey] = entry
	}
	return nil
}

func (r *MemberRoster) LookupOIDCUsername(username string) (MemberEntry, bool) {
	if r == nil {
		return MemberEntry{}, false
	}
	key := strings.ToLower(strings.TrimSpace(username))
	if key == "" || key == "household" {
		return MemberEntry{}, false
	}
	entry, ok := r.byOIDC[key]
	if !ok || strings.EqualFold(entry.Name, "household") {
		return MemberEntry{}, false
	}
	return entry, true
}

func (r *MemberRoster) LookupMember(name string) (MemberEntry, bool) {
	if r == nil {
		return MemberEntry{}, false
	}
	key := strings.ToLower(strings.TrimSpace(name))
	if key == "" || key == "household" {
		return MemberEntry{}, false
	}
	entry, ok := r.byName[key]
	return entry, ok
}

// FindMember returns the name of the Member with this name or display name.
func (r *MemberRoster) FindMember(name string) (string, error) {
	if entry, ok := r.LookupMember(name); ok {
		return entry.Name, nil
	}
	if r != nil {
		for _, m := range r.Members {
			if strings.EqualFold(m.DisplayName, strings.TrimSpace(name)) {
				return m.Name, nil
			}
		}
	}
	return "", fmt.Errorf("unknown person %q; use one of: %s", name, strings.Join(r.Names(), ", "))
}

func (r *MemberRoster) HasMember(name string) bool {
	_, ok := r.LookupMember(name)
	return ok
}

func (r *MemberRoster) Names() []string {
	if r == nil || len(r.Members) == 0 {
		return nil
	}
	out := make([]string, 0, len(r.Members))
	for _, m := range r.Members {
		out = append(out, m.Name)
	}
	return out
}

func (r *MemberRoster) DisplayName(memberID string) string {
	if entry, ok := r.LookupMember(memberID); ok && entry.DisplayName != "" {
		return entry.DisplayName
	}
	return memberID
}

// BrowserAccessKey returns the shared Camofox access key from config or environment.
// It is kept strictly in gateway memory and never passed to agent child processes.
func (c *Config) BrowserAccessKey() string {
	if c == nil {
		return ""
	}
	if key := strings.TrimSpace(c.Browser.AccessKey); key != "" {
		return key
	}
	envName := strings.TrimSpace(c.Browser.AccessKeyEnv)
	if envName == "" {
		envName = "CAMOFOX_ACCESS_KEY"
	}
	return strings.TrimSpace(os.Getenv(envName))
}

// HasBrowserProfiles reports whether at least one Browser Profile is configured
// either explicitly in config.browser.profiles or derived from the Member roster.
func (c *Config) HasBrowserProfiles(roster *MemberRoster) bool {
	return len(c.ResolveBrowserProfiles(roster)) > 0
}

// ResolveBrowserProfiles merges Browser Profile entries derived from the Member
// roster (camofox_instance / camofox_user_id / browser_profile) with explicit
// overrides in config.browser.profiles.
func (c *Config) ResolveBrowserProfiles(roster *MemberRoster) map[string]BrowserProfileConfig {
	if c == nil {
		return nil
	}
	defaultKey := c.BrowserAccessKey()
	resolved := make(map[string]BrowserProfileConfig)

	addFromEntry := func(profileName string, bp *BrowserProfileEntry, flatInstance int, flatUserID string) {
		key := strings.ToLower(strings.TrimSpace(profileName))
		if key == "" {
			return
		}
		var cfg BrowserProfileConfig
		instance := flatInstance
		userID := strings.TrimSpace(flatUserID)
		if bp != nil {
			if bp.Instance > 0 {
				instance = bp.Instance
			}
			if u := strings.TrimSpace(bp.UserID); u != "" {
				userID = u
			}
			cfg.RestURL = strings.TrimSpace(bp.RestURL)
			cfg.VNCSocket = strings.TrimSpace(bp.VNCSocket)
			cfg.VNCTCPAddr = strings.TrimSpace(bp.VNCTCPAddr)
			cfg.VNCPassword = strings.TrimSpace(bp.VNCPassword)
		}
		if instance > 0 {
			instStr := strconv.Itoa(instance)
			if cfg.RestURL == "" {
				if tmpl := strings.TrimSpace(c.Browser.RestURLTemplate); tmpl != "" {
					url := strings.ReplaceAll(tmpl, "{instance}", instStr)
					cfg.RestURL = strings.ReplaceAll(url, "{member}", key)
				} else if c.Browser.BasePort > 0 {
					cfg.RestURL = fmt.Sprintf("http://127.0.0.1:%d", c.Browser.BasePort+instance-1)
				}
			}
			if cfg.VNCSocket == "" {
				if tmpl := strings.TrimSpace(c.Browser.VNCSocketTemplate); tmpl != "" {
					sock := strings.ReplaceAll(tmpl, "{instance}", instStr)
					cfg.VNCSocket = strings.ReplaceAll(sock, "{member}", key)
				}
			}
		}
		if cfg.RestURL == "" && cfg.VNCSocket == "" && cfg.VNCTCPAddr == "" {
			return
		}
		if userID == "" {
			userID = key
		}
		cfg.UserID = userID
		cfg.AccessKey = defaultKey
		resolved[key] = cfg
	}

	if roster != nil {
		for _, m := range roster.Members {
			addFromEntry(m.Name, m.BrowserProfile, m.CamofoxInstance, m.CamofoxUserID)
		}
		if roster.Household != nil {
			addFromEntry("household", roster.Household.BrowserProfile, roster.Household.CamofoxInstance, roster.Household.CamofoxUserID)
		}
	}

	for rawKey, explicit := range c.Browser.Profiles {
		key := strings.ToLower(strings.TrimSpace(rawKey))
		if key == "" {
			continue
		}
		merged := resolved[key]
		if v := strings.TrimSpace(explicit.RestURL); v != "" {
			merged.RestURL = v
		}
		if v := strings.TrimSpace(explicit.VNCSocket); v != "" {
			merged.VNCSocket = v
		}
		if v := strings.TrimSpace(explicit.VNCTCPAddr); v != "" {
			merged.VNCTCPAddr = v
		}
		if v := strings.TrimSpace(explicit.VNCPassword); v != "" {
			merged.VNCPassword = v
		}
		if v := strings.TrimSpace(explicit.UserID); v != "" {
			merged.UserID = v
		}
		if v := strings.TrimSpace(explicit.AccessKey); v != "" {
			merged.AccessKey = v
		}
		if merged.RestURL == "" && merged.VNCSocket == "" && merged.VNCTCPAddr == "" {
			continue
		}
		if merged.UserID == "" {
			merged.UserID = key
		}
		if merged.AccessKey == "" {
			merged.AccessKey = defaultKey
		}
		resolved[key] = merged
	}

	return resolved
}
