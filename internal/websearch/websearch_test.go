package websearch

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/bowmanjd/attache/internal/config"
)

func TestSearchSpeaksBothAPIs(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		got = r.Method + " " + r.URL.String() + " " + string(raw)
		_, _ = io.WriteString(w, `{"answer":null,"results":[{"title":"One","url":"https://one.test","content":"first"},{"title":"Two","url":"https://two.test"}]}`)
	}))
	defer srv.Close()
	for _, tc := range []struct {
		mode string
		req  Request
		want string
	}{
		{"tavily", Request{Query: " soup ", Limit: 1, Deep: true}, `POST /search {"max_results":1,"query":"soup","search_depth":"advanced"}`},
		{"", Request{Query: "soup", Limit: 500}, `POST /search {"max_results":20,"query":"soup"}`},
		{"searxng", Request{Query: "pea soup", Limit: 1}, `GET /search?format=json&q=pea+soup `},
	} {
		res, err := New(config.WebSearchConfig{URL: srv.URL + "/", Mode: tc.mode}).Search(context.Background(), tc.req)
		if err != nil || got != tc.want {
			t.Errorf("%q sent %s, %v; want %s", tc.mode, got, err, tc.want)
		}
		if want := min(tc.req.Limit, 2); len(res.Results) != want || res.Results[0].Title != "One" {
			t.Errorf("%q results = %+v, want %d", tc.mode, res.Results, want)
		}
	}
	if _, err := New(config.WebSearchConfig{URL: srv.URL}).Search(context.Background(), Request{Query: " "}); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("empty search = %v", err)
	}
	if _, err := New(config.WebSearchConfig{}).Search(context.Background(), Request{Query: "x"}); !errors.Is(err, ErrNotConfigured) {
		t.Errorf("without a service = %v", err)
	}
}
