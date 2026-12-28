package httpapi

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"strings"

	"github.com/bowmanjd/attache/internal/agent"
	"github.com/bowmanjd/attache/internal/chat"
	"github.com/bowmanjd/attache/internal/voice"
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
	s.RegisterAgentRoute(mux, "GET /internal/agent/bootstrap", s.handleAgentBootstrap)
	s.RegisterAgentRoute(mux, "POST /internal/agent/switch-model", s.handleAgentSwitchModel)
	s.RegisterAgentRoute(mux, "POST /internal/agent/voice/return-to-home", s.handleAgentVoiceReturnToHome)
	s.RegisterAgentRoute(mux, "POST /internal/agent/voice/end-conversation", s.handleAgentVoiceEndConversation)
	s.RegisterAgentRoute(mux, "POST /internal/agent/voice/identify-speaker", s.handleAgentVoiceIdentifySpeaker)
	s.registerResearchRoutes(mux)
	s.registerHistoryRoutes(mux)
}

func (s *Server) handleAgentBootstrap(w http.ResponseWriter, r *http.Request) {
	scope, ok := AgentScopeFromContext(r.Context())
	if !ok {
		WriteError(w, http.StatusUnauthorized, "unauthorized", "missing agent callback scope", nil)
		return
	}
	payload := s.chat.BootstrapForAgent(r.Context(), scope)
	writeJSON(w, http.StatusOK, payload)
}

func (s *Server) handleAgentSwitchModel(w http.ResponseWriter, r *http.Request) {
	scope, ok := AgentScopeFromContext(r.Context())
	if !ok {
		WriteError(w, http.StatusUnauthorized, "unauthorized", "missing agent callback scope", nil)
		return
	}
	var req chat.AgentSwitchModelRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		WriteError(w, http.StatusBadRequest, "invalid_json", "request body must be valid JSON", nil)
		return
	}
	res, err := s.chat.SwitchModelForAgent(r.Context(), scope, req)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	if res.Delayed && scope.Origin == "voice_live" && s.voice != nil {
		s.voice.WatchSharedSwitchAnnouncement(scope.VoiceSatelliteID, res.Model, res.DisplayName)
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleAgentVoiceReturnToHome(w http.ResponseWriter, r *http.Request) {
	scope, ok := AgentScopeFromContext(r.Context())
	if !ok {
		WriteError(w, http.StatusUnauthorized, "unauthorized", "missing agent callback scope", nil)
		return
	}
	if s.voice == nil {
		WriteError(w, http.StatusServiceUnavailable, "voice_unavailable", "voice service is not enabled", nil)
		return
	}
	res, err := s.voice.ReturnToHome(r.Context(), scope)
	if err != nil {
		WriteError(w, http.StatusBadGateway, "home_assistant_error", err.Error(), nil)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleAgentVoiceEndConversation(w http.ResponseWriter, r *http.Request) {
	scope, ok := AgentScopeFromContext(r.Context())
	if !ok {
		WriteError(w, http.StatusUnauthorized, "unauthorized", "missing agent callback scope", nil)
		return
	}
	if s.voice == nil {
		WriteError(w, http.StatusServiceUnavailable, "voice_unavailable", "voice service is not enabled", nil)
		return
	}
	writeJSON(w, http.StatusOK, s.voice.EndConversation(scope))
}

func (s *Server) handleAgentVoiceIdentifySpeaker(w http.ResponseWriter, r *http.Request) {
	scope, ok := AgentScopeFromContext(r.Context())
	if !ok {
		WriteError(w, http.StatusUnauthorized, "unauthorized", "missing agent callback scope", nil)
		return
	}
	if s.voice == nil {
		WriteError(w, http.StatusServiceUnavailable, "voice_unavailable", "voice service is not enabled", nil)
		return
	}
	var req voice.IdentifySpeakerRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		WriteError(w, http.StatusBadRequest, "invalid_json", "request body must be valid JSON", nil)
		return
	}
	res, cleanupFn, err := s.voice.IdentifySpeaker(r.Context(), scope, req)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
	// Run old-turn abort and optional stub deletion after writing the HTTP response
	// so the old pi process unblocks from its tool HTTP fetch before receiving abort.
	if cleanupFn != nil {
		cleanupFn()
	}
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
