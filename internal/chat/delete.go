package chat

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/bowmanjd/attache/internal/agent"
	"github.com/bowmanjd/attache/internal/events"
	"github.com/bowmanjd/attache/internal/store"
)

// messageTurn is what the agent was sent at one time and everything that followed,
// up to the next message sent to it.
type messageTurn struct {
	start    time.Time
	messages []store.Message
	answered bool
}

func fromPerson(m store.Message) bool {
	return m.SenderKind == "member" || m.SenderKind == "outside"
}

func isReminder(m store.Message) bool {
	return m.SourcePlatform != nil && *m.SourcePlatform == sourceReminder
}

// splitTurns groups a Conversation's Messages into turns. Messages that the agent
// was never sent belong to no turn and are left out.
func splitTurns(msgs []store.Message) []messageTurn {
	var turns []messageTurn
	var reminders []store.Message
	begin := func(m store.Message) *messageTurn {
		start, _ := time.Parse(time.RFC3339, m.CreatedAt)
		if len(turns) == 0 {
			start = time.Time{}
		}
		turns = append(turns, messageTurn{start: start})
		return &turns[len(turns)-1]
	}
	for _, m := range msgs {
		if !m.SentToAgent {
			continue
		}
		if isReminder(m) {
			// The agent sees reminders together with the next message from a person.
			reminders = append(reminders, m)
			continue
		}
		var turn *messageTurn
		if len(turns) > 0 {
			turn = &turns[len(turns)-1]
		}
		if fromPerson(m) {
			if turn == nil || turn.answered {
				turn = begin(m)
			}
			seen := reminders[max(0, len(reminders)-maxUnseenReminders):]
			turn.messages = append(turn.messages, seen...)
			reminders = nil
		} else {
			if turn == nil {
				turn = begin(m)
			}
			turn.answered = true
		}
		turn.messages = append(turn.messages, m)
	}
	return turns
}

func turnIndex(turns []messageTurn, messageID int64) int {
	return slices.IndexFunc(turns, func(t messageTurn) bool {
		return slices.ContainsFunc(t.messages, func(m store.Message) bool { return m.ID == messageID })
	})
}

// promptTurn tells which turn a prompt to the agent belongs to, or -1. Messages are
// timed to the second, so the text decides between turns that began in the same second.
func promptTurn(turns []messageTurn, at time.Time, prompt string) int {
	second := at.Truncate(time.Second)
	latest := -1
	for i := len(turns) - 1; i >= 0; i-- {
		t := turns[i]
		if t.start.After(second) {
			continue
		}
		if latest < 0 {
			latest = i
		}
		if slices.ContainsFunc(t.messages, func(m store.Message) bool {
			return fromPerson(m) && m.BodyMarkdown != "" && strings.Contains(prompt, m.BodyMarkdown)
		}) {
			return i
		}
		if t.start.Before(second) {
			break
		}
	}
	return latest
}

// deletion is what goes when a Member deletes the turn that a Message is part of.
type deletion struct {
	conv     store.Conversation
	all      []store.Message
	turns    []messageTurn
	turn     int // index in turns, or -1 for a message the agent was never sent
	messages []store.Message
}

func (s *Service) planDeletion(ctx context.Context, memberID, conversationID string, messageID int64) (deletion, error) {
	conv, err := s.GetConversation(ctx, memberID, conversationID)
	if err != nil {
		return deletion{}, err
	}
	msgs, err := s.store.ListAllMessages(ctx, conv.ID)
	if err != nil {
		return deletion{}, err
	}
	i := slices.IndexFunc(msgs, func(m store.Message) bool { return m.ID == messageID })
	if i < 0 {
		return deletion{}, ErrNotFound
	}
	d := deletion{conv: conv, all: msgs, turns: splitTurns(msgs), messages: msgs[i : i+1]}
	if d.turn = turnIndex(d.turns, messageID); d.turn >= 0 {
		d.messages = d.turns[d.turn].messages
	}
	mine := slices.ContainsFunc(d.messages, func(m store.Message) bool {
		return m.SenderID != nil && *m.SenderID == memberID
	})
	if conv.Owner != "household" && conv.Owner != memberID && !mine {
		return deletion{}, ErrForbidden
	}
	return d, nil
}

// TurnMessages returns the Messages that DeleteTurn would delete.
func (s *Service) TurnMessages(ctx context.Context, memberID, conversationID string, messageID int64) ([]store.Message, error) {
	d, err := s.planDeletion(ctx, memberID, conversationID, messageID)
	return d.messages, err
}

// DeleteTurn deletes the turn that a Message is part of: what people wrote, what the
// agent did and answered, and attached images. A Message the agent was never sent is
// deleted alone. Summaries the agent made of earlier messages are kept. It returns
// the IDs of the deleted Messages.
func (s *Service) DeleteTurn(ctx context.Context, memberID, conversationID string, messageID int64) ([]int64, error) {
	// Nothing may be sent to the agent while its file is being changed.
	mu := s.group.lockFor(conversationID)
	mu.Lock()
	defer mu.Unlock()

	d, err := s.planDeletion(ctx, memberID, conversationID, messageID)
	if err != nil {
		return nil, err
	}
	if s.IsStreaming(conversationID) {
		return nil, fmt.Errorf("%w: Atty is still working in this chat. Stop Atty or wait, then delete", ErrConflict)
	}

	var from, to string
	if d.turn >= 0 {
		// A running process remembers the turn and would keep sending it to the model.
		var closedFile string
		if s.agent != nil {
			if closedFile, err = s.agent.CloseConversation(ctx, conversationID); err != nil {
				return nil, err
			}
		}
		// Closing waits for the last answer to be saved, so look at the messages again.
		if d, err = s.planDeletion(ctx, memberID, conversationID, messageID); err != nil {
			return nil, err
		}
		if closedFile != "" {
			d.conv.AgentFilePath = &closedFile
		}
		if err := removeFromAgentFile(d); err != nil {
			return nil, err
		}
		from = d.messages[0].CreatedAt
		var next time.Time
		if d.turn+1 < len(d.turns) {
			next = d.turns[d.turn+1].start
			to = next.UTC().Format(time.RFC3339)
		}
		if err := agent.RemoveWorkerSessions(s.cfg.WorkerSessionsDir(), conversationID, d.turns[d.turn].start, next); err != nil {
			return nil, err
		}
	} else {
		from = d.messages[0].CreatedAt
		to = from
	}

	ids := make([]int64, len(d.messages))
	for i, m := range d.messages {
		ids[i] = m.ID
	}
	attachments, err := s.store.DeleteMessages(ctx, conversationID, ids, from, to)
	if err != nil {
		return nil, err
	}
	for _, path := range attachments {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			slog.Warn("could not delete an attachment", "conversation_id", conversationID, "error", err)
		}
	}
	if err := s.replaceDerivedTitle(ctx, d, ids); err != nil {
		return nil, err
	}
	s.eraseDeleted(ctx, conversationID)

	conv, err := s.store.GetConversation(ctx, conversationID)
	if err != nil {
		return nil, err
	}
	if s.transcript.Enabled(conv) {
		msgs, err := s.store.ListAllMessages(ctx, conversationID)
		if err == nil {
			err = s.transcript.Write(conv, msgs)
		}
		if err != nil {
			return nil, fmt.Errorf("the messages were deleted, but the transcript could not be updated: %w", err)
		}
	}
	s.hub.Forget(conversationID)
	s.publishConvEvent(ctx, events.TypeMessagesDeleted, conversationID, conv.Participants, map[string]any{"message_ids": ids})
	s.publishConvEvent(ctx, events.TypeConversationUpdated, conversationID, conv.Participants, conv)
	return ids, nil
}

func removeFromAgentFile(d deletion) error {
	if d.conv.AgentFilePath == nil || *d.conv.AgentFilePath == "" {
		return nil
	}
	_, err := agent.RemoveTurns(*d.conv.AgentFilePath, func(at time.Time, prompt string) bool {
		return promptTurn(d.turns, at, prompt) == d.turn
	})
	if err != nil {
		return fmt.Errorf("remove the turn from the agent's file: %w", err)
	}
	return nil
}

// replaceDerivedTitle gives the Conversation a new title when its title was made
// from the deleted Messages. Titles that a person chose are kept.
func (s *Service) replaceDerivedTitle(ctx context.Context, d deletion, deleted []int64) error {
	first := slices.IndexFunc(d.all, fromPerson)
	if d.conv.TitleSource != "auto" || first < 0 || !slices.Contains(deleted, d.all[first].ID) {
		return nil
	}
	title := "New Conversation"
	for _, m := range d.all {
		if fromPerson(m) && m.BodyMarkdown != "" && !slices.Contains(deleted, m.ID) {
			title = snippetTitle(m.BodyMarkdown, 60)
			break
		}
	}
	return s.store.UpdateConversationTitle(ctx, d.conv.ID, title, "auto")
}

func (s *Service) eraseDeleted(ctx context.Context, conversationID string) {
	if err := s.store.EraseDeleted(ctx); err != nil {
		slog.Warn("deleted text may remain in the database log until later messages overwrite it",
			"conversation_id", conversationID, "error", err)
	}
}
