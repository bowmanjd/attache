package agent

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/bowmanjd/attache/internal/localsocket"
	"github.com/bowmanjd/attache/internal/thinking"
)

const (
	defaultIdleTimeout   = 15 * time.Minute
	defaultShutdownGrace = 5 * time.Second
	childOOMScoreAdj     = 700
)

type DeliveryMode string

const (
	DeliveryDefault  DeliveryMode = ""
	DeliverySteer    DeliveryMode = "steer"
	DeliveryFollowUp DeliveryMode = "follow_up"
)

type EventKind string

const (
	EventAnswerDelta      EventKind = "answer_delta"
	EventAnswerStatus     EventKind = "answer_status"
	EventThinkingDelta    EventKind = "thinking_delta"
	EventToolFinished     EventKind = "tool_finished"
	EventTurnCompleted    EventKind = "turn_completed"
	EventTurnAborted      EventKind = "turn_aborted"
	EventTurnError        EventKind = "turn_error"
	EventQueueChanged     EventKind = "queue_changed"
	EventConversationFile EventKind = "conversation_file"
	EventCompacted        EventKind = "compacted"
	EventModelChanged     EventKind = "model_changed"
)

// thinkingChunkSize groups thinking text so that it is not one event per token.
const thinkingChunkSize = 200

type ToolSummary struct {
	Count       int      `json:"count"`
	Names       []string `json:"names,omitempty"`
	HasThinking bool     `json:"has_thinking,omitempty"`
	TraceToken  string   `json:"trace_token,omitempty"`
}

type Event struct {
	ConversationID       string
	Kind                 EventKind
	Delta                string
	StatusText           string
	ToolName             string // set on EventAnswerStatus when a tool starts, and on EventToolFinished
	ToolCommand          string // set with ToolName when the tool is a shell command
	ToolOutput           string // set on EventToolFinished, which is not sent for failed tools
	FinalText            string
	ErrorMessage         string
	ToolSummary          *ToolSummary
	ConversationFilePath string
	SteeringCount        int
	FollowUpCount        int
	ModelProvider        string
	ModelID              string
	ThinkingLevel        string
}

type AvailableModel struct {
	Provider       string
	ModelID        string
	DisplayName    string
	SupportsImages bool
	Reasoning      bool
	ThinkingLevels []string
}

type SlashCommand struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Source      string `json:"source,omitempty"`
}

// ImageAttachment carries raw image bytes and MIME type to the agent boundary.
type ImageAttachment struct {
	MimeType string
	Data     []byte
}

type ConversationSpec struct {
	ConversationID       string
	Owner                string
	BrowserProfile       string
	Origin               string
	VoiceSatelliteID     string
	AgentDir             string
	ConversationFilePath string
	Provider             string
	ModelID              string
	ThinkingLevel        string
	AppendSystemPrompt   string
}

type CallbackScope struct {
	ConversationID   string `json:"conversation_id"`
	Owner            string `json:"owner"`
	BrowserProfile   string `json:"browser_profile"`
	Origin           string `json:"origin"`
	VoiceSatelliteID string `json:"satellite_id,omitempty"`
}

type ManagerConfig struct {
	Binary         string
	SessionsDir    string
	Extensions     []string
	VoiceExtension string
	Skills         []string
	Tools          string
	Provider       string
	Model          string
	APIKey         string
	InternalURL    string
	AttacheBinary  string
	JailPolicyPath string
	ProxyURL       string
	ProxyToken     string
	ProxyTokenFile string
	CAFile         string
	CABundleFile   string
	NoProxy        string
	IdleTimeout    time.Duration
	ShutdownGrace  time.Duration
	ExtraEnv       []string
	// SocketsDir holds one socket for each running agent process, where its shell
	// commands reach CommandHandler. Empty turns the sockets off.
	SocketsDir string
	OnEvent    func(Event)
}

// CommandHandler answers a shell command that belongs to the Conversation in scope.
type CommandHandler func(w http.ResponseWriter, r *http.Request, scope CallbackScope)

// Manager coordinates per-Conversation agent child processes.
// This package is the sole boundary knowing the pi --mode rpc wire protocol.
type Manager struct {
	cfg ManagerConfig

	mu           sync.Mutex
	shuttingDown bool
	actors       map[string]*actor
	tokens       map[string]*actor
	cmdSeq       atomic.Uint64
	commands     atomic.Pointer[CommandHandler]
}

func NewManager(cfg ManagerConfig) *Manager {
	if strings.TrimSpace(cfg.Binary) == "" {
		cfg.Binary = "pi"
	}
	if strings.TrimSpace(cfg.Tools) == "" {
		cfg.Tools = "read,bash,edit,write,grep,find,ls"
	}
	if cfg.IdleTimeout <= 0 {
		cfg.IdleTimeout = defaultIdleTimeout
	}
	if cfg.ShutdownGrace <= 0 {
		cfg.ShutdownGrace = defaultShutdownGrace
	}
	if cfg.SocketsDir != "" {
		// A sandbox can only hide a directory that exists when it starts. Keep an
		// existing one, because running sandboxes have mounted over it.
		if err := os.MkdirAll(cfg.SocketsDir, 0o700); err != nil {
			slog.Warn("could not create the directory for conversation sockets", "error", err)
		}
		stale, _ := filepath.Glob(filepath.Join(cfg.SocketsDir, "*.sock"))
		for _, path := range stale {
			_ = os.Remove(path)
		}
	}
	return &Manager{
		cfg:    cfg,
		actors: make(map[string]*actor),
		tokens: make(map[string]*actor),
	}
}

func (m *Manager) IsRunning(conversationID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.actors[conversationID]
	return ok && !a.isExited()
}

func (m *Manager) IsStreaming(conversationID string) bool {
	m.mu.Lock()
	a, ok := m.actors[conversationID]
	m.mu.Unlock()
	if !ok {
		return false
	}
	return a.isStreaming()
}

// HasActiveTurns reports whether any managed Conversation process is currently
// running an active turn (including tool execution when GPU slots may be idle).
func (m *Manager) HasActiveTurns() bool {
	return m.HasActiveTurnsExcluding("")
}

// HasActiveTurnsExcluding reports whether any managed Conversation process other
// than excludeConvID is currently running an active turn.
func (m *Manager) HasActiveTurnsExcluding(excludeConvID string) bool {
	m.mu.Lock()
	actors := make([]*actor, 0, len(m.actors))
	for _, a := range m.actors {
		// A worker counts as part of the Conversation it works for.
		if excludeConvID != "" && a.scope.ConversationID == excludeConvID {
			continue
		}
		actors = append(actors, a)
	}
	m.mu.Unlock()
	for _, a := range actors {
		if !a.isExited() && a.isStreaming() {
			return true
		}
	}
	return false
}

// SetCommandHandler sets what answers the shell commands of every agent process.
func (m *Manager) SetCommandHandler(h CommandHandler) {
	m.commands.Store(&h)
}

// listenForCommands opens the socket of one agent process. Whoever can open it
// speaks for that process's Conversation, so the sandbox shows a command no other.
// A nil handler stands for the one that all Conversations share.
func (m *Manager) listenForCommands(token string, handler CommandHandler) (*http.Server, string) {
	if m.cfg.SocketsDir == "" {
		return nil, ""
	}
	path := filepath.Join(m.cfg.SocketsDir, randomHex(8)+".sock")
	srv, err := localsocket.Listen(path, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		answer := handler
		if shared := m.commands.Load(); answer == nil && shared != nil {
			answer = *shared
		}
		scope, err := m.BeginCallback(token)
		if err != nil || answer == nil {
			http.Error(w, "this conversation is not accepting commands", http.StatusServiceUnavailable)
			return
		}
		defer m.EndCallback(token)
		answer(w, r, scope)
	}))
	if err != nil {
		slog.Warn("shell commands cannot reach Attaché", "error", err)
		return nil, ""
	}
	return srv, path
}

// CommandHandlerForTest returns what answers the shell commands of every agent process.
func (m *Manager) CommandHandlerForTest() CommandHandler {
	return *m.commands.Load()
}

// SocketForTest exposes the socket path of a running agent process.
func (m *Manager) SocketForTest(conversationID string) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.actors[conversationID]
	if !ok {
		return "", false
	}
	return a.socketPath, true
}

// ActiveTokenForTest exposes the per-process ephemeral callback token for automated tests.
func (m *Manager) ActiveTokenForTest(conversationID string) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.actors[conversationID]
	if !ok {
		return "", false
	}
	return a.token, true
}

// BeginCallback validates an ephemeral agent callback token and increments the
// actor's in-flight callback counter so idle shutdown waits until callbacks finish.
func (m *Manager) BeginCallback(token string) (CallbackScope, error) {
	m.mu.Lock()
	a, ok := m.tokens[token]
	m.mu.Unlock()
	if !ok || a.isExited() {
		return CallbackScope{}, errors.New("invalid agent token")
	}
	a.stateMu.Lock()
	a.inFlightCallbacks++
	a.lastActive = time.Now()
	a.stateMu.Unlock()
	return a.scope, nil
}

func (m *Manager) EndCallback(token string) {
	m.mu.Lock()
	a, ok := m.tokens[token]
	m.mu.Unlock()
	if !ok {
		return
	}
	a.stateMu.Lock()
	if a.inFlightCallbacks > 0 {
		a.inFlightCallbacks--
	}
	a.lastActive = time.Now()
	a.stateMu.Unlock()
}

// withDate puts today's date above a message. A local model often misread the
// same date in the system prompt, and there it would also empty the model
// server's cache every day.
func withDate(message string, now time.Time) string {
	if strings.HasPrefix(message, "/") {
		return message // pi only recognizes a command at the start
	}
	return now.Format("[Monday, January 2, 2006]") + "\n" + message
}

func (m *Manager) SendPrompt(ctx context.Context, spec ConversationSpec, message string, delivery DeliveryMode, images ...ImageAttachment) error {
	a, err := m.getOrSpawn(spec)
	if err != nil {
		return err
	}

	message = withDate(message, time.Now())
	encodedImages := encodeWireImages(images)

	if a.isStreaming() {
		cmdType := "steer"
		if delivery == DeliveryFollowUp {
			cmdType = "follow_up"
		}
		payload := map[string]any{
			"type":    cmdType,
			"message": message,
		}
		if len(encodedImages) > 0 {
			payload["images"] = encodedImages
		}
		resp, err := a.call(ctx, payload)
		if err != nil {
			return err
		}
		if !resp.Success {
			return errors.New(resp.Error)
		}
		return nil
	}

	return a.startTurn(ctx, message, encodedImages)
}

// startTurn sends a prompt to an agent process that is not working on another one.
func (a *actor) startTurn(ctx context.Context, message string, encodedImages []map[string]any) error {
	a.stateMu.Lock()
	a.turnActive = true
	a.settled = false
	a.textBuf.Reset()
	a.tools = nil
	a.toolCallIDs = nil
	a.entryIDs = nil
	a.hasThinking = false
	a.lastActive = time.Now()
	a.stateMu.Unlock()

	payload := map[string]any{
		"type":    "prompt",
		"message": message,
	}
	if len(encodedImages) > 0 {
		payload["images"] = encodedImages
	}

	resp, err := a.call(ctx, payload)
	if err != nil {
		a.stateMu.Lock()
		a.turnActive = false
		a.settled = true
		a.stateMu.Unlock()
		return err
	}
	if !resp.Success {
		a.stateMu.Lock()
		a.turnActive = false
		a.settled = true
		a.stateMu.Unlock()
		return errors.New(resp.Error)
	}

	var data struct {
		Disposition string `json:"disposition"`
	}
	_ = json.Unmarshal(resp.Data, &data)
	if data.Disposition == "handled" {
		a.stateMu.Lock()
		a.turnActive = false
		a.settled = true
		a.lastActive = time.Now()
		a.stateMu.Unlock()
	}

	return nil
}

func encodeWireImages(images []ImageAttachment) []map[string]any {
	if len(images) == 0 {
		return nil
	}
	out := make([]map[string]any, 0, len(images))
	for _, img := range images {
		if len(img.Data) == 0 || strings.TrimSpace(img.MimeType) == "" {
			continue
		}
		out = append(out, map[string]any{
			"type":     "image",
			"data":     base64.StdEncoding.EncodeToString(img.Data),
			"mimeType": img.MimeType,
		})
	}
	return out
}

// Stop sends clear_queue followed by abort to an active Conversation process.
func (m *Manager) Stop(ctx context.Context, conversationID string) error {
	m.mu.Lock()
	a, ok := m.actors[conversationID]
	m.mu.Unlock()
	if !ok || a.isExited() {
		return nil
	}
	_, _ = a.call(ctx, map[string]any{"type": "clear_queue"})
	resp, err := a.call(ctx, map[string]any{"type": "abort"})
	if err != nil {
		return err
	}
	if !resp.Success {
		return errors.New(resp.Error)
	}
	return nil
}

// CloseConversation shuts down any active process for conversationID, waits for
// exit, and returns the process's known on-disk session file path if any.
func (m *Manager) CloseConversation(ctx context.Context, conversationID string) (string, error) {
	m.mu.Lock()
	a, ok := m.actors[conversationID]
	m.mu.Unlock()
	if !ok {
		return "", nil
	}

	a.stateMu.Lock()
	sessionFile := a.sessionFile
	a.stateMu.Unlock()

	a.gracefulShutdown(ctx, m.cfg.ShutdownGrace)

	a.stateMu.Lock()
	if a.sessionFile != "" {
		sessionFile = a.sessionFile
	}
	a.stateMu.Unlock()
	return sessionFile, nil
}

func (m *Manager) Compact(ctx context.Context, spec ConversationSpec) error {
	a, err := m.getOrSpawn(spec)
	if err != nil {
		return err
	}
	resp, err := a.call(ctx, map[string]any{"type": "compact"})
	if err != nil {
		return err
	}
	if !resp.Success {
		return errors.New(resp.Error)
	}
	m.emit(Event{
		ConversationID: spec.ConversationID,
		Kind:           EventCompacted,
	})
	return nil
}

func (m *Manager) ListSlashCommands(ctx context.Context, spec ConversationSpec) ([]SlashCommand, error) {
	a, err := m.getOrSpawn(spec)
	if err != nil {
		return nil, err
	}
	resp, err := a.call(ctx, map[string]any{"type": "get_commands"})
	if err != nil {
		return nil, err
	}
	if !resp.Success {
		return nil, errors.New(resp.Error)
	}
	var payload struct {
		Commands []SlashCommand `json:"commands"`
	}
	if err := json.Unmarshal(resp.Data, &payload); err != nil {
		return nil, err
	}
	return payload.Commands, nil
}

// ListAvailableModels queries the Conversation's agent process for all models
// registered in its runtime (including owner extension models).
func (m *Manager) ListAvailableModels(ctx context.Context, spec ConversationSpec) ([]AvailableModel, error) {
	a, err := m.getOrSpawn(spec)
	if err != nil {
		return nil, err
	}
	resp, err := a.call(ctx, map[string]any{"type": "get_available_models"})
	if err != nil {
		return nil, err
	}
	if !resp.Success {
		return nil, errors.New(resp.Error)
	}
	var payload struct {
		Models []struct {
			ID               string         `json:"id"`
			Name             string         `json:"name"`
			Provider         string         `json:"provider"`
			Reasoning        bool           `json:"reasoning"`
			Input            []string       `json:"input"`
			ThinkingLevelMap map[string]any `json:"thinkingLevelMap"`
		} `json:"models"`
	}
	if err := json.Unmarshal(resp.Data, &payload); err != nil {
		return nil, err
	}
	out := make([]AvailableModel, 0, len(payload.Models))
	for _, item := range payload.Models {
		if strings.TrimSpace(item.ID) == "" || strings.TrimSpace(item.Provider) == "" {
			continue
		}
		supportsImages := false
		for _, mod := range item.Input {
			if strings.EqualFold(strings.TrimSpace(mod), "image") {
				supportsImages = true
				break
			}
		}
		display := strings.TrimSpace(item.Name)
		if display == "" {
			display = item.ID
		}
		var levels []string
		if !item.Reasoning {
			levels = []string{"off"}
		} else {
			levels = supportedThinkingLevels(item.ThinkingLevelMap)
		}
		out = append(out, AvailableModel{
			Provider:       strings.TrimSpace(item.Provider),
			ModelID:        strings.TrimSpace(item.ID),
			DisplayName:    display,
			SupportsImages: supportsImages,
			Reasoning:      item.Reasoning,
			ThinkingLevels: levels,
		})
	}
	return out, nil
}

// SetModel updates the active model on a running Conversation process.
// If no process is currently running for conversationID, it returns nil so the
// next spawn picks up the updated ConversationSpec.
func (m *Manager) SetModel(ctx context.Context, conversationID, provider, modelID string) error {
	m.mu.Lock()
	a, ok := m.actors[conversationID]
	m.mu.Unlock()
	if !ok || a.isExited() {
		return nil
	}
	resp, err := a.call(ctx, map[string]any{
		"type":     "set_model",
		"provider": provider,
		"modelId":  modelID,
	})
	if err != nil {
		return err
	}
	if !resp.Success {
		return errors.New(resp.Error)
	}
	return nil
}

// supportedThinkingLevels applies pi's rules: a null entry hides a level, and
// xhigh and max are offered only when the model maps them.
func supportedThinkingLevels(levelMap map[string]any) []string {
	var levels []string
	for _, level := range thinking.Levels {
		value, mapped := levelMap[level]
		if mapped && value == nil {
			continue
		}
		if !mapped && (level == "xhigh" || level == "max") {
			continue
		}
		levels = append(levels, level)
	}
	return levels
}

// SetThinkingLevel updates the thinking level on a running Conversation process.
// If no process is currently running for conversationID, it returns nil so the
// next spawn picks up the updated ConversationSpec.
func (m *Manager) SetThinkingLevel(ctx context.Context, conversationID, level string) error {
	m.mu.Lock()
	a, ok := m.actors[conversationID]
	m.mu.Unlock()
	if !ok || a.isExited() {
		return nil
	}
	resp, err := a.call(ctx, map[string]any{
		"type":  "set_thinking_level",
		"level": level,
	})
	if err != nil {
		return err
	}
	if !resp.Success {
		return errors.New(resp.Error)
	}
	return nil
}

// Shutdown stops accepting new prompts, sends clear_queue and abort, closes stdin
// on every active child process, and waits for clean exit with SIGTERM fallback.
func (m *Manager) Shutdown(ctx context.Context) error {
	m.mu.Lock()
	m.shuttingDown = true
	active := make([]*actor, 0, len(m.actors))
	for _, a := range m.actors {
		active = append(active, a)
	}
	m.mu.Unlock()

	var wg sync.WaitGroup
	for _, a := range active {
		wg.Add(1)
		go func(act *actor) {
			defer wg.Done()
			act.gracefulShutdown(ctx, m.cfg.ShutdownGrace)
		}(a)
	}
	wg.Wait()
	return nil
}

func (m *Manager) getOrSpawn(spec ConversationSpec) (*actor, error) {
	for {
		m.mu.Lock()
		if m.shuttingDown {
			m.mu.Unlock()
			return nil, errors.New("agent manager is shutting down")
		}
		existing, ok := m.actors[spec.ConversationID]
		if ok {
			if !existing.isClosingOrExited() {
				m.mu.Unlock()
				return existing, nil
			}
			doneCh := existing.doneCh
			m.mu.Unlock()
			<-doneCh
			continue
		}

		act, err := m.spawnLocked(spec)
		if err != nil {
			m.mu.Unlock()
			return nil, err
		}
		m.actors[spec.ConversationID] = act
		m.tokens[act.token] = act
		m.mu.Unlock()

		// Capture sessionFile path early if pi reports one before the first prompt.
		go act.syncSessionFile()
		return act, nil
	}
}

func (m *Manager) spawnLocked(spec ConversationSpec) (*actor, error) {
	if m.cfg.SessionsDir != "" {
		if err := os.MkdirAll(m.cfg.SessionsDir, 0o750); err != nil {
			return nil, fmt.Errorf("create sessions dir: %w", err)
		}
	}
	if spec.AgentDir != "" {
		if err := os.MkdirAll(spec.AgentDir, 0o750); err != nil {
			return nil, fmt.Errorf("create agent dir: %w", err)
		}
	}

	args := []string{"--mode", "rpc"}
	if m.cfg.SessionsDir != "" {
		args = append(args, "--session-dir", m.cfg.SessionsDir)
	}
	if spec.ConversationFilePath != "" {
		args = append(args, "--session", spec.ConversationFilePath)
	}
	if spec.AgentDir != "" {
		args = append(args, "--agent-dir", spec.AgentDir)
	}
	if toolsFlag := formatPiToolsFlag(m.cfg.Tools); toolsFlag != "" {
		args = append(args, "--tools", toolsFlag)
	}
	provider := strings.TrimSpace(spec.Provider)
	if provider == "" {
		provider = m.cfg.Provider
	}
	modelID := strings.TrimSpace(spec.ModelID)
	if modelID == "" {
		modelID = m.cfg.Model
	}
	if provider != "" {
		args = append(args, "--provider", provider)
	}
	if modelID != "" {
		args = append(args, "--model", modelID)
	}
	if strings.TrimSpace(spec.ThinkingLevel) != "" {
		args = append(args, "--thinking", strings.TrimSpace(spec.ThinkingLevel))
	}
	if m.cfg.APIKey != "" {
		args = append(args, "--api-key", m.cfg.APIKey)
	}
	for _, ext := range m.cfg.Extensions {
		args = append(args, "--extension", ext)
	}
	if spec.Origin == "voice_live" && strings.TrimSpace(m.cfg.VoiceExtension) != "" {
		args = append(args, "--extension", strings.TrimSpace(m.cfg.VoiceExtension))
	}
	for _, skill := range m.cfg.Skills {
		args = append(args, "--skill", skill)
	}
	if prompt := strings.TrimSpace(spec.AppendSystemPrompt); prompt != "" {
		args = append(args, "--append-system-prompt", prompt)
	}

	browserProfile := spec.BrowserProfile
	if browserProfile == "" {
		browserProfile = spec.Owner
	}
	return m.startProcess(processSpec{
		id:          spec.ConversationID,
		args:        args,
		sessionFile: spec.ConversationFilePath,
		policyPath:  m.cfg.JailPolicyPath,
		onEvent:     m.emit,
		scope: CallbackScope{
			ConversationID:   spec.ConversationID,
			Owner:            spec.Owner,
			BrowserProfile:   browserProfile,
			Origin:           spec.Origin,
			VoiceSatelliteID: spec.VoiceSatelliteID,
		},
	})
}

// processSpec is what differs between the agent processes of Conversations and workers.
type processSpec struct {
	id          string
	args        []string
	dir         string // empty for the directory of Attaché itself
	sessionFile string
	policyPath  string
	handler     CommandHandler // nil for the one that all Conversations share
	scope       CallbackScope
	onEvent     func(Event)
}

func (m *Manager) startProcess(spec processSpec) (*actor, error) {
	token := randomHex(24)
	cmd := exec.Command(m.cfg.Binary, spec.args...)
	cmd.Dir = spec.dir
	cmd.Env = m.buildChildEnv(spec.scope, spec.policyPath, token)
	commands, socketPath := m.listenForCommands(token, spec.handler)
	if commands != nil {
		cmd.Env = append(cmd.Env, localsocket.ConversationEnv+"="+socketPath)
	}
	started := false
	defer func() {
		if !started && commands != nil {
			_ = commands.Close()
		}
	}()

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("stdout pipe: %w", err)
	}
	cmd.Stderr = io.Discard

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start agent process: %w", err)
	}
	started = true
	setChildOOMScoreAdj(cmd.Process.Pid, childOOMScoreAdj)

	act := &actor{
		mgr:            m,
		onEvent:        spec.onEvent,
		conversationID: spec.id,
		token:          token,
		scope:          spec.scope,
		commands:       commands,
		socketPath:     socketPath,
		cmd:            cmd,
		stdin:          stdin,
		stdout:         stdout,
		pending:        make(map[string]chan rpcResponse),
		settled:        true,
		lastActive:     time.Now(),
		sessionFile:    spec.sessionFile,
		doneCh:         make(chan struct{}),
		stopIdleCh:     make(chan struct{}),
	}

	go act.readLoop()
	go act.idleLoop()

	return act, nil
}

func (m *Manager) buildChildEnv(scope CallbackScope, policyPath, token string) []string {
	// Keep child environment minimal so gateway secrets are never passed to agent processes.
	allowKeys := []string{"PATH", "HOME", "LANG", "TZ", "TMPDIR", "USER", "XDG_CONFIG_HOME", "XDG_CACHE_HOME"}
	env := make([]string, 0, len(allowKeys)+len(m.cfg.ExtraEnv)+16)
	for _, k := range allowKeys {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	for _, entry := range os.Environ() {
		if strings.HasPrefix(entry, "LC_") {
			env = append(env, entry)
		}
	}

	env = append(env,
		"ATTACHE_AGENT_TOKEN="+token,
		"ATTACHE_MEMBER="+scope.Owner,
		"ATTACHE_ORIGIN="+scope.Origin,
	)
	if m.cfg.InternalURL != "" {
		env = append(env, "ATTACHE_INTERNAL_URL="+m.cfg.InternalURL)
	}
	if m.cfg.AttacheBinary != "" {
		env = append(env, "ATTACHE_BIN="+m.cfg.AttacheBinary)
	}
	if policyPath != "" {
		env = append(env, "ATTACHE_JAIL_POLICY="+policyPath)
	}

	proxyToken := m.cfg.ProxyToken
	if m.cfg.ProxyTokenFile != "" {
		if raw, err := os.ReadFile(m.cfg.ProxyTokenFile); err == nil {
			if trimmed := strings.TrimSpace(string(raw)); trimmed != "" {
				proxyToken = trimmed
			}
		}
	}
	if m.cfg.ProxyURL != "" && proxyToken != "" {
		proxyVal := strings.Replace(m.cfg.ProxyURL, "://", "://attache:"+proxyToken+"@", 1)
		env = append(env,
			"HTTPS_PROXY="+proxyVal,
			"https_proxy="+proxyVal,
			"NODE_USE_ENV_PROXY=1",
		)
	}
	if m.cfg.CAFile != "" {
		env = append(env, "NODE_EXTRA_CA_CERTS="+m.cfg.CAFile)
	}
	if m.cfg.CABundleFile != "" {
		env = append(env, "SSL_CERT_FILE="+m.cfg.CABundleFile)
	}
	if m.cfg.NoProxy != "" {
		env = append(env, "NO_PROXY="+m.cfg.NoProxy, "no_proxy="+m.cfg.NoProxy)
	}
	env = append(env, m.cfg.ExtraEnv...)
	return env
}

func (m *Manager) emit(evt Event) {
	if m.cfg.OnEvent != nil {
		m.cfg.OnEvent(evt)
	}
}

func (m *Manager) removeActor(a *actor) {
	m.mu.Lock()
	if cur, ok := m.actors[a.conversationID]; ok && cur == a {
		delete(m.actors, a.conversationID)
	}
	delete(m.tokens, a.token)
	m.mu.Unlock()
}

type rpcResponse struct {
	ID      string          `json:"id"`
	Type    string          `json:"type"`
	Command string          `json:"command"`
	Success bool            `json:"success"`
	Error   string          `json:"error"`
	Data    json.RawMessage `json:"data"`
}

type actor struct {
	mgr            *Manager
	onEvent        func(Event)
	conversationID string // the ID of the task for a worker
	token          string
	scope          CallbackScope
	commands       *http.Server // nil without a socket
	socketPath     string

	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.ReadCloser

	writeMu sync.Mutex

	pendingMu sync.Mutex
	pending   map[string]chan rpcResponse

	stateMu           sync.Mutex
	settled           bool
	turnActive        bool
	queuedCount       int
	inFlightCmds      int
	inFlightCallbacks int
	lastActive        time.Time
	sessionFile       string
	textBuf           strings.Builder
	tools             []string
	toolCallIDs       []string
	toolCommands      map[string]string // by tool call ID, for tools that are running
	entryIDs          []string
	hasThinking       bool
	thinkingBuf       strings.Builder
	closing           bool
	exited            bool

	closeOnce  sync.Once
	doneCh     chan struct{}
	stopIdleCh chan struct{}
}

func (a *actor) isStreaming() bool {
	a.stateMu.Lock()
	defer a.stateMu.Unlock()
	return a.turnActive || !a.settled
}

func (a *actor) isExited() bool {
	a.stateMu.Lock()
	defer a.stateMu.Unlock()
	return a.exited
}

func (a *actor) isClosingOrExited() bool {
	a.stateMu.Lock()
	defer a.stateMu.Unlock()
	return a.closing || a.exited
}

func (a *actor) call(ctx context.Context, payload map[string]any) (rpcResponse, error) {
	id := fmt.Sprintf("req-%d", a.mgr.cmdSeq.Add(1))
	payload["id"] = id

	respCh := make(chan rpcResponse, 1)
	a.pendingMu.Lock()
	a.pending[id] = respCh
	a.pendingMu.Unlock()

	a.stateMu.Lock()
	a.inFlightCmds++
	a.lastActive = time.Now()
	a.stateMu.Unlock()

	defer func() {
		a.pendingMu.Lock()
		delete(a.pending, id)
		a.pendingMu.Unlock()

		a.stateMu.Lock()
		if a.inFlightCmds > 0 {
			a.inFlightCmds--
		}
		a.lastActive = time.Now()
		a.stateMu.Unlock()
	}()

	if err := a.writeLine(payload); err != nil {
		return rpcResponse{}, err
	}

	select {
	case resp, ok := <-respCh:
		if !ok {
			return rpcResponse{}, errors.New("agent process exited before replying")
		}
		return resp, nil
	case <-a.doneCh:
		return rpcResponse{}, errors.New("agent process exited before replying")
	case <-ctx.Done():
		return rpcResponse{}, ctx.Err()
	}
}

func (a *actor) writeLine(payload map[string]any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	a.writeMu.Lock()
	defer a.writeMu.Unlock()
	_, err = a.stdin.Write(raw)
	return err
}

func (a *actor) syncSessionFile() {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	resp, err := a.call(ctx, map[string]any{"type": "get_state"})
	if err != nil || !resp.Success {
		return
	}
	var st struct {
		SessionFile string `json:"sessionFile"`
	}
	if err := json.Unmarshal(resp.Data, &st); err != nil || st.SessionFile == "" {
		return
	}
	a.stateMu.Lock()
	changed := st.SessionFile != a.sessionFile
	a.sessionFile = st.SessionFile
	a.stateMu.Unlock()
	if changed {
		a.onEvent(Event{
			ConversationID:       a.conversationID,
			Kind:                 EventConversationFile,
			ConversationFilePath: st.SessionFile,
		})
	}
}

func (a *actor) readLoop() {
	defer func() {
		waitErr := a.cmd.Wait()

		a.stateMu.Lock()
		wasClosing := a.closing
		wasActive := a.turnActive || !a.settled
		a.exited = true
		a.turnActive = false
		a.settled = true
		a.stateMu.Unlock()

		// Unblock any pending RPC callers.
		a.pendingMu.Lock()
		for id, ch := range a.pending {
			close(ch)
			delete(a.pending, id)
		}
		a.pendingMu.Unlock()

		a.mgr.removeActor(a)
		if a.commands != nil {
			_ = a.commands.Close()
		}
		close(a.stopIdleCh)
		close(a.doneCh)

		if !wasClosing && (wasActive || waitErr != nil) {
			msg := "Atty stopped unexpectedly before finishing the answer."
			if waitErr != nil {
				msg = fmt.Sprintf("Atty stopped unexpectedly (%v).", waitErr)
			}
			a.onEvent(Event{
				ConversationID: a.conversationID,
				Kind:           EventTurnError,
				ErrorMessage:   msg,
			})
		}
	}()

	// Use bufio.Reader.ReadBytes('\n') rather than bufio.Scanner so lines >64 KiB never stall or fail.
	reader := bufio.NewReaderSize(a.stdout, 256*1024)
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			trimmed := strings.TrimRight(string(line), "\r\n")
			if trimmed != "" {
				a.handleRecord([]byte(trimmed))
			}
		}
		if err != nil {
			return
		}
	}
}

func (a *actor) handleRecord(raw []byte) {
	var envelope struct {
		Type string `json:"type"`
		ID   string `json:"id"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return
	}

	switch envelope.Type {
	case "response":
		var resp rpcResponse
		if err := json.Unmarshal(raw, &resp); err != nil {
			return
		}
		if resp.ID != "" {
			a.pendingMu.Lock()
			ch, ok := a.pending[resp.ID]
			a.pendingMu.Unlock()
			if ok {
				ch <- resp
			}
		}

	case "extension_ui_request":
		var req struct {
			ID         string `json:"id"`
			Method     string `json:"method"`
			StatusKey  string `json:"statusKey"`
			StatusText string `json:"statusText"`
		}
		if err := json.Unmarshal(raw, &req); err != nil {
			return
		}
		switch req.Method {
		case "setStatus":
			if req.StatusKey == "attache-model" && strings.TrimSpace(req.StatusText) != "" {
				var info struct {
					Provider      string `json:"provider"`
					ModelID       string `json:"modelId"`
					ThinkingLevel string `json:"thinkingLevel"`
				}
				if err := json.Unmarshal([]byte(req.StatusText), &info); err == nil {
					a.onEvent(Event{
						ConversationID: a.conversationID,
						Kind:           EventModelChanged,
						ModelProvider:  strings.TrimSpace(info.Provider),
						ModelID:        strings.TrimSpace(info.ModelID),
						ThinkingLevel:  strings.TrimSpace(info.ThinkingLevel),
					})
				}
			}
		case "select", "confirm", "input", "editor":
			// Cancel blocking dialogs so RPC workers never deadlock waiting on terminal UI.
			_ = a.writeLine(map[string]any{
				"type":      "extension_ui_response",
				"id":        req.ID,
				"cancelled": true,
			})
		}

	case "thinking_level_changed":
		var tlc struct {
			Level string `json:"level"`
		}
		if err := json.Unmarshal(raw, &tlc); err == nil && strings.TrimSpace(tlc.Level) != "" {
			a.onEvent(Event{
				ConversationID: a.conversationID,
				Kind:           EventModelChanged,
				ThinkingLevel:  strings.TrimSpace(tlc.Level),
			})
		}

	case "message_update":
		var mu struct {
			AssistantMessageEvent struct {
				Type  string `json:"type"`
				Delta string `json:"delta"`
			} `json:"assistantMessageEvent"`
		}
		if err := json.Unmarshal(raw, &mu); err != nil {
			return
		}
		switch mu.AssistantMessageEvent.Type {
		case "text_delta":
			delta := mu.AssistantMessageEvent.Delta
			if delta == "" {
				return
			}
			a.stateMu.Lock()
			a.textBuf.WriteString(delta)
			a.lastActive = time.Now()
			a.stateMu.Unlock()
			a.onEvent(Event{
				ConversationID: a.conversationID,
				Kind:           EventAnswerDelta,
				Delta:          delta,
			})
		case "thinking_start":
			a.stateMu.Lock()
			a.hasThinking = true
			a.thinkingBuf.Reset()
			a.lastActive = time.Now()
			a.stateMu.Unlock()
			a.onEvent(Event{
				ConversationID: a.conversationID,
				Kind:           EventAnswerStatus,
				StatusText:     "Thinking...",
			})
		case "thinking_delta":
			a.stateMu.Lock()
			a.hasThinking = true
			a.lastActive = time.Now()
			a.thinkingBuf.WriteString(mu.AssistantMessageEvent.Delta)
			chunk := ""
			if a.thinkingBuf.Len() >= thinkingChunkSize {
				chunk = a.thinkingBuf.String()
				a.thinkingBuf.Reset()
			}
			a.stateMu.Unlock()
			if chunk != "" {
				a.onEvent(Event{ConversationID: a.conversationID, Kind: EventThinkingDelta, Delta: chunk})
			}
		}

	case "entry_appended":
		var ea struct {
			Entry struct {
				ID   string `json:"id"`
				Type string `json:"type"`
			} `json:"entry"`
		}
		if err := json.Unmarshal(raw, &ea); err != nil {
			return
		}
		if ea.Entry.ID != "" && ea.Entry.Type == "message" {
			a.stateMu.Lock()
			if a.turnActive || !a.settled {
				a.entryIDs = append(a.entryIDs, ea.Entry.ID)
			}
			a.lastActive = time.Now()
			a.stateMu.Unlock()
		}

	case "tool_execution_start":
		var te struct {
			ToolCallID string `json:"toolCallId"`
			ToolName   string `json:"toolName"`
			Args       struct {
				Command any `json:"command"`
			} `json:"args"`
		}
		if err := json.Unmarshal(raw, &te); err != nil {
			return
		}
		a.stateMu.Lock()
		if te.ToolName != "" {
			a.tools = append(a.tools, te.ToolName)
		}
		if te.ToolCallID != "" {
			a.toolCallIDs = append(a.toolCallIDs, te.ToolCallID)
		}
		command, _ := te.Args.Command.(string)
		if a.toolCommands == nil {
			a.toolCommands = make(map[string]string)
		}
		a.toolCommands[te.ToolCallID] = command
		a.lastActive = time.Now()
		a.stateMu.Unlock()
		status := "Running tool..."
		if te.ToolName != "" {
			status = fmt.Sprintf("Using %s...", te.ToolName)
		}
		a.onEvent(Event{
			ConversationID: a.conversationID,
			Kind:           EventAnswerStatus,
			StatusText:     status,
			ToolName:       te.ToolName,
			ToolCommand:    command,
		})

	case "tool_execution_end":
		var te struct {
			ToolCallID string `json:"toolCallId"`
			ToolName   string `json:"toolName"`
			IsError    bool   `json:"isError"`
			Result     struct {
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		err := json.Unmarshal(raw, &te)
		a.stateMu.Lock()
		a.lastActive = time.Now()
		command := a.toolCommands[te.ToolCallID]
		delete(a.toolCommands, te.ToolCallID)
		a.stateMu.Unlock()
		if err != nil || te.IsError {
			return
		}
		var output strings.Builder
		for _, part := range te.Result.Content {
			if part.Type == "text" {
				output.WriteString(part.Text)
			}
		}
		a.onEvent(Event{
			ConversationID: a.conversationID,
			Kind:           EventToolFinished,
			ToolName:       te.ToolName,
			ToolCommand:    command,
			ToolOutput:     output.String(),
		})

	case "message_end":
		var me struct {
			Message struct {
				Role       string `json:"role"`
				StopReason string `json:"stopReason"`
				Content    []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
			} `json:"message"`
		}
		if err := json.Unmarshal(raw, &me); err != nil {
			return
		}
		if me.Message.Role == "assistant" {
			var full strings.Builder
			for _, part := range me.Message.Content {
				if part.Type == "text" {
					full.WriteString(part.Text)
				}
			}
			if full.Len() > 0 {
				a.stateMu.Lock()
				a.textBuf.Reset()
				a.textBuf.WriteString(full.String())
				a.stateMu.Unlock()
			}
		}

	case "queue_update":
		var qu struct {
			Steering []string `json:"steering"`
			FollowUp []string `json:"followUp"`
		}
		if err := json.Unmarshal(raw, &qu); err != nil {
			return
		}
		a.stateMu.Lock()
		a.queuedCount = len(qu.Steering) + len(qu.FollowUp)
		a.lastActive = time.Now()
		a.stateMu.Unlock()
		a.onEvent(Event{
			ConversationID: a.conversationID,
			Kind:           EventQueueChanged,
			SteeringCount:  len(qu.Steering),
			FollowUpCount:  len(qu.FollowUp),
		})

	case "agent_settled":
		var settled struct {
			Aborted bool `json:"aborted"`
		}
		_ = json.Unmarshal(raw, &settled)

		a.stateMu.Lock()
		finalText := a.textBuf.String()
		toolsCopy := append([]string(nil), a.tools...)
		toolCallIDsCopy := append([]string(nil), a.toolCallIDs...)
		entryIDsCopy := append([]string(nil), a.entryIDs...)
		hasThinking := a.hasThinking
		sessionFile := a.sessionFile
		a.textBuf.Reset()
		a.tools = nil
		a.toolCallIDs = nil
		a.entryIDs = nil
		a.hasThinking = false
		a.turnActive = false
		a.settled = true
		a.lastActive = time.Now()
		a.stateMu.Unlock()

		var summary *ToolSummary
		if len(toolsCopy) > 0 || hasThinking {
			summary = &ToolSummary{
				Count:       len(toolsCopy),
				Names:       toolsCopy,
				HasThinking: hasThinking,
				TraceToken:  encodeTraceToken(entryIDsCopy, toolCallIDsCopy),
			}
		}

		// Ensure sessionFile is persisted after the first turn writes the JSONL file.
		go a.syncSessionFile()

		if settled.Aborted {
			a.onEvent(Event{
				ConversationID:       a.conversationID,
				Kind:                 EventTurnAborted,
				FinalText:            finalText,
				ToolSummary:          summary,
				ConversationFilePath: sessionFile,
			})
		} else {
			a.onEvent(Event{
				ConversationID:       a.conversationID,
				Kind:                 EventTurnCompleted,
				FinalText:            finalText,
				ToolSummary:          summary,
				ConversationFilePath: sessionFile,
			})
		}
	}
}

func (a *actor) idleLoop() {
	checkEvery := min(a.mgr.cfg.IdleTimeout/2, 5*time.Second)
	if checkEvery < 10*time.Millisecond {
		checkEvery = 10 * time.Millisecond
	}
	ticker := time.NewTicker(checkEvery)
	defer ticker.Stop()

	for {
		select {
		case <-a.stopIdleCh:
			return
		case <-ticker.C:
			if a.shouldIdleShutdown() {
				a.closeStdinWithFallback(a.mgr.cfg.ShutdownGrace)
				return
			}
		}
	}
}

// shouldIdleShutdown enforces actor-state-only idle shutdown (never scanning /proc).
func (a *actor) shouldIdleShutdown() bool {
	a.stateMu.Lock()
	defer a.stateMu.Unlock()
	if a.closing || a.exited {
		return false
	}
	if !a.settled || a.turnActive || a.queuedCount > 0 || a.inFlightCmds > 0 || a.inFlightCallbacks > 0 {
		return false
	}
	if time.Since(a.lastActive) < a.mgr.cfg.IdleTimeout {
		return false
	}
	a.closing = true
	return true
}

func (a *actor) gracefulShutdown(ctx context.Context, grace time.Duration) {
	a.stateMu.Lock()
	if a.exited {
		a.stateMu.Unlock()
		return
	}
	a.closing = true
	a.stateMu.Unlock()

	callCtx, cancel := context.WithTimeout(ctx, min(grace, 2*time.Second))
	_, _ = a.call(callCtx, map[string]any{"type": "clear_queue"})
	_, _ = a.call(callCtx, map[string]any{"type": "abort"})
	cancel()

	a.closeStdinWithFallback(grace)
}

func (a *actor) closeStdinWithFallback(grace time.Duration) {
	a.closeOnce.Do(func() {
		a.writeMu.Lock()
		_ = a.stdin.Close()
		a.writeMu.Unlock()
	})

	select {
	case <-a.doneCh:
		return
	case <-time.After(grace):
		if a.cmd.Process != nil {
			_ = a.cmd.Process.Signal(syscall.SIGTERM)
		}
	}

	select {
	case <-a.doneCh:
	case <-time.After(grace):
		if a.cmd.Process != nil {
			_ = a.cmd.Process.Kill()
		}
		<-a.doneCh
	}
}

// formatPiToolsFlag converts bare built-in tool names into pi 1.11+'s additive "+name"
// syntax so built-in tools are enabled without disabling extension-registered tools.
func formatPiToolsFlag(raw string) string {
	var parts []string
	for _, item := range strings.Split(raw, ",") {
		name := strings.TrimSpace(item)
		if name == "" {
			continue
		}
		if !strings.HasPrefix(name, "+") && !strings.HasPrefix(name, "-") && !strings.Contains(name, "*") {
			name = "+" + name
		}
		parts = append(parts, name)
	}
	return strings.Join(parts, ",")
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(fmt.Sprintf("crypto/rand failed: %v", err))
	}
	return hex.EncodeToString(b)
}
