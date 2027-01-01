package models

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bowmanjd/attache/internal/config"
	"github.com/bowmanjd/attache/internal/events"
	"github.com/bowmanjd/attache/internal/thinking"
)

const (
	defaultVoiceBusyCooldown = 30 * time.Second
	defaultPollInterval      = 500 * time.Millisecond
	defaultSwitchTimeout     = 3 * time.Minute
	defaultContextWindow     = 128000
	defaultMaxTokens         = 16384
)

var (
	ErrSharedModelBusy = errors.New("The current model is busy. Switching now will interrupt it.")
	ErrUnknownModel    = errors.New("unknown model")
	ErrSwitchFailed    = errors.New("shared model switch failed")
)

type Options struct {
	Hub                          *events.Hub
	HTTPClient                   *http.Client
	AgentBaseURL                 string
	AgentAPIKey                  string
	AgentModel                   string
	AgentProvider                string
	VoiceBusyCooldown            time.Duration
	PollInterval                 time.Duration
	SwitchTimeout                time.Duration
	ActiveConversations          func() bool
	ActiveConversationsExcluding func(excludeConvID string) bool
	Now                          func() time.Time
}

type CatalogModel struct {
	Alias          string            `json:"alias"`
	DisplayName    string            `json:"display_name"`
	Synonyms       []string          `json:"synonyms,omitempty"`
	Provider       string            `json:"provider"`
	ModelID        string            `json:"model_id"`
	Preset         string            `json:"preset,omitempty"`
	Kind           string            `json:"kind"` // "shared", "conversation", or "extension"
	Source         string            `json:"source,omitempty"`
	SupportsImages bool              `json:"supports_images"`
	ThinkingLevels []string          `json:"thinking_levels"`
	ThinkingMap    map[string]string `json:"thinking_map,omitempty"`
	// Status is "loaded", "loading" or another smart-proxy state. Empty means unknown.
	Status string `json:"status,omitempty"`
}

type StatusSnapshot struct {
	SmartProxyConfigured         bool           `json:"smart_proxy_configured"`
	SharedModel                  string         `json:"shared_model"`
	SharedModelDisplayName       string         `json:"shared_model_display_name,omitempty"`
	LoadedPreset                 string         `json:"loaded_preset,omitempty"`
	Switching                    bool           `json:"switching"`
	SwitchingTo                  string         `json:"switching_to,omitempty"`
	SwitchingToDisplayName       string         `json:"switching_to_display_name,omitempty"`
	Busy                         bool           `json:"busy"`
	SupportsImages               bool           `json:"supports_images"`
	ThinkingLevels               []string       `json:"thinking_levels"`
	Catalog                      []CatalogModel `json:"catalog"`
	ConversationModel            string         `json:"conversation_model,omitempty"`
	ConversationModelDisplayName string         `json:"conversation_model_display_name,omitempty"`
	ConversationModelKind        string         `json:"conversation_model_kind,omitempty"`
	ConversationSupportsImages   bool           `json:"conversation_supports_images"`
	ConversationThinkingLevels   []string       `json:"conversation_thinking_levels,omitempty"`
	ThinkingLevel                string         `json:"thinking_level,omitempty"`
}

type BootstrapProvider struct {
	ID         string            `json:"id"`
	Name       string            `json:"name,omitempty"`
	BaseURL    string            `json:"base_url,omitempty"`
	APIKey     string            `json:"api_key,omitempty"`
	API        string            `json:"api,omitempty"`
	AuthHeader bool              `json:"auth_header,omitempty"`
	Headers    map[string]string `json:"headers,omitempty"`
	Compat     map[string]any    `json:"compat,omitempty"`
	Models     []BootstrapModel  `json:"models,omitempty"`
}

type BootstrapModel struct {
	ID                  string            `json:"id"`
	Name                string            `json:"name"`
	Reasoning           bool              `json:"reasoning"`
	Input               []string          `json:"input"`
	ContextWindow       int               `json:"context_window"`
	MaxTokens           int               `json:"max_tokens"`
	ProviderThinkingMap map[string]string `json:"provider_thinking_map,omitempty"`
	Compat              map[string]any    `json:"compat,omitempty"`
}

type BootstrapPayload struct {
	SmartProxyConfigured bool                `json:"smart_proxy_configured"`
	SharedModelAlias     string              `json:"shared_model_alias"`
	SharedProvider       string              `json:"shared_provider"`
	SharedModelID        string              `json:"shared_model_id"`
	SharedSupportsImages bool                `json:"shared_supports_images"`
	Providers            []BootstrapProvider `json:"providers"`
	Catalog              []CatalogModel      `json:"catalog"`
}

type smartProxyStatusResponse struct {
	Alias      string            `json:"alias"`
	Target     string            `json:"target"`
	Fallback   string            `json:"fallback"`
	Switching  bool              `json:"switching"`
	Candidates map[string]string `json:"candidates"`
	Models     map[string]string `json:"models"`
}

// Manager owns the external model catalog, smart-proxy status and switching,
// dynamic /models modality detection, and multi-source busy checks.
type Manager struct {
	cfg                  config.ModelsConfig
	hub                  *events.Hub
	httpClient           *http.Client
	agentBaseURL         string
	agentAPIKey          string
	agentModel           string
	agentProvider        string
	voiceBusyCooldown    time.Duration
	pollInterval         time.Duration
	switchTimeout        time.Duration
	activeConvs          func() bool
	activeConvsExcluding func(excludeConvID string) bool
	nowFn                func() time.Time

	bgCtx    context.Context
	bgCancel context.CancelFunc
	bgWG     sync.WaitGroup

	mu                     sync.Mutex
	sharedModel            string
	switching              bool
	switchingTo            string
	switchingToDisplayName string
	lastVoiceActivity      time.Time
	routerVision           map[string]bool
	switchSeq              uint64
}

func NewManager(cfg config.ModelsConfig, opts Options) *Manager {
	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	cooldown := opts.VoiceBusyCooldown
	if cooldown <= 0 {
		cooldown = defaultVoiceBusyCooldown
	}
	poll := opts.PollInterval
	if poll <= 0 {
		poll = defaultPollInterval
	}
	switchTimeout := opts.SwitchTimeout
	if switchTimeout <= 0 {
		switchTimeout = defaultSwitchTimeout
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	shared := strings.TrimSpace(cfg.DefaultShared)
	if shared == "" {
		for _, entry := range cfg.Catalog {
			if entry.Kind == "shared" || entry.Kind == "" {
				shared = strings.TrimSpace(entry.Alias)
				break
			}
		}
	}
	if shared == "" {
		shared = strings.TrimSpace(opts.AgentModel)
	}

	bgCtx, bgCancel := context.WithCancel(context.Background())
	return &Manager{
		cfg:                  cfg,
		hub:                  opts.Hub,
		httpClient:           client,
		agentBaseURL:         strings.TrimSpace(opts.AgentBaseURL),
		agentAPIKey:          strings.TrimSpace(opts.AgentAPIKey),
		agentModel:           strings.TrimSpace(opts.AgentModel),
		agentProvider:        strings.TrimSpace(opts.AgentProvider),
		voiceBusyCooldown:    cooldown,
		pollInterval:         poll,
		switchTimeout:        switchTimeout,
		activeConvs:          opts.ActiveConversations,
		activeConvsExcluding: opts.ActiveConversationsExcluding,
		nowFn:                nowFn,
		bgCtx:                bgCtx,
		bgCancel:             bgCancel,
		sharedModel:          shared,
		routerVision:         make(map[string]bool),
	}
}

func (m *Manager) Close() {
	if m == nil {
		return
	}
	m.bgCancel()
	m.bgWG.Wait()
}

func (m *Manager) SetActiveConversationsFunc(fn func() bool) {
	m.mu.Lock()
	m.activeConvs = fn
	m.mu.Unlock()
}

func (m *Manager) SetActiveConversationsExcludingFunc(fn func(excludeConvID string) bool) {
	m.mu.Lock()
	m.activeConvsExcluding = fn
	m.mu.Unlock()
}

func (m *Manager) HasSmartProxy() bool {
	return strings.TrimSpace(m.cfg.SmartProxyURL) != ""
}

func (m *Manager) HasConfiguredModels() bool {
	return m.HasSmartProxy() || len(m.cfg.Catalog) > 0
}

// RecordVoiceActivity records the time of a spoken Conversation answer so the
// Shared Model busy check protects active voice exchanges for the cooldown window.
func (m *Manager) RecordVoiceActivity(at time.Time) {
	if at.IsZero() {
		at = m.nowFn()
	}
	m.mu.Lock()
	if at.After(m.lastVoiceActivity) {
		m.lastVoiceActivity = at
	}
	m.mu.Unlock()
}

// IsBusy reports whether the Shared Model is busy across all three sources:
// (1) GET /slots?model=smart, (2) active Attaché Conversations, and
// (3) spoken Conversations within the 30-second cooldown window.
func (m *Manager) IsBusy(ctx context.Context) bool {
	return m.IsBusyExcluding(ctx, "")
}

// IsBusyExcluding reports whether the Shared Model is busy across GPU slots,
// active Attaché Conversations other than excludeConvID, and voice cooldown.
func (m *Manager) IsBusyExcluding(ctx context.Context, excludeConvID string) bool {
	if m.HasSmartProxy() {
		if busy, ok := m.querySlotsBusy(ctx); ok && busy {
			return true
		}
	}
	m.mu.Lock()
	activeFn := m.activeConvs
	activeExclFn := m.activeConvsExcluding
	lastVoice := m.lastVoiceActivity
	cooldown := m.voiceBusyCooldown
	m.mu.Unlock()

	if excludeConvID != "" && activeExclFn != nil {
		if activeExclFn(excludeConvID) {
			return true
		}
	} else if activeExclFn != nil {
		if activeExclFn("") {
			return true
		}
	} else if activeFn != nil && activeFn() {
		return true
	}
	if !lastVoice.IsZero() && m.nowFn().Sub(lastVoice) < cooldown {
		return true
	}
	return false
}

func (m *Manager) Status(ctx context.Context) (StatusSnapshot, error) {
	var (
		proxyStatus *smartProxyStatusResponse
		visionMap   map[string]bool
	)

	if m.HasSmartProxy() {
		visionMap = m.refreshRouterVision(ctx)
		if ps, err := m.fetchSmartProxyStatus(ctx); err == nil {
			proxyStatus = &ps
		}
	}

	catalog := m.buildCatalog(visionMap)

	m.mu.Lock()
	localShared := m.sharedModel
	localSwitching := m.switching
	switchingTo := m.switchingTo
	switchingToDisplay := m.switchingToDisplayName
	m.mu.Unlock()

	activeShared := localShared
	loadedPreset := ""
	switching := localSwitching

	if proxyStatus != nil {
		loadedPreset = strings.TrimSpace(proxyStatus.Target)
		if proxyStatus.Switching {
			switching = true
		}
		if loadedPreset != "" {
			if matched, ok := findCatalogByPreset(catalog, loadedPreset); ok {
				activeShared = matched.Alias
			} else {
				// Unlisted preset loaded in smart-proxy: report raw preset name.
				activeShared = loadedPreset
			}
			m.mu.Lock()
			if !m.switching {
				m.sharedModel = activeShared
			}
			m.mu.Unlock()
		}
	}

	displayName := activeShared
	supportsImages := false
	thinkingLevels := slices.Clone(thinking.Standard)

	if matched, ok := findCatalogByAliasOrPreset(catalog, activeShared); ok {
		displayName = matched.DisplayName
		supportsImages = matched.SupportsImages
		thinkingLevels = matched.ThinkingLevels
	} else if loadedPreset != "" {
		displayName = loadedPreset
		if v, ok := visionMap[loadedPreset]; ok {
			supportsImages = v
		}
	}

	for i, entry := range catalog {
		if proxyStatus != nil {
			catalog[i].Status = modelStatus(*proxyStatus, entry)
		}
		if localSwitching && entry.Kind == "shared" {
			catalog[i].Status = "unloaded"
			if strings.EqualFold(entry.Alias, switchingTo) {
				catalog[i].Status = "loading"
			}
		}
	}

	return StatusSnapshot{
		SmartProxyConfigured:   m.HasSmartProxy(),
		SharedModel:            activeShared,
		SharedModelDisplayName: displayName,
		LoadedPreset:           loadedPreset,
		Switching:              switching,
		SwitchingTo:            switchingTo,
		SwitchingToDisplayName: switchingToDisplay,
		Busy:                   m.IsBusy(ctx),
		SupportsImages:         supportsImages,
		ThinkingLevels:         thinkingLevels,
		Catalog:                catalog,
	}, nil
}

// ActiveSharedSupportsImages returns whether the currently loaded Shared Model
// accepts image input, using dynamic /models modalities with config fallback.
func (m *Manager) ActiveSharedSupportsImages(ctx context.Context) bool {
	if !m.HasConfiguredModels() {
		return true
	}
	st, err := m.Status(ctx)
	if err != nil {
		return false
	}
	return st.SupportsImages
}

// ResolveModel matches a query against alias, preset, model ID, display name,
// spoken synonyms, or provider/model_id across configured and extra models.
func (m *Manager) ResolveModel(query string, extraModels []CatalogModel) (CatalogModel, bool) {
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return CatalogModel{}, false
	}

	m.mu.Lock()
	visionCopy := copyBoolMap(m.routerVision)
	m.mu.Unlock()
	all := append(m.buildCatalog(visionCopy), extraModels...)

	// Pass 1: exact alias, preset, or provider/model_id match.
	for _, entry := range all {
		if strings.EqualFold(entry.Alias, q) ||
			(entry.Preset != "" && strings.EqualFold(entry.Preset, q)) ||
			strings.EqualFold(entry.Provider+"/"+entry.ModelID, q) {
			return entry, true
		}
	}
	// Pass 2: exact display name or model ID (excluding the internal "smart" alias).
	for _, entry := range all {
		if strings.EqualFold(entry.DisplayName, q) {
			return entry, true
		}
		if entry.ModelID != "" && !strings.EqualFold(entry.ModelID, "smart") && strings.EqualFold(entry.ModelID, q) {
			return entry, true
		}
	}
	// Pass 3: spoken synonyms.
	for _, entry := range all {
		for _, syn := range entry.Synonyms {
			if strings.EqualFold(strings.TrimSpace(syn), q) {
				return entry, true
			}
		}
	}
	return CatalogModel{}, false
}

// MapThinkingLevel returns the level to request from the agent for model,
// applying the model's configured thinking_map overrides.
func MapThinkingLevel(model CatalogModel, level string) string {
	norm := thinking.Nearest(thinking.Normalize(level), model.ThinkingLevels)
	if mapped := strings.TrimSpace(model.ThinkingMap[norm]); mapped != "" {
		return mapped
	}
	return norm
}

// SwitchSharedModel switches the household Shared Model. When smart-proxy is
// configured, it checks busy state (returning ErrSharedModelBusy unless force
// is true), posts /smart-proxy/switch, and monitors status in the background
// while broadcasting shared_model_status SSE events (loading -> ready/failed).
func (m *Manager) SwitchSharedModel(ctx context.Context, modelRef string, force bool) (StatusSnapshot, error) {
	return m.SwitchSharedModelForConversation(ctx, "", modelRef, force)
}

// SwitchSharedModelForConversation behaves like SwitchSharedModel while excluding
// excludeConvID from the active-Conversation busy check so an agent tool call
// does not treat its own active turn as a busy conflict.
func (m *Manager) SwitchSharedModelForConversation(ctx context.Context, excludeConvID, modelRef string, force bool) (StatusSnapshot, error) {
	ref := strings.TrimSpace(modelRef)
	if ref == "" {
		return StatusSnapshot{}, fmt.Errorf("%w: model is required", ErrUnknownModel)
	}

	var target CatalogModel
	if len(m.cfg.Catalog) > 0 {
		resolved, ok := m.ResolveModel(ref, nil)
		if !ok {
			return StatusSnapshot{}, fmt.Errorf("%w: %s", ErrUnknownModel, ref)
		}
		if m.HasSmartProxy() && resolved.Kind != "shared" {
			return StatusSnapshot{}, fmt.Errorf("%w: %q is not a Shared Model", ErrUnknownModel, ref)
		}
		target = resolved
	} else {
		target = CatalogModel{
			Alias:       ref,
			DisplayName: ref,
			Preset:      ref,
			Kind:        "shared",
		}
	}

	if !m.HasSmartProxy() {
		m.mu.Lock()
		m.sharedModel = target.Alias
		m.switching = false
		m.switchingTo = ""
		m.switchingToDisplayName = ""
		m.mu.Unlock()
		m.publishSharedStatus(map[string]any{
			"status":          "ready",
			"model":           target.Alias,
			"display_name":    target.DisplayName,
			"supports_images": target.SupportsImages,
		})
		return m.Status(ctx)
	}

	preset := target.Preset
	if preset == "" {
		preset = target.Alias
	}

	// If smart-proxy already has this target loaded and is not switching, treat as a no-op.
	if ps, err := m.fetchSmartProxyStatus(ctx); err == nil {
		if ps.Target == preset && !ps.Switching && isPresetLoaded(ps, preset) {
			m.mu.Lock()
			m.sharedModel = target.Alias
			m.switching = false
			m.switchingTo = ""
			m.switchingToDisplayName = ""
			m.mu.Unlock()
			return m.Status(ctx)
		}
	}

	if !force && m.IsBusyExcluding(ctx, excludeConvID) {
		return StatusSnapshot{}, ErrSharedModelBusy
	}

	m.mu.Lock()
	m.switchSeq++
	seq := m.switchSeq
	m.switching = true
	m.switchingTo = target.Alias
	m.switchingToDisplayName = target.DisplayName
	m.mu.Unlock()

	m.publishSharedStatus(map[string]any{
		"status":       "loading",
		"model":        target.Alias,
		"display_name": target.DisplayName,
		"preset":       preset,
	})

	if err := m.postSmartProxySwitch(ctx, preset); err != nil {
		m.publishSharedStatus(map[string]any{
			"status":       "failed",
			"model":        target.Alias,
			"display_name": target.DisplayName,
			"preset":       preset,
			"error":        err.Error(),
		})
		m.startFallbackToDefault(seq, preset)
		return StatusSnapshot{}, fmt.Errorf("%w: %v", ErrSwitchFailed, err)
	}

	m.bgWG.Add(1)
	go func() {
		defer m.bgWG.Done()
		m.monitorSwitch(seq, target, preset, true)
	}()

	return m.Status(ctx)
}

// ScheduleDelayedSharedSwitch checks busy state immediately and, if allowed,
// waits delay before triggering SwitchSharedModel (used for live voice swaps
// so spoken replies finish before smart-proxy unloads the outgoing model).
func (m *Manager) ScheduleDelayedSharedSwitch(ctx context.Context, delay time.Duration, modelRef string, force bool) (CatalogModel, error) {
	return m.ScheduleDelayedSharedSwitchForConversation(ctx, "", delay, modelRef, force)
}

// ScheduleDelayedSharedSwitchForConversation behaves like ScheduleDelayedSharedSwitch
// while excluding excludeConvID from the active-Conversation busy check.
func (m *Manager) ScheduleDelayedSharedSwitchForConversation(ctx context.Context, excludeConvID string, delay time.Duration, modelRef string, force bool) (CatalogModel, error) {
	resolved, ok := m.ResolveModel(modelRef, nil)
	if !ok {
		return CatalogModel{}, fmt.Errorf("%w: %s", ErrUnknownModel, modelRef)
	}
	if !force && m.HasSmartProxy() && m.IsBusyExcluding(ctx, excludeConvID) {
		return CatalogModel{}, ErrSharedModelBusy
	}
	if delay < 0 {
		delay = 0
	}
	m.bgWG.Add(1)
	go func() {
		defer m.bgWG.Done()
		if delay > 0 {
			timer := time.NewTimer(delay)
			defer timer.Stop()
			select {
			case <-m.bgCtx.Done():
				return
			case <-timer.C:
			}
		}
		_, _ = m.SwitchSharedModel(m.bgCtx, resolved.Alias, true)
	}()
	return resolved, nil
}

func (m *Manager) monitorSwitch(seq uint64, target CatalogModel, preset string, allowFallback bool) {
	ctx, cancel := context.WithTimeout(m.bgCtx, m.switchTimeout)
	defer cancel()

	ticker := time.NewTicker(m.pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			if m.isLatestSwitch(seq) {
				m.clearSwitching(seq)
				m.publishSharedStatus(map[string]any{
					"status":       "failed",
					"model":        target.Alias,
					"display_name": target.DisplayName,
					"preset":       preset,
					"error":        "timed out waiting for Shared Model to load",
				})
				if allowFallback {
					m.startFallbackToDefault(seq, preset)
				}
			}
			return

		case <-ticker.C:
			if !m.isLatestSwitch(seq) {
				return
			}
			ps, err := m.fetchSmartProxyStatus(ctx)
			if err != nil {
				continue
			}
			if ps.Target == preset && !ps.Switching && isPresetLoaded(ps, preset) {
				visionMap := m.refreshRouterVision(ctx)
				supportsImages := target.SupportsImages
				if v, ok := visionMap[preset]; ok {
					supportsImages = v
				}
				m.mu.Lock()
				if m.switchSeq == seq {
					m.sharedModel = target.Alias
					m.switching = false
					m.switchingTo = ""
					m.switchingToDisplayName = ""
				}
				m.mu.Unlock()
				m.publishSharedStatus(map[string]any{
					"status":          "ready",
					"model":           target.Alias,
					"display_name":    target.DisplayName,
					"preset":          preset,
					"supports_images": supportsImages,
				})
				return
			}
			// If smart-proxy stopped switching and the target preset is unloaded (failed to load).
			if !ps.Switching && ps.Target == preset {
				state := presetState(ps, preset)
				if state == "unloaded" || state == "failed" || state == "error" {
					m.clearSwitching(seq)
					m.publishSharedStatus(map[string]any{
						"status":       "failed",
						"model":        target.Alias,
						"display_name": target.DisplayName,
						"preset":       preset,
						"error":        fmt.Sprintf("model %s failed to load (state: %s)", target.DisplayName, state),
					})
					if allowFallback {
						m.startFallbackToDefault(seq, preset)
					}
					return
				}
			}
		}
	}
}

func (m *Manager) startFallbackToDefault(prevSeq uint64, failedPreset string) {
	defAlias := strings.TrimSpace(m.cfg.DefaultShared)
	if defAlias == "" {
		m.clearSwitching(prevSeq)
		return
	}
	defModel, ok := m.ResolveModel(defAlias, nil)
	if !ok {
		defModel = CatalogModel{
			Alias:       defAlias,
			DisplayName: defAlias,
			Preset:      defAlias,
			Kind:        "shared",
		}
	}
	defPreset := defModel.Preset
	if defPreset == "" {
		defPreset = defModel.Alias
	}
	if defPreset == failedPreset {
		m.clearSwitching(prevSeq)
		return
	}

	m.mu.Lock()
	if m.switchSeq != prevSeq {
		m.mu.Unlock()
		return
	}
	m.switchSeq++
	fbSeq := m.switchSeq
	m.switching = true
	m.switchingTo = defModel.Alias
	m.switchingToDisplayName = defModel.DisplayName
	m.mu.Unlock()

	m.publishSharedStatus(map[string]any{
		"status":       "loading",
		"model":        defModel.Alias,
		"display_name": defModel.DisplayName,
		"preset":       defPreset,
		"fallback":     true,
	})

	m.bgWG.Add(1)
	go func() {
		defer m.bgWG.Done()
		callCtx, cancel := context.WithTimeout(m.bgCtx, 30*time.Second)
		err := m.postSmartProxySwitch(callCtx, defPreset)
		cancel()
		if err != nil {
			m.clearSwitching(fbSeq)
			m.publishSharedStatus(map[string]any{
				"status":       "failed",
				"model":        defModel.Alias,
				"display_name": defModel.DisplayName,
				"preset":       defPreset,
				"fallback":     true,
				"error":        err.Error(),
			})
			return
		}
		m.monitorSwitch(fbSeq, defModel, defPreset, false)
	}()
}

func (m *Manager) isLatestSwitch(seq uint64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.switchSeq == seq
}

func (m *Manager) clearSwitching(seq uint64) {
	m.mu.Lock()
	if m.switchSeq == seq {
		m.switching = false
		m.switchingTo = ""
		m.switchingToDisplayName = ""
	}
	m.mu.Unlock()
}

func (m *Manager) publishSharedStatus(data map[string]any) {
	if m.hub == nil {
		return
	}
	m.hub.Publish(events.Event{
		Type:   events.TypeSharedModelStatus,
		Global: true,
		Data:   data,
	})
}

// Bootstrap builds the shared provider definitions and live Shared Model vision
// capability served by GET /internal/agent/bootstrap for attache-models.ts.
func (m *Manager) Bootstrap(ctx context.Context) BootstrapPayload {
	st, _ := m.Status(ctx)
	// smart-proxy holds requests during a switch, so the model being loaded answers them.
	if st.Switching && st.SwitchingTo != "" {
		if target, ok := findCatalogByAliasOrPreset(st.Catalog, st.SwitchingTo); ok {
			st.SharedModel, st.LoadedPreset, st.SupportsImages = target.Alias, target.Preset, target.SupportsImages
		}
	}

	sharedProvider := strings.TrimSpace(m.agentProvider)
	sharedModelID := ""
	if m.HasSmartProxy() {
		sharedModelID = "smart"
	}

	providerOrder := make([]string, 0, len(m.cfg.Providers)+2)
	providersByID := make(map[string]*BootstrapProvider)

	ensureProvider := func(id string) *BootstrapProvider {
		id = strings.TrimSpace(id)
		if id == "" {
			id = "local"
		}
		if p, ok := providersByID[id]; ok {
			return p
		}
		p := &BootstrapProvider{
			ID:     id,
			API:    "openai-completions",
			APIKey: m.agentAPIKey,
		}
		if p.APIKey == "" {
			p.APIKey = "local"
		}
		if m.HasSmartProxy() {
			p.BaseURL = strings.TrimRight(m.cfg.SmartProxyURL, "/") + "/v1"
		} else if m.agentBaseURL != "" {
			p.BaseURL = m.agentBaseURL
		}
		providersByID[id] = p
		providerOrder = append(providerOrder, id)
		return p
	}

	for _, cfgP := range m.cfg.Providers {
		p := ensureProvider(cfgP.ID)
		if cfgP.Name != "" {
			p.Name = cfgP.Name
		}
		if cfgP.BaseURL != "" {
			p.BaseURL = cfgP.BaseURL
		}
		if cfgP.APIKey != "" {
			p.APIKey = cfgP.APIKey
		}
		if cfgP.API != "" {
			p.API = cfgP.API
		}
		p.AuthHeader = cfgP.AuthHeader
		if len(cfgP.Headers) > 0 {
			p.Headers = cfgP.Headers
		}
		if len(cfgP.Compat) > 0 {
			p.Compat = cfgP.Compat
		}
	}

	// Prefer the active shared entry's provider if agentProvider was not set explicitly.
	if m.HasSmartProxy() && sharedProvider == "" {
		if activeEntry, ok := m.findActiveSharedEntry("", st.SharedModel, st.LoadedPreset); ok {
			if p := strings.TrimSpace(activeEntry.Provider); p != "" {
				sharedProvider = p
			}
		}
	}

	addedSmartOnProvider := make(map[string]bool)
	seenModel := make(map[string]bool)

	for _, rawEntry := range m.cfg.Catalog {
		provID := strings.TrimSpace(rawEntry.Provider)
		if provID == "" {
			if sharedProvider != "" {
				provID = sharedProvider
			} else {
				provID = "local"
			}
		}
		p := ensureProvider(provID)

		isShared := m.HasSmartProxy() && (rawEntry.Kind == "shared" || rawEntry.Kind == "")
		if isShared {
			if sharedProvider == "" {
				sharedProvider = provID
			}
			if !addedSmartOnProvider[provID] {
				addedSmartOnProvider[provID] = true
				activeEntry := rawEntry
				if resolved, ok := m.findActiveSharedEntry(provID, st.SharedModel, st.LoadedPreset); ok {
					activeEntry = resolved
				}
				ctxWin := activeEntry.ContextWindow
				if ctxWin <= 0 {
					ctxWin = defaultContextWindow
				}
				maxTok := activeEntry.MaxTokens
				if maxTok <= 0 {
					maxTok = defaultMaxTokens
				}
				// Always advertise image input on the "smart" alias so the agent accepts image
				// attachments when a vision Shared Model is loaded; attache-models.ts strips
				// image blocks in its context hook whenever the loaded Shared Model is text-only.
				p.Models = append(p.Models, BootstrapModel{
					ID:                  "smart",
					Name:                "Shared Model",
					Reasoning:           catalogEntryReasoning(activeEntry),
					Input:               []string{"text", "image"},
					ContextWindow:       ctxWin,
					MaxTokens:           maxTok,
					ProviderThinkingMap: activeEntry.ProviderThinkingMap,
					Compat:              activeEntry.Compat,
				})
				seenModel[provID+"/smart"] = true
			}
			continue
		}

		modelID := strings.TrimSpace(rawEntry.ModelID)
		if modelID == "" {
			modelID = strings.TrimSpace(rawEntry.Alias)
		}
		key := provID + "/" + modelID
		if seenModel[key] {
			continue
		}
		seenModel[key] = true

		supportsImages := false
		if matched, ok := findCatalogByAliasOrPreset(st.Catalog, rawEntry.Alias); ok {
			supportsImages = matched.SupportsImages
		} else if rawEntry.SupportsImages != nil {
			supportsImages = *rawEntry.SupportsImages
		}
		input := []string{"text"}
		if supportsImages {
			input = []string{"text", "image"}
		}

		reasoning := catalogEntryReasoning(rawEntry)

		ctxWin := rawEntry.ContextWindow
		if ctxWin <= 0 {
			ctxWin = defaultContextWindow
		}
		maxTok := rawEntry.MaxTokens
		if maxTok <= 0 {
			maxTok = defaultMaxTokens
		}

		name := strings.TrimSpace(rawEntry.DisplayName)
		if name == "" {
			name = modelID
		}
		p.Models = append(p.Models, BootstrapModel{
			ID:                  modelID,
			Name:                name,
			Reasoning:           reasoning,
			Input:               input,
			ContextWindow:       ctxWin,
			MaxTokens:           maxTok,
			ProviderThinkingMap: rawEntry.ProviderThinkingMap,
			Compat:              rawEntry.Compat,
		})
	}

	// If smart-proxy is configured without explicit shared entries, still expose "smart".
	if m.HasSmartProxy() && sharedProvider == "" {
		sharedProvider = "local"
		p := ensureProvider(sharedProvider)
		if !seenModel[sharedProvider+"/smart"] {
			p.Models = append(p.Models, BootstrapModel{
				ID:            "smart",
				Name:          "Shared Model",
				Reasoning:     true,
				Input:         []string{"text", "image"},
				ContextWindow: defaultContextWindow,
				MaxTokens:     defaultMaxTokens,
			})
		}
	}

	providers := make([]BootstrapProvider, 0, len(providerOrder))
	for _, id := range providerOrder {
		p := providersByID[id]
		if p.BaseURL != "" || len(p.Models) > 0 {
			providers = append(providers, *p)
		}
	}

	return BootstrapPayload{
		SmartProxyConfigured: m.HasSmartProxy(),
		SharedModelAlias:     st.SharedModel,
		SharedProvider:       sharedProvider,
		SharedModelID:        sharedModelID,
		SharedSupportsImages: st.SupportsImages,
		Providers:            providers,
		Catalog:              st.Catalog,
	}
}

func (m *Manager) buildCatalog(visionMap map[string]bool) []CatalogModel {
	out := make([]CatalogModel, 0, len(m.cfg.Catalog))
	hasProxy := m.HasSmartProxy()

	for _, entry := range m.cfg.Catalog {
		kind := strings.ToLower(strings.TrimSpace(entry.Kind))
		if kind == "" {
			kind = "shared"
		}
		if !hasProxy {
			kind = "conversation"
		}

		preset := ""
		modelID := strings.TrimSpace(entry.ModelID)
		if kind == "shared" {
			preset = entry.SmartProxyPreset()
			if modelID == "" {
				modelID = "smart"
			}
		} else if modelID == "" {
			modelID = strings.TrimSpace(entry.Alias)
		}

		display := strings.TrimSpace(entry.DisplayName)
		if display == "" {
			display = entry.Alias
		}

		provider := strings.TrimSpace(entry.Provider)
		if provider == "" {
			if m.agentProvider != "" {
				provider = m.agentProvider
			} else {
				provider = "local"
			}
		}

		supportsImages := false
		if entry.SupportsImages != nil {
			supportsImages = *entry.SupportsImages
		}
		if visionMap != nil {
			if preset != "" {
				if v, ok := visionMap[preset]; ok {
					supportsImages = v
				}
			} else if modelID != "" {
				if v, ok := visionMap[modelID]; ok {
					supportsImages = v
				}
			}
		}

		thinkingLevels, thinkingMap := normalizeThinking(entry)

		out = append(out, CatalogModel{
			Alias:          strings.TrimSpace(entry.Alias),
			DisplayName:    display,
			Synonyms:       append([]string(nil), entry.Synonyms...),
			Provider:       provider,
			ModelID:        modelID,
			Preset:         preset,
			Kind:           kind,
			SupportsImages: supportsImages,
			ThinkingLevels: thinkingLevels,
			ThinkingMap:    thinkingMap,
		})
	}
	return out
}

func normalizeThinking(entry config.ModelCatalogEntry) ([]string, map[string]string) {
	if len(entry.ThinkingMap) > 0 {
		tm := make(map[string]string, len(entry.ThinkingMap))
		for k, v := range entry.ThinkingMap {
			nk := strings.ToLower(strings.TrimSpace(k))
			nv := strings.TrimSpace(v)
			if nk != "" && nv != "" {
				tm[nk] = nv
			}
		}
		levels := make([]string, 0, len(tm))
		for _, k := range thinking.Levels {
			if _, ok := tm[k]; ok {
				levels = append(levels, k)
			}
		}
		if len(levels) > 0 {
			return levels, tm
		}
	}
	if entry.Reasoning != nil && !*entry.Reasoning {
		return []string{"off"}, map[string]string{"off": "off"}
	}
	tm := make(map[string]string, len(thinking.Standard))
	for _, level := range thinking.Standard {
		tm[level] = level
	}
	return slices.Clone(thinking.Standard), tm
}

func (m *Manager) fetchSmartProxyStatus(ctx context.Context) (smartProxyStatusResponse, error) {
	url := strings.TrimRight(m.cfg.SmartProxyURL, "/") + "/smart-proxy/status"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return smartProxyStatusResponse{}, err
	}
	resp, err := m.httpClient.Do(req)
	if err != nil {
		return smartProxyStatusResponse{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return smartProxyStatusResponse{}, fmt.Errorf("smart-proxy status HTTP %d", resp.StatusCode)
	}
	var parsed smartProxyStatusResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 256*1024)).Decode(&parsed); err != nil {
		return smartProxyStatusResponse{}, err
	}
	return parsed, nil
}

func (m *Manager) postSmartProxySwitch(ctx context.Context, preset string) error {
	url := strings.TrimRight(m.cfg.SmartProxyURL, "/") + "/smart-proxy/switch"
	body, err := json.Marshal(map[string]string{"model": preset})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := m.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("smart-proxy switch HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return nil
}

func (m *Manager) querySlotsBusy(ctx context.Context) (busy bool, ok bool) {
	url := strings.TrimRight(m.cfg.SmartProxyURL, "/") + "/slots?model=smart"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false, false
	}
	resp, err := m.httpClient.Do(req)
	if err != nil {
		return false, false
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return false, false
	}
	var slots []struct {
		IsProcessing bool `json:"is_processing"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 256*1024)).Decode(&slots); err != nil {
		return false, false
	}
	for _, s := range slots {
		if s.IsProcessing {
			return true, true
		}
	}
	return false, true
}

func (m *Manager) refreshRouterVision(ctx context.Context) map[string]bool {
	url := strings.TrimRight(m.cfg.SmartProxyURL, "/") + "/models"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		m.mu.Lock()
		defer m.mu.Unlock()
		return copyBoolMap(m.routerVision)
	}
	resp, err := m.httpClient.Do(req)
	if err != nil {
		m.mu.Lock()
		defer m.mu.Unlock()
		return copyBoolMap(m.routerVision)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		m.mu.Lock()
		defer m.mu.Unlock()
		return copyBoolMap(m.routerVision)
	}

	var parsed struct {
		Data []struct {
			ID           string `json:"id"`
			Architecture *struct {
				InputModalities []string `json:"input_modalities"`
			} `json:"architecture"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1024*1024)).Decode(&parsed); err != nil {
		m.mu.Lock()
		defer m.mu.Unlock()
		return copyBoolMap(m.routerVision)
	}

	updated := make(map[string]bool, len(parsed.Data))
	for _, item := range parsed.Data {
		if item.ID == "" || item.Architecture == nil || len(item.Architecture.InputModalities) == 0 {
			continue
		}
		hasImage := slices.ContainsFunc(item.Architecture.InputModalities, func(mod string) bool {
			return strings.EqualFold(strings.TrimSpace(mod), "image")
		})
		updated[item.ID] = hasImage
	}

	m.mu.Lock()
	if len(updated) > 0 {
		m.routerVision = updated
	}
	out := copyBoolMap(m.routerVision)
	m.mu.Unlock()
	return out
}

func findCatalogByPreset(catalog []CatalogModel, preset string) (CatalogModel, bool) {
	for _, entry := range catalog {
		if entry.Preset != "" && strings.EqualFold(entry.Preset, preset) {
			return entry, true
		}
		if strings.EqualFold(entry.Alias, preset) {
			return entry, true
		}
	}
	return CatalogModel{}, false
}

func findCatalogByAliasOrPreset(catalog []CatalogModel, ref string) (CatalogModel, bool) {
	for _, entry := range catalog {
		if strings.EqualFold(entry.Alias, ref) || (entry.Preset != "" && strings.EqualFold(entry.Preset, ref)) {
			return entry, true
		}
	}
	return CatalogModel{}, false
}

func presetState(ps smartProxyStatusResponse, preset string) string {
	if st, ok := ps.Candidates[preset]; ok && st != "" {
		return strings.ToLower(st)
	}
	if st, ok := ps.Models[preset]; ok && st != "" {
		return strings.ToLower(st)
	}
	return ""
}

func modelStatus(ps smartProxyStatusResponse, entry CatalogModel) string {
	name := entry.Preset
	if name == "" {
		name = entry.ModelID
	}
	if st := ps.Models[name]; st != "" {
		return st
	}
	return ps.Candidates[name]
}

func isPresetLoaded(ps smartProxyStatusResponse, preset string) bool {
	return presetState(ps, preset) == "loaded"
}

func (m *Manager) findActiveSharedEntry(provID, activeAlias, loadedPreset string) (config.ModelCatalogEntry, bool) {
	resolveProv := func(e config.ModelCatalogEntry) string {
		p := strings.TrimSpace(e.Provider)
		if p != "" {
			return p
		}
		if m.agentProvider != "" {
			return m.agentProvider
		}
		return "local"
	}
	matchesRef := func(e config.ModelCatalogEntry, ref string) bool {
		ref = strings.TrimSpace(ref)
		if ref == "" {
			return false
		}
		return strings.EqualFold(strings.TrimSpace(e.Alias), ref) ||
			strings.EqualFold(e.SmartProxyPreset(), ref)
	}

	refs := []string{activeAlias, loadedPreset, m.cfg.DefaultShared}
	for _, ref := range refs {
		if strings.TrimSpace(ref) == "" {
			continue
		}
		for _, entry := range m.cfg.Catalog {
			if entry.Kind != "shared" && entry.Kind != "" {
				continue
			}
			if provID != "" && !strings.EqualFold(resolveProv(entry), provID) {
				continue
			}
			if matchesRef(entry, ref) {
				return entry, true
			}
		}
	}
	for _, entry := range m.cfg.Catalog {
		if entry.Kind != "shared" && entry.Kind != "" {
			continue
		}
		if provID != "" && !strings.EqualFold(resolveProv(entry), provID) {
			continue
		}
		return entry, true
	}
	return config.ModelCatalogEntry{}, false
}

func catalogEntryReasoning(entry config.ModelCatalogEntry) bool {
	if entry.Reasoning != nil {
		return *entry.Reasoning
	}
	if len(entry.ThinkingMap) == 1 {
		for _, v := range entry.ThinkingMap {
			if strings.EqualFold(strings.TrimSpace(v), "off") {
				return false
			}
		}
	}
	return true
}

func copyBoolMap(in map[string]bool) map[string]bool {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]bool, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
