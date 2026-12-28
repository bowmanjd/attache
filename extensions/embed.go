package extensions

import (
	"bytes"
	"embed"
	"fmt"
	"os"
	"path/filepath"
)

//go:embed *.ts
var embeddedFS embed.FS

// Options selects which optional embedded shared extensions are materialized and enabled.
type Options struct {
	WebSearchEnabled     bool
	HomeAssistantEnabled bool
	BrowserEnabled       bool
}

// Materialize writes enabled embedded TypeScript extensions into dir and returns
// their on-disk paths in load order (attache-secret-guard.ts is always first,
// followed by attache-models.ts, attache-research.ts and attache-history.ts).
func Materialize(dir string, opts Options) ([]string, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("create runtime extensions dir: %w", err)
	}

	names := []string{"attache-secret-guard.ts", "attache-models.ts", "attache-research.ts", "attache-history.ts"}
	if opts.WebSearchEnabled {
		names = append(names, "attache-web-search.ts")
	}
	if opts.HomeAssistantEnabled {
		names = append(names, "attache-home-assistant.ts")
	}
	if opts.BrowserEnabled {
		names = append(names, "attache-browser.ts")
	}

	paths := make([]string, 0, len(names))
	for _, name := range names {
		dst, err := materializeOne(dir, name)
		if err != nil {
			return nil, err
		}
		paths = append(paths, dst)
	}
	return paths, nil
}

// MaterializeVoice writes the embedded attache-voice.ts extension into dir and
// returns its path so agent.Manager can load it exclusively for voice_live Conversations.
func MaterializeVoice(dir string) (string, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return "", fmt.Errorf("create runtime extensions dir: %w", err)
	}
	return materializeOne(dir, "attache-voice.ts")
}

func materializeOne(dir, name string) (string, error) {
	content, err := embeddedFS.ReadFile(name)
	if err != nil {
		return "", fmt.Errorf("read embedded extension %s: %w", name, err)
	}
	dst := filepath.Join(dir, name)
	if existing, err := os.ReadFile(dst); err != nil || !bytes.Equal(existing, content) {
		tmp := dst + ".tmp"
		if err := os.WriteFile(tmp, content, 0o644); err != nil {
			return "", fmt.Errorf("write extension %s: %w", name, err)
		}
		if err := os.Rename(tmp, dst); err != nil {
			return "", fmt.Errorf("install extension %s: %w", name, err)
		}
	}
	return dst, nil
}
