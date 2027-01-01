// Package skills holds the instructions that come with Attaché, which the agent
// reads when a task needs them. A skill of the same name in the configured
// skills directory replaces a default.
package skills

import (
	"embed"
	"fmt"
	"io/fs"
	"os"
)

//go:embed defaults
var defaultsFS embed.FS

// Materialize writes the default skills into dir and removes anything else there.
func Materialize(dir string) error {
	defaults, err := fs.Sub(defaultsFS, "defaults")
	if err != nil {
		return err
	}
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("replace default skills: %w", err)
	}
	if err := os.CopyFS(dir, defaults); err != nil {
		return fmt.Errorf("write default skills: %w", err)
	}
	return nil
}
