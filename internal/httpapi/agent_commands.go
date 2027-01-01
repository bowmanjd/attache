package httpapi

import (
	"fmt"
	"net/http"

	"github.com/bowmanjd/attache/internal/agent"
	"github.com/bowmanjd/attache/internal/chat"
	"github.com/bowmanjd/attache/internal/history"
	"github.com/bowmanjd/attache/internal/research"
)

// agentCommands answers the shell commands that the agent and its scripts run.
// The scope in the request's context says which Conversation is asking.
func (s *Server) agentCommands() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /history/search", historyHandler(s, (*history.Service).Search))
	mux.HandleFunc("POST /history/read", historyHandler(s, (*history.Service).Read))
	mux.HandleFunc("POST /research/start", researchHandler(s, (*research.Service).Start))
	mux.HandleFunc("POST /research/check", researchHandler(s, (*research.Service).Check))
	mux.HandleFunc("POST /research/cancel", researchHandler(s, (*research.Service).Cancel))
	return mux
}

// ServeAgentCommand answers a command run inside a Conversation.
func (s *Server) ServeAgentCommand(w http.ResponseWriter, r *http.Request, scope agent.CallbackScope) {
	if name := r.URL.Query().Get("for"); name != "" && s.research != nil {
		named, err := s.research.ScriptScope(name)
		if err == nil && named.Owner != scope.Owner {
			err = fmt.Errorf("%w: this conversation belongs to %s, so leave out --for", chat.ErrInvalidInput, scope.Owner)
		}
		if err != nil {
			writeServiceError(w, err)
			return
		}
	}
	s.serveCommand(w, r, scope)
}

func (s *Server) serveCommand(w http.ResponseWriter, r *http.Request, scope agent.CallbackScope) {
	s.commands.ServeHTTP(w, r.WithContext(WithAgentScope(r.Context(), scope)))
}

// ScriptCommands answers commands from scheduled scripts, which belong to no
// Conversation and name a person instead.
func (s *Server) ScriptCommands() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scope := agent.CallbackScope{Origin: "script"}
		if s.research != nil && r.URL.Path != "/history/search" && r.URL.Path != "/history/read" {
			var err error
			if scope, err = s.research.ScriptScope(r.URL.Query().Get("for")); err != nil {
				writeServiceError(w, err)
				return
			}
		}
		s.serveCommand(w, r, scope)
	})
}
