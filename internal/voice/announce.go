package voice

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	defaultAnnounceTimeout = 300 * time.Second
	defaultBusyRetryDelay  = 2 * time.Second
	defaultMaxBusyRetries  = 2
	maxQueuedPerSatellite  = 64
	maxIdleWait            = 2 * time.Minute
)

type AnnouncerConfig struct {
	HomeAssistantURL   string
	DefaultSatelliteID string
	ProxyURL           string
	ProxyTokenFile     string
	CABundleFile       string
	RequestTimeout     time.Duration
	BusyRetryDelay     time.Duration
	MaxBusyRetries     int
	HTTPClient         *http.Client
}

type announcement struct {
	message string
	// progress marks a status phrase, said only if the satellite is idle.
	progress bool
}

type satelliteQueue struct {
	mu    sync.Mutex
	items []announcement
	wake  chan struct{}
}

// Announcer serializes blocking Home Assistant assist_satellite/announce calls
// through one FIFO worker goroutine per satellite_id and optional oblivigate proxy.
type Announcer struct {
	baseURL        string
	defaultSatID   string
	proxyURL       *url.URL
	proxyTokenFile string
	requestTimeout time.Duration
	busyRetryDelay time.Duration
	maxBusyRetries int

	client    *http.Client
	transport *http.Transport

	tokenMu    sync.RWMutex
	proxyToken string

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu     sync.Mutex
	closed bool
	queues map[string]*satelliteQueue
}

func NewAnnouncer(cfg AnnouncerConfig) *Announcer {
	reqTimeout := cfg.RequestTimeout
	if reqTimeout <= 0 {
		reqTimeout = defaultAnnounceTimeout
	}
	busyDelay := cfg.BusyRetryDelay
	if busyDelay <= 0 {
		busyDelay = defaultBusyRetryDelay
	}
	maxRetries := cfg.MaxBusyRetries
	if maxRetries < 0 {
		maxRetries = 0
	} else if maxRetries == 0 {
		maxRetries = defaultMaxBusyRetries
	}

	var parsedProxy *url.URL
	if raw := strings.TrimSpace(cfg.ProxyURL); raw != "" {
		if u, err := url.Parse(raw); err == nil {
			parsedProxy = u
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	a := &Announcer{
		baseURL:        strings.TrimRight(strings.TrimSpace(cfg.HomeAssistantURL), "/"),
		defaultSatID:   strings.TrimSpace(cfg.DefaultSatelliteID),
		proxyURL:       parsedProxy,
		proxyTokenFile: strings.TrimSpace(cfg.ProxyTokenFile),
		requestTimeout: reqTimeout,
		busyRetryDelay: busyDelay,
		maxBusyRetries: maxRetries,
		ctx:            ctx,
		cancel:         cancel,
		queues:         make(map[string]*satelliteQueue),
	}

	if a.proxyTokenFile != "" {
		a.reloadProxyToken()
	}

	if cfg.HTTPClient != nil {
		a.client = cfg.HTTPClient
	} else {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		if a.proxyURL != nil {
			tr.Proxy = func(_ *http.Request) (*url.URL, error) {
				return a.proxyURLWithToken(), nil
			}
		}
		if caPath := strings.TrimSpace(cfg.CABundleFile); caPath != "" {
			if pemBytes, err := os.ReadFile(caPath); err == nil && len(pemBytes) > 0 {
				pool, err := x509.SystemCertPool()
				if err != nil || pool == nil {
					pool = x509.NewCertPool()
				}
				if pool.AppendCertsFromPEM(pemBytes) {
					tr.TLSClientConfig = &tls.Config{
						MinVersion: tls.VersionTLS12,
						RootCAs:    pool,
					}
				}
			}
		}
		a.transport = tr
		a.client = &http.Client{
			Transport: tr,
			Timeout:   reqTimeout,
		}
	}

	return a
}

// DefaultSatelliteID returns the configured fallback satellite entity ID.
func (a *Announcer) DefaultSatelliteID() string {
	if a == nil {
		return ""
	}
	return a.defaultSatID
}

// Announce enqueues a spoken announcement for satelliteID on its dedicated FIFO worker.
func (a *Announcer) Announce(satelliteID, message string) {
	a.enqueue(satelliteID, announcement{message: message})
}

// AnnounceProgress says a status phrase, without a chime. It is dropped when the
// satellite is in use, because an announcement cuts off whoever is speaking to it.
func (a *Announcer) AnnounceProgress(satelliteID, message string) {
	a.enqueue(satelliteID, announcement{message: message, progress: true})
}

// AnnounceWhenIdle waits, for up to maxIdleWait, until nobody is using the
// satellite and then announces message.
func (a *Announcer) AnnounceWhenIdle(satelliteID, message string) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return
	}
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		deadline := time.Now().Add(maxIdleWait)
		for !a.satelliteIdle(a.ctx, satelliteID) && time.Now().Before(deadline) {
			select {
			case <-a.ctx.Done():
				return
			case <-time.After(a.busyRetryDelay):
			}
		}
		a.Announce(satelliteID, message)
	}()
}

func (a *Announcer) enqueue(satelliteID string, item announcement) {
	if a == nil || a.baseURL == "" {
		return
	}
	satID := strings.TrimSpace(satelliteID)
	if satID == "" {
		satID = a.defaultSatID
	}
	item.message = strings.TrimSpace(item.message)
	if satID == "" || item.message == "" {
		return
	}

	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return
	}
	q, ok := a.queues[satID]
	if !ok {
		q = &satelliteQueue{
			wake: make(chan struct{}, 1),
		}
		a.queues[satID] = q
		a.wg.Add(1)
		go func() {
			defer a.wg.Done()
			a.runSatelliteWorker(satID, q)
		}()
	}
	a.mu.Unlock()

	q.mu.Lock()
	if len(q.items) >= maxQueuedPerSatellite {
		q.items = q.items[1:]
	}
	q.items = append(q.items, item)
	q.mu.Unlock()

	select {
	case q.wake <- struct{}{}:
	default:
	}
}

// Close cancels pending/in-flight announcements and waits for all satellite workers to stop.
func (a *Announcer) Close() {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.closed = true
	a.mu.Unlock()

	a.cancel()
	a.wg.Wait()
	if a.transport != nil {
		a.transport.CloseIdleConnections()
	}
}

// CallService posts a Home Assistant REST service action without ?return_response,
// reloading the oblivigate token file once on HTTP 401/407.
func (a *Announcer) CallService(ctx context.Context, domain, service string, payload map[string]any) error {
	if a == nil || a.baseURL == "" {
		return errors.New("home assistant url is not configured")
	}
	endpoint := fmt.Sprintf("%s/api/services/%s/%s", a.baseURL, strings.TrimSpace(domain), strings.TrimSpace(service))
	_, err := a.postJSONWithAuthRetry(ctx, endpoint, payload)
	return err
}

func (a *Announcer) runSatelliteWorker(satID string, q *satelliteQueue) {
	for {
		var next announcement
		q.mu.Lock()
		if len(q.items) > 0 {
			next = q.items[0]
			q.items = q.items[1:]
		}
		waiting := len(q.items)
		q.mu.Unlock()

		if next.message != "" {
			if next.progress && (waiting > 0 || !a.satelliteIdle(a.ctx, satID)) {
				continue
			}
			if err := a.sendAnnouncement(a.ctx, satID, next); err != nil && !errors.Is(err, context.Canceled) {
				slog.Warn("voice announcement failed", "satellite_id", satID, "error", err)
			}
			continue
		}

		select {
		case <-a.ctx.Done():
			return
		case <-q.wake:
		}
	}
}

// satelliteIdle reports false when Home Assistant does not say, so a missing
// permission silences progress phrases instead of interrupting people.
func (a *Announcer) satelliteIdle(ctx context.Context, satID string) bool {
	state, err := a.SatelliteState(ctx, satID)
	if err != nil {
		slog.Warn("could not read satellite state", "satellite_id", satID, "error", err)
		return false
	}
	return state == "idle"
}

// SatelliteState returns the entity's state, such as "idle" or "unavailable".
func (a *Announcer) SatelliteState(ctx context.Context, satID string) (string, error) {
	if a == nil || a.baseURL == "" {
		return "", errors.New("home assistant url is not configured")
	}
	_, body, err := a.requestWithAuthRetry(ctx, http.MethodGet, a.baseURL+"/api/states/"+url.PathEscape(satID), nil)
	if err != nil {
		return "", err
	}
	var entity struct {
		State string `json:"state"`
	}
	err = json.Unmarshal(body, &entity)
	return entity.State, err
}

func (a *Announcer) sendAnnouncement(ctx context.Context, satID string, item announcement) error {
	endpoint := a.baseURL + "/api/services/assist_satellite/announce"
	payload := map[string]any{
		"entity_id":   satID,
		"message":     item.message,
		"preannounce": !item.progress,
	}

	for attempt := 0; attempt <= a.maxBusyRetries; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		statusCode, err := a.postJSONWithAuthRetry(ctx, endpoint, payload)
		if err == nil {
			return nil
		}
		if statusCode == http.StatusInternalServerError && attempt < a.maxBusyRetries {
			timer := time.NewTimer(a.busyRetryDelay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
				continue
			}
		}
		return err
	}
	return nil
}

func (a *Announcer) postJSONWithAuthRetry(ctx context.Context, endpoint string, payload map[string]any) (int, error) {
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return 0, fmt.Errorf("marshal ha service payload: %w", err)
	}
	status, _, err := a.requestWithAuthRetry(ctx, http.MethodPost, endpoint, bodyBytes)
	return status, err
}

func (a *Announcer) requestWithAuthRetry(ctx context.Context, method, endpoint string, bodyBytes []byte) (int, []byte, error) {
	if a.proxyTokenFile != "" && a.currentProxyToken() == "" {
		a.reloadProxyToken()
	}

	for attempt := 0; attempt < 2; attempt++ {
		reqCtx, cancel := context.WithTimeout(ctx, a.requestTimeout)
		req, err := http.NewRequestWithContext(reqCtx, method, endpoint, bytes.NewReader(bodyBytes))
		if err != nil {
			cancel()
			return 0, nil, err
		}
		req.Header.Set("Content-Type", "application/json")

		resp, err := a.client.Do(req)
		if err != nil {
			cancel()
			if attempt == 0 && a.proxyTokenFile != "" && isProxyAuthError(err) {
				a.reloadProxyToken()
				continue
			}
			return 0, nil, err
		}

		statusCode := resp.StatusCode
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		_ = resp.Body.Close()
		cancel()

		if (statusCode == http.StatusUnauthorized || statusCode == http.StatusProxyAuthRequired) && attempt == 0 && a.proxyTokenFile != "" {
			a.reloadProxyToken()
			continue
		}
		if statusCode >= 200 && statusCode < 300 {
			return statusCode, respBody, nil
		}
		return statusCode, respBody, fmt.Errorf("home assistant HTTP %d: %s", statusCode, strings.TrimSpace(string(respBody)))
	}
	return 0, nil, errors.New("home assistant request exhausted auth retries")
}

func (a *Announcer) currentProxyToken() string {
	a.tokenMu.RLock()
	defer a.tokenMu.RUnlock()
	return a.proxyToken
}

func (a *Announcer) reloadProxyToken() {
	if a.proxyTokenFile == "" {
		return
	}
	raw, err := os.ReadFile(a.proxyTokenFile)
	if err != nil {
		return
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return
	}
	a.tokenMu.Lock()
	a.proxyToken = trimmed
	a.tokenMu.Unlock()
	if a.transport != nil {
		a.transport.CloseIdleConnections()
	}
}

func (a *Announcer) proxyURLWithToken() *url.URL {
	if a.proxyURL == nil {
		return nil
	}
	cp := *a.proxyURL
	if tok := a.currentProxyToken(); tok != "" {
		cp.User = url.UserPassword("attache", tok)
	}
	return &cp
}

func isProxyAuthError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "proxy authentication required") ||
		strings.Contains(msg, "407") ||
		strings.Contains(msg, "unauthorized") ||
		strings.Contains(msg, "401")
}
