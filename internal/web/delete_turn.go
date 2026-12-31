package web

import (
	"bytes"
	"context"
	"errors"
	"html/template"
	"net/http"
	"strconv"
	"strings"

	"github.com/bowmanjd/attache/internal/chat"
	"github.com/bowmanjd/attache/internal/store"
)

type deleteTurnDialog struct {
	ConversationID string
	MessageID      int64
	Messages       []deletedMessageView
	WithSteps      bool
	Error          string
}

type deletedMessageView struct {
	SenderDisplayName string
	Excerpt           string
}

type problemDialog struct {
	Title string
	Text  string
}

type turnDeletedDialog struct {
	Searched   bool
	Found      []chat.FoundText
	Incomplete bool
}

func (s *Server) handleDeleteTurnDialog(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	if msgID, ok := messageIDFromPath(w, r); ok {
		s.writeDeleteTurnDialog(w, r, member, msgID, http.StatusOK, "")
	}
}

func (s *Server) handleDeleteTurn(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	msgID, ok := messageIDFromPath(w, r)
	if !ok {
		return
	}
	convID := r.PathValue("id")
	find := strings.TrimSpace(r.PostFormValue("find"))
	if find != "" {
		if err := chat.CheckFindText(find); err != nil {
			s.writeDeleteTurnDialog(w, r, member, msgID, http.StatusBadRequest, "The text to look for is too short. Nothing was deleted.")
			return
		}
	}
	if _, err := s.chat.DeleteTurn(r.Context(), member, convID, msgID); err != nil {
		if errors.Is(err, chat.ErrConflict) {
			s.writeDeleteTurnDialog(w, r, member, msgID, http.StatusConflict, "Atty is still working in this chat. Stop Atty or wait, then try again.")
			return
		}
		s.writeDeleteTurnError(w, r, err)
		return
	}

	var result turnDeletedDialog
	if find != "" {
		result.Searched = true
		found, err := s.chat.FindText(r.Context(), member, find)
		result.Found, result.Incomplete = found.Found, found.Incomplete || err != nil
	}
	s.renderTemplate(w, "dialog_turn_deleted", result)
}

func (s *Server) writeDeleteTurnDialog(w http.ResponseWriter, r *http.Request, member string, msgID int64, status int, problem string) {
	msgs, err := s.chat.TurnMessages(r.Context(), member, r.PathValue("id"), msgID)
	if err != nil {
		s.writeDeleteTurnError(w, r, err)
		return
	}
	data := deleteTurnDialog{ConversationID: r.PathValue("id"), MessageID: msgID, Error: problem}
	for _, m := range msgs {
		data.Messages = append(data.Messages, deletedMessageView{SenderDisplayName: m.SenderDisplayName, Excerpt: messageExcerpt(m)})
		data.WithSteps = data.WithSteps || m.SentToAgent
	}
	s.writeDialog(w, status, "dialog_delete_turn", data)
}

func (s *Server) writeDialog(w http.ResponseWriter, status int, name string, data any) {
	var buf bytes.Buffer
	if err := s.tmpl.ExecuteTemplate(&buf, name, data); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = buf.WriteTo(w)
}

func (s *Server) writeDeleteTurnError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, chat.ErrNotFound):
		http.NotFound(w, r)
	case errors.Is(err, chat.ErrForbidden):
		s.writeDialog(w, http.StatusForbidden, "dialog_problem", problemDialog{
			Title: "You cannot delete this",
			Text:  "Only the owner of this chat or someone who wrote one of these messages can delete them.",
		})
	default:
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func messageIDFromPath(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("msg_id"), 10, 64)
	if err != nil || id <= 0 {
		http.Error(w, "msg_id must be a positive integer", http.StatusBadRequest)
		return 0, false
	}
	return id, true
}

func messageExcerpt(m store.Message) string {
	const limit = 80
	text := []rune(strings.Join(strings.Fields(m.BodyMarkdown), " "))
	switch {
	case len(text) > limit:
		return string(text[:limit]) + "…"
	case len(text) == 0 && len(m.Attachments) > 0:
		return "(image)"
	}
	return string(text)
}

func (s *Server) renderSentHistoryPartial(ctx context.Context, member, convID string) string {
	sent, err := s.chat.ListMemberSentMessages(ctx, member, convID, 50)
	if err != nil {
		return ""
	}
	var out strings.Builder
	out.WriteString(`<hx-partial hx-target=".sent-history" hx-swap="innerHTML">`)
	for _, text := range sent {
		out.WriteString(`<li>` + template.HTMLEscapeString(text) + `</li>`)
	}
	out.WriteString(`</hx-partial>`)
	return out.String()
}
