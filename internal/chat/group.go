package chat

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/bowmanjd/attache/internal/agent"
	"github.com/bowmanjd/attache/internal/config"
	"github.com/bowmanjd/attache/internal/store"
)

const d12bQuestionInstructions = "Should Atty (the agentic assistant) reply to the newest message? *Yes* if the user is clearly hoping for a bot/agent/computer response or is giving an instruction or asking a question best suited for the agent, not another human. Examples: user addresses Atty, asks for a web-related or smart home related task, or asks something a computer would know more easily than a human. *No* if another human is being clearly addressed with no expectation of Atty's input, including if the humans are merely talking *ABOUT* Atty, not *TO* Atty. Examples: 'I wish Atty would be quiet!', 'How many letters did we get in the mail, Bob?', 'Sarah, stop making fun of Atty'"

type debounceKey struct {
	conversationID string
	senderKey      string
}

type debounceEntry struct {
	timer      *time.Timer
	msgIDs     []int64
	senderName string
	delivery   string
}

type groupCoordinator struct {
	mu       sync.Mutex
	closed   bool
	timers   map[debounceKey]*debounceEntry
	convLock map[string]*sync.Mutex
}

func newGroupCoordinator() *groupCoordinator {
	return &groupCoordinator{
		timers:   make(map[debounceKey]*debounceEntry),
		convLock: make(map[string]*sync.Mutex),
	}
}

func (g *groupCoordinator) lockFor(conversationID string) *sync.Mutex {
	g.mu.Lock()
	defer g.mu.Unlock()
	m, ok := g.convLock[conversationID]
	if !ok {
		m = &sync.Mutex{}
		g.convLock[conversationID] = m
	}
	return m
}

func (g *groupCoordinator) cancelConversation(conversationID string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for k, entry := range g.timers {
		if k.conversationID == conversationID {
			entry.timer.Stop()
			delete(g.timers, k)
		}
	}
}

func (g *groupCoordinator) cancelSender(conversationID, senderKey string) []int64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	k := debounceKey{conversationID: conversationID, senderKey: senderKey}
	entry, ok := g.timers[k]
	if !ok {
		return nil
	}
	entry.timer.Stop()
	ids := append([]int64(nil), entry.msgIDs...)
	delete(g.timers, k)
	return ids
}

func (g *groupCoordinator) close() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.closed = true
	for k, entry := range g.timers {
		entry.timer.Stop()
		delete(g.timers, k)
	}
}

func (s *Service) scheduleGroupDebounce(conversationID, senderKey, senderName string, msgID int64, delivery string) {
	delay := s.cfg.GroupDecision.Debounce.Duration
	if delay <= 0 {
		delay = config.DefaultGroupDebounce
	}

	s.group.mu.Lock()
	if s.group.closed {
		s.group.mu.Unlock()
		return
	}
	key := debounceKey{conversationID: conversationID, senderKey: senderKey}
	entry, exists := s.group.timers[key]
	if exists {
		entry.timer.Stop()
		entry.msgIDs = append(entry.msgIDs, msgID)
		entry.senderName = senderName
		entry.delivery = delivery
	} else {
		entry = &debounceEntry{
			msgIDs:     []int64{msgID},
			senderName: senderName,
			delivery:   delivery,
		}
		s.group.timers[key] = entry
	}
	curEntry := entry
	entry.timer = time.AfterFunc(delay, func() {
		s.group.mu.Lock()
		if s.group.closed || s.group.timers[key] != curEntry {
			s.group.mu.Unlock()
			return
		}
		msgIDs := append([]int64(nil), curEntry.msgIDs...)
		name := curEntry.senderName
		deliv := curEntry.delivery
		delete(s.group.timers, key)
		s.group.mu.Unlock()

		s.bgWG.Add(1)
		go func() {
			defer s.bgWG.Done()
			s.evaluateAndMaybeDispatch(s.bgCtx, conversationID, name, msgIDs, deliv)
		}()
	})
	s.group.mu.Unlock()
}

func (s *Service) evaluateGroupMessageNow(conversationID, senderKey, senderName string, msgID int64, delivery string) {
	prevIDs := s.group.cancelSender(conversationID, senderKey)
	msgIDs := append(prevIDs, msgID)

	s.bgWG.Add(1)
	go func() {
		defer s.bgWG.Done()
		s.evaluateAndMaybeDispatch(s.bgCtx, conversationID, senderName, msgIDs, delivery)
	}()
}

func (s *Service) evaluateAndMaybeDispatch(ctx context.Context, conversationID, senderName string, batchIDs []int64, delivery string) {
	if ctx.Err() != nil || len(batchIDs) == 0 {
		return
	}
	endpoint := decisionEndpointURL(s.cfg.GroupDecision.URL)
	if endpoint == "" {
		return
	}

	conv, err := s.store.GetConversation(ctx, conversationID)
	if err != nil {
		return
	}
	if len(conv.Participants) < 2 || conv.GroupReplyMode != "auto" {
		return
	}

	unsent, err := s.store.ListUnsentMessages(ctx, conversationID)
	if err != nil || len(unsent) == 0 {
		return
	}

	batchSet := make(map[int64]struct{}, len(batchIDs))
	for _, id := range batchIDs {
		batchSet[id] = struct{}{}
	}
	var batchMsgs []store.Message
	for _, m := range unsent {
		if _, ok := batchSet[m.ID]; ok {
			batchMsgs = append(batchMsgs, m)
		}
	}
	// If another trigger already dispatched these messages while we waited, nothing to judge.
	if len(batchMsgs) == 0 {
		return
	}
	earliestBatchID := batchMsgs[0].ID

	// Fetch recent conversation history for context window (up to 6 prior non-system messages).
	allRecent, err := s.store.ListMessages(ctx, conversationID, store.MessageListOptions{Limit: 32})
	if err != nil {
		return
	}
	var priorMsgs []store.Message
	for _, m := range allRecent {
		if m.ID >= earliestBatchID {
			continue
		}
		if m.SenderKind == "system" {
			continue
		}
		priorMsgs = append(priorMsgs, m)
	}

	threshold := s.cfg.GroupDecision.GeneralThreshold
	if threshold <= 0 {
		threshold = config.DefaultGeneralThreshold
	}
	if len(priorMsgs) > 0 && priorMsgs[len(priorMsgs)-1].SenderKind == "agent" {
		threshold = s.cfg.GroupDecision.PostAttyThreshold
		if threshold <= 0 {
			threshold = config.DefaultPostAttyThreshold
		}
	}

	if len(priorMsgs) > 6 {
		priorMsgs = priorMsgs[len(priorMsgs)-6:]
	}

	stateText := s.buildDecisionState(conv, priorMsgs, senderName, batchMsgs)
	score, err := s.queryDecisionModel(ctx, endpoint, stateText)
	if err != nil {
		// Fall back silently to mentions-only on timeout, network, or HTTP error.
		return
	}
	if score < threshold {
		return
	}

	_, _ = s.dispatchUnsentAndSend(ctx, conv, delivery, true, true)
}

func (s *Service) dispatchUnsentAndSend(ctx context.Context, conv store.Conversation, delivery string, isGroup bool, fromWebOrAPI bool) (bool, error) {
	mu := s.group.lockFor(conv.ID)
	mu.Lock()
	defer mu.Unlock()

	s.group.cancelConversation(conv.ID)

	unsent, err := s.store.ListUnsentMessages(ctx, conv.ID)
	if err != nil {
		return false, err
	}
	if len(unsent) == 0 {
		return false, nil
	}

	ids := make([]int64, len(unsent))
	for i, m := range unsent {
		ids[i] = m.ID
	}

	var promptText string
	if isGroup || len(unsent) > 1 {
		lines := make([]string, len(unsent))
		for i, m := range unsent {
			lines[i] = fmt.Sprintf("[%s]: %s", m.SenderDisplayName, m.BodyMarkdown)
		}
		promptText = strings.Join(lines, "\n")
	} else {
		promptText = unsent[0].BodyMarkdown
	}

	if fromWebOrAPI && (conv.Origin == "voice_live" || conv.Origin == "voice_delegation") {
		if first, err := s.store.ConsumeVoiceWebNotice(ctx, conv.ID); err == nil && first {
			promptText = promptText + "\n\n" + VoiceToWebChannelNotice
		}
	}

	var agentImages []agent.ImageAttachment
	for _, m := range unsent {
		for _, att := range m.Attachments {
			raw, err := os.ReadFile(att.StoragePath)
			if err != nil {
				return false, fmt.Errorf("read attachment %s: %w", att.ID, err)
			}
			agentImages = append(agentImages, agent.ImageAttachment{
				MimeType: att.MimeType,
				Data:     raw,
			})
		}
	}

	if err := s.store.MarkMessagesSentToAgent(ctx, conv.ID, ids); err != nil {
		return false, err
	}

	mode := agent.DeliverySteer
	if delivery == string(agent.DeliveryFollowUp) {
		mode = agent.DeliveryFollowUp
	}

	// Reload conversation so we always pass the latest agent_file_path.
	latestConv, err := s.store.GetConversation(ctx, conv.ID)
	if err == nil {
		conv = latestConv
	}
	if err := s.agent.SendPrompt(ctx, s.conversationSpec(conv), promptText, mode, agentImages...); err != nil {
		return false, err
	}
	return true, nil
}

func (s *Service) buildDecisionState(conv store.Conversation, priorMsgs []store.Message, senderName string, batchMsgs []store.Message) string {
	names := make([]string, 0, len(conv.Participants))
	for _, p := range conv.Participants {
		names = append(names, s.MemberDisplayName(p))
	}
	memberList := formatNameList(names)
	var b strings.Builder
	if memberList != "" {
		fmt.Fprintf(&b, "This is a family group chat. %s are family members. Atty is the family's AI assistant: it answers questions, looks things up, and controls the smart home. Atty is not a person.", memberList)
	} else {
		b.WriteString("This is a family group chat. Atty is the family's AI assistant: it answers questions, looks things up, and controls the smart home. Atty is not a person.")
	}

	if len(priorMsgs) > 0 {
		b.WriteString("\n\n")
		for i, m := range priorMsgs {
			if i > 0 {
				b.WriteByte('\n')
			}
			fmt.Fprintf(&b, "%s: %s", m.SenderDisplayName, truncateDecisionText(m.BodyMarkdown, 600))
		}
	}

	newestParts := make([]string, len(batchMsgs))
	for i, m := range batchMsgs {
		newestParts[i] = m.BodyMarkdown
	}
	newestBody := truncateDecisionText(strings.Join(newestParts, "\n"), 1200)
	fmt.Fprintf(&b, "\n\nNewest message, from %s:\n%s", senderName, newestBody)
	return b.String()
}

func (s *Service) queryDecisionModel(ctx context.Context, endpoint, stateText string) (float64, error) {
	modelName := strings.TrimSpace(s.cfg.GroupDecision.Model)
	if modelName == "" {
		modelName = "d1-2b"
	}
	timeout := s.cfg.GroupDecision.Timeout.Duration
	if timeout <= 0 {
		timeout = config.DefaultGroupTimeout
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	payload := map[string]any{
		"model": modelName,
		"state": stateText,
		"questions": map[string]any{
			"q": map[string]any{
				"type":         "noul",
				"instructions": d12bQuestionInstructions,
			},
		},
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	if strings.TrimSpace(s.cfg.Pi.APIKey) != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(s.cfg.Pi.APIKey))
	}

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return 0, fmt.Errorf("decision model HTTP %d", resp.StatusCode)
	}

	var parsed struct {
		Answers struct {
			Q struct {
				Noul *float64 `json:"noul"`
			} `json:"q"`
		} `json:"answers"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&parsed); err != nil {
		return 0, err
	}
	if parsed.Answers.Q.Noul == nil {
		return 0, fmt.Errorf("decision model response missing answers.q.noul")
	}
	return *parsed.Answers.Q.Noul, nil
}

func decisionEndpointURL(raw string) string {
	base := strings.TrimSpace(raw)
	if base == "" {
		return ""
	}
	base = strings.TrimRight(base, "/")
	if strings.HasSuffix(base, "/v1/systemone") {
		return base
	}
	if strings.HasSuffix(base, "/v1") {
		return base + "/systemone"
	}
	return base + "/v1/systemone"
}

func isExplicitGroupTrigger(body string) bool {
	trimmed := strings.TrimSpace(body)
	if trimmed == "" {
		return false
	}
	lower := strings.ToLower(trimmed)

	// Any /skill:... slash command triggers Atty immediately in a group chat.
	if strings.HasPrefix(lower, "/skill:") && len(lower) > len("/skill:") {
		return true
	}

	// Explicit @atty or @attache mention anywhere in the message at word boundaries.
	if containsHandleMention(lower, "@atty") || containsHandleMention(lower, "@attache") {
		return true
	}

	// Leading "Atty" or "Hey Atty" (allowing optional comma/whitespace/punctuation).
	if hasLeadingAttyAddress(lower) {
		return true
	}

	return false
}

func mentionsOtherParticipant(body, senderID string, participants []string) bool {
	lower := strings.ToLower(body)
	for _, p := range participants {
		if !strings.EqualFold(p, senderID) && containsHandleMention(lower, "@"+strings.ToLower(p)) {
			return true
		}
	}
	return false
}

func containsHandleMention(lowerText, handle string) bool {
	offset := 0
	for {
		idx := strings.Index(lowerText[offset:], handle)
		if idx < 0 {
			return false
		}
		start := offset + idx
		end := start + len(handle)

		beforeOK := true
		if start > 0 {
			r, _ := utf8.DecodeLastRuneInString(lowerText[:start])
			if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '.' || r == '-' {
				beforeOK = false
			}
		}
		afterOK := true
		if end < len(lowerText) {
			r, _ := utf8.DecodeRuneInString(lowerText[end:])
			if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
				afterOK = false
			}
		}
		if beforeOK && afterOK {
			return true
		}
		offset = start + len(handle)
	}
}

func hasLeadingAttyAddress(lowerText string) bool {
	rest := lowerText
	if strings.HasPrefix(rest, "hey") {
		afterHey := rest[len("hey"):]
		if afterHey == "" {
			return false
		}
		r, _ := utf8.DecodeRuneInString(afterHey)
		if !unicode.IsSpace(r) && r != ',' && r != '!' {
			return false
		}
		rest = strings.TrimLeftFunc(afterHey, func(r rune) bool {
			return unicode.IsSpace(r) || r == ',' || r == '!'
		})
	}
	if !strings.HasPrefix(rest, "atty") {
		return false
	}
	afterAtty := rest[len("atty"):]
	if afterAtty == "" {
		return true
	}
	r, _ := utf8.DecodeRuneInString(afterAtty)
	return unicode.IsSpace(r) || slices.Contains([]rune{',', ':', '!', '?', '.', '-', '—'}, r)
}

func formatNameList(names []string) string {
	switch len(names) {
	case 0:
		return ""
	case 1:
		return names[0]
	case 2:
		return names[0] + " and " + names[1]
	default:
		return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
	}
}

func truncateDecisionText(s string, maxRunes int) string {
	trimmed := strings.TrimSpace(s)
	if utf8.RuneCountInString(trimmed) <= maxRunes {
		return trimmed
	}
	runes := []rune(trimmed)
	return strings.TrimSpace(string(runes[:maxRunes-1])) + "…"
}
