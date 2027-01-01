package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/bowmanjd/attache/internal/webpage"
	"github.com/bowmanjd/attache/internal/websearch"
)

const webUsage = `usage:
  attache web search WORDS   search the web
  attache web fetch URL      show a web page as text
`

const (
	fetchTimeout  = 45 * time.Second
	maxFetchBytes = 8 << 20
	maxPageBytes  = 20_000
)

func runWeb(args []string, stdout, stderr io.Writer) error {
	action, args := splitAction(args)
	fs := newCommandFlags("web", webUsage, stderr)
	switch action {
	case "search":
		req := websearch.Request{}
		fs.IntVar(&req.Limit, "limit", 0, "most results to show (default 5, at most 20)")
		fs.BoolVar(&req.Deep, "deep", false, "search more thoroughly, which is slower")
		asJSON := fs.Bool("json", false, "print the results as JSON, for scripts")
		words, err := parseAnywhere(fs, args)
		if err != nil {
			return ignoreHelp(err)
		}
		req.Query = strings.Join(words, " ")
		var res websearch.Response
		if err := callAttacheJSON("/web/search", "", req, &res); err != nil {
			return err
		}
		if *asJSON {
			enc := json.NewEncoder(stdout)
			enc.SetEscapeHTML(false)
			enc.SetIndent("", "  ")
			return enc.Encode(res)
		}
		printResults(stdout, req.Query, res)
		return nil

	case "fetch":
		start := fs.Int("start", 1, "first line to show")
		all := fs.Bool("all", false, "show the whole page, however long, to pass on to another command")
		words, err := parseAnywhere(fs, args)
		if err != nil {
			return ignoreHelp(err)
		}
		if len(words) != 1 {
			return errors.New("give one web address\n" + webUsage)
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()
		address, text, err := fetchPage(ctx, words[0])
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "URL: %s\n\n", address)
		return printPart(stdout, text, *start, *all, maxPageBytes, "attache web fetch")

	default:
		return wrongAction(action, webUsage, stdout)
	}
}

// printResults numbers the titles in the form that the spoken search summary looks for.
func printResults(w io.Writer, query string, res websearch.Response) {
	// Without this, a model takes old results for the latest ones.
	fmt.Fprintf(w, "Today is %s.\n\n", time.Now().Format("Monday, January 2, 2006"))
	if answer := strings.TrimSpace(res.Answer); answer != "" {
		fmt.Fprintf(w, "Summary: %s\n\n", answer)
	}
	if len(res.Results) == 0 {
		fmt.Fprintf(w, "No results found for %q.\n", query)
	}
	for i, r := range res.Results {
		if i > 0 {
			fmt.Fprintln(w)
		}
		title := strings.Join(strings.Fields(r.Title), " ")
		if title == "" {
			title = r.URL
		}
		fmt.Fprintf(w, "%d. %s\n   URL: %s\n", i+1, title, r.URL)
		if content := strings.Join(strings.Fields(r.Content), " "); content != "" {
			fmt.Fprintf(w, "   %s\n", content)
		}
	}
}

// fetchPage runs in the caller's own process, so it can reach only what curl can.
func fetchPage(ctx context.Context, address string) (string, string, error) {
	if !strings.Contains(address, "://") {
		address = "https://" + address
	}
	target, err := url.Parse(address)
	if err != nil {
		return "", "", err
	}
	if target.Scheme != "http" && target.Scheme != "https" {
		return "", "", fmt.Errorf("cannot fetch a %s address", target.Scheme)
	}
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("User-Agent", "Attache/1.0")
	req.Header.Set("Accept", "text/markdown, text/plain, text/html;q=0.9, */*;q=0.1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	final := resp.Request.URL
	kind, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	isHTML := kind == "text/html" || kind == "application/xhtml+xml"
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		detail := ""
		if !isHTML {
			raw, _ := io.ReadAll(io.LimitReader(resp.Body, 500))
			detail = ": " + strings.TrimSpace(string(raw))
		}
		return "", "", fmt.Errorf("the site answered %s%s", resp.Status, detail)
	}
	if isText := strings.HasPrefix(kind, "text/") || strings.HasSuffix(kind, "json") || strings.HasSuffix(kind, "xml") || kind == "" || kind == "application/javascript"; !isText {
		return "", "", fmt.Errorf("this is not a web page but %s; save it with: curl -L -o FILE %s", kind, final)
	}
	body := io.LimitReader(resp.Body, maxFetchBytes)
	if isHTML {
		text, err := webpage.Text(body, final)
		return final.String(), text, err
	}
	raw, err := io.ReadAll(body)
	return final.String(), strings.ToValidUTF8(strings.TrimSpace(string(raw)), "\uFFFD"), err
}
