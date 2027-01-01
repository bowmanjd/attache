package browser

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/bowmanjd/attache/internal/config"
)

const (
	defaultCamofoxTimeout  = 45 * time.Second
	maxCamofoxErrorBytes   = 4096
	maxCamofoxImageBytes   = 25 * 1024 * 1024
	maxColdStartRetries    = 3
	maxColdStartRetryDelay = 5 * time.Second
	snapshotTailChars      = 5000 // SNAPSHOT_TAIL_CHARS in Camofox
)

type CamofoxHTTPError struct {
	StatusCode int
	Message    string
}

func (e *CamofoxHTTPError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("camofox HTTP %d: %s", e.StatusCode, e.Message)
	}
	return fmt.Sprintf("camofox HTTP %d", e.StatusCode)
}

func isCamofoxTabGone(err error) bool {
	var httpErr *CamofoxHTTPError
	return errors.As(err, &httpErr) && (httpErr.StatusCode == http.StatusNotFound || httpErr.StatusCode == http.StatusGone)
}

type camofoxTab struct {
	TargetID   string `json:"targetId,omitempty"`
	TabID      string `json:"tabId"`
	URL        string `json:"url"`
	Title      string `json:"title"`
	ListItemID string `json:"listItemId,omitempty"`
	SessionKey string `json:"sessionKey,omitempty"`
}

func (t camofoxTab) groupKey() string {
	if t.ListItemID != "" {
		return t.ListItemID
	}
	return t.SessionKey
}

type camofoxNavigateResp struct {
	OK           bool   `json:"ok,omitempty"`
	TabID        string `json:"tabId"`
	URL          string `json:"url"`
	HTTPStatus   int    `json:"httpStatus,omitempty"`
	NavigationOK bool   `json:"navigationOk,omitempty"`
}

type camofoxListTabsResp struct {
	Running bool         `json:"running"`
	Tabs    []camofoxTab `json:"tabs"`
}

type camofoxSnapshotResp struct {
	URL        string `json:"url"`
	Snapshot   string `json:"snapshot"`
	RefsCount  int    `json:"refsCount"`
	Truncated  bool   `json:"truncated"`
	TotalChars int    `json:"totalChars"`
	HasMore    bool   `json:"hasMore"`
	NextOffset int    `json:"nextOffset"`
}

type camofoxBackResp struct {
	OK  bool   `json:"ok"`
	URL string `json:"url"`
}

type camofoxWaitResp struct {
	OK    bool `json:"ok"`
	Ready bool `json:"ready"`
}

type camofoxClient struct {
	httpClient *http.Client
}

func newCamofoxClient(httpClient *http.Client) *camofoxClient {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultCamofoxTimeout}
	}
	return &camofoxClient{httpClient: httpClient}
}

func (c *camofoxClient) doRequest(ctx context.Context, prof config.BrowserProfileConfig, method, relPath string, payload any) (*http.Response, error) {
	base := strings.TrimRight(strings.TrimSpace(prof.RestURL), "/")
	if base == "" {
		return nil, errors.New("browser profile has no rest_url configured")
	}
	fullURL := base + relPath

	var bodyBytes []byte
	if payload != nil {
		var err error
		bodyBytes, err = json.Marshal(payload)
		if err != nil {
			return nil, fmt.Errorf("marshal camofox request: %w", err)
		}
	}

	for attempt := 0; attempt <= maxColdStartRetries; attempt++ {
		var bodyReader io.Reader
		if bodyBytes != nil {
			bodyReader = bytes.NewReader(bodyBytes)
		}
		req, err := http.NewRequestWithContext(ctx, method, fullURL, bodyReader)
		if err != nil {
			return nil, err
		}
		if bodyBytes != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if key := strings.TrimSpace(prof.AccessKey); key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return nil, err
		}

		if resp.StatusCode == http.StatusServiceUnavailable && attempt < maxColdStartRetries {
			delay := parseRetryAfter(resp.Header.Get("Retry-After"))
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxCamofoxErrorBytes))
			_ = resp.Body.Close()

			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			case <-timer.C:
				continue
			}
		}

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			rawErr, _ := io.ReadAll(io.LimitReader(resp.Body, maxCamofoxErrorBytes))
			_ = resp.Body.Close()
			return nil, &CamofoxHTTPError{
				StatusCode: resp.StatusCode,
				Message:    extractCamofoxErrorMessage(rawErr),
			}
		}
		return resp, nil
	}

	return nil, errors.New("camofox cold-start retries exhausted")
}

func (c *camofoxClient) doJSON(ctx context.Context, prof config.BrowserProfileConfig, method, relPath string, payload any, out any) error {
	resp, err := c.doRequest(ctx, prof, method, relPath, payload)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024*1024))
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func (c *camofoxClient) CreateTab(ctx context.Context, prof config.BrowserProfileConfig, sessionKey, targetURL string) (camofoxNavigateResp, error) {
	body := map[string]any{
		"userId":     prof.UserID,
		"sessionKey": sessionKey,
	}
	if strings.TrimSpace(targetURL) != "" {
		body["url"] = strings.TrimSpace(targetURL)
	}
	var out camofoxNavigateResp
	if err := c.doJSON(ctx, prof, http.MethodPost, "/tabs", body, &out); err != nil {
		return camofoxNavigateResp{}, err
	}
	return out, nil
}

func (c *camofoxClient) Navigate(ctx context.Context, prof config.BrowserProfileConfig, tabID, sessionKey, targetURL string) (camofoxNavigateResp, error) {
	body := map[string]any{
		"userId":     prof.UserID,
		"url":        strings.TrimSpace(targetURL),
		"sessionKey": sessionKey,
	}
	var out camofoxNavigateResp
	if err := c.doJSON(ctx, prof, http.MethodPost, "/tabs/"+url.PathEscape(tabID)+"/navigate", body, &out); err != nil {
		return camofoxNavigateResp{}, err
	}
	if out.TabID == "" {
		out.TabID = tabID
	}
	return out, nil
}

func (c *camofoxClient) ListTabs(ctx context.Context, prof config.BrowserProfileConfig) ([]camofoxTab, error) {
	q := url.Values{}
	q.Set("userId", prof.UserID)
	var out camofoxListTabsResp
	if err := c.doJSON(ctx, prof, http.MethodGet, "/tabs?"+q.Encode(), nil, &out); err != nil {
		return nil, err
	}
	return out.Tabs, nil
}

func (c *camofoxClient) CloseTab(ctx context.Context, prof config.BrowserProfileConfig, tabID string) error {
	q := url.Values{}
	q.Set("userId", prof.UserID)
	return c.doJSON(ctx, prof, http.MethodDelete, "/tabs/"+url.PathEscape(tabID)+"?"+q.Encode(), nil, nil)
}

func (c *camofoxClient) CloseTabGroup(ctx context.Context, prof config.BrowserProfileConfig, sessionKey string) error {
	q := url.Values{}
	q.Set("userId", prof.UserID)
	return c.doJSON(ctx, prof, http.MethodDelete, "/tabs/group/"+url.PathEscape(sessionKey)+"?"+q.Encode(), nil, nil)
}

func (c *camofoxClient) Snapshot(ctx context.Context, prof config.BrowserProfileConfig, tabID string, offset int) (camofoxSnapshotResp, error) {
	q := url.Values{}
	q.Set("userId", prof.UserID)
	q.Set("format", "text")
	if offset > 0 {
		q.Set("offset", strconv.Itoa(offset))
	} else {
		q.Set("offset", "0")
	}
	var out camofoxSnapshotResp
	if err := c.doJSON(ctx, prof, http.MethodGet, "/tabs/"+url.PathEscape(tabID)+"/snapshot?"+q.Encode(), nil, &out); err != nil {
		return camofoxSnapshotResp{}, err
	}
	return out, nil
}

// FullSnapshot joins the parts that Camofox splits a long snapshot into. Every
// part of a long snapshot also ends with a line break and the end of the page.
// Offsets count UTF-16 units, as JavaScript does.
func (c *camofoxClient) FullSnapshot(ctx context.Context, prof config.BrowserProfileConfig, tabID string) (camofoxSnapshotResp, error) {
	first, err := c.Snapshot(ctx, prof, tabID, 0)
	if err != nil || !first.Truncated {
		return first, err
	}
	var whole []uint16
	part := first
	for part.HasMore && part.NextOffset > len(whole) {
		units := utf16.Encode([]rune(part.Snapshot))
		whole = append(whole, units[:min(part.NextOffset-len(whole), len(units))]...)
		if part, err = c.Snapshot(ctx, prof, tabID, len(whole)); err != nil {
			return camofoxSnapshotResp{}, err
		}
	}
	units := utf16.Encode([]rune(part.Snapshot))
	tail := units[max(len(units)-snapshotTailChars, 0):]
	whole = append(whole, units[:max(len(units)-len(tail)-1, 0)]...)
	whole = append(whole[:min(len(whole), max(part.TotalChars-len(tail), 0))], tail...)
	first.Snapshot = string(utf16.Decode(whole))
	return first, nil
}

func (c *camofoxClient) Click(ctx context.Context, prof config.BrowserProfileConfig, tabID, ref string, doubleClick bool) error {
	body := map[string]any{
		"userId": prof.UserID,
		"ref":    ref,
	}
	if doubleClick {
		body["doubleClick"] = true
	}
	return c.doJSON(ctx, prof, http.MethodPost, "/tabs/"+url.PathEscape(tabID)+"/click", body, nil)
}

func (c *camofoxClient) Type(ctx context.Context, prof config.BrowserProfileConfig, tabID, ref, text string, clearField, submit bool) error {
	body := map[string]any{
		"userId": prof.UserID,
		"ref":    ref,
		"text":   text,
	}
	if clearField {
		body["clear"] = true
	}
	if submit {
		body["submit"] = true
	}
	return c.doJSON(ctx, prof, http.MethodPost, "/tabs/"+url.PathEscape(tabID)+"/type", body, nil)
}

func (c *camofoxClient) Press(ctx context.Context, prof config.BrowserProfileConfig, tabID, key string) error {
	body := map[string]any{
		"userId": prof.UserID,
		"key":    key,
	}
	return c.doJSON(ctx, prof, http.MethodPost, "/tabs/"+url.PathEscape(tabID)+"/press", body, nil)
}

// Select maps Attaché's value parameter to Camofox v1.19.0's required "option" field.
func (c *camofoxClient) Select(ctx context.Context, prof config.BrowserProfileConfig, tabID, ref, value string) error {
	body := map[string]any{
		"userId": prof.UserID,
		"ref":    ref,
		"option": value,
	}
	return c.doJSON(ctx, prof, http.MethodPost, "/tabs/"+url.PathEscape(tabID)+"/select", body, nil)
}

func (c *camofoxClient) Scroll(ctx context.Context, prof config.BrowserProfileConfig, tabID, direction string, amount int) error {
	if direction == "" {
		direction = "down"
	}
	if amount <= 0 {
		amount = 500
	}
	body := map[string]any{
		"userId":    prof.UserID,
		"direction": direction,
		"amount":    amount,
	}
	return c.doJSON(ctx, prof, http.MethodPost, "/tabs/"+url.PathEscape(tabID)+"/scroll", body, nil)
}

func (c *camofoxClient) Back(ctx context.Context, prof config.BrowserProfileConfig, tabID string) (camofoxBackResp, error) {
	body := map[string]any{
		"userId": prof.UserID,
	}
	var out camofoxBackResp
	if err := c.doJSON(ctx, prof, http.MethodPost, "/tabs/"+url.PathEscape(tabID)+"/back", body, &out); err != nil {
		return camofoxBackResp{}, err
	}
	return out, nil
}

func (c *camofoxClient) WaitPageReady(ctx context.Context, prof config.BrowserProfileConfig, tabID string, timeoutMS int) (camofoxWaitResp, error) {
	if timeoutMS <= 0 {
		timeoutMS = 10000
	}
	body := map[string]any{
		"userId":  prof.UserID,
		"timeout": timeoutMS,
	}
	var out camofoxWaitResp
	if err := c.doJSON(ctx, prof, http.MethodPost, "/tabs/"+url.PathEscape(tabID)+"/wait", body, &out); err != nil {
		return camofoxWaitResp{}, err
	}
	return out, nil
}

// Screenshot fetches raw image/png bytes directly from Camofox v1.19.0 /tabs/:tabId/screenshot.
func (c *camofoxClient) Screenshot(ctx context.Context, prof config.BrowserProfileConfig, tabID string, fullPage bool) ([]byte, string, error) {
	q := url.Values{}
	q.Set("userId", prof.UserID)
	q.Set("fullPage", strconv.FormatBool(fullPage))
	resp, err := c.doRequest(ctx, prof, http.MethodGet, "/tabs/"+url.PathEscape(tabID)+"/screenshot?"+q.Encode(), nil)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxCamofoxImageBytes))
	if err != nil {
		return nil, "", fmt.Errorf("read camofox screenshot bytes: %w", err)
	}
	mimeType := strings.TrimSpace(strings.Split(resp.Header.Get("Content-Type"), ";")[0])
	if mimeType == "" {
		mimeType = "image/png"
	}
	return data, mimeType, nil
}

// BringSessionFront raises the browser window for prof.UserID before tab activation.
// Older Camofox servers without /sessions/:userId/front return 404/405/501, which are ignored.
func (c *camofoxClient) BringSessionFront(ctx context.Context, prof config.BrowserProfileConfig) error {
	err := c.doJSON(ctx, prof, http.MethodPost, "/sessions/"+url.PathEscape(prof.UserID)+"/front", nil, nil)
	if err != nil {
		var httpErr *CamofoxHTTPError
		if errors.As(err, &httpErr) && (httpErr.StatusCode == http.StatusNotFound ||
			httpErr.StatusCode == http.StatusMethodNotAllowed ||
			httpErr.StatusCode == http.StatusNotImplemented) {
			return nil
		}
		return err
	}
	return nil
}

// ActivateTab brings tabID to the front in Camofox v1.19.0 and refreshes tab activity.
func (c *camofoxClient) ActivateTab(ctx context.Context, prof config.BrowserProfileConfig, tabID string) error {
	body := map[string]any{
		"userId": prof.UserID,
	}
	return c.doJSON(ctx, prof, http.MethodPost, "/tabs/"+url.PathEscape(tabID)+"/activate", body, nil)
}

// KeepAliveTab polls /tabs/:tabId/downloads without consume=true so Camofox
// refreshes both session.lastAccess and tabState.toolCalls with zero DOM or focus side effects.
func (c *camofoxClient) KeepAliveTab(ctx context.Context, prof config.BrowserProfileConfig, tabID string) error {
	q := url.Values{}
	q.Set("userId", prof.UserID)
	return c.doJSON(ctx, prof, http.MethodGet, "/tabs/"+url.PathEscape(tabID)+"/downloads?"+q.Encode(), nil, nil)
}

// SaveStorageState triggers Camofox's persistence plugin to flush cookies and
// localStorage to disk. Response bytes contain session cookies and are discarded without logging.
func (c *camofoxClient) SaveStorageState(ctx context.Context, prof config.BrowserProfileConfig) error {
	resp, err := c.doRequest(ctx, prof, http.MethodGet, "/sessions/"+url.PathEscape(prof.UserID)+"/storage_state", nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}

func parseRetryAfter(raw string) time.Duration {
	if secs, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil && secs > 0 {
		d := time.Duration(secs) * time.Second
		if d > maxColdStartRetryDelay {
			return maxColdStartRetryDelay
		}
		return d
	}
	return 500 * time.Millisecond
}

func extractCamofoxErrorMessage(raw []byte) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return ""
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err == nil {
		if msg, ok := parsed["error"].(string); ok && strings.TrimSpace(msg) != "" {
			return strings.TrimSpace(msg)
		}
		if msg, ok := parsed["message"].(string); ok && strings.TrimSpace(msg) != "" {
			return strings.TrimSpace(msg)
		}
	}
	return trimmed
}
