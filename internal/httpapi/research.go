package httpapi

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/bowmanjd/attache/internal/agent"
	"github.com/bowmanjd/attache/internal/research"
)

func (s *Server) registerResearchRoutes(mux *http.ServeMux) {
	s.RegisterAgentRoute(mux, "POST /internal/agent/research/start", researchHandler(s, (*research.Service).Start))
	s.RegisterAgentRoute(mux, "POST /internal/agent/research/check", researchHandler(s, (*research.Service).Check))
	s.RegisterAgentRoute(mux, "POST /internal/agent/research/cancel", researchHandler(s, (*research.Service).Cancel))
}

func researchHandler[Req, Res any](s *Server, call func(*research.Service, context.Context, agent.CallbackScope, Req) (Res, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scope, ok := AgentScopeFromContext(r.Context())
		if !ok {
			WriteError(w, http.StatusUnauthorized, "unauthorized", "missing agent callback scope", nil)
			return
		}
		if s.research == nil {
			WriteError(w, http.StatusServiceUnavailable, "research_unavailable", "research is not enabled", nil)
			return
		}
		var req Req
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			WriteError(w, http.StatusBadRequest, "invalid_json", "request body must be valid JSON", nil)
			return
		}
		res, err := call(s.research, r.Context(), scope, req)
		if err != nil {
			writeServiceError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	}
}
