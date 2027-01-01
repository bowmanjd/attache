package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bowmanjd/attache/internal/localsocket"
)

func TestWebSearchCommand(t *testing.T) {
	env := newCommandEnv(t)
	_, socket := env.converse(t, "alice", "Asking", "hello")
	for where, path := range map[string]string{"conversation": socket, "scheduled script": ""} {
		t.Setenv(localsocket.ConversationEnv, path)
		out, err := command("", "web", "search", "--limit", "1", "pea", "soup")
		if want := "1. Pea soup\n   URL: https://soup.test\n   Boil the peas.\n"; err != nil || !strings.HasPrefix(out, "Today is ") || !strings.HasSuffix(out, "\n\n"+want) {
			t.Errorf("%s: %v\n%s", where, err, out)
		}
		out, err = command("", "web", "search", "pea soup", "--json")
		if err != nil || !strings.Contains(out, `"url": "https://soup.test"`) {
			t.Errorf("%s: %v\n%s", where, err, out)
		}
		if _, err = command("", "web", "search"); err == nil || !strings.Contains(err.Error(), "some words") {
			t.Errorf("%s: search for nothing = %v", where, err)
		}
	}
}

func TestWebFetchCommand(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/old":
			http.Redirect(w, r, "/page", http.StatusFound)
		case "/page":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = io.WriteString(w, `<h1>Otters</h1><a href="/more">More</a>`)
		case "/long":
			w.Header().Set("Content-Type", "text/plain")
			for i := range 3000 {
				fmt.Fprintf(w, "line %d\n", i+1)
			}
		case "/wide":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, strings.Repeat("é", 50_000))
		case "/file":
			w.Header().Set("Content-Type", "application/pdf")
		default:
			http.Error(w, "nothing here", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	for _, tc := range []struct{ args, want, unwanted string }{
		{"/old", "URL: " + srv.URL + "/page\n\n# Otters\n\nMore (" + srv.URL + "/more)", ""},
		{"/long", "[Lines 1 to 1500 of 3000. To continue, add --start 1501.", "line 1501"},
		{"/long --start 2990", "line 3000", "[Lines"},
		{"/long --all", "line 3000", "[Lines"},
		{"/wide", "To continue, add --start", "\uFFFD"},
	} {
		out, err := command("", append([]string{"web", "fetch"}, strings.Fields(srv.URL+tc.args)...)...)
		if err != nil || !strings.Contains(out, tc.want) || (tc.unwanted != "" && strings.Contains(out, tc.unwanted)) {
			t.Errorf("%s: %v\n%.400s", tc.args, err, out)
		}
		if len(out) > 25_000 && !strings.Contains(tc.args, "--all") {
			t.Errorf("%s printed %d bytes", tc.args, len(out))
		}
	}
	for args, want := range map[string]string{
		srv.URL + "/file":    "curl -L -o FILE",
		srv.URL + "/missing": "nothing here",
		"file:///etc/passwd": "cannot fetch",
		"":                   "give one web address",
	} {
		if _, err := command("", append([]string{"web", "fetch"}, strings.Fields(args)...)...); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("fetch %q = %v, want %q", args, err, want)
		}
	}
}
