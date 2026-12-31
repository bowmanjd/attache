package web

import (
	"errors"
	"mime"
	"net/http"
	"strings"
	"time"
	"unicode"

	"github.com/bowmanjd/attache/internal/chat"
)

func (s *Server) handleMessageMarkdown(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	msgID, ok := messageIDFromPath(w, r)
	if !ok {
		return
	}
	convID := r.PathValue("id")
	msg, err := s.chat.GetMessage(r.Context(), member, convID, msgID)
	if err != nil {
		writeMessageError(w, r, err)
		return
	}
	conv, err := s.chat.GetConversation(r.Context(), member, convID)
	if err != nil {
		writeMessageError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{
		"filename": exportFileName(conv.Title, msg.CreatedAt),
	}))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write([]byte(strings.TrimRight(msg.BodyMarkdown, "\n") + "\n"))
}

func (s *Server) handleBranchConversation(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	msgID, ok := messageIDFromPath(w, r)
	if !ok {
		return
	}
	branch, err := s.chat.BranchConversation(r.Context(), member, r.PathValue("id"), msgID)
	if errors.Is(err, chat.ErrConflict) {
		s.writeDialog(w, http.StatusConflict, "dialog_problem", problemDialog{
			Title: "Atty is still working on this",
			Text:  "Stop Atty or wait for the answer, then branch again.",
		})
		return
	}
	if err != nil {
		writeMessageError(w, r, err)
		return
	}
	s.redirectPage(w, r, "/c/"+branch.ID)
}

func writeMessageError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, chat.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if errors.Is(err, chat.ErrForbidden) {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	http.Error(w, err.Error(), http.StatusInternalServerError)
}

func exportFileName(title, createdAt string) string {
	words := strings.FieldsFunc(title, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) })
	name := []rune(strings.Join(words, "-"))
	name = name[:min(len(name), 60)]
	if at, err := time.Parse(time.RFC3339, createdAt); err == nil {
		return strings.Trim(string(name)+at.Local().Format("-2006-01-02-1504"), "-") + ".md"
	}
	return string(name) + ".md"
}
