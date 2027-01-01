// Package websearch asks the configured search service, which speaks the API of
// Tavily or of SearXNG.
package websearch

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/bowmanjd/attache/internal/config"
)

const (
	defaultLimit     = 5
	maxLimit         = 20
	maxResponseBytes = 8 << 20
)

var (
	ErrNotConfigured = errors.New("web search is not configured")
	ErrInvalidInput  = errors.New("invalid search")
)

type Request struct {
	Query string `json:"query"`
	Limit int    `json:"limit,omitempty"`
	// Deep asks for a slower and better search, which only Tavily's API offers.
	Deep bool `json:"deep,omitempty"`
}

type Result struct {
	Title   string `json:"title"`
	URL     string `json:"url"`
	Content string `json:"content,omitempty"`
}

type Response struct {
	Answer  string   `json:"answer,omitempty"`
	Results []Result `json:"results"`
}

type Service struct {
	url    string
	mode   string
	client *http.Client
}

func New(cfg config.WebSearchConfig) *Service {
	return &Service{
		url:    strings.TrimRight(strings.TrimSpace(cfg.URL), "/"),
		mode:   strings.ToLower(strings.TrimSpace(cfg.Mode)),
		client: &http.Client{Timeout: time.Minute},
	}
}

func (s *Service) Search(ctx context.Context, req Request) (Response, error) {
	if s == nil || s.url == "" {
		return Response{}, ErrNotConfigured
	}
	query := strings.TrimSpace(req.Query)
	if query == "" {
		return Response{}, fmt.Errorf("%w: give some words to search for", ErrInvalidInput)
	}
	limit := min(cmp.Or(max(req.Limit, 0), defaultLimit), maxLimit)

	httpReq, err := s.newRequest(ctx, query, limit, req.Deep)
	if err != nil {
		return Response{}, err
	}
	httpReq.Header.Set("Accept", "application/json")
	resp, err := s.client.Do(httpReq)
	if err != nil {
		return Response{}, fmt.Errorf("reach the search service: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return Response{}, fmt.Errorf("read search results: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return Response{}, fmt.Errorf("the search service answered %s: %.500s", resp.Status, bytes.TrimSpace(raw))
	}
	var out Response
	if err := json.Unmarshal(raw, &out); err != nil {
		return Response{}, fmt.Errorf("read search results: %w", err)
	}
	out.Results = out.Results[:min(len(out.Results), limit)]
	return out, nil
}

func (s *Service) newRequest(ctx context.Context, query string, limit int, deep bool) (*http.Request, error) {
	if s.mode == "searxng" {
		target := s.url + "/search?" + url.Values{"q": {query}, "format": {"json"}}.Encode()
		return http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	}
	body := map[string]any{"query": query, "max_results": limit}
	if deep {
		body["search_depth"] = "advanced"
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.url+"/search", bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	return req, nil
}
