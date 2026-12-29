package web

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"github.com/bowmanjd/attache/internal/notify"
)

type notifySettingsView struct {
	App           bool
	HomeAssistant bool
	Satellite     bool
	Satellites    []satelliteOption
	Saved         bool
}

type satelliteOption struct {
	ID       string
	Name     string
	Selected bool
}

// notifyView returns nil when the settings are unavailable, which hides the form.
func (s *Server) notifyView(ctx context.Context, member string) *notifySettingsView {
	if s.notify == nil {
		return nil
	}
	settings, err := s.notify.Settings(ctx, member)
	if err != nil {
		slog.Warn("could not read notification settings", "error", err)
		return nil
	}
	view := &notifySettingsView{
		App:           slices.Contains(settings.Channels, notify.ChannelApp),
		HomeAssistant: slices.Contains(settings.Channels, notify.ChannelHomeAssistant),
		Satellite:     slices.Contains(settings.Channels, notify.ChannelSatellite),
	}
	ids := settings.Satellites
	if settings.Satellite != "" && !slices.Contains(ids, settings.Satellite) {
		ids = append(ids, settings.Satellite)
	}
	for _, id := range ids {
		name := strings.ReplaceAll(strings.TrimPrefix(id, "assist_satellite."), "_", " ")
		view.Satellites = append(view.Satellites, satelliteOption{ID: id, Name: name, Selected: id == settings.Satellite})
	}
	return view
}

func (s *Server) handleSaveNotificationSettings(w http.ResponseWriter, r *http.Request) {
	member, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	if s.notify == nil {
		http.NotFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form data", http.StatusBadRequest)
		return
	}
	data := settingsPageData{Member: member}
	_, err := s.notify.SaveSettings(r.Context(), member, r.Form["channel"], r.FormValue("satellite"))
	if err != nil && !errors.Is(err, notify.ErrInvalid) {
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
	data.Notify = s.notifyView(r.Context(), member)
	if data.Notify == nil {
		http.Error(w, "could not read notification settings", http.StatusInternalServerError)
		return
	}
	if err != nil {
		data.NotifyError = err.Error()
	} else {
		data.Notify.Saved = true
	}
	s.renderTemplate(w, "notify_section", data)
}
