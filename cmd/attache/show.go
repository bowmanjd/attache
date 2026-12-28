package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"
	"unicode/utf8"

	"github.com/bowmanjd/attache/internal/agent"
	"github.com/bowmanjd/attache/internal/config"
	"github.com/bowmanjd/attache/internal/store"
)

// maxShownRunes is how much of each tool input or result is printed without --full.
const maxShownRunes = 1500

// historyEntry is either a Message or an agent step.
type historyEntry struct {
	Message *store.Message `json:"message,omitempty"`
	Step    *agent.Step    `json:"step,omitempty"`
}

type shownConversation struct {
	Conversation  store.Conversation   `json:"conversation"`
	VoiceBindings []store.VoiceBinding `json:"voice_bindings"`
	StepsError    string               `json:"steps_error,omitempty"`
	History       []historyEntry       `json:"history"`
}

func runShow(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("show", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: attache show [flags] [conversation ID | web address | voice task ID | Home Assistant conversation ID]")
		fmt.Fprintln(stderr, "Without a conversation, lists recent ones.")
		fs.PrintDefaults()
	}
	configPath := fs.String("config", "", "path to JSON configuration file")
	stateDir := fs.String("state-dir", "", "override state directory containing attache.db")
	last := fs.Bool("last", false, "show the most recently updated Conversation")
	limit := fs.Int("limit", 20, "maximum Conversations to list")
	full := fs.Bool("full", false, "print long tool inputs and results whole")
	asJSON := fs.Bool("json", false, "output JSON")

	// The flag package stops at the first plain argument, so parse again after it.
	var target string
	for rest := args; ; {
		if err := fs.Parse(rest); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil
			}
			return err
		}
		if fs.NArg() == 0 {
			break
		}
		if target != "" {
			return errors.New("show takes one conversation")
		}
		target = strings.TrimSpace(fs.Arg(0))
		rest = fs.Args()[1:]
	}
	if *last && target != "" {
		return errors.New("use either --last or a conversation, not both")
	}
	if *limit <= 0 {
		return errors.New("--limit must be positive")
	}

	st, err := openStoreReadOnly(*configPath, *stateDir)
	if err != nil {
		return err
	}
	defer st.Close()
	ctx := context.Background()

	if target == "" && !*last {
		return listRecent(ctx, st, *limit, *asJSON, stdout)
	}

	var conv store.Conversation
	if *last {
		recent, err := st.ListRecentConversations(ctx, 1)
		if err != nil {
			return err
		}
		if len(recent) == 0 {
			return errors.New("there are no Conversations yet")
		}
		target = recent[0].ID
	}
	conv, err = findConversation(ctx, st, target)
	if err != nil {
		return err
	}

	shown, err := loadHistory(ctx, st, conv)
	if err != nil {
		return err
	}
	if *asJSON {
		return json.NewEncoder(stdout).Encode(shown)
	}
	printHistory(stdout, shown, *full)
	return nil
}

func openStoreReadOnly(configPath, stateDir string) (*store.Store, error) {
	cfg := config.Default()
	if strings.TrimSpace(configPath) != "" {
		var err error
		if cfg, err = config.Load(configPath); err != nil {
			return nil, err
		}
	}
	if strings.TrimSpace(stateDir) != "" {
		cfg.StateDir = strings.TrimSpace(stateDir)
	}
	st, err := store.OpenReadOnly(cfg.DBPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("no database at %s; set --state-dir or --config", cfg.DBPath())
	}
	return st, err
}

func listRecent(ctx context.Context, st *store.Store, limit int, asJSON bool, stdout io.Writer) error {
	convs, err := st.ListRecentConversations(ctx, limit)
	if err != nil {
		return err
	}
	if asJSON {
		return json.NewEncoder(stdout).Encode(map[string]any{"conversations": convs})
	}
	tw := tabwriter.NewWriter(stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tUPDATED\tORIGIN\tOWNER\tTITLE")
	for _, c := range convs {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", c.ID, c.UpdatedAt, c.Origin, c.Owner, c.Title)
	}
	return tw.Flush()
}

func findConversation(ctx context.Context, st *store.Store, target string) (store.Conversation, error) {
	id := target
	if _, after, ok := strings.Cut(target, "/c/"); ok {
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
	return store.Conversation{}, fmt.Errorf("no Conversation matches %q; run attache show without one to list recent Conversations", target)
}

func loadHistory(ctx context.Context, st *store.Store, conv store.Conversation) (shownConversation, error) {
	shown := shownConversation{Conversation: conv}
	msgs, err := st.ListAllMessages(ctx, conv.ID)
	if err != nil {
		return shown, err
	}
	if shown.VoiceBindings, err = st.ListVoiceBindings(ctx, conv.ID); err != nil {
		return shown, err
	}
	var steps []agent.Step
	if conv.AgentFilePath != nil && *conv.AgentFilePath != "" {
		if steps, err = agent.ReadAllSteps(*conv.AgentFilePath); err != nil {
			shown.StepsError = err.Error()
		}
	}
	shown.History = mergeHistory(msgs, steps)
	return shown, nil
}

// mergeHistory puts steps between the Messages they belong with.
func mergeHistory(msgs []store.Message, steps []agent.Step) []historyEntry {
	history := make([]historyEntry, 0, len(msgs)+len(steps))
	next := 0
	for i := range msgs {
		at := parseTime(msgs[i].CreatedAt)
		if msgs[i].SenderKind == "agent" {
			// Message times have no fractions of a second, so an answer can look
			// older than the steps that led to it.
			at = at.Add(time.Second)
		}
		for next < len(steps) && parseTime(steps[next].Timestamp).Before(at) {
			history = append(history, historyEntry{Step: &steps[next]})
			next++
		}
		history = append(history, historyEntry{Message: &msgs[i]})
	}
	for ; next < len(steps); next++ {
		history = append(history, historyEntry{Step: &steps[next]})
	}
	return history
}

func parseTime(s string) time.Time {
	t, _ := time.Parse(time.RFC3339, s)
	return t
}

func printHistory(w io.Writer, shown shownConversation, full bool) {
	conv := shown.Conversation
	fmt.Fprintf(w, "Conversation: %s\n", conv.ID)
	fmt.Fprintf(w, "Title: %s\n", conv.Title)
	fmt.Fprintf(w, "Owner: %s\n", conv.Owner)
	fmt.Fprintf(w, "Origin: %s\n", conv.Origin)
	fmt.Fprintf(w, "Created: %s\n", conv.CreatedAt)
	fmt.Fprintf(w, "Updated: %s\n", conv.UpdatedAt)
	if conv.VoiceSatelliteID != nil {
		fmt.Fprintf(w, "Satellite: %s\n", *conv.VoiceSatelliteID)
	}
	for _, vb := range shown.VoiceBindings {
		fmt.Fprintf(w, "Home Assistant conversation: %s (last used %s)\n", vb.HAConversationID, vb.UpdatedAt)
	}
	if conv.AgentFilePath != nil {
		fmt.Fprintf(w, "Agent session file: %s\n", *conv.AgentFilePath)
	}
	if shown.StepsError != "" {
		fmt.Fprintf(w, "Thinking and tool calls are missing: %s\n", shown.StepsError)
	}

	for _, entry := range shown.History {
		if m := entry.Message; m != nil {
			fmt.Fprintf(w, "\n=== %s %s", m.CreatedAt, m.SenderDisplayName)
			if !m.SentToAgent {
				fmt.Fprint(w, " (not sent to the agent)")
			}
			fmt.Fprintf(w, "\n%s\n", strings.TrimRight(m.BodyMarkdown, "\n"))
			for _, att := range m.Attachments {
				fmt.Fprintf(w, "[attachment %s, %s, %d bytes]\n", att.ID, att.MimeType, att.SizeBytes)
			}
			continue
		}
		printStep(w, *entry.Step, full)
	}
}

func printStep(w io.Writer, step agent.Step, full bool) {
	if step.Kind != agent.StepToolCall {
		fmt.Fprintf(w, "\n--- %s %s\n%s\n", step.Timestamp, step.Kind, step.Text)
		return
	}
	fmt.Fprintf(w, "\n--- %s tool: %s\n", step.Timestamp, step.ToolName)
	if step.Input != nil {
		var input strings.Builder
		enc := json.NewEncoder(&input)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(step.Input); err == nil {
			fmt.Fprintf(w, "input: %s\n", shorten(strings.TrimSpace(input.String()), full))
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
	fmt.Fprintf(w, "%s: %s\n", label, shorten(output, full))
}

func shorten(s string, full bool) string {
	extra := utf8.RuneCountInString(s) - maxShownRunes
	if full || extra <= 0 {
		return s
	}
	return fmt.Sprintf("%s\n[%d more characters; use --full]", string([]rune(s)[:maxShownRunes]), extra)
}
