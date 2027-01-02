// Package prompts loads the prompt text Attaché sends to language models. Each
// prompt has an embedded Markdown default that a file of the same name in the
// configured prompts directory replaces.
package prompts

import (
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/template"
)

//go:embed defaults/*.md
var defaultsFS embed.FS

// Vars holds the values a prompt file can insert, such as {{.DriverName}}.
type Vars map[string]string

type definition struct {
	name string
	vars []string
	// optional prompts may be empty, which sends nothing.
	optional bool
}

// conversationVars describe who and where a Conversation is. MemberName is empty
// for a shared or household Conversation, MemberList for one with a single person,
// and SatelliteID for one that did not start on a voice satellite.
var conversationVars = []string{"MemberName", "MemberList", "SatelliteID"}

var definitions = []definition{
	{name: "browser-drive-expired", vars: []string{"DriverName"}},
	{name: "browser-handed-back", vars: []string{"DriverName"}},
	{name: "browser-handed-back-with-note", vars: []string{"DriverName", "Note"}},
	{name: "browser-help-requested"},
	{name: "browser-worker-system", vars: []string{"WorkDir", "BrowserOwner"}},
	{name: "conversation-title"},
	{name: "group-decision-context", vars: []string{"MemberList"}},
	{name: "group-decision-question"},
	{name: "progress-phrases", optional: true},
	{name: "progress-search-topic"},
	{name: "progress-thinking-topic"},
	{name: "research-resumed", vars: []string{"Task"}},
	{name: "research-task", vars: []string{"Task"}},
	{name: "voice-already-on-attache"},
	{name: "voice-conversation-ended"},
	{name: "voice-delegation-system", vars: conversationVars, optional: true},
	{name: "voice-live-system", vars: conversationVars, optional: true},
	{name: "voice-returned-home"},
	{name: "voice-speaker-greeting", vars: []string{"MemberName"}},
	{name: "voice-speaker-identified", vars: []string{"MemberName"}},
	{name: "voice-stop-phrases", optional: true},
	{name: "voice-stopped"},
	{name: "voice-to-web-notice", optional: true},
	{name: "web-system", vars: conversationVars, optional: true},
}

// Library reads prompts, preferring files in its directory over the defaults.
type Library struct {
	dir string
}

// New returns a Library. An empty dir means only the defaults are used.
func New(dir string) *Library {
	return &Library{dir: strings.TrimSpace(dir)}
}

// Render returns the named prompt with vars filled in. It reads the override
// file on every call so edits apply without a restart, and uses the default
// when that file is missing or invalid.
func (l *Library) Render(name string, vars Vars) string {
	def, ok := lookup(name)
	if !ok {
		panic("prompts: unknown prompt " + name)
	}
	raw, found, err := l.readOverride(name)
	if err == nil && found {
		var text string
		if text, err = execute(def, raw, vars); err == nil {
			return text
		}
	}
	if err != nil {
		slog.Warn("prompt override is unusable; using the default", "prompt", name, "error", err)
	}
	text, err := execute(def, defaultText(name), vars)
	if err != nil {
		panic(fmt.Sprintf("prompts: default %s: %v", name, err))
	}
	return text
}

// Status describes where one prompt's text comes from.
type Status struct {
	Name   string
	Source string // "default", "override", or "override (same as default)"
	Vars   []string
	Err    error
}

// Check reports the source of every prompt, plus any invalid override and any
// Markdown file (other than README.md) that matches no prompt.
func (l *Library) Check() ([]Status, error) {
	var out []Status
	for _, def := range definitions {
		st := Status{Name: def.name, Source: "default", Vars: def.vars}
		raw, found, err := l.readOverride(def.name)
		if found {
			st.Source = "override"
			if strings.TrimSpace(raw) == strings.TrimSpace(defaultText(def.name)) {
				st.Source = "override (same as default)"
			}
			if err == nil {
				err = validate(def, raw)
			}
		}
		st.Err = err
		out = append(out, st)
	}
	if l.dir == "" {
		return out, nil
	}
	entries, err := os.ReadDir(l.dir)
	if err != nil {
		return out, fmt.Errorf("read prompts directory: %w", err)
	}
	for _, e := range entries {
		name, isMarkdown := strings.CutSuffix(e.Name(), ".md")
		if !isMarkdown || name == "README" {
			continue
		}
		if _, ok := lookup(name); !ok {
			out = append(out, Status{Name: name, Source: "override", Err: errors.New("no prompt has this name")})
		}
	}
	return out, nil
}

// Export writes the defaults into dir, leaving existing files alone, and
// returns the paths it created.
func Export(dir string) ([]string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create prompts directory: %w", err)
	}
	var written []string
	for _, def := range definitions {
		path := filepath.Join(dir, def.name+".md")
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return written, fmt.Errorf("export prompt: %w", err)
		}
		_, err = f.WriteString(defaultText(def.name))
		if err = errors.Join(err, f.Close()); err != nil {
			return written, fmt.Errorf("export prompt: %w", err)
		}
		written = append(written, path)
	}
	return written, nil
}

func (l *Library) readOverride(name string) (text string, found bool, err error) {
	if l.dir == "" {
		return "", false, nil
	}
	raw, err := os.ReadFile(filepath.Join(l.dir, name+".md"))
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	return string(raw), true, err
}

func lookup(name string) (definition, bool) {
	i := slices.IndexFunc(definitions, func(d definition) bool { return d.name == name })
	if i < 0 {
		return definition{}, false
	}
	return definitions[i], true
}

func defaultText(name string) string {
	raw, err := defaultsFS.ReadFile("defaults/" + name + ".md")
	if err != nil {
		panic(fmt.Sprintf("prompts: missing default: %v", err))
	}
	return string(raw)
}

// validate runs the template with its variables both filled and empty, so
// mistakes inside either side of an {{if}} are found.
func validate(def definition, raw string) error {
	filled, empty := Vars{}, Vars{}
	for _, v := range def.vars {
		filled[v], empty[v] = "example", ""
	}
	if _, err := execute(def, raw, filled); err != nil {
		return err
	}
	_, err := execute(def, raw, empty)
	return err
}

func execute(def definition, raw string, vars Vars) (string, error) {
	tmpl, err := template.New(def.name).Option("missingkey=error").Parse(raw)
	if err != nil {
		return "", err
	}
	if vars == nil {
		vars = Vars{}
	}
	var b strings.Builder
	if err := tmpl.Execute(&b, vars); err != nil {
		return "", err
	}
	text := strings.TrimSpace(b.String())
	if text == "" && !def.optional {
		return "", errors.New("prompt is empty")
	}
	return text, nil
}
