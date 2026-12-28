package httpapi

import (
	"context"
	"encoding/json"
	"io"
	"net/http"

	"github.com/bowmanjd/attache/internal/agent"
	"github.com/bowmanjd/attache/internal/history"
)

func (s *Server) registerHistoryRoutes(mux *http.ServeMux) {
	s.RegisterAgentRoute(mux, "POST /internal/agent/history/search", historyHandler(s, (*history.Service).Search))
	s.RegisterAgentRoute(mux, "POST /internal/agent/history/read", historyHandler(s, (*history.Service).Read))
}

// historyHandler answers in plain text, which is easier for a model to read than JSON.
func historyHandler[Req any](s *Server, call func(*history.Service, context.Context, agent.CallbackScope, Req) (string, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scope, ok := AgentScopeFromContext(r.Context())
		if !ok {
			WriteError(w, http.StatusUnauthorized, "unauthorized", "missing agent callback scope", nil)
			return
		}
		if s.history == nil {
			WriteError(w, http.StatusServiceUnavailable, "history_unavailable", "conversation history is not enabled", nil)
			return
		}
		var req Req
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			WriteError(w, http.StatusBadRequest, "invalid_json", "request body must be valid JSON", nil)
			return
		}
		text, err := call(s.history, r.Context(), scope, req)
		if err != nil {
			writeServiceError(w, err)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, text)
	}
}
