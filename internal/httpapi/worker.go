package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"

	"github.com/bowmanjd/attache/internal/agent"
	"github.com/bowmanjd/attache/internal/browser"
	"github.com/bowmanjd/attache/internal/chat"
	"github.com/bowmanjd/attache/internal/worker"
)

func (s *Server) handleWorkerRun(w http.ResponseWriter, r *http.Request) {
	scope, ok := AgentScopeFromContext(r.Context())
	if !ok {
		WriteError(w, http.StatusUnauthorized, "unauthorized", "missing agent callback scope", nil)
		return
	}
	if s.worker == nil {
		WriteError(w, http.StatusServiceUnavailable, "workers_unavailable", "workers are not enabled", nil)
		return
	}
	if !s.requireBrowserEnabled(w) {
		return
	}
	var req worker.RunRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		WriteError(w, http.StatusBadRequest, "invalid_json", "request body must be valid JSON", nil)
		return
	}
	res, err := s.worker.Run(r.Context(), scope, req, s.WorkerBrowserCommands)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// WorkerBrowserCommands answers the commands of one run of the browser worker,
// which are only those that use the browser. Once the worker has asked a person
// to take over, it can do nothing more.
func (s *Server) WorkerBrowserCommands(askedPerson func(reason string)) agent.CommandHandler {
	var mu sync.Mutex
	waiting := false
	mux := http.NewServeMux()
	s.registerBrowserCommands(mux)
	mux.HandleFunc("POST /browser/ask-person", browserHandler(s, func(b *browser.Service, ctx context.Context, scope agent.CallbackScope, req browser.RequestHelpRequest) (browser.RequestHelpResult, error) {
		res, err := b.RequestHelp(ctx, scope, req)
		if err == nil {
			mu.Lock()
			waiting = true
			mu.Unlock()
			askedPerson(req.Reason)
		}
		return res, err
	}))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		WriteError(w, http.StatusForbidden, "forbidden", "this command is not available here; only attache browser is", nil)
	})
	return func(w http.ResponseWriter, r *http.Request, scope agent.CallbackScope) {
		mu.Lock()
		stop := waiting
		mu.Unlock()
		if stop {
			WriteError(w, http.StatusConflict, "waiting_for_person", "a person has been asked to take over the browser; end your turn now", nil)
			return
		}
		if err := s.checkNamedOwner(r, scope); err != nil {
			writeServiceError(w, err)
			return
		}
		mux.ServeHTTP(w, r.WithContext(WithAgentScope(r.Context(), scope)))
	}
}

func refuse(err error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { writeServiceError(w, err) }
}

var (
	errBrowserInConversation = fmt.Errorf("%w: web pages are opened by a separate worker; use: attache browse 'TASK'", chat.ErrInvalidInput)
	errWorkerInScript        = fmt.Errorf("%w: attache browse works only in a conversation; a script uses attache browser with --for NAME", chat.ErrInvalidInput)
)
