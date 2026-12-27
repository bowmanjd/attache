package browser

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bowmanjd/attache/internal/agent"
	"github.com/bowmanjd/attache/internal/chat"
	"github.com/bowmanjd/attache/internal/config"
	"github.com/bowmanjd/attache/internal/events"
	"github.com/bowmanjd/attache/internal/models"
	"github.com/bowmanjd/attache/internal/store"
	"github.com/bowmanjd/attache/internal/voice"
)

const (
	defaultSelectorPollInterval = 200 * time.Millisecond
	tabWatchInterval            = 5 * time.Second
	memberTabGroup              = "attache-member"
	maxWaitDuration             = 30 * time.Second
	helpRequestInstruction      = "Help request posted. Briefly tell the user what you need in the browser and end your turn without calling more browser tools."
)

var (
	ErrProfileNotFound = errors.New("browser profile not found")
	ErrVNCUnavailable  = errors.New("browser VNC display is unavailable")
	ErrInvalidInput    = errors.New("invalid browser input")
	ErrForbidden       = errors.New("forbidden")
	ErrNoActiveTab     = errors.New("no open tab for this conversation; call browser_navigate first")
	ErrTabNotInGroup   = errors.New("tab does not belong to this conversation")
)

type InUserDrivenModeError struct {
	Profile           string
	Driver            string
	DriverDisplayName string
	ConversationID    string
}

func (e InUserDrivenModeError) Error() string {
	name := strings.TrimSpace(e.DriverDisplayName)
	if name == "" {
		name = e.Driver
	}
	if name == "" {
		name = "A Member"
	}
	return fmt.Sprintf("%s is driving the browser right now. Wait until they hand back before using browser tools.", name)
}

type AlreadyDrivingError struct {
	Profile           string
	Driver            string
	DriverDisplayName string
}

func (e AlreadyDrivingError) Error() string {
	name := strings.TrimSpace(e.DriverDisplayName)
	if name == "" {
		name = e.Driver
	}
	return fmt.Sprintf("%s is already driving this browser.", name)
}

type VisionRequiredError struct {
	ActiveDisplayName string
	VisionModels      []models.CatalogModel
}

func (e VisionRequiredError) Error() string {
	if e.ActiveDisplayName != "" {
		return fmt.Sprintf("The active model (%s) cannot read images, so browser_screenshot is unavailable. Use browser_snapshot instead, or ask the user to switch to a vision-capable model.", e.ActiveDisplayName)
	}
	return "The active model cannot read images, so browser_screenshot is unavailable. Use browser_snapshot instead, or ask the user to switch to a vision-capable model."
}

type WaitTimeoutError struct {
	Selector string
}

func (e WaitTimeoutError) Error() string {
	return fmt.Sprintf("timed out waiting for %q to appear on the page", e.Selector)
}

type Options struct {
	Config                *config.Config
	Roster                *config.MemberRoster
	Profiles              map[string]config.BrowserProfileConfig
	Store                 *store.Store
	Chat                  *chat.Service
	Hub                   *events.Hub
	Announcer             *voice.Announcer
	HTTPClient            *http.Client
	DriveDisconnectExpiry time.Duration
	KeepAliveInterval     time.Duration
	SelectorPollInterval  time.Duration
}

type ProfileStatus struct {
	Profile           string   `json:"profile"`
	Mode              string   `json:"mode"` // "idle", "watched", "driving"
	Driving           bool     `json:"driving"`
	Driver            string   `json:"driver,omitempty"`
	DriverDisplayName string   `json:"driver_display_name,omitempty"`
	ConversationID    string   `json:"conversation_id,omitempty"`
	ActiveTabID       string   `json:"active_tab_id,omitempty"`
	StartedAt         string   `json:"started_at,omitempty"`
	DriverConnected   bool     `json:"driver_connected,omitempty"`
	Watchers          int      `json:"watchers,omitempty"`
	NoTabs            bool     `json:"no_tabs,omitempty"` // Checked only while somebody is viewing.
	NeedsHelp         bool     `json:"needs_help,omitempty"`
	HelpConvIDs       []string `json:"help_conversation_ids,omitempty"`
}

type TabInfo struct {
	TabID  string `json:"tab_id"`
	URL    string `json:"url"`
	Title  string `json:"title,omitempty"`
	Active bool   `json:"active"`
}

type NavigateRequest struct {
	URL   string `json:"url"`
	TabID string `json:"tab_id,omitempty"`
}

type NavigateResult struct {
	OK           bool   `json:"ok"`
	TabID        string `json:"tab_id"`
	URL          string `json:"url"`
	HTTPStatus   int    `json:"http_status,omitempty"`
	NavigationOK bool   `json:"navigation_ok,omitempty"`
}

type SnapshotRequest struct {
	TabID  string `json:"tab_id,omitempty"`
	Offset int    `json:"offset,omitempty"`
}

type SnapshotResult struct {
	TabID      string `json:"tab_id"`
	URL        string `json:"url"`
	Snapshot   string `json:"snapshot"`
	RefsCount  int    `json:"refs_count"`
	Truncated  bool   `json:"truncated"`
	TotalChars int    `json:"total_chars"`
	HasMore    bool   `json:"has_more"`
	NextOffset int    `json:"next_offset"`
}

type ClickRequest struct {
	Ref         string `json:"ref"`
	TabID       string `json:"tab_id,omitempty"`
	DoubleClick bool   `json:"double_click,omitempty"`
}

type TypeRequest struct {
	Ref    string `json:"ref"`
	Text   string `json:"text"`
	TabID  string `json:"tab_id,omitempty"`
	Clear  bool   `json:"clear,omitempty"`
	Submit bool   `json:"submit,omitempty"`
}

type PressRequest struct {
	Key   string `json:"key"`
	TabID string `json:"tab_id,omitempty"`
}

type SelectRequest struct {
	Ref   string `json:"ref"`
	Value string `json:"value"`
	TabID string `json:"tab_id,omitempty"`
}

type ScrollRequest struct {
	Direction string `json:"direction"`
	Amount    int    `json:"amount,omitempty"`
	TabID     string `json:"tab_id,omitempty"`
}

type BackRequest struct {
	TabID string `json:"tab_id,omitempty"`
}

type BackResult struct {
	OK    bool   `json:"ok"`
	TabID string `json:"tab_id"`
	URL   string `json:"url"`
}

type WaitRequest struct {
	Selector string `json:"selector,omitempty"`
	MS       int    `json:"ms,omitempty"`
	TabID    string `json:"tab_id,omitempty"`
}

type WaitResult struct {
	OK      bool   `json:"ok"`
	TabID   string `json:"tab_id"`
	Ready   bool   `json:"ready"`
	Matched bool   `json:"matched,omitempty"`
}

type ScreenshotRequest struct {
	TabID    string `json:"tab_id,omitempty"`
	FullPage bool   `json:"full_page,omitempty"`
}

type ScreenshotResult struct {
	TabID     string `json:"tab_id"`
	MimeType  string `json:"mime_type"`
	Data      string `json:"data"`
	SizeBytes int    `json:"size_bytes"`
}

type TabsRequest struct {
	Action string `json:"action"` // "list", "open", "close", "activate"
	TabID  string `json:"tab_id,omitempty"`
	URL    string `json:"url,omitempty"`
}

type TabsResult struct {
	Action string    `json:"action"`
	TabID  string    `json:"tab_id,omitempty"`
	URL    string    `json:"url,omitempty"`
	Tabs   []TabInfo `json:"tabs,omitempty"`
}

type RequestHelpRequest struct {
	Reason string `json:"reason"`
	URL    string `json:"url,omitempty"`
	TabID  string `json:"tab_id,omitempty"`
}

type RequestHelpResult struct {
	OK          bool   `json:"ok"`
	MessageID   int64  `json:"message_id"`
	TabID       string `json:"tab_id,omitempty"`
	Instruction string `json:"instruction"`
}

type profileState struct {
	driving           bool
	handingBack       bool
	driver            string
	driverDisplayName string
	conversationID    string
	startedAt         time.Time
	driverConnected   bool
	watchers          int
	memberConns       map[string]int
	keepAliveCancel   context.CancelFunc
	expiryTimer       *time.Timer
	expirySeq         uint64
	waitingHelp       map[string]bool
	noTabs            bool
	tabWatchCancel    context.CancelFunc
}

// Service manages Browser Profiles, Camofox v1.19.0 REST proxying, per-Conversation
// tab-group tracking, and single-driver User-Driven Browsing locks.
type Service struct {
	cfg                   *config.Config
	roster                *config.MemberRoster
	store                 *store.Store
	chat                  *chat.Service
	hub                   *events.Hub
	announcer             *voice.Announcer
	client                *camofoxClient
	driveDisconnectExpiry time.Duration
	keepAliveInterval     time.Duration
	selectorPollInterval  time.Duration

	bgCtx    context.Context
	bgCancel context.CancelFunc
	bgWG     sync.WaitGroup

	mu       sync.Mutex
	closed   bool
	profiles map[string]config.BrowserProfileConfig
	states   map[string]*profileState
	convTabs map[string]string
}

func NewService(opts Options) *Service {
	cfg := opts.Config
	if cfg == nil {
		cfg = config.Default()
	}

	profiles := make(map[string]config.BrowserProfileConfig)
	if len(opts.Profiles) > 0 {
		defaultKey := cfg.BrowserAccessKey()
		for k, v := range opts.Profiles {
			key := strings.ToLower(strings.TrimSpace(k))
			if key == "" {
				continue
			}
			if v.UserID == "" {
				v.UserID = key
			}
			if v.AccessKey == "" {
				v.AccessKey = defaultKey
			}
			profiles[key] = v
		}
	} else {
		for k, v := range cfg.ResolveBrowserProfiles(opts.Roster) {
			profiles[k] = v
		}
	}

	driveExpiry := opts.DriveDisconnectExpiry
	if driveExpiry <= 0 {
		driveExpiry = cfg.Browser.DriveDisconnectExpiry.Duration
	}
	if driveExpiry <= 0 {
		driveExpiry = config.DefaultDriveExpiry
	}

	keepAlive := opts.KeepAliveInterval
	if keepAlive <= 0 {
		keepAlive = cfg.Browser.KeepAliveInterval.Duration
	}
	if keepAlive <= 0 {
		keepAlive = config.DefaultBrowserKeepAlive
	}

	pollInterval := opts.SelectorPollInterval
	if pollInterval <= 0 {
		pollInterval = defaultSelectorPollInterval
	}

	states := make(map[string]*profileState, len(profiles))
	for name := range profiles {
		states[name] = &profileState{
			waitingHelp: make(map[string]bool),
			memberConns: make(map[string]int),
		}
	}

	bgCtx, bgCancel := context.WithCancel(context.Background())
	return &Service{
		cfg:                   cfg,
		roster:                opts.Roster,
		store:                 opts.Store,
		chat:                  opts.Chat,
		hub:                   opts.Hub,
		announcer:             opts.Announcer,
		client:                newCamofoxClient(opts.HTTPClient),
		driveDisconnectExpiry: driveExpiry,
		keepAliveInterval:     keepAlive,
		selectorPollInterval:  pollInterval,
		bgCtx:                 bgCtx,
		bgCancel:              bgCancel,
		profiles:              profiles,
		states:                states,
		convTabs:              make(map[string]string),
	}
}

func (s *Service) Enabled() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.profiles) > 0
}

func (s *Service) HasProfile(profile string) bool {
	if s == nil {
		return false
	}
	key := strings.ToLower(strings.TrimSpace(profile))
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.profiles[key]
	return ok
}

func (s *Service) Profiles() []string {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	out := make([]string, 0, len(s.profiles))
	for k := range s.profiles {
		out = append(out, k)
	}
	s.mu.Unlock()
	sort.Strings(out)
	return out
}

func (s *Service) ProfileConfig(profile string) (config.BrowserProfileConfig, bool) {
	if s == nil {
		return config.BrowserProfileConfig{}, false
	}
	key := strings.ToLower(strings.TrimSpace(profile))
	s.mu.Lock()
	defer s.mu.Unlock()
	cfg, ok := s.profiles[key]
	return cfg, ok
}

func (s *Service) Close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.closed = true
	for _, st := range s.states {
		if st.keepAliveCancel != nil {
			st.keepAliveCancel()
			st.keepAliveCancel = nil
		}
		if st.expiryTimer != nil {
			st.expiryTimer.Stop()
			st.expiryTimer = nil
		}
	}
	s.mu.Unlock()
	s.bgCancel()
	s.bgWG.Wait()
}

func (s *Service) lookupProfileForAgent(scope agent.CallbackScope) (string, config.BrowserProfileConfig, error) {
	profName := strings.ToLower(strings.TrimSpace(scope.BrowserProfile))
	if profName == "" {
		profName = strings.ToLower(strings.TrimSpace(scope.Owner))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	profCfg, ok := s.profiles[profName]
	if !ok {
		return "", config.BrowserProfileConfig{}, fmt.Errorf("%w: %s", ErrProfileNotFound, profName)
	}
	st := s.states[profName]
	if st != nil && st.driving {
		return "", config.BrowserProfileConfig{}, InUserDrivenModeError{
			Profile:           profName,
			Driver:            st.driver,
			DriverDisplayName: st.driverDisplayName,
			ConversationID:    st.conversationID,
		}
	}
	return profName, profCfg, nil
}

func (s *Service) resolveTabID(ctx context.Context, profCfg config.BrowserProfileConfig, convID, requestedTabID string) (string, error) {
	reqTab := strings.TrimSpace(requestedTabID)
	if reqTab != "" {
		s.mu.Lock()
		cur := s.convTabs[convID]
		s.mu.Unlock()
		if cur == reqTab {
			return reqTab, nil
		}
		tabs, err := s.client.ListTabs(ctx, profCfg)
		if err != nil {
			return "", err
		}
		for _, t := range tabs {
			if t.TabID == reqTab && t.groupKey() == convID {
				return reqTab, nil
			}
		}
		return "", ErrTabNotInGroup
	}

	s.mu.Lock()
	tracked := s.convTabs[convID]
	s.mu.Unlock()
	if tracked != "" {
		return tracked, nil
	}

	tabs, err := s.client.ListTabs(ctx, profCfg)
	if err != nil {
		return "", err
	}
	for _, t := range tabs {
		if t.groupKey() == convID && t.TabID != "" {
			s.setActiveTab(convID, t.TabID)
			return t.TabID, nil
		}
	}
	return "", ErrNoActiveTab
}

func (s *Service) setActiveTab(convID, tabID string) {
	s.mu.Lock()
	if tabID == "" {
		delete(s.convTabs, convID)
	} else {
		s.convTabs[convID] = tabID
	}
	s.mu.Unlock()
}

func (s *Service) activeTabForConversation(convID string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.convTabs[convID]
}

// --- Agent Browser Tools (/internal/agent/browser/*) ---

func (s *Service) Navigate(ctx context.Context, scope agent.CallbackScope, req NavigateRequest) (NavigateResult, error) {
	_, profCfg, err := s.lookupProfileForAgent(scope)
	if err != nil {
		return NavigateResult{}, err
	}
	targetURL := strings.TrimSpace(req.URL)
	if targetURL == "" {
		return NavigateResult{}, fmt.Errorf("%w: url is required", ErrInvalidInput)
	}

	var tabID string
	if strings.TrimSpace(req.TabID) != "" {
		tabID, err = s.resolveTabID(ctx, profCfg, scope.ConversationID, req.TabID)
		if err != nil {
			return NavigateResult{}, err
		}
	} else {
		tabID = s.activeTabForConversation(scope.ConversationID)
		if tabID == "" {
			// Check if Camofox already has a tab for this Conversation (e.g. after gateway restart).
			if tabs, lerr := s.client.ListTabs(ctx, profCfg); lerr == nil {
				for _, t := range tabs {
					if t.groupKey() == scope.ConversationID && t.TabID != "" {
						tabID = t.TabID
						break
					}
				}
			}
		}
	}

	var resp camofoxNavigateResp
	if tabID == "" {
		resp, err = s.client.CreateTab(ctx, profCfg, scope.ConversationID, targetURL)
	} else {
		resp, err = s.client.Navigate(ctx, profCfg, tabID, scope.ConversationID, targetURL)
		if isCamofoxTabGone(err) {
			resp, err = s.client.CreateTab(ctx, profCfg, scope.ConversationID, targetURL)
		}
	}
	if err != nil {
		return NavigateResult{}, err
	}
	if resp.TabID != "" {
		s.setActiveTab(scope.ConversationID, resp.TabID)
	}
	return NavigateResult{
		OK:           true,
		TabID:        resp.TabID,
		URL:          resp.URL,
		HTTPStatus:   resp.HTTPStatus,
		NavigationOK: resp.NavigationOK,
	}, nil
}

func (s *Service) Snapshot(ctx context.Context, scope agent.CallbackScope, req SnapshotRequest) (SnapshotResult, error) {
	_, profCfg, err := s.lookupProfileForAgent(scope)
	if err != nil {
		return SnapshotResult{}, err
	}
	tabID, err := s.resolveTabID(ctx, profCfg, scope.ConversationID, req.TabID)
	if err != nil {
		return SnapshotResult{}, err
	}
	snap, err := s.client.Snapshot(ctx, profCfg, tabID, req.Offset)
	if err != nil {
		return SnapshotResult{}, err
	}
	return SnapshotResult{
		TabID:      tabID,
		URL:        snap.URL,
		Snapshot:   snap.Snapshot,
		RefsCount:  snap.RefsCount,
		Truncated:  snap.Truncated,
		TotalChars: snap.TotalChars,
		HasMore:    snap.HasMore,
		NextOffset: snap.NextOffset,
	}, nil
}

func (s *Service) Click(ctx context.Context, scope agent.CallbackScope, req ClickRequest) (map[string]any, error) {
	_, profCfg, err := s.lookupProfileForAgent(scope)
	if err != nil {
		return nil, err
	}
	ref := strings.TrimSpace(req.Ref)
	if ref == "" {
		return nil, fmt.Errorf("%w: ref is required", ErrInvalidInput)
	}
	tabID, err := s.resolveTabID(ctx, profCfg, scope.ConversationID, req.TabID)
	if err != nil {
		return nil, err
	}
	if err := s.client.Click(ctx, profCfg, tabID, ref, req.DoubleClick); err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "tab_id": tabID, "ref": ref}, nil
}

func (s *Service) Type(ctx context.Context, scope agent.CallbackScope, req TypeRequest) (map[string]any, error) {
	_, profCfg, err := s.lookupProfileForAgent(scope)
	if err != nil {
		return nil, err
	}
	ref := strings.TrimSpace(req.Ref)
	if ref == "" {
		return nil, fmt.Errorf("%w: ref is required", ErrInvalidInput)
	}
	tabID, err := s.resolveTabID(ctx, profCfg, scope.ConversationID, req.TabID)
	if err != nil {
		return nil, err
	}
	if err := s.client.Type(ctx, profCfg, tabID, ref, req.Text, req.Clear, req.Submit); err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "tab_id": tabID, "ref": ref}, nil
}

func (s *Service) Press(ctx context.Context, scope agent.CallbackScope, req PressRequest) (map[string]any, error) {
	_, profCfg, err := s.lookupProfileForAgent(scope)
	if err != nil {
		return nil, err
	}
	key := strings.TrimSpace(req.Key)
	if key == "" {
		return nil, fmt.Errorf("%w: key is required", ErrInvalidInput)
	}
	tabID, err := s.resolveTabID(ctx, profCfg, scope.ConversationID, req.TabID)
	if err != nil {
		return nil, err
	}
	if err := s.client.Press(ctx, profCfg, tabID, key); err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "tab_id": tabID, "key": key}, nil
}

func (s *Service) Select(ctx context.Context, scope agent.CallbackScope, req SelectRequest) (map[string]any, error) {
	_, profCfg, err := s.lookupProfileForAgent(scope)
	if err != nil {
		return nil, err
	}
	ref := strings.TrimSpace(req.Ref)
	val := strings.TrimSpace(req.Value)
	if ref == "" || val == "" {
		return nil, fmt.Errorf("%w: ref and value are required", ErrInvalidInput)
	}
	tabID, err := s.resolveTabID(ctx, profCfg, scope.ConversationID, req.TabID)
	if err != nil {
		return nil, err
	}
	if err := s.client.Select(ctx, profCfg, tabID, ref, val); err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "tab_id": tabID, "ref": ref, "value": val}, nil
}

func (s *Service) Scroll(ctx context.Context, scope agent.CallbackScope, req ScrollRequest) (map[string]any, error) {
	_, profCfg, err := s.lookupProfileForAgent(scope)
	if err != nil {
		return nil, err
	}
	dir := strings.ToLower(strings.TrimSpace(req.Direction))
	switch dir {
	case "up", "down", "left", "right":
	default:
		return nil, fmt.Errorf("%w: direction must be up, down, left, or right", ErrInvalidInput)
	}
	tabID, err := s.resolveTabID(ctx, profCfg, scope.ConversationID, req.TabID)
	if err != nil {
		return nil, err
	}
	if err := s.client.Scroll(ctx, profCfg, tabID, dir, req.Amount); err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "tab_id": tabID, "direction": dir}, nil
}

func (s *Service) Back(ctx context.Context, scope agent.CallbackScope, req BackRequest) (BackResult, error) {
	_, profCfg, err := s.lookupProfileForAgent(scope)
	if err != nil {
		return BackResult{}, err
	}
	tabID, err := s.resolveTabID(ctx, profCfg, scope.ConversationID, req.TabID)
	if err != nil {
		return BackResult{}, err
	}
	resp, err := s.client.Back(ctx, profCfg, tabID)
	if err != nil {
		return BackResult{}, err
	}
	return BackResult{OK: true, TabID: tabID, URL: resp.URL}, nil
}

func (s *Service) Wait(ctx context.Context, scope agent.CallbackScope, req WaitRequest) (WaitResult, error) {
	_, profCfg, err := s.lookupProfileForAgent(scope)
	if err != nil {
		return WaitResult{}, err
	}
	tabID, err := s.resolveTabID(ctx, profCfg, scope.ConversationID, req.TabID)
	if err != nil {
		return WaitResult{}, err
	}

	selector := strings.TrimSpace(req.Selector)
	if selector == "" {
		waitDur := time.Duration(req.MS) * time.Millisecond
		if waitDur > maxWaitDuration {
			waitDur = maxWaitDuration
		}
		if waitDur > 0 {
			timer := time.NewTimer(waitDur)
			select {
			case <-ctx.Done():
				timer.Stop()
				return WaitResult{}, ctx.Err()
			case <-timer.C:
			}
		}
		timeoutMS := req.MS
		if timeoutMS <= 0 {
			timeoutMS = 10000
		}
		resp, err := s.client.WaitPageReady(ctx, profCfg, tabID, timeoutMS)
		if err != nil {
			return WaitResult{}, err
		}
		return WaitResult{OK: true, TabID: tabID, Ready: resp.Ready}, nil
	}

	// Camofox v1.19.0 /tabs/:tabId/wait ignores selector, so poll via evaluate (if enabled) or snapshot.
	timeout := time.Duration(req.MS) * time.Millisecond
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	if timeout > maxWaitDuration {
		timeout = maxWaitDuration
	}
	deadline := time.Now().Add(timeout)
	evalSupported := true
	lowerSel := strings.ToLower(selector)

	for {
		if _, _, err := s.lookupProfileForAgent(scope); err != nil {
			return WaitResult{}, err
		}
		if evalSupported {
			matched, supported, err := s.client.EvaluateSelector(ctx, profCfg, tabID, selector)
			if err != nil {
				return WaitResult{}, err
			}
			evalSupported = supported
			if supported && matched {
				return WaitResult{OK: true, TabID: tabID, Ready: true, Matched: true}, nil
			}
		}
		if !evalSupported {
			snap, err := s.client.Snapshot(ctx, profCfg, tabID, 0)
			if err != nil {
				return WaitResult{}, err
			}
			if strings.Contains(strings.ToLower(snap.Snapshot), lowerSel) {
				return WaitResult{OK: true, TabID: tabID, Ready: true, Matched: true}, nil
			}
		}

		if time.Now().After(deadline) {
			return WaitResult{}, WaitTimeoutError{Selector: selector}
		}
		sleepDur := s.selectorPollInterval
		if rem := time.Until(deadline); rem < sleepDur {
			sleepDur = rem
		}
		timer := time.NewTimer(sleepDur)
		select {
		case <-ctx.Done():
			timer.Stop()
			return WaitResult{}, ctx.Err()
		case <-timer.C:
		}
	}
}

func (s *Service) Screenshot(ctx context.Context, scope agent.CallbackScope, req ScreenshotRequest) (ScreenshotResult, error) {
	_, profCfg, err := s.lookupProfileForAgent(scope)
	if err != nil {
		return ScreenshotResult{}, err
	}

	// Gate vision capability before hitting Camofox /screenshot.
	if s.chat != nil {
		supportsImages, activeDisplay, visionModels, err := s.chat.ActiveModelVisionStatus(ctx, scope.ConversationID)
		if err != nil {
			return ScreenshotResult{}, err
		}
		if !supportsImages {
			return ScreenshotResult{}, VisionRequiredError{
				ActiveDisplayName: activeDisplay,
				VisionModels:      visionModels,
			}
		}
	}

	tabID, err := s.resolveTabID(ctx, profCfg, scope.ConversationID, req.TabID)
	if err != nil {
		return ScreenshotResult{}, err
	}
	rawPNG, mimeType, err := s.client.Screenshot(ctx, profCfg, tabID, req.FullPage)
	if err != nil {
		return ScreenshotResult{}, err
	}
	return ScreenshotResult{
		TabID:     tabID,
		MimeType:  mimeType,
		Data:      base64.StdEncoding.EncodeToString(rawPNG),
		SizeBytes: len(rawPNG),
	}, nil
}

func (s *Service) Tabs(ctx context.Context, scope agent.CallbackScope, req TabsRequest) (TabsResult, error) {
	_, profCfg, err := s.lookupProfileForAgent(scope)
	if err != nil {
		return TabsResult{}, err
	}

	action := strings.ToLower(strings.TrimSpace(req.Action))
	switch action {
	case "list":
		tabs, err := s.listConversationTabs(ctx, profCfg, scope.ConversationID)
		if err != nil {
			return TabsResult{}, err
		}
		return TabsResult{Action: "list", Tabs: tabs}, nil

	case "open":
		resp, err := s.client.CreateTab(ctx, profCfg, scope.ConversationID, req.URL)
		if err != nil {
			return TabsResult{}, err
		}
		s.setActiveTab(scope.ConversationID, resp.TabID)
		return TabsResult{Action: "open", TabID: resp.TabID, URL: resp.URL}, nil

	case "activate", "switch":
		target := strings.TrimSpace(req.TabID)
		if target == "" {
			return TabsResult{}, fmt.Errorf("%w: tab_id is required for activate", ErrInvalidInput)
		}
		tabID, err := s.resolveTabID(ctx, profCfg, scope.ConversationID, target)
		if err != nil {
			return TabsResult{}, err
		}
		if err := s.client.ActivateTab(ctx, profCfg, tabID); err != nil {
			return TabsResult{}, err
		}
		s.setActiveTab(scope.ConversationID, tabID)
		return TabsResult{Action: "activate", TabID: tabID}, nil

	case "close":
		tabID, err := s.resolveTabID(ctx, profCfg, scope.ConversationID, req.TabID)
		if err != nil {
			return TabsResult{}, err
		}
		if err := s.client.CloseTab(ctx, profCfg, tabID); err != nil {
			return TabsResult{}, err
		}
		if s.activeTabForConversation(scope.ConversationID) == tabID {
			s.setActiveTab(scope.ConversationID, "")
			if remaining, lerr := s.listConversationTabs(ctx, profCfg, scope.ConversationID); lerr == nil && len(remaining) > 0 {
				s.setActiveTab(scope.ConversationID, remaining[0].TabID)
			}
		}
		return TabsResult{Action: "close", TabID: tabID}, nil

	default:
		return TabsResult{}, fmt.Errorf("%w: action must be list, open, close, or activate", ErrInvalidInput)
	}
}

func (s *Service) listConversationTabs(ctx context.Context, profCfg config.BrowserProfileConfig, convID string) ([]TabInfo, error) {
	allTabs, err := s.client.ListTabs(ctx, profCfg)
	if err != nil {
		return nil, err
	}
	activeID := s.activeTabForConversation(convID)
	out := make([]TabInfo, 0)
	for _, t := range allTabs {
		if t.groupKey() != convID {
			continue
		}
		out = append(out, TabInfo{
			TabID:  t.TabID,
			URL:    t.URL,
			Title:  t.Title,
			Active: t.TabID != "" && t.TabID == activeID,
		})
	}
	if activeID == "" && len(out) > 0 {
		out[0].Active = true
		s.setActiveTab(convID, out[0].TabID)
	}
	return out, nil
}

// RequestHelp handles POST /internal/agent/browser/request-help (request_user_driven_browsing).
func (s *Service) RequestHelp(ctx context.Context, scope agent.CallbackScope, req RequestHelpRequest) (RequestHelpResult, error) {
	profName, profCfg, err := s.lookupProfileForAgent(scope)
	if err != nil {
		return RequestHelpResult{}, err
	}

	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		return RequestHelpResult{}, fmt.Errorf("%w: reason is required", ErrInvalidInput)
	}

	// Resolve and raise the Conversation's target tab if one exists.
	var tabID string
	if resolved, rerr := s.resolveTabID(ctx, profCfg, scope.ConversationID, req.TabID); rerr == nil && resolved != "" {
		tabID = resolved
		s.setActiveTab(scope.ConversationID, tabID)
		if ferr := s.client.BringSessionFront(ctx, profCfg); ferr != nil {
			slog.Warn("bring session front on browser help request failed", "profile", profName, "error", ferr)
		}
		if aerr := s.client.ActivateTab(ctx, profCfg, tabID); aerr != nil {
			slog.Warn("activate tab on browser help request failed", "profile", profName, "tab_id", tabID, "error", aerr)
		}
	}

	s.mu.Lock()
	if st := s.states[profName]; st != nil {
		st.waitingHelp[scope.ConversationID] = true
	}
	s.mu.Unlock()

	body := reason
	if u := strings.TrimSpace(req.URL); u != "" {
		body = fmt.Sprintf("%s\n\nURL: %s", reason, u)
	}

	var msgID int64
	if s.chat != nil {
		msg, err := s.chat.NotifyBrowserHelpRequest(ctx, scope.ConversationID, body)
		if err != nil {
			return RequestHelpResult{}, err
		}
		msgID = msg.ID
	}

	if s.store != nil {
		_ = s.store.MarkActiveVoiceTasksNeedsBrowser(ctx, scope.ConversationID, voice.CapAnnouncement(reason))
	}

	// Announce once on the originating voice satellite if voice-originated.
	origin := strings.TrimSpace(scope.Origin)
	satID := strings.TrimSpace(scope.VoiceSatelliteID)
	if (origin == "" || satID == "") && s.chat != nil {
		if conv, cerr := s.chat.GetConversationInternal(ctx, scope.ConversationID); cerr == nil {
			if origin == "" {
				origin = conv.Origin
			}
			if satID == "" && conv.VoiceSatelliteID != nil {
				satID = strings.TrimSpace(*conv.VoiceSatelliteID)
			}
		}
	}
	if (origin == "voice_delegation" || origin == "voice_live") && s.announcer != nil {
		spoken := voice.CapAnnouncement("Atty needs your help in Attaché to continue in the browser: " + reason)
		s.announcer.Announce(satID, spoken)
	}

	s.broadcastStatus(profName)

	return RequestHelpResult{
		OK:          true,
		MessageID:   msgID,
		TabID:       tabID,
		Instruction: helpRequestInstruction,
	}, nil
}

// --- User-Driven Browsing Lock & Status (/api/v1/browser/{profile}/*) ---

func (s *Service) Status(profile string) (ProfileStatus, error) {
	key := strings.ToLower(strings.TrimSpace(profile))
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.profiles[key]; !ok {
		return ProfileStatus{}, fmt.Errorf("%w: %s", ErrProfileNotFound, profile)
	}
	return s.statusLocked(key), nil
}

func (s *Service) statusLocked(profile string) ProfileStatus {
	st := s.states[profile]
	ps := ProfileStatus{
		Profile: profile,
		Mode:    "idle",
	}
	if st == nil {
		return ps
	}
	ps.Watchers = st.watchers
	ps.NoTabs = st.noTabs
	if st.driving {
		ps.Mode = "driving"
		ps.Driving = true
		ps.Driver = st.driver
		ps.DriverDisplayName = st.driverDisplayName
		ps.ConversationID = st.conversationID
		ps.DriverConnected = st.driverConnected
		if !st.startedAt.IsZero() {
			ps.StartedAt = st.startedAt.UTC().Format(time.RFC3339)
		}
		if st.conversationID != "" {
			ps.ActiveTabID = s.convTabs[st.conversationID]
		}
	} else if st.watchers > 0 {
		ps.Mode = "watched"
	}
	if len(st.waitingHelp) > 0 {
		ps.NeedsHelp = true
		ids := make([]string, 0, len(st.waitingHelp))
		for id := range st.waitingHelp {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		ps.HelpConvIDs = ids
	}
	return ps
}

func (s *Service) StartDriving(ctx context.Context, profile, memberID, conversationID string) (ProfileStatus, error) {
	key := strings.ToLower(strings.TrimSpace(profile))
	member := strings.TrimSpace(memberID)
	convID := strings.TrimSpace(conversationID)
	displayName := s.memberDisplayName(member)

	profCfg, ok := s.ProfileConfig(key)
	if !ok {
		return ProfileStatus{}, fmt.Errorf("%w: %s", ErrProfileNotFound, profile)
	}
	s.mu.Lock()
	st := s.states[key]
	err := drivenByOther(key, st, member)
	tabConvID := convID
	if tabConvID == "" && st.driving {
		tabConvID = st.conversationID
	}
	s.mu.Unlock()
	if err != nil {
		return ProfileStatus{}, err
	}

	// Camofox starts its browser with the first tab, so without one the display is blank.
	if err := s.openTabForDriving(ctx, key, profCfg, tabConvID); err != nil {
		return ProfileStatus{}, err
	}

	s.mu.Lock()
	// Another Member may have started driving while the browser was starting.
	if err := drivenByOther(key, st, member); err != nil {
		s.mu.Unlock()
		return ProfileStatus{}, err
	}
	st.noTabs = false

	alreadyDrivingSameMember := st.driving && strings.EqualFold(st.driver, member)
	if st.expiryTimer != nil {
		st.expiryTimer.Stop()
		st.expiryTimer = nil
	}
	st.driving = true
	st.driver = member
	st.driverDisplayName = displayName
	st.driverConnected = true
	if convID != "" {
		st.conversationID = convID
	} else if !alreadyDrivingSameMember {
		st.conversationID = ""
	}
	if !alreadyDrivingSameMember {
		st.startedAt = time.Now().UTC()
		kaCtx, kaCancel := context.WithCancel(s.bgCtx)
		st.keepAliveCancel = kaCancel
		s.bgWG.Add(1)
		go func() {
			defer s.bgWG.Done()
			s.runKeepAliveLoop(kaCtx, key, profCfg)
		}()
	}
	targetConvID := st.conversationID
	status := s.statusLocked(key)
	s.mu.Unlock()

	if !alreadyDrivingSameMember && targetConvID != "" && s.chat != nil {
		notice := fmt.Sprintf("%s started driving the browser.", displayName)
		_, _ = s.chat.RecordBrowserNotice(ctx, targetConvID, "browser_drive_started", notice)
	}

	s.broadcastStatus(key)
	return status, nil
}

func drivenByOther(profile string, st *profileState, member string) error {
	if !st.driving || strings.EqualFold(st.driver, member) {
		return nil
	}
	return AlreadyDrivingError{
		Profile:           profile,
		Driver:            st.driver,
		DriverDisplayName: st.driverDisplayName,
	}
}

// openTabForDriving makes sure a tab is visible. With a Conversation it raises that
// Conversation's tab. Otherwise any open tab will do. It opens a blank tab when none fits.
func (s *Service) openTabForDriving(ctx context.Context, profile string, profCfg config.BrowserProfileConfig, convID string) error {
	tabs, err := s.client.ListTabs(ctx, profCfg)
	if err != nil {
		return err
	}
	if convID == "" {
		if len(tabs) > 0 {
			return nil
		}
		_, err := s.client.CreateTab(ctx, profCfg, memberTabGroup, "")
		return err
	}

	tracked := s.activeTabForConversation(convID)
	var tabID string
	for _, t := range tabs {
		if t.TabID != "" && t.groupKey() == convID && (tabID == "" || t.TabID == tracked) {
			tabID = t.TabID
		}
	}
	if tabID == "" {
		created, err := s.client.CreateTab(ctx, profCfg, convID, "")
		if err != nil {
			return err
		}
		tabID = created.TabID
	}
	s.setActiveTab(convID, tabID)
	if err := s.client.BringSessionFront(ctx, profCfg); err != nil {
		slog.Warn("bring session front on drive start failed", "profile", profile, "error", err)
	}
	if err := s.client.ActivateTab(ctx, profCfg, tabID); err != nil {
		slog.Warn("activate tab on drive start failed", "profile", profile, "tab_id", tabID, "error", err)
	}
	return nil
}

// watchTabs reports whether the browser has any tabs while somebody is viewing the display.
func (s *Service) watchTabs(ctx context.Context, profile string, profCfg config.BrowserProfileConfig) {
	ticker := time.NewTicker(tabWatchInterval)
	defer ticker.Stop()
	for {
		tabs, err := s.client.ListTabs(ctx, profCfg)
		if ctx.Err() != nil {
			return
		}
		noTabs := err == nil && len(tabs) == 0
		s.mu.Lock()
		st := s.states[profile]
		changed := st.noTabs != noTabs
		st.noTabs = noTabs
		s.mu.Unlock()
		if changed {
			s.broadcastStatus(profile)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Service) HandBack(ctx context.Context, profile, memberID, conversationID, note string) (ProfileStatus, error) {
	return s.finishDriving(ctx, profile, memberID, conversationID, note, false)
}

func (s *Service) finishDriving(ctx context.Context, profile, memberID, conversationID, note string, expired bool) (ProfileStatus, error) {
	key := strings.ToLower(strings.TrimSpace(profile))
	member := strings.TrimSpace(memberID)
	reqConvID := strings.TrimSpace(conversationID)
	trimmedNote := strings.TrimSpace(note)

	s.mu.Lock()
	profCfg, ok := s.profiles[key]
	if !ok {
		s.mu.Unlock()
		return ProfileStatus{}, fmt.Errorf("%w: %s", ErrProfileNotFound, profile)
	}
	st := s.states[key]
	if !st.driving || st.handingBack {
		status := s.statusLocked(key)
		s.mu.Unlock()
		return status, nil
	}
	if !expired && member != "" && !strings.EqualFold(st.driver, member) {
		s.mu.Unlock()
		return ProfileStatus{}, fmt.Errorf("%w: only %s can hand back the active driving session", ErrForbidden, st.driverDisplayName)
	}

	driverName := st.driverDisplayName
	if driverName == "" {
		driverName = st.driver
	}
	convID := reqConvID
	if convID == "" {
		convID = st.conversationID
	}
	if st.keepAliveCancel != nil {
		st.keepAliveCancel()
		st.keepAliveCancel = nil
	}
	if st.expiryTimer != nil {
		st.expiryTimer.Stop()
		st.expiryTimer = nil
	}
	st.expirySeq++
	st.handingBack = true
	s.mu.Unlock()

	// Checkpoint sign-ins to disk via Camofox persistence plugin (never logging cookies)
	// before releasing the driving lock so Atty cannot race storage export.
	if err := s.client.SaveStorageState(ctx, profCfg); err != nil {
		slog.Warn("camofox storage_state save on hand-back failed", "profile", key, "error", err)
	}

	var resumePrompt string
	if convID != "" && s.chat != nil {
		var notice string
		if expired {
			notice = fmt.Sprintf("User-Driven Browsing by %s ended after disconnect timeout.", driverName)
			resumePrompt = fmt.Sprintf("%s's browser driving session ended after a disconnect timeout and has been handed back to you. You may continue.", driverName)
		} else if trimmedNote != "" {
			notice = fmt.Sprintf("%s handed the browser back to Atty: %s", driverName, trimmedNote)
			resumePrompt = fmt.Sprintf("%s finished in the browser and handed back to you. Note from %s: %s", driverName, driverName, trimmedNote)
		} else {
			notice = fmt.Sprintf("%s handed the browser back to Atty.", driverName)
			resumePrompt = fmt.Sprintf("%s finished in the browser and handed back to you. You may continue.", driverName)
		}
		_, _ = s.chat.RecordBrowserNotice(ctx, convID, "browser_drive_ended", notice)
	}

	s.mu.Lock()
	st.driving = false
	st.handingBack = false
	st.driver = ""
	st.driverDisplayName = ""
	st.conversationID = ""
	st.startedAt = time.Time{}
	st.driverConnected = false
	if convID != "" {
		delete(st.waitingHelp, convID)
	}
	status := s.statusLocked(key)
	s.mu.Unlock()

	s.broadcastStatus(key)

	if convID != "" && s.chat != nil && resumePrompt != "" {
		if err := s.chat.ResumeAfterBrowserHandBack(ctx, convID, resumePrompt); err != nil {
			slog.Warn("resume agent after browser hand-back failed", "conversation_id", convID, "error", err)
		}
	}

	return status, nil
}

// NotifyDriverConnected cancels any pending disconnect expiry timer for profile
// when the active driver's VNC WebSocket connects or reconnects.
func (s *Service) NotifyDriverConnected(profile, member string) {
	if s == nil {
		return
	}
	key := strings.ToLower(strings.TrimSpace(profile))
	s.mu.Lock()
	st := s.states[key]
	if st != nil && st.driving && strings.EqualFold(st.driver, strings.TrimSpace(member)) {
		st.driverConnected = true
		if st.expiryTimer != nil {
			st.expiryTimer.Stop()
			st.expiryTimer = nil
		}
		st.expirySeq++
	}
	s.mu.Unlock()
}

// NotifyDriverDisconnected starts the configurable disconnect expiry timer
// (default 5 minutes) that automatically runs hand-back if the driver does not reconnect.
func (s *Service) NotifyDriverDisconnected(profile, member string) {
	if s == nil {
		return
	}
	key := strings.ToLower(strings.TrimSpace(profile))
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	st := s.states[key]
	if st == nil || !st.driving || !strings.EqualFold(st.driver, strings.TrimSpace(member)) {
		s.mu.Unlock()
		return
	}
	st.driverConnected = false
	if st.expiryTimer != nil {
		st.expiryTimer.Stop()
	}
	st.expirySeq++
	seq := st.expirySeq
	driver := st.driver
	convID := st.conversationID
	expiry := s.driveDisconnectExpiry
	st.expiryTimer = time.AfterFunc(expiry, func() {
		s.handleDisconnectExpiry(key, seq, driver, convID)
	})
	s.mu.Unlock()
}

// NotifyWatcherConnected tracks active watch-only connections for profile status reporting.
func (s *Service) NotifyWatcherConnected(profile string) {
	if s == nil {
		return
	}
	key := strings.ToLower(strings.TrimSpace(profile))
	var changed bool
	s.mu.Lock()
	if st := s.states[key]; st != nil {
		prev := st.watchers
		st.watchers++
		changed = prev == 0 && !st.driving
		if prev == 0 && !s.closed {
			ctx, cancel := context.WithCancel(s.bgCtx)
			st.tabWatchCancel = cancel
			profCfg := s.profiles[key]
			s.bgWG.Add(1)
			go func() {
				defer s.bgWG.Done()
				s.watchTabs(ctx, key, profCfg)
			}()
		}
	}
	s.mu.Unlock()
	if changed {
		s.broadcastStatus(key)
	}
}

func (s *Service) NotifyWatcherDisconnected(profile string) {
	if s == nil {
		return
	}
	key := strings.ToLower(strings.TrimSpace(profile))
	var changed bool
	s.mu.Lock()
	if st := s.states[key]; st != nil && st.watchers > 0 {
		st.watchers--
		changed = st.watchers == 0 && !st.driving
		if st.watchers == 0 && st.tabWatchCancel != nil {
			st.tabWatchCancel()
			st.tabWatchCancel = nil
			st.noTabs = false
		}
	}
	s.mu.Unlock()
	if changed {
		s.broadcastStatus(key)
	}
}

func (s *Service) registerVNCConnection(profile, member string) {
	key := strings.ToLower(strings.TrimSpace(profile))
	memKey := strings.ToLower(strings.TrimSpace(member))
	s.mu.Lock()
	if st := s.states[key]; st != nil && memKey != "" {
		st.memberConns[memKey]++
	}
	s.mu.Unlock()
	s.NotifyWatcherConnected(profile)
	s.NotifyDriverConnected(profile, member)
}

func (s *Service) unregisterVNCConnection(profile, member string) {
	key := strings.ToLower(strings.TrimSpace(profile))
	memKey := strings.ToLower(strings.TrimSpace(member))
	var remaining int
	s.mu.Lock()
	if st := s.states[key]; st != nil && memKey != "" {
		if st.memberConns[memKey] > 0 {
			st.memberConns[memKey]--
		}
		remaining = st.memberConns[memKey]
		if remaining == 0 {
			delete(st.memberConns, memKey)
		}
	}
	s.mu.Unlock()
	s.NotifyWatcherDisconnected(profile)
	if remaining == 0 {
		s.NotifyDriverDisconnected(profile, member)
	}
}

func (s *Service) handleDisconnectExpiry(profile string, seq uint64, driver, convID string) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	st := s.states[profile]
	if st == nil || !st.driving || st.handingBack || st.driverConnected || st.expirySeq != seq {
		s.mu.Unlock()
		return
	}
	s.bgWG.Add(1)
	s.mu.Unlock()
	defer s.bgWG.Done()

	ctx, cancel := context.WithTimeout(s.bgCtx, 30*time.Second)
	defer cancel()
	_, _ = s.finishDriving(ctx, profile, driver, convID, "", true)
}

func (s *Service) runKeepAliveLoop(ctx context.Context, profile string, profCfg config.BrowserProfileConfig) {
	ticker := time.NewTicker(s.keepAliveInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.sendKeepAlivePing(ctx, profile, profCfg)
		}
	}
}

func (s *Service) sendKeepAlivePing(ctx context.Context, profile string, profCfg config.BrowserProfileConfig) {
	s.mu.Lock()
	st := s.states[profile]
	var convID, tabID string
	if st != nil && st.driving {
		convID = st.conversationID
		if convID != "" {
			tabID = s.convTabs[convID]
		}
	}
	s.mu.Unlock()

	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	if tabID == "" {
		tabs, err := s.client.ListTabs(pingCtx, profCfg)
		if err != nil {
			return
		}
		for _, t := range tabs {
			if convID != "" && t.groupKey() == convID && t.TabID != "" {
				tabID = t.TabID
				s.setActiveTab(convID, tabID)
				break
			}
		}
		if tabID == "" {
			for _, t := range tabs {
				_ = s.client.KeepAliveTab(pingCtx, profCfg, t.TabID)
			}
			return
		}
	}
	if tabID != "" {
		_ = s.client.KeepAliveTab(pingCtx, profCfg, tabID)
	}
}

func (s *Service) broadcastStatus(profile string) {
	if s.hub == nil {
		return
	}
	s.mu.Lock()
	if _, ok := s.profiles[profile]; !ok {
		s.mu.Unlock()
		return
	}
	status := s.statusLocked(profile)
	s.mu.Unlock()

	s.hub.Publish(events.Event{
		Type:           events.TypeBrowserStatus,
		ConversationID: status.ConversationID,
		Global:         true,
		Data:           status,
	})
}

func (s *Service) memberDisplayName(memberID string) string {
	if s.roster != nil {
		if dn := s.roster.DisplayName(memberID); dn != "" {
			return dn
		}
	}
	return memberID
}
