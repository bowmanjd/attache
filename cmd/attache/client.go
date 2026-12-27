package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/bowmanjd/attache/internal/chat"
	"github.com/bowmanjd/attache/internal/events"
	"github.com/bowmanjd/attache/internal/store"
	"github.com/bowmanjd/attache/internal/thinking"
)

type apiClient struct {
	baseURL string
	token   string
	http    *http.Client
}

func newAPIClient(urlFlag, tokenFlag string) (*apiClient, error) {
	baseURL := strings.TrimSpace(urlFlag)
	if baseURL == "" {
		baseURL = strings.TrimSpace(os.Getenv("ATTACHE_URL"))
	}
	token := strings.TrimSpace(tokenFlag)
	if token == "" {
		token = strings.TrimSpace(os.Getenv("ATTACHE_TOKEN"))
	}
	if baseURL == "" {
		return nil, errors.New("ATTACHE_URL (or --url) is required")
	}
	if token == "" {
		return nil, errors.New("ATTACHE_TOKEN (or --token) is required")
	}
	return &apiClient{
		baseURL: strings.TrimRight(baseURL, "/"),
		token:   token,
		http:    &http.Client{},
	}, nil
}

func (c *apiClient) doJSON(ctx context.Context, method, path string, body any, out any) (int, error) {
	var bodyReader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}
		bodyReader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bodyReader)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, err
	}
	if resp.StatusCode >= 400 {
		var errEnv struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(raw, &errEnv) == nil && errEnv.Error.Message != "" {
			return resp.StatusCode, fmt.Errorf("HTTP %d (%s): %s", resp.StatusCode, errEnv.Error.Code, errEnv.Error.Message)
		}
		return resp.StatusCode, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if out != nil && len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return resp.StatusCode, fmt.Errorf("decode response: %w", err)
		}
	}
	return resp.StatusCode, nil
}

func runStatus(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	urlFlag := fs.String("url", "", "Attaché server URL (default: ATTACHE_URL)")
	tokenFlag := fs.String("token", "", "Attaché API token (default: ATTACHE_TOKEN)")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	client, err := newAPIClient(*urlFlag, *tokenFlag)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var me map[string]any
	if _, err := client.doJSON(ctx, http.MethodGet, "/api/v1/me", nil, &me); err != nil {
		return err
	}

	var modelsState *chat.ModelsState
	var ms chat.ModelsState
	if status, err := client.doJSON(ctx, http.MethodGet, "/api/v1/models", nil, &ms); err == nil && status == http.StatusOK {
		modelsState = &ms
	}

	if *asJSON {
		return json.NewEncoder(stdout).Encode(map[string]any{
			"url":    client.baseURL,
			"me":     me,
			"models": modelsState,
		})
	}

	fmt.Fprintf(stdout, "URL:    %s\n", client.baseURL)
	if member, ok := me["member"].(string); ok && member != "" {
		fmt.Fprintf(stdout, "Member: %s\n", member)
	} else if platform, ok := me["platform"].(string); ok && platform != "" {
		fmt.Fprintf(stdout, "Bridge: %s\n", platform)
	}
	if modelsState != nil {
		if modelsState.SharedModel != "" {
			fmt.Fprintf(stdout, "Shared Model: %s\n", modelsState.SharedModel)
		}
		fmt.Fprintf(stdout, "Busy: %t  Switching: %t\n", modelsState.Busy, modelsState.Switching)
	}
	return nil
}

func runConversations(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("conversations", flag.ContinueOnError)
	fs.SetOutput(stderr)
	urlFlag := fs.String("url", "", "Attaché server URL (default: ATTACHE_URL)")
	tokenFlag := fs.String("token", "", "Attaché API token (default: ATTACHE_TOKEN)")
	query := fs.String("q", "", "full-text search query")
	archived := fs.String("archived", "false", "archived filter: false, true, or all")
	limit := fs.Int("limit", 50, "maximum Conversations to list")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	client, err := newAPIClient(*urlFlag, *tokenFlag)
	if err != nil {
		return err
	}

	params := url.Values{}
	if strings.TrimSpace(*query) != "" {
		params.Set("q", strings.TrimSpace(*query))
	}
	if strings.TrimSpace(*archived) != "" {
		params.Set("archived", strings.TrimSpace(*archived))
	}
	if *limit > 0 {
		params.Set("limit", strconv.Itoa(*limit))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var resp struct {
		Conversations []store.Conversation `json:"conversations"`
	}
	path := "/api/v1/conversations"
	if encoded := params.Encode(); encoded != "" {
		path += "?" + encoded
	}
	if _, err := client.doJSON(ctx, http.MethodGet, path, nil, &resp); err != nil {
		return err
	}
	if *asJSON {
		return json.NewEncoder(stdout).Encode(resp)
	}

	tw := tabwriter.NewWriter(stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tOWNER\tUPDATED\tTITLE")
	for _, conv := range resp.Conversations {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", conv.ID, conv.Owner, conv.UpdatedAt, conv.Title)
	}
	return tw.Flush()
}

func runModel(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("model", flag.ContinueOnError)
	fs.SetOutput(stderr)
	urlFlag := fs.String("url", "", "Attaché server URL (default: ATTACHE_URL)")
	tokenFlag := fs.String("token", "", "Attaché API token (default: ATTACHE_TOKEN)")
	convID := fs.String("c", "", "Conversation ID (updates per-Conversation model instead of Shared Model)")
	convIDLong := fs.String("conversation", "", "Conversation ID (alias for -c)")
	thinking := fs.String("thinking", "", "thinking level for Conversation: "+strings.Join(thinking.Levels, ", "))
	force := fs.Bool("force", false, "force Shared Model switch even if busy")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	client, err := newAPIClient(*urlFlag, *tokenFlag)
	if err != nil {
		return err
	}

	cid := strings.TrimSpace(*convID)
	if cid == "" {
		cid = strings.TrimSpace(*convIDLong)
	}
	modelAlias := ""
	if fs.NArg() > 0 {
		modelAlias = strings.TrimSpace(fs.Arg(0))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Read-only view when no model and no thinking update is requested.
	if modelAlias == "" && strings.TrimSpace(*thinking) == "" {
		path := "/api/v1/models"
		if cid != "" {
			path += "?conversation_id=" + url.QueryEscape(cid)
		}
		var state chat.ModelsState
		if _, err := client.doJSON(ctx, http.MethodGet, path, nil, &state); err != nil {
			return err
		}
		if *asJSON {
			return json.NewEncoder(stdout).Encode(state)
		}
		fmt.Fprintf(stdout, "Shared Model: %s\n", state.SharedModel)
		if state.ConversationModel != "" {
			fmt.Fprintf(stdout, "Conversation Model: %s (thinking: %s)\n", state.ConversationModel, state.ThinkingLevel)
		}
		if len(state.Catalog) > 0 {
			tw := tabwriter.NewWriter(stdout, 0, 2, 2, ' ', 0)
			fmt.Fprintln(tw, "ALIAS\tNAME\tKIND")
			for _, m := range state.Catalog {
				fmt.Fprintf(tw, "%s\t%s\t%s\n", m.Alias, m.DisplayName, m.Kind)
			}
			_ = tw.Flush()
		}
		return nil
	}

	// Update per-Conversation model / thinking level.
	if cid != "" {
		var updated store.Conversation
		_, err := client.doJSON(ctx, http.MethodPut, "/api/v1/conversations/"+url.PathEscape(cid)+"/model", map[string]any{
			"model":    modelAlias,
			"thinking": strings.TrimSpace(*thinking),
			"force":    *force,
		}, &updated)
		if err != nil {
			return err
		}
		if *asJSON {
			return json.NewEncoder(stdout).Encode(updated)
		}
		active := "shared"
		if updated.ModelOverride != nil && *updated.ModelOverride != "" {
			active = *updated.ModelOverride
		}
		fmt.Fprintf(stdout, "Conversation %s model=%s thinking=%s\n", updated.ID, active, updated.ThinkingLevel)
		return nil
	}

	// Update household Shared Model.
	var state chat.ModelsState
	_, err = client.doJSON(ctx, http.MethodPut, "/api/v1/shared-model", map[string]any{
		"model": modelAlias,
		"force": *force,
	}, &state)
	if err != nil {
		return err
	}
	if *asJSON {
		return json.NewEncoder(stdout).Encode(state)
	}
	fmt.Fprintf(stdout, "Shared Model: %s\n", state.SharedModel)
	return nil
}

func runAsk(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("ask", flag.ContinueOnError)
	fs.SetOutput(stderr)
	urlFlag := fs.String("url", "", "Attaché server URL (default: ATTACHE_URL)")
	tokenFlag := fs.String("token", "", "Attaché API token (default: ATTACHE_TOKEN)")
	convID := fs.String("c", "", "existing Conversation ID to continue")
	convIDLong := fs.String("conversation", "", "existing Conversation ID (alias for -c)")
	title := fs.String("title", "", "optional title when starting a new Conversation")
	noStream := fs.Bool("no-stream", false, "wait for full reply before printing")
	asJSON := fs.Bool("json", false, "output final JSON result")
	if err := fs.Parse(args); err != nil {
		return err
	}
	client, err := newAPIClient(*urlFlag, *tokenFlag)
	if err != nil {
		return err
	}

	prompt := strings.TrimSpace(strings.Join(fs.Args(), " "))
	if prompt == "" || prompt == "-" {
		raw, err := io.ReadAll(stdin)
		if err != nil {
			return fmt.Errorf("read prompt from stdin: %w", err)
		}
		prompt = strings.TrimSpace(string(raw))
	}
	if prompt == "" {
		return errors.New("prompt is required (pass as arguments or via stdin)")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cid := strings.TrimSpace(*convID)
	if cid == "" {
		cid = strings.TrimSpace(*convIDLong)
	}
	if cid == "" {
		var created store.Conversation
		if _, err := client.doJSON(ctx, http.MethodPost, "/api/v1/conversations", map[string]any{
			"title":  strings.TrimSpace(*title),
			"origin": "api",
		}, &created); err != nil {
			return err
		}
		cid = created.ID
	}

	// Open SSE stream before sending message so no streaming deltas or completion events are missed.
	sseReq, err := http.NewRequestWithContext(ctx, http.MethodGet, client.baseURL+"/api/v1/events?conversation_id="+url.QueryEscape(cid), nil)
	if err != nil {
		return err
	}
	sseReq.Header.Set("Authorization", "Bearer "+client.token)
	sseResp, err := client.http.Do(sseReq)
	if err != nil {
		return fmt.Errorf("open event stream: %w", err)
	}
	defer sseResp.Body.Close()
	if sseResp.StatusCode >= 400 {
		raw, _ := io.ReadAll(sseResp.Body)
		return fmt.Errorf("event stream HTTP %d: %s", sseResp.StatusCode, strings.TrimSpace(string(raw)))
	}

	reader := bufio.NewReader(sseResp.Body)
	connEvent, _, err := readClientSSEFrame(reader)
	if err != nil {
		return fmt.Errorf("read connected event: %w", err)
	}
	if connEvent != events.TypeConnected {
		return fmt.Errorf("expected connected event, got %q", connEvent)
	}

	var sendRes chat.SendMessageResult
	if _, err := client.doJSON(ctx, http.MethodPost, "/api/v1/conversations/"+url.PathEscape(cid)+"/messages", map[string]any{
		"body": prompt,
	}, &sendRes); err != nil {
		return err
	}

	// Commands such as /new or /compact finish immediately without a streaming turn.
	if sendRes.Action != "sent" {
		if *asJSON {
			return json.NewEncoder(stdout).Encode(map[string]any{
				"conversation_id": cid,
				"result":          sendRes,
			})
		}
		if sendRes.Conversation != nil {
			fmt.Fprintf(stdout, "Conversation: %s\n", sendRes.Conversation.ID)
		} else {
			fmt.Fprintf(stdout, "%s\n", sendRes.Action)
		}
		return nil
	}

	streamOutput := !*noStream && !*asJSON
	var wroteAnyDelta bool
	var lastDelta string

	for {
		evtType, evtData, err := readClientSSEFrame(reader)
		if err != nil {
			return fmt.Errorf("read SSE event: %w", err)
		}
		var env struct {
			ConversationID string          `json:"conversation_id"`
			Data           json.RawMessage `json:"data"`
		}
		_ = json.Unmarshal([]byte(evtData), &env)

		switch evtType {
		case events.TypeAnswerDelta:
			if !streamOutput {
				continue
			}
			var d struct {
				Delta string `json:"delta"`
			}
			if json.Unmarshal(env.Data, &d) == nil && d.Delta != "" {
				_, _ = io.WriteString(stdout, d.Delta)
				wroteAnyDelta = true
				lastDelta = d.Delta
			}

		case events.TypeMessageCompleted:
			var msg store.Message
			if err := json.Unmarshal(env.Data, &msg); err != nil {
				return fmt.Errorf("decode completed message: %w", err)
			}
			if *asJSON {
				return json.NewEncoder(stdout).Encode(map[string]any{
					"conversation_id": cid,
					"message":         msg,
				})
			}
			if streamOutput {
				if !wroteAnyDelta {
					_, _ = io.WriteString(stdout, msg.BodyMarkdown)
					lastDelta = msg.BodyMarkdown
				}
				if !strings.HasSuffix(lastDelta, "\n") {
					_, _ = io.WriteString(stdout, "\n")
				}
			} else {
				fmt.Fprintln(stdout, msg.BodyMarkdown)
			}
			fmt.Fprintf(stderr, "conversation: %s\n", cid)
			return nil

		case events.TypeTurnAborted:
			return errors.New("turn aborted")

		case events.TypeTurnError:
			var e struct {
				Message string `json:"message"`
			}
			_ = json.Unmarshal(env.Data, &e)
			if e.Message != "" {
				return errors.New(e.Message)
			}
			return errors.New("turn failed")
		}
	}
}

func readClientSSEFrame(r *bufio.Reader) (string, string, error) {
	var eventType string
	var dataLines []string
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return "", "", err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			if eventType != "" || len(dataLines) > 0 {
				return eventType, strings.Join(dataLines, "\n"), nil
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		k, v, _ := strings.Cut(line, ":")
		v = strings.TrimPrefix(v, " ")
		switch k {
		case "event":
			eventType = v
		case "data":
			dataLines = append(dataLines, v)
		}
	}
}
