package agent

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
)

type StepKind string

const (
	StepThinking StepKind = "thinking"
	StepToolCall StepKind = "tool_call"
	// StepText is text written before a tool call. Only ReadAllSteps returns it.
	StepText StepKind = "text"
	// StepError is a failed or stopped model reply. Only ReadAllSteps returns it.
	StepError StepKind = "error"
	// StepPrompt and StepAnswer are what a worker was asked and what it answered.
	// Only ReadWorkerSteps returns them, as nothing else records them.
	StepPrompt StepKind = "prompt"
	StepAnswer StepKind = "answer"
)

// Step represents one inspectable reasoning or tool execution entry in Attaché's
// public vocabulary, decoupled from pi's on-disk JSONL v3 schema.
type Step struct {
	Kind      StepKind `json:"kind"`
	Text      string   `json:"text,omitempty"`
	ToolName  string   `json:"tool_name,omitempty"`
	Input     any      `json:"input,omitempty"`
	Output    string   `json:"output,omitempty"`
	IsError   bool     `json:"is_error,omitempty"`
	Timestamp string   `json:"timestamp,omitempty"`
}

type traceTokenPayload struct {
	EntryIDs    []string `json:"e,omitempty"`
	ToolCallIDs []string `json:"t,omitempty"`
}

func encodeTraceToken(entryIDs, toolCallIDs []string) string {
	if len(entryIDs) == 0 && len(toolCallIDs) == 0 {
		return ""
	}
	b, err := json.Marshal(traceTokenPayload{
		EntryIDs:    entryIDs,
		ToolCallIDs: toolCallIDs,
	})
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeTraceToken(token string) traceTokenPayload {
	if strings.TrimSpace(token) == "" {
		return traceTokenPayload{}
	}
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return traceTokenPayload{}
	}
	var p traceTokenPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return traceTokenPayload{}
	}
	return p
}

type jsonlEntry struct {
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	ParentID  *string         `json:"parentId"`
	Timestamp string          `json:"timestamp"`
	Message   json.RawMessage `json:"message"`
}

type jsonlMessage struct {
	Role       string          `json:"role"`
	ToolCallID string          `json:"toolCallId"`
	ToolName   string          `json:"toolName"`
	Command    string          `json:"command"`
	Output     string          `json:"output"`
	IsError    bool            `json:"isError"`
	Error      string          `json:"errorMessage"`
	Content    json.RawMessage `json:"content"`
}

type jsonlContentBlock struct {
	Type      string `json:"type"`
	Text      string `json:"text"`
	Thinking  string `json:"thinking"`
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments any    `json:"arguments"`
	Input     any    `json:"input"`
}

type parsedTurn struct {
	entries      []jsonlEntry
	hasAssistant bool
}

// ReadTurnSteps reconstructs the active branch of a pi v3 JSONL session file on
// demand (without starting a pi process) and returns Attaché Step entries for the
// turn matching traceToken or the 1-based assistantTurnIndex fallback.
func ReadTurnSteps(conversationFilePath string, traceToken string, assistantTurnIndex int) ([]Step, error) {
	if strings.TrimSpace(conversationFilePath) == "" {
		return []Step{}, nil
	}
	f, err := os.Open(conversationFilePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []Step{}, nil
		}
		return nil, err
	}
	defer f.Close()

	branch, err := readActiveBranch(f)
	if err != nil {
		return nil, err
	}
	if len(branch) == 0 {
		return []Step{}, nil
	}

	turns := groupTurns(branch)
	if len(turns) == 0 {
		return []Step{}, nil
	}

	target := selectTurn(turns, decodeTraceToken(traceToken), assistantTurnIndex)
	if target == nil {
		return []Step{}, nil
	}
	return extractSteps(target.entries), nil
}

// ReadAllSteps returns every step in a conversation file, oldest first, including
// steps from turns that were stopped or are still running. Unlike ReadTurnSteps,
// it returns an error when the file is missing.
func ReadAllSteps(conversationFilePath string) ([]Step, error) {
	return readSteps(conversationFilePath, withText)
}

// ReadWorkerSteps is ReadAllSteps with the prompts and answers, for a worker's file.
func ReadWorkerSteps(sessionFilePath string) ([]Step, error) {
	return readSteps(sessionFilePath, withMessages)
}

func readSteps(conversationFilePath string, detail stepDetail) ([]Step, error) {
	f, err := os.Open(conversationFilePath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	branch, err := readActiveBranch(f)
	if err != nil {
		return nil, err
	}
	var entries []jsonlEntry
	for _, turn := range groupTurns(branch) {
		entries = append(entries, turn.entries...)
	}
	return collectSteps(entries, detail), nil
}

func readActiveBranch(r io.Reader) ([]jsonlEntry, error) {
	byID := make(map[string]jsonlEntry)
	var leafID string

	reader := bufio.NewReaderSize(r, 256*1024)
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			trimmed := strings.TrimSpace(string(line))
			if trimmed != "" {
				var entry jsonlEntry
				if uErr := json.Unmarshal([]byte(trimmed), &entry); uErr == nil {
					if entry.Type != "session" && entry.ID != "" {
						byID[entry.ID] = entry
						leafID = entry.ID
					}
				}
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, err
		}
	}

	if leafID == "" {
		return nil, nil
	}

	// Walk backwards from leafId through parentId until null or missing parent.
	visited := make(map[string]struct{}, len(byID))
	var reversed []jsonlEntry
	cur := leafID
	for cur != "" {
		if _, seen := visited[cur]; seen {
			break
		}
		entry, ok := byID[cur]
		if !ok {
			break
		}
		visited[cur] = struct{}{}
		reversed = append(reversed, entry)
		if entry.ParentID == nil || *entry.ParentID == "" {
			break
		}
		cur = *entry.ParentID
	}

	for i, j := 0, len(reversed)-1; i < j; i, j = i+1, j-1 {
		reversed[i], reversed[j] = reversed[j], reversed[i]
	}
	return reversed, nil
}

func groupTurns(branch []jsonlEntry) []parsedTurn {
	var turns []parsedTurn
	var current *parsedTurn

	for _, entry := range branch {
		if entry.Type != "message" || len(entry.Message) == 0 {
			continue
		}
		var msg jsonlMessage
		if err := json.Unmarshal(entry.Message, &msg); err != nil {
			continue
		}
		if msg.Role == "user" {
			turns = append(turns, parsedTurn{entries: []jsonlEntry{entry}})
			current = &turns[len(turns)-1]
			continue
		}
		if current == nil {
			turns = append(turns, parsedTurn{})
			current = &turns[len(turns)-1]
		}
		current.entries = append(current.entries, entry)
		if msg.Role == "assistant" {
			current.hasAssistant = true
		}
	}
	return turns
}

func selectTurn(turns []parsedTurn, token traceTokenPayload, assistantTurnIndex int) *parsedTurn {
	if len(token.EntryIDs) > 0 {
		idSet := make(map[string]struct{}, len(token.EntryIDs))
		for _, id := range token.EntryIDs {
			idSet[id] = struct{}{}
		}
		for i := range turns {
			for _, e := range turns[i].entries {
				if _, ok := idSet[e.ID]; ok {
					return &turns[i]
				}
			}
		}
	}

	if len(token.ToolCallIDs) > 0 {
		callSet := make(map[string]struct{}, len(token.ToolCallIDs))
		for _, id := range token.ToolCallIDs {
			callSet[id] = struct{}{}
		}
		for i := range turns {
			if turnHasToolCallID(turns[i].entries, callSet) {
				return &turns[i]
			}
		}
	}

	if assistantTurnIndex > 0 {
		seen := 0
		for i := range turns {
			if !turns[i].hasAssistant {
				continue
			}
			seen++
			if seen == assistantTurnIndex {
				return &turns[i]
			}
		}
	}
	return nil
}

func turnHasToolCallID(entries []jsonlEntry, callSet map[string]struct{}) bool {
	for _, entry := range entries {
		var msg jsonlMessage
		if err := json.Unmarshal(entry.Message, &msg); err != nil {
			continue
		}
		if msg.Role == "toolResult" {
			if _, ok := callSet[msg.ToolCallID]; ok {
				return true
			}
		}
		if msg.Role == "assistant" {
			for _, blk := range parseContentBlocks(msg.Content) {
				if isToolCall(blk) && blk.ID != "" {
					if _, ok := callSet[blk.ID]; ok {
						return true
					}
				}
			}
		}
	}
	return false
}

type toolResultInfo struct {
	output  string
	isError bool
}

func extractSteps(entries []jsonlEntry) []Step {
	return collectSteps(entries, onlySteps)
}

type stepDetail int

const (
	onlySteps    stepDetail = iota // thinking and tool calls
	withText                       // also errors, and text written before a tool call
	withMessages                   // also prompts and answers
)

func collectSteps(entries []jsonlEntry, detail stepDetail) []Step {
	results := make(map[string]toolResultInfo)
	for _, entry := range entries {
		var msg jsonlMessage
		if err := json.Unmarshal(entry.Message, &msg); err != nil {
			continue
		}
		if msg.Role == "toolResult" && msg.ToolCallID != "" {
			results[msg.ToolCallID] = toolResultInfo{
				output:  extractContentText(msg.Content),
				isError: msg.IsError,
			}
		}
	}

	steps := make([]Step, 0)
	for _, entry := range entries {
		var msg jsonlMessage
		if err := json.Unmarshal(entry.Message, &msg); err != nil {
			continue
		}
		switch msg.Role {
		case "user":
			if text := strings.TrimSpace(extractContentText(msg.Content)); detail == withMessages && text != "" {
				steps = append(steps, Step{Kind: StepPrompt, Text: text, Timestamp: entry.Timestamp})
			}
		case "assistant":
			blocks := parseContentBlocks(msg.Content)
			// Text without a tool call is the answer, which a Conversation saves as a Message.
			textKind := StepAnswer
			showText := detail == withMessages
			if slices.ContainsFunc(blocks, isToolCall) {
				textKind, showText = StepText, detail >= withText
			}
			for _, blk := range blocks {
				switch blk.Type {
				case "text":
					if text := strings.TrimSpace(blk.Text); showText && text != "" {
						steps = append(steps, Step{Kind: textKind, Text: text, Timestamp: entry.Timestamp})
					}
				case "thinking":
					text := strings.TrimSpace(blk.Thinking)
					if text == "" {
						text = strings.TrimSpace(blk.Text)
					}
					if text != "" {
						steps = append(steps, Step{
							Kind:      StepThinking,
							Text:      text,
							Timestamp: entry.Timestamp,
						})
					}
				case "toolCall", "tool_use":
					input := blk.Arguments
					if input == nil {
						input = blk.Input
					}
					res := results[blk.ID]
					steps = append(steps, Step{
						Kind:      StepToolCall,
						ToolName:  blk.Name,
						Input:     input,
						Output:    res.output,
						IsError:   res.isError,
						Timestamp: entry.Timestamp,
					})
				}
			}
			if detail >= withText && msg.Error != "" {
				steps = append(steps, Step{Kind: StepError, Text: msg.Error, IsError: true, Timestamp: entry.Timestamp})
			}
		case "bashExecution":
			out := msg.Output
			if out == "" {
				out = extractContentText(msg.Content)
			}
			steps = append(steps, Step{
				Kind:      StepToolCall,
				ToolName:  "bash",
				Input:     map[string]any{"command": msg.Command},
				Output:    out,
				IsError:   msg.IsError,
				Timestamp: entry.Timestamp,
			})
		}
	}
	return steps
}

func isToolCall(blk jsonlContentBlock) bool {
	return blk.Type == "toolCall" || blk.Type == "tool_use"
}

func parseContentBlocks(raw json.RawMessage) []jsonlContentBlock {
	if len(raw) == 0 {
		return nil
	}
	var blocks []jsonlContentBlock
	if err := json.Unmarshal(raw, &blocks); err == nil {
		return blocks
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil && text != "" {
		return []jsonlContentBlock{{Type: "text", Text: text}}
	}
	return nil
}

func extractContentText(raw json.RawMessage) string {
	blocks := parseContentBlocks(raw)
	if len(blocks) == 0 {
		return ""
	}
	var parts []string
	for _, b := range blocks {
		if b.Text != "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}
