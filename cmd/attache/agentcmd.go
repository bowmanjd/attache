package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/bowmanjd/attache/internal/history"
	"github.com/bowmanjd/attache/internal/localsocket"
	"github.com/bowmanjd/attache/internal/research"
)

const historyUsage = `usage:
  attache history search [WORDS]   find past conversations, or list the most recent
  attache history read ID          read one; ID may also be its web address
`

const researchUsage = `usage:
  attache research start --title TITLE TASK   start research in a conversation of its own
  attache research check [ID]                 list recent tasks, or show one with its result
  attache research cancel [ID]                cancel the newest running task, or a particular one

Use - as the task to read it from standard input.
`

func runHistory(args []string, stdout, stderr io.Writer) error {
	action, args := splitAction(args)
	fs := newCommandFlags("history", historyUsage, stderr)
	var body any
	switch action {
	case "search":
		req := history.SearchRequest{}
		fs.StringVar(&req.From, "from", "", "first day to include, as YYYY-MM-DD")
		fs.StringVar(&req.To, "to", "", "last day to include, as YYYY-MM-DD")
		fs.IntVar(&req.Limit, "limit", 0, "most conversations to show (default 10, at most 50)")
		words, err := parseAnywhere(fs, args)
		if err != nil {
			return ignoreHelp(err)
		}
		req.Words = strings.Join(words, " ")
		body = req
	case "read":
		req := history.ReadRequest{}
		fs.BoolVar(&req.IncludeSteps, "steps", false, "also show thinking and tool calls")
		fs.IntVar(&req.StartAt, "start", 0, "where to continue in a long conversation")
		words, err := parseAnywhere(fs, args)
		if err != nil {
			return ignoreHelp(err)
		}
		if len(words) != 1 {
			return errors.New("give one conversation\n" + historyUsage)
		}
		req.ID = words[0]
		body = req
	default:
		return wrongAction(action, historyUsage, stdout)
	}
	text, err := callAttache("/history/"+action, "", body)
	if err != nil {
		return err
	}
	_, err = stdout.Write(text)
	return err
}

func runResearch(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	action, args := splitAction(args)
	fs := newCommandFlags("research", researchUsage, stderr)
	forName := fs.String("for", "", "person the research is for, or household; only outside a conversation")
	path := "/research/" + action

	switch action {
	case "start":
		req := research.StartRequest{}
		fs.StringVar(&req.Title, "title", "", "short title, shown in the notification")
		fs.BoolVar(&req.ForEveryone, "for-everyone", false, "confirm that research asked for by an unknown speaker is for everyone")
		words, err := parseAnywhere(fs, args)
		if err != nil {
			return ignoreHelp(err)
		}
		if len(words) != 1 {
			return errors.New("give the task as one quoted argument, or - to read it from standard input\n" + researchUsage)
		}
		if req.Task = words[0]; req.Task == "-" {
			raw, err := io.ReadAll(stdin)
			if err != nil {
				return fmt.Errorf("read task: %w", err)
			}
			req.Task = string(raw)
		}
		var res research.StartResponse
		if err := callAttacheJSON(path, *forName, req, &res); err != nil {
			return err
		}
		fmt.Fprintln(stdout, res.Message)
		if !res.Started {
			return &exitError{code: 1}
		}
		fmt.Fprintf(stdout, "id: %s\n", res.ConversationID)
		if res.URL != "" {
			fmt.Fprintf(stdout, "Link: %s\n", res.URL)
		}
		return nil

	case "check", "cancel":
		words, err := parseAnywhere(fs, args)
		if err != nil {
			return ignoreHelp(err)
		}
		if len(words) > 1 {
			return errors.New("give at most one task\n" + researchUsage)
		}
		req := research.TaskRequest{ID: strings.Join(words, "")}
		if action == "cancel" {
			var res research.CancelResponse
			if err := callAttacheJSON(path, *forName, req, &res); err != nil {
				return err
			}
			fmt.Fprintln(stdout, res.Message)
			if !res.Cancelled {
				return &exitError{code: 1}
			}
			return nil
		}
		var res research.CheckResponse
		if err := callAttacheJSON(path, *forName, req, &res); err != nil {
			return err
		}
		printTasks(stdout, res.Tasks)
		return nil

	default:
		return wrongAction(action, researchUsage, stdout)
	}
}

func printTasks(w io.Writer, tasks []research.TaskView) {
	if len(tasks) == 0 {
		fmt.Fprintln(w, "There are no research tasks.")
	}
	for i, t := range tasks {
		if i > 0 {
			fmt.Fprintln(w)
		}
		fmt.Fprintf(w, "Title: %s\nid: %s\nFor: %s\nStatus: %s\nStarted: %s\n", t.Title, t.ID, t.Owner, t.Status, localTime(t.StartedAt))
		if t.EndedAt != "" {
			fmt.Fprintf(w, "Ended: %s\n", localTime(t.EndedAt))
		}
		if t.URL != "" {
			fmt.Fprintf(w, "Link: %s\n", t.URL)
		}
		if t.Result != "" {
			fmt.Fprintf(w, "\nResult:\n%s\n", t.Result)
		}
	}
}

func localTime(s string) string {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return s
	}
	return t.Local().Format("Mon 2006-01-02 15:04")
}

func splitAction(args []string) (string, []string) {
	if len(args) == 0 {
		return "", nil
	}
	return args[0], args[1:]
}

func newCommandFlags(name, usage string, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprint(stderr, usage, "\nOptions:\n")
		fs.PrintDefaults()
	}
	return fs
}

func ignoreHelp(err error) error {
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	return err
}

func wrongAction(action, usage string, stdout io.Writer) error {
	switch action {
	case "help", "-h", "-help", "--help":
		_, err := io.WriteString(stdout, usage)
		return err
	}
	return errors.New("unknown or missing action\n" + usage)
}

// callAttache sends a request through the socket of the Conversation that runs
// this command, or else through the one for scripts, which must say who it is for.
func callAttache(path, forName string, body any) ([]byte, error) {
	socket := strings.TrimSpace(os.Getenv(localsocket.ConversationEnv))
	wait := time.Duration(0)
	if socket == "" {
		var err error
		if socket, err = scriptSocket(); err != nil {
			return nil, err
		}
		wait = socketWait
		if forName != "" {
			path += "?for=" + url.QueryEscape(forName)
		}
	} else if forName != "" {
		return nil, errors.New("leave out --for: inside a conversation, this is for the people in it")
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	resp, err := localsocket.Client(socket, wait).Post("http://attache"+path, "application/json", bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("reach Attaché: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read answer: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		var failure struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(raw, &failure) == nil && failure.Error.Message != "" {
			return nil, errors.New(failure.Error.Message)
		}
		return nil, fmt.Errorf("%s: %s", resp.Status, bytes.TrimSpace(raw))
	}
	return raw, nil
}

func callAttacheJSON(path, forName string, body, into any) error {
	raw, err := callAttache(path, forName, body)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, into)
}
