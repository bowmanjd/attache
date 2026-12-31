package agent

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// CopyTurns writes a new conversation file next to an existing one, with the turns
// up to the first prompt for which keep returns false. The saved system prompt is
// left out, because it was written for the owner of the existing conversation. The
// agent saves a new one when the copy is first used.
func CopyTurns(conversationFilePath string, keep func(at time.Time, prompt string) bool) (string, error) {
	info, err := os.Stat(conversationFilePath)
	if err != nil {
		return "", err
	}
	entries, err := readFileEntries(conversationFilePath)
	if err != nil {
		return "", err
	}
	if len(entries) == 0 || entries[0].kind != "session" {
		return "", fmt.Errorf("%s does not start with a session entry", filepath.Base(conversationFilePath))
	}

	now := time.Now().UTC()
	id := newSessionID()
	header := entries[0]
	header.raw, err = withFields(header.raw, map[string]any{
		"id": id, "timestamp": now.Format("2006-01-02T15:04:05.000Z"),
	})
	if err != nil {
		return "", err
	}

	copied := []fileEntry{header}
	parents := make(map[string]string)
	removed := make(map[string]string)
	for _, e := range activeEntries(entries) {
		if e.role == "user" && !keep(e.at, e.prompt) {
			break
		}
		copied = append(copied, e)
		parents[e.id] = e.parent
		if e.role == "system" {
			ancestor := e.parent
			if a, gone := removed[ancestor]; gone {
				ancestor = a
			}
			removed[e.id] = ancestor
		}
	}
	content, err := withoutEntries(copied, parents, removed)
	if err != nil {
		return "", err
	}
	name := strings.NewReplacer(":", "-", ".", "-").Replace(now.Format("2006-01-02T15:04:05.000Z")) + "_" + id + ".jsonl"
	path := filepath.Join(filepath.Dir(conversationFilePath), name)
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("%s already exists", name)
	}
	return path, replaceFile(path, content, info.Mode().Perm())
}

// activeEntries returns the entries from the first one to the latest one, without
// those that the agent left behind when it went back to an earlier entry.
func activeEntries(entries []fileEntry) []fileEntry {
	byID := make(map[string]fileEntry, len(entries))
	latest := ""
	for _, e := range entries {
		if e.id != "" {
			byID[e.id] = e
			latest = e.id
		}
	}
	var active []fileEntry
	for id := latest; id != ""; {
		e, ok := byID[id]
		if !ok {
			break
		}
		delete(byID, id)
		active = append(active, e)
		id = e.parent
	}
	slices.Reverse(active)
	return active
}

func newSessionID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}
