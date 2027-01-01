package main

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/bowmanjd/attache/internal/browser"
)

const browserUsage = `usage:
  attache browser open URL               open a page, in a new tab with --new-tab
  attache browser snapshot               show the page as text, with references such as e12
  attache browser click REF              click an element, twice with --double
  attache browser type REF [TEXT]        type into a field
  attache browser select REF VALUE       choose from a list
  attache browser press KEY              press a key, such as Enter, Tab or Escape
  attache browser scroll DIRECTION [PIXELS]  scroll up, down, left or right
  attache browser back                   go back one page
  attache browser wait [TEXT]            wait for a text to appear, or for the page to load
  attache browser screenshot [FILE.png]  save a picture of the page, and print where
  attache browser tabs                   list the open tabs
  attache browser tab ID                 switch to a tab
  attache browser close [ID]             close a tab
  attache browser ask-person REASON      ask a person to take over the browser

Without TEXT, type reads it from standard input. Add --tab ID to use another tab.
`

// A longer tool result would be cut by the agent, which keeps only its end.
const (
	maxSnapshotBytes = 40_000
	maxSnapshotLines = 1_500
)

func runBrowser(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	action, args := splitAction(args)
	fs := newCommandFlags("browser", browserUsage, stderr)
	forName := fs.String("for", "", "whose browser to use, or household; needed only outside a conversation")
	tab := ""
	tabFlag := func() { fs.StringVar(&tab, "tab", "", "use this tab instead of the current one") }
	parse := func(least, most int, want string) ([]string, error) {
		words, err := parseAnywhere(fs, args)
		if err == nil && (len(words) < least || len(words) > most) {
			err = errors.New(want + "\n" + browserUsage)
		}
		return words, err
	}
	done := func(path string, req any, format string, a ...any) error {
		if _, err := callAttache("/browser/"+path, *forName, req); err != nil {
			return err
		}
		_, err := fmt.Fprintf(stdout, format+"\n", a...)
		return err
	}

	switch action {
	case "open":
		tabFlag()
		newTab := fs.Bool("new-tab", false, "open the page in a new tab")
		words, err := parse(1, 1, "give one web address")
		if err != nil {
			return ignoreHelp(err)
		}
		if *newTab {
			var res browser.TabsResult
			if err := callAttacheJSON("/browser/tabs", *forName, browser.TabsRequest{Action: "open", URL: words[0]}, &res); err != nil {
				return err
			}
			fmt.Fprintf(stdout, "URL: %s\nTab: %s\n", res.URL, res.TabID)
			return nil
		}
		var res browser.NavigateResult
		if err := callAttacheJSON("/browser/open", *forName, browser.NavigateRequest{URL: words[0], TabID: tab}, &res); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "URL: %s\nTab: %s\n", res.URL, res.TabID)
		if res.HTTPStatus >= 400 {
			fmt.Fprintf(stdout, "The site answered with HTTP status %d.\n", res.HTTPStatus)
		}
		return nil

	case "snapshot":
		tabFlag()
		start := fs.Int("start", 1, "first line to show")
		all := fs.Bool("all", false, "show the whole page, however long, to pass on to another command")
		if _, err := parse(0, 0, "snapshot takes no arguments"); err != nil {
			return ignoreHelp(err)
		}
		var res browser.SnapshotResult
		if err := callAttacheJSON("/browser/snapshot", *forName, browser.SnapshotRequest{TabID: tab}, &res); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "URL: %s\nTab: %s\n\n", res.URL, res.TabID)
		return printSnapshot(stdout, res.Snapshot, *start, *all)

	case "click":
		tabFlag()
		double := fs.Bool("double", false, "double-click")
		words, err := parse(1, 1, "give one reference from a snapshot")
		if err != nil {
			return ignoreHelp(err)
		}
		return done(action, browser.ClickRequest{Ref: words[0], TabID: tab, DoubleClick: *double}, "Clicked %s.", words[0])

	case "type":
		tabFlag()
		req := browser.TypeRequest{}
		fs.BoolVar(&req.Clear, "clear", false, "empty the field first")
		fs.BoolVar(&req.Submit, "submit", false, "press Enter afterwards")
		words, err := parse(1, 2, "give a reference and one quoted text")
		if err != nil {
			return ignoreHelp(err)
		}
		req.Ref, req.TabID = words[0], tab
		if len(words) == 2 {
			req.Text = words[1]
		} else {
			raw, err := io.ReadAll(stdin)
			if err != nil {
				return fmt.Errorf("read text: %w", err)
			}
			req.Text = strings.TrimSuffix(string(raw), "\n")
			if req.Text == "" && !req.Clear {
				return errors.New("give the text to type, as an argument or on standard input")
			}
		}
		return done(action, req, "Typed into %s.", req.Ref)

	case "select":
		tabFlag()
		words, err := parse(2, 2, "give a reference and one quoted value")
		if err != nil {
			return ignoreHelp(err)
		}
		return done(action, browser.SelectRequest{Ref: words[0], Value: words[1], TabID: tab}, "Selected %s in %s.", words[1], words[0])

	case "press":
		tabFlag()
		words, err := parse(1, 1, "give one key")
		if err != nil {
			return ignoreHelp(err)
		}
		return done(action, browser.PressRequest{Key: words[0], TabID: tab}, "Pressed %s.", words[0])

	case "scroll":
		tabFlag()
		words, err := parse(1, 2, "give a direction, and optionally a number of pixels")
		if err != nil {
			return ignoreHelp(err)
		}
		req := browser.ScrollRequest{Direction: words[0], TabID: tab}
		if len(words) == 2 {
			if req.Amount, err = strconv.Atoi(words[1]); err != nil || req.Amount <= 0 {
				return fmt.Errorf("%q is not a number of pixels", words[1])
			}
		}
		return done(action, req, "Scrolled %s.", words[0])

	case "back":
		tabFlag()
		if _, err := parse(0, 0, "back takes no arguments"); err != nil {
			return ignoreHelp(err)
		}
		var res browser.BackResult
		if err := callAttacheJSON("/browser/back", *forName, browser.BackRequest{TabID: tab}, &res); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "URL: %s\n", res.URL)
		return nil

	case "wait":
		tabFlag()
		timeout := fs.Duration("timeout", 10*time.Second, "longest wait, at most 30s")
		words, err := parse(0, 1, "quote the text to wait for")
		if err != nil {
			return ignoreHelp(err)
		}
		req := browser.WaitRequest{TabID: tab}
		if len(words) == 0 {
			// Without a text, a duration would be a fixed wait before the page is checked.
			return done(action, req, "The page has loaded.")
		}
		req.Text, req.MS = words[0], int(timeout.Milliseconds())
		return done(action, req, "Found %q on the page.", req.Text)

	case "screenshot":
		tabFlag()
		fullPage := fs.Bool("full-page", false, "include what is below the visible part")
		words, err := parse(0, 1, "give at most one file name")
		if err != nil {
			return ignoreHelp(err)
		}
		var res browser.ScreenshotResult
		if err := callAttacheJSON("/browser/screenshot", *forName, browser.ScreenshotRequest{TabID: tab, FullPage: *fullPage}, &res); err != nil {
			return err
		}
		picture, err := base64.StdEncoding.DecodeString(res.Data)
		if err != nil {
			return fmt.Errorf("read picture: %w", err)
		}
		path, err := savePicture(words, picture)
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "File: %s\n", path)
		if res.Warning != "" {
			fmt.Fprintln(stdout, res.Warning)
		}
		return nil

	case "tabs":
		if _, err := parse(0, 0, "tabs takes no arguments"); err != nil {
			return ignoreHelp(err)
		}
		var res browser.TabsResult
		if err := callAttacheJSON("/browser/tabs", *forName, browser.TabsRequest{Action: "list"}, &res); err != nil {
			return err
		}
		if len(res.Tabs) == 0 {
			fmt.Fprintln(stdout, "There are no open tabs.")
		}
		for _, t := range res.Tabs {
			mark := ""
			if t.Active {
				mark = " (current)"
			}
			fmt.Fprintf(stdout, "%s%s %s %s\n", t.TabID, mark, t.URL, t.Title)
		}
		return nil

	case "tab":
		words, err := parse(1, 1, "give the ID of one tab")
		if err != nil {
			return ignoreHelp(err)
		}
		return done("tabs", browser.TabsRequest{Action: "activate", TabID: words[0]}, "Switched to tab %s.", words[0])

	case "close":
		words, err := parse(0, 1, "give the ID of one tab")
		if err != nil {
			return ignoreHelp(err)
		}
		return done("tabs", browser.TabsRequest{Action: "close", TabID: strings.Join(words, "")}, "Closed the tab.")

	case "ask-person":
		tabFlag()
		words, err := parse(1, 1, "give one quoted reason")
		if err != nil {
			return ignoreHelp(err)
		}
		var res browser.RequestHelpResult
		if err := callAttacheJSON("/browser/ask-person", *forName, browser.RequestHelpRequest{Reason: words[0], TabID: tab}, &res); err != nil {
			return err
		}
		fmt.Fprintln(stdout, res.Instruction)
		return nil

	default:
		return wrongAction(action, browserUsage, stdout)
	}
}

// savePicture writes to the file named in words, or else to a new temporary one.
func savePicture(words []string, picture []byte) (string, error) {
	if len(words) > 0 {
		path, err := filepath.Abs(words[0])
		if err != nil {
			return "", err
		}
		return path, os.WriteFile(path, picture, 0o644)
	}
	f, err := os.CreateTemp("", "browser-*.png")
	if err != nil {
		return "", err
	}
	_, err = f.Write(picture)
	return f.Name(), errors.Join(err, f.Close())
}

func printSnapshot(w io.Writer, text string, start int, all bool) error {
	lines := strings.SplitAfter(strings.TrimSuffix(text, "\n"), "\n")
	if start < 1 || start > len(lines) {
		return fmt.Errorf("the page has lines 1 to %d", len(lines))
	}
	end, size := start-1, 0
	for end < len(lines) && (all || end == start-1 || (size+len(lines[end]) <= maxSnapshotBytes && end-start+1 < maxSnapshotLines)) {
		size += len(lines[end])
		end++
	}
	if _, err := fmt.Fprintln(w, strings.TrimSuffix(strings.Join(lines[start-1:end], ""), "\n")); err != nil {
		return err
	}
	if end < len(lines) {
		_, err := fmt.Fprintf(w, "\n[Lines %d to %d of %d. Continue with --start %d, or search the whole page with: attache browser snapshot --all | grep -i WORD]\n", start, end, len(lines), end+1)
		return err
	}
	return nil
}
