package browser

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/bowmanjd/attache/internal/config"
)

const (
	vncDialTimeout   = 5 * time.Second
	vncMaxMessageLen = 16 * 1024 * 1024
	vncReadChunkSize = 32 * 1024
)

// ServeVNC upgrades an already-authenticated HTTP request to RFC 6455 WebSocket
// and bridges binary frames bidirectionally to the Browser Profile's VNC socket.
// It returns a non-nil error only before hijacking the HTTP response.
func (s *Service) ServeVNC(w http.ResponseWriter, r *http.Request, profile, member string) error {
	profCfg, ok := s.ProfileConfig(profile)
	if !ok {
		return fmt.Errorf("%w: %s", ErrProfileNotFound, profile)
	}

	vncConn, err := dialVNC(r.Context(), profCfg)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrVNCUnavailable, err)
	}

	wsConn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		Subprotocols: []string{"binary"},
	})
	if err != nil {
		_ = vncConn.Close()
		// websocket.Accept already wrote the HTTP error response on handshake failure.
		return nil
	}
	wsConn.SetReadLimit(vncMaxMessageLen)

	s.registerVNCConnection(profile, member)
	defer s.unregisterVNCConnection(profile, member)

	bridgeCtx, cancel := context.WithCancel(r.Context())
	defer cancel()

	// Tear down the bridge promptly if the gateway itself shuts down.
	stopBG := context.AfterFunc(s.bgCtx, cancel)
	defer stopBG()

	var closeOnce sync.Once
	closeBoth := func(code websocket.StatusCode, reason string) {
		closeOnce.Do(func() {
			cancel()
			_ = vncConn.Close()
			_ = wsConn.Close(code, reason)
		})
	}
	defer closeBoth(websocket.StatusNormalClosure, "closed")

	var wg sync.WaitGroup
	wg.Add(2)

	// VNC socket -> WebSocket binary frames.
	go func() {
		defer wg.Done()
		buf := make([]byte, vncReadChunkSize)
		for {
			n, rerr := vncConn.Read(buf)
			if n > 0 {
				if werr := wsConn.Write(bridgeCtx, websocket.MessageBinary, buf[:n]); werr != nil {
					closeBoth(websocket.StatusGoingAway, "websocket write failed")
					return
				}
			}
			if rerr != nil {
				if errors.Is(rerr, io.EOF) || errors.Is(rerr, net.ErrClosed) {
					closeBoth(websocket.StatusNormalClosure, "vnc closed")
				} else {
					closeBoth(websocket.StatusInternalError, "vnc read failed")
				}
				return
			}
		}
	}()

	// WebSocket binary frames -> VNC socket.
	go func() {
		defer wg.Done()
		for {
			msgType, data, rerr := wsConn.Read(bridgeCtx)
			if rerr != nil {
				closeBoth(websocket.StatusNormalClosure, "websocket closed")
				return
			}
			if msgType != websocket.MessageBinary || len(data) == 0 {
				continue
			}
			if _, werr := vncConn.Write(data); werr != nil {
				closeBoth(websocket.StatusInternalError, "vnc write failed")
				return
			}
		}
	}()

	// Unblock any blocked Read on vncConn when bridgeCtx ends (client disconnect or shutdown).
	go func() {
		<-bridgeCtx.Done()
		_ = vncConn.Close()
	}()

	wg.Wait()
	return nil
}

func dialVNC(ctx context.Context, profCfg config.BrowserProfileConfig) (net.Conn, error) {
	dialer := net.Dialer{Timeout: vncDialTimeout}
	sockPath := strings.TrimSpace(profCfg.VNCSocket)
	tcpAddr := strings.TrimSpace(profCfg.VNCTCPAddr)

	var firstErr error
	if sockPath != "" {
		conn, err := dialer.DialContext(ctx, "unix", sockPath)
		if err == nil {
			return conn, nil
		}
		firstErr = err
	}
	if tcpAddr != "" {
		conn, err := dialer.DialContext(ctx, "tcp", tcpAddr)
		if err == nil {
			return conn, nil
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	if firstErr != nil {
		return nil, firstErr
	}
	return nil, errors.New("neither vnc_socket nor vnc_tcp_addr is configured")
}
