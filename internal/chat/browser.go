package chat

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/bowmanjd/attache/internal/agent"
	"github.com/bowmanjd/attache/internal/events"
	"github.com/bowmanjd/attache/internal/store"
)

// ActiveModelVisionStatus reports whether the Conversation's active model can
// read images, and the model's display name.
func (s *Service) ActiveModelVisionStatus(ctx context.Context, conversationID string) (supportsImages bool, displayName string, err error) {
	conv, err := s.store.GetConversation(ctx, conversationID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return false, "", ErrNotFound
		}
		return false, "", err
	}
	if s.models == nil || !s.models.HasConfiguredModels() {
		return true, "", nil
	}
	st, err := s.models.Status(ctx)
	if err != nil {
		return true, "", nil
	}
	if conv.ModelOverride == nil || strings.TrimSpace(*conv.ModelOverride) == "" {
		if st.SharedModelDisplayName != "" {
			return st.SupportsImages, st.SharedModelDisplayName, nil
		}
		return st.SupportsImages, st.SharedModel, nil
	}
	override := strings.TrimSpace(*conv.ModelOverride)
	all := append(st.Catalog, s.extensionModelsForConversation(ctx, conv, st.Catalog, false)...)
	m, ok := findModelInSlice(all, override)
	if !ok {
		return true, override, nil
	}
	if m.DisplayName != "" {
		return m.SupportsImages, m.DisplayName, nil
	}
	return m.SupportsImages, override, nil
}

// CanAccessBrowserProfile reports whether memberID may view or drive profile.
// Members may always access their own profile and "household", or another owner's
// profile when they participate in a Conversation owned by that profile.
func (s *Service) CanAccessBrowserProfile(ctx context.Context, memberID, profile, conversationID string) (bool, error) {
	prof := strings.ToLower(strings.TrimSpace(profile))
	member := strings.TrimSpace(memberID)
	if prof == "" || member == "" {
		return false, nil
	}

	if convID := strings.TrimSpace(conversationID); convID != "" {
		conv, err := s.GetConversation(ctx, member, convID)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				return false, nil
			}
			return false, err
		}
		if !strings.EqualFold(conv.Owner, prof) {
			return false, fmt.Errorf("%w: conversation %s uses Browser Profile %q, not %q", ErrInvalidInput, convID, conv.Owner, prof)
		}
		return true, nil
	}

	if strings.EqualFold(member, prof) || prof == "household" {
		return true, nil
	}
	return s.store.MemberParticipatesInOwnerConversation(ctx, member, prof)
}

// GetConversationInternal returns a Conversation by ID without Member visibility checks
// for trusted internal gateway subsystems such as browser orchestration.
func (s *Service) GetConversationInternal(ctx context.Context, conversationID string) (store.Conversation, error) {
	conv, err := s.store.GetConversation(ctx, strings.TrimSpace(conversationID))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return store.Conversation{}, ErrNotFound
		}
		return store.Conversation{}, err
	}
	return conv, nil
}

// RecordBrowserNotice persists a system notice (browser_drive_started or browser_drive_ended)
// in conversationID, updates the derived transcript, and broadcasts message_created.
func (s *Service) RecordBrowserNotice(ctx context.Context, conversationID, eventKind, body string) (store.Message, error) {
	conv, err := s.store.GetConversation(ctx, strings.TrimSpace(conversationID))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return store.Message{}, ErrNotFound
		}
		return store.Message{}, err
	}
	msg, err := s.store.CreateMessage(ctx, store.CreateMessageParams{
		ConversationID:    conv.ID,
		SenderKind:        "system",
		SenderDisplayName: "System",
		BodyMarkdown:      strings.TrimSpace(body),
		EventKind:         strings.TrimSpace(eventKind),
		SentToAgent:       true,
	})
	if err != nil {
		return store.Message{}, err
	}
	if updatedConv, err := s.store.GetConversation(ctx, conv.ID); err == nil {
		conv = updatedConv
		s.syncTranscript(ctx, conv)
	}
	s.publishConvEvent(ctx, events.TypeMessageCreated, conv.ID, conv.Participants, msg)
	return msg, nil
}

// ResumeAfterBrowserHandBack sends a continuation prompt to Atty after User-Driven
// Browsing ends so Atty resumes work with any optional Member note.
func (s *Service) ResumeAfterBrowserHandBack(ctx context.Context, conversationID, promptText string) error {
	if s.agent == nil {
		return nil
	}
	conv, err := s.store.GetConversation(ctx, strings.TrimSpace(conversationID))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return ErrNotFound
		}
		return err
	}
	return s.agent.SendPrompt(ctx, s.conversationSpec(conv), promptText, agent.DeliverySteer)
}
