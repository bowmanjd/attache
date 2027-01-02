package main

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/bowmanjd/attache/internal/worker"
)

const browseUsage = `usage:
  attache browse 'TASK'                 have a separate worker do a task in the web browser
  attache browse --task-id ID 'TASK'    continue an earlier task, with its files and tabs

Without TASK, or with -, the task is read from standard input.
`

func runBrowse(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	fs := newCommandFlags("browse", browseUsage, stderr)
	req := worker.RunRequest{Profile: worker.ProfileBrowser}
	fs.StringVar(&req.TaskID, "task-id", "", "the earlier task to continue")
	words, err := parseAnywhere(fs, args)
	if err != nil {
		return ignoreHelp(err)
	}
	if len(words) == 1 && words[0] == "help" {
		_, err := io.WriteString(stdout, browseUsage)
		return err
	}
	if len(words) > 1 {
		return errors.New("quote the task, or give it on standard input\n" + browseUsage)
	}
	if req.Task = strings.Join(words, ""); req.Task == "" || req.Task == "-" {
		raw, err := io.ReadAll(stdin)
		if err != nil {
			return fmt.Errorf("read task: %w", err)
		}
		req.Task = string(raw)
	}
	if strings.TrimSpace(req.Task) == "" {
		return errors.New("describe the task\n" + browseUsage)
	}
	var res worker.RunResult
	if err := callAttacheJSON("/worker/run", "", req, &res); err != nil {
		return err
	}
	printWorkerResult(stdout, res)
	return nil
}

// printWorkerResult ends with the details, because the agent keeps the end of a long output.
func printWorkerResult(w io.Writer, res worker.RunResult) {
	if res.Answer != "" {
		fmt.Fprintf(w, "%s\n\n", res.Answer)
	}
	fmt.Fprintf(w, "---\ntask_id: %s\nwork_dir: %s\n", res.TaskID, res.WorkDir)
	if len(res.Files) > 0 {
		fmt.Fprintln(w, "files:")
		for _, name := range res.Files {
			fmt.Fprintf(w, "  %s\n", name)
		}
	}
	if res.MoreFiles > 0 {
		fmt.Fprintf(w, "  and %d more\n", res.MoreFiles)
	}
	if res.AskedPerson != "" {
		fmt.Fprintf(w, "\nA person has been asked to take over the browser: %s\nTell them briefly what is needed and end your turn. When they hand the browser back, continue with: attache browse --task-id %s 'Continue'\n", res.AskedPerson, res.TaskID)
	}
}
