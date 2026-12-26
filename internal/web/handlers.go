package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/bowmanjd/attache/internal/agent"
	"github.com/bowmanjd/attache/internal/auth"
	"github.com/bowmanjd/attache/internal/chat"
	"github.com/bowmanjd/attache/internal/events"
	"github.com/bowmanjd/attache/internal/store"
)

const defaultWebPageSize = 50

type Options struct {
	Auth     *auth.Service
	Chat     *chat.Service
	Hub      *events.Hub
	PageSize int
}

type Server struct {
	auth     *auth.Service
	chat     *chat.Service
	hub      *events.Hub
	pageSize int
	renderer *Renderer
	tmpl     *template.Template
	staticFS http.Handler
}

type messageView struct {
	ID                int64
	ConversationID    string
	SenderKind        string
	SenderDisplayName string
	CreatedAt         string
	BodyHTML          template.HTML
	Attachments       []store.Attachment
	ToolSummary       *agent.ToolSummary
}

type stepView struct {
	Kind      agent.StepKind
	Text      string
	ToolName  string
	InputJSON string
	Output    string
	IsError   bool
	Timestamp string
}

type historyLoaderData struct {
	ConversationID string
	HasMore        bool
	NextBefore     int64
}

type pageData struct {
	Member        string
	OIDCEnabled   bool
	Conversations []store.Conversation
	Active        *store.Conversation
	Messages      []messageView
	HistoryLoader historyLoaderData
	IsStreaming   bool
	SlashCommands []agent.SlashCommand
}

type settingsPageData struct {
	Member        string
	OIDCEnabled   bool
	Tokens        []store.APIToken
	CreatedName   string
	CreatedSecret string
	Error         string
}

func New(opts Options) (*Server, error) {
	funcs := template.FuncMap{
		"dict": func(pairs ...any) map[string]any {
			m := make(map[string]any, len(pairs)/2)
			for i := 0; i+1 < len(pairs); i += 2 {
				if k, ok := pairs[i].(string); ok {
					m[k] = pairs[i+1]
				}
			}
			return m
		},
		"activeID": func(c *store.Conversation) string {
			if c == nil {
				return ""
			}
			return c.ID
		},
	}
	tmpl, err := template.New("layout.html").Funcs(funcs).ParseFS(embeddedFS, "templates/*.html")
	if err != nil {
		return nil, fmt.Errorf("parse web templates: %w", err)
	}
	subStatic, err := fs.Sub(embeddedFS, "static")
	if err != nil {
		return nil, fmt.Errorf("sub static fs: %w", err)
	}
	pageSize := opts.PageSize
	if pageSize <= 0 {
		pageSize = defaultWebPageSize
	}
	return &Server{
		auth:     opts.Auth,
		chat:     opts.Chat,
		hub:      opts.Hub,
		pageSize: pageSize,
		renderer: NewRenderer(),
		tmpl:     tmpl,
		staticFS: http.StripPrefix("/static/", http.FileServer(http.FS(subStatic))),
	}, nil
}

func (s *Server) Register(mux *http.ServeMux) {
	mux.Handle("GET /static/", s.staticFS)
	mux.HandleFunc("GET /{$}", s.handleIndex)
	mux.HandleFunc("GET /c/{id}", s.handleConversationPage)
	mux.HandleFunc("GET /settings", s.handleSettingsPage)
	mux.HandleFunc("POST /ui/tokens", s.handleCreateToken)
	mux.HandleFunc("POST /ui/tokens/{id}/revoke", s.handleRevokeToken)
	mux.HandleFunc("GET /ui/conversations", s.handleSidebarSearch)
	mux.HandleFunc("POST /ui/conversations", s.handleCreateConversation)
	mux.HandleFunc("POST /ui/conversations/{id}/rename", s.handleRenameConversation)
	mux.HandleFunc("POST /ui/conversations/{id}/archive", s.handleArchiveConversation)
	mux.HandleFunc("POST /ui/conversations/{id}/delete", s.handleDeleteConversation)
	mux.HandleFunc("GET /ui/conversations/{id}/messages", s.handleOlderMessages)
	mux.HandleFunc("GET /ui/conversations/{id}/messages/{msg_id}/steps", s.handleMessageStepsHTML)
	mux.HandleFunc("POST /ui/conversations/{id}/messages", s.handlePostMessage)
	mux.HandleFunc("POST /ui/conversations/{id}/abort", s.handleAbort)
	mux.HandleFunc("GET /ui/events", s.handleUIEvents)
}

func (s *Server) requireMember(w http.ResponseWriter, r *http.Request) (string, bool) {
	p, ok := auth.PrincipalFromContext(r.Context())
	if !ok {
		http.Error(w, "authentication required", http.StatusUnauthorized)
		return "", false
	}
	if p.Kind != auth.PrincipalMember || p.MemberID == "" {
		http.Error(w, "Member authentication required", http.StatusForbidden)
		return "", false
	}
	return p.MemberID, true
}

func (s *Server) oidcEnabled() bool {
	return s.auth != nil && s.auth.OIDCEnabled()
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	convs, err := s.chat.ListConversations(r.Context(), member, store.ConversationListOptions{})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if len(convs) > 0 {
		http.Redirect(w, r, "/c/"+convs[0].ID, http.StatusSeeOther)
		return
	}
	s.renderPage(w, pageData{
		Member:        member,
		OIDCEnabled:   s.oidcEnabled(),
		Conversations: convs,
		SlashCommands: s.chat.SlashMenuCommands(r.Context(), member, ""),
	})
}

func (s *Server) handleConversationPage(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	convID := r.PathValue("id")
	active, err := s.chat.GetConversation(r.Context(), member, convID)
	if err != nil {
		if errors.Is(err, chat.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	convs, err := s.chat.ListConversations(r.Context(), member, store.ConversationListOptions{})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	page, err := s.chat.ListMessagesPage(r.Context(), member, convID, store.MessageListOptions{Limit: s.pageSize})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	loader := historyLoaderData{
		ConversationID: convID,
		HasMore:        page.HasMore,
	}
	if page.HasMore && len(page.Messages) > 0 {
		loader.NextBefore = page.Messages[0].ID
	}

	s.renderPage(w, pageData{
		Member:        member,
		OIDCEnabled:   s.oidcEnabled(),
		Conversations: convs,
		Active:        &active,
		Messages:      s.toMessageViews(page.Messages),
		HistoryLoader: loader,
		IsStreaming:   s.chat.IsStreaming(convID),
		SlashCommands: s.chat.SlashMenuCommands(r.Context(), member, convID),
	})
}

func (s *Server) handleSettingsPage(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	var tokens []store.APIToken
	if s.auth != nil {
		var err error
		tokens, err = s.auth.ListMemberTokens(r.Context(), member)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	s.renderTemplate(w, "settings.html", settingsPageData{
		Member:      member,
		OIDCEnabled: s.oidcEnabled(),
		Tokens:      tokens,
	})
}

func (s *Server) handleCreateToken(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	if s.auth == nil {
		http.Error(w, "token management unavailable", http.StatusServiceUnavailable)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form data", http.StatusBadRequest)
		return
	}
	name := strings.TrimSpace(r.FormValue("name"))

	data := settingsPageData{
		Member:      member,
		OIDCEnabled: s.oidcEnabled(),
	}
	if name == "" {
		data.Error = "Token name is required."
	} else {
		tok, secret, err := s.auth.CreateMemberToken(r.Context(), member, name)
		if err != nil {
			data.Error = err.Error()
		} else {
			data.CreatedName = tok.Name
			data.CreatedSecret = secret
		}
	}
	tokens, err := s.auth.ListMemberTokens(r.Context(), member)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	data.Tokens = tokens

	if r.Header.Get("HX-Request") != "" {
		s.renderTemplate(w, "token_section", data)
		return
	}
	s.renderTemplate(w, "settings.html", data)
}

func (s *Server) handleRevokeToken(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	if s.auth == nil {
		http.Error(w, "token management unavailable", http.StatusServiceUnavailable)
		return
	}
	tokenID := r.PathValue("id")
	data := settingsPageData{
		Member:      member,
		OIDCEnabled: s.oidcEnabled(),
	}
	if err := s.auth.RevokeMemberToken(r.Context(), tokenID, member); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			data.Error = "Token not found."
		} else {
			data.Error = err.Error()
		}
	}
	tokens, err := s.auth.ListMemberTokens(r.Context(), member)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	data.Tokens = tokens

	if r.Header.Get("HX-Request") != "" {
		s.renderTemplate(w, "token_section", data)
		return
	}
	http.Redirect(w, r, "/settings", http.StatusSeeOther)
}

func (s *Server) handleSidebarSearch(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	archived := strings.TrimSpace(r.URL.Query().Get("archived"))
	activeID := strings.TrimSpace(r.URL.Query().Get("active_id"))

	// Searching from the sidebar includes archived Conversations unless the caller
	// explicitly filtered archived=false or archived=true.
	if archived == "" {
		if q != "" {
			archived = "all"
		} else {
			archived = "false"
		}
	}

	convs, err := s.chat.ListConversations(r.Context(), member, store.ConversationListOptions{
		Query:    q,
		Archived: archived,
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(s.renderSidebarItemsHTML(convs, activeID)))
}

func (s *Server) handleRenameConversation(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	convID := r.PathValue("id")
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form data", http.StatusBadRequest)
		return
	}
	title := r.FormValue("title")
	conv, err := s.chat.UpdateConversation(r.Context(), member, convID, &title, nil)
	if err != nil {
		if errors.Is(err, chat.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		if errors.Is(err, chat.ErrInvalidInput) {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if r.Header.Get("HX-Request") == "" {
		http.Redirect(w, r, "/c/"+convID, http.StatusSeeOther)
		return
	}
	convs, _ := s.chat.ListConversations(r.Context(), member, store.ConversationListOptions{})
	var out strings.Builder
	out.WriteString(fmt.Sprintf(`<hx-partial hx-target="#conversation-title" hx-swap="innerHTML">%s</hx-partial>`, template.HTMLEscapeString(conv.Title)))
	out.WriteString(`<hx-partial hx-target="#sidebar-list" hx-swap="innerHTML">`)
	out.WriteString(s.renderSidebarItemsHTML(convs, convID))
	out.WriteString(`</hx-partial>`)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(out.String()))
}

func (s *Server) handleArchiveConversation(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	convID := r.PathValue("id")
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form data", http.StatusBadRequest)
		return
	}
	archived := strings.EqualFold(strings.TrimSpace(r.FormValue("archived")), "true")
	conv, err := s.chat.UpdateConversation(r.Context(), member, convID, nil, &archived)
	if err != nil {
		if errors.Is(err, chat.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		if errors.Is(err, chat.ErrForbidden) {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if r.Header.Get("HX-Request") == "" {
		http.Redirect(w, r, "/c/"+convID, http.StatusSeeOther)
		return
	}
	convs, _ := s.chat.ListConversations(r.Context(), member, store.ConversationListOptions{})
	var out strings.Builder
	out.WriteString(`<hx-partial hx-target="#sidebar-list" hx-swap="innerHTML">`)
	out.WriteString(s.renderSidebarItemsHTML(convs, convID))
	out.WriteString(`</hx-partial>`)
	out.WriteString(s.renderArchiveControlPartial(conv))
	out.WriteString(s.renderArchivedBannerPartial(conv))
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(out.String()))
}

func (s *Server) handleDeleteConversation(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	convID := r.PathValue("id")
	if err := s.chat.DeleteConversation(r.Context(), member, convID); err != nil {
		if errors.Is(err, chat.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		if errors.Is(err, chat.ErrForbidden) {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if r.Header.Get("HX-Request") != "" {
		w.Header().Set("HX-Redirect", "/")
		w.WriteHeader(http.StatusNoContent)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) handleOlderMessages(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	convID := r.PathValue("id")
	before, err := strconv.ParseInt(strings.TrimSpace(r.URL.Query().Get("before")), 10, 64)
	if err != nil || before <= 0 {
		http.Error(w, "before must be a positive integer", http.StatusBadRequest)
		return
	}
	limit := s.pageSize
	if rawLimit := strings.TrimSpace(r.URL.Query().Get("limit")); rawLimit != "" {
		if parsed, err := strconv.Atoi(rawLimit); err == nil && parsed > 0 {
			limit = parsed
		}
	}

	page, err := s.chat.ListMessagesPage(r.Context(), member, convID, store.MessageListOptions{
		BeforeID: before,
		Limit:    limit,
	})
	if err != nil {
		if errors.Is(err, chat.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	var out strings.Builder
	if page.HasMore && len(page.Messages) > 0 {
		out.WriteString(s.renderHistoryLoaderHTML(historyLoaderData{
			ConversationID: convID,
			HasMore:        true,
			NextBefore:     page.Messages[0].ID,
		}))
	}
	for _, m := range page.Messages {
		out.WriteString(s.renderMessageHTML(m))
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(out.String()))
}

func (s *Server) handleMessageStepsHTML(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	convID := r.PathValue("id")
	msgID, err := strconv.ParseInt(r.PathValue("msg_id"), 10, 64)
	if err != nil || msgID <= 0 {
		http.Error(w, "invalid message id", http.StatusBadRequest)
		return
	}
	steps, err := s.chat.MessageSteps(r.Context(), member, convID, msgID)
	if err != nil {
		if errors.Is(err, chat.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	views := make([]stepView, 0, len(steps))
	for _, st := range steps {
		var inputJSON string
		if st.Input != nil {
			if b, err := json.MarshalIndent(st.Input, "", "  "); err == nil {
				inputJSON = string(b)
			}
		}
		views = append(views, stepView{
			Kind:      st.Kind,
			Text:      st.Text,
			ToolName:  st.ToolName,
			InputJSON: inputJSON,
			Output:    st.Output,
			IsError:   st.IsError,
			Timestamp: st.Timestamp,
		})
	}

	var buf bytes.Buffer
	if err := s.tmpl.ExecuteTemplate(&buf, "message_steps", views); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = buf.WriteTo(w)
}

func (s *Server) handleCreateConversation(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	conv, err := s.chat.CreateConversation(r.Context(), member, "", "web")
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	target := "/c/" + conv.ID
	if r.Header.Get("HX-Request") != "" {
		w.Header().Set("HX-Redirect", target)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

func (s *Server) handlePostMessage(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	convID := r.PathValue("id")
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form data", http.StatusBadRequest)
		return
	}
	body := r.FormValue("body")
	var attachmentIDs []string
	for _, raw := range r.Form["attachment_ids"] {
		for _, part := range strings.Split(raw, ",") {
			if id := strings.TrimSpace(part); id != "" {
				attachmentIDs = append(attachmentIDs, id)
			}
		}
	}

	res, err := s.chat.SendMessage(r.Context(), member, convID, chat.SendMessageRequest{
		Body:          body,
		AttachmentIDs: attachmentIDs,
		Origin:        "web",
	})
	if err != nil {
		switch {
		case errors.Is(err, chat.ErrNotFound):
			http.NotFound(w, r)
			return
		case errors.Is(err, chat.ErrForbidden):
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		case errors.Is(err, chat.ErrUnknownCommand), errors.Is(err, chat.ErrInvalidInput):
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprintf(w, `<hx-partial hx-target="#composer-error" hx-swap="outerHTML"><p id="composer-error" class="banner" data-variant="danger" role="alert">%s</p></hx-partial>`, template.HTMLEscapeString(err.Error()))
			return
		default:
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}

	if res.Action == "new_conversation" && res.Conversation != nil {
		target := "/c/" + res.Conversation.ID
		if r.Header.Get("HX-Request") != "" {
			w.Header().Set("HX-Redirect", target)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		http.Redirect(w, r, target, http.StatusSeeOther)
		return
	}

	if r.Header.Get("HX-Request") == "" {
		http.Redirect(w, r, "/c/"+convID, http.StatusSeeOther)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	// Clear any previous composer error and reveal the Stop button when a turn starts.
	var out strings.Builder
	out.WriteString(`<hx-partial hx-target="#composer-error" hx-swap="outerHTML"><p id="composer-error" class="banner" data-variant="danger" hidden></p></hx-partial>`)
	if res.Action == "sent" {
		out.WriteString(s.renderStopButtonPartial(convID, true))
	}
	_, _ = w.Write([]byte(out.String()))
}

func (s *Server) handleAbort(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	convID := r.PathValue("id")
	if err := s.chat.Abort(r.Context(), member, convID); err != nil {
		if errors.Is(err, chat.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		if errors.Is(err, chat.ErrForbidden) {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if r.Header.Get("HX-Request") == "" {
		http.Redirect(w, r, "/c/"+convID, http.StatusSeeOther)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(s.renderStopButtonPartial(convID, false)))
}

func (s *Server) handleUIEvents(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	activeConvID := strings.TrimSpace(r.URL.Query().Get("conversation_id"))
	if activeConvID != "" {
		if _, err := s.chat.GetConversation(r.Context(), member, activeConvID); err != nil {
			http.NotFound(w, r)
			return
		}
	}

	sub := s.hub.Subscribe(r.Context(), member, events.SubscribeOptions{
		LastEventID: r.Header.Get("Last-Event-ID"),
	})
	defer sub.Close()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")

	rc := http.NewResponseController(w)
	// Named connected event gives presence-push.js the stream_id without triggering a DOM swap.
	_, _ = fmt.Fprintf(w, "event: connected\ndata: {\"stream_id\":%q}\n\n", sub.StreamID)
	_ = rc.Flush()

	var (
		streamBuf       strings.Builder
		flushedBlocks   int
		lastTrailing    string
		trailingDirty   bool
		lastDeltaEvtID  string
		slashMenuSynced bool
		flushTicker     = time.NewTicker(100 * time.Millisecond)
		keepaliveTicker = time.NewTicker(25 * time.Second)
	)
	defer flushTicker.Stop()
	defer keepaliveTicker.Stop()

	flushStreaming := func(id string, includeTrailing bool) {
		if activeConvID == "" || streamBuf.Len() == 0 {
			return
		}
		finished, trailing := SplitMarkdownBlocks(streamBuf.String())
		var partials strings.Builder

		for i := flushedBlocks; i < len(finished); i++ {
			html, err := s.renderer.RenderMarkdown(finished[i])
			if err != nil {
				continue
			}
			partials.WriteString(`<hx-partial hx-target="#stream-finished" hx-swap="beforeend">`)
			partials.WriteString(string(html))
			partials.WriteString(`</hx-partial>`)
			flushedBlocks++
		}

		if includeTrailing && trailingDirty && trailing != lastTrailing {
			html, err := s.renderer.RenderMarkdown(trailing)
			if err == nil {
				partials.WriteString(`<hx-partial hx-target="#stream-trailing" hx-swap="innerHTML">`)
				partials.WriteString(string(html))
				partials.WriteString(`</hx-partial>`)
				lastTrailing = trailing
				trailingDirty = false
			}
		}

		if partials.Len() > 0 {
			writeSSEHTML(w, rc, id, partials.String())
		}
	}

	resetStream := func() {
		streamBuf.Reset()
		flushedBlocks = 0
		lastTrailing = ""
		trailingDirty = false
	}

	for {
		select {
		case <-r.Context().Done():
			return

		case <-keepaliveTicker.C:
			_, _ = fmt.Fprint(w, ": keepalive\n\n")
			_ = rc.Flush()

		case <-flushTicker.C:
			if trailingDirty {
				flushStreaming(lastDeltaEvtID, true)
			}

		case evt, ok := <-sub.Events:
			if !ok {
				return
			}
			switch evt.Type {
			case events.TypeResync:
				resetStream()
				html := s.renderResyncPartials(r.Context(), member, activeConvID)
				if html != "" {
					writeSSEHTML(w, rc, evt.ID, html)
				}

			case events.TypeAnswerDelta:
				if evt.ConversationID != activeConvID {
					continue
				}
				if m, ok := evt.Data.(map[string]any); ok {
					if d, ok := m["delta"].(string); ok && d != "" {
						streamBuf.WriteString(d)
						trailingDirty = true
						lastDeltaEvtID = evt.ID
						// Flush newly completed blocks immediately; trailing updates stay throttled at ~10 Hz.
						flushStreaming(evt.ID, false)
					}
				}

			case events.TypeAnswerStatus:
				if evt.ConversationID != activeConvID {
					continue
				}
				if m, ok := evt.Data.(map[string]any); ok {
					if st, ok := m["status"].(string); ok {
						partial := fmt.Sprintf(
							`<hx-partial hx-target="#stream-status" hx-swap="innerHTML">%s</hx-partial>`,
							template.HTMLEscapeString(st),
						)
						writeSSEHTML(w, rc, evt.ID, partial)
					}
				}

			case events.TypeMessageCreated:
				if evt.ConversationID != activeConvID {
					continue
				}
				if msg, ok := evt.Data.(store.Message); ok {
					var out strings.Builder
					out.WriteString(`<hx-partial hx-target="#message-list" hx-swap="beforeend">`)
					out.WriteString(s.renderMessageHTML(msg))
					out.WriteString(`</hx-partial>`)
					if msg.SenderKind == "member" {
						out.WriteString(s.renderStopButtonPartial(activeConvID, true))
					}
					writeSSEHTML(w, rc, evt.ID, out.String())
				}

			case events.TypeMessageCompleted:
				if evt.ConversationID != activeConvID {
					continue
				}
				resetStream()
				if msg, ok := evt.Data.(store.Message); ok {
					var out strings.Builder
					out.WriteString(`<hx-partial hx-target="#stream-finished" hx-swap="innerHTML"></hx-partial>`)
					out.WriteString(`<hx-partial hx-target="#stream-trailing" hx-swap="innerHTML"></hx-partial>`)
					out.WriteString(`<hx-partial hx-target="#stream-status" hx-swap="innerHTML"></hx-partial>`)
					out.WriteString(s.renderStopButtonPartial(activeConvID, false))
					out.WriteString(`<hx-partial hx-target="#message-list" hx-swap="beforeend">`)
					out.WriteString(s.renderMessageHTML(msg))
					out.WriteString(`</hx-partial>`)
					if !slashMenuSynced {
						slashMenuSynced = true
						cmds := s.chat.SlashMenuCommands(r.Context(), member, activeConvID)
						out.WriteString(`<hx-partial hx-target="#slash-menu" hx-swap="innerHTML">`)
						out.WriteString(s.renderSlashMenuItemsHTML(cmds))
						out.WriteString(`</hx-partial>`)
					}
					writeSSEHTML(w, rc, evt.ID, out.String())
				}

			case events.TypeTurnAborted:
				if evt.ConversationID != activeConvID {
					continue
				}
				resetStream()
				var out strings.Builder
				out.WriteString(`<hx-partial hx-target="#stream-finished" hx-swap="innerHTML"></hx-partial>`)
				out.WriteString(`<hx-partial hx-target="#stream-trailing" hx-swap="innerHTML"></hx-partial>`)
				out.WriteString(`<hx-partial hx-target="#stream-status" hx-swap="innerHTML"></hx-partial>`)
				out.WriteString(s.renderStopButtonPartial(activeConvID, false))
				if m, ok := evt.Data.(map[string]any); ok {
					if persisted, ok := m["message"].(*store.Message); ok && persisted != nil {
						out.WriteString(`<hx-partial hx-target="#message-list" hx-swap="beforeend">`)
						out.WriteString(s.renderMessageHTML(*persisted))
						out.WriteString(`</hx-partial>`)
					}
				}
				writeSSEHTML(w, rc, evt.ID, out.String())

			case events.TypeTurnError:
				if evt.ConversationID != activeConvID {
					continue
				}
				resetStream()
				var out strings.Builder
				out.WriteString(`<hx-partial hx-target="#stream-finished" hx-swap="innerHTML"></hx-partial>`)
				out.WriteString(`<hx-partial hx-target="#stream-trailing" hx-swap="innerHTML"></hx-partial>`)
				out.WriteString(`<hx-partial hx-target="#stream-status" hx-swap="innerHTML"></hx-partial>`)
				out.WriteString(s.renderStopButtonPartial(activeConvID, false))
				if m, ok := evt.Data.(map[string]any); ok {
					if sysMsg, ok := m["system_message"].(store.Message); ok {
						out.WriteString(`<hx-partial hx-target="#message-list" hx-swap="beforeend">`)
						out.WriteString(s.renderMessageHTML(sysMsg))
						out.WriteString(`</hx-partial>`)
					}
				}
				writeSSEHTML(w, rc, evt.ID, out.String())

			case events.TypeConversationUpdated:
				convs, err := s.chat.ListConversations(r.Context(), member, store.ConversationListOptions{})
				if err != nil {
					continue
				}
				var out strings.Builder
				out.WriteString(`<hx-partial hx-target="#sidebar-list" hx-swap="innerHTML">`)
				out.WriteString(s.renderSidebarItemsHTML(convs, activeConvID))
				out.WriteString(`</hx-partial>`)
				if evt.ConversationID == activeConvID {
					if conv, ok := evt.Data.(store.Conversation); ok {
						out.WriteString(fmt.Sprintf(`<hx-partial hx-target="#conversation-title" hx-swap="innerHTML">%s</hx-partial>`, template.HTMLEscapeString(conv.Title)))
						out.WriteString(s.renderArchiveControlPartial(conv))
						out.WriteString(s.renderArchivedBannerPartial(conv))
					}
				}
				writeSSEHTML(w, rc, evt.ID, out.String())
			}
		}
	}
}

func (s *Server) renderResyncPartials(ctx context.Context, member, activeConvID string) string {
	var out strings.Builder
	if convs, err := s.chat.ListConversations(ctx, member, store.ConversationListOptions{}); err == nil {
		out.WriteString(`<hx-partial hx-target="#sidebar-list" hx-swap="innerHTML">`)
		out.WriteString(s.renderSidebarItemsHTML(convs, activeConvID))
		out.WriteString(`</hx-partial>`)
	}
	if activeConvID != "" {
		if page, err := s.chat.ListMessagesPage(ctx, member, activeConvID, store.MessageListOptions{Limit: s.pageSize}); err == nil {
			out.WriteString(`<hx-partial hx-target="#stream-finished" hx-swap="innerHTML"></hx-partial>`)
			out.WriteString(`<hx-partial hx-target="#stream-trailing" hx-swap="innerHTML"></hx-partial>`)
			out.WriteString(`<hx-partial hx-target="#stream-status" hx-swap="innerHTML"></hx-partial>`)
			out.WriteString(`<hx-partial hx-target="#message-list" hx-swap="innerHTML">`)
			if page.HasMore && len(page.Messages) > 0 {
				out.WriteString(s.renderHistoryLoaderHTML(historyLoaderData{
					ConversationID: activeConvID,
					HasMore:        true,
					NextBefore:     page.Messages[0].ID,
				}))
			}
			for _, m := range page.Messages {
				out.WriteString(s.renderMessageHTML(m))
			}
			out.WriteString(`</hx-partial>`)
		}
	}
	return out.String()
}

func (s *Server) renderPage(w http.ResponseWriter, data pageData) {
	s.renderTemplate(w, "layout.html", data)
}

func (s *Server) renderTemplate(w http.ResponseWriter, name string, data any) {
	var buf bytes.Buffer
	if err := s.tmpl.ExecuteTemplate(&buf, name, data); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = buf.WriteTo(w)
}

func (s *Server) toMessageViews(msgs []store.Message) []messageView {
	views := make([]messageView, 0, len(msgs))
	for _, m := range msgs {
		views = append(views, s.toMessageView(m))
	}
	return views
}

func (s *Server) toMessageView(m store.Message) messageView {
	html, _ := s.renderer.RenderMarkdown(m.BodyMarkdown)
	var summary *agent.ToolSummary
	if m.ToolSummaryJSON != nil && *m.ToolSummaryJSON != "" {
		var ts agent.ToolSummary
		if err := json.Unmarshal([]byte(*m.ToolSummaryJSON), &ts); err == nil && (ts.Count > 0 || ts.HasThinking) {
			summary = &ts
		}
	}
	return messageView{
		ID:                m.ID,
		ConversationID:    m.ConversationID,
		SenderKind:        m.SenderKind,
		SenderDisplayName: m.SenderDisplayName,
		CreatedAt:         m.CreatedAt,
		BodyHTML:          html,
		Attachments:       m.Attachments,
		ToolSummary:       summary,
	}
}

func (s *Server) renderMessageHTML(m store.Message) string {
	var buf bytes.Buffer
	_ = s.tmpl.ExecuteTemplate(&buf, "message", s.toMessageView(m))
	return buf.String()
}

func (s *Server) renderHistoryLoaderHTML(data historyLoaderData) string {
	var buf bytes.Buffer
	_ = s.tmpl.ExecuteTemplate(&buf, "history_loader", data)
	return buf.String()
}

func (s *Server) renderArchiveControlPartial(conv store.Conversation) string {
	var buf bytes.Buffer
	_ = s.tmpl.ExecuteTemplate(&buf, "archive_control", conv)
	return `<hx-partial hx-target="#archive-control" hx-swap="outerHTML">` + buf.String() + `</hx-partial>`
}

func (s *Server) renderArchivedBannerPartial(conv store.Conversation) string {
	var buf bytes.Buffer
	_ = s.tmpl.ExecuteTemplate(&buf, "archived_banner", conv)
	return `<hx-partial hx-target="#archived-banner" hx-swap="outerHTML">` + buf.String() + `</hx-partial>`
}

func (s *Server) renderSidebarItemsHTML(convs []store.Conversation, activeID string) string {
	var buf bytes.Buffer
	_ = s.tmpl.ExecuteTemplate(&buf, "sidebar_items", struct {
		Conversations []store.Conversation
		ActiveID      string
	}{
		Conversations: convs,
		ActiveID:      activeID,
	})
	return buf.String()
}

func (s *Server) renderSlashMenuItemsHTML(cmds []agent.SlashCommand) string {
	var buf bytes.Buffer
	_ = s.tmpl.ExecuteTemplate(&buf, "slash_menu_items", cmds)
	return buf.String()
}

func (s *Server) renderStopButtonPartial(convID string, visible bool) string {
	hiddenAttr := ""
	if !visible {
		hiddenAttr = " hidden"
	}
	return fmt.Sprintf(
		`<hx-partial hx-target="#stop-button" hx-swap="outerHTML"><button id="stop-button" type="button" data-variant="danger" hx-post="/ui/conversations/%s/abort" hx-swap="none"%s>Stop</button></hx-partial>`,
		template.HTMLEscapeString(convID),
		hiddenAttr,
	)
}

func writeSSEHTML(w http.ResponseWriter, rc *http.ResponseController, id, html string) {
	if id != "" {
		_, _ = fmt.Fprintf(w, "id: %s\n", id)
	}
	for _, line := range strings.Split(html, "\n") {
		_, _ = fmt.Fprintf(w, "data: %s\n", line)
	}
	_, _ = fmt.Fprint(w, "\n")
	_ = rc.Flush()
}
