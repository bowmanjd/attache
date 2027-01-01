package skills_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bowmanjd/attache/internal/skills"
)

func TestMaterializeReplacesOldSkills(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "runtime", "skills")
	if err := os.MkdirAll(filepath.Join(dir, "removed-in-this-version"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := skills.Materialize(dir); err != nil {
		t.Fatal(err)
	}
	if err := skills.Materialize(dir, "browser"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "browser")); !os.IsNotExist(err) {
		t.Fatalf("the unusable skill is still there: %v", err)
	}
	if err := skills.Materialize(dir); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) == 0 {
		t.Fatalf("skills = %v, %v", entries, err)
	}
	for _, e := range entries {
		raw, err := os.ReadFile(filepath.Join(dir, e.Name(), "SKILL.md"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(string(raw), "---\nname: "+e.Name()+"\ndescription: ") {
			t.Errorf("%s must start with its own name and a description", e.Name())
		}
	}
}
