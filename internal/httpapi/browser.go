package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/bowmanjd/attache/internal/agent"
	"github.com/bowmanjd/attache/internal/browser"
	"github.com/bowmanjd/attache/internal/chat"
)

func (s *Server) registerBrowserRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/browser/{profile}/status", s.handleBrowserStatus)
	mux.HandleFunc("POST /api/v1/browser/{profile}/drive", s.handleBrowserDrive)
	mux.HandleFunc("POST /api/v1/browser/{profile}/hand-back", s.handleBrowserHandBack)
	mux.HandleFunc("GET /ws/browser/{profile}", s.handleBrowserWS)

	s.RegisterAgentRoute(mux, "POST /internal/agent/browser/navigate", s.handleAgentBrowserNavigate)
	s.RegisterAgentRoute(mux, "POST /internal/agent/browser/snapshot", s.handleAgentBrowserSnapshot)
	s.RegisterAgentRoute(mux, "POST /internal/agent/browser/click", s.handleAgentBrowserClick)
	s.RegisterAgentRoute(mux, "POST /internal/agent/browser/type", s.handleAgentBrowserType)
	s.RegisterAgentRoute(mux, "POST /internal/agent/browser/press", s.handleAgentBrowserPress)
	s.RegisterAgentRoute(mux, "POST /internal/agent/browser/select", s.handleAgentBrowserSelect)
	s.RegisterAgentRoute(mux, "POST /internal/agent/browser/scroll", s.handleAgentBrowserScroll)
	s.RegisterAgentRoute(mux, "POST /internal/agent/browser/back", s.handleAgentBrowserBack)
	s.RegisterAgentRoute(mux, "POST /internal/agent/browser/wait", s.handleAgentBrowserWait)
	s.RegisterAgentRoute(mux, "POST /internal/agent/browser/screenshot", s.handleAgentBrowserScreenshot)
	s.RegisterAgentRoute(mux, "POST /internal/agent/browser/tabs", s.handleAgentBrowserTabs)
	s.RegisterAgentRoute(mux, "POST /internal/agent/browser/request-help", s.handleAgentBrowserRequestHelp)
}

func (s *Server) requireBrowserEnabled(w http.ResponseWriter) bool {
	if s.browser == nil || !s.browser.Enabled() {
		WriteError(w, http.StatusNotFound, "browser_not_configured", "Browser Profiles are not configured.", nil)
		return false
	}
	return true
}

func (s *Server) authorizeProfileAccess(w http.ResponseWriter, r *http.Request, member, profile, conversationID string) bool {
	if !s.browser.HasProfile(profile) {
		WriteError(w, http.StatusNotFound, "not_found", "browser profile not found", nil)
		return false
	}
	allowed, err := s.chat.CanAccessBrowserProfile(r.Context(), member, profile, conversationID)
	if err != nil {
		writeServiceError(w, err)
		return false
	}
	if !allowed {
		WriteError(w, http.StatusForbidden, "forbidden", "you do not have access to this Browser Profile", nil)
		return false
	}
	return true
}

func (s *Server) handleBrowserStatus(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	if !s.requireBrowserEnabled(w) {
		return
	}
	profile := strings.TrimSpace(r.PathValue("profile"))
	convID := strings.TrimSpace(r.URL.Query().Get("conversation_id"))
	if !s.authorizeProfileAccess(w, r, member, profile, convID) {
		return
	}
	st, err := s.browser.Status(profile)
	if err != nil {
		writeBrowserError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handleBrowserDrive(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	if !s.requireBrowserEnabled(w) {
		return
	}
	profile := strings.TrimSpace(r.PathValue("profile"))
	var req struct {
		ConversationID string `json:"conversation_id"`
	}
	if err := decodeOptionalJSON(r, &req); err != nil {
		WriteError(w, http.StatusBadRequest, "invalid_json", "request body must be valid JSON", nil)
		return
	}
	if !s.authorizeProfileAccess(w, r, member, profile, req.ConversationID) {
		return
	}
	st, err := s.browser.StartDriving(r.Context(), profile, member, req.ConversationID)
	if err != nil {
		writeBrowserError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handleBrowserHandBack(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	if !s.requireBrowserEnabled(w) {
		return
	}
	profile := strings.TrimSpace(r.PathValue("profile"))
	var req struct {
		ConversationID string `json:"conversation_id"`
		Note           string `json:"note"`
	}
	if err := decodeOptionalJSON(r, &req); err != nil {
		WriteError(w, http.StatusBadRequest, "invalid_json", "request body must be valid JSON", nil)
		return
	}
	if !s.authorizeProfileAccess(w, r, member, profile, req.ConversationID) {
		return
	}
	st, err := s.browser.HandBack(r.Context(), profile, member, req.ConversationID, req.Note)
	if err != nil {
		writeBrowserError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handleBrowserWS(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	if !s.requireBrowserEnabled(w) {
		return
	}
	profile := strings.TrimSpace(r.PathValue("profile"))
	convID := strings.TrimSpace(r.URL.Query().Get("conversation_id"))
	if !s.authorizeProfileAccess(w, r, member, profile, convID) {
		return
	}
	if err := s.browser.ServeVNC(w, r, profile, member); err != nil {
		writeBrowserError(w, err)
	}
}

func (s *Server) requireAgentBrowserScope(w http.ResponseWriter, r *http.Request) (agent.CallbackScope, bool) {
	scope, ok := AgentScopeFromContext(r.Context())
	if !ok {
		WriteError(w, http.StatusUnauthorized, "unauthorized", "missing agent callback scope", nil)
		return agent.CallbackScope{}, false
	}
	if !s.requireBrowserEnabled(w) {
		return agent.CallbackScope{}, false
	}
	return scope, true
}

func (s *Server) handleAgentBrowserNavigate(w http.ResponseWriter, r *http.Request) {
	scope, ok := s.requireAgentBrowserScope(w, r)
	if !ok {
		return
	}
	var req browser.NavigateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		WriteError(w, http.StatusBadRequest, "invalid_json", "request body must be valid JSON", nil)
		return
	}
	res, err := s.browser.Navigate(r.Context(), scope, req)
	if err != nil {
		writeBrowserError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleAgentBrowserSnapshot(w http.ResponseWriter, r *http.Request) {
	scope, ok := s.requireAgentBrowserScope(w, r)
	if !ok {
		return
	}
	var req browser.SnapshotRequest
	if err := decodeOptionalJSON(r, &req); err != nil {
		WriteError(w, http.StatusBadRequest, "invalid_json", "request body must be valid JSON", nil)
		return
	}
	res, err := s.browser.Snapshot(r.Context(), scope, req)
	if err != nil {
		writeBrowserError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleAgentBrowserClick(w http.ResponseWriter, r *http.Request) {
	scope, ok := s.requireAgentBrowserScope(w, r)
	if !ok {
		return
	}
	var req browser.ClickRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		WriteError(w, http.StatusBadRequest, "invalid_json", "request body must be valid JSON", nil)
		return
	}
	res, err := s.browser.Click(r.Context(), scope, req)
	if err != nil {
		writeBrowserError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleAgentBrowserType(w http.ResponseWriter, r *http.Request) {
	scope, ok := s.requireAgentBrowserScope(w, r)
	if !ok {
		return
	}
	var req browser.TypeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		WriteError(w, http.StatusBadRequest, "invalid_json", "request body must be valid JSON", nil)
		return
	}
	res, err := s.browser.Type(r.Context(), scope, req)
	if err != nil {
		writeBrowserError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleAgentBrowserPress(w http.ResponseWriter, r *http.Request) {
	scope, ok := s.requireAgentBrowserScope(w, r)
	if !ok {
		return
	}
	var req browser.PressRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		WriteError(w, http.StatusBadRequest, "invalid_json", "request body must be valid JSON", nil)
		return
	}
	res, err := s.browser.Press(r.Context(), scope, req)
	if err != nil {
		writeBrowserError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleAgentBrowserSelect(w http.ResponseWriter, r *http.Request) {
	scope, ok := s.requireAgentBrowserScope(w, r)
	if !ok {
		return
	}
	var req browser.SelectRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		WriteError(w, http.StatusBadRequest, "invalid_json", "request body must be valid JSON", nil)
		return
	}
	res, err := s.browser.Select(r.Context(), scope, req)
	if err != nil {
		writeBrowserError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleAgentBrowserScroll(w http.ResponseWriter, r *http.Request) {
	scope, ok := s.requireAgentBrowserScope(w, r)
	if !ok {
		return
	}
	var req browser.ScrollRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		WriteError(w, http.StatusBadRequest, "invalid_json", "request body must be valid JSON", nil)
		return
	}
	res, err := s.browser.Scroll(r.Context(), scope, req)
	if err != nil {
		writeBrowserError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleAgentBrowserBack(w http.ResponseWriter, r *http.Request) {
	scope, ok := s.requireAgentBrowserScope(w, r)
	if !ok {
		return
	}
	var req browser.BackRequest
	if err := decodeOptionalJSON(r, &req); err != nil {
		WriteError(w, http.StatusBadRequest, "invalid_json", "request body must be valid JSON", nil)
		return
	}
	res, err := s.browser.Back(r.Context(), scope, req)
	if err != nil {
		writeBrowserError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleAgentBrowserWait(w http.ResponseWriter, r *http.Request) {
	scope, ok := s.requireAgentBrowserScope(w, r)
	if !ok {
		return
	}
	var req browser.WaitRequest
	if err := decodeOptionalJSON(r, &req); err != nil {
		WriteError(w, http.StatusBadRequest, "invalid_json", "request body must be valid JSON", nil)
		return
	}
	res, err := s.browser.Wait(r.Context(), scope, req)
	if err != nil {
		writeBrowserError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleAgentBrowserScreenshot(w http.ResponseWriter, r *http.Request) {
	scope, ok := s.requireAgentBrowserScope(w, r)
	if !ok {
		return
	}
	var req browser.ScreenshotRequest
	if err := decodeOptionalJSON(r, &req); err != nil {
		WriteError(w, http.StatusBadRequest, "invalid_json", "request body must be valid JSON", nil)
		return
	}
	res, err := s.browser.Screenshot(r.Context(), scope, req)
	if err != nil {
		writeBrowserError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleAgentBrowserTabs(w http.ResponseWriter, r *http.Request) {
	scope, ok := s.requireAgentBrowserScope(w, r)
	if !ok {
		return
	}
	var req browser.TabsRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		WriteError(w, http.StatusBadRequest, "invalid_json", "request body must be valid JSON", nil)
		return
	}
	res, err := s.browser.Tabs(r.Context(), scope, req)
	if err != nil {
		writeBrowserError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleAgentBrowserRequestHelp(w http.ResponseWriter, r *http.Request) {
	scope, ok := s.requireAgentBrowserScope(w, r)
	if !ok {
		return
	}
	var req browser.RequestHelpRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		WriteError(w, http.StatusBadRequest, "invalid_json", "request body must be valid JSON", nil)
		return
	}
	res, err := s.browser.RequestHelp(r.Context(), scope, req)
	if err != nil {
		writeBrowserError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func decodeOptionalJSON(r *http.Request, dst any) error {
	if r.Body == nil {
		return nil
	}
	err := json.NewDecoder(r.Body).Decode(dst)
	if errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

func writeBrowserError(w http.ResponseWriter, err error) {
	var drivenErr browser.InUserDrivenModeError
	var alreadyErr browser.AlreadyDrivingError
	var visionErr browser.VisionRequiredError
	var waitErr browser.WaitTimeoutError
	var camoErr *browser.CamofoxHTTPError

	switch {
	case errors.As(err, &drivenErr):
		WriteError(w, http.StatusConflict, "browser_in_user_driven_mode", drivenErr.Error(), map[string]any{
			"profile":             drivenErr.Profile,
			"driver":              drivenErr.Driver,
			"driver_display_name": drivenErr.DriverDisplayName,
			"conversation_id":     drivenErr.ConversationID,
		})
	case errors.As(err, &alreadyErr):
		WriteError(w, http.StatusConflict, "browser_already_driven", alreadyErr.Error(), map[string]any{
			"profile":             alreadyErr.Profile,
			"driver":              alreadyErr.Driver,
			"driver_display_name": alreadyErr.DriverDisplayName,
		})
	case errors.As(err, &visionErr):
		WriteError(w, http.StatusConflict, "model_lacks_vision", visionErr.Error(), map[string]any{
			"active_display_name": visionErr.ActiveDisplayName,
			"vision_models":       visionErr.VisionModels,
		})
	case errors.As(err, &waitErr):
		WriteError(w, http.StatusRequestTimeout, "browser_wait_timeout", waitErr.Error(), map[string]any{
			"selector": waitErr.Selector,
		})
	case errors.Is(err, browser.ErrProfileNotFound):
		WriteError(w, http.StatusNotFound, "not_found", err.Error(), nil)
	case errors.Is(err, browser.ErrVNCUnavailable):
		WriteError(w, http.StatusBadGateway, "browser_vnc_unavailable", err.Error(), nil)
	case errors.Is(err, browser.ErrTabNotInGroup):
		WriteError(w, http.StatusForbidden, "forbidden", err.Error(), nil)
	case errors.Is(err, browser.ErrForbidden):
		WriteError(w, http.StatusForbidden, "forbidden", err.Error(), nil)
	case errors.Is(err, browser.ErrNoActiveTab):
		WriteError(w, http.StatusBadRequest, "no_active_tab", err.Error(), nil)
	case errors.Is(err, browser.ErrInvalidInput):
		WriteError(w, http.StatusBadRequest, "invalid_input", err.Error(), nil)
	case errors.As(err, &camoErr):
		status := http.StatusBadGateway
		if camoErr.StatusCode == http.StatusNotFound || camoErr.StatusCode == http.StatusBadRequest {
			status = camoErr.StatusCode
		}
		WriteError(w, status, "browser_upstream_error", camoErr.Error(), map[string]any{
			"upstream_status": camoErr.StatusCode,
		})
	case errors.Is(err, chat.ErrNotFound), errors.Is(err, chat.ErrForbidden), errors.Is(err, chat.ErrInvalidInput):
		writeServiceError(w, err)
	default:
		WriteError(w, http.StatusBadGateway, "browser_error", err.Error(), nil)
	}
}
