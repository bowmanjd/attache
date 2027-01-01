package chat

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/bowmanjd/attache/internal/agent"
	"github.com/bowmanjd/attache/internal/events"
	"github.com/bowmanjd/attache/internal/store"
)

const branchTitleSuffix = " (branch)"

// BranchConversation creates a Conversation that continues from an earlier point of
// another one. It holds copies of all Messages up to the end of the turn that the
// given Message is part of, and the agent remembers those turns. Only the Member who
// branches takes part in it. The existing Conversation does not change.
func (s *Service) BranchConversation(ctx context.Context, memberID, conversationID string, messageID int64) (_ store.Conversation, err error) {
	mu := s.group.lockFor(conversationID)
	mu.Lock()
	defer mu.Unlock()

	conv, _, err := s.conversationMessage(ctx, memberID, conversationID, messageID)
	if err != nil {
		return store.Conversation{}, err
	}
	msgs, err := s.store.ListAllMessages(ctx, conv.ID)
	if err != nil {
		return store.Conversation{}, err
	}
	turns := splitTurns(msgs)
	lastTurn, lastID := branchPoint(turns, messageID)
	if lastTurn >= 0 && lastTurn == len(turns)-1 && s.IsStreaming(conv.ID) {
		return store.Conversation{}, fmt.Errorf("%w: Atty is still working on this. Stop Atty or wait, then branch", ErrConflict)
	}

	var created []string
	defer func() {
		if err != nil {
			for _, path := range created {
				_ = os.Remove(path)
			}
		}
	}()

	var agentFile string
	if lastTurn >= 0 {
		if conv.AgentFilePath == nil || *conv.AgentFilePath == "" {
			return store.Conversation{}, errors.New("Atty's record of this chat is missing")
		}
		agentFile, err = agent.CopyTurns(*conv.AgentFilePath, func(at time.Time, prompt string) bool {
			return promptTurn(turns, at, prompt) <= lastTurn
		})
		if err != nil {
			return store.Conversation{}, fmt.Errorf("copy Atty's record of the chat: %w", err)
		}
		created = append(created, agentFile)
	}

	end := slices.IndexFunc(msgs, func(m store.Message) bool { return m.ID > lastID })
	if end >= 0 {
		msgs = msgs[:end]
	}
	for i := range msgs {
		var copies []store.Attachment
		for _, a := range msgs[i].Attachments {
			a.ID = store.NewID("att")
			source := a.StoragePath
			a.StoragePath = filepath.Join(s.cfg.AttachmentsDir(), a.ID)
			if err := copyFile(source, a.StoragePath); errors.Is(err, os.ErrNotExist) {
				continue
			} else if err != nil {
				return store.Conversation{}, fmt.Errorf("copy an image: %w", err)
			}
			created = append(created, a.StoragePath)
			copies = append(copies, a)
		}
		msgs[i].Attachments = copies
	}

	branch, err := s.store.CreateBranch(ctx, store.BranchParams{
		SourceID:      conv.ID,
		Owner:         memberID,
		Title:         strings.TrimSuffix(conv.Title, branchTitleSuffix) + branchTitleSuffix,
		TitleSource:   conv.TitleSource,
		ThinkingLevel: conv.ThinkingLevel,
		ThinkingModel: conv.ThinkingModel,
		ModelOverride: conv.ModelOverride,
		AgentFilePath: agentFile,
		Messages:      msgs,
	})
	if err != nil {
		return store.Conversation{}, err
	}
	s.syncTranscript(ctx, branch)
	s.publishConvEvent(ctx, events.TypeConversationUpdated, branch.ID, branch.Participants, branch)
	return branch, nil
}

// BranchOrigin says where a branch came from.
type BranchOrigin struct {
	LastCopiedMessageID int64
	// Source is nil if the Member cannot open the original Conversation or it was deleted.
	Source *store.Conversation
}

// GetBranchOrigin returns nil for a Conversation that is not a branch.
func (s *Service) GetBranchOrigin(ctx context.Context, memberID, conversationID string) (*BranchOrigin, error) {
	branch, err := s.store.GetBranch(ctx, conversationID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	origin := &BranchOrigin{LastCopiedMessageID: branch.LastCopiedMessageID}
	if branch.SourceID != "" {
		source, err := s.GetConversation(ctx, memberID, branch.SourceID)
		if err == nil {
			origin.Source = &source
		} else if !errors.Is(err, ErrNotFound) {
			return nil, err
		}
	}
	return origin, nil
}

// branchPoint returns the last turn and the last Message ID to copy when branching
// from a Message. The turn is -1 if the agent was sent nothing up to that Message.
func branchPoint(turns []messageTurn, messageID int64) (int, int64) {
	turn, last := -1, messageID
	for i, t := range turns {
		if slices.ContainsFunc(t.messages, func(m store.Message) bool { return !isReminder(m) && m.ID <= messageID }) {
			turn = i
		}
	}
	if turn >= 0 {
		for _, m := range turns[turn].messages {
			last = max(last, m.ID)
		}
	}
	return turn, last
}

func copyFile(source, target string) error {
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if err = errors.Join(err, out.Close()); err != nil {
		_ = os.Remove(target)
	}
	return err
}
