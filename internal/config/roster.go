package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

type BrowserProfileEntry struct {
	Instance  int    `json:"instance,omitempty"`
	RestURL   string `json:"rest_url,omitempty"`
	VNCSocket string `json:"vnc_socket,omitempty"`
	UserID    string `json:"user_id,omitempty"`
}

type MemberEntry struct {
	Name           string               `json:"name"`
	OIDCUsername   string               `json:"oidc_username"`
	DisplayName    string               `json:"display_name,omitempty"`
	BrowserProfile *BrowserProfileEntry `json:"browser_profile,omitempty"`
}

type HouseholdEntry struct {
	BrowserProfile *BrowserProfileEntry `json:"browser_profile,omitempty"`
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
