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

	"github.com/bowmanjd/attache/internal/agent"
	"github.com/bowmanjd/attache/internal/history"
	"github.com/bowmanjd/attache/internal/store"
)

// maxShownRunes is how much of each tool input or result is printed without --full.
const maxShownRunes = 1500

func runShow(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("show", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: attache show [flags] [conversation ID | web address | voice task ID | Home Assistant conversation ID | worker task ID]")
		fmt.Fprintln(stderr, "Without a conversation, lists recent ones.")
		fs.PrintDefaults()
	}
	configPath := fs.String("config", "", "path to JSON configuration file (default: ATTACHE_CONFIG)")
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

	if agent.IsWorkerTaskID(target) {
		cfg, err := localConfig(*configPath, *stateDir)
		if err != nil {
			return err
		}
		shown, err := loadWorkerTask(cfg.WorkerSessionsDir(), target)
		if err != nil {
			return err
		}
		return writeShown(stdout, shown, *asJSON, *full)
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
	conv, err = history.Find(ctx, st, target)
	if errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("no Conversation matches %q; run attache show without one to list recent Conversations", target)
	}
	if err != nil {
		return err
	}

	shown, err := history.Load(ctx, st, conv)
	if err != nil {
		return err
	}
	return writeShown(stdout, shown, *asJSON, *full)
}

func writeShown(w io.Writer, shown history.History, asJSON, full bool) error {
	if asJSON {
		return json.NewEncoder(w).Encode(shown)
	}
	printHistory(w, shown, full)
	return nil
}

// loadWorkerTask presents what a worker did in the form of a Conversation.
func loadWorkerTask(dir, taskID string) (history.History, error) {
	rec, err := agent.LoadWorkerRecord(dir, taskID)
	if errors.Is(err, os.ErrNotExist) {
		return history.History{}, fmt.Errorf("there is no worker task %s", taskID)
	}
	if err != nil {
		return history.History{}, err
	}
	path := agent.WorkerSessionFile(dir, taskID)
	shown := history.History{Conversation: store.Conversation{
		ID: taskID, Title: fmt.Sprintf("%s worker for %s", rec.Profile, rec.ConversationID),
		Owner: rec.Owner, Origin: "worker", AgentFilePath: &path,
	}}
	if len(rec.Runs) > 0 {
		shown.Conversation.CreatedAt = rec.Runs[0].Format(time.RFC3339)
		shown.Conversation.UpdatedAt = rec.Runs[len(rec.Runs)-1].Format(time.RFC3339)
	}
	steps, err := agent.ReadWorkerSteps(path)
	if err != nil {
		shown.StepsError = err.Error()
	}
	for i := range steps {
		shown.Entries = append(shown.Entries, history.Entry{Step: &steps[i]})
	}
	return shown, nil
}

func openStoreReadOnly(configPath, stateDir string) (*store.Store, error) {
	cfg, err := localConfig(configPath, stateDir)
	if err != nil {
		return nil, err
	}
	st, err := store.OpenReadOnly(cfg.DBPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("no database at %s; set ATTACHE_CONFIG, --config or --state-dir", cfg.DBPath())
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

func printHistory(w io.Writer, shown history.History, full bool) {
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

	format := history.Format{MaxTool: maxShownRunes, MoreHint: "; use --full"}
	if full {
		format.MaxTool = 0
	}
	for _, entry := range shown.Entries {
		format.Write(w, entry)
	}
}
