package httpapi

import (
	"encoding/json"
	"net/http"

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
