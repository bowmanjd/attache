package agent_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bowmanjd/attache/internal/agent"
)

func writeSession(t *testing.T, lines ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "session.jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

type sessionLine struct {
	Type     string  `json:"type"`
	ID       string  `json:"id"`
	ParentID *string `json:"parentId"`
	KeptFrom string  `json:"firstKeptEntryId"`
}

// readSession returns the entries by ID and their IDs in order, and fails when an
// entry refers to one that comes later or is missing.
func readSession(t *testing.T, path string) (map[string]sessionLine, string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	byID := make(map[string]sessionLine)
	var order []string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var e sessionLine
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("invalid line %q: %v", line, err)
		}
		if e.ParentID != nil {
			if _, ok := byID[*e.ParentID]; !ok {
				t.Errorf("entry %s has the missing parent %s", e.ID, *e.ParentID)
			}
		}
		byID[e.ID] = e
		order = append(order, e.ID)
	}
	return byID, strings.Join(order, " ")
}

func promptIs(want string) func(time.Time, string) bool {
	return func(_ time.Time, prompt string) bool { return prompt == want }
}

func TestRemoveTurnKeepsSettingsAndLinksTheRest(t *testing.T) {
	path := writeSession(t,
		`{"type":"session","version":3,"id":"s","timestamp":"2026-12-26T16:00:00Z","cwd":"/tmp"}`,
		`{"type":"message","id":"sys1","parentId":null,"timestamp":"2026-12-26T16:00:00Z","message":{"role":"system","content":""}}`,
		`{"type":"message","id":"u1","parentId":"sys1","timestamp":"2026-12-26T16:00:01Z","message":{"role":"user","content":"first"}}`,
		`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-12-26T16:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"one"}]}}`,
		`{"type":"message","id":"u2","parentId":"a1","timestamp":"2026-12-26T16:01:00.250Z","message":{"role":"user","content":[{"type":"text","text":"my password is hunter2"}]}}`,
		`{"type":"message","id":"a2","parentId":"u2","timestamp":"2026-12-26T16:01:01Z","message":{"role":"assistant","content":[{"type":"toolCall","id":"c","name":"bash","arguments":{"command":"login hunter2"}}]}}`,
		`{"type":"message","id":"sys2","parentId":"a2","timestamp":"2026-12-26T16:01:02Z","message":{"role":"system","content":"","toolsAdded":[]}}`,
		`{"type":"model_change","id":"m2","parentId":"sys2","timestamp":"2026-12-26T16:01:02Z","provider":"local","modelId":"smart"}`,
		`{"type":"message","id":"r2","parentId":"m2","timestamp":"2026-12-26T16:01:03Z","message":{"role":"toolResult","toolCallId":"c","toolName":"bash","content":[{"type":"text","text":"hunter2 ok"}]}}`,
		`{"type":"message","id":"b2","parentId":"r2","timestamp":"2026-12-26T16:01:04Z","message":{"role":"assistant","content":[{"type":"text","text":"done"}]}}`,
		`{"type":"message","id":"u3","parentId":"b2","timestamp":"2026-12-26T16:02:00Z","message":{"role":"user","content":"third"}}`,
		`{"type":"message","id":"a3","parentId":"u3","timestamp":"2026-12-26T16:02:01Z","message":{"role":"assistant","content":[{"type":"text","text":"three"}]}}`,
	)
	var promptTime time.Time
	n, err := agent.RemoveTurns(path, func(at time.Time, prompt string) bool {
		if prompt == "my password is hunter2" {
			promptTime = at
			return true
		}
		return false
	})
	if err != nil || n != 1 {
		t.Fatalf("RemoveTurns = %d, %v; want 1 turn", n, err)
	}
	if want := time.Date(2026, 12, 26, 16, 1, 0, 250e6, time.UTC); !promptTime.Equal(want) {
		t.Errorf("prompt time = %v, want %v", promptTime, want)
	}
	entries, order := readSession(t, path)
	if want := "s sys1 u1 a1 sys2 m2 u3 a3"; order != want {
		t.Errorf("remaining entries = %q, want %q", order, want)
	}
	if p := entries["sys2"].ParentID; p == nil || *p != "a1" {
		t.Errorf("sys2 parent = %v, want a1", p)
	}
	raw, _ := os.ReadFile(path)
	if strings.Contains(string(raw), "hunter2") {
		t.Errorf("the secret is still in the file:\n%s", raw)
	}
	info, _ := os.Stat(path)
	if info.Mode().Perm() != 0o600 {
		t.Errorf("file mode = %v, want 0600", info.Mode().Perm())
	}
	left, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".*"))
	if len(left) > 0 {
		t.Errorf("temporary files left behind: %v", left)
	}
}

func TestRemoveTurnKeepsSummaryAndMovesItsStart(t *testing.T) {
	lines := []string{
		`{"type":"session","version":3,"id":"s","timestamp":"2026-12-26T16:00:00Z","cwd":"/tmp"}`,
		`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-12-26T16:00:01Z","message":{"role":"user","content":"first"}}`,
		`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-12-26T16:00:02Z","message":{"role":"assistant","content":[]}}`,
		`{"type":"message","id":"u2","parentId":"a1","timestamp":"2026-12-26T16:01:00Z","message":{"role":"user","content":"second"}}`,
		`{"type":"message","id":"a2","parentId":"u2","timestamp":"2026-12-26T16:01:01Z","message":{"role":"assistant","content":[]}}`,
		`{"type":"compaction","id":"c","parentId":"a2","timestamp":"2026-12-26T16:01:02Z","summary":"They said first.","firstKeptEntryId":"u1","tokensBefore":9}`,
		`{"type":"context_edit","id":"x","parentId":"c","timestamp":"2026-12-26T16:01:03Z","targetId":"a1","replacement":"first, edited"}`,
	}

	path := writeSession(t, lines...)
	if _, err := agent.RemoveTurns(path, promptIs("first")); err != nil {
		t.Fatal(err)
	}
	entries, order := readSession(t, path)
	if want := "s u2 a2 c"; order != want {
		t.Errorf("remaining entries = %q, want %q", order, want)
	}
	if entries["u2"].ParentID != nil {
		t.Errorf("u2 parent = %v, want none", *entries["u2"].ParentID)
	}
	if got := entries["c"].KeptFrom; got != "u2" {
		t.Errorf("the summary's first kept entry = %q, want u2", got)
	}
	found, err := agent.FindInFile(path, []string{"first"})
	if err != nil || !found.Summary || found.Steps {
		t.Errorf("FindInFile = %+v, %v; want only the summary", found, err)
	}

	// With nothing left before the summary, it names itself.
	if _, err := agent.RemoveTurns(path, promptIs("second")); err != nil {
		t.Fatal(err)
	}
	entries, order = readSession(t, path)
	if order != "s c" || entries["c"].KeptFrom != "c" || entries["c"].ParentID != nil {
		t.Errorf("entries = %q, summary = %+v; want only the summary, naming itself", order, entries["c"])
	}
}

func TestRemoveTurnsLeavesOtherFilesAlone(t *testing.T) {
	path := writeSession(t, `{"type":"session","id":"s"}`, `{"type":"message","id":"u1","parentId":null,"message":{"role":"user","content":"hello"}}`)
	before, _ := os.ReadFile(path)
	if n, err := agent.RemoveTurns(path, promptIs("something else")); n != 0 || err != nil {
		t.Fatalf("RemoveTurns = %d, %v; want nothing removed", n, err)
	}
	after, _ := os.ReadFile(path)
	if string(before) != string(after) {
		t.Errorf("file changed:\n%s", after)
	}
	if n, err := agent.RemoveTurns(filepath.Join(t.TempDir(), "missing.jsonl"), promptIs("hello")); n != 0 || err != nil {
		t.Errorf("missing file: %d, %v; want no error", n, err)
	}

	odd := writeSession(t, `{"type":"message","id":"u1","message":{"role":"user","content":"hello"}}`, `{"type":"message","id":7}`)
	if _, err := agent.RemoveTurns(odd, promptIs("hello")); err == nil {
		t.Error("a file with an entry that is not understood must not be rewritten")
	}
}

func TestRemoveTurnDropsLineCutShortByCrash(t *testing.T) {
	path := writeSession(t,
		`{"type":"message","id":"u1","parentId":null,"message":{"role":"user","content":"hello"}}`,
		`{"type":"message","id":"a1","parentId":"u1","message":{"role":"assistant","content":[{"type":"text","te`)
	if n, err := agent.RemoveTurns(path, promptIs("hello")); n != 1 || err != nil {
		t.Fatalf("RemoveTurns = %d, %v; want 1 turn", n, err)
	}
	if raw, _ := os.ReadFile(path); len(raw) != 0 {
		t.Errorf("file still holds %q", raw)
	}
}
