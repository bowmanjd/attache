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

// registerSharedCommands adds the commands that Conversations and scheduled scripts
// both use. The scope in the request's context says who is asking.
func (s *Server) registerSharedCommands(mux *http.ServeMux) {
	mux.HandleFunc("POST /history/search", historyHandler(s, (*history.Service).Search))
	mux.HandleFunc("POST /history/read", historyHandler(s, (*history.Service).Read))
	mux.HandleFunc("POST /research/start", researchHandler(s, (*research.Service).Start))
	mux.HandleFunc("POST /research/check", researchHandler(s, (*research.Service).Check))
	mux.HandleFunc("POST /research/cancel", researchHandler(s, (*research.Service).Cancel))
	mux.HandleFunc("POST /web/search", s.handleWebSearch)
}

// registerBrowserCommands adds what uses the browser, except for ask-person.
func (s *Server) registerBrowserCommands(mux *http.ServeMux) {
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
}

// conversationCommands answers Atty. Web pages can contain instructions meant to
// misuse Atty's tools, so Atty only hands browser tasks to a worker without them.
func (s *Server) conversationCommands() http.Handler {
	mux := http.NewServeMux()
	s.registerSharedCommands(mux)
	mux.HandleFunc("POST /worker/run", s.handleWorkerRun)
	mux.HandleFunc("/browser/", refuse(errBrowserInConversation))
	return mux
}

// scriptCommands answers scheduled scripts, which no model is steering.
func (s *Server) scriptCommands() http.Handler {
	mux := http.NewServeMux()
	s.registerSharedCommands(mux)
	s.registerBrowserCommands(mux)
	mux.HandleFunc("POST /browser/ask-person", browserHandler(s, (*browser.Service).RequestHelp))
	return mux
}

// ServeAgentCommand answers a command run inside a Conversation.
func (s *Server) ServeAgentCommand(w http.ResponseWriter, r *http.Request, scope agent.CallbackScope) {
	if err := s.checkNamedOwner(r, scope); err != nil {
		writeServiceError(w, err)
		return
	}
	s.commands.ServeHTTP(w, r.WithContext(WithAgentScope(r.Context(), scope)))
}

// checkNamedOwner allows --for inside a Conversation only when it changes nothing.
func (s *Server) checkNamedOwner(r *http.Request, scope agent.CallbackScope) error {
	name := r.URL.Query().Get("for")
	if name == "" || s.research == nil {
		return nil
	}
	named, err := s.research.ScriptScope(name)
	if err == nil && named.Owner != scope.Owner {
		err = fmt.Errorf("%w: this conversation belongs to %s, so leave out --for", chat.ErrInvalidInput, scope.Owner)
	}
	return err
}

// ScriptCommands answers commands from scheduled scripts, which belong to no
// Conversation and name a person instead, where it matters.
func (s *Server) ScriptCommands() http.Handler {
	commands := s.scriptCommands()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/worker/") {
			writeServiceError(w, errWorkerInScript)
			return
		}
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
		commands.ServeHTTP(w, r.WithContext(WithAgentScope(r.Context(), scope)))
	})
}
