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

	"github.com/bowmanjd/attache/internal/chat"
	"github.com/bowmanjd/attache/internal/events"
	"github.com/bowmanjd/attache/internal/store"
)

type contextKey string

const memberContextKey contextKey = "attache_member"

func WithMember(ctx context.Context, memberID string) context.Context {
	return context.WithValue(ctx, memberContextKey, memberID)
}

func MemberFromContext(ctx context.Context) (string, bool) {
	v, ok := ctx.Value(memberContextKey).(string)
	return v, ok && v != ""
}

type Options struct {
	DevMember      string
	Chat           *chat.Service
	Hub            *events.Hub
	AgentCallbacks AgentCallbackTracker
}

type Server struct {
	devMember      string
	chat           *chat.Service
	hub            *events.Hub
	agentCallbacks AgentCallbackTracker
}

func New(opts Options) *Server {
	return &Server{
		devMember:      strings.TrimSpace(opts.DevMember),
		chat:           opts.Chat,
		hub:            opts.Hub,
		agentCallbacks: opts.AgentCallbacks,
	}
}

// Wrap applies dev-member authentication and proxy-header rejection around the root handler.
func (s *Server) Wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.devMember != "" {
			if hdr, bad := hasForbiddenProxyHeader(r.Header); bad {
				WriteError(w, http.StatusForbidden, "proxy_headers_forbidden",
					fmt.Sprintf("proxy forwarding header %q is rejected in --dev-member mode", hdr), nil)
				return
			}
			r = r.WithContext(WithMember(r.Context(), s.devMember))
		}
		next.ServeHTTP(w, r)
	})
}

func hasForbiddenProxyHeader(h http.Header) (string, bool) {
	for k := range h {
		lower := strings.ToLower(k)
		switch lower {
		case "forwarded", "x-forwarded-for", "x-forwarded-host", "x-forwarded-proto", "x-real-ip":
			return k, true
		}
		if strings.HasPrefix(lower, "x-authentik-") {
			return k, true
		}
	}
	return "", false
}

func (s *Server) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/me", s.handleMe)
	mux.HandleFunc("GET /api/v1/conversations", s.handleListConversations)
	mux.HandleFunc("POST /api/v1/conversations", s.handleCreateConversation)
	mux.HandleFunc("GET /api/v1/conversations/{id}", s.handleGetConversation)
	mux.HandleFunc("PATCH /api/v1/conversations/{id}", s.handlePatchConversation)
	mux.HandleFunc("DELETE /api/v1/conversations/{id}", s.handleDeleteConversation)
	mux.HandleFunc("GET /api/v1/conversations/{id}/messages", s.handleListMessages)
	mux.HandleFunc("GET /api/v1/conversations/{id}/messages/{msg_id}/steps", s.handleMessageSteps)
	mux.HandleFunc("POST /api/v1/conversations/{id}/messages", s.handleCreateMessage)
	mux.HandleFunc("POST /api/v1/conversations/{id}/abort", s.handleAbort)
	mux.HandleFunc("POST /api/v1/conversations/{id}/compact", s.handleCompact)
	mux.HandleFunc("POST /api/v1/attachments", s.handleUploadAttachment)
	mux.HandleFunc("GET /api/v1/conversations/{id}/attachments/{att_id}", s.handleGetAttachment)
	mux.HandleFunc("GET /api/v1/events", s.handleEvents)
	s.registerInternalAgentRoutes(mux)
}

func (s *Server) requireMember(w http.ResponseWriter, r *http.Request) (string, bool) {
	member, ok := MemberFromContext(r.Context())
	if !ok {
		WriteError(w, http.StatusUnauthorized, "unauthorized", "authentication required", nil)
		return "", false
	}
	return member, true
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"member": member,
	})
}

func (s *Server) handleListConversations(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	convs, err := s.chat.ListConversations(r.Context(), member, store.ConversationListOptions{
		Query:    q.Get("q"),
		Archived: q.Get("archived"),
		Limit:    limit,
	})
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
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	var req struct {
		Title  string `json:"title"`
		Origin string `json:"origin"`
	}
	if r.Body != nil && r.ContentLength != 0 {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			WriteError(w, http.StatusBadRequest, "invalid_json", "request body must be valid JSON", nil)
			return
		}
	}
	origin := req.Origin
	if origin == "" {
		origin = "api"
	}
	conv, err := s.chat.CreateConversation(r.Context(), member, req.Title, origin)
	if err != nil {
		WriteError(w, http.StatusInternalServerError, "internal_error", err.Error(), nil)
		return
	}
	writeJSON(w, http.StatusCreated, conv)
}

func (s *Server) handleGetConversation(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	conv, err := s.chat.GetConversation(r.Context(), member, r.PathValue("id"))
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
		Title    *string `json:"title"`
		Archived *bool   `json:"archived"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		WriteError(w, http.StatusBadRequest, "invalid_json", "request body must be valid JSON", nil)
		return
	}
	conv, err := s.chat.UpdateConversation(r.Context(), member, r.PathValue("id"), req.Title, req.Archived)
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
	member, ok := s.requireMember(w, r)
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

	page, err := s.chat.ListMessagesPage(r.Context(), member, r.PathValue("id"), store.MessageListOptions{
		BeforeID: before,
		AfterID:  after,
		Limit:    limit,
	})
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

func (s *Server) handleCreateMessage(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	var req struct {
		Body          string   `json:"body"`
		AttachmentIDs []string `json:"attachment_ids"`
		Delivery      string   `json:"delivery"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		WriteError(w, http.StatusBadRequest, "invalid_json", "request body must be valid JSON", nil)
		return
	}

	res, err := s.chat.SendMessage(r.Context(), member, r.PathValue("id"), chat.SendMessageRequest{
		Body:          req.Body,
		AttachmentIDs: req.AttachmentIDs,
		Origin:        "api",
		Delivery:      req.Delivery,
	})
	if err != nil {
		writeServiceError(w, err)
		return
	}
	status := http.StatusCreated
	if res.Action == "compacted" || res.Action == "model" {
		status = http.StatusOK
	}
	writeJSON(w, status, res)
}

func (s *Server) handleAbort(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	if err := s.chat.Abort(r.Context(), member, r.PathValue("id")); err != nil {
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
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	convID := strings.TrimSpace(q.Get("conversation_id"))
	if convID != "" {
		if _, err := s.chat.GetConversation(r.Context(), member, convID); err != nil {
			writeServiceError(w, err)
			return
		}
	}

	sub := s.hub.Subscribe(r.Context(), member, events.SubscribeOptions{
		ConversationID: convID,
		Mode:           q.Get("mode"),
		LastEventID:    r.Header.Get("Last-Event-ID"),
	})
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
	switch {
	case errors.Is(err, chat.ErrNotFound):
		WriteError(w, http.StatusNotFound, "not_found", err.Error(), nil)
	case errors.Is(err, chat.ErrForbidden):
		WriteError(w, http.StatusForbidden, "forbidden", err.Error(), nil)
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
