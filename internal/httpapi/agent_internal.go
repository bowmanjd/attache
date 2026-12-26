package httpapi

import (
	"context"
	"net"
	"net/http"
	"strings"

	"github.com/bowmanjd/attache/internal/agent"
)

const agentScopeContextKey contextKey = "attache_agent_scope"

// AgentCallbackTracker validates per-process ephemeral agent tokens and tracks
// in-flight internal callback count so idle shutdown waits for callbacks to finish.
type AgentCallbackTracker interface {
	BeginCallback(token string) (agent.CallbackScope, error)
	EndCallback(token string)
}

func WithAgentScope(ctx context.Context, scope agent.CallbackScope) context.Context {
	return context.WithValue(ctx, agentScopeContextKey, scope)
}

func AgentScopeFromContext(ctx context.Context) (agent.CallbackScope, bool) {
	scope, ok := ctx.Value(agentScopeContextKey).(agent.CallbackScope)
	return scope, ok && scope.ConversationID != ""
}

// AgentMiddleware enforces loopback RemoteAddr and ephemeral ATTACHE_AGENT_TOKEN
// bearer authentication on /internal/agent/... routes, tracking in-flight callbacks.
func (s *Server) AgentMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isLoopbackRemoteAddr(r.RemoteAddr) {
			WriteError(w, http.StatusForbidden, "loopback_required",
				"internal agent endpoints require a loopback connection", nil)
			return
		}
		if s.agentCallbacks == nil {
			WriteError(w, http.StatusUnauthorized, "unauthorized", "agent callbacks are not enabled", nil)
			return
		}

		token, ok := parseBearerToken(r.Header.Get("Authorization"))
		if !ok {
			WriteError(w, http.StatusUnauthorized, "unauthorized", "missing or malformed bearer token", nil)
			return
		}

		scope, err := s.agentCallbacks.BeginCallback(token)
		if err != nil {
			WriteError(w, http.StatusUnauthorized, "unauthorized", "invalid agent callback token", nil)
			return
		}
		defer s.agentCallbacks.EndCallback(token)

		next.ServeHTTP(w, r.WithContext(WithAgentScope(r.Context(), scope)))
	})
}

// RegisterAgentRoute registers an authenticated loopback /internal/agent/... handler.
func (s *Server) RegisterAgentRoute(mux *http.ServeMux, pattern string, handler http.HandlerFunc) {
	mux.Handle(pattern, s.AgentMiddleware(handler))
}

func (s *Server) registerInternalAgentRoutes(mux *http.ServeMux) {
	s.RegisterAgentRoute(mux, "GET /internal/agent/health", s.handleAgentHealth)
	s.RegisterAgentRoute(mux, "GET /internal/agent/context", s.handleAgentContext)
}

func (s *Server) handleAgentHealth(w http.ResponseWriter, r *http.Request) {
	scope, ok := AgentScopeFromContext(r.Context())
	if !ok {
		WriteError(w, http.StatusUnauthorized, "unauthorized", "missing agent callback scope", nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":              true,
		"conversation_id": scope.ConversationID,
	})
}

func (s *Server) handleAgentContext(w http.ResponseWriter, r *http.Request) {
	scope, ok := AgentScopeFromContext(r.Context())
	if !ok {
		WriteError(w, http.StatusUnauthorized, "unauthorized", "missing agent callback scope", nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":              true,
		"conversation_id": scope.ConversationID,
		"owner":           scope.Owner,
		"browser_profile": scope.BrowserProfile,
		"origin":          scope.Origin,
		"satellite_id":    scope.VoiceSatelliteID,
	})
}

func isLoopbackRemoteAddr(remoteAddr string) bool {
	host := strings.TrimSpace(remoteAddr)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func parseBearerToken(authHeader string) (string, bool) {
	parts := strings.SplitN(strings.TrimSpace(authHeader), " ", 2)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return "", false
	}
	tok := strings.TrimSpace(parts[1])
	return tok, tok != ""
}
