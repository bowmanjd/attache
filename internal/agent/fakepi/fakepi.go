package fakepi

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/bowmanjd/attache/internal/localsocket"
)

const EnvHelperMode = "ATTACHE_FAKE_PI_HELPER"

// MaybeRun executes the deterministic fake-pi RPC subprocess when EnvHelperMode=1.
// Call this at the top of TestMain in test packages that exercise the subprocess seam.
func MaybeRun() {
	if os.Getenv(EnvHelperMode) != "1" {
		return
	}
	os.Exit(run(os.Args[1:]))
}

type fakeState struct {
	mu            sync.Mutex
	outMu         sync.Mutex
	stdout        io.Writer
	sessionID     string
	sessionFile   string
	sessionDir    string
	cwd           string // where tools run, which an existing session file decides
	logPath       string
	lastEntryID   string
	isStreaming   bool
	messageCount  int
	provider      string
	modelID       string
	thinkingLevel string
	steering      []string
	followUp      []string
	steerCh       chan string
	abortCh       chan struct{}
	hangOnEOF     bool
	turnWG        sync.WaitGroup
}

func run(args []string) int {
	st := &fakeState{
		stdout:  os.Stdout,
		logPath: os.Getenv("FAKE_PI_LOG"),
		steerCh: make(chan string, 16),
		abortCh: make(chan struct{}, 16),
	}
	st.cwd, _ = os.Getwd()

	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--session-dir":
			if i+1 < len(args) {
				i++
				st.sessionDir = args[i]
			}
		case "--session":
			if i+1 < len(args) {
				i++
				st.sessionFile = args[i]
			}
		case "--provider":
			if i+1 < len(args) {
				i++
				st.provider = args[i]
			}
		case "--model":
			if i+1 < len(args) {
				i++
				st.modelID = args[i]
			}
		case "--thinking":
			if i+1 < len(args) {
				i++
				st.thinkingLevel = args[i]
			}
		}
	}
	if st.provider == "" {
		st.provider = "local"
	}
	if st.modelID == "" {
		st.modelID = "smart"
	}
	if st.thinkingLevel == "" {
		st.thinkingLevel = "medium"
	}

	if st.sessionFile != "" {
		st.sessionID = strings.TrimSuffix(filepath.Base(st.sessionFile), ".jsonl")
		st.loadLastEntryID()
	} else {
		st.sessionID = randomID()
		if st.sessionDir != "" {
			st.sessionFile = filepath.Join(st.sessionDir, st.sessionID+".jsonl")
		}
	}

	st.logEvent("start", strings.Join(args, " "))
	if dir, err := os.Getwd(); err == nil {
		st.logEvent("started_in", dir)
	}
	if envOut := os.Getenv("FAKE_PI_ENV_OUT"); envOut != "" {
		_ = os.WriteFile(envOut, []byte(strings.Join(os.Environ(), "\n")+"\n"), 0o600)
	}

	reader := bufio.NewReaderSize(os.Stdin, 256*1024)
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			trimmed := strings.TrimRight(string(line), "\r\n")
			if trimmed != "" {
				st.handleLine(trimmed)
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return 1
		}
	}

	st.logEvent("eof", "")
	st.mu.Lock()
	hang := st.hangOnEOF
	st.mu.Unlock()
	if hang {
		select {}
	}
	st.turnWG.Wait()
	return 0
}

func (s *fakeState) writeJSON(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	b = append(b, '\n')
	s.outMu.Lock()
	_, _ = s.stdout.Write(b)
	s.outMu.Unlock()
}

func (s *fakeState) logEvent(kind, detail string) {
	if s.logPath == "" {
		return
	}
	f, err := os.OpenFile(s.logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = fmt.Fprintf(f, "%s %s\n", kind, detail)
}

func (s *fakeState) ensureSessionFile() {
	if s.sessionFile == "" {
		return
	}
	if _, err := os.Stat(s.sessionFile); err == nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(s.sessionFile), 0o750)
	header := map[string]any{
		"type":      "session",
		"version":   3,
		"id":        s.sessionID,
		"timestamp": time.Now().UTC().Format(time.RFC3339),
		"cwd":       s.cwd,
	}
	b, _ := json.Marshal(header)
	_ = os.WriteFile(s.sessionFile, append(b, '\n'), 0o600)
}

func (s *fakeState) loadLastEntryID() {
	f, err := os.Open(s.sessionFile)
	if err != nil {
		return
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 256*1024)
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 {
			var e struct {
				Type string `json:"type"`
				ID   string `json:"id"`
				Cwd  string `json:"cwd"`
			}
			if json.Unmarshal(line, &e) == nil && e.Type == "session" && e.Cwd != "" {
				s.cwd = e.Cwd
			}
			if e.Type != "session" && e.ID != "" {
				s.lastEntryID = e.ID
			}
		}
		if err != nil {
			break
		}
	}
}

func (s *fakeState) appendMessagePayload(msg map[string]any) {
	if s.sessionFile == "" {
		return
	}
	s.ensureSessionFile()

	s.mu.Lock()
	var parent any
	if s.lastEntryID != "" {
		parent = s.lastEntryID
	}
	id := randomID()
	s.lastEntryID = id
	s.mu.Unlock()

	entry := map[string]any{
		"type":      "message",
		"id":        id,
		"parentId":  parent,
		"timestamp": time.Now().UTC().Format(time.RFC3339),
		"message":   msg,
	}
	b, _ := json.Marshal(entry)
	f, err := os.OpenFile(s.sessionFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(b, '\n'))

	s.writeJSON(map[string]any{
		"type":  "entry_appended",
		"entry": entry,
	})
}

func (s *fakeState) appendMessageEntry(role, text string) {
	s.appendMessagePayload(map[string]any{
		"role":    role,
		"content": []map[string]any{{"type": "text", "text": text}},
	})
}

func (s *fakeState) handleLine(raw string) {
	var cmd map[string]any
	if err := json.Unmarshal([]byte(raw), &cmd); err != nil {
		s.writeJSON(map[string]any{
			"type":    "response",
			"command": "parse",
			"success": false,
			"error":   "Failed to parse command: " + err.Error(),
		})
		return
	}

	cmdType, _ := cmd["type"].(string)
	id, _ := cmd["id"].(string)
	s.logEvent("cmd", cmdType)

	switch cmdType {
	case "get_state":
		s.mu.Lock()
		data := map[string]any{
			"sessionId":    s.sessionID,
			"isStreaming":  s.isStreaming,
			"messageCount": s.messageCount,
		}
		if s.sessionFile != "" {
			data["sessionFile"] = s.sessionFile
		}
		s.mu.Unlock()
		s.writeJSON(map[string]any{
			"id":      id,
			"type":    "response",
			"command": "get_state",
			"success": true,
			"data":    data,
		})

	case "get_commands":
		s.writeJSON(map[string]any{
			"id":      id,
			"type":    "response",
			"command": "get_commands",
			"success": true,
			"data": map[string]any{
				"commands": []map[string]any{
					{"name": "skill:weather", "description": "Check weather", "source": "skill"},
				},
			},
		})

	case "get_available_models":
		modelsList := []map[string]any{
			{
				"id":        "smart",
				"name":      "Shared Model",
				"provider":  "local",
				"reasoning": true,
				"input":     []string{"text", "image"},
			},
			{
				"id":        "ext-vision",
				"name":      "Extension Vision",
				"provider":  "member-ext",
				"reasoning": true,
				"input":     []string{"text", "image"},
			},
		}
		if raw := strings.TrimSpace(os.Getenv("FAKE_PI_MODELS")); raw != "" {
			var custom []map[string]any
			if json.Unmarshal([]byte(raw), &custom) == nil {
				modelsList = custom
			}
		}
		s.writeJSON(map[string]any{
			"id":      id,
			"type":    "response",
			"command": "get_available_models",
			"success": true,
			"data": map[string]any{
				"models": modelsList,
			},
		})

	case "set_model":
		prov, _ := cmd["provider"].(string)
		mid, _ := cmd["modelId"].(string)
		s.mu.Lock()
		if prov != "" {
			s.provider = prov
		}
		if mid != "" {
			s.modelID = mid
		}
		curProv := s.provider
		curModel := s.modelID
		curThink := s.thinkingLevel
		s.mu.Unlock()
		s.logEvent("set_model", curProv+"/"+curModel)
		s.writeJSON(map[string]any{
			"id":      id,
			"type":    "response",
			"command": "set_model",
			"success": true,
			"data": map[string]any{
				"provider": curProv,
				"id":       curModel,
			},
		})
		statusPayload, _ := json.Marshal(map[string]string{
			"provider":      curProv,
			"modelId":       curModel,
			"thinkingLevel": curThink,
		})
		s.writeJSON(map[string]any{
			"type":       "extension_ui_request",
			"id":         "ui-" + randomID(),
			"method":     "setStatus",
			"statusKey":  "attache-model",
			"statusText": string(statusPayload),
		})

	case "set_thinking_level":
		lvl, _ := cmd["level"].(string)
		s.mu.Lock()
		if lvl != "" {
			s.thinkingLevel = lvl
		}
		curProv := s.provider
		curModel := s.modelID
		curThink := s.thinkingLevel
		s.mu.Unlock()
		s.logEvent("set_thinking_level", curThink)
		s.writeJSON(map[string]any{
			"id":      id,
			"type":    "response",
			"command": "set_thinking_level",
			"success": true,
		})
		statusPayload, _ := json.Marshal(map[string]string{
			"provider":      curProv,
			"modelId":       curModel,
			"thinkingLevel": curThink,
		})
		s.writeJSON(map[string]any{
			"type":       "extension_ui_request",
			"id":         "ui-" + randomID(),
			"method":     "setStatus",
			"statusKey":  "attache-model",
			"statusText": string(statusPayload),
		})

	case "prompt":
		msg := withoutDate(cmd["message"])
		if rawImgs, ok := cmd["images"]; ok && rawImgs != nil {
			if b, err := json.Marshal(rawImgs); err == nil {
				s.logEvent("images", string(b))
			}
		}
		s.mu.Lock()
		if s.isStreaming {
			behavior, _ := cmd["streamingBehavior"].(string)
			if behavior == "" {
				s.mu.Unlock()
				s.writeJSON(map[string]any{
					"id":      id,
					"type":    "response",
					"command": "prompt",
					"success": false,
					"error":   "already streaming without streamingBehavior",
				})
				return
			}
			if behavior == "steer" {
				s.steering = append(s.steering, msg)
				s.mu.Unlock()
				select {
				case s.steerCh <- msg:
				default:
				}
			} else {
				s.followUp = append(s.followUp, msg)
				s.mu.Unlock()
			}
			s.writeJSON(map[string]any{
				"id":      id,
				"type":    "response",
				"command": "prompt",
				"success": true,
				"data":    map[string]any{"disposition": "queued"},
			})
			return
		}
		s.isStreaming = true
		s.messageCount++
		s.mu.Unlock()

		s.writeJSON(map[string]any{
			"id":      id,
			"type":    "response",
			"command": "prompt",
			"success": true,
			"data":    map[string]any{"disposition": "started"},
		})

		s.turnWG.Add(1)
		go func() {
			defer s.turnWG.Done()
			s.runTurn(msg)
		}()

	case "steer":
		msg := withoutDate(cmd["message"])
		if rawImgs, ok := cmd["images"]; ok && rawImgs != nil {
			if b, err := json.Marshal(rawImgs); err == nil {
				s.logEvent("images", string(b))
			}
		}
		s.mu.Lock()
		s.steering = append(s.steering, msg)
		steeringCopy := append([]string(nil), s.steering...)
		followCopy := append([]string(nil), s.followUp...)
		s.mu.Unlock()
		s.writeJSON(map[string]any{
			"id":      id,
			"type":    "response",
			"command": "steer",
			"success": true,
			"data":    map[string]any{"disposition": "queued"},
		})
		s.writeJSON(map[string]any{
			"type":     "queue_update",
			"steering": steeringCopy,
			"followUp": followCopy,
		})
		select {
		case s.steerCh <- msg:
		default:
		}

	case "follow_up":
		msg := withoutDate(cmd["message"])
		if rawImgs, ok := cmd["images"]; ok && rawImgs != nil {
			if b, err := json.Marshal(rawImgs); err == nil {
				s.logEvent("images", string(b))
			}
		}
		s.mu.Lock()
		s.followUp = append(s.followUp, msg)
		steeringCopy := append([]string(nil), s.steering...)
		followCopy := append([]string(nil), s.followUp...)
		s.mu.Unlock()
		s.writeJSON(map[string]any{
			"id":      id,
			"type":    "response",
			"command": "follow_up",
			"success": true,
			"data":    map[string]any{"disposition": "queued"},
		})
		s.writeJSON(map[string]any{
			"type":     "queue_update",
			"steering": steeringCopy,
			"followUp": followCopy,
		})

	case "clear_queue":
		s.mu.Lock()
		steering := append([]string(nil), s.steering...)
		followUp := append([]string(nil), s.followUp...)
		s.steering = nil
		s.followUp = nil
		s.mu.Unlock()
		s.writeJSON(map[string]any{
			"id":      id,
			"type":    "response",
			"command": "clear_queue",
			"success": true,
			"data": map[string]any{
				"steering": steering,
				"followUp": followUp,
			},
		})
		s.writeJSON(map[string]any{
			"type":     "queue_update",
			"steering": []string{},
			"followUp": []string{},
		})

	case "abort":
		select {
		case s.abortCh <- struct{}{}:
		default:
		}
		s.turnWG.Wait()
		s.writeJSON(map[string]any{
			"id":      id,
			"type":    "response",
			"command": "abort",
			"success": true,
		})

	case "compact":
		s.writeJSON(map[string]any{"type": "compaction_start", "reason": "manual"})
		s.writeJSON(map[string]any{
			"type":      "compaction_end",
			"reason":    "manual",
			"aborted":   false,
			"willRetry": false,
			"result":    map[string]any{"summary": "Compacted conversation context."},
		})
		s.writeJSON(map[string]any{
			"id":      id,
			"type":    "response",
			"command": "compact",
			"success": true,
			"data":    map[string]any{"summary": "Compacted conversation context."},
		})

	case "extension_ui_response":
		// No response record per pi RPC contract.

	default:
		s.writeJSON(map[string]any{
			"id":      id,
			"type":    "response",
			"command": cmdType,
			"success": false,
			"error":   "unsupported command: " + cmdType,
		})
	}
}

func (s *fakeState) runTurn(prompt string) {
	defer func() {
		s.mu.Lock()
		s.isStreaming = false
		s.mu.Unlock()
	}()

	s.appendMessageEntry("user", prompt)
	s.writeJSON(map[string]any{"type": "agent_start"})
	s.writeJSON(map[string]any{"type": "turn_start"})

	if strings.Contains(prompt, "HANG_ON_EOF") {
		s.mu.Lock()
		s.hangOnEOF = true
		s.mu.Unlock()
	}

	if strings.Contains(prompt, "SPAWN_HELPER") {
		// Spawn a detached background helper that outlives the turn.
		cmd := exec.Command("sleep", "30")
		_ = cmd.Start()
	}

	if strings.Contains(prompt, "CRASH") {
		s.emitTextDelta("Starting before crash...")
		time.Sleep(15 * time.Millisecond)
		os.Exit(1)
	}

	if idx := strings.Index(prompt, "BROWSER_HELP:"); idx >= 0 {
		reason := strings.TrimSpace(prompt[idx+len("BROWSER_HELP:"):])
		if nl := strings.IndexByte(reason, '\n'); nl >= 0 {
			reason = strings.TrimSpace(reason[:nl])
		}
		if reason == "" {
			reason = "Please sign in"
		}
		// Only a worker may ask, so the agent of a Conversation passes the request on to one.
		if !runCommand("/browser/ask-person", map[string]any{"reason": reason}) {
			runCommand("/worker/run", map[string]any{"profile": "browser", "task": "BROWSER_HELP:" + reason})
		}
		reply := "I posted a browser help request: " + reason
		s.writeJSON(map[string]any{
			"type": "message_start",
			"message": map[string]any{
				"role":       "assistant",
				"stopReason": "pending",
			},
		})
		s.emitTextDelta(reply)
		s.finishAssistant(reply, "stop", false)
		return
	}

	if _, name, ok := strings.Cut(prompt, "SAVE_FILE:"); ok {
		_ = os.WriteFile(filepath.Join(s.cwd, strings.Fields(name)[0]), []byte("saved"), 0o600)
	}

	if strings.Contains(prompt, "TOOL") {
		s.writeJSON(map[string]any{
			"type": "message_update",
			"assistantMessageEvent": map[string]any{
				"type":         "thinking_start",
				"contentIndex": 0,
			},
		})
		s.writeJSON(map[string]any{
			"type": "message_update",
			"assistantMessageEvent": map[string]any{
				"type":         "thinking_delta",
				"contentIndex": 0,
				"delta":        "Planning a web search.",
			},
		})
		s.writeJSON(map[string]any{
			"type": "message_update",
			"assistantMessageEvent": map[string]any{
				"type":         "thinking_end",
				"contentIndex": 0,
				"content":      "Planning a web search.",
			},
		})
		toolCallID := "call_" + randomID()
		args := map[string]any{"command": "attache web search '" + prompt + "'"}
		s.appendMessagePayload(map[string]any{
			"role": "assistant",
			"content": []map[string]any{
				{"type": "thinking", "thinking": "Planning a web search."},
				{"type": "toolCall", "id": toolCallID, "name": "bash", "arguments": args},
			},
		})
		s.writeJSON(map[string]any{
			"type":       "tool_execution_start",
			"toolCallId": toolCallID,
			"toolName":   "bash",
			"args":       args,
		})
		time.Sleep(10 * time.Millisecond)
		s.appendMessagePayload(map[string]any{
			"role":       "toolResult",
			"toolCallId": toolCallID,
			"toolName":   "bash",
			"content":    []map[string]any{{"type": "text", "text": "Search result for " + prompt}},
			"isError":    false,
		})
		s.writeJSON(map[string]any{
			"type":       "tool_execution_end",
			"toolCallId": toolCallID,
			"toolName":   "bash",
			"result":     map[string]any{"content": []map[string]any{{"type": "text", "text": "Search result for " + prompt}}},
			"isError":    false,
		})
	}

	if strings.Contains(prompt, "CALL_RETURN_TO_HOME") {
		s.writeJSON(map[string]any{
			"type": "message_start",
			"message": map[string]any{
				"role":       "assistant",
				"stopReason": "pending",
			},
		})
		resText, err := s.callInternalVoice("/internal/agent/voice/return-to-home", map[string]any{})
		reply := resText
		if err != nil {
			reply = "return_to_home error: " + err.Error()
		}
		s.emitTextDelta(reply)
		s.finishAssistant(reply, "stop", false)
		return
	}

	if strings.Contains(prompt, "CALL_END_CONVERSATION") {
		s.writeJSON(map[string]any{
			"type": "message_start",
			"message": map[string]any{
				"role":       "assistant",
				"stopReason": "pending",
			},
		})
		resText, err := s.callInternalVoice("/internal/agent/voice/end-conversation", map[string]any{})
		reply := resText
		if err != nil {
			reply = "end_conversation error: " + err.Error()
		}
		s.emitTextDelta(reply)
		s.finishAssistant(reply, "stop", false)
		return
	}

	if idx := strings.Index(prompt, "CALL_IDENTIFY_SPEAKER:"); idx >= 0 {
		rawJSON := strings.TrimSpace(prompt[idx+len("CALL_IDENTIFY_SPEAKER:"):])
		var payload map[string]any
		if err := json.Unmarshal([]byte(rawJSON), &payload); err != nil {
			payload = map[string]any{"member": rawJSON}
		}
		s.writeJSON(map[string]any{
			"type": "message_start",
			"message": map[string]any{
				"role":       "assistant",
				"stopReason": "pending",
			},
		})
		switched, msgText, err := s.callInternalIdentifySpeaker(payload)
		if err != nil {
			reply := "identify_speaker error: " + err.Error()
			s.emitTextDelta(reply)
			s.finishAssistant(reply, "stop", false)
			return
		}
		if switched {
			// Wait for the gateway's abort signal after stream transfer.
			select {
			case <-s.abortCh:
				s.finishAssistant("", "aborted", true)
			case <-time.After(2 * time.Second):
				s.finishAssistant("", "aborted", true)
			}
			return
		}
		s.emitTextDelta(msgText)
		s.finishAssistant(msgText, "stop", false)
		return
	}

	if strings.Contains(prompt, "PONDER") {
		update := func(kind, delta string) {
			s.writeJSON(map[string]any{
				"type":                  "message_update",
				"assistantMessageEvent": map[string]any{"type": kind, "contentIndex": 0, "delta": delta},
			})
		}
		update("thinking_start", "")
		update("thinking_delta", strings.Repeat("They want a parsnip soup recipe for tonight. ", 6))
		time.Sleep(700 * time.Millisecond)
		s.writeJSON(map[string]any{"type": "tool_execution_start", "toolCallId": "call_ponder", "toolName": "bash",
			"args": map[string]any{"command": "attache web search 'parsnip soup'"}})
		time.Sleep(50 * time.Millisecond)
		results := "1. Roasted parsnips - Example Kitchen\n   URL: https://example.com\n\n2. Rosemary oil"
		s.writeJSON(map[string]any{
			"type": "tool_execution_end", "toolCallId": "call_ponder", "toolName": "bash", "isError": false,
			"result": map[string]any{"content": []map[string]any{{"type": "text", "text": results}}},
		})
		time.Sleep(700 * time.Millisecond)
		reply := "Roast the parsnips first."
		s.emitTextDelta(reply)
		time.Sleep(300 * time.Millisecond)
		s.finishAssistant(reply, "stop", false)
		return
	}

	if strings.Contains(prompt, "LIVE_SEARCH") {
		pre := "Let me look that up for you."
		s.emitTextDelta(pre)
		s.writeJSON(map[string]any{"type": "tool_execution_start", "toolCallId": "call_live", "toolName": "bash",
			"args": map[string]any{"command": "attache web search answer"}})
		aborted := false
		select {
		case <-s.abortCh:
			aborted = true
		case <-time.After(900 * time.Millisecond):
		}
		s.writeJSON(map[string]any{"type": "tool_execution_end", "toolCallId": "call_live", "toolName": "bash"})
		if aborted {
			s.finishAssistant(pre, "aborted", true)
			return
		}
		reply := "The search found your answer."
		s.emitTextDelta(reply)
		s.finishAssistant(reply, "stop", false)
		return
	}

	if strings.Contains(prompt, "LIVE_SLOW") {
		s.writeJSON(map[string]any{
			"type": "message_start",
			"message": map[string]any{
				"role":       "assistant",
				"stopReason": "pending",
			},
		})
		pre := "Let me check that information for you right now, it will take just a moment. "
		s.emitTextDelta(pre)

		select {
		case steered := <-s.steerCh:
			tail := "Updated with: " + steered
			s.emitTextDelta(tail)
			s.finishAssistant(pre+tail, "stop", false)
			return
		case <-s.abortCh:
			s.finishAssistant(pre, "aborted", true)
			return
		case <-time.After(350 * time.Millisecond):
			tail := "Finished checking **everything** for you."
			s.emitTextDelta(tail)
			s.finishAssistant(pre+tail, "stop", false)
			return
		}
	}

	if strings.Contains(prompt, "SLOW") {
		s.writeJSON(map[string]any{
			"type": "message_start",
			"message": map[string]any{
				"role":       "assistant",
				"stopReason": "pending",
			},
		})
		s.emitTextDelta("Working... ")

		select {
		case steered := <-s.steerCh:
			reply := "Working... Steered to: " + steered
			s.emitTextDelta("Steered to: " + steered)
			s.finishAssistant(reply, "stop", false)
			return
		case <-s.abortCh:
			s.finishAssistant("Working... ", "aborted", true)
			return
		case <-time.After(3 * time.Second):
			s.emitTextDelta("done slowly.")
			s.finishAssistant("Working... done slowly.", "stop", false)
			return
		}
	}

	var reply string
	switch {
	case strings.Contains(prompt, "ASK_WHO_IS_THIS"):
		reply = "Who is this?"
	case strings.Contains(prompt, "ASK_QUESTION"):
		reply = "Shall I start?"
	case strings.Contains(prompt, "REPORT_MEMBER"):
		reply = fmt.Sprintf("Member %s heard: %s", os.Getenv("ATTACHE_MEMBER"), prompt)
	case strings.Contains(prompt, "HUGE"):
		reply = "HUGE:" + strings.Repeat("A", 128*1024)
	case strings.Contains(prompt, "MARKDOWN"):
		reply = "First paragraph.\n\n```go\nfunc main() {\n\tprintln(\"hi\")\n}\n```\n\n<script>alert(1)</script>\n\nTrailing paragraph."
	default:
		reply = "Echo: " + prompt
	}

	s.writeJSON(map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"role":       "assistant",
			"stopReason": "pending",
		},
	})

	// Emit text in chunks so streaming behavior is exercised.
	chunkSize := 12
	if len(reply) > 1024 {
		chunkSize = len(reply) // Single >128KiB line for HUGE test.
	}
	for i := 0; i < len(reply); i += chunkSize {
		end := min(i+chunkSize, len(reply))
		s.emitTextDelta(reply[i:end])
		if len(reply) <= 1024 {
			time.Sleep(5 * time.Millisecond)
		}
	}

	s.finishAssistant(reply, "stop", false)
}

// runCommand does what an attache command in the agent's shell would do.
func runCommand(path string, request any) bool {
	socket := os.Getenv(localsocket.ConversationEnv)
	if socket == "" {
		return false
	}
	payload, _ := json.Marshal(request)
	resp, err := localsocket.Client(socket, 0).Post("http://attache"+path, "application/json", bytes.NewReader(payload))
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode == http.StatusOK
}

func (s *fakeState) emitTextDelta(delta string) {
	s.writeJSON(map[string]any{
		"type": "message_update",
		"assistantMessageEvent": map[string]any{
			"type":         "text_delta",
			"contentIndex": 0,
			"delta":        delta,
		},
	})
}

func (s *fakeState) finishAssistant(fullText, stopReason string, aborted bool) {
	s.appendMessageEntry("assistant", fullText)
	s.writeJSON(map[string]any{
		"type": "message_end",
		"message": map[string]any{
			"role":       "assistant",
			"stopReason": stopReason,
			"content":    []map[string]any{{"type": "text", "text": fullText}},
		},
	})
	s.writeJSON(map[string]any{"type": "turn_end"})
	s.writeJSON(map[string]any{"type": "agent_end", "willRetry": false})
	// Clear streaming state before emitting agent_settled so an immediate follow-up prompt never races.
	s.mu.Lock()
	s.isStreaming = false
	s.mu.Unlock()
	// Authoritative completion signal.
	s.writeJSON(map[string]any{"type": "agent_settled", "aborted": aborted})
}

func (s *fakeState) callInternalVoice(path string, payload map[string]any) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(os.Getenv("ATTACHE_INTERNAL_URL")), "/")
	token := strings.TrimSpace(os.Getenv("ATTACHE_AGENT_TOKEN"))
	if base == "" || token == "" {
		return "", errors.New("missing ATTACHE_INTERNAL_URL or ATTACHE_AGENT_TOKEN")
	}
	b, _ := json.Marshal(payload)
	req, err := http.NewRequest(http.MethodPost, base+path, bytes.NewReader(b))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var parsed struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(raw, &parsed)
	return parsed.Message, nil
}

func (s *fakeState) callInternalIdentifySpeaker(payload map[string]any) (bool, string, error) {
	base := strings.TrimRight(strings.TrimSpace(os.Getenv("ATTACHE_INTERNAL_URL")), "/")
	token := strings.TrimSpace(os.Getenv("ATTACHE_AGENT_TOKEN"))
	if base == "" || token == "" {
		return false, "", errors.New("missing ATTACHE_INTERNAL_URL or ATTACHE_AGENT_TOKEN")
	}
	b, _ := json.Marshal(payload)
	req, err := http.NewRequest(http.MethodPost, base+"/internal/agent/voice/identify-speaker", bytes.NewReader(b))
	if err != nil {
		return false, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return false, "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false, "", fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var parsed struct {
		Switched bool   `json:"switched"`
		Message  string `json:"message"`
	}
	_ = json.Unmarshal(raw, &parsed)
	return parsed.Switched, parsed.Message, nil
}

func randomID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

var dateLine = regexp.MustCompile(`^\[[A-Z][a-z]+day, [A-Z][a-z]+ \d+, \d{4}\]\n`)

// withoutDate drops the date that Attaché puts above each message, as the
// simulated answers repeat the message.
func withoutDate(message any) string {
	text, _ := message.(string)
	return dateLine.ReplaceAllString(text, "")
}
