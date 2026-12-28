package extensions_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bowmanjd/attache/extensions"
)

func TestMaterializeActivatesExtensionsStrictlyFromConfig(t *testing.T) {
	dir := t.TempDir()

	// Default: secret-guard, models, research and history are always enabled.
	paths, err := extensions.Materialize(dir, extensions.Options{})
	if err != nil {
		t.Fatalf("Materialize default: %v", err)
	}
	if len(paths) != 4 || filepath.Base(paths[0]) != "attache-secret-guard.ts" || filepath.Base(paths[1]) != "attache-models.ts" || filepath.Base(paths[2]) != "attache-research.ts" || filepath.Base(paths[3]) != "attache-history.ts" {
		t.Fatalf("default extensions = %v, want [attache-secret-guard.ts, attache-models.ts, attache-research.ts, attache-history.ts]", paths)
	}

	// Enable web_search, home_assistant, and browser.
	pathsAll, err := extensions.Materialize(dir, extensions.Options{
		WebSearchEnabled:     true,
		HomeAssistantEnabled: true,
		BrowserEnabled:       true,
	})
	if err != nil {
		t.Fatalf("Materialize all: %v", err)
	}
	if len(pathsAll) != 7 {
		t.Fatalf("got %d extensions (%v), want 7", len(pathsAll), pathsAll)
	}
	if filepath.Base(pathsAll[0]) != "attache-secret-guard.ts" {
		t.Errorf("first extension = %s, want attache-secret-guard.ts first", pathsAll[0])
	}

	wantBases := map[string]bool{
		"attache-secret-guard.ts":   false,
		"attache-models.ts":         false,
		"attache-research.ts":       false,
		"attache-history.ts":        false,
		"attache-web-search.ts":     false,
		"attache-home-assistant.ts": false,
		"attache-browser.ts":        false,
	}
	for _, p := range pathsAll {
		base := filepath.Base(p)
		wantBases[base] = true
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read materialized %s: %v", p, err)
		}
		text := string(raw)
		if len(strings.TrimSpace(text)) == 0 {
			t.Errorf("%s is empty", base)
		}
		if strings.Contains(text, "/srv/") || strings.Contains(text, "/var/lib/attache") {
			t.Errorf("%s must not contain deployment-specific hardcoded filesystem paths", base)
		}
		if base == "attache-browser.ts" {
			wantTools := []string{
				"browser_navigate",
				"browser_snapshot",
				"browser_click",
				"browser_type",
				"browser_press",
				"browser_select",
				"browser_scroll",
				"browser_back",
				"browser_wait",
				"browser_screenshot",
				"browser_tabs",
				"request_user_driven_browsing",
			}
			for _, tool := range wantTools {
				if !strings.Contains(text, `"`+tool+`"`) {
					t.Errorf("attache-browser.ts missing tool %q", tool)
				}
			}
			if !strings.Contains(text, "/internal/agent/browser/request-help") {
				t.Errorf("attache-browser.ts must call /internal/agent/browser/request-help")
			}
			if strings.Contains(text, "conversation_id") || strings.Contains(text, "browser_profile") {
				t.Errorf("attache-browser.ts must not send conversation_id or browser_profile parameters")
			}
		}
	}
	for name, seen := range wantBases {
		if !seen {
			t.Errorf("missing expected extension %s", name)
		}
	}
}

func TestMaterializeVoiceExtension(t *testing.T) {
	dir := t.TempDir()

	path, err := extensions.MaterializeVoice(dir)
	if err != nil {
		t.Fatalf("MaterializeVoice: %v", err)
	}
	if filepath.Base(path) != "attache-voice.ts" {
		t.Fatalf("MaterializeVoice basename = %q, want attache-voice.ts", filepath.Base(path))
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read materialized attache-voice.ts: %v", err)
	}
	text := string(raw)
	for _, want := range []string{
		`ATTACHE_ORIGIN`,
		`"voice_live"`,
		`return_to_home`,
		`identify_speaker`,
		`end_conversation`,
		`/internal/agent/voice/end-conversation`,
		`/internal/agent/voice/return-to-home`,
		`/internal/agent/voice/identify-speaker`,
		`pending_request`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("attache-voice.ts missing expected contract token %q", want)
		}
	}
	for _, forbidden := range []string{"/srv/", "/var/lib/attache"} {
		if strings.Contains(strings.ToLower(text), forbidden) {
			t.Errorf("attache-voice.ts must not contain deployment-specific hardcoded filesystem path %q", forbidden)
		}
	}
}
