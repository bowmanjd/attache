// Package history reads past Conversations, including the agent's thinking and
// tool calls. It has no access checks: it can read every Member's Conversations.
package history

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bowmanjd/attache/internal/agent"
	"github.com/bowmanjd/attache/internal/store"
)

// Entry is either a Message or an agent step.
type Entry struct {
	Message *store.Message `json:"message,omitempty"`
	Step    *agent.Step    `json:"step,omitempty"`
}

// History is a Conversation with everything that happened in it, oldest first.
type History struct {
	Conversation  store.Conversation   `json:"conversation"`
	VoiceBindings []store.VoiceBinding `json:"voice_bindings"`
	StepsError    string               `json:"steps_error,omitempty"`
	Entries       []Entry              `json:"history"`
}

// Find accepts a Conversation ID, its web address, a voice task ID, or a Home
// Assistant conversation ID. It returns store.ErrNotFound when nothing matches.
func Find(ctx context.Context, st *store.Store, target string) (store.Conversation, error) {
	id := strings.TrimSpace(target)
	if _, after, ok := strings.Cut(id, "/c/"); ok {
		id = after
		if end := strings.IndexAny(id, "/?#"); end >= 0 {
			id = id[:end]
		}
	}
	conv, err := st.GetConversation(ctx, id)
	if !errors.Is(err, store.ErrNotFound) {
		return conv, err
	}
	if task, err := st.GetVoiceTask(ctx, id); err == nil {
		return st.GetConversation(ctx, task.ConversationID)
	} else if !errors.Is(err, store.ErrNotFound) {
		return store.Conversation{}, err
	}
	if binding, err := st.GetVoiceBinding(ctx, id); err == nil {
		return st.GetConversation(ctx, binding.ConversationID)
	} else if !errors.Is(err, store.ErrNotFound) {
		return store.Conversation{}, err
	}
	return store.Conversation{}, store.ErrNotFound
}

// Load reads a Conversation's Messages and steps. An unreadable agent session
// file is reported in StepsError, not as an error.
func Load(ctx context.Context, st *store.Store, conv store.Conversation) (History, error) {
	h := History{Conversation: conv}
	msgs, err := st.ListAllMessages(ctx, conv.ID)
	if err != nil {
		return h, err
	}
	if h.VoiceBindings, err = st.ListVoiceBindings(ctx, conv.ID); err != nil {
		return h, err
	}
	var steps []agent.Step
	if conv.AgentFilePath != nil && *conv.AgentFilePath != "" {
		if steps, err = agent.ReadAllSteps(*conv.AgentFilePath); err != nil {
			h.StepsError = err.Error()
		}
	}
	h.Entries = merge(msgs, steps)
	return h, nil
}

// merge puts steps between the Messages they belong with.
func merge(msgs []store.Message, steps []agent.Step) []Entry {
	entries := make([]Entry, 0, len(msgs)+len(steps))
	next := 0
	for i := range msgs {
		at := parseTime(msgs[i].CreatedAt)
		if msgs[i].SenderKind == "agent" {
			// Message times have no fractions of a second, so an answer can look
			// older than the steps that led to it.
			at = at.Add(time.Second)
		}
		for next < len(steps) && parseTime(steps[next].Timestamp).Before(at) {
			entries = append(entries, Entry{Step: &steps[next]})
			next++
		}
		entries = append(entries, Entry{Message: &msgs[i]})
	}
	for ; next < len(steps); next++ {
		entries = append(entries, Entry{Step: &steps[next]})
	}
	return entries
}

func parseTime(s string) time.Time {
	t, _ := time.Parse(time.RFC3339, s)
	return t
}

// Format controls how entries are written as text. Zero limits mean no limit.
type Format struct {
	MaxText  int                 // characters of each Message or thinking step
	MaxTool  int                 // characters of each tool input or result
	MoreHint string              // added to the note on shortened text
	Time     func(string) string // nil leaves times as saved
}

func (f Format) Write(w io.Writer, e Entry) {
	at := f.Time
	if at == nil {
		at = func(s string) string { return s }
	}
	if m := e.Message; m != nil {
		fmt.Fprintf(w, "\n=== %s %s", at(m.CreatedAt), m.SenderDisplayName)
		if !m.SentToAgent {
			fmt.Fprint(w, " (not sent to the agent)")
		}
		fmt.Fprintf(w, "\n%s\n", f.shorten(strings.TrimRight(m.BodyMarkdown, "\n"), f.MaxText))
		for _, att := range m.Attachments {
			fmt.Fprintf(w, "[attachment %s, %s, %d bytes]\n", att.ID, att.MimeType, att.SizeBytes)
		}
		return
	}

	step := e.Step
	if step.Kind != agent.StepToolCall {
		fmt.Fprintf(w, "\n--- %s %s\n%s\n", at(step.Timestamp), step.Kind, f.shorten(step.Text, f.MaxText))
		return
	}
	fmt.Fprintf(w, "\n--- %s tool: %s\n", at(step.Timestamp), step.ToolName)
	if step.Input != nil {
		var input strings.Builder
		enc := json.NewEncoder(&input)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(step.Input); err == nil {
			fmt.Fprintf(w, "input: %s\n", f.shorten(strings.TrimSpace(input.String()), f.MaxTool))
		}
	}
	label := "result"
	if step.IsError {
		label = "error"
	}
	output := strings.TrimRight(step.Output, "\n")
	if output == "" {
		output = "(empty or not finished)"
	}
	fmt.Fprintf(w, "%s: %s\n", label, f.shorten(output, f.MaxTool))
}

func (f Format) shorten(s string, limit int) string {
	extra := utf8.RuneCountInString(s) - limit
	if limit <= 0 || extra <= 0 {
		return s
	}
	return fmt.Sprintf("%s\n[%d more characters%s]", string([]rune(s)[:limit]), extra, f.MoreHint)
}
