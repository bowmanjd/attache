package web

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/bowmanjd/attache/internal/chat"
	"github.com/bowmanjd/attache/internal/thinking"
)

type thinkingSettingsView struct {
	Models []thinkingModelView
	Saved  bool
	Error  string
}

type thinkingModelView struct {
	DisplayName string
	Field       string
	Options     []thinkingOption
}

type thinkingOption struct {
	Value    string
	Label    string
	Selected bool
}

func thinkingField(model string) string {
	return "level:" + model
}

// thinkingView returns nil when no model offers a choice, which hides the form.
func (s *Server) thinkingView(ctx context.Context, member string) *thinkingSettingsView {
	settings, err := s.chat.ThinkingSettings(ctx, member)
	if err != nil {
		slog.Warn("could not read thinking settings", "error", err)
		return nil
	}
	if len(settings) == 0 {
		return nil
	}
	view := &thinkingSettingsView{}
	for _, m := range settings {
		row := thinkingModelView{DisplayName: m.DisplayName, Field: thinkingField(m.Model)}
		lastUsed := thinking.Label(m.LastUsed)
		if lastUsed == "" {
			lastUsed = "none yet, starts at " + thinking.Label(thinking.Default)
		}
		row.Options = append(row.Options, thinkingOption{Label: "Last used (" + lastUsed + ")", Selected: m.Default == ""})
		for _, level := range m.Levels {
			row.Options = append(row.Options, thinkingOption{Value: level, Label: thinking.Label(level), Selected: level == m.Default})
		}
		view.Models = append(view.Models, row)
	}
	return view
}

func (s *Server) handleSaveThinkingSettings(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form data", http.StatusBadRequest)
		return
	}
	settings, err := s.chat.ThinkingSettings(r.Context(), member)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	levels := map[string]string{}
	for _, m := range settings {
		if field := thinkingField(m.Model); r.PostForm.Has(field) {
			levels[m.Model] = r.PostForm.Get(field)
		}
	}
	err = s.chat.SaveThinkingDefaults(r.Context(), member, levels)
	if err != nil && !errors.Is(err, chat.ErrInvalidInput) {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if r.Header.Get("HX-Request") == "" {
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		http.Redirect(w, r, "/settings", http.StatusSeeOther)
		return
	}
	view := s.thinkingView(r.Context(), member)
	if view == nil {
		http.Error(w, "could not read thinking settings", http.StatusInternalServerError)
		return
	}
	view.Saved = err == nil
	if err != nil {
		view.Error = "That thinking level is not available for this model."
	}
	s.renderTemplate(w, "thinking_section", settingsPageData{Member: member, Thinking: view})
}
