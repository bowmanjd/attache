package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bowmanjd/attache/internal/agent"
	"github.com/bowmanjd/attache/internal/auth"
	"github.com/bowmanjd/attache/internal/browser"
	"github.com/bowmanjd/attache/internal/chat"
	"github.com/bowmanjd/attache/internal/events"
	"github.com/bowmanjd/attache/internal/models"
	"github.com/bowmanjd/attache/internal/push"
	"github.com/bowmanjd/attache/internal/store"
)

const defaultWebPageSize = 50

type Options struct {
	Auth     *auth.Service
	Chat     *chat.Service
	Hub      *events.Hub
	Push     *push.Service
	Browser  *browser.Service
	PageSize int
}

type Server struct {
	auth     *auth.Service
	chat     *chat.Service
	hub      *events.Hub
	push     *push.Service
	browser  *browser.Service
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
	EventKind         string
	BrowserProfile    string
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

type thinkingOption struct {
	Value string
	Label string
}

type modelControlsView struct {
	ConversationID  string
	ActiveModel     string
	ActiveLabel     string
	UnlistedShared  string
	SharedModels    []models.CatalogModel
	ConvModels      []models.CatalogModel
	ExtModels       []models.CatalogModel
	ExtGroupLabel   string
	ShowModelPicker bool
	ThinkingLevel   string
	ThinkingOptions []thinkingOption
	ShowThinking    bool
}

type modelBannerView struct {
	Visible bool
	Variant string
	Text    string
}

type busyDialogView struct {
	ConversationID     string
	Model              string
	DisplayName        string
	Thinking           string
	RetryBody          string
	RetryAttachmentIDs []string
}

type visionDialogView struct {
	ConversationID string
	ActiveName     string
	Body           string
	AttachmentIDs  []string
	VisionModels   []models.CatalogModel
}

type participantView struct {
	Name        string
	DisplayName string
	IsOwner     bool
	IsSelf      bool
}

type participantsPanelData struct {
	ConversationID   string
	Owner            string
	IsHousehold      bool
	CanManage        bool
	CanLeave         bool
	Members          []participantView
	AvailableMembers []participantView
	Error            string
}

type presenceBarData struct {
	ConversationID string
	Others         []string
	OthersText     string
}

type mentionTarget struct {
	Handle      string
	DisplayName string
}

type browserProfileTab struct {
	Name  string
	Label string
}

type browserPanelData struct {
	Enabled        bool
	Profile        string
	ProfileLabel   string
	ConversationID string
	Mode           string
	Driving        bool
	IsSelfDriving  bool
	DriverLabel    string
	StatusLabel    string
	Collapsible    bool
	AutoConnect    bool
	VNCPassword    string
}

type browserPageData struct {
	Member      string
	OIDCEnabled bool
	Profiles    []browserProfileTab
	Panel       browserPanelData
}

type pageData struct {
	Member            string
	OIDCEnabled       bool
	BrowserEnabled    bool
	BrowserPanel      browserPanelData
	Conversations     []store.Conversation
	Active            *store.Conversation
	CanArchive        bool
	CanDelete         bool
	Messages          []messageView
	HistoryLoader     historyLoaderData
	IsStreaming       bool
	SlashCommands     []agent.SlashCommand
	MentionTargets    []mentionTarget
	SentHistory       []string
	ParticipantsPanel participantsPanelData
	PresenceBar       presenceBarData
	ModelControls     modelControlsView
	ModelBanner       modelBannerView
}

type settingsPageData struct {
	Member            string
	OIDCEnabled       bool
	BrowserEnabled    bool
	Tokens            []store.APIToken
	CreatedName       string
	CreatedSecret     string
	Error             string
	PushEnabled       bool
	PushSubscriptions []store.PushSubscription
	PushError         string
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
	pushSvc := opts.Push
	if pushSvc == nil && opts.Chat != nil {
		pushSvc = opts.Chat.PushService()
	}
	return &Server{
		auth:     opts.Auth,
		chat:     opts.Chat,
		hub:      opts.Hub,
		push:     pushSvc,
		browser:  opts.Browser,
		pageSize: pageSize,
		renderer: NewRenderer(),
		tmpl:     tmpl,
		staticFS: http.StripPrefix("/static/", http.FileServer(http.FS(subStatic))),
	}, nil
}

func (s *Server) Register(mux *http.ServeMux) {
	mux.Handle("GET /static/", s.staticFS)
	mux.HandleFunc("GET /sw.js", s.handleServiceWorker)
	mux.HandleFunc("GET /{$}", s.handleIndex)
	mux.HandleFunc("GET /c/{id}", s.handleConversationPage)
	mux.HandleFunc("GET /browser", s.handleBrowserPage)
	mux.HandleFunc("GET /settings", s.handleSettingsPage)
	mux.HandleFunc("POST /ui/tokens", s.handleCreateToken)
	mux.HandleFunc("POST /ui/tokens/{id}/revoke", s.handleRevokeToken)
	mux.HandleFunc("GET /ui/push/subscriptions", s.handlePushSectionHTML)
	mux.HandleFunc("POST /ui/push/subscriptions/{id}/delete", s.handleDeletePushSubscriptionUI)
	mux.HandleFunc("GET /ui/conversations", s.handleSidebarSearch)
	mux.HandleFunc("POST /ui/conversations", s.handleCreateConversation)
	mux.HandleFunc("POST /ui/conversations/{id}/rename", s.handleRenameConversation)
	mux.HandleFunc("POST /ui/conversations/{id}/archive", s.handleArchiveConversation)
	mux.HandleFunc("POST /ui/conversations/{id}/delete", s.handleDeleteConversation)
	mux.HandleFunc("POST /ui/conversations/{id}/mute", s.handleMuteConversationUI)
	mux.HandleFunc("POST /ui/conversations/{id}/participants", s.handleAddParticipantUI)
	mux.HandleFunc("POST /ui/conversations/{id}/participants/{member}/remove", s.handleRemoveParticipantUI)
	mux.HandleFunc("POST /ui/conversations/{id}/leave", s.handleLeaveConversationUI)
	mux.HandleFunc("POST /ui/conversations/{id}/group-reply-mode", s.handleGroupReplyModeUI)
	mux.HandleFunc("POST /ui/presence", s.handleUIPresence)
	mux.HandleFunc("GET /ui/conversations/{id}/messages", s.handleOlderMessages)
	mux.HandleFunc("GET /ui/conversations/{id}/messages/{msg_id}/steps", s.handleMessageStepsHTML)
	mux.HandleFunc("POST /ui/conversations/{id}/messages", s.handlePostMessage)
	mux.HandleFunc("POST /ui/conversations/{id}/model", s.handleSetConversationModel)
	mux.HandleFunc("POST /ui/conversations/{id}/abort", s.handleAbort)
	mux.HandleFunc("POST /ui/browser/{profile}/drive", s.handleBrowserDriveUI)
	mux.HandleFunc("POST /ui/browser/{profile}/hand-back", s.handleBrowserHandBackUI)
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

func (s *Server) browserEnabled() bool {
	return s.browser != nil && s.browser.Enabled()
}

func (s *Server) profileLabel(profile string) string {
	key := strings.ToLower(strings.TrimSpace(profile))
	if key == "household" {
		return "Household"
	}
	if s.chat != nil {
		if dn := s.chat.MemberDisplayName(key); dn != "" {
			return dn
		}
	}
	return key
}

func (s *Server) buildBrowserPanel(profile, convID, viewer string, collapsible, autoConnect bool) browserPanelData {
	if !s.browserEnabled() {
		return browserPanelData{}
	}
	key := strings.ToLower(strings.TrimSpace(profile))
	if key == "" || !s.browser.HasProfile(key) {
		return browserPanelData{}
	}
	st, err := s.browser.Status(key)
	if err != nil {
		return browserPanelData{}
	}
	panel := s.browserPanelFromStatus(st, convID, viewer, collapsible, autoConnect)
	if profCfg, ok := s.browser.ProfileConfig(key); ok {
		panel.VNCPassword = profCfg.VNCPassword
	}
	return panel
}

func (s *Server) browserPanelFromStatus(st browser.ProfileStatus, convID, viewer string, collapsible, autoConnect bool) browserPanelData {
	driverLabel := strings.TrimSpace(st.DriverDisplayName)
	if driverLabel == "" {
		driverLabel = st.Driver
	}
	isSelf := st.Driving && strings.EqualFold(st.Driver, viewer)
	statusLabel := "Idle"
	switch {
	case st.Driving:
		if isSelf {
			statusLabel = "Driving (you)"
		} else {
			statusLabel = fmt.Sprintf("Driving (%s)", driverLabel)
		}
	case st.NeedsHelp:
		statusLabel = "Needs help"
	case st.Watchers > 0:
		statusLabel = "Watching"
	}
	return browserPanelData{
		Enabled:        true,
		Profile:        st.Profile,
		ProfileLabel:   s.profileLabel(st.Profile),
		ConversationID: convID,
		Mode:           st.Mode,
		Driving:        st.Driving,
		IsSelfDriving:  isSelf,
		DriverLabel:    driverLabel,
		StatusLabel:    statusLabel,
		Collapsible:    collapsible,
		AutoConnect:    autoConnect,
	}
}

func (s *Server) handleBrowserPage(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	if !s.browserEnabled() {
		http.NotFound(w, r)
		return
	}

	// Default visible tabs on /browser: signed-in Member's own Browser Profile and household.
	var tabs []browserProfileTab
	ownKey := strings.ToLower(strings.TrimSpace(member))
	if s.browser.HasProfile(ownKey) {
		tabs = append(tabs, browserProfileTab{Name: ownKey, Label: s.profileLabel(ownKey)})
	}
	if s.browser.HasProfile("household") {
		tabs = append(tabs, browserProfileTab{Name: "household", Label: "Household"})
	}

	selected := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("profile")))
	if selected == "" {
		if len(tabs) > 0 {
			selected = tabs[0].Name
		} else {
			http.NotFound(w, r)
			return
		}
	} else {
		if !s.browser.HasProfile(selected) {
			http.NotFound(w, r)
			return
		}
		allowed, err := s.chat.CanAccessBrowserProfile(r.Context(), member, selected, "")
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if !allowed {
			http.Error(w, "you do not have access to this Browser Profile", http.StatusForbidden)
			return
		}
		// Include the explicitly requested profile in the tab bar if authorized via shared Conversation.
		found := false
		for _, t := range tabs {
			if t.Name == selected {
				found = true
				break
			}
		}
		if !found {
			tabs = append(tabs, browserProfileTab{Name: selected, Label: s.profileLabel(selected)})
		}
	}

	s.renderTemplate(w, "browser.html", browserPageData{
		Member:      member,
		OIDCEnabled: s.oidcEnabled(),
		Profiles:    tabs,
		Panel:       s.buildBrowserPanel(selected, "", member, false, true),
	})
}

func (s *Server) writeBrowserUIError(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	if strings.Contains(strings.ToLower(r.Header.Get("Accept")), "application/json") ||
		strings.Contains(strings.ToLower(r.Header.Get("Content-Type")), "application/json") {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error": map[string]any{
				"code":    code,
				"message": message,
			},
		})
		return
	}
	http.Error(w, message, status)
}

func (s *Server) authorizeBrowserProfileUI(w http.ResponseWriter, r *http.Request, member, profile, conversationID string) bool {
	if !s.browserEnabled() {
		s.writeBrowserUIError(w, r, http.StatusNotFound, "browser_not_configured", "Browser Profiles are not configured.")
		return false
	}
	if !s.browser.HasProfile(profile) {
		s.writeBrowserUIError(w, r, http.StatusNotFound, "not_found", "browser profile not found")
		return false
	}
	allowed, err := s.chat.CanAccessBrowserProfile(r.Context(), member, profile, conversationID)
	if err != nil {
		switch {
		case errors.Is(err, chat.ErrNotFound):
			s.writeBrowserUIError(w, r, http.StatusNotFound, "not_found", err.Error())
		case errors.Is(err, chat.ErrForbidden):
			s.writeBrowserUIError(w, r, http.StatusForbidden, "forbidden", err.Error())
		case errors.Is(err, chat.ErrInvalidInput):
			s.writeBrowserUIError(w, r, http.StatusBadRequest, "invalid_input", err.Error())
		default:
			s.writeBrowserUIError(w, r, http.StatusInternalServerError, "internal_error", err.Error())
		}
		return false
	}
	if !allowed {
		s.writeBrowserUIError(w, r, http.StatusForbidden, "forbidden", "you do not have access to this Browser Profile")
		return false
	}
	return true
}

func (s *Server) writeBrowserServiceUIError(w http.ResponseWriter, r *http.Request, err error) {
	var alreadyErr browser.AlreadyDrivingError
	var camoErr *browser.CamofoxHTTPError
	switch {
	case errors.As(err, &alreadyErr):
		s.writeBrowserUIError(w, r, http.StatusConflict, "browser_already_driven", alreadyErr.Error())
	case errors.Is(err, browser.ErrProfileNotFound):
		s.writeBrowserUIError(w, r, http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, browser.ErrForbidden), errors.Is(err, chat.ErrForbidden):
		s.writeBrowserUIError(w, r, http.StatusForbidden, "forbidden", err.Error())
	case errors.Is(err, browser.ErrInvalidInput), errors.Is(err, chat.ErrInvalidInput):
		s.writeBrowserUIError(w, r, http.StatusBadRequest, "invalid_input", err.Error())
	case errors.Is(err, chat.ErrNotFound):
		s.writeBrowserUIError(w, r, http.StatusNotFound, "not_found", err.Error())
	case errors.As(err, &camoErr):
		status := http.StatusBadGateway
		if camoErr.StatusCode == http.StatusNotFound || camoErr.StatusCode == http.StatusBadRequest {
			status = camoErr.StatusCode
		}
		s.writeBrowserUIError(w, r, status, "browser_upstream_error", camoErr.Error())
	default:
		s.writeBrowserUIError(w, r, http.StatusBadGateway, "browser_error", err.Error())
	}
}

func (s *Server) handleBrowserDriveUI(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	profile := strings.TrimSpace(r.PathValue("profile"))
	var convID string
	ct := strings.ToLower(r.Header.Get("Content-Type"))
	if strings.Contains(ct, "application/json") {
		var req struct {
			ConversationID string `json:"conversation_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			s.writeBrowserUIError(w, r, http.StatusBadRequest, "invalid_json", "request body must be valid JSON")
			return
		}
		convID = strings.TrimSpace(req.ConversationID)
	} else {
		if err := r.ParseForm(); err != nil {
			s.writeBrowserUIError(w, r, http.StatusBadRequest, "invalid_form", "invalid form data")
			return
		}
		convID = strings.TrimSpace(r.FormValue("conversation_id"))
	}
	if !s.authorizeBrowserProfileUI(w, r, member, profile, convID) {
		return
	}
	st, err := s.browser.StartDriving(r.Context(), profile, member, convID)
	if err != nil {
		s.writeBrowserServiceUIError(w, r, err)
		return
	}
	collapsible := convID != ""
	s.renderTemplate(w, "browser_status_controls", s.browserPanelFromStatus(st, convID, member, collapsible, !collapsible))
}

func (s *Server) handleBrowserHandBackUI(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	profile := strings.TrimSpace(r.PathValue("profile"))
	var convID, note string
	ct := strings.ToLower(r.Header.Get("Content-Type"))
	if strings.Contains(ct, "application/json") {
		var req struct {
			ConversationID string `json:"conversation_id"`
			Note           string `json:"note"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			s.writeBrowserUIError(w, r, http.StatusBadRequest, "invalid_json", "request body must be valid JSON")
			return
		}
		convID = strings.TrimSpace(req.ConversationID)
		note = req.Note
	} else {
		if err := r.ParseForm(); err != nil {
			s.writeBrowserUIError(w, r, http.StatusBadRequest, "invalid_form", "invalid form data")
			return
		}
		convID = strings.TrimSpace(r.FormValue("conversation_id"))
		note = r.FormValue("note")
	}
	if !s.authorizeBrowserProfileUI(w, r, member, profile, convID) {
		return
	}
	st, err := s.browser.HandBack(r.Context(), profile, member, convID, note)
	if err != nil {
		s.writeBrowserServiceUIError(w, r, err)
		return
	}
	collapsible := convID != ""
	s.renderTemplate(w, "browser_status_controls", s.browserPanelFromStatus(st, convID, member, collapsible, !collapsible))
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
	modelState, _ := s.chat.ModelsStateForUI(r.Context(), member, "")
	s.renderPage(w, pageData{
		Member:         member,
		OIDCEnabled:    s.oidcEnabled(),
		BrowserEnabled: s.browserEnabled(),
		Conversations:  convs,
		SlashCommands:  s.chat.SlashMenuCommands(r.Context(), member, ""),
		ModelBanner:    buildModelBannerFromState(modelState),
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
	// Opening a Conversation marks messages up to the latest message read for this Member.
	_, _, _ = s.chat.MarkConversationLatestRead(r.Context(), member, convID)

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

	sentHistory, _ := s.chat.ListMemberSentMessages(r.Context(), member, convID, 50)
	canAdmin := active.Owner == member || active.Owner == "household"
	modelState, _ := s.chat.ModelsStateForUI(r.Context(), member, convID)

	s.renderPage(w, pageData{
		Member:            member,
		OIDCEnabled:       s.oidcEnabled(),
		BrowserEnabled:    s.browserEnabled(),
		BrowserPanel:      s.buildBrowserPanel(active.Owner, convID, member, true, false),
		Conversations:     convs,
		Active:            &active,
		CanArchive:        canAdmin,
		CanDelete:         canAdmin,
		Messages:          s.toMessageViews(page.Messages, active.Participants, active.Owner),
		HistoryLoader:     loader,
		IsStreaming:       s.chat.IsStreaming(convID),
		SlashCommands:     s.chat.SlashMenuCommands(r.Context(), member, convID),
		MentionTargets:    s.buildMentionTargets(active.Participants),
		SentHistory:       sentHistory,
		ParticipantsPanel: s.buildParticipantsPanel(active, member, ""),
		PresenceBar:       s.buildPresenceBar(convID, member),
		ModelControls:     buildModelControls(convID, modelState),
		ModelBanner:       buildModelBannerFromState(modelState),
	})
}

func (s *Server) handleServiceWorker(w http.ResponseWriter, r *http.Request) {
	raw, err := embeddedFS.ReadFile("static/sw.js")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Service-Worker-Allowed", "/")
	_, _ = w.Write(raw)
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
	var pushSubs []store.PushSubscription
	if s.push != nil {
		var err error
		pushSubs, err = s.push.ListSubscriptions(r.Context(), member)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	s.renderTemplate(w, "settings.html", settingsPageData{
		Member:            member,
		OIDCEnabled:       s.oidcEnabled(),
		BrowserEnabled:    s.browserEnabled(),
		Tokens:            tokens,
		PushEnabled:       s.push != nil,
		PushSubscriptions: pushSubs,
	})
}

func (s *Server) handlePushSectionHTML(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	var pushSubs []store.PushSubscription
	if s.push != nil {
		var err error
		pushSubs, err = s.push.ListSubscriptions(r.Context(), member)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	s.renderTemplate(w, "push_section", settingsPageData{
		Member:            member,
		PushEnabled:       s.push != nil,
		PushSubscriptions: pushSubs,
	})
}

func (s *Server) handleDeletePushSubscriptionUI(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	data := settingsPageData{
		Member:      member,
		PushEnabled: s.push != nil,
	}
	if s.push != nil {
		if err := s.push.Unsubscribe(r.Context(), member, r.PathValue("id")); err != nil {
			if errors.Is(err, push.ErrNotFound) {
				data.PushError = "Device subscription not found."
			} else {
				data.PushError = err.Error()
			}
		}
		subs, err := s.push.ListSubscriptions(r.Context(), member)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		data.PushSubscriptions = subs
	}
	if r.Header.Get("HX-Request") != "" {
		s.renderTemplate(w, "push_section", data)
		return
	}
	http.Redirect(w, r, "/settings", http.StatusSeeOther)
}

func (s *Server) handleMuteConversationUI(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	convID := r.PathValue("id")
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form data", http.StatusBadRequest)
		return
	}
	muted := parseUIVisible(r.FormValue("muted"), false)
	if _, err := s.chat.SetConversationMuted(r.Context(), member, convID, muted); err != nil {
		if errors.Is(err, chat.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	conv, err := s.chat.GetConversation(r.Context(), member, convID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if r.Header.Get("HX-Request") == "" {
		http.Redirect(w, r, "/c/"+convID, http.StatusSeeOther)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(s.renderMuteControlPartial(conv)))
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

	conv, _ := s.chat.GetConversation(r.Context(), member, convID)
	var out strings.Builder
	if page.HasMore && len(page.Messages) > 0 {
		out.WriteString(s.renderHistoryLoaderHTML(historyLoaderData{
			ConversationID: convID,
			HasMore:        true,
			NextBefore:     page.Messages[0].ID,
		}))
	}
	for _, m := range page.Messages {
		out.WriteString(s.renderMessageHTML(m, conv.Participants, conv.Owner))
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
	_ = r.ParseForm()
	owner := strings.TrimSpace(r.FormValue("owner"))
	conv, err := s.chat.CreateConversationWithOptions(r.Context(), member, chat.CreateConversationOptions{
		Owner:  owner,
		Origin: "web",
	})
	if err != nil {
		if errors.Is(err, chat.ErrForbidden) {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		if errors.Is(err, chat.ErrInvalidInput) {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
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

func (s *Server) handleAddParticipantUI(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	convID := r.PathValue("id")
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form data", http.StatusBadRequest)
		return
	}
	target := strings.TrimSpace(r.FormValue("member"))
	conv, _, err := s.chat.AddParticipants(r.Context(), member, convID, []string{target})
	if err != nil {
		if errors.Is(err, chat.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		if errors.Is(err, chat.ErrForbidden) {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		if errors.Is(err, chat.ErrInvalidInput) && r.Header.Get("HX-Request") != "" {
			if cur, gerr := s.chat.GetConversation(r.Context(), member, convID); gerr == nil {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				_, _ = w.Write([]byte(s.renderParticipantsPanelPartial(s.buildParticipantsPanel(cur, member, err.Error()))))
				return
			}
		}
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if r.Header.Get("HX-Request") == "" {
		http.Redirect(w, r, "/c/"+convID, http.StatusSeeOther)
		return
	}
	var out strings.Builder
	out.WriteString(s.renderParticipantsPanelPartial(s.buildParticipantsPanel(conv, member, "")))
	out.WriteString(s.renderGroupModeControlPartial(conv))
	out.WriteString(s.renderMentionMenuPartial(s.buildMentionTargets(conv.Participants)))
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(out.String()))
}

func (s *Server) handleRemoveParticipantUI(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	convID := r.PathValue("id")
	target := r.PathValue("member")
	conv, err := s.chat.RemoveParticipant(r.Context(), member, convID, target)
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
	var out strings.Builder
	out.WriteString(s.renderParticipantsPanelPartial(s.buildParticipantsPanel(conv, member, "")))
	out.WriteString(s.renderGroupModeControlPartial(conv))
	out.WriteString(s.renderMentionMenuPartial(s.buildMentionTargets(conv.Participants)))
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(out.String()))
}

func (s *Server) handleLeaveConversationUI(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	convID := r.PathValue("id")
	if err := s.chat.LeaveConversation(r.Context(), member, convID); err != nil {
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

func (s *Server) handleGroupReplyModeUI(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	convID := r.PathValue("id")
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form data", http.StatusBadRequest)
		return
	}
	mode := strings.TrimSpace(r.FormValue("group_reply_mode"))
	conv, err := s.chat.UpdateConversationFields(r.Context(), member, convID, chat.ConversationPatch{
		GroupReplyMode: &mode,
	})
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
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(s.renderGroupModeControlPartial(conv)))
}

func (s *Server) handleUIPresence(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	var streamID, convID string
	var visible bool
	var pushSubID *string

	ct := strings.ToLower(r.Header.Get("Content-Type"))
	if strings.Contains(ct, "application/json") {
		var req struct {
			StreamID           string  `json:"stream_id"`
			ConversationID     string  `json:"conversation_id"`
			Visible            bool    `json:"visible"`
			PushSubscriptionID *string `json:"push_subscription_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid JSON", http.StatusBadRequest)
			return
		}
		streamID = strings.TrimSpace(req.StreamID)
		convID = strings.TrimSpace(req.ConversationID)
		visible = req.Visible
		pushSubID = req.PushSubscriptionID
	} else {
		if err := r.ParseForm(); err != nil {
			http.Error(w, "invalid form data", http.StatusBadRequest)
			return
		}
		streamID = strings.TrimSpace(r.FormValue("stream_id"))
		convID = strings.TrimSpace(r.FormValue("conversation_id"))
		visible = parseUIVisible(r.FormValue("visible"), false)
		if r.Form.Has("push_subscription_id") {
			v := strings.TrimSpace(r.FormValue("push_subscription_id"))
			pushSubID = &v
		}
	}

	if streamID == "" {
		http.Error(w, "stream_id is required", http.StatusBadRequest)
		return
	}
	if convID != "" {
		if _, err := s.chat.GetConversation(r.Context(), member, convID); err != nil {
			if errors.Is(err, chat.ErrNotFound) {
				http.NotFound(w, r)
				return
			}
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	if err := s.hub.UpdatePresenceWithPush(streamID, member, convID, visible, pushSubID); err != nil {
		if errors.Is(err, events.ErrStreamNotFound) {
			http.NotFound(w, r)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if visible && convID != "" {
		_, _, _ = s.chat.MarkConversationLatestRead(r.Context(), member, convID)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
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
	switchModel := strings.TrimSpace(r.FormValue("switch_model"))
	force := strings.EqualFold(strings.TrimSpace(r.FormValue("force")), "true")
	var attachmentIDs []string
	for _, raw := range r.Form["attachment_ids"] {
		for _, part := range strings.Split(raw, ",") {
			if id := strings.TrimSpace(part); id != "" {
				attachmentIDs = append(attachmentIDs, id)
			}
		}
	}

	if switchModel != "" {
		if _, err := s.chat.SetConversationModel(r.Context(), member, convID, switchModel, "", force); err != nil {
			if errors.Is(err, models.ErrSharedModelBusy) {
				s.writeBusyDialog409(w, r.Context(), member, convID, switchModel, "", body, attachmentIDs)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprintf(w, `<hx-partial hx-target="#composer-error" hx-swap="outerHTML"><p id="composer-error" class="banner" data-variant="danger" role="alert">%s</p></hx-partial>`, template.HTMLEscapeString(err.Error()))
			return
		}
	}

	res, err := s.chat.SendMessage(r.Context(), member, convID, chat.SendMessageRequest{
		Body:          body,
		AttachmentIDs: attachmentIDs,
		Origin:        "web",
	})
	if err != nil {
		var visionErr chat.ModelLacksVisionError
		switch {
		case errors.As(err, &visionErr):
			s.writeVisionDialog409(w, convID, body, attachmentIDs, visionErr)
			return
		case errors.Is(err, models.ErrSharedModelBusy):
			// Triggered from /model <shared-model> slash command while busy.
			fields := strings.Fields(body)
			targetModel := ""
			if len(fields) > 1 {
				targetModel = fields[1]
			}
			s.writeBusyDialog409(w, r.Context(), member, convID, targetModel, "", "", nil)
			return
		case errors.Is(err, chat.ErrNotFound):
			http.NotFound(w, r)
			return
		case errors.Is(err, chat.ErrForbidden):
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		case errors.Is(err, chat.ErrUnknownCommand), errors.Is(err, chat.ErrInvalidInput), errors.Is(err, models.ErrUnknownModel):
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
	if switchModel != "" {
		if st, err := s.chat.ModelsStateForUI(r.Context(), member, convID); err == nil {
			out.WriteString(s.renderModelControlsPartial(convID, st))
			out.WriteString(s.renderModelBannerPartial(buildModelBannerFromState(st)))
		}
	}
	if res.Action == "sent" {
		out.WriteString(s.renderStopButtonPartial(convID, true))
	}
	_, _ = w.Write([]byte(out.String()))
}

func (s *Server) handleSetConversationModel(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	convID := r.PathValue("id")
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form data", http.StatusBadRequest)
		return
	}
	modelAlias := strings.TrimSpace(r.FormValue("model"))
	thinking := strings.TrimSpace(r.FormValue("thinking"))
	force := strings.EqualFold(strings.TrimSpace(r.FormValue("force")), "true")
	retryBody := r.FormValue("retry_body")
	var retryAttachments []string
	for _, raw := range r.Form["retry_attachment_ids"] {
		for _, part := range strings.Split(raw, ",") {
			if id := strings.TrimSpace(part); id != "" {
				retryAttachments = append(retryAttachments, id)
			}
		}
	}

	_, err := s.chat.SetConversationModel(r.Context(), member, convID, modelAlias, thinking, force)
	if err != nil {
		switch {
		case errors.Is(err, models.ErrSharedModelBusy):
			s.writeBusyDialog409(w, r.Context(), member, convID, modelAlias, thinking, retryBody, retryAttachments)
			return
		case errors.Is(err, chat.ErrNotFound):
			http.NotFound(w, r)
			return
		case errors.Is(err, chat.ErrForbidden):
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		case errors.Is(err, chat.ErrInvalidInput), errors.Is(err, models.ErrUnknownModel):
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprintf(w, `<hx-partial hx-target="#composer-error" hx-swap="outerHTML"><p id="composer-error" class="banner" data-variant="danger" role="alert">%s</p></hx-partial>`, template.HTMLEscapeString(err.Error()))
			return
		default:
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}

	var sentRetry bool
	if strings.TrimSpace(retryBody) != "" || len(retryAttachments) > 0 {
		if res, err := s.chat.SendMessage(r.Context(), member, convID, chat.SendMessageRequest{
			Body:          retryBody,
			AttachmentIDs: retryAttachments,
			Origin:        "web",
		}); err == nil && res.Action == "sent" {
			sentRetry = true
		}
	}

	if r.Header.Get("HX-Request") == "" {
		http.Redirect(w, r, "/c/"+convID, http.StatusSeeOther)
		return
	}

	st, _ := s.chat.ModelsStateForUI(r.Context(), member, convID)
	var out strings.Builder
	out.WriteString(s.renderModelControlsPartial(convID, st))
	out.WriteString(s.renderModelBannerPartial(buildModelBannerFromState(st)))
	if sentRetry {
		out.WriteString(s.renderStopButtonPartial(convID, true))
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(out.String()))
}

func (s *Server) writeBusyDialog409(w http.ResponseWriter, ctx context.Context, member, convID, modelAlias, thinking, retryBody string, retryAttachments []string) {
	displayName := modelAlias
	if st, err := s.chat.ModelsStateForUI(ctx, member, convID); err == nil {
		for _, m := range st.Catalog {
			if strings.EqualFold(m.Alias, modelAlias) || strings.EqualFold(m.Preset, modelAlias) {
				displayName = m.DisplayName
				break
			}
		}
	}
	var buf bytes.Buffer
	_ = s.tmpl.ExecuteTemplate(&buf, "dialog_shared_model_busy", busyDialogView{
		ConversationID:     convID,
		Model:              modelAlias,
		DisplayName:        displayName,
		Thinking:           thinking,
		RetryBody:          retryBody,
		RetryAttachmentIDs: retryAttachments,
	})
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusConflict)
	_, _ = buf.WriteTo(w)
}

func (s *Server) writeVisionDialog409(w http.ResponseWriter, convID, body string, attachmentIDs []string, visionErr chat.ModelLacksVisionError) {
	activeName := visionErr.ActiveDisplayName
	if activeName == "" {
		activeName = visionErr.ActiveModel
	}
	var buf bytes.Buffer
	_ = s.tmpl.ExecuteTemplate(&buf, "dialog_model_lacks_vision", visionDialogView{
		ConversationID: convID,
		ActiveName:     activeName,
		Body:           body,
		AttachmentIDs:  attachmentIDs,
		VisionModels:   visionErr.VisionModels,
	})
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusConflict)
	_, _ = buf.WriteTo(w)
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
	var activeBrowserProfile string
	browserPanelCollapsible := false
	if activeConvID != "" {
		conv, err := s.chat.GetConversation(r.Context(), member, activeConvID)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		if s.browserEnabled() && s.browser.HasProfile(conv.Owner) {
			activeBrowserProfile = strings.ToLower(strings.TrimSpace(conv.Owner))
			browserPanelCollapsible = true
		}
	} else if reqProfile := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("browser_profile"))); reqProfile != "" && s.browserEnabled() && s.browser.HasProfile(reqProfile) {
		if allowed, err := s.chat.CanAccessBrowserProfile(r.Context(), member, reqProfile, ""); err == nil && allowed {
			activeBrowserProfile = reqProfile
		}
	}
	visible := parseUIVisible(r.URL.Query().Get("visible"), activeConvID != "")
	pushSubID := strings.TrimSpace(r.URL.Query().Get("push_subscription_id"))

	sub := s.hub.Subscribe(r.Context(), member, events.SubscribeOptions{
		PresenceConversationID: activeConvID,
		PushSubscriptionID:     pushSubID,
		Visible:                visible,
		LastEventID:            r.Header.Get("Last-Event-ID"),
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
				html := s.renderResyncPartials(r.Context(), member, activeConvID, activeBrowserProfile, browserPanelCollapsible)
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
				var out strings.Builder
				if evt.ConversationID == activeConvID {
					if msg, ok := evt.Data.(store.Message); ok {
						if s.hub.IsStreamVisible(sub.StreamID, activeConvID) {
							_, _, _ = s.chat.MarkConversationRead(r.Context(), member, activeConvID, msg.ID)
						}
						var participants []string
						var owner string
						if conv, err := s.chat.GetConversation(r.Context(), member, activeConvID); err == nil {
							participants = conv.Participants
							owner = conv.Owner
						}
						out.WriteString(`<hx-partial hx-target="#message-list" hx-swap="beforeend">`)
						out.WriteString(s.renderMessageHTML(msg, participants, owner))
						out.WriteString(`</hx-partial>`)
						if msg.SenderKind == "member" && s.chat.IsStreaming(activeConvID) {
							out.WriteString(s.renderStopButtonPartial(activeConvID, true))
						}
					}
				}
				if convs, err := s.chat.ListConversations(r.Context(), member, store.ConversationListOptions{}); err == nil {
					out.WriteString(`<hx-partial hx-target="#sidebar-list" hx-swap="innerHTML">`)
					out.WriteString(s.renderSidebarItemsHTML(convs, activeConvID))
					out.WriteString(`</hx-partial>`)
				}
				if out.Len() > 0 {
					writeSSEHTML(w, rc, evt.ID, out.String())
				}

			case events.TypeMessageCompleted:
				var out strings.Builder
				if evt.ConversationID == activeConvID {
					resetStream()
					if msg, ok := evt.Data.(store.Message); ok {
						if s.hub.IsStreamVisible(sub.StreamID, activeConvID) {
							_, _, _ = s.chat.MarkConversationRead(r.Context(), member, activeConvID, msg.ID)
						}
						var participants []string
						var owner string
						if conv, err := s.chat.GetConversation(r.Context(), member, activeConvID); err == nil {
							participants = conv.Participants
							owner = conv.Owner
						}
						out.WriteString(`<hx-partial hx-target="#stream-finished" hx-swap="innerHTML"></hx-partial>`)
						out.WriteString(`<hx-partial hx-target="#stream-trailing" hx-swap="innerHTML"></hx-partial>`)
						out.WriteString(`<hx-partial hx-target="#stream-status" hx-swap="innerHTML"></hx-partial>`)
						out.WriteString(s.renderStopButtonPartial(activeConvID, false))
						out.WriteString(`<hx-partial hx-target="#message-list" hx-swap="beforeend">`)
						out.WriteString(s.renderMessageHTML(msg, participants, owner))
						out.WriteString(`</hx-partial>`)
					}
				}
				if convs, err := s.chat.ListConversations(r.Context(), member, store.ConversationListOptions{}); err == nil {
					out.WriteString(`<hx-partial hx-target="#sidebar-list" hx-swap="innerHTML">`)
					out.WriteString(s.renderSidebarItemsHTML(convs, activeConvID))
					out.WriteString(`</hx-partial>`)
				}
				if evt.ConversationID == activeConvID && !slashMenuSynced {
					slashMenuSynced = true
					cmds := s.chat.SlashMenuCommands(r.Context(), member, activeConvID)
					out.WriteString(`<hx-partial hx-target="#slash-menu" hx-swap="innerHTML">`)
					out.WriteString(s.renderSlashMenuItemsHTML(cmds))
					out.WriteString(`</hx-partial>`)
				}
				if out.Len() > 0 {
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
						var participants []string
						var owner string
						if conv, err := s.chat.GetConversation(r.Context(), member, activeConvID); err == nil {
							participants = conv.Participants
							owner = conv.Owner
						}
						out.WriteString(`<hx-partial hx-target="#message-list" hx-swap="beforeend">`)
						out.WriteString(s.renderMessageHTML(*persisted, participants, owner))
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
						out.WriteString(s.renderMessageHTML(sysMsg, nil, ""))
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
						out.WriteString(s.renderGroupModeControlPartial(conv))
						if st, err := s.chat.ModelsStateForUI(r.Context(), member, activeConvID); err == nil {
							out.WriteString(s.renderModelControlsPartial(activeConvID, st))
						}
					} else if m, ok := evt.Data.(map[string]any); ok {
						if _, hasMuted := m["muted"]; hasMuted {
							if conv, err := s.chat.GetConversation(r.Context(), member, activeConvID); err == nil {
								out.WriteString(s.renderMuteControlPartial(conv))
							}
						}
					}
				}
				writeSSEHTML(w, rc, evt.ID, out.String())

			case events.TypeSharedModelStatus:
				var out strings.Builder
				if m, ok := evt.Data.(map[string]any); ok {
					banner := buildModelBannerFromEvent(m)
					out.WriteString(s.renderModelBannerPartial(banner))
					status, _ := m["status"].(string)
					if activeConvID != "" && (status == "ready" || status == "failed") {
						if st, err := s.chat.ModelsStateForUI(r.Context(), member, activeConvID); err == nil {
							out.WriteString(s.renderModelControlsPartial(activeConvID, st))
						}
					}
				}
				if out.Len() > 0 {
					writeSSEHTML(w, rc, evt.ID, out.String())
				}

			case events.TypeParticipantsChanged:
				var out strings.Builder
				if convs, err := s.chat.ListConversations(r.Context(), member, store.ConversationListOptions{}); err == nil {
					out.WriteString(`<hx-partial hx-target="#sidebar-list" hx-swap="innerHTML">`)
					out.WriteString(s.renderSidebarItemsHTML(convs, activeConvID))
					out.WriteString(`</hx-partial>`)
				}
				if evt.ConversationID == activeConvID {
					if conv, err := s.chat.GetConversation(r.Context(), member, activeConvID); err == nil {
						out.WriteString(s.renderParticipantsPanelPartial(s.buildParticipantsPanel(conv, member, "")))
						out.WriteString(s.renderGroupModeControlPartial(conv))
						out.WriteString(s.renderMentionMenuPartial(s.buildMentionTargets(conv.Participants)))
						out.WriteString(s.renderPresenceBarPartial(s.buildPresenceBar(activeConvID, member)))
					}
				}
				if out.Len() > 0 {
					writeSSEHTML(w, rc, evt.ID, out.String())
				}

			case events.TypePresenceChanged:
				if evt.ConversationID != activeConvID {
					continue
				}
				partial := s.renderPresenceBarPartial(s.buildPresenceBar(activeConvID, member))
				writeSSEHTML(w, rc, evt.ID, partial)

			case events.TypeBrowserStatus:
				if activeBrowserProfile == "" {
					continue
				}
				st, ok := evt.Data.(browser.ProfileStatus)
				if !ok || !strings.EqualFold(st.Profile, activeBrowserProfile) {
					continue
				}
				panel := s.browserPanelFromStatus(st, activeConvID, member, browserPanelCollapsible, !browserPanelCollapsible)
				writeSSEHTML(w, rc, evt.ID, s.renderBrowserStatusControlsPartial(panel))
			}
		}
	}
}

func (s *Server) renderResyncPartials(ctx context.Context, member, activeConvID, activeBrowserProfile string, browserCollapsible bool) string {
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
			var participants []string
			var owner string
			if conv, err := s.chat.GetConversation(ctx, member, activeConvID); err == nil {
				participants = conv.Participants
				owner = conv.Owner
			}
			for _, m := range page.Messages {
				out.WriteString(s.renderMessageHTML(m, participants, owner))
			}
			out.WriteString(`</hx-partial>`)
			out.WriteString(s.renderPresenceBarPartial(s.buildPresenceBar(activeConvID, member)))
		}
	}
	if activeBrowserProfile != "" {
		panel := s.buildBrowserPanel(activeBrowserProfile, activeConvID, member, browserCollapsible, !browserCollapsible)
		if panel.Enabled {
			out.WriteString(s.renderBrowserStatusControlsPartial(panel))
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

func (s *Server) toMessageViews(msgs []store.Message, participants []string, owner string) []messageView {
	views := make([]messageView, 0, len(msgs))
	for _, m := range msgs {
		views = append(views, s.toMessageView(m, participants, owner))
	}
	return views
}

func (s *Server) toMessageView(m store.Message, participants []string, owner string) messageView {
	html, _ := s.renderer.RenderMarkdownWithMentions(m.BodyMarkdown, participants)
	var summary *agent.ToolSummary
	if m.ToolSummaryJSON != nil && *m.ToolSummaryJSON != "" {
		var ts agent.ToolSummary
		if err := json.Unmarshal([]byte(*m.ToolSummaryJSON), &ts); err == nil && (ts.Count > 0 || ts.HasThinking) {
			summary = &ts
		}
	}
	var eventKind string
	if m.EventKind != nil {
		eventKind = *m.EventKind
	}
	var browserProfile string
	if eventKind == "browser_help_request" && s.browser != nil && s.browser.Enabled() && owner != "" && s.browser.HasProfile(owner) {
		browserProfile = strings.ToLower(strings.TrimSpace(owner))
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
		EventKind:         eventKind,
		BrowserProfile:    browserProfile,
	}
}

func (s *Server) renderMessageHTML(m store.Message, participants []string, owner string) string {
	var buf bytes.Buffer
	_ = s.tmpl.ExecuteTemplate(&buf, "message", s.toMessageView(m, participants, owner))
	return buf.String()
}

func (s *Server) buildParticipantsPanel(conv store.Conversation, viewer, errMsg string) participantsPanelData {
	isHousehold := conv.Owner == "household"
	members := make([]participantView, 0, len(conv.Participants))
	for _, p := range conv.Participants {
		members = append(members, participantView{
			Name:        p,
			DisplayName: s.chat.MemberDisplayName(p),
			IsOwner:     !isHousehold && p == conv.Owner,
			IsSelf:      p == viewer,
		})
	}
	var available []participantView
	for _, rm := range s.chat.RosterMembers() {
		if !slices.Contains(conv.Participants, rm.Name) {
			available = append(available, participantView{
				Name:        rm.Name,
				DisplayName: rm.DisplayName,
			})
		}
	}
	return participantsPanelData{
		ConversationID:   conv.ID,
		Owner:            conv.Owner,
		IsHousehold:      isHousehold,
		CanManage:        !isHousehold && conv.Owner == viewer,
		CanLeave:         !isHousehold && conv.Owner != viewer,
		Members:          members,
		AvailableMembers: available,
		Error:            errMsg,
	}
}

func (s *Server) buildPresenceBar(convID, viewer string) presenceBarData {
	if convID == "" || s.hub == nil {
		return presenceBarData{ConversationID: convID}
	}
	present := s.hub.PresentMembers(convID)
	var others []string
	for _, m := range present {
		if m == viewer {
			continue
		}
		others = append(others, s.chat.MemberDisplayName(m))
	}
	return presenceBarData{
		ConversationID: convID,
		Others:         others,
		OthersText:     strings.Join(others, ", "),
	}
}

func (s *Server) buildMentionTargets(participants []string) []mentionTarget {
	targets := []mentionTarget{
		{Handle: "@atty", DisplayName: "Atty"},
	}
	for _, p := range participants {
		targets = append(targets, mentionTarget{
			Handle:      "@" + p,
			DisplayName: s.chat.MemberDisplayName(p),
		})
	}
	return targets
}

func (s *Server) renderParticipantsPanelPartial(data participantsPanelData) string {
	var buf bytes.Buffer
	_ = s.tmpl.ExecuteTemplate(&buf, "participants_panel", data)
	return `<hx-partial hx-target="#participants-panel" hx-swap="outerHTML">` + buf.String() + `</hx-partial>`
}

func (s *Server) renderPresenceBarPartial(data presenceBarData) string {
	var buf bytes.Buffer
	_ = s.tmpl.ExecuteTemplate(&buf, "presence_bar", data)
	return `<hx-partial hx-target="#presence-bar" hx-swap="outerHTML">` + buf.String() + `</hx-partial>`
}

func (s *Server) renderBrowserStatusControlsPartial(data browserPanelData) string {
	var buf bytes.Buffer
	_ = s.tmpl.ExecuteTemplate(&buf, "browser_status_controls", data)
	return `<hx-partial hx-target="#browser-status-controls" hx-swap="outerHTML">` + buf.String() + `</hx-partial>`
}

func (s *Server) renderGroupModeControlPartial(conv store.Conversation) string {
	var buf bytes.Buffer
	_ = s.tmpl.ExecuteTemplate(&buf, "group_mode_control", conv)
	return `<hx-partial hx-target="#group-mode-control" hx-swap="outerHTML">` + buf.String() + `</hx-partial>`
}

func (s *Server) renderMuteControlPartial(conv store.Conversation) string {
	var buf bytes.Buffer
	_ = s.tmpl.ExecuteTemplate(&buf, "mute_control", conv)
	return `<hx-partial hx-target="#mute-control" hx-swap="outerHTML">` + buf.String() + `</hx-partial>`
}

func (s *Server) renderMentionMenuPartial(targets []mentionTarget) string {
	var buf bytes.Buffer
	_ = s.tmpl.ExecuteTemplate(&buf, "mention_menu", targets)
	return `<hx-partial hx-target="#mention-menu" hx-swap="outerHTML">` + buf.String() + `</hx-partial>`
}

func parseUIVisible(raw string, defaultVal bool) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes":
		return true
	case "0", "false", "no":
		return false
	default:
		return defaultVal
	}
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

func (s *Server) renderModelControlsPartial(convID string, st chat.ModelsState) string {
	var buf bytes.Buffer
	_ = s.tmpl.ExecuteTemplate(&buf, "model_controls", buildModelControls(convID, st))
	return `<hx-partial hx-target="#model-controls" hx-swap="outerHTML">` + buf.String() + `</hx-partial>`
}

func (s *Server) renderModelBannerPartial(banner modelBannerView) string {
	var buf bytes.Buffer
	_ = s.tmpl.ExecuteTemplate(&buf, "shared_model_banner", banner)
	return `<hx-partial hx-target="#shared-model-banner" hx-swap="outerHTML">` + buf.String() + `</hx-partial>`
}

func buildModelControls(convID string, st chat.ModelsState) modelControlsView {
	v := modelControlsView{
		ConversationID: convID,
		ActiveModel:    st.ConversationModel,
		ActiveLabel:    st.ConversationModelDisplayName,
		ThinkingLevel:  st.ThinkingLevel,
	}
	if v.ActiveModel == "" {
		v.ActiveModel = st.SharedModel
	}
	if v.ActiveLabel == "" {
		v.ActiveLabel = v.ActiveModel
	}
	if v.ThinkingLevel == "" {
		v.ThinkingLevel = "normal"
	}

	var matchedShared bool
	for _, entry := range st.Catalog {
		switch entry.Kind {
		case "shared":
			v.SharedModels = append(v.SharedModels, entry)
			if strings.EqualFold(entry.Alias, st.SharedModel) || (entry.Preset != "" && strings.EqualFold(entry.Preset, st.LoadedPreset)) {
				matchedShared = true
			}
		case "extension":
			v.ExtModels = append(v.ExtModels, entry)
			if v.ExtGroupLabel == "" && entry.Source != "" {
				v.ExtGroupLabel = entry.Source
			}
		default:
			v.ConvModels = append(v.ConvModels, entry)
		}
	}
	if v.ExtGroupLabel == "" {
		v.ExtGroupLabel = "Extension models"
	}
	if st.SmartProxyConfigured && st.SharedModel != "" && !matchedShared {
		v.UnlistedShared = st.SharedModel
	}
	v.ShowModelPicker = len(st.Catalog) > 0 || v.UnlistedShared != "" || v.ActiveModel != ""

	levels := st.ConversationThinkingLevels
	if len(levels) == 0 {
		levels = st.ThinkingLevels
	}
	uiOrder := []thinkingOption{
		{Value: "quick", Label: "Quick"},
		{Value: "normal", Label: "Normal"},
		{Value: "deep", Label: "Deep"},
		{Value: "off", Label: "Off"},
	}
	for _, opt := range uiOrder {
		for _, lvl := range levels {
			if strings.EqualFold(lvl, opt.Value) {
				v.ThinkingOptions = append(v.ThinkingOptions, opt)
				break
			}
		}
	}
	v.ShowThinking = len(v.ThinkingOptions) > 1
	return v
}

func buildModelBannerFromState(st chat.ModelsState) modelBannerView {
	if !st.Switching {
		return modelBannerView{Visible: false, Variant: "warning"}
	}
	name := st.SwitchingToDisplayName
	if name == "" {
		name = st.SwitchingTo
	}
	if name == "" {
		name = st.SharedModelDisplayName
	}
	if name == "" {
		name = "Shared Model"
	}
	return modelBannerView{
		Visible: true,
		Variant: "warning",
		Text:    fmt.Sprintf("Loading %s…", name),
	}
}

func buildModelBannerFromEvent(data map[string]any) modelBannerView {
	status, _ := data["status"].(string)
	displayName, _ := data["display_name"].(string)
	if displayName == "" {
		displayName, _ = data["model"].(string)
	}
	switch status {
	case "loading":
		if displayName == "" {
			displayName = "Shared Model"
		}
		return modelBannerView{
			Visible: true,
			Variant: "warning",
			Text:    fmt.Sprintf("Loading %s…", displayName),
		}
	case "failed":
		errMsg, _ := data["error"].(string)
		text := fmt.Sprintf("Failed to load %s.", displayName)
		if errMsg != "" {
			text = fmt.Sprintf("Failed to load %s: %s", displayName, errMsg)
		}
		return modelBannerView{
			Visible: true,
			Variant: "danger",
			Text:    text,
		}
	default:
		return modelBannerView{Visible: false, Variant: "warning"}
	}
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
