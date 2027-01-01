package chat

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/bowmanjd/attache/internal/agent"
	"github.com/bowmanjd/attache/internal/config"
	"github.com/bowmanjd/attache/internal/events"
	"github.com/bowmanjd/attache/internal/store"
	"github.com/bowmanjd/attache/internal/thinking"
)

// CreateVoiceConversation creates a Conversation owned by speaker (a configured Member
// or "household") for voice delegation or live spoken voice.
func (s *Service) CreateVoiceConversation(ctx context.Context, owner, origin, satelliteID, title string) (store.Conversation, error) {
	resolvedOwner := strings.TrimSpace(owner)
	if resolvedOwner == "" {
		resolvedOwner = "household"
	}
	if origin == "" {
		origin = "voice_delegation"
	}

	var participants []string
	if resolvedOwner == "household" {
		if s.roster != nil && len(s.roster.Members) > 0 {
			participants = append(participants, s.roster.Names()...)
		}
	} else {
		participants = []string{resolvedOwner}
	}

	thinkingLevel := thinking.Default
	if origin == "voice_live" {
		thinkingLevel = "off"
	}

	conv, err := s.store.CreateConversation(ctx, store.CreateConversationParams{
		Owner:            resolvedOwner,
		Title:            title,
		Origin:           origin,
		VoiceSatelliteID: strings.TrimSpace(satelliteID),
		ThinkingLevel:    thinkingLevel,
		Participants:     participants,
	})
	if err != nil {
		return store.Conversation{}, err
	}
	s.publishConvEvent(ctx, events.TypeConversationUpdated, conv.ID, conv.Participants, conv)
	return conv, nil
}

// GetVoiceConversation enforces voice speaker visibility: a named Member may access
// Conversations they participate in plus household Conversations; household may access
// household Conversations only.
func (s *Service) GetVoiceConversation(ctx context.Context, speaker, conversationID string) (store.Conversation, error) {
	conv, err := s.store.GetConversation(ctx, strings.TrimSpace(conversationID))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return store.Conversation{}, ErrNotFound
		}
		return store.Conversation{}, err
	}

	sp := strings.TrimSpace(speaker)
	if sp == "" || strings.EqualFold(sp, "household") {
		if conv.Owner != "household" {
			return store.Conversation{}, ErrNotFound
		}
		return conv, nil
	}

	if conv.Owner == "household" {
		return conv, nil
	}
	ok, err := s.store.IsParticipant(ctx, conv.ID, sp)
	if err != nil {
		return store.Conversation{}, err
	}
	if !ok {
		return store.Conversation{}, ErrNotFound
	}
	return conv, nil
}

// SetVoiceConversationModel updates a voice Conversation's model_override (nil means
// follow the Shared Model) and pushes the selection to any running agent process.
func (s *Service) SetVoiceConversationModel(ctx context.Context, conversationID string, override *string, provider, modelID string) (store.Conversation, error) {
	if err := s.store.UpdateConversationModel(ctx, conversationID, override, true, "", ""); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return store.Conversation{}, ErrNotFound
		}
		return store.Conversation{}, err
	}
	updated, err := s.store.GetConversation(ctx, conversationID)
	if err != nil {
		return store.Conversation{}, err
	}
	if s.agent != nil && s.agent.IsRunning(conversationID) && provider != "" && modelID != "" {
		_ = s.agent.SetModel(ctx, conversationID, provider, modelID)
	}
	s.publishConvEvent(ctx, events.TypeConversationUpdated, updated.ID, updated.Participants, updated)
	return updated, nil
}

// DispatchVoiceDelegationMessage persists a voice-delegation user message in conv,
// updates its auto-title and transcript, and dispatches the turn to the agent process.
func (s *Service) DispatchVoiceDelegationMessage(ctx context.Context, conversationID, speaker, task, contextRecap string) (store.Message, error) {
	conv, err := s.store.GetConversation(ctx, conversationID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return store.Message{}, ErrNotFound
		}
		return store.Message{}, err
	}

	body := strings.TrimSpace(task)
	if body == "" {
		return store.Message{}, fmt.Errorf("%w: task is required", ErrInvalidInput)
	}

	existingCount, err := s.store.CountMessages(ctx, conv.ID)
	if err != nil {
		return store.Message{}, err
	}

	senderID := ""
	displayName := "Household"
	if sp := strings.TrimSpace(speaker); sp != "" && !strings.EqualFold(sp, "household") {
		senderID = sp
		displayName = s.MemberDisplayName(sp)
	}

	wasArchived := conv.ArchivedAt != nil
	msg, err := s.store.CreateMessage(ctx, store.CreateMessageParams{
		ConversationID:    conv.ID,
		SenderKind:        "member",
		SenderID:          senderID,
		SenderDisplayName: displayName,
		BodyMarkdown:      body,
		SentToAgent:       false,
	})
	if err != nil {
		return store.Message{}, err
	}

	convUpdated := wasArchived
	if existingCount == 0 && conv.TitleSource == "auto" && (conv.Title == "" || conv.Title == "New Conversation") {
		title := snippetTitle(body, 60)
		if err := s.store.UpdateConversationTitle(ctx, conv.ID, title, "auto"); err == nil {
			convUpdated = true
		}
	}

	if updatedConv, err := s.store.GetConversation(ctx, conv.ID); err == nil {
		conv = updatedConv
		s.syncTranscript(ctx, conv)
		if convUpdated {
			s.publishConvEvent(ctx, events.TypeConversationUpdated, conv.ID, conv.Participants, conv)
		}
	}

	// Bundle any earlier unsent messages along with this voice task.
	unsent, err := s.store.ListUnsentMessages(ctx, conv.ID)
	if err != nil {
		return store.Message{}, err
	}
	ids := make([]int64, 0, len(unsent))
	for _, m := range unsent {
		ids = append(ids, m.ID)
	}
	if err := s.store.MarkMessagesSentToAgent(ctx, conv.ID, ids); err != nil {
		return store.Message{}, err
	}

	var promptText string
	if len(unsent) > 1 {
		lines := make([]string, len(unsent))
		for i, m := range unsent {
			lines[i] = fmt.Sprintf("[%s]: %s", m.SenderDisplayName, m.BodyMarkdown)
		}
		promptText = strings.Join(lines, "\n")
	} else {
		promptText = body
	}
	if recap := strings.TrimSpace(contextRecap); recap != "" {
		promptText = "Context from recent voice conversation: " + recap + "\n\n" + promptText
	}

	msg.SentToAgent = true
	s.publishConvEvent(ctx, events.TypeMessageCreated, conv.ID, conv.Participants, msg)

	latestConv, err := s.store.GetConversation(ctx, conv.ID)
	if err == nil {
		conv = latestConv
	}
	if err := s.agent.SendPrompt(ctx, s.conversationSpec(conv), promptText, agent.DeliverySteer); err != nil {
		return msg, err
	}
	return msg, nil
}

// LookupMember resolves a configured Member name case-insensitively.
func (s *Service) LookupMember(name string) (config.MemberEntry, bool) {
	if s.roster == nil {
		return config.MemberEntry{}, false
	}
	return s.roster.LookupMember(name)
}

// KnownMemberNames returns the configured Member names in roster order.
func (s *Service) KnownMemberNames() []string {
	if s.roster == nil {
		return nil
	}
	return s.roster.Names()
}

// StopConversation aborts any active turn in a Conversation, without checking who asked.
func (s *Service) StopConversation(ctx context.Context, conversationID string) error {
	if s.agent == nil {
		return nil
	}
	return s.agent.Stop(ctx, conversationID)
}

// RecordVoiceStop saves a spoken stop phrase and the reply to it without sending
// either to the agent, so the transcript shows why the exchange ended.
func (s *Service) RecordVoiceStop(ctx context.Context, conversationID, phrase, reply string) error {
	conv, err := s.store.GetConversation(ctx, conversationID)
	if err != nil {
		return err
	}
	said := store.CreateMessageParams{
		ConversationID:    conv.ID,
		SenderKind:        "member",
		SenderDisplayName: "Household",
		BodyMarkdown:      phrase,
		SentToAgent:       true,
	}
	if conv.Owner != "household" {
		said.SenderID = conv.Owner
		said.SenderDisplayName = s.MemberDisplayName(conv.Owner)
	}
	answered := store.CreateMessageParams{
		ConversationID:    conv.ID,
		SenderKind:        "agent",
		SenderDisplayName: "Atty",
		BodyMarkdown:      reply,
		SentToAgent:       true,
	}
	for _, params := range []store.CreateMessageParams{said, answered} {
		msg, err := s.store.CreateMessage(ctx, params)
		if err != nil {
			return err
		}
		s.publishConvEvent(ctx, events.TypeMessageCreated, conv.ID, conv.Participants, msg)
	}
	s.syncTranscript(ctx, conv)
	return nil
}

// DeleteVoiceConversation hard-deletes a stub voice Conversation using Attaché's
// standard hard-delete path (process close, SQLite rows, attachments, session file, transcript).
func (s *Service) DeleteVoiceConversation(ctx context.Context, conversationID string) error {
	conv, err := s.store.GetConversation(ctx, conversationID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return err
	}
	return s.hardDeleteConversation(ctx, conv)
}

// DispatchWithPrompt saves body as speaker's message and delivers it to the
// Conversation's agent process, steering a turn that is already running. When
// promptOverride is set, the agent receives that instead. An empty body saves no message.
func (s *Service) DispatchWithPrompt(ctx context.Context, conversationID, speaker, body, promptOverride string) (store.Message, error) {
	conv, err := s.store.GetConversation(ctx, conversationID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return store.Message{}, ErrNotFound
		}
		return store.Message{}, err
	}

	trimmed := strings.TrimSpace(body)
	promptText := strings.TrimSpace(promptOverride)
	if trimmed == "" && promptText == "" {
		return store.Message{}, fmt.Errorf("%w: message body is required", ErrInvalidInput)
	}

	var msg store.Message
	if trimmed != "" {
		existingCount, err := s.store.CountMessages(ctx, conv.ID)
		if err != nil {
			return store.Message{}, err
		}

		senderID := ""
		displayName := "Household"
		if sp := strings.TrimSpace(speaker); sp != "" && !strings.EqualFold(sp, "household") {
			senderID = sp
			displayName = s.MemberDisplayName(sp)
		}

		wasArchived := conv.ArchivedAt != nil
		msg, err = s.store.CreateMessage(ctx, store.CreateMessageParams{
			ConversationID:    conv.ID,
			SenderKind:        "member",
			SenderID:          senderID,
			SenderDisplayName: displayName,
			BodyMarkdown:      trimmed,
			SentToAgent:       true,
		})
		if err != nil {
			return store.Message{}, err
		}

		convUpdated := wasArchived
		if existingCount == 0 && conv.TitleSource == "auto" && (conv.Title == "" || conv.Title == "New Conversation") {
			title := snippetTitle(trimmed, 60)
			if err := s.store.UpdateConversationTitle(ctx, conv.ID, title, "auto"); err == nil {
				convUpdated = true
			}
		}

		if updatedConv, err := s.store.GetConversation(ctx, conv.ID); err == nil {
			conv = updatedConv
			s.syncTranscript(ctx, conv)
			if convUpdated {
				s.publishConvEvent(ctx, events.TypeConversationUpdated, conv.ID, conv.Participants, conv)
			}
		}
		s.publishConvEvent(ctx, events.TypeMessageCreated, conv.ID, conv.Participants, msg)
	}

	if promptText == "" {
		promptText = trimmed
	}

	if latestConv, err := s.store.GetConversation(ctx, conv.ID); err == nil {
		conv = latestConv
	}
	if err := s.agent.SendPrompt(ctx, s.conversationSpec(conv), promptText, agent.DeliverySteer); err != nil {
		return msg, err
	}
	return msg, nil
}
