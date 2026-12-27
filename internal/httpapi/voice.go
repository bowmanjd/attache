package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/bowmanjd/attache/internal/auth"
	"github.com/bowmanjd/attache/internal/voice"
)

func (s *Server) registerVoiceRoutes(mux *http.ServeMux) {
	if s.auth == nil {
		return
	}
	wrap := s.auth.RequireVoice
	mux.Handle("POST /api/v1/voice/ask", wrap(http.HandlerFunc(s.handleVoiceAsk)))
	mux.Handle("GET /api/v1/voice/tasks", wrap(http.HandlerFunc(s.handleVoiceListTasks)))
	mux.Handle("GET /api/v1/voice/tasks/{id}", wrap(http.HandlerFunc(s.handleVoiceGetTask)))
	mux.Handle("POST /api/v1/voice/model", wrap(http.HandlerFunc(s.handleVoiceSetModel)))
	mux.Handle("GET /api/v1/voice/status", wrap(http.HandlerFunc(s.handleVoiceStatus)))
	mux.Handle("POST /api/v1/voice/stop", wrap(http.HandlerFunc(s.handleVoiceStop)))
	mux.Handle("GET /v1/models", wrap(http.HandlerFunc(s.handleOpenAIModels)))
	mux.Handle("POST /v1/chat/completions", wrap(http.HandlerFunc(s.handleOpenAIChatCompletions)))
}

func (s *Server) requireVoiceService(w http.ResponseWriter, r *http.Request) (string, bool) {
	p, ok := auth.PrincipalFromContext(r.Context())
	if !ok || p.Kind != auth.PrincipalVoice {
		WriteError(w, http.StatusUnauthorized, "unauthorized", "valid Home Assistant voice bearer token required", nil)
		return "", false
	}
	if s.voice == nil {
		WriteError(w, http.StatusServiceUnavailable, "voice_unavailable", "voice delegation service is not enabled", nil)
		return "", false
	}
	speaker := p.Speaker
	if speaker == "" {
		speaker = "household"
	}
	return speaker, true
}

func (s *Server) handleVoiceAsk(w http.ResponseWriter, r *http.Request) {
	speaker, ok := s.requireVoiceService(w, r)
	if !ok {
		return
	}
	var req voice.AskRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		WriteError(w, http.StatusBadRequest, "invalid_json", "request body must be valid JSON", nil)
		return
	}
	resp, err := s.voice.Ask(r.Context(), speaker, req)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleVoiceListTasks(w http.ResponseWriter, r *http.Request) {
	speaker, ok := s.requireVoiceService(w, r)
	if !ok {
		return
	}
	resp, err := s.voice.ListTasks(r.Context(), speaker)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleVoiceGetTask(w http.ResponseWriter, r *http.Request) {
	speaker, ok := s.requireVoiceService(w, r)
	if !ok {
		return
	}
	task, err := s.voice.GetTask(r.Context(), speaker, r.PathValue("id"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, task)
}

func (s *Server) handleVoiceSetModel(w http.ResponseWriter, r *http.Request) {
	speaker, ok := s.requireVoiceService(w, r)
	if !ok {
		return
	}
	var req voice.ModelRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		WriteError(w, http.StatusBadRequest, "invalid_json", "request body must be valid JSON", nil)
		return
	}
	resp, err := s.voice.SetModel(r.Context(), speaker, req)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleVoiceStop(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireVoiceService(w, r); !ok {
		return
	}
	var req voice.StopRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		WriteError(w, http.StatusBadRequest, "invalid_json", "request body must be valid JSON", nil)
		return
	}
	writeJSON(w, http.StatusOK, s.voice.StopLive(req))
}

func (s *Server) handleVoiceStatus(w http.ResponseWriter, r *http.Request) {
	speaker, ok := s.requireVoiceService(w, r)
	if !ok {
		return
	}
	resp, err := s.voice.Status(r.Context(), speaker)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleOpenAIModels(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireVoiceService(w, r); !ok {
		return
	}
	writeJSON(w, http.StatusOK, s.voice.OpenAIModels())
}

func (s *Server) handleOpenAIChatCompletions(w http.ResponseWriter, r *http.Request) {
	speaker, ok := s.requireVoiceService(w, r)
	if !ok {
		return
	}

	var req voice.ChatCompletionsRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		WriteError(w, http.StatusBadRequest, "invalid_json", "request body must be valid JSON", nil)
		return
	}

	userText, meta, err := voice.ParseLiveRequestMessages(req.Messages)
	if err != nil {
		writeServiceError(w, err)
		return
	}

	haConvID := strings.TrimSpace(r.Header.Get("X-HA-Conversation-Id"))
	if haConvID == "" && req.Metadata != nil {
		if sid, ok := req.Metadata["session_id"].(string); ok {
			haConvID = strings.TrimSpace(sid)
		}
	}
	if haConvID == "" {
		haConvID = strings.TrimSpace(req.User)
	}

	retryCount := 0
	if rawRetry := strings.TrimSpace(r.Header.Get("x-stainless-retry-count")); rawRetry != "" {
		if n, perr := strconv.Atoi(rawRetry); perr == nil && n > 0 {
			retryCount = n
		}
	}

	streaming := req.Stream != nil && *req.Stream
	liveReq := voice.LiveChatRequest{
		Speaker:          speaker,
		HAConversationID: haConvID,
		RetryCount:       retryCount,
		UserText:         userText,
		Meta:             meta,
	}

	if !streaming {
		var full strings.Builder
		outcome, err := s.voice.StreamLiveChat(r.Context(), liveReq, func(chunk string) error {
			full.WriteString(chunk)
			return nil
		})
		if err != nil {
			writeServiceError(w, err)
			return
		}
		if outcome.ClientDropped {
			return
		}
		completionID := outcome.CompletionID
		if completionID == "" {
			completionID = "chatcmpl-attache"
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"id":      completionID,
			"object":  "chat.completion",
			"created": time.Now().Unix(),
			"model":   voice.VirtualVoiceModelID,
			"choices": []map[string]any{
				{
					"index": 0,
					"message": map[string]any{
						"role":    "assistant",
						"content": full.String(),
					},
					"finish_reason": "stop",
				},
			},
		})
		return
	}

	flusher, _ := w.(http.Flusher)
	created := time.Now().Unix()
	completionID := fmt.Sprintf("chatcmpl-%d", time.Now().UnixNano())
	headersSent := false
	sentFirstDelta := false

	ensureSSE := func() {
		if headersSent {
			return
		}
		headersSent = true
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)
		if flusher != nil {
			flusher.Flush()
		}
	}

	writeSSEChunk := func(delta map[string]any, finishReason any) error {
		ensureSSE()
		payload := map[string]any{
			"id":      completionID,
			"object":  "chat.completion.chunk",
			"created": created,
			"model":   voice.VirtualVoiceModelID,
			"choices": []map[string]any{
				{
					"index":         0,
					"delta":         delta,
					"finish_reason": finishReason,
				},
			},
		}
		b, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
			return err
		}
		if flusher != nil {
			flusher.Flush()
		}
		return nil
	}

	outcome, err := s.voice.StreamLiveChat(r.Context(), liveReq, func(chunk string) error {
		delta := map[string]any{"content": chunk}
		if !sentFirstDelta {
			delta["role"] = "assistant"
			sentFirstDelta = true
		}
		return writeSSEChunk(delta, nil)
	})
	if err != nil {
		if !headersSent {
			writeServiceError(w, err)
			return
		}
		_ = writeSSEChunk(map[string]any{"content": err.Error()}, nil)
		_ = writeSSEChunk(map[string]any{}, "stop")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		return
	}
	if outcome.ClientDropped {
		return
	}
	if outcome.CompletionID != "" && !headersSent {
		completionID = outcome.CompletionID
	}
	_ = writeSSEChunk(map[string]any{}, "stop")
	_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	if flusher != nil {
		flusher.Flush()
	}
}
