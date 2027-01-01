// Package localsocket serves HTTP on Unix sockets that only the service's own
// user can open, so callers need no token.
package localsocket

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// ConversationEnv tells a shell command which socket belongs to its Conversation.
const ConversationEnv = "ATTACHE_CONVERSATION_SOCKET"

// Listen serves handler at path until the returned server is closed.
func Listen(path string, handler http.Handler) (*http.Server, error) {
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
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Warn("local socket stopped", "path", path, "error", err)
		}
	}()
	return srv, nil
}

// Client returns a client that sends every request to the socket at path. It
// keeps trying to connect for up to wait, to cover a restart of the service.
func Client(path string, wait time.Duration) *http.Client {
	return &http.Client{Transport: &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dial(ctx, path, wait)
		},
	}}
}

func dial(ctx context.Context, path string, wait time.Duration) (net.Conn, error) {
	deadline := time.Now().Add(wait)
	for {
		conn, err := (&net.Dialer{}).DialContext(ctx, "unix", path)
		restarting := errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ECONNREFUSED)
		if err == nil || !restarting || time.Now().After(deadline) {
			return conn, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}
