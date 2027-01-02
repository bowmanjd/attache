package web

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/bowmanjd/attache/internal/chat"
)

type modelMenuView struct {
	Groups []modelMenuGroup
	Saved  bool
	Error  string
}

type modelMenuGroup struct {
	Caption string
	Models  []chat.ModelMenuEntry
}

// modelMenuView returns nil when no models are configured, which hides the form.
func (s *Server) modelMenuView(ctx context.Context, member string) *modelMenuView {
	menu, err := s.chat.ModelMenuSettings(ctx, member)
	if err != nil {
		slog.Warn("could not read the model menu", "error", err)
		return nil
	}
	if len(menu) == 0 {
		return nil
	}
	view := &modelMenuView{}
	for i, entry := range menu {
		if i == 0 || entry.Shared() != menu[i-1].Shared() {
			caption := "Used in one chat"
			if entry.Shared() {
				caption = "Changes the model for everyone"
			}
			view.Groups = append(view.Groups, modelMenuGroup{Caption: caption})
		}
		g := &view.Groups[len(view.Groups)-1]
		g.Models = append(g.Models, entry)
	}
	return view
}

func (s *Server) handleSaveModelMenu(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form data", http.StatusBadRequest)
		return
	}
	var err error
	if r.PostForm.Get("reset") != "" {
		err = s.chat.ResetModelMenu(r.Context(), member)
	} else {
		var choices []chat.ModelMenuChoice
		for field := range r.PostForm {
			alias, ok := strings.CutPrefix(field, "position:")
			if !ok {
				continue
			}
			position, _ := strconv.Atoi(r.PostForm.Get(field)) // 0 is refused as invalid.
			choices = append(choices, chat.ModelMenuChoice{
				Model:    alias,
				Label:    r.PostForm.Get("label:" + alias),
				Shown:    r.PostForm.Get("show:"+alias) != "",
				Position: position,
			})
		}
		err = s.chat.SaveModelMenu(r.Context(), member, choices)
	}
	invalid := errors.Is(err, chat.ErrInvalidInput)
	if err != nil && !invalid {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if r.Header.Get("HX-Request") == "" {
		if invalid {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		http.Redirect(w, r, "/settings", http.StatusSeeOther)
		return
	}
	view := s.modelMenuView(r.Context(), member)
	if view == nil {
		http.Error(w, "could not read the model menu", http.StatusInternalServerError)
		return
	}
	view.Saved = err == nil
	if invalid {
		view.Error = "A label can have up to 60 characters, and a position must be 1 or more."
	}
	s.renderTemplate(w, "model_menu_section", settingsPageData{Member: member, ModelMenu: view})
}
