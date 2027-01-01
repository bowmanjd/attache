package web

import (
	"context"
	"html/template"
	"slices"
	"strings"

	"github.com/bowmanjd/attache/internal/chat"
	"github.com/bowmanjd/attache/internal/store"
)

// renderMessageList renders one page of a Conversation's messages, with the button
// that loads older ones and the note at the point where a branch began.
// beforeID is 0 for the newest page.
func (s *Server) renderMessageList(conv store.Conversation, origin *chat.BranchOrigin, page store.MessagePage, beforeID int64) template.HTML {
	var out strings.Builder
	if page.HasMore && len(page.Messages) > 0 {
		out.WriteString(s.renderFragment("history_loader", historyLoaderData{
			ConversationID: conv.ID,
			HasMore:        true,
			NextBefore:     page.Messages[0].ID,
		}))
	}
	noteAt := -1
	if origin != nil {
		noteAt = branchNoteIndex(page, origin.LastCopiedMessageID, beforeID)
	}
	for i, m := range page.Messages {
		if i == noteAt {
			out.WriteString(s.renderFragment("branch_note", origin.Source))
		}
		out.WriteString(s.renderMessageHTML(m, conv.Participants, conv.Owner))
	}
	if noteAt == len(page.Messages) {
		out.WriteString(s.renderFragment("branch_note", origin.Source))
	}
	return template.HTML(out.String())
}

// branchNoteIndex returns the index of the message that the note goes in front of,
// or -1 if the note belongs on another page. Copied messages may have been deleted.
func branchNoteIndex(page store.MessagePage, lastCopiedID, beforeID int64) int {
	i := slices.IndexFunc(page.Messages, func(m store.Message) bool { return m.ID > lastCopiedID })
	if i == 0 && page.HasMore {
		return -1
	}
	if i >= 0 {
		return i
	}
	if beforeID != 0 && beforeID <= lastCopiedID {
		return -1
	}
	return len(page.Messages)
}

// branchIsUnused reports whether nothing was written since the branch was created.
func branchIsUnused(origin *chat.BranchOrigin, newestID int64) bool {
	return origin != nil && newestID <= origin.LastCopiedMessageID
}

func (s *Server) branchOrigin(ctx context.Context, member, convID string) *chat.BranchOrigin {
	origin, err := s.chat.GetBranchOrigin(ctx, member, convID)
	if err != nil {
		return nil
	}
	return origin
}
