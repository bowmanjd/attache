package voice

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/bowmanjd/attache/internal/agent"
	"github.com/bowmanjd/attache/internal/chat"
	"github.com/bowmanjd/attache/internal/config"
	"github.com/bowmanjd/attache/internal/events"
	"github.com/bowmanjd/attache/internal/progress"
	"github.com/bowmanjd/attache/internal/prompts"
	"github.com/bowmanjd/attache/internal/store"
)

const (
	// VirtualVoiceModelID is the single virtual model returned by GET /v1/models.
	VirtualVoiceModelID = "attache"
	// LiveSpillMessage is spoken to close a live HTTP stream that exceeds the spill timeout.
	LiveSpillMessage = "I'll tell you when it's done"

	recentTurnRetention = 2 * time.Minute
)

// OpenAIContent decodes OpenAI message content whether sent as a plain string
// or as an array of content parts (e.g. [{"type":"text","text":"..."}]).
type OpenAIContent struct {
	Text string
}

func (c *OpenAIContent) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		c.Text = ""
		return nil
	}
	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		c.Text = s
		return nil
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(data, &parts); err == nil {
		var out []string
		for _, p := range parts {
			if strings.TrimSpace(p.Text) != "" {
				out = append(out, p.Text)
			}
		}
		c.Text = strings.Join(out, "\n")
		return nil
	}
	return fmt.Errorf("unsupported OpenAI message content format")
}

type OpenAIMessage struct {
	Role    string        `json:"role"`
	Content OpenAIContent `json:"content"`
}

type ChatCompletionsRequest struct {
	Model    string          `json:"model"`
	Messages []OpenAIMessage `json:"messages"`
	Stream   *bool           `json:"stream,omitempty"`
	User     string          `json:"user,omitempty"`
	Metadata map[string]any  `json:"metadata,omitempty"`
}

// LiveSatelliteMetadata holds key=value metadata parsed from local_openai's
// injected system message (content_injection_method = "System").
type LiveSatelliteMetadata struct {
	SatelliteID    string
	HomeSlotEntity string
	HomeSlotState  string
	Area           string
}

// ParseLiveRequestMessages extracts ONLY the newest user message and parses
// local_openai's injected system metadata lines while discarding Home Assistant's
// prior conversation history and placeholder system prompt.
func ParseLiveRequestMessages(messages []OpenAIMessage) (string, LiveSatelliteMetadata, error) {
	var meta LiveSatelliteMetadata
	lastUserIdx := -1
	for i := len(messages) - 1; i >= 0; i-- {
		if strings.EqualFold(strings.TrimSpace(messages[i].Role), "user") {
			lastUserIdx = i
			break
		}
	}
	if lastUserIdx < 0 {
		return "", meta, fmt.Errorf("%w: messages must include at least one user message", chat.ErrInvalidInput)
	}

	userText := strings.TrimSpace(messages[lastUserIdx].Content.Text)
	if userText == "" {
		return "", meta, fmt.Errorf("%w: user message cannot be empty", chat.ErrInvalidInput)
	}

	// Parse metadata lines from system messages up to the newest user message;
	// later system messages (the injected context right before the newest user message) win.
	for i := 0; i < lastUserIdx; i++ {
		if !strings.EqualFold(strings.TrimSpace(messages[i].Role), "system") {
			continue
		}
		parseSystemMetadataLines(messages[i].Content.Text, &meta)
	}
	return userText, meta, nil
}

func parseSystemMetadataLines(text string, meta *LiveSatelliteMetadata) {
	normalized := strings.ReplaceAll(text, "\r\n", "\n")
	for _, rawLine := range strings.Split(normalized, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(k))
		val := strings.TrimSpace(v)
		switch key {
		case "satellite_id":
			if val != "" {
				meta.SatelliteID = val
			}
		case "home_slot_entity":
			if val != "" {
				meta.HomeSlotEntity = val
			}
		case "home_slot_state":
			if val != "" {
				meta.HomeSlotState = val
			}
		case "area":
			if val != "" {
				meta.Area = val
			}
		}
	}
}

// LiveSpeechBuffer incrementally buffers streaming Markdown deltas and emits
// Markdown-stripped spoken sentences as soon as clean sentence or block boundaries
// arrive (enabling Early reply delivery without leaking partial Markdown tokens).
type LiveSpeechBuffer struct {
	raw     strings.Builder
	chunker *SentenceChunker
}

func NewLiveSpeechBuffer() *LiveSpeechBuffer {
	return &LiveSpeechBuffer{
		chunker: NewSentenceChunker(),
	}
}

func (b *LiveSpeechBuffer) Reset() {
	b.raw.Reset()
	b.chunker = NewSentenceChunker()
}

func (b *LiveSpeechBuffer) Push(delta string) []string {
	if delta == "" {
		return nil
	}
	b.raw.WriteString(delta)
	return b.drainReady()
}

func (b *LiveSpeechBuffer) Flush() []string {
	var out []string
	if rem := b.raw.String(); strings.TrimSpace(rem) != "" {
		cleaned := StripMarkdown(rem)
		if cleaned != "" {
			out = append(out, b.chunker.Push(cleaned)...)
		}
	}
	b.raw.Reset()
	out = append(out, b.chunker.Flush()...)
	return filterNonEmpty(out)
}

func (b *LiveSpeechBuffer) drainReady() []string {
	text := strings.ReplaceAll(b.raw.String(), "\r\n", "\n")
	splitIdx := findSafeMarkdownSplit(text)
	if splitIdx <= 0 {
		return nil
	}
	prefix := text[:splitIdx]
	rest := text[splitIdx:]
	b.raw.Reset()
	b.raw.WriteString(rest)

	cleaned := StripMarkdown(prefix)
	if cleaned == "" {
		return nil
	}
	// Append trailing space so SentenceChunker emits any completed sentence at the split boundary.
	chunks := b.chunker.Push(cleaned + " ")
	return filterNonEmpty(chunks)
}

// findSafeMarkdownSplit returns the furthest index in text that ends a complete
// Markdown block or complete sentence outside code fences and unclosed inline delimiters.
func findSafeMarkdownSplit(text string) int {
	n := len(text)
	inFence := false
	var fenceChar byte
	fenceLen := 0

	lineStart := 0
	lastSafe := 0

	for i := 0; i < n; {
		lineEnd := strings.IndexByte(text[i:], '\n')
		hasNewline := lineEnd >= 0
		var line string
		var nextIdx int
		if hasNewline {
			line = text[i : i+lineEnd]
			nextIdx = i + lineEnd + 1
		} else {
			line = text[i:]
			nextIdx = n
		}
		trimmed := strings.TrimSpace(line)

		if inFence {
			if hasNewline && isClosingFence(trimmed, fenceChar, fenceLen) {
				inFence = false
				lastSafe = nextIdx
			}
			lineStart = nextIdx
			i = nextIdx
			continue
		}

		if ch, flen, ok := parseOpeningFence(trimmed); ok {
			// Safe to flush everything before the opening fence if balanced.
			if lineStart > lastSafe && isInlineMarkdownBalanced(text[lastSafe:lineStart]) {
				lastSafe = lineStart
			}
			inFence = true
			fenceChar = ch
			fenceLen = flen
			lineStart = nextIdx
			i = nextIdx
			continue
		}

		// Blank line ends a paragraph/block cleanly when inline syntax is balanced.
		if trimmed == "" && hasNewline {
			if nextIdx > lastSafe && isInlineMarkdownBalanced(text[lastSafe:nextIdx]) {
				lastSafe = nextIdx
			}
			lineStart = nextIdx
			i = nextIdx
			continue
		}

		// Scan within the current non-fence line for sentence-ending punctuation followed by whitespace.
		segEnd := nextIdx
		for j := i; j < segEnd; {
			r, size := utf8.DecodeRuneInString(text[j:segEnd])
			if r == '.' || r == '!' || r == '?' {
				punctStart := j
				end := j + size
				for end < segEnd {
					nr, nsize := utf8.DecodeRuneInString(text[end:segEnd])
					if nr == '.' || nr == '!' || nr == '?' {
						end += nsize
					} else {
						break
					}
				}
				for end < segEnd {
					nr, nsize := utf8.DecodeRuneInString(text[end:segEnd])
					if nr == '"' || nr == '\'' || nr == ')' || nr == ']' || nr == '*' || nr == '_' || nr == '\u201d' || nr == '\u2019' {
						end += nsize
					} else {
						break
					}
				}
				if end < n {
					nextR, nextSize := utf8.DecodeRuneInString(text[end:])
					if unicode.IsSpace(nextR) && !isNonTerminalDot(text, lastSafe, punctStart, end) {
						cand := end + nextSize
						if cand > lastSafe && isInlineMarkdownBalanced(text[lastSafe:cand]) {
							lastSafe = cand
						}
					}
				}
				j = end
				continue
			}
			j += size
		}

		lineStart = nextIdx
		i = nextIdx
	}

	return lastSafe
}

func isInlineMarkdownBalanced(s string) bool {
	inCode := false
	codeTicks := 0
	boldAst := 0
	bracketDepth := 0
	parenAfterBracket := false

	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch == '\\' && i+1 < len(s) {
			i++
			continue
		}
		if ch == '`' {
			j := i
			for j < len(s) && s[j] == '`' {
				j++
			}
			count := j - i
			if !inCode {
				inCode = true
				codeTicks = count
			} else if count == codeTicks {
				inCode = false
				codeTicks = 0
			}
			i = j - 1
			continue
		}
		if inCode {
			continue
		}
		if ch == '*' && i+1 < len(s) && s[i+1] == '*' {
			boldAst++
			i++
			continue
		}
		if ch == '[' {
			bracketDepth++
			continue
		}
		if ch == ']' {
			if bracketDepth > 0 {
				bracketDepth--
				if i+1 < len(s) && s[i+1] == '(' {
					parenAfterBracket = true
					i++
				}
			}
			continue
		}
		if ch == ')' && parenAfterBracket {
			parenAfterBracket = false
			continue
		}
	}
	return !inCode && boldAst%2 == 0 && bracketDepth == 0 && !parenAfterBracket
}

func filterNonEmpty(in []string) []string {
	var out []string
	for _, s := range in {
		if t := strings.TrimSpace(s); t != "" {
			out = append(out, t)
		}
	}
	return out
}

type liveConversationContext struct {
	HAConversationID   string
	SatelliteID        string
	HomeSlotEntity     string
	HomeSlotState      string
	Area               string
	EnteredViaHomeSlot bool
}

type liveTransfer struct {
	newConvID   string
	newOwner    string
	newSub      *events.Subscription
	cleanupDone chan struct{}
	ack         chan struct{}
}

// spokenPiece is one part of a live reply.
type spokenPiece struct {
	text string
	// beforePause marks speech that nothing may follow for a while.
	beforePause bool
	// progress marks a status phrase, which is not part of the answer.
	progress bool
}

type liveTurn struct {
	id               string
	haConversationID string
	userMessage      string
	startedAt        time.Time

	mu             sync.Mutex
	conversationID string
	owner          string
	satelliteID    string
	chunks         []spokenPiece
	finished       bool
	aborted        bool
	stopped        bool
	spilled        bool
	errMessage     string
	completedAt    time.Time
	activeClients  int
	notify         chan struct{}
	cleanupDoneChs []chan struct{}

	transferCh chan liveTransfer
}

func newLiveTurn(haConvID, convID, owner, satelliteID, userMsg string) *liveTurn {
	return &liveTurn{
		id:               "chatcmpl-" + store.NewID(""),
		haConversationID: haConvID,
		conversationID:   convID,
		owner:            owner,
		satelliteID:      satelliteID,
		userMessage:      userMsg,
		startedAt:        time.Now(),
		activeClients:    1,
		notify:           make(chan struct{}),
		transferCh:       make(chan liveTransfer, 1),
	}
}

func (t *liveTurn) broadcastLocked() {
	close(t.notify)
	t.notify = make(chan struct{})
}

type LiveChatRequest struct {
	Speaker          string
	HAConversationID string
	RetryCount       int
	UserText         string
	Meta             LiveSatelliteMetadata
}

type LiveChatOutcome struct {
	CompletionID  string
	Completed     bool
	Spilled       bool
	ClientDropped bool
}

type ReturnToHomeResponse struct {
	Switched bool   `json:"switched"`
	Slot     string `json:"slot"`
	EntityID string `json:"entity_id,omitempty"`
	Message  string `json:"message"`
}

type IdentifySpeakerRequest struct {
	Member         string `json:"member"`
	PendingRequest string `json:"pending_request,omitempty"`
	Context        string `json:"context,omitempty"`
}

type IdentifySpeakerResponse struct {
	Switched       bool     `json:"switched"`
	Recognized     bool     `json:"recognized"`
	Member         string   `json:"member,omitempty"`
	ConversationID string   `json:"conversation_id,omitempty"`
	KnownMembers   []string `json:"known_members,omitempty"`
	Message        string   `json:"message"`
}

// OpenAIModels returns the single virtual model list for GET /v1/models.
func (s *Service) OpenAIModels() map[string]any {
	return map[string]any{
		"object": "list",
		"data": []map[string]any{
			{
				"id":       VirtualVoiceModelID,
				"object":   "model",
				"created":  1700000000,
				"owned_by": "attache",
			},
		},
	}
}

func (s *Service) attachePipelineName() string {
	if s != nil && s.cfg != nil {
		if name := strings.TrimSpace(s.cfg.Voice.AttachePipelineName); name != "" {
			return name
		}
	}
	return config.DefaultAttachePipelineName
}

// StreamLiveChat handles one OpenAI-compatible live spoken turn, invoking onChunk
// for each Markdown-stripped spoken text piece while keeping pi execution decoupled
// from the caller's HTTP request context.
func (s *Service) StreamLiveChat(reqCtx context.Context, req LiveChatRequest, onChunk func(chunk string) error) (LiveChatOutcome, error) {
	userText := strings.TrimSpace(req.UserText)
	if userText == "" {
		return LiveChatOutcome{}, fmt.Errorf("%w: user message is required", chat.ErrInvalidInput)
	}
	speaker := normalizeSpeaker(req.Speaker)
	haConvID := strings.TrimSpace(req.HAConversationID)
	if haConvID == "" {
		haConvID = "ha_" + store.NewID("")
	}

	s.chat.RecordVoiceActivity(time.Now())

	// 1. Deduplicate x-stainless-retry-count retries against in-flight or just-completed turns.
	if req.RetryCount > 0 {
		if active := s.findActiveRetryTurn(haConvID, userText); active != nil {
			return s.consumeLiveTurn(reqCtx, active, 0, onChunk), nil
		}
		if recent := s.findRecentCompletedTurn(haConvID, userText); recent != nil {
			return s.replayCompletedTurn(recent, onChunk), nil
		}
	}

	if outcome, handled := s.handleStopPhrase(haConvID, req.Meta.SatelliteID, userText, onChunk); handled {
		return outcome, nil
	}

	// 2. Resolve or create the bound voice_live Conversation.
	conv, satelliteID, err := s.resolveOrCreateLiveBinding(s.bgCtx, haConvID, speaker, req.Meta.SatelliteID)
	if err != nil {
		return LiveChatOutcome{}, err
	}

	// Record satellite and slot metadata for return_to_home and identify_speaker handoff.
	enteredViaHome := req.Meta.HomeSlotEntity != "" &&
		strings.EqualFold(strings.TrimSpace(req.Meta.HomeSlotState), s.attachePipelineName())
	s.liveMu.Lock()
	s.liveContexts[conv.ID] = liveConversationContext{
		HAConversationID:   haConvID,
		SatelliteID:        satelliteID,
		HomeSlotEntity:     strings.TrimSpace(req.Meta.HomeSlotEntity),
		HomeSlotState:      strings.TrimSpace(req.Meta.HomeSlotState),
		Area:               strings.TrimSpace(req.Meta.Area),
		EnteredViaHomeSlot: enteredViaHome,
	}

	// 3. If a turn is already active on this ha_conversation_id and bound to the same
	// Conversation, deliver the new spoken sentence into the running pi process (steer)
	// and attach this HTTP stream from the current chunk offset.
	existing := s.activeTurns[haConvID]
	if existing != nil {
		existing.mu.Lock()
		sameConv := existing.conversationID == conv.ID && !existing.finished
		var startCursor int
		if sameConv {
			existing.activeClients++
			existing.satelliteID = satelliteID
			startCursor = len(existing.chunks)
		}
		existing.mu.Unlock()
		if sameConv {
			s.liveMu.Unlock()
			if _, err := s.chat.DispatchWithPrompt(s.bgCtx, conv.ID, conv.Owner, userText, ""); err != nil {
				existing.mu.Lock()
				if existing.activeClients > 0 {
					existing.activeClients--
				}
				existing.mu.Unlock()
				return LiveChatOutcome{}, err
			}
			return s.consumeLiveTurn(reqCtx, existing, startCursor, onChunk), nil
		}
	}

	// 4. Start a fresh background live turn subscribed to hub BEFORE dispatching to pi.
	turn := newLiveTurn(haConvID, conv.ID, conv.Owner, satelliteID, userText)
	sub := s.hub.Subscribe(s.bgCtx, "", events.SubscribeOptions{
		ConversationID: conv.ID,
		Internal:       true,
	})
	s.activeTurns[haConvID] = turn
	s.activeTurnsByConv[conv.ID] = turn
	s.liveMu.Unlock()

	if _, err := s.chat.DispatchWithPrompt(s.bgCtx, conv.ID, conv.Owner, userText, ""); err != nil {
		sub.Close()
		s.liveMu.Lock()
		if s.activeTurns[haConvID] == turn {
			delete(s.activeTurns, haConvID)
		}
		if s.activeTurnsByConv[conv.ID] == turn {
			delete(s.activeTurnsByConv, conv.ID)
		}
		s.liveMu.Unlock()
		return LiveChatOutcome{}, err
	}

	s.bgWG.Add(1)
	go func() {
		defer s.bgWG.Done()
		s.runLiveTurn(turn, sub)
	}()

	// A stop that came while the agent process was starting had nothing to cancel yet.
	turn.mu.Lock()
	stoppedEarly := turn.stopped
	turn.mu.Unlock()
	if stoppedEarly {
		if err := s.chat.StopConversation(s.bgCtx, conv.ID); err != nil {
			slog.Warn("could not stop voice work", "conversation_id", conv.ID, "error", err)
		}
	}

	return s.consumeLiveTurn(reqCtx, turn, 0, onChunk), nil
}

func (s *Service) resolveOrCreateLiveBinding(ctx context.Context, haConvID, speaker, reqSatelliteID string) (store.Conversation, string, error) {
	satID := strings.TrimSpace(reqSatelliteID)

	binding, err := s.store.GetVoiceBinding(ctx, haConvID)
	if err == nil {
		if satID == "" && binding.SatelliteID != nil {
			satID = strings.TrimSpace(*binding.SatelliteID)
		}
		if satID == "" && s.announcer != nil {
			satID = s.announcer.DefaultSatelliteID()
		}

		conv, cerr := s.store.GetConversation(ctx, binding.ConversationID)
		if cerr == nil {
			// If X-Attache-Speaker explicitly names a Member different from the bound owner,
			// create a fresh Conversation for that Member and rebind without mutating ownership.
			if speaker != "household" && !strings.EqualFold(conv.Owner, speaker) {
				newConv, nerr := s.chat.CreateVoiceConversation(ctx, speaker, "voice_live", satID, "")
				if nerr != nil {
					return store.Conversation{}, "", nerr
				}
				if _, uerr := s.store.UpsertVoiceBinding(ctx, store.UpsertVoiceBindingParams{
					HAConversationID: haConvID,
					SatelliteID:      satID,
					ConversationID:   newConv.ID,
					IsStub:           false,
				}); uerr != nil {
					return store.Conversation{}, "", uerr
				}
				if binding.IsStub && conv.Owner == "household" {
					oldID := conv.ID
					s.bgWG.Add(1)
					go func() {
						defer s.bgWG.Done()
						_ = s.chat.DeleteVoiceConversation(s.bgCtx, oldID)
					}()
				}
				return newConv, satID, nil
			}

			// Refresh satellite_id on the existing binding when a newer one is supplied.
			if satID != "" && (binding.SatelliteID == nil || *binding.SatelliteID != satID) {
				_, _ = s.store.UpsertVoiceBinding(ctx, store.UpsertVoiceBindingParams{
					HAConversationID: haConvID,
					SatelliteID:      satID,
					ConversationID:   conv.ID,
					IsStub:           binding.IsStub,
				})
			}
			return conv, satID, nil
		}
	} else if !errors.Is(err, store.ErrNotFound) {
		return store.Conversation{}, "", err
	}

	if satID == "" && s.announcer != nil {
		satID = s.announcer.DefaultSatelliteID()
	}

	conv, err := s.chat.CreateVoiceConversation(ctx, speaker, "voice_live", satID, "")
	if err != nil {
		return store.Conversation{}, "", err
	}
	isStub := conv.Owner == "household"
	if _, err := s.store.UpsertVoiceBinding(ctx, store.UpsertVoiceBindingParams{
		HAConversationID: haConvID,
		SatelliteID:      satID,
		ConversationID:   conv.ID,
		IsStub:           isStub,
	}); err != nil {
		return store.Conversation{}, "", err
	}
	return conv, satID, nil
}

func (s *Service) findActiveRetryTurn(haConvID, userText string) *liveTurn {
	s.liveMu.Lock()
	defer s.liveMu.Unlock()
	turn := s.activeTurns[haConvID]
	if turn == nil || turn.userMessage != userText {
		return nil
	}
	turn.mu.Lock()
	if turn.finished {
		turn.mu.Unlock()
		return nil
	}
	turn.activeClients++
	turn.mu.Unlock()
	return turn
}

func (s *Service) findRecentCompletedTurn(haConvID, userText string) *liveTurn {
	s.liveMu.Lock()
	defer s.liveMu.Unlock()
	now := time.Now()
	for k, t := range s.recentTurns {
		t.mu.Lock()
		expired := !t.completedAt.IsZero() && now.Sub(t.completedAt) > recentTurnRetention
		t.mu.Unlock()
		if expired {
			delete(s.recentTurns, k)
		}
	}
	turn := s.recentTurns[haConvID]
	if turn == nil || turn.userMessage != userText {
		return nil
	}
	return turn
}

func (s *Service) replayCompletedTurn(turn *liveTurn, onChunk func(chunk string) error) LiveChatOutcome {
	turn.mu.Lock()
	chunks := append([]spokenPiece(nil), turn.chunks...)
	errMsg := turn.errMessage
	turn.mu.Unlock()

	wroteAny := false
	for _, chunk := range chunks {
		if chunk.text == "" || chunk.progress {
			continue
		}
		out := chunk.text
		if wroteAny && !strings.HasPrefix(out, " ") {
			out = " " + out
		}
		if err := onChunk(out); err != nil {
			return LiveChatOutcome{CompletionID: turn.id, ClientDropped: true}
		}
		wroteAny = true
	}
	if !wroteAny && errMsg != "" {
		_ = onChunk(errMsg)
	}
	return LiveChatOutcome{CompletionID: turn.id, Completed: true}
}

func (s *Service) consumeLiveTurn(reqCtx context.Context, turn *liveTurn, startCursor int, onChunk func(chunk string) error) LiveChatOutcome {
	cursor := startCursor
	wroteAny := false
	wroteAnswer := false
	detached := false
	detach := func() {
		turn.mu.Lock()
		if !detached {
			detached = true
			if turn.activeClients > 0 {
				turn.activeClients--
			}
		}
		turn.mu.Unlock()
	}
	defer detach()

	emitSpoken := func(piece string) error {
		if piece == "" {
			return nil
		}
		out := piece
		if wroteAny && !strings.HasPrefix(out, " ") {
			out = " " + out
		}
		if err := onChunk(out); err != nil {
			return err
		}
		wroteAny = true
		return nil
	}

	spillTimeout := s.liveSpillTimeout
	if spillTimeout <= 0 {
		spillTimeout = config.DefaultVoiceSpillTimeout
	}
	spillTimer := time.NewTimer(spillTimeout)
	defer spillTimer.Stop()

	for {
		turn.mu.Lock()
		var batch []spokenPiece
		if cursor < len(turn.chunks) {
			batch = append(batch, turn.chunks[cursor:]...)
			cursor = len(turn.chunks)
		}
		finished := turn.finished
		errMsg := turn.errMessage
		cleanups := append([]chan struct{}(nil), turn.cleanupDoneChs...)
		waitCh := turn.notify
		turn.mu.Unlock()

		for _, chunk := range batch {
			text := chunk.text
			if chunk.beforePause {
				text += speechPadding
			}
			if err := emitSpoken(text); err != nil {
				detach()
				return LiveChatOutcome{CompletionID: turn.id, ClientDropped: true}
			}
			wroteAnswer = wroteAnswer || !chunk.progress
		}

		if finished {
			if !wroteAnswer && errMsg != "" {
				_ = emitSpoken(errMsg)
			}
			waitCleanupBarriers(reqCtx, cleanups)
			return LiveChatOutcome{CompletionID: turn.id, Completed: true}
		}

		select {
		case <-waitCh:
		case <-spillTimer.C:
			turn.mu.Lock()
			if turn.finished {
				turn.mu.Unlock()
				continue
			}
			if !detached {
				detached = true
				if turn.activeClients > 0 {
					turn.activeClients--
				}
			}
			turn.spilled = true
			turn.mu.Unlock()

			_ = emitSpoken(LiveSpillMessage)
			return LiveChatOutcome{CompletionID: turn.id, Spilled: true}
		case <-reqCtx.Done():
			detach()
			return LiveChatOutcome{CompletionID: turn.id, ClientDropped: true}
		case <-s.bgCtx.Done():
			detach()
			return LiveChatOutcome{CompletionID: turn.id, ClientDropped: true}
		}
	}
}

func waitCleanupBarriers(ctx context.Context, chs []chan struct{}) {
	if len(chs) == 0 {
		return
	}
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for _, ch := range chs {
		select {
		case <-ch:
		case <-timer.C:
			return
		case <-ctx.Done():
			return
		}
	}
}

func (s *Service) runLiveTurn(turn *liveTurn, sub *events.Subscription) {
	speechBuf := NewLiveSpeechBuffer()
	sawDelta := false
	curSub := sub

	defer func() {
		if curSub != nil {
			curSub.Close()
		}
		s.liveMu.Lock()
		turn.mu.Lock()
		if s.activeTurns[turn.haConversationID] == turn {
			delete(s.activeTurns, turn.haConversationID)
		}
		if s.activeTurnsByConv[turn.conversationID] == turn {
			delete(s.activeTurnsByConv, turn.conversationID)
		}
		turn.mu.Unlock()
		s.liveMu.Unlock()
	}()

	status := newLiveProgress(progress.Parse(s.prompts.Render("progress-phrases", nil)), s.cfg.Voice.ProgressInterval.Duration)
	defer status.timer.Stop()

	appendChunks := func(pieces []string, beforePause bool) {
		if len(pieces) == 0 {
			return
		}
		turn.mu.Lock()
		for i, text := range pieces {
			turn.chunks = append(turn.chunks, spokenPiece{text: text, beforePause: beforePause && i == len(pieces)-1})
		}
		turn.broadcastLocked()
		turn.mu.Unlock()
	}

	finishTurn := func(finalMarkdown string, errMsg string, aborted bool) {
		s.chat.RecordVoiceActivity(time.Now())

		turn.mu.Lock()
		convID := turn.conversationID
		owner := turn.owner
		satID := turn.satelliteID
		turn.mu.Unlock()

		// Update voice_bindings.is_stub BEFORE waking waiting HTTP streams so any
		// immediate follow-up turn observes the finalized stub state.
		if !aborted && errMsg == "" && owner == "household" {
			s.maybeClearStubBinding(convID, turn.haConversationID, finalMarkdown)
		}

		var tail []string
		if sawDelta {
			tail = speechBuf.Flush()
		} else if strings.TrimSpace(finalMarkdown) != "" {
			cleaned := StripMarkdown(finalMarkdown)
			if cleaned != "" {
				tail = ChunkSentences(cleaned)
			}
		}

		// Record recentTurns and remove activeTurns BEFORE broadcasting completion
		// so an immediate x-stainless-retry-count retry always hits recentTurns.
		s.liveMu.Lock()
		turn.mu.Lock()
		if s.activeTurns[turn.haConversationID] == turn {
			delete(s.activeTurns, turn.haConversationID)
		}
		if s.activeTurnsByConv[turn.conversationID] == turn {
			delete(s.activeTurnsByConv, turn.conversationID)
		}
		if turn.stopped {
			aborted = true
			tail = nil
		}
		if !aborted {
			s.recentTurns[turn.haConversationID] = turn
		}
		if len(tail) > 0 {
			for _, text := range tail {
				turn.chunks = append(turn.chunks, spokenPiece{text: text})
			}
		}
		turn.finished = true
		turn.aborted = aborted
		turn.errMessage = errMsg
		turn.completedAt = time.Now()
		shouldAnnounce := turn.activeClients == 0
		satID = turn.satelliteID
		turn.broadcastLocked()
		turn.mu.Unlock()
		s.liveMu.Unlock()

		if shouldAnnounce && !aborted {
			var spoken string
			if strings.TrimSpace(finalMarkdown) != "" {
				spoken = CapAnnouncement(finalMarkdown)
			} else if strings.TrimSpace(errMsg) != "" {
				spoken = CapAnnouncement(errMsg)
			}
			if spoken != "" {
				s.Announce(satID, spoken)
			}
		}
	}

	for {
		select {
		case <-s.bgCtx.Done():
			finishTurn("", "", true)
			return

		case <-status.timer.C:
			s.sayProgress(turn, status)

		case tr := <-turn.transferCh:
			if curSub != nil {
				curSub.Close()
			}
			curSub = tr.newSub
			speechBuf.Reset()
			sawDelta = false
			turn.mu.Lock()
			turn.conversationID = tr.newConvID
			turn.owner = tr.newOwner
			if tr.cleanupDone != nil {
				turn.cleanupDoneChs = append(turn.cleanupDoneChs, tr.cleanupDone)
			}
			turn.mu.Unlock()
			close(tr.ack)

		case evt, ok := <-curSub.Events:
			if !ok {
				finishTurn("", "", true)
				return
			}
			switch evt.Type {
			case events.TypeAnswerDelta:
				s.chat.RecordVoiceActivity(time.Now())
				if m, ok := evt.Data.(map[string]any); ok {
					if delta, _ := m["delta"].(string); delta != "" {
						sawDelta = true
						if strings.TrimSpace(delta) != "" {
							status.answerArrived()
						}
						appendChunks(speechBuf.Push(delta), false)
					}
				}

			case events.TypeAnswerStatus:
				// Thinking or a tool has started, so the sentence before it is complete.
				appendChunks(speechBuf.Flush(), true)
				if m, ok := evt.Data.(map[string]any); ok {
					text, _ := m["status"].(string)
					tool, _ := m["tool"].(string)
					switch detail, _ := m["detail"].(string); {
					case detail == chat.StatusDetailThinking:
						status.topicNamed(text)
					case detail == chat.StatusDetailFound:
						status.resultsFound(text)
					case tool != "":
						status.toolStarted(tool)
					default:
						status.thinkingStarted()
					}
				}

			case events.TypeMessageCompleted:
				var body string
				if msg, ok := extractStoreMessage(evt.Data); ok {
					body = msg.BodyMarkdown
				}
				finishTurn(body, "", false)
				return

			case events.TypeTurnAborted:
				// If a transfer arrived concurrently with the old turn aborting, honor the transfer!
				select {
				case tr := <-turn.transferCh:
					if curSub != nil {
						curSub.Close()
					}
					curSub = tr.newSub
					speechBuf.Reset()
					sawDelta = false
					turn.mu.Lock()
					turn.conversationID = tr.newConvID
					turn.owner = tr.newOwner
					if tr.cleanupDone != nil {
						turn.cleanupDoneChs = append(turn.cleanupDoneChs, tr.cleanupDone)
					}
					turn.mu.Unlock()
					close(tr.ack)
					continue
				default:
				}
				finishTurn("", "", true)
				return

			case events.TypeTurnError:
				notice := extractErrorMessage(evt.Data)
				if notice == "" {
					notice = "Sorry, something went wrong."
				}
				finishTurn("", StripMarkdown(notice), false)
				return
			}
		}
	}
}

// sayProgress speaks a status phrase in the open reply, or announces it once the
// reply has closed. A turn whose request was dropped stays quiet until it finishes.
func (s *Service) sayProgress(turn *liveTurn, status *liveProgress) {
	turn.mu.Lock()
	defer turn.mu.Unlock()
	listening := turn.activeClients > 0
	wait := s.cfg.Voice.ProgressInterval.Duration
	if !listening {
		wait = s.cfg.Voice.AnnouncedProgressInterval.Duration
	}
	phrase := status.next(wait)
	if phrase == "" || turn.stopped {
		return
	}
	switch {
	case listening:
		turn.chunks = append(turn.chunks, spokenPiece{text: phrase, beforePause: true, progress: true})
		turn.broadcastLocked()
	case turn.spilled && s.announcer != nil:
		s.announcer.AnnounceProgress(turn.satelliteID, phrase)
	}
}

// maybeClearStubBinding clears voice_bindings.is_stub once a household Conversation
// has delivered real shared discussion rather than only an unanswered "who is this?" prompt.
func (s *Service) maybeClearStubBinding(convID, haConvID, assistantReply string) {
	binding, err := s.store.GetVoiceBinding(s.bgCtx, haConvID)
	if err != nil || !binding.IsStub || binding.ConversationID != convID {
		return
	}
	assistantCount, err := s.store.CountAssistantMessages(s.bgCtx, convID)
	if err != nil {
		return
	}
	if assistantCount == 1 && isSpeakerQuestionStubReply(assistantReply) {
		return
	}
	_ = s.store.SetVoiceBindingStub(s.bgCtx, haConvID, false)
}

func isSpeakerQuestionStubReply(reply string) bool {
	cleaned := strings.ToLower(strings.TrimSpace(StripMarkdown(reply)))
	if cleaned == "" || utf8.RuneCountInString(cleaned) > 160 {
		return false
	}
	for _, phrase := range []string{
		"who is this",
		"who's speaking",
		"who is speaking",
		"who am i speaking",
		"who am i talking",
		"what's your name",
		"what is your name",
		"which member",
		"which family member",
		"may i ask who",
		"could you tell me who",
	} {
		if strings.Contains(cleaned, phrase) {
			return true
		}
	}
	return false
}

// ReturnToHome handles POST /internal/agent/voice/return-to-home from attache-voice.ts.
func (s *Service) ReturnToHome(ctx context.Context, scope agent.CallbackScope) (ReturnToHomeResponse, error) {
	s.liveMu.Lock()
	liveCtx, ok := s.liveContexts[scope.ConversationID]
	s.liveMu.Unlock()

	if !ok || !liveCtx.EnteredViaHomeSlot || liveCtx.HomeSlotEntity == "" {
		return ReturnToHomeResponse{
			Switched: false,
			Slot:     "attache",
			Message:  s.prompts.Render("voice-already-on-attache", nil),
		}, nil
	}

	if err := s.announcer.CallService(ctx, "select", "select_option", map[string]any{
		"entity_id": liveCtx.HomeSlotEntity,
		"option":    "preferred",
	}); err != nil {
		return ReturnToHomeResponse{}, err
	}

	return ReturnToHomeResponse{
		Switched: true,
		Slot:     "home",
		EntityID: liveCtx.HomeSlotEntity,
		Message:  s.prompts.Render("voice-returned-home", nil),
	}, nil
}

// IdentifySpeaker handles POST /internal/agent/voice/identify-speaker from attache-voice.ts.
// It returns a post-response cleanup callback that aborts the old turn and hard-deletes
// an is_stub household Conversation after the HTTP response is flushed to the old pi process.
func (s *Service) IdentifySpeaker(ctx context.Context, scope agent.CallbackScope, req IdentifySpeakerRequest) (IdentifySpeakerResponse, func(), error) {
	rawMember := strings.TrimSpace(req.Member)
	if rawMember == "" {
		return IdentifySpeakerResponse{}, nil, fmt.Errorf("%w: member is required", chat.ErrInvalidInput)
	}

	entry, ok := s.chat.LookupMember(rawMember)
	if !ok {
		known := s.chat.KnownMemberNames()
		listText := strings.Join(known, ", ")
		if listText == "" {
			listText = "none configured"
		}
		return IdentifySpeakerResponse{
			Switched:     false,
			Recognized:   false,
			KnownMembers: known,
			Message:      fmt.Sprintf("Unknown member '%s'. Known members are: %s. Continue this conversation as household.", rawMember, listText),
		}, nil, nil
	}

	if strings.EqualFold(entry.Name, scope.Owner) {
		return IdentifySpeakerResponse{
			Switched:       false,
			Recognized:     true,
			Member:         entry.Name,
			ConversationID: scope.ConversationID,
			Message:        fmt.Sprintf("This conversation already belongs to %s. Continue answering normally.", entry.DisplayName),
		}, nil, nil
	}

	// Look up existing binding and satellite context for the current Conversation.
	oldConvID := scope.ConversationID
	var (
		haConvID       string
		satelliteID    string
		oldBindingStub bool
	)
	binding, berr := s.store.GetVoiceBindingByConversationID(ctx, oldConvID)
	if berr == nil {
		haConvID = binding.HAConversationID
		oldBindingStub = binding.IsStub
		if binding.SatelliteID != nil {
			satelliteID = strings.TrimSpace(*binding.SatelliteID)
		}
	}

	s.liveMu.Lock()
	oldLiveCtx, hasLiveCtx := s.liveContexts[oldConvID]
	s.liveMu.Unlock()
	if hasLiveCtx {
		if haConvID == "" {
			haConvID = oldLiveCtx.HAConversationID
		}
		if satelliteID == "" {
			satelliteID = oldLiveCtx.SatelliteID
		}
	}
	if satelliteID == "" {
		satelliteID = strings.TrimSpace(scope.VoiceSatelliteID)
	}
	if satelliteID == "" && s.announcer != nil {
		satelliteID = s.announcer.DefaultSatelliteID()
	}

	// 1. Create fresh voice_live Conversation owned by the identified Member.
	newConv, err := s.chat.CreateVoiceConversation(s.bgCtx, entry.Name, "voice_live", satelliteID, "")
	if err != nil {
		return IdentifySpeakerResponse{}, nil, err
	}

	// 2. Rebind voice_bindings to the new Conversation (is_stub = false).
	if haConvID != "" {
		if _, err := s.store.UpsertVoiceBinding(s.bgCtx, store.UpsertVoiceBindingParams{
			HAConversationID: haConvID,
			SatelliteID:      satelliteID,
			ConversationID:   newConv.ID,
			IsStub:           false,
		}); err != nil {
			return IdentifySpeakerResponse{}, nil, err
		}
	}

	// Carry satellite/slot metadata onto the new Conversation so return_to_home keeps working.
	if hasLiveCtx {
		s.liveMu.Lock()
		copied := oldLiveCtx
		copied.SatelliteID = satelliteID
		s.liveContexts[newConv.ID] = copied
		s.liveMu.Unlock()
	}

	// 3. Transfer any active /v1/chat/completions stream seamlessly to the new Conversation
	// BEFORE dispatching the prompt so zero deltas from the new pi process can be missed.
	cleanupDone := make(chan struct{})
	s.liveMu.Lock()
	activeTurn := s.activeTurnsByConv[oldConvID]
	if activeTurn == nil && haConvID != "" {
		activeTurn = s.activeTurns[haConvID]
	}
	if activeTurn != nil {
		delete(s.activeTurnsByConv, oldConvID)
		s.activeTurnsByConv[newConv.ID] = activeTurn
	}
	s.liveMu.Unlock()

	if activeTurn != nil {
		newSub := s.hub.Subscribe(s.bgCtx, "", events.SubscribeOptions{
			ConversationID: newConv.ID,
			Internal:       true,
		})
		ack := make(chan struct{})
		select {
		case activeTurn.transferCh <- liveTransfer{
			newConvID:   newConv.ID,
			newOwner:    entry.Name,
			newSub:      newSub,
			cleanupDone: cleanupDone,
			ack:         ack,
		}:
			select {
			case <-ack:
			case <-s.bgCtx.Done():
			}
		case <-s.bgCtx.Done():
			newSub.Close()
		}
	}

	// 4. Launch the Member's pi process with pending_request and optional context.
	pending := strings.TrimSpace(req.PendingRequest)
	ctxNote := strings.TrimSpace(req.Context)
	identified := s.prompts.Render("voice-speaker-identified", prompts.Vars{"MemberName": entry.DisplayName})
	var body, promptText string
	switch {
	case pending != "" && ctxNote != "":
		body = pending
		promptText = "Context from earlier household voice turn: " + ctxNote + "\n\n" + identified + "\n\n" + pending
	case pending != "":
		body = pending
		promptText = identified + "\n\n" + pending
	case ctxNote != "":
		body = ctxNote
		promptText = ctxNote
	default:
		promptText = s.prompts.Render("voice-speaker-greeting", prompts.Vars{"MemberName": entry.DisplayName})
	}

	if _, err := s.chat.DispatchWithPrompt(s.bgCtx, newConv.ID, entry.Name, body, promptText); err != nil {
		close(cleanupDone)
		return IdentifySpeakerResponse{}, nil, err
	}

	deleteOldStub := oldBindingStub && strings.EqualFold(scope.Owner, "household")
	cleanupFn := func() {
		s.bgWG.Add(1)
		go func() {
			defer s.bgWG.Done()
			defer close(cleanupDone)
			_ = s.chat.StopConversation(s.bgCtx, oldConvID)
			if deleteOldStub {
				_ = s.chat.DeleteVoiceConversation(s.bgCtx, oldConvID)
				s.liveMu.Lock()
				delete(s.liveContexts, oldConvID)
				s.liveMu.Unlock()
			}
		}()
	}

	return IdentifySpeakerResponse{
		Switched:       true,
		Recognized:     true,
		Member:         entry.Name,
		ConversationID: newConv.ID,
		Message:        fmt.Sprintf("Switched conversation to %s.", entry.DisplayName),
	}, cleanupFn, nil
}

// WatchSharedSwitchAnnouncement watches for completion of a delayed Shared Model
// swap initiated from voice_live and announces readiness or fallback on satelliteID.
func (s *Service) WatchSharedSwitchAnnouncement(satelliteID, modelAlias, displayName string) {
	if s == nil || s.hub == nil || s.announcer == nil {
		return
	}
	satID := strings.TrimSpace(satelliteID)
	if satID == "" {
		satID = s.announcer.DefaultSatelliteID()
	}
	if satID == "" || strings.TrimSpace(modelAlias) == "" {
		return
	}
	if displayName == "" {
		displayName = modelAlias
	}

	s.bgWG.Add(1)
	go func() {
		defer s.bgWG.Done()
		watchCtx, cancel := context.WithTimeout(s.bgCtx, 4*time.Minute)
		defer cancel()

		sub := s.hub.Subscribe(watchCtx, "", events.SubscribeOptions{
			Mode:     "final",
			Internal: true,
		})
		defer sub.Close()

		for {
			select {
			case <-watchCtx.Done():
				return
			case evt, ok := <-sub.Events:
				if !ok {
					return
				}
				if evt.Type != events.TypeSharedModelStatus {
					continue
				}
				data, ok := evt.Data.(map[string]any)
				if !ok {
					continue
				}
				status, _ := data["status"].(string)
				alias, _ := data["model"].(string)
				isFallback, _ := data["fallback"].(bool)
				if isFallback || !strings.EqualFold(alias, modelAlias) {
					continue
				}
				switch status {
				case "ready":
					s.Announce(satID, fmt.Sprintf("%s is ready.", displayName))
					return
				case "failed":
					fbName := ""
					if mgr := s.chat.ModelsManager(); mgr != nil {
						if fallback, ok := mgr.FallbackModel(watchCtx); ok && !strings.EqualFold(fallback.Alias, modelAlias) {
							fbName = s.waitForFallbackStatus(watchCtx, sub, fallback.Alias)
						}
					}
					s.Announce(satID, formatSwapFailureAnnouncement(displayName, fbName))
					return
				}
			}
		}
	}()
}
