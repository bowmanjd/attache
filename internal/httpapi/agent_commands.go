package httpapi

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/bowmanjd/attache/internal/agent"
	"github.com/bowmanjd/attache/internal/browser"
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
	mux.HandleFunc("POST /web/search", s.handleWebSearch)
	mux.HandleFunc("POST /browser/open", browserHandler(s, (*browser.Service).Navigate))
	mux.HandleFunc("POST /browser/snapshot", browserHandler(s, (*browser.Service).Snapshot))
	mux.HandleFunc("POST /browser/click", browserHandler(s, (*browser.Service).Click))
	mux.HandleFunc("POST /browser/type", browserHandler(s, (*browser.Service).Type))
	mux.HandleFunc("POST /browser/press", browserHandler(s, (*browser.Service).Press))
	mux.HandleFunc("POST /browser/select", browserHandler(s, (*browser.Service).Select))
	mux.HandleFunc("POST /browser/scroll", browserHandler(s, (*browser.Service).Scroll))
	mux.HandleFunc("POST /browser/back", browserHandler(s, (*browser.Service).Back))
	mux.HandleFunc("POST /browser/wait", browserHandler(s, (*browser.Service).Wait))
	mux.HandleFunc("POST /browser/screenshot", browserHandler(s, (*browser.Service).Screenshot))
	mux.HandleFunc("POST /browser/tabs", browserHandler(s, (*browser.Service).Tabs))
	mux.HandleFunc("POST /browser/ask-person", browserHandler(s, (*browser.Service).RequestHelp))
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
// Conversation and name a person instead, where it matters.
func (s *Server) ScriptCommands() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scope := agent.CallbackScope{Origin: "script"}
		// Past conversations and the web are the same for everyone.
		shared := strings.HasPrefix(r.URL.Path, "/history/") || strings.HasPrefix(r.URL.Path, "/web/")
		if s.research != nil && !shared {
			var err error
			if scope, err = s.research.ScriptScope(r.URL.Query().Get("for")); err != nil {
				writeServiceError(w, err)
				return
			}
		}
		if strings.HasPrefix(r.URL.Path, "/browser/") {
			// Scripts for the same person share a group of tabs.
			scope.ConversationID = "scheduled-scripts-" + scope.Owner
		}
		s.serveCommand(w, r, scope)
	})
}
