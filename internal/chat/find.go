package chat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/bowmanjd/attache/internal/agent"
	"github.com/bowmanjd/attache/internal/config"
)

const (
	minFindLength = 4
	findTimeout   = 20 * time.Second
)

// FoundText is a chat or file that contains a text.
type FoundText struct {
	// ConversationID and Title are empty for a file, and for a chat the Member cannot open.
	ConversationID string
	Title          string
	// Places tells where in a chat the text is.
	Places []string
	// Path is set for a file.
	Path string
}

// FindResult never contains the text that was looked for.
type FindResult struct {
	Found []FoundText
	// Incomplete is true when some files could not be read or time ran out.
	Incomplete bool
}

// CheckFindText reports whether text is long enough to look for.
func CheckFindText(text string) error {
	if len(strings.TrimSpace(text)) < minFindLength {
		return fmt.Errorf("%w: the text to look for must have at least %d characters", ErrInvalidInput, minFindLength)
	}
	return nil
}

// FindText looks for an exact text in every chat, in what the agent remembers of
// them, and in the files the agent can write. Chats that the Member cannot open are
// reported without their title.
func (s *Service) FindText(ctx context.Context, memberID, text string) (FindResult, error) {
	if err := CheckFindText(text); err != nil {
		return FindResult{}, err
	}
	text = strings.TrimSpace(text)
	ctx, cancel := context.WithTimeout(ctx, findTimeout)
	defer cancel()

	var result FindResult
	places := make(map[string][]string) // Conversation ID to places
	var order []string
	add := func(conversationID, place string) {
		if _, ok := places[conversationID]; !ok {
			order = append(order, conversationID)
		}
		places[conversationID] = append(places[conversationID], place)
	}

	matches, err := s.store.FindExactText(ctx, text)
	if err != nil {
		return FindResult{}, err
	}
	for _, m := range matches {
		if m.Title {
			add(m.ConversationID, "the title")
		}
		if m.Messages == 1 {
			add(m.ConversationID, "1 message")
		} else if m.Messages > 1 {
			add(m.ConversationID, fmt.Sprintf("%d messages", m.Messages))
		}
		if m.VoiceResult {
			add(m.ConversationID, "the result of a voice request")
		}
	}

	forms := writtenForms(text)
	owners, err := s.store.ConversationIDsByAgentFile(ctx)
	if err != nil {
		return FindResult{}, err
	}
	maps.Copy(owners, agent.WorkerSessionOwners(s.cfg.WorkerSessionsDir()))
	var files []FoundText
	agentFiles, err := filepath.Glob(filepath.Join(s.cfg.SessionsDir(), "*"))
	if err != nil {
		return FindResult{}, err
	}
	for path := range owners {
		if !slices.Contains(agentFiles, path) {
			agentFiles = append(agentFiles, path)
		}
	}
	slices.Sort(agentFiles)
	for _, path := range agentFiles {
		if ctx.Err() != nil {
			break
		}
		match, err := agent.FindInFile(path, forms)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			result.Incomplete = true
		}
		id, known := owners[path]
		if !known {
			if match.Steps || match.Summary {
				files = append(files, FoundText{Path: path})
			}
			continue
		}
		if match.Steps {
			add(id, "Atty's record of the chat, including its steps")
		}
		if match.Summary {
			add(id, "Atty's summary of earlier messages")
		}
	}

	// A transcript repeats the messages that were already reported.
	reported := make(map[string]bool)
	for _, id := range order {
		found := FoundText{Places: places[id]}
		if conv, err := s.store.GetConversation(ctx, id); err == nil {
			reported[s.transcript.Path(conv)] = true
		}
		if conv, err := s.GetConversation(ctx, memberID, id); err == nil {
			found.ConversationID, found.Title = conv.ID, conv.Title
		}
		result.Found = append(result.Found, found)
	}
	result.Found = append(result.Found, files...)

	seen := make(map[string]bool)
	for _, root := range s.findRoots() {
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil {
				if !errors.Is(err, os.ErrNotExist) {
					result.Incomplete = true
				}
				return nil
			}
			if !entry.Type().IsRegular() || seen[path] || reported[path] {
				return nil
			}
			seen[path] = true
			has, err := fileContains(path, forms)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				result.Incomplete = true
			}
			if has {
				result.Found = append(result.Found, FoundText{Path: path})
			}
			return nil
		})
		if err != nil {
			break
		}
	}
	if ctx.Err() != nil {
		result.Incomplete = true
	}
	return result, nil
}

// findRoots lists the directories that hold transcripts, or that the agent's scripts and workers can write.
func (s *Service) findRoots() []string {
	templates := append([]string{s.cfg.Transcripts.HouseholdDir, s.cfg.Transcripts.MemberDirTemplate}, s.cfg.Sandbox.WritablePaths...)
	roots := []string{s.cfg.WorkerTasksDir()}
	for _, tmpl := range templates {
		if tmpl = strings.TrimSpace(tmpl); tmpl == "" {
			continue
		}
		if !strings.Contains(tmpl, "{member}") {
			roots = append(roots, filepath.Clean(tmpl))
			continue
		}
		for _, name := range s.KnownMemberNames() {
			roots = append(roots, filepath.Clean(config.ExpandMemberPath(tmpl, name)))
		}
	}
	return roots
}

// writtenForms returns text as it is and as it appears inside JSON.
func writtenForms(text string) []string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(text); err != nil {
		return []string{text}
	}
	escaped := strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(b.String()), `"`), `"`)
	if escaped == text {
		return []string{text}
	}
	return []string{text, escaped}
}

func fileContains(path string, forms []string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()

	overlap := 0
	for _, form := range forms {
		overlap = max(overlap, len(form)-1)
	}
	buf := make([]byte, overlap+1<<20)
	kept := 0 // bytes from the previous read, in case the text spans two reads
	for {
		n, err := io.ReadFull(f, buf[kept:])
		chunk := buf[:kept+n]
		for _, form := range forms {
			if bytes.Contains(chunk, []byte(form)) {
				return true, nil
			}
		}
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		kept = copy(buf, chunk[max(0, len(chunk)-overlap):])
	}
}
