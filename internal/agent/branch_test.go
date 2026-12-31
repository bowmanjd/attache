package agent_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bowmanjd/attache/internal/agent"
)

func TestCopyTurnsStopsAtPromptAndLeavesOutSystemPrompt(t *testing.T) {
	const at = `"timestamp":"2026-01-02T03:04:05.678Z"`
	path := writeSession(t,
		`{"type":"session","version":3,"id":"s1",`+at+`,"cwd":"/work"}`,
		`{"type":"model_change","id":"m1","parentId":null,`+at+`,"provider":"local","modelId":"smart"}`,
		`{"type":"message","id":"sys1","parentId":"m1",`+at+`,"message":{"role":"system","content":"private to the owner"}}`,
		`{"type":"message","id":"u1","parentId":"sys1",`+at+`,"message":{"role":"user","content":"one"}}`,
		`{"type":"message","id":"a1","parentId":"u1",`+at+`,"message":{"role":"assistant","content":"1"}}`,
		`{"type":"message","id":"old","parentId":"a1",`+at+`,"message":{"role":"user","content":"left behind"}}`,
		`{"type":"message","id":"u2","parentId":"a1",`+at+`,"message":{"role":"user","content":"two"}}`,
		`{"type":"message","id":"a2","parentId":"u2",`+at+`,"message":{"role":"assistant","content":"2"}}`,
		`{"type":"compaction","id":"c1","parentId":"a2",`+at+`,"summary":"so far","firstKeptEntryId":"sys1","tokensBefore":9}`,
		`{"type":"message","id":"u3","parentId":"c1",`+at+`,"message":{"role":"user","content":"three"}}`,
	)
	before, _ := os.ReadFile(path)

	copied, err := agent.CopyTurns(path, func(_ time.Time, prompt string) bool { return prompt != "three" })
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(copied) != filepath.Dir(path) || copied == path {
		t.Errorf("copy is at %s", copied)
	}
	entries, order := readSession(t, copied)
	fields := strings.Fields(order)
	if fields[0] == "s1" || strings.Join(fields[1:], " ") != "m1 u1 a1 u2 a2 c1" {
		t.Errorf("entries = %s", order)
	}
	if kept := entries["c1"].KeptFrom; kept != "u1" {
		t.Errorf("the summary's first kept entry = %q", kept)
	}
	if after, _ := os.ReadFile(path); string(after) != string(before) {
		t.Error("the original file changed")
	}
}
