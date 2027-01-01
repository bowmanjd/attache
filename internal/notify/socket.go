package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
)

// SocketPath is where scripts reach the service, inside the state directory.
func SocketPath(stateDir string) string {
	return filepath.Join(stateDir, "runtime", "notify.sock")
}

// SaveRequest replaces one person's saved choice.
type SaveRequest struct {
	Channels  []string `json:"channels"`
	Satellite string   `json:"satellite,omitempty"`
}

// Handler serves only what a script may do: send a message, and read or change
// how a person is notified.
func (s *Service) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /send", func(w http.ResponseWriter, r *http.Request) {
		var req Request
		if !decode(w, r, &req) {
			return
		}
		// Finish even if the script stops waiting.
		res, err := s.Send(context.WithoutCancel(r.Context()), req)
		respond(w, res, err)
	})
	mux.HandleFunc("GET /settings/{member}", func(w http.ResponseWriter, r *http.Request) {
		res, err := s.Settings(r.Context(), r.PathValue("member"))
		respond(w, res, err)
	})
	mux.HandleFunc("PUT /settings/{member}", func(w http.ResponseWriter, r *http.Request) {
		var req SaveRequest
		if !decode(w, r, &req) {
			return
		}
		res, err := s.SaveSettings(r.Context(), r.PathValue("member"), req.Channels, req.Satellite)
		respond(w, res, err)
	})
	return mux
}

func decode(w http.ResponseWriter, r *http.Request, into any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(into); err != nil {
		respond(w, nil, fmt.Errorf("%w: %v", ErrInvalid, err))
		return false
	}
	return true
}

func respond(w http.ResponseWriter, res any, err error) {
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, ErrInvalid) {
			status = http.StatusBadRequest
		} else {
			slog.Warn("notification request failed", "error", err)
		}
		w.WriteHeader(status)
		res = map[string]string{"error": err.Error()}
	}
	_ = json.NewEncoder(w).Encode(res)
}
