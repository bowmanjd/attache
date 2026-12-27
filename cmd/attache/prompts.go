package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	"github.com/bowmanjd/attache/internal/prompts"
)

const promptsUsage = "usage: attache prompts <list|export> DIR"

func runPrompts(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New(promptsUsage)
	}
	fs := flag.NewFlagSet("prompts "+args[0], flag.ContinueOnError)
	fs.SetOutput(stderr)
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New(promptsUsage)
	}
	dir := fs.Arg(0)

	switch args[0] {
	case "list":
		return listPrompts(dir, stdout)
	case "export":
		written, err := prompts.Export(dir)
		for _, path := range written {
			fmt.Fprintln(stdout, path)
		}
		return err
	default:
		return errors.New(promptsUsage)
	}
}

func listPrompts(dir string, stdout io.Writer) error {
	statuses, err := prompts.New(dir).Check()
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "PROMPT\tSOURCE\tVARIABLES")
	invalid := 0
	for _, st := range statuses {
		source := st.Source
		if st.Err != nil {
			invalid++
			source = "INVALID: " + st.Err.Error()
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\n", st.Name, source, strings.Join(st.Vars, ", "))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if invalid > 0 {
		return fmt.Errorf("%d invalid prompt file(s) in %s", invalid, dir)
	}
	return nil
}
