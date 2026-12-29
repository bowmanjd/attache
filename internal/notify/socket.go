package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"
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

// Listen serves Handler on a socket that only the service's own user can open.
// Its scripts run as that user, so they need no token.
func (s *Service) Listen(path string) (*http.Server, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return nil, err
	}
	// A crash leaves the old socket behind, and it blocks a new one.
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = ln.Close()
		return nil, err
	}
	srv := &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Warn("notification socket stopped", "error", err)
		}
	}()
	return srv, nil
}
