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

	// Default: only secret-guard is enabled.
	paths, err := extensions.Materialize(dir, extensions.Options{})
	if err != nil {
		t.Fatalf("Materialize default: %v", err)
	}
	if len(paths) != 1 || filepath.Base(paths[0]) != "attache-secret-guard.ts" {
		t.Fatalf("default extensions = %v, want only attache-secret-guard.ts", paths)
	}

	// Enable web_search and home_assistant.
	pathsAll, err := extensions.Materialize(dir, extensions.Options{
		WebSearchEnabled:     true,
		HomeAssistantEnabled: true,
	})
	if err != nil {
		t.Fatalf("Materialize all: %v", err)
	}
	if len(pathsAll) != 3 {
		t.Fatalf("got %d extensions (%v), want 3", len(pathsAll), pathsAll)
	}
	if filepath.Base(pathsAll[0]) != "attache-secret-guard.ts" {
		t.Errorf("first extension = %s, want attache-secret-guard.ts first", pathsAll[0])
	}

	wantBases := map[string]bool{
		"attache-secret-guard.ts":   false,
		"attache-web-search.ts":     false,
		"attache-home-assistant.ts": false,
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
	}
	for name, seen := range wantBases {
		if !seen {
			t.Errorf("missing expected extension %s", name)
		}
	}
}
