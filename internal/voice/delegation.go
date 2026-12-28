package voice

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/bowmanjd/attache/internal/chat"
	"github.com/bowmanjd/attache/internal/config"
	"github.com/bowmanjd/attache/internal/events"
	"github.com/bowmanjd/attache/internal/models"
	"github.com/bowmanjd/attache/internal/prompts"
	"github.com/bowmanjd/attache/internal/store"
)

type ServiceOptions struct {
	Config           *config.Config
	Store            *store.Store
	Chat             *chat.Service
	Hub              *events.Hub
	Announcer        *Announcer
	ModelSwapDelay   time.Duration
	LiveSpillTimeout time.Duration
}

type AskRequest struct {
	Task           string  `json:"task"`
	Model          *string `json:"model,omitempty"`
	Context        string  `json:"context,omitempty"`
	ConversationID string  `json:"conversation_id,omitempty"`
	SatelliteID    string  `json:"satellite_id,omitempty"`
	Force          bool    `json:"force,omitempty"`
}

type AskResponse struct {
	TaskID         string `json:"task_id"`
	ConversationID string `json:"conversation_id"`
	Status         string `json:"status"`
	Message        string `json:"message,omitempty"`
}

type TaskListResponse struct {
	Speaker     string            `json:"speaker"`
	ActiveCount int               `json:"active_count"`
	Tasks       []store.VoiceTask `json:"tasks"`
	Summary     string            `json:"summary"`
}

type ModelRequest struct {
	Model       string `json:"model"`
	SatelliteID string `json:"satellite_id,omitempty"`
	Force       bool   `json:"force,omitempty"`
}

type ModelResponse struct {
	Status      string `json:"status"`
	Model       string `json:"model"`
	DisplayName string `json:"display_name,omitempty"`
	Message     string `json:"message,omitempty"`
}

type StatusResponse struct {
	Speaker                string            `json:"speaker"`
	SmartProxyConfigured   bool              `json:"smart_proxy_configured"`
	SharedModel            string            `json:"shared_model"`
	SharedModelDisplayName string            `json:"shared_model_display_name,omitempty"`
	LoadedPreset           string            `json:"loaded_preset,omitempty"`
	Switching              bool              `json:"switching"`
	SwitchingTo            string            `json:"switching_to,omitempty"`
	Busy                   bool              `json:"busy"`
	SupportsImages         bool              `json:"supports_images"`
	ActiveTasks            []store.VoiceTask `json:"active_tasks"`
	ActiveTaskCount        int               `json:"active_task_count"`
}

// Service coordinates Home Assistant background voice delegation, live spoken
// conversations, delayed Shared Model swaps, voice_tasks, voice_bindings, and
// serialized per-satellite announcements.
type Service struct {
	cfg              *config.Config
	store            *store.Store
	chat             *chat.Service
	hub              *events.Hub
	prompts          *prompts.Library
	announcer        *Announcer
	ownsAnnouncer    bool
	modelSwapDelay   time.Duration
	liveSpillTimeout time.Duration

	liveMu            sync.Mutex
	activeTurns       map[string]*liveTurn
	activeTurnsByConv map[string]*liveTurn
	recentTurns       map[string]*liveTurn
	liveContexts      map[string]liveConversationContext

	bgCtx    context.Context
	bgCancel context.CancelFunc
	bgWG     sync.WaitGroup
}

func NewService(opts ServiceOptions) *Service {
	cfg := opts.Config
	if cfg == nil {
		cfg = config.Default()
	}

	delay := opts.ModelSwapDelay
	if delay <= 0 {
		delay = cfg.Voice.ModelSwapDelay.Duration
	}
	if delay <= 0 {
		delay = config.DefaultVoiceSwapDelay
	}

	spillTimeout := opts.LiveSpillTimeout
	if spillTimeout <= 0 {
		spillTimeout = cfg.Voice.LiveSpillTimeout.Duration
	}
	if spillTimeout <= 0 {
		spillTimeout = config.DefaultVoiceSpillTimeout
	}

	ann := opts.Announcer
	ownsAnn := false
	if ann == nil {
		caBundle := strings.TrimSpace(cfg.Voice.CABundleFile)
		if caBundle == "" {
			caBundle = strings.TrimSpace(cfg.Pi.CABundleFile)
		}
		if caBundle == "" {
			caBundle = strings.TrimSpace(cfg.Pi.CAFile)
		}
		ann = NewAnnouncer(AnnouncerConfig{
			HomeAssistantURL:   cfg.HomeAssistant.URL,
			DefaultSatelliteID: cfg.Voice.DefaultSatelliteID,
			ProxyURL:           cfg.Voice.ProxyURL,
			ProxyTokenFile:     cfg.Voice.ProxyTokenFile,
			CABundleFile:       caBundle,
		})
		ownsAnn = true
	}

	bgCtx, bgCancel := context.WithCancel(context.Background())
	return &Service{
		cfg:               cfg,
		store:             opts.Store,
		chat:              opts.Chat,
		hub:               opts.Hub,
		prompts:           prompts.New(cfg.PromptsDir),
		announcer:         ann,
		ownsAnnouncer:     ownsAnn,
		modelSwapDelay:    delay,
		liveSpillTimeout:  spillTimeout,
		activeTurns:       make(map[string]*liveTurn),
		activeTurnsByConv: make(map[string]*liveTurn),
		recentTurns:       make(map[string]*liveTurn),
		liveContexts:      make(map[string]liveConversationContext),
		bgCtx:             bgCtx,
		bgCancel:          bgCancel,
	}
}

func (s *Service) Announcer() *Announcer {
	if s == nil {
		return nil
	}
	return s.announcer
}

func (s *Service) Announce(satelliteID, message string) {
	if s == nil || s.announcer == nil {
		return
	}
	s.announcer.Announce(satelliteID, message)
}

func (s *Service) Close() {
	if s == nil {
		return
	}
	s.bgCancel()
	s.bgWG.Wait()
	if s.ownsAnnouncer && s.announcer != nil {
		s.announcer.Close()
	}
}

func (s *Service) Ask(ctx context.Context, speaker string, req AskRequest) (AskResponse, error) {
	taskText := strings.TrimSpace(req.Task)
	if taskText == "" {
		return AskResponse{}, fmt.Errorf("%w: task is required", chat.ErrInvalidInput)
	}
	resolvedSpeaker := normalizeSpeaker(speaker)

	var existingConv *store.Conversation
	convID := strings.TrimSpace(req.ConversationID)
	if convID != "" {
		conv, err := s.chat.GetVoiceConversation(ctx, resolvedSpeaker, convID)
		if err != nil {
			return AskResponse{}, err
		}
		existingConv = &conv
	}

	modelsMgr := s.chat.ModelsManager()
	var (
		modelRef       string
		hasModelReq    bool
		resolvedTarget models.CatalogModel
		hasResolved    bool
		needsSwap      bool
		useShared      bool
	)
	if req.Model != nil && strings.TrimSpace(*req.Model) != "" {
		modelRef = strings.TrimSpace(*req.Model)
		hasModelReq = true
		if strings.EqualFold(modelRef, "shared") {
			useShared = true
		} else if modelsMgr != nil && modelsMgr.HasConfiguredModels() {
			resolved, ok := modelsMgr.ResolveModel(modelRef, nil)
			if !ok {
				return AskResponse{}, fmt.Errorf("%w: %s", models.ErrUnknownModel, modelRef)
			}
			resolvedTarget = resolved
			hasResolved = true
			if resolved.Kind == "shared" && modelsMgr.HasSmartProxy() {
				useShared = true
				st, err := modelsMgr.Status(ctx)
				if err != nil || !isTargetAlreadyLoaded(st, resolved) {
					needsSwap = true
				}
			}
		}
	}

	if needsSwap && !req.Force && modelsMgr.IsBusy(ctx) {
		return AskResponse{
			TaskID:         "",
			ConversationID: convID,
			Status:         "model_switch_needs_confirmation",
			Message:        models.ErrSharedModelBusy.Error(),
		}, nil
	}

	satelliteID := strings.TrimSpace(req.SatelliteID)
	if satelliteID == "" && existingConv != nil && existingConv.VoiceSatelliteID != nil {
		satelliteID = strings.TrimSpace(*existingConv.VoiceSatelliteID)
	}
	if satelliteID == "" && s.announcer != nil {
		satelliteID = s.announcer.DefaultSatelliteID()
	}

	var conv store.Conversation
	if existingConv != nil {
		conv = *existingConv
	} else {
		var err error
		conv, err = s.chat.CreateVoiceConversation(ctx, resolvedSpeaker, "voice_delegation", satelliteID, "")
		if err != nil {
			return AskResponse{}, err
		}
	}

	if hasModelReq {
		if useShared {
			var sharedProvider, sharedModelID string
			if modelsMgr != nil {
				boot := modelsMgr.Bootstrap(ctx)
				sharedProvider = boot.SharedProvider
				sharedModelID = boot.SharedModelID
			}
			if updated, err := s.chat.SetVoiceConversationModel(ctx, conv.ID, nil, sharedProvider, sharedModelID); err == nil {
				conv = updated
			}
		} else if hasResolved {
			alias := resolvedTarget.Alias
			if updated, err := s.chat.SetVoiceConversationModel(ctx, conv.ID, &alias, resolvedTarget.Provider, resolvedTarget.ModelID); err == nil {
				conv = updated
			}
		} else {
			alias := modelRef
			if updated, err := s.chat.SetVoiceConversationModel(ctx, conv.ID, &alias, "", ""); err == nil {
				conv = updated
			}
		}
	}

	initialStatus := "running"
	if needsSwap {
		initialStatus = "waiting_for_model"
	}

	vt, err := s.store.CreateVoiceTask(ctx, store.CreateVoiceTaskParams{
		ConversationID: conv.ID,
		SatelliteID:    satelliteID,
		Status:         initialStatus,
	})
	if err != nil {
		return AskResponse{}, err
	}

	s.bgWG.Add(1)
	go func() {
		defer s.bgWG.Done()
		s.runDelegatedTask(vt.ID, conv.ID, resolvedSpeaker, satelliteID, taskText, req.Context, needsSwap, resolvedTarget)
	}()

	return AskResponse{
		TaskID:         vt.ID,
		ConversationID: conv.ID,
		Status:         initialStatus,
	}, nil
}

func (s *Service) runDelegatedTask(
	taskID, convID, speaker, satelliteID, taskText, contextRecap string,
	needsSwap bool,
	swapTarget models.CatalogModel,
) {
	if needsSwap {
		if !s.waitDelay(s.bgCtx, s.modelSwapDelay) {
			return
		}
		fallbackName, err := s.switchSharedModelAndWait(s.bgCtx, swapTarget)
		if err != nil {
			if s.bgCtx.Err() != nil {
				return
			}
			msg := formatSwapFailureAnnouncement(swapTarget.DisplayName, fallbackName)
			completedAt := store.NowRFC3339()
			_, _ = s.store.UpdateVoiceTask(s.bgCtx, taskID, store.UpdateVoiceTaskParams{
				Status:      "failed",
				Summary:     &msg,
				CompletedAt: &completedAt,
			})
			s.Announce(satelliteID, msg)
			return
		}
		_, _ = s.store.UpdateVoiceTask(s.bgCtx, taskID, store.UpdateVoiceTaskParams{
			Status: "running",
		})
	}

	// Subscribe before dispatching so fast replies cannot race past us.
	sub := s.hub.Subscribe(s.bgCtx, "", events.SubscribeOptions{
		ConversationID: convID,
		Mode:           "final",
		Internal:       true,
	})
	defer sub.Close()

	if _, err := s.chat.DispatchVoiceDelegationMessage(s.bgCtx, convID, speaker, taskText, contextRecap); err != nil {
		if s.bgCtx.Err() != nil {
			return
		}
		msg := CapAnnouncement("Sorry, I couldn't start that task: " + err.Error())
		completedAt := store.NowRFC3339()
		_, _ = s.store.UpdateVoiceTask(s.bgCtx, taskID, store.UpdateVoiceTaskParams{
			Status:      "failed",
			Summary:     &msg,
			CompletedAt: &completedAt,
		})
		s.Announce(satelliteID, msg)
		return
	}

	needsBrowser := false
	for {
		select {
		case <-s.bgCtx.Done():
			return
		case evt, ok := <-sub.Events:
			if !ok {
				return
			}
			switch evt.Type {
			case events.TypeMessageCreated:
				if msg, ok := extractStoreMessage(evt.Data); ok && msg.EventKind != nil {
					switch *msg.EventKind {
					case "browser_help_request":
						needsBrowser = true
						spoken := CapAnnouncement(msg.BodyMarkdown)
						_, _ = s.store.UpdateVoiceTask(s.bgCtx, taskID, store.UpdateVoiceTaskParams{
							Status:  "needs_browser",
							Summary: &spoken,
						})
					case "browser_drive_ended":
						needsBrowser = false
						_, _ = s.store.UpdateVoiceTask(s.bgCtx, taskID, store.UpdateVoiceTaskParams{
							Status: "running",
						})
					}
				}

			case events.TypeMessageCompleted:
				var body string
				if msg, ok := extractStoreMessage(evt.Data); ok {
					body = msg.BodyMarkdown
				}
				spoken := CapAnnouncement(body)
				if spoken == "" {
					spoken = "Your task is finished."
				}
				if needsBrowser {
					// Browser help request already announced once on the originating satellite;
					// keep watching so resuming after browser hand-back completes and announces.
					needsBrowser = false
					_, _ = s.store.UpdateVoiceTask(s.bgCtx, taskID, store.UpdateVoiceTaskParams{
						Status:  "needs_browser",
						Summary: &spoken,
					})
					continue
				}
				completedAt := store.NowRFC3339()
				_, _ = s.store.UpdateVoiceTask(s.bgCtx, taskID, store.UpdateVoiceTaskParams{
					Status:      "completed",
					Summary:     &spoken,
					CompletedAt: &completedAt,
				})
				s.Announce(satelliteID, spoken)
				return

			case events.TypeTurnAborted:
				completedAt := store.NowRFC3339()
				_, _ = s.store.UpdateVoiceTask(s.bgCtx, taskID, store.UpdateVoiceTaskParams{
					Status:      "aborted",
					CompletedAt: &completedAt,
				})
				return

			case events.TypeTurnError:
				notice := extractErrorMessage(evt.Data)
				if notice == "" {
					notice = "Atty stopped unexpectedly."
				}
				spoken := CapAnnouncement(notice)
				completedAt := store.NowRFC3339()
				_, _ = s.store.UpdateVoiceTask(s.bgCtx, taskID, store.UpdateVoiceTaskParams{
					Status:      "failed",
					Summary:     &spoken,
					CompletedAt: &completedAt,
				})
				s.Announce(satelliteID, spoken)
				return
			}
		}
	}
}

func (s *Service) GetTask(ctx context.Context, speaker, idOrConvID string) (store.VoiceTask, error) {
	vt, err := s.store.GetVoiceTaskVisibleTo(ctx, normalizeSpeaker(speaker), idOrConvID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return store.VoiceTask{}, chat.ErrNotFound
		}
		return store.VoiceTask{}, err
	}
	return vt, nil
}

func (s *Service) ListTasks(ctx context.Context, speaker string) (TaskListResponse, error) {
	resolved := normalizeSpeaker(speaker)
	tasks, err := s.store.ListVoiceTasksVisibleTo(ctx, resolved, false, 20)
	if err != nil {
		return TaskListResponse{}, err
	}
	if tasks == nil {
		tasks = []store.VoiceTask{}
	}
	activeCount := 0
	for _, t := range tasks {
		if isActiveTaskStatus(t.Status) {
			activeCount++
		}
	}
	return TaskListResponse{
		Speaker:     resolved,
		ActiveCount: activeCount,
		Tasks:       tasks,
		Summary:     summarizeVoiceTasks(tasks, activeCount),
	}, nil
}

func (s *Service) SetModel(ctx context.Context, _ string, req ModelRequest) (ModelResponse, error) {
	modelRef := strings.TrimSpace(req.Model)
	if modelRef == "" {
		return ModelResponse{}, fmt.Errorf("%w: model is required", chat.ErrInvalidInput)
	}

	modelsMgr := s.chat.ModelsManager()
	if modelsMgr == nil {
		return ModelResponse{}, fmt.Errorf("%w: model manager is unavailable", models.ErrUnknownModel)
	}

	var target models.CatalogModel
	if len(s.cfg.Models.Catalog) > 0 {
		resolved, ok := modelsMgr.ResolveModel(modelRef, nil)
		if !ok {
			return ModelResponse{}, fmt.Errorf("%w: %s", models.ErrUnknownModel, modelRef)
		}
		if modelsMgr.HasSmartProxy() && resolved.Kind != "shared" {
			return ModelResponse{}, fmt.Errorf("%w: %q is not a Shared Model", models.ErrUnknownModel, modelRef)
		}
		target = resolved
	} else {
		target = models.CatalogModel{
			Alias:       modelRef,
			DisplayName: modelRef,
			Preset:      modelRef,
			Kind:        "shared",
		}
	}

	if modelsMgr.HasSmartProxy() {
		if st, err := modelsMgr.Status(ctx); err == nil && isTargetAlreadyLoaded(st, target) {
			return ModelResponse{
				Status:      "ready",
				Model:       target.Alias,
				DisplayName: target.DisplayName,
				Message:     fmt.Sprintf("%s is already loaded.", target.DisplayName),
			}, nil
		}
		if !req.Force && modelsMgr.IsBusy(ctx) {
			return ModelResponse{
				Status:      "model_switch_needs_confirmation",
				Model:       target.Alias,
				DisplayName: target.DisplayName,
				Message:     models.ErrSharedModelBusy.Error(),
			}, nil
		}
	}

	satelliteID := strings.TrimSpace(req.SatelliteID)
	if satelliteID == "" && s.announcer != nil {
		satelliteID = s.announcer.DefaultSatelliteID()
	}

	s.bgWG.Add(1)
	go func() {
		defer s.bgWG.Done()
		if !s.waitDelay(s.bgCtx, s.modelSwapDelay) {
			return
		}
		fallbackName, err := s.switchSharedModelAndWait(s.bgCtx, target)
		if s.bgCtx.Err() != nil {
			return
		}
		if err != nil {
			s.Announce(satelliteID, formatSwapFailureAnnouncement(target.DisplayName, fallbackName))
			return
		}
		s.Announce(satelliteID, fmt.Sprintf("%s is ready.", target.DisplayName))
	}()

	return ModelResponse{
		Status:      "switching",
		Model:       target.Alias,
		DisplayName: target.DisplayName,
		Message:     fmt.Sprintf("Switching to %s shortly.", target.DisplayName),
	}, nil
}

func (s *Service) Status(ctx context.Context, speaker string) (StatusResponse, error) {
	resolved := normalizeSpeaker(speaker)
	active, err := s.store.ListVoiceTasksVisibleTo(ctx, resolved, true, 20)
	if err != nil {
		return StatusResponse{}, err
	}
	if active == nil {
		active = []store.VoiceTask{}
	}

	resp := StatusResponse{
		Speaker:         resolved,
		ActiveTasks:     active,
		ActiveTaskCount: len(active),
	}
	if modelsMgr := s.chat.ModelsManager(); modelsMgr != nil {
		if st, err := modelsMgr.Status(ctx); err == nil {
			resp.SmartProxyConfigured = st.SmartProxyConfigured
			resp.SharedModel = st.SharedModel
			resp.SharedModelDisplayName = st.SharedModelDisplayName
			resp.LoadedPreset = st.LoadedPreset
			resp.Switching = st.Switching
			resp.SwitchingTo = st.SwitchingTo
			resp.Busy = st.Busy
			resp.SupportsImages = st.SupportsImages
		}
	}
	return resp, nil
}

func (s *Service) switchSharedModelAndWait(ctx context.Context, target models.CatalogModel) (fallbackDisplayName string, err error) {
	modelsMgr := s.chat.ModelsManager()
	if modelsMgr == nil {
		return "", errors.New("model manager unavailable")
	}

	sub := s.hub.Subscribe(ctx, "", events.SubscribeOptions{
		Mode:     "final",
		Internal: true,
	})
	defer sub.Close()

	defAlias := strings.TrimSpace(s.cfg.Models.DefaultShared)
	hasFallback := modelsMgr.HasSmartProxy() && defAlias != "" && !strings.EqualFold(defAlias, target.Alias)
	if hasFallback {
		if defModel, ok := modelsMgr.ResolveModel(defAlias, nil); ok {
			if defModel.Preset != "" && strings.EqualFold(defModel.Preset, target.Preset) {
				hasFallback = false
			}
		}
	}

	st, switchErr := modelsMgr.SwitchSharedModel(ctx, target.Alias, true)
	if switchErr != nil {
		if !hasFallback {
			return "", switchErr
		}
		fbName := s.waitForFallbackStatus(ctx, sub, defAlias)
		return fbName, switchErr
	}
	if !st.Switching {
		return "", nil
	}

	var targetErr error
	for {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case evt, ok := <-sub.Events:
			if !ok {
				return "", errors.New("event hub closed while waiting for Shared Model")
			}
			if evt.Type != events.TypeSharedModelStatus {
				continue
			}
			data, ok := evt.Data.(map[string]any)
			if !ok {
				continue
			}
			status, _ := data["status"].(string)
			modelAlias, _ := data["model"].(string)
			displayName, _ := data["display_name"].(string)
			isFallback, _ := data["fallback"].(bool)
			errMsg, _ := data["error"].(string)

			if targetErr == nil && !isFallback && strings.EqualFold(modelAlias, target.Alias) {
				switch status {
				case "ready":
					return "", nil
				case "failed":
					if errMsg == "" {
						errMsg = fmt.Sprintf("failed to load %s", target.DisplayName)
					}
					targetErr = errors.New(errMsg)
					if !hasFallback {
						return "", targetErr
					}
				}
				continue
			}

			if targetErr != nil && (isFallback || strings.EqualFold(modelAlias, defAlias)) {
				switch status {
				case "ready":
					if displayName == "" {
						displayName = modelAlias
					}
					return displayName, targetErr
				case "failed":
					return "", targetErr
				}
			}
		}
	}
}

func (s *Service) waitForFallbackStatus(ctx context.Context, sub *events.Subscription, defAlias string) string {
	waitCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()

	for {
		select {
		case <-waitCtx.Done():
			return ""
		case evt, ok := <-sub.Events:
			if !ok {
				return ""
			}
			if evt.Type != events.TypeSharedModelStatus {
				continue
			}
			data, ok := evt.Data.(map[string]any)
			if !ok {
				continue
			}
			isFallback, _ := data["fallback"].(bool)
			status, _ := data["status"].(string)
			displayName, _ := data["display_name"].(string)
			modelAlias, _ := data["model"].(string)
			if !isFallback && !strings.EqualFold(modelAlias, defAlias) {
				continue
			}
			switch status {
			case "ready":
				if displayName == "" {
					displayName = modelAlias
				}
				return displayName
			case "failed":
				return ""
			}
		}
	}
}

func (s *Service) waitDelay(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func normalizeSpeaker(speaker string) string {
	sp := strings.TrimSpace(speaker)
	if sp == "" || strings.EqualFold(sp, "household") {
		return "household"
	}
	return sp
}

func isTargetAlreadyLoaded(st models.StatusSnapshot, target models.CatalogModel) bool {
	if st.Switching {
		return false
	}
	if strings.EqualFold(st.SharedModel, target.Alias) {
		return true
	}
	if target.Preset != "" && strings.EqualFold(st.LoadedPreset, target.Preset) {
		return true
	}
	return false
}

func isActiveTaskStatus(status string) bool {
	switch status {
	case "waiting_for_model", "running", "needs_browser":
		return true
	default:
		return false
	}
}

func summarizeVoiceTasks(tasks []store.VoiceTask, activeCount int) string {
	if len(tasks) == 0 {
		return "There are no voice tasks."
	}
	if activeCount == 0 {
		if len(tasks) == 1 {
			return fmt.Sprintf("No active tasks. Most recent task is %s.", tasks[0].Status)
		}
		return fmt.Sprintf("No active tasks. %d recent tasks.", len(tasks))
	}
	if activeCount == 1 {
		return fmt.Sprintf("1 active task (%s).", tasks[0].Status)
	}
	return fmt.Sprintf("%d active tasks.", activeCount)
}

func formatSwapFailureAnnouncement(targetName, fallbackName string) string {
	if targetName == "" {
		targetName = "that model"
	}
	if fallbackName != "" {
		return fmt.Sprintf("I couldn't load %s, so I switched back to %s.", targetName, fallbackName)
	}
	return fmt.Sprintf("I couldn't load %s.", targetName)
}

func extractStoreMessage(data any) (store.Message, bool) {
	switch v := data.(type) {
	case store.Message:
		return v, true
	case *store.Message:
		if v != nil {
			return *v, true
		}
	}
	return store.Message{}, false
}

func extractErrorMessage(data any) string {
	if m, ok := data.(map[string]any); ok {
		if s, ok := m["message"].(string); ok {
			return strings.TrimSpace(s)
		}
	}
	return ""
}
