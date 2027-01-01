package extensions_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bowmanjd/attache/extensions"
)

func TestMaterializeWritesTheSharedExtensions(t *testing.T) {
	paths, err := extensions.Materialize(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) != 2 || filepath.Base(paths[0]) != "attache-secret-guard.ts" || filepath.Base(paths[1]) != "attache-models.ts" {
		t.Fatalf("extensions = %v, want [attache-secret-guard.ts, attache-models.ts]", paths)
	}
	for _, p := range paths {
		raw, err := os.ReadFile(p)
		if err != nil || len(strings.TrimSpace(string(raw))) == 0 {
			t.Errorf("%s is empty: %v", p, err)
		}
		if strings.Contains(string(raw), "/srv/") || strings.Contains(string(raw), "/var/lib/attache") {
			t.Errorf("%s must not contain paths of one deployment", p)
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
