package web

import (
	"context"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"strings"

	"github.com/bowmanjd/attache/internal/chat"
	"github.com/bowmanjd/attache/internal/models"
	"github.com/bowmanjd/attache/internal/store"
	"github.com/bowmanjd/attache/internal/thinking"
)

// handleIndex shows an empty chat. Nothing is stored until the first message is sent.
func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	cursor := s.hub.CurrentID()
	profile := profileFromQuery(member, r.URL.Query())
	sidebar, err := s.buildSidebar(r.Context(), member, profile, "", store.ConversationListOptions{})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	modelState, _ := s.chat.ModelsStateForUI(r.Context(), member, "")
	s.renderPage(w, pageData{
		Member:         member,
		OIDCEnabled:    s.oidcEnabled(),
		BrowserEnabled: s.browserEnabled(),
		Sidebar:        sidebar,
		EventsURL:      "/ui/events?" + url.Values{"profile": {profile}, "since": {cursor}}.Encode(),
		SlashCommands:  s.chat.SlashMenuCommands(r.Context(), member, ""),
		MentionTargets: s.buildMentionTargets([]string{member}),
		ModelControls:  s.modelControls(r.Context(), member, "", modelState),
		ModelBanner:    buildModelBannerFromState(modelState),
	})
}

// handleNewChatModel shows a choice from the model menu before the Conversation exists.
func (s *Server) handleNewChatModel(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	st, err := s.chat.ModelsStateForUI(r.Context(), member, "")
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	alias := strings.TrimSpace(r.FormValue("model"))
	for _, m := range st.Catalog {
		if m.Alias == alias {
			st.ConversationModel = m.Alias
			st.ConversationModelDisplayName = m.DisplayName
			st.ConversationThinkingLevels = m.ThinkingLevels
			st.ThinkingLevel = s.chat.DefaultThinkingLevel(r.Context(), member, m)
			break
		}
	}
	if level := strings.ToLower(strings.TrimSpace(r.FormValue("thinking"))); thinking.Valid(level) {
		st.ThinkingLevel = level
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(s.renderModelControlsInto("#model-controls", s.modelControls(r.Context(), member, "", st))))
}

// newChatForm holds everything needed to repeat a first message after a confirmation dialog.
type newChatForm struct {
	Owner         string
	Body          string
	AttachmentIDs []string
	Model         string
	Thinking      string
}

func splitFormIDs(values []string) []string {
	var ids []string
	for _, raw := range values {
		for _, part := range strings.Split(raw, ",") {
			if id := strings.TrimSpace(part); id != "" {
				ids = append(ids, id)
			}
		}
	}
	return ids
}

// handleCreateConversation creates a Conversation and sends its first message, if there is one.
// When the message cannot be sent, the Conversation is removed and the text stays in the composer.
func (s *Server) handleCreateConversation(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form data", http.StatusBadRequest)
		return
	}
	form := newChatForm{
		Owner:         strings.TrimSpace(r.FormValue("owner")),
		Body:          r.FormValue("body"),
		AttachmentIDs: splitFormIDs(r.Form["attachment_ids"]),
		Model:         strings.TrimSpace(r.FormValue("model")),
		Thinking:      strings.TrimSpace(r.FormValue("thinking")),
	}
	if m := strings.TrimSpace(r.FormValue("switch_model")); m != "" {
		form.Model = m
	}
	force := strings.EqualFold(strings.TrimSpace(r.FormValue("force")), "true")

	if strings.TrimSpace(form.Body) == "/new" {
		s.redirectPage(w, r, profileHomeURL(profileForOwner(member, form.Owner)))
		return
	}

	conv, err := s.chat.CreateConversationWithOptions(r.Context(), member, chat.CreateConversationOptions{
		Owner:  form.Owner,
		Origin: "web",
	})
	if err != nil {
		switch {
		case errors.Is(err, chat.ErrForbidden):
			http.Error(w, err.Error(), http.StatusForbidden)
		case errors.Is(err, chat.ErrInvalidInput):
			http.Error(w, err.Error(), http.StatusBadRequest)
		default:
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
		return
	}

	if strings.TrimSpace(form.Body) != "" || len(form.AttachmentIDs) > 0 {
		if err := s.sendFirstMessage(r.Context(), member, conv.ID, form, force); err != nil && s.writeFirstMessageError(w, r, member, conv.ID, form, err) {
			return
		}
	}
	s.redirectPage(w, r, "/c/"+conv.ID)
}

func (s *Server) sendFirstMessage(ctx context.Context, member, convID string, form newChatForm, force bool) error {
	if form.Model != "" || form.Thinking != "" {
		if _, err := s.chat.SetConversationModel(ctx, member, convID, form.Model, form.Thinking, force); err != nil {
			return err
		}
	}
	// A new chat is addressed to Atty even in the household profile, so always ask for a reply.
	_, err := s.chat.SendMessage(ctx, member, convID, chat.SendMessageRequest{
		Body:          form.Body,
		AttachmentIDs: form.AttachmentIDs,
		Origin:        "web",
		Trigger:       "always",
	})
	return err
}

// writeFirstMessageError reports a message that was not stored and removes the empty Conversation.
// It returns false when the message was stored, so that the Conversation is kept.
func (s *Server) writeFirstMessageError(w http.ResponseWriter, r *http.Request, member, convID string, form newChatForm, err error) bool {
	var visionErr chat.ModelLacksVisionError
	isVision := errors.As(err, &visionErr)
	isBusy := errors.Is(err, models.ErrSharedModelBusy)
	if msgs, listErr := s.chat.ListMessages(r.Context(), member, convID, store.MessageListOptions{Limit: 1}); listErr != nil || len(msgs) > 0 {
		return false
	}
	_ = s.chat.DeleteConversation(r.Context(), member, convID)

	switch {
	case isVision:
		s.writeVisionDialog409(w, "", form, visionErr)
	case isBusy:
		if fields := strings.Fields(form.Body); len(fields) > 1 && fields[0] == "/model" {
			form.Model = fields[1]
		}
		s.writeBusyDialog409(w, r.Context(), member, "", form)
	default:
		writeComposerError(w, err)
	}
	return true
}

func writeComposerError(w http.ResponseWriter, err error) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = fmt.Fprintf(w, `<hx-partial hx-target="#composer-error" hx-swap="outerHTML"><p id="composer-error" class="banner" data-variant="danger" role="alert">%s</p></hx-partial>`, template.HTMLEscapeString(err.Error()))
}

func (s *Server) redirectPage(w http.ResponseWriter, r *http.Request, target string) {
	if r.Header.Get("HX-Request") != "" {
		w.Header().Set("HX-Redirect", target)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}
