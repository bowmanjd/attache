package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/bowmanjd/attache/internal/auth"
	"github.com/bowmanjd/attache/internal/browser"
	"github.com/bowmanjd/attache/internal/chat"
	"github.com/bowmanjd/attache/internal/events"
	"github.com/bowmanjd/attache/internal/history"
	"github.com/bowmanjd/attache/internal/models"
	"github.com/bowmanjd/attache/internal/push"
	"github.com/bowmanjd/attache/internal/research"
	"github.com/bowmanjd/attache/internal/store"
	"github.com/bowmanjd/attache/internal/voice"
	"github.com/bowmanjd/attache/internal/websearch"
	"github.com/bowmanjd/attache/internal/worker"
)

type contextKey string

func WithMember(ctx context.Context, memberID string) context.Context {
	return auth.WithMember(ctx, memberID)
}

func MemberFromContext(ctx context.Context) (string, bool) {
	return auth.MemberFromContext(ctx)
}

type Options struct {
	DevMember      string
	Auth           *auth.Service
	Chat           *chat.Service
	Hub            *events.Hub
	Push           *push.Service
	Voice          *voice.Service
	Browser        *browser.Service
	Research       *research.Service
	History        *history.Service
	WebSearch      *websearch.Service
	Worker         *worker.Service
	AgentCallbacks AgentCallbackTracker
}

type Server struct {
	auth           *auth.Service
	chat           *chat.Service
	hub            *events.Hub
	push           *push.Service
	voice          *voice.Service
	browser        *browser.Service
	research       *research.Service
	history        *history.Service
	webSearch      *websearch.Service
	worker         *worker.Service
	agentCallbacks AgentCallbackTracker
	commands       http.Handler
}

func New(opts Options) *Server {
	authSvc := opts.Auth
	if authSvc == nil {
		// Fallback for callers that construct httpapi with DevMember directly in tests.
		authSvc, _ = auth.New(context.Background(), auth.Options{
			DevMember: opts.DevMember,
		})
	}
	pushSvc := opts.Push
	if pushSvc == nil && opts.Chat != nil {
		pushSvc = opts.Chat.PushService()
	}
	s := &Server{
		auth:           authSvc,
		chat:           opts.Chat,
		hub:            opts.Hub,
		push:           pushSvc,
		voice:          opts.Voice,
		browser:        opts.Browser,
		research:       opts.Research,
		history:        opts.History,
		webSearch:      opts.WebSearch,
		worker:         opts.Worker,
		agentCallbacks: opts.AgentCallbacks,
	}
	s.commands = s.conversationCommands()
	return s
}

// Wrap applies Attaché authentication (OIDC cookies, API/bridge tokens, voice token isolation,
// and dev-member loopback/proxy-header guards) around the root handler.
func (s *Server) Wrap(next http.Handler) http.Handler {
	return s.auth.Wrap(next)
}

func (s *Server) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/me", s.handleMe)
	mux.HandleFunc("GET /api/v1/tokens", s.handleListTokens)
	mux.HandleFunc("POST /api/v1/tokens", s.handleCreateToken)
	mux.HandleFunc("DELETE /api/v1/tokens/{id}", s.handleDeleteToken)
	mux.HandleFunc("GET /api/v1/models", s.handleListModels)
	mux.HandleFunc("PUT /api/v1/shared-model", s.handleSetSharedModel)
	mux.HandleFunc("PUT /api/v1/conversations/{id}/model", s.handleSetConversationModel)
	mux.HandleFunc("GET /api/v1/conversations", s.handleListConversations)
	mux.HandleFunc("POST /api/v1/conversations", s.handleCreateConversation)
	mux.HandleFunc("GET /api/v1/conversations/{id}", s.handleGetConversation)
	mux.HandleFunc("PATCH /api/v1/conversations/{id}", s.handlePatchConversation)
	mux.HandleFunc("DELETE /api/v1/conversations/{id}", s.handleDeleteConversation)
	mux.HandleFunc("GET /api/v1/conversations/{id}/messages", s.handleListMessages)
	mux.HandleFunc("GET /api/v1/conversations/{id}/messages/{msg_id}/steps", s.handleMessageSteps)
	mux.HandleFunc("DELETE /api/v1/conversations/{id}/messages/{msg_id}/turn", s.handleDeleteTurn)
	mux.HandleFunc("POST /api/v1/conversations/{id}/messages/{msg_id}/branch", s.handleBranchConversation)
	mux.HandleFunc("POST /api/v1/conversations/{id}/messages", s.handleCreateMessage)
	mux.HandleFunc("POST /api/v1/conversations/{id}/abort", s.handleAbort)
	mux.HandleFunc("POST /api/v1/conversations/{id}/compact", s.handleCompact)
	mux.HandleFunc("POST /api/v1/conversations/{id}/read", s.handleMarkRead)
	mux.HandleFunc("PUT /api/v1/conversations/{id}/mute", s.handleSetMute)
	mux.HandleFunc("POST /api/v1/conversations/{id}/participants", s.handleAddParticipants)
	mux.HandleFunc("DELETE /api/v1/conversations/{id}/participants/me", s.handleLeaveConversation)
	mux.HandleFunc("DELETE /api/v1/conversations/{id}/participants/{member}", s.handleRemoveParticipant)
	mux.HandleFunc("GET /api/v1/push/vapid-key", s.handlePushVAPIDKey)
	mux.HandleFunc("GET /api/v1/push/subscriptions", s.handleListPushSubscriptions)
	mux.HandleFunc("POST /api/v1/push/subscriptions", s.handleCreatePushSubscription)
	mux.HandleFunc("DELETE /api/v1/push/subscriptions/{id}", s.handleDeletePushSubscription)
	mux.HandleFunc("POST /api/v1/presence", s.handlePresence)
	mux.HandleFunc("POST /api/v1/attachments", s.handleUploadAttachment)
	mux.HandleFunc("GET /api/v1/conversations/{id}/attachments/{att_id}", s.handleGetAttachment)
	mux.HandleFunc("GET /api/v1/events", s.handleEvents)
	s.registerVoiceRoutes(mux)
	s.registerBrowserRoutes(mux)
	s.registerInternalAgentRoutes(mux)
}

func (s *Server) requirePrincipal(w http.ResponseWriter, r *http.Request) (auth.Principal, bool) {
	p, ok := auth.PrincipalFromContext(r.Context())
	if !ok {
		WriteError(w, http.StatusUnauthorized, "unauthorized", "authentication required", nil)
		return auth.Principal{}, false
	}
	if p.Kind != auth.PrincipalMember && p.Kind != auth.PrincipalBridge {
		WriteError(w, http.StatusForbidden, "forbidden", "credential is not permitted on this endpoint", nil)
		return auth.Principal{}, false
	}
	return p, true
}

func (s *Server) requireMember(w http.ResponseWriter, r *http.Request) (string, bool) {
	p, ok := auth.PrincipalFromContext(r.Context())
	if !ok {
		WriteError(w, http.StatusUnauthorized, "unauthorized", "authentication required", nil)
		return "", false
	}
	if p.Kind != auth.PrincipalMember || p.MemberID == "" {
		WriteError(w, http.StatusForbidden, "forbidden", "Member authentication required", nil)
		return "", false
	}
	return p.MemberID, true
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	p, ok := s.requirePrincipal(w, r)
	if !ok {
		return
	}
	if p.Kind == auth.PrincipalBridge {
		writeJSON(w, http.StatusOK, map[string]any{
			"kind":        "bridge",
			"platform":    p.Platform,
			"token_id":    p.TokenID,
			"auth_method": p.AuthMethod,
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"kind":        "member",
		"member":      p.MemberID,
		"auth_method": p.AuthMethod,
	})
}

func (s *Server) handleListTokens(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	tokens, err := s.auth.ListMemberTokens(r.Context(), member)
	if err != nil {
		WriteError(w, http.StatusInternalServerError, "internal_error", err.Error(), nil)
		return
	}
	if tokens == nil {
		tokens = []store.APIToken{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"tokens": tokens})
}

func (s *Server) handleCreateToken(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	var req struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		WriteError(w, http.StatusBadRequest, "invalid_json", "request body must be valid JSON", nil)
		return
	}
	if strings.TrimSpace(req.Name) == "" {
		WriteError(w, http.StatusBadRequest, "invalid_input", "token name is required", nil)
		return
	}
	tok, secret, err := s.auth.CreateMemberToken(r.Context(), member, req.Name)
	if err != nil {
		WriteError(w, http.StatusInternalServerError, "internal_error", err.Error(), nil)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"token":  tok,
		"secret": secret,
	})
}

func (s *Server) handleDeleteToken(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	if err := s.auth.RevokeMemberToken(r.Context(), r.PathValue("id"), member); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			WriteError(w, http.StatusNotFound, "not_found", "token not found", nil)
			return
		}
		WriteError(w, http.StatusInternalServerError, "internal_error", err.Error(), nil)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleListModels(w http.ResponseWriter, r *http.Request) {
	p, ok := s.requirePrincipal(w, r)
	if !ok {
		return
	}
	convID := strings.TrimSpace(r.URL.Query().Get("conversation_id"))
	if p.Kind == auth.PrincipalBridge {
		if convID != "" {
			if _, err := s.chat.GetBridgeConversation(r.Context(), p.Platform, convID); err != nil {
				writeServiceError(w, err)
				return
			}
		}
		state, err := s.chat.ModelsState(r.Context(), "", "")
		if err != nil {
			writeServiceError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, state)
		return
	}
	state, err := s.chat.ModelsState(r.Context(), p.MemberID, convID)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, state)
}

func (s *Server) handleSetSharedModel(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireMember(w, r); !ok {
		return
	}
	var req struct {
		Model string `json:"model"`
		Force bool   `json:"force"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		WriteError(w, http.StatusBadRequest, "invalid_json", "request body must be valid JSON", nil)
		return
	}
	state, err := s.chat.SetSharedModel(r.Context(), req.Model, req.Force)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, state)
}

func (s *Server) handleSetConversationModel(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	var req struct {
		Model    string `json:"model"`
		Thinking string `json:"thinking"`
		Force    bool   `json:"force"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		WriteError(w, http.StatusBadRequest, "invalid_json", "request body must be valid JSON", nil)
		return
	}
	conv, err := s.chat.SetConversationModel(r.Context(), member, r.PathValue("id"), req.Model, req.Thinking, req.Force)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, conv)
}

func (s *Server) handleListConversations(w http.ResponseWriter, r *http.Request) {
	p, ok := s.requirePrincipal(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	opts := store.ConversationListOptions{
		Query:    q.Get("q"),
		Archived: q.Get("archived"),
		Limit:    limit,
	}

	var (
		convs []store.Conversation
		err   error
	)
	if p.Kind == auth.PrincipalBridge {
		convs, err = s.chat.ListBridgeConversations(r.Context(), p.Platform, q.Get("external_channel_id"), opts)
	} else {
		convs, err = s.chat.ListConversations(r.Context(), p.MemberID, opts)
	}
	if err != nil {
		WriteError(w, http.StatusInternalServerError, "internal_error", err.Error(), nil)
		return
	}
	if convs == nil {
		convs = []store.Conversation{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"conversations": convs})
}

func (s *Server) handleCreateConversation(w http.ResponseWriter, r *http.Request) {
	p, ok := s.requirePrincipal(w, r)
	if !ok {
		return
	}
	var req struct {
		Owner             string   `json:"owner"`
		Participants      []string `json:"participants"`
		Title             string   `json:"title"`
		Origin            string   `json:"origin"`
		GroupReplyMode    string   `json:"group_reply_mode"`
		ExternalChannelID string   `json:"external_channel_id"`
	}
	if r.Body != nil && r.ContentLength != 0 {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			WriteError(w, http.StatusBadRequest, "invalid_json", "request body must be valid JSON", nil)
			return
		}
	}

	if p.Kind == auth.PrincipalBridge {
		conv, err := s.chat.CreateBridgeConversation(r.Context(), p.Platform, chat.CreateConversationOptions{
			Owner:             req.Owner,
			Participants:      req.Participants,
			Title:             req.Title,
			GroupReplyMode:    req.GroupReplyMode,
			ExternalChannelID: req.ExternalChannelID,
		})
		if err != nil {
			writeServiceError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, conv)
		return
	}

	origin := req.Origin
	if origin == "" {
		origin = "api"
	}
	conv, err := s.chat.CreateConversationWithOptions(r.Context(), p.MemberID, chat.CreateConversationOptions{
		Owner:          req.Owner,
		Participants:   req.Participants,
		Title:          req.Title,
		Origin:         origin,
		GroupReplyMode: req.GroupReplyMode,
	})
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, conv)
}

func (s *Server) handleGetConversation(w http.ResponseWriter, r *http.Request) {
	p, ok := s.requirePrincipal(w, r)
	if !ok {
		return
	}
	var (
		conv store.Conversation
		err  error
	)
	if p.Kind == auth.PrincipalBridge {
		conv, err = s.chat.GetBridgeConversation(r.Context(), p.Platform, r.PathValue("id"))
	} else {
		conv, err = s.chat.GetConversation(r.Context(), p.MemberID, r.PathValue("id"))
	}
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, conv)
}

func (s *Server) handlePatchConversation(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	var req struct {
		Title          *string `json:"title"`
		Archived       *bool   `json:"archived"`
		GroupReplyMode *string `json:"group_reply_mode"`
		Owner          *string `json:"owner"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		WriteError(w, http.StatusBadRequest, "invalid_json", "request body must be valid JSON", nil)
		return
	}
	conv, err := s.chat.UpdateConversationFields(r.Context(), member, r.PathValue("id"), chat.ConversationPatch{
		Title:          req.Title,
		Archived:       req.Archived,
		GroupReplyMode: req.GroupReplyMode,
		Owner:          req.Owner,
	})
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, conv)
}

func (s *Server) handleDeleteConversation(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	if err := s.chat.DeleteConversation(r.Context(), member, r.PathValue("id")); err != nil {
		writeServiceError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleListMessages(w http.ResponseWriter, r *http.Request) {
	p, ok := s.requirePrincipal(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	var before, after int64
	var limit int
	var err error
	if raw := strings.TrimSpace(q.Get("before")); raw != "" {
		before, err = strconv.ParseInt(raw, 10, 64)
		if err != nil || before <= 0 {
			WriteError(w, http.StatusBadRequest, "invalid_input", "before must be a positive integer message ID", nil)
			return
		}
	}
	if raw := strings.TrimSpace(q.Get("after")); raw != "" {
		after, err = strconv.ParseInt(raw, 10, 64)
		if err != nil || after <= 0 {
			WriteError(w, http.StatusBadRequest, "invalid_input", "after must be a positive integer message ID", nil)
			return
		}
	}
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		limit, err = strconv.Atoi(raw)
		if err != nil || limit <= 0 {
			WriteError(w, http.StatusBadRequest, "invalid_input", "limit must be a positive integer", nil)
			return
		}
	}

	opts := store.MessageListOptions{
		BeforeID: before,
		AfterID:  after,
		Limit:    limit,
	}

	var page store.MessagePage
	if p.Kind == auth.PrincipalBridge {
		page, err = s.chat.ListBridgeMessagesPage(r.Context(), p.Platform, r.PathValue("id"), opts)
	} else {
		page, err = s.chat.ListMessagesPage(r.Context(), p.MemberID, r.PathValue("id"), opts)
	}
	if err != nil {
		writeServiceError(w, err)
		return
	}
	msgs := page.Messages
	if msgs == nil {
		msgs = []store.Message{}
	}
	resp := map[string]any{
		"messages": msgs,
		"has_more": page.HasMore,
	}
	if page.HasMore && len(msgs) > 0 && after == 0 {
		resp["next_before"] = msgs[0].ID
	}
	if page.HasMore && len(msgs) > 0 && after > 0 {
		resp["next_after"] = msgs[len(msgs)-1].ID
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleMessageSteps(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	msgID, err := strconv.ParseInt(r.PathValue("msg_id"), 10, 64)
	if err != nil || msgID <= 0 {
		WriteError(w, http.StatusBadRequest, "invalid_input", "msg_id must be a positive integer", nil)
		return
	}
	steps, err := s.chat.MessageSteps(r.Context(), member, r.PathValue("id"), msgID)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"steps": steps})
}

func (s *Server) handleDeleteTurn(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	msgID, err := strconv.ParseInt(r.PathValue("msg_id"), 10, 64)
	if err != nil || msgID <= 0 {
		WriteError(w, http.StatusBadRequest, "invalid_input", "msg_id must be a positive integer", nil)
		return
	}
	ids, err := s.chat.DeleteTurn(r.Context(), member, r.PathValue("id"), msgID)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted_message_ids": ids})
}

func (s *Server) handleBranchConversation(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	msgID, err := strconv.ParseInt(r.PathValue("msg_id"), 10, 64)
	if err != nil || msgID <= 0 {
		WriteError(w, http.StatusBadRequest, "invalid_input", "msg_id must be a positive integer", nil)
		return
	}
	conv, err := s.chat.BranchConversation(r.Context(), member, r.PathValue("id"), msgID)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, conv)
}

func (s *Server) handleCreateMessage(w http.ResponseWriter, r *http.Request) {
	p, ok := s.requirePrincipal(w, r)
	if !ok {
		return
	}
	var req struct {
		Body            string   `json:"body"`
		AttachmentIDs   []string `json:"attachment_ids"`
		Delivery        string   `json:"delivery"`
		Trigger         string   `json:"trigger"`
		ExternalUserID  string   `json:"external_user_id"`
		DisplayName     string   `json:"display_name"`
		SourceMessageID string   `json:"source_message_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		WriteError(w, http.StatusBadRequest, "invalid_json", "request body must be valid JSON", nil)
		return
	}

	if p.Kind == auth.PrincipalBridge {
		res, err := s.chat.SendBridgeMessage(r.Context(), p.Platform, r.PathValue("id"), chat.BridgeMessageRequest{
			Body:            req.Body,
			ExternalUserID:  req.ExternalUserID,
			DisplayName:     req.DisplayName,
			SourceMessageID: req.SourceMessageID,
			Trigger:         req.Trigger,
			Delivery:        req.Delivery,
		})
		if err != nil {
			writeServiceError(w, err)
			return
		}
		status := http.StatusCreated
		if res.Deduplicated {
			status = http.StatusOK
		}
		writeJSON(w, status, res)
		return
	}

	res, err := s.chat.SendMessage(r.Context(), p.MemberID, r.PathValue("id"), chat.SendMessageRequest{
		Body:          req.Body,
		AttachmentIDs: req.AttachmentIDs,
		Origin:        "api",
		Delivery:      req.Delivery,
		Trigger:       req.Trigger,
	})
	if err != nil {
		writeServiceError(w, err)
		return
	}
	status := http.StatusCreated
	if res.Action == "compacted" || res.Action == "model" || res.Action == "thinking" {
		status = http.StatusOK
	}
	writeJSON(w, status, res)
}

func (s *Server) handleAbort(w http.ResponseWriter, r *http.Request) {
	p, ok := s.requirePrincipal(w, r)
	if !ok {
		return
	}
	var err error
	if p.Kind == auth.PrincipalBridge {
		err = s.chat.AbortBridgeConversation(r.Context(), p.Platform, r.PathValue("id"))
	} else {
		err = s.chat.Abort(r.Context(), p.MemberID, r.PathValue("id"))
	}
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"aborted": true})
}

func (s *Server) handleCompact(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	if err := s.chat.Compact(r.Context(), member, r.PathValue("id")); err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"compacted": true})
}

func (s *Server) handleMarkRead(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	var req struct {
		LastReadMessageID int64 `json:"last_read_message_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		WriteError(w, http.StatusBadRequest, "invalid_json", "request body must be valid JSON", nil)
		return
	}
	convID := r.PathValue("id")
	effective, unread, err := s.chat.MarkConversationRead(r.Context(), member, convID, req.LastReadMessageID)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"conversation_id":      convID,
		"last_read_message_id": effective,
		"unread_count":         unread,
	})
}

func (s *Server) handleSetMute(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	var req struct {
		Muted *bool `json:"muted"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		WriteError(w, http.StatusBadRequest, "invalid_json", "request body must be valid JSON", nil)
		return
	}
	if req.Muted == nil {
		WriteError(w, http.StatusBadRequest, "invalid_input", "muted boolean is required", nil)
		return
	}
	convID := r.PathValue("id")
	muted, err := s.chat.SetConversationMuted(r.Context(), member, convID, *req.Muted)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"conversation_id": convID,
		"muted":           muted,
	})
}

func (s *Server) handlePushVAPIDKey(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireMember(w, r); !ok {
		return
	}
	if s.push == nil {
		WriteError(w, http.StatusServiceUnavailable, "push_unavailable", "Web Push is not enabled", nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"public_key": s.push.PublicKey(),
	})
}

func (s *Server) handleListPushSubscriptions(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	if s.push == nil {
		WriteError(w, http.StatusServiceUnavailable, "push_unavailable", "Web Push is not enabled", nil)
		return
	}
	subs, err := s.push.ListSubscriptions(r.Context(), member)
	if err != nil {
		WriteError(w, http.StatusInternalServerError, "internal_error", err.Error(), nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"subscriptions": subs,
	})
}

func (s *Server) handleCreatePushSubscription(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	if s.push == nil {
		WriteError(w, http.StatusServiceUnavailable, "push_unavailable", "Web Push is not enabled", nil)
		return
	}
	var req struct {
		Label    string `json:"label"`
		Endpoint string `json:"endpoint"`
		P256DH   string `json:"p256dh"`
		Auth     string `json:"auth"`
		Keys     *struct {
			P256DH string `json:"p256dh"`
			Auth   string `json:"auth"`
		} `json:"keys"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		WriteError(w, http.StatusBadRequest, "invalid_json", "request body must be valid JSON", nil)
		return
	}
	p256dh := strings.TrimSpace(req.P256DH)
	authKey := strings.TrimSpace(req.Auth)
	if req.Keys != nil {
		if p256dh == "" {
			p256dh = strings.TrimSpace(req.Keys.P256DH)
		}
		if authKey == "" {
			authKey = strings.TrimSpace(req.Keys.Auth)
		}
	}
	sub, err := s.push.Subscribe(r.Context(), member, push.SubscribeRequest{
		Label:    req.Label,
		Endpoint: req.Endpoint,
		P256DH:   p256dh,
		Auth:     authKey,
	})
	if err != nil {
		if errors.Is(err, push.ErrInvalidInput) {
			WriteError(w, http.StatusBadRequest, "invalid_input", err.Error(), nil)
			return
		}
		WriteError(w, http.StatusInternalServerError, "internal_error", err.Error(), nil)
		return
	}
	writeJSON(w, http.StatusCreated, sub)
}

func (s *Server) handleDeletePushSubscription(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	if s.push == nil {
		WriteError(w, http.StatusServiceUnavailable, "push_unavailable", "Web Push is not enabled", nil)
		return
	}
	if err := s.push.Unsubscribe(r.Context(), member, r.PathValue("id")); err != nil {
		if errors.Is(err, push.ErrNotFound) {
			WriteError(w, http.StatusNotFound, "not_found", "push subscription not found", nil)
			return
		}
		WriteError(w, http.StatusInternalServerError, "internal_error", err.Error(), nil)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleAddParticipants(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	var req struct {
		Members []string `json:"members"`
		Member  string   `json:"member"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		WriteError(w, http.StatusBadRequest, "invalid_json", "request body must be valid JSON", nil)
		return
	}
	members := append([]string(nil), req.Members...)
	if strings.TrimSpace(req.Member) != "" {
		members = append(members, req.Member)
	}
	conv, added, err := s.chat.AddParticipants(r.Context(), member, r.PathValue("id"), members)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		store.Conversation
		Added []string `json:"added,omitempty"`
	}{
		Conversation: conv,
		Added:        added,
	})
}

func (s *Server) handleLeaveConversation(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	if err := s.chat.LeaveConversation(r.Context(), member, r.PathValue("id")); err != nil {
		writeServiceError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleRemoveParticipant(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	conv, err := s.chat.RemoveParticipant(r.Context(), member, r.PathValue("id"), r.PathValue("member"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, conv)
}

func (s *Server) handlePresence(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	var req struct {
		StreamID           string  `json:"stream_id"`
		ConversationID     string  `json:"conversation_id"`
		Visible            bool    `json:"visible"`
		PushSubscriptionID *string `json:"push_subscription_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		WriteError(w, http.StatusBadRequest, "invalid_json", "request body must be valid JSON", nil)
		return
	}
	if strings.TrimSpace(req.StreamID) == "" {
		WriteError(w, http.StatusBadRequest, "invalid_input", "stream_id is required", nil)
		return
	}
	convID := strings.TrimSpace(req.ConversationID)
	if convID != "" {
		if _, err := s.chat.GetConversation(r.Context(), member, convID); err != nil {
			writeServiceError(w, err)
			return
		}
	}
	if err := s.hub.UpdatePresenceWithPush(req.StreamID, member, convID, req.Visible, req.PushSubscriptionID); err != nil {
		if errors.Is(err, events.ErrStreamNotFound) {
			WriteError(w, http.StatusNotFound, "not_found", "active stream not found", nil)
			return
		}
		WriteError(w, http.StatusInternalServerError, "internal_error", err.Error(), nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"stream_id":       req.StreamID,
		"conversation_id": convID,
		"visible":         req.Visible,
		"members":         s.hub.PresentMembers(convID),
	})
}

func (s *Server) handleUploadAttachment(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}

	maxBytes := s.chat.AttachmentMaxBytes()
	ct := strings.TrimSpace(r.Header.Get("Content-Type"))
	mediaType, _, _ := mime.ParseMediaType(ct)

	var (
		src          io.Reader = r.Body
		declaredMIME           = ct
	)

	if strings.EqualFold(mediaType, "multipart/form-data") {
		mr, err := r.MultipartReader()
		if err != nil {
			WriteError(w, http.StatusBadRequest, "invalid_input", "invalid multipart/form-data upload", nil)
			return
		}
		var foundPart io.ReadCloser
		for {
			part, err := mr.NextPart()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				WriteError(w, http.StatusBadRequest, "invalid_input", "failed to read multipart upload", nil)
				return
			}
			if part.FormName() == "file" {
				foundPart = part
				declaredMIME = part.Header.Get("Content-Type")
				break
			}
			_ = part.Close()
		}
		if foundPart == nil {
			WriteError(w, http.StatusBadRequest, "invalid_input", "multipart upload must include a file field", nil)
			return
		}
		defer foundPart.Close()
		src = foundPart
	}

	att, err := s.chat.SaveAttachment(r.Context(), member, declaredMIME, src)
	if err != nil {
		if errors.Is(err, chat.ErrAttachmentTooLarge) {
			WriteError(w, http.StatusRequestEntityTooLarge, "attachment_too_large", err.Error(), map[string]any{
				"max_bytes": maxBytes,
			})
			return
		}
		writeServiceError(w, err)
		return
	}

	writeJSON(w, http.StatusCreated, map[string]any{
		"id":         att.ID,
		"mime_type":  att.MimeType,
		"size_bytes": att.SizeBytes,
	})
}

func (s *Server) handleGetAttachment(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}

	att, err := s.chat.GetConversationAttachment(r.Context(), member, r.PathValue("id"), r.PathValue("att_id"))
	if err != nil {
		writeServiceError(w, err)
		return
	}

	f, err := os.Open(att.StoragePath)
	if err != nil {
		if os.IsNotExist(err) {
			WriteError(w, http.StatusNotFound, "not_found", "attachment file not found", nil)
			return
		}
		WriteError(w, http.StatusInternalServerError, "internal_error", err.Error(), nil)
		return
	}
	defer f.Close()

	var modTime time.Time
	if info, err := f.Stat(); err == nil {
		modTime = info.ModTime()
	}

	w.Header().Set("Content-Type", att.MimeType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	w.Header().Set("ETag", fmt.Sprintf("%q", att.ID))
	http.ServeContent(w, r, att.ID, modTime, f)
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	p, ok := s.requirePrincipal(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	convID := strings.TrimSpace(q.Get("conversation_id"))
	mode := q.Get("mode")

	var sub *events.Subscription
	if p.Kind == auth.PrincipalBridge {
		if convID != "" {
			if _, err := s.chat.GetBridgeConversation(r.Context(), p.Platform, convID); err != nil {
				writeServiceError(w, err)
				return
			}
		}
		sub = s.hub.Subscribe(r.Context(), "", events.SubscribeOptions{
			ConversationID: convID,
			Platform:       p.Platform,
			Mode:           "final",
			LastEventID:    r.Header.Get("Last-Event-ID"),
		})
	} else {
		if convID != "" {
			if _, err := s.chat.GetConversation(r.Context(), p.MemberID, convID); err != nil {
				writeServiceError(w, err)
				return
			}
		}
		visible := parseVisibleParam(q.Get("visible"), convID != "")
		sub = s.hub.Subscribe(r.Context(), p.MemberID, events.SubscribeOptions{
			ConversationID:         convID,
			PresenceConversationID: convID,
			PushSubscriptionID:     strings.TrimSpace(q.Get("push_subscription_id")),
			Visible:                visible,
			Mode:                   mode,
			LastEventID:            r.Header.Get("Last-Event-ID"),
		})
	}
	defer sub.Close()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")

	rc := http.NewResponseController(w)
	writeSSEJSON(w, rc, "", events.TypeConnected, map[string]any{
		"stream_id": sub.StreamID,
	})

	keepalive := time.NewTicker(25 * time.Second)
	defer keepalive.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-keepalive.C:
			_, _ = fmt.Fprint(w, ": keepalive\n\n")
			_ = rc.Flush()
		case evt, ok := <-sub.Events:
			if !ok {
				return
			}
			writeSSEJSON(w, rc, evt.ID, evt.Type, map[string]any{
				"conversation_id": evt.ConversationID,
				"data":            evt.Data,
			})
		}
	}
}

func parseVisibleParam(raw string, defaultVal bool) bool {
	v := strings.ToLower(strings.TrimSpace(raw))
	switch v {
	case "1", "true", "yes":
		return true
	case "0", "false", "no":
		return false
	default:
		return defaultVal
	}
}

func writeSSEJSON(w http.ResponseWriter, rc *http.ResponseController, id, eventType string, payload any) {
	b, err := json.Marshal(payload)
	if err != nil {
		return
	}
	if id != "" {
		_, _ = fmt.Fprintf(w, "id: %s\n", id)
	}
	_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", eventType, b)
	_ = rc.Flush()
}

func WriteError(w http.ResponseWriter, status int, code, message string, details map[string]any) {
	if details == nil {
		details = map[string]any{}
	}
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"code":    code,
			"message": message,
			"details": details,
		},
	})
}

func writeServiceError(w http.ResponseWriter, err error) {
	var linkConflict chat.ChannelAlreadyLinkedError
	var visionErr chat.ModelLacksVisionError
	switch {
	case errors.Is(err, models.ErrSharedModelBusy):
		WriteError(w, http.StatusConflict, "shared_model_busy", models.ErrSharedModelBusy.Error(), nil)
	case errors.As(err, &visionErr):
		WriteError(w, http.StatusConflict, "model_lacks_vision", visionErr.Error(), map[string]any{
			"active_model":        visionErr.ActiveModel,
			"active_display_name": visionErr.ActiveDisplayName,
			"vision_models":       visionErr.VisionModels,
		})
	case errors.Is(err, models.ErrUnknownModel):
		WriteError(w, http.StatusBadRequest, "unknown_model", err.Error(), nil)
	case errors.Is(err, models.ErrSwitchFailed):
		WriteError(w, http.StatusBadGateway, "shared_model_switch_failed", err.Error(), nil)
	case errors.As(err, &linkConflict):
		WriteError(w, http.StatusConflict, "channel_already_linked", linkConflict.Error(), map[string]any{
			"conversation_id": linkConflict.ConversationID,
		})
	case errors.Is(err, chat.ErrNotFound):
		WriteError(w, http.StatusNotFound, "not_found", err.Error(), nil)
	case errors.Is(err, chat.ErrForbidden):
		WriteError(w, http.StatusForbidden, "forbidden", err.Error(), nil)
	case errors.Is(err, chat.ErrConflict):
		WriteError(w, http.StatusConflict, "conflict", err.Error(), nil)
	case errors.Is(err, chat.ErrUnknownCommand):
		WriteError(w, http.StatusBadRequest, "unknown_command", err.Error(), nil)
	case errors.Is(err, chat.ErrInvalidInput):
		WriteError(w, http.StatusBadRequest, "invalid_input", err.Error(), nil)
	default:
		WriteError(w, http.StatusInternalServerError, "internal_error", err.Error(), nil)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
