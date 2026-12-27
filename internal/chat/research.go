package chat

import (
	"context"

	"github.com/bowmanjd/attache/internal/events"
	"github.com/bowmanjd/attache/internal/store"
)

type TurnOutcome string

const (
	TurnCompleted TurnOutcome = "completed"
	TurnAborted   TurnOutcome = "aborted"
	TurnFailed    TurnOutcome = "failed"
)

// TurnEnd describes how a turn of the agent's work ended.
type TurnEnd struct {
	ConversationID string
	Outcome        TurnOutcome
	// HelpRequested is true when the turn ended to wait for a person in the browser.
	HelpRequested bool
}

// SetTurnObserver registers fn to be called after each turn ends. Call it before
// any agent process starts. fn must not block.
func (s *Service) SetTurnObserver(fn func(TurnEnd)) {
	s.turnObserver = fn
}

func (s *Service) observeTurnEnd(end TurnEnd) {
	if s.turnObserver != nil {
		s.turnObserver(end)
	}
}

// CreateResearchConversation creates an ordinary web Conversation for long work,
// so its answer notifies Participants and it can be read, stopped and continued like any other.
func (s *Service) CreateResearchConversation(ctx context.Context, owner, title string, participants []string) (store.Conversation, error) {
	if owner == "household" && len(participants) == 0 {
		participants = s.KnownMemberNames()
	}
	conv, err := s.store.CreateConversation(ctx, store.CreateConversationParams{
		Owner:         owner,
		Title:         title,
		TitleSource:   "manual",
		Origin:        "web",
		ThinkingLevel: "high",
		Participants:  participants,
	})
	if err != nil {
		return store.Conversation{}, err
	}
	s.publishConvEvent(ctx, events.TypeConversationUpdated, conv.ID, conv.Participants, conv)
	return conv, nil
}
