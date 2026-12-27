package prompts

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, dir, name, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name+".md"), []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestDefaultsAreValidAndAllRegistered(t *testing.T) {
	for _, def := range definitions {
		if err := validate(def, defaultText(def.name)); err != nil {
			t.Errorf("%s: %v", def.name, err)
		}
	}
	entries, err := defaultsFS.ReadDir("defaults")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != len(definitions) {
		t.Errorf("%d default files but %d definitions", len(entries), len(definitions))
	}
}

func TestOverrideAppliesWithoutRestart(t *testing.T) {
	dir := t.TempDir()
	lib := New(dir)
	vars := Vars{"DriverName": "Robin"}
	def := lib.Render("browser-handed-back", vars)
	if !strings.HasPrefix(def, "Robin finished") {
		t.Fatalf("default = %q", def)
	}

	write(t, dir, "browser-handed-back", "{{.DriverName}} is done.\n")
	if got := lib.Render("browser-handed-back", vars); got != "Robin is done." {
		t.Errorf("override = %q", got)
	}
	write(t, dir, "browser-handed-back", "Continue, {{.DriverName}} left.\n")
	if got := lib.Render("browser-handed-back", vars); got != "Continue, Robin left." {
		t.Errorf("edited override = %q", got)
	}
}

func TestInvalidOverrideUsesDefault(t *testing.T) {
	dir := t.TempDir()
	lib := New(dir)
	vars := Vars{"DriverName": "Robin"}
	want := lib.Render("browser-handed-back", vars)
	for _, bad := range []string{"{{.Drivername}} is done", "{{.DriverName", "", "  \n"} {
		write(t, dir, "browser-handed-back", bad)
		if got := lib.Render("browser-handed-back", vars); got != want {
			t.Errorf("override %q rendered %q", bad, got)
		}
	}
}

func TestEmptyOverrideDisablesOptionalPrompt(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "voice-live-system", "")
	if got := New(dir).Render("voice-live-system", nil); got != "" {
		t.Errorf("got %q", got)
	}
}

func TestVariableValuesAreNotTemplates(t *testing.T) {
	got := New("").Render("browser-handed-back-with-note", Vars{"DriverName": "Robin", "Note": "{{.Missing}}"})
	if !strings.HasSuffix(got, "{{.Missing}}") {
		t.Errorf("got %q", got)
	}
}

func TestExportThenCheck(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "conversation-title", "Mine")
	written, err := Export(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(written) != len(definitions)-1 {
		t.Errorf("wrote %d files", len(written))
	}
	write(t, dir, "README", "notes")
	write(t, dir, "misspelled", "x")
	write(t, dir, "group-decision-context", "{{if .MemberList}}ok{{else}}{{.Typo}}{{end}}")

	statuses, err := New(dir).Check()
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range statuses {
		wantErr := st.Name == "misspelled" || st.Name == "group-decision-context"
		if (st.Err != nil) != wantErr {
			t.Errorf("%s: err = %v", st.Name, st.Err)
		}
		if st.Name == "conversation-title" && st.Source != "override" {
			t.Errorf("title source = %q", st.Source)
		}
		if st.Name == "voice-live-system" && st.Source != "override (same as default)" {
			t.Errorf("voice source = %q", st.Source)
		}
	}
}
