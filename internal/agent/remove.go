package agent

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type fileEntry struct {
	raw      []byte
	kind     string
	id       string
	parent   string
	target   string
	keptFrom string
	role     string
	prompt   string
	at       time.Time
}

// RemoveTurns deletes turns from a conversation file, so the agent no longer knows
// of them. belongs is called with the time and text of each prompt. When it returns
// true, the prompt is deleted with everything the agent did in response. Summaries
// of earlier messages are kept. No agent process may be using the file.
func RemoveTurns(conversationFilePath string, belongs func(at time.Time, prompt string) bool) (int, error) {
	info, err := os.Stat(conversationFilePath)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	// Lines cut short by a crash are dropped, because nothing can read them.
	entries, err := readFileEntries(conversationFilePath)
	if err != nil {
		return 0, err
	}

	count := 0
	inTurn := make(map[string]bool)      // entry ID to whether its turn is being removed
	newParent := make(map[string]string) // removed entry ID to its closest remaining ancestor
	parents := make(map[string]string)
	for _, e := range entries {
		if e.id == "" {
			continue
		}
		parents[e.id] = e.parent
		remove := inTurn[e.parent]
		if e.role == "user" {
			if remove = belongs(e.at, e.prompt); remove {
				count++
			}
		}
		inTurn[e.id] = remove
		_, targetGone := newParent[e.target]
		if (remove && e.holdsTurnContent()) || (e.target != "" && targetGone) {
			ancestor := e.parent
			if a, gone := newParent[ancestor]; gone {
				ancestor = a
			}
			newParent[e.id] = ancestor
		}
	}
	if count == 0 {
		return 0, nil
	}

	content, err := withoutEntries(entries, parents, newParent)
	if err != nil {
		return 0, err
	}
	return count, replaceFile(conversationFilePath, content, info.Mode().Perm())
}

// withoutEntries writes entries as a file, leaving out the removed ones. removed
// maps the ID of each such entry to its closest remaining ancestor.
func withoutEntries(entries []fileEntry, parents, removed map[string]string) ([]byte, error) {
	var out bytes.Buffer
	for _, e := range entries {
		if _, gone := removed[e.id]; gone && e.id != "" {
			continue
		}
		changes := make(map[string]any)
		if ancestor, gone := removed[e.parent]; gone && e.parent != "" {
			changes["parentId"] = nil
			if ancestor != "" {
				changes["parentId"] = ancestor
			}
		}
		if _, gone := removed[e.keptFrom]; gone && e.keptFrom != "" {
			changes["firstKeptEntryId"] = firstRemaining(e, parents, removed)
		}
		line, err := withFields(e.raw, changes)
		if err != nil {
			return nil, err
		}
		out.Write(line)
		out.WriteByte('\n')
	}
	return out.Bytes(), nil
}

// holdsTurnContent is false for entries that record settings, which later turns
// need, and for summaries.
func (e fileEntry) holdsTurnContent() bool {
	switch e.kind {
	case "message":
		// System messages carry the prompt and the available tools.
		return e.role != "system"
	case "custom", "custom_message", "context_edit", "label":
		return true
	}
	return false
}

// firstRemaining finds the entry that a summary should now name as the first one it
// did not summarize. A summary that names itself has no earlier messages after it.
func firstRemaining(summary fileEntry, parents, removed map[string]string) string {
	first := summary.id
	for id := summary.parent; id != "" && id != summary.keptFrom; id = parents[id] {
		if _, gone := removed[id]; !gone {
			first = id
		}
	}
	return first
}

func readFileEntries(path string) ([]fileEntry, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var entries []fileEntry
	reader := bufio.NewReaderSize(f, 256*1024)
	for {
		line, readErr := reader.ReadBytes('\n')
		if raw := bytes.TrimSpace(line); json.Valid(raw) {
			var parsed struct {
				Type     string       `json:"type"`
				ID       string       `json:"id"`
				ParentID *string      `json:"parentId"`
				Time     time.Time    `json:"timestamp"`
				TargetID string       `json:"targetId"`
				KeptFrom string       `json:"firstKeptEntryId"`
				Message  jsonlMessage `json:"message"`
			}
			if err := json.Unmarshal(raw, &parsed); err != nil {
				return nil, fmt.Errorf("unexpected entry in %s: %w", filepath.Base(path), err)
			}
			e := fileEntry{raw: raw, kind: parsed.Type, at: parsed.Time}
			if parsed.Type != "session" {
				e.id, e.target, e.keptFrom = parsed.ID, parsed.TargetID, parsed.KeptFrom
				if parsed.ParentID != nil {
					e.parent = *parsed.ParentID
				}
			}
			if parsed.Type == "message" {
				e.role = parsed.Message.Role
				if e.role == "user" {
					e.prompt = extractContentText(parsed.Message.Content)
				}
			}
			entries = append(entries, e)
		}
		if errors.Is(readErr, io.EOF) {
			return entries, nil
		}
		if readErr != nil {
			return nil, readErr
		}
	}
}

func withFields(raw []byte, changes map[string]any) ([]byte, error) {
	if len(changes) == 0 {
		return raw, nil
	}
	fields := make(map[string]json.RawMessage)
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	for name, value := range changes {
		encoded, err := json.Marshal(value)
		if err != nil {
			return nil, err
		}
		fields[name] = encoded
	}
	return json.Marshal(fields)
}

func replaceFile(path string, content []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".attache-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	if _, err := tmp.Write(content); err != nil {
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// FileMatch tells which parts of a conversation file contain a text.
type FileMatch struct {
	Steps   bool // prompts, replies, thinking, tool calls or tool results
	Summary bool // a summary of earlier messages
}

// FindInFile looks for any of the given texts in a conversation file. The file is
// JSON, so include each text in its JSON-escaped form too.
func FindInFile(conversationFilePath string, texts []string) (FileMatch, error) {
	var found FileMatch
	f, err := os.Open(conversationFilePath)
	if err != nil {
		return found, err
	}
	defer f.Close()
	reader := bufio.NewReaderSize(f, 256*1024)
	for {
		line, readErr := reader.ReadString('\n')
		for _, text := range texts {
			if !strings.Contains(line, text) {
				continue
			}
			var entry struct {
				Type string `json:"type"`
			}
			_ = json.Unmarshal([]byte(line), &entry)
			if entry.Type == "compaction" || entry.Type == "branch_summary" {
				found.Summary = true
			} else {
				found.Steps = true
			}
			break
		}
		if errors.Is(readErr, io.EOF) {
			return found, nil
		}
		if readErr != nil {
			return found, readErr
		}
	}
}
