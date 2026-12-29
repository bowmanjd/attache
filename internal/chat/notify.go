package chat

import (
	"context"
	"errors"

	"github.com/bowmanjd/attache/internal/events"
	"github.com/bowmanjd/attache/internal/store"
)

// sourceReminder marks a message that no agent turn wrote.
const sourceReminder = "reminder"

// maxUnseenReminders is how many the agent is told about when someone replies.
const maxUnseenReminders = 10

// RecordReminder saves a message from a script as if Atty had said it. An empty
// or deleted conversationID starts a new Conversation. The message counts as not
// yet sent to the agent, so the agent sees it when someone replies.
func (s *Service) RecordReminder(ctx context.Context, conversationID, owner, body string) (store.Conversation, store.Message, error) {
	conv, err := s.store.GetConversation(ctx, conversationID)
	if errors.Is(err, store.ErrNotFound) {
		params := store.CreateConversationParams{Owner: owner, Title: "Reminders", TitleSource: "manual", Origin: "web"}
		if owner == "household" {
			params.Title = "Household reminders"
			params.Participants = s.KnownMemberNames()
		}
		conv, err = s.store.CreateConversation(ctx, params)
	}
	if err != nil {
		return store.Conversation{}, store.Message{}, err
	}
	msg, err := s.store.CreateMessage(ctx, store.CreateMessageParams{
		ConversationID:    conv.ID,
		SenderKind:        "agent",
		SenderDisplayName: "Atty",
		BodyMarkdown:      body,
		SourcePlatform:    sourceReminder,
	})
	if err != nil {
		return store.Conversation{}, store.Message{}, err
	}
	if unseen, err := s.store.ListUnsentMessages(ctx, conv.ID); err == nil && len(unseen) > maxUnseenReminders {
		var old []int64
		for _, m := range unseen[:len(unseen)-maxUnseenReminders] {
			if m.SourcePlatform != nil && *m.SourcePlatform == sourceReminder {
				old = append(old, m.ID)
			}
		}
		if err := s.store.MarkMessagesSentToAgent(ctx, conv.ID, old); err != nil {
			return store.Conversation{}, store.Message{}, err
		}
	}
	if updated, err := s.store.GetConversation(ctx, conv.ID); err == nil {
		conv = updated
	}
	s.syncTranscript(ctx, conv)
	s.publishConvEvent(ctx, events.TypeConversationUpdated, conv.ID, conv.Participants, conv)
	s.publishConvEvent(ctx, events.TypeMessageCreated, conv.ID, conv.Participants, msg)
	return conv, msg, nil
}
