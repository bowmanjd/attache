package chat

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/bowmanjd/attache/internal/agent"
	"github.com/bowmanjd/attache/internal/events"
	"github.com/bowmanjd/attache/internal/models"
	"github.com/bowmanjd/attache/internal/store"
	"github.com/bowmanjd/attache/internal/thinking"
)

type ModelsState = models.StatusSnapshot

// ModelLacksVisionError is returned when a Member sends image attachments while
// the active model does not accept image input. Uploaded attachments remain unlinked.
type ModelLacksVisionError struct {
	ActiveModel       string                `json:"active_model"`
	ActiveDisplayName string                `json:"active_display_name"`
	VisionModels      []models.CatalogModel `json:"vision_models"`
}

func (e ModelLacksVisionError) Error() string {
	name := e.ActiveDisplayName
	if name == "" {
		name = e.ActiveModel
	}
	if name == "" {
		return "The current model cannot read images."
	}
	return fmt.Sprintf("The current model (%s) cannot read images.", name)
}

func (e ModelLacksVisionError) Unwrap() error {
	return ErrConflict
}

type AgentSwitchModelRequest struct {
	Model    string `json:"model"`
	Thinking string `json:"thinking,omitempty"`
	Force    bool   `json:"force,omitempty"`
}

type AgentSwitchModelResponse struct {
	Kind               string `json:"kind"`
	Model              string `json:"model"`
	DisplayName        string `json:"display_name"`
	Provider           string `json:"provider,omitempty"`
	ModelID            string `json:"model_id,omitempty"`
	ThinkingLevel      string `json:"thinking_level,omitempty"`
	AgentThinkingLevel string `json:"agent_thinking_level,omitempty"`
	ApplyInAgent       bool   `json:"apply_in_agent"`
	Delayed            bool   `json:"delayed,omitempty"`
	DelayMS            int64  `json:"delay_ms,omitempty"`
	Switching          bool   `json:"switching,omitempty"`
	SupportsImages     bool   `json:"supports_images"`
	Message            string `json:"message"`
}

func (s *Service) ModelsManager() *models.Manager {
	return s.models
}

func (s *Service) SetModelsManager(m *models.Manager) {
	if s.models != nil && s.models != m {
		s.models.Close()
	}
	s.models = m
	if s.models != nil {
		s.models.SetActiveConversationsFunc(s.hasActiveConversations)
		s.models.SetActiveConversationsExcludingFunc(s.hasActiveConversationsExcluding)
	}
}

func (s *Service) RecordVoiceActivity(at time.Time) {
	if s.models != nil {
		s.models.RecordVoiceActivity(at)
	}
}

func (s *Service) hasActiveConversations() bool {
	return s.agent != nil && s.agent.HasActiveTurns()
}

func (s *Service) hasActiveConversationsExcluding(excludeConvID string) bool {
	return s.agent != nil && s.agent.HasActiveTurnsExcluding(excludeConvID)
}

func (s *Service) ModelsState(ctx context.Context, memberID, conversationID string) (ModelsState, error) {
	return s.modelsStateInternal(ctx, memberID, conversationID, true)
}

// ModelsStateForUI builds model state for web templates without spawning a new
// agent process solely to inspect owner extension models (it still queries live
// if the Conversation's process is already running or reuses cached owner models).
func (s *Service) ModelsStateForUI(ctx context.Context, memberID, conversationID string) (ModelsState, error) {
	return s.modelsStateInternal(ctx, memberID, conversationID, false)
}

func (s *Service) modelsStateInternal(ctx context.Context, memberID, conversationID string, allowSpawn bool) (ModelsState, error) {
	st, err := s.models.Status(ctx)
	if err != nil {
		return ModelsState{}, err
	}

	if conversationID != "" && memberID != "" {
		conv, err := s.GetConversation(ctx, memberID, conversationID)
		if err != nil {
			return ModelsState{}, err
		}
		extModels := s.extensionModelsForConversation(ctx, conv, st.Catalog, allowSpawn)
		if len(extModels) > 0 {
			st.Catalog = append(st.Catalog, extModels...)
		}
		s.populateConversationModelFields(ctx, &st, memberID, conv)
	} else if memberID != "" {
		st.ThinkingLevel = s.DefaultThinkingLevel(ctx, memberID, activeModel(st, store.Conversation{}))
	}

	return st, nil
}

func (s *Service) populateConversationModelFields(ctx context.Context, st *ModelsState, memberID string, conv store.Conversation) {
	model := activeModel(*st, conv)
	st.ConversationModel = model.Alias
	st.ConversationModelDisplayName = model.DisplayName
	st.ConversationModelKind = model.Kind
	st.ConversationSupportsImages = model.SupportsImages
	st.ConversationThinkingLevels = model.ThinkingLevels
	if conv.ModelOverride == nil {
		st.ConversationModelKind = "conversation"
		if st.SmartProxyConfigured {
			st.ConversationModelKind = "shared"
		}
	}
	st.ThinkingLevel = s.thinkingLevel(ctx, memberID, conv, model)
}

func (s *Service) extensionModelsForConversation(ctx context.Context, conv store.Conversation, baseCatalog []models.CatalogModel, allowSpawn bool) []models.CatalogModel {
	// Per contract: Member extension models never appear in voice Conversations.
	if conv.Origin == "voice_live" || conv.Origin == "voice_delegation" {
		return nil
	}
	if s.agent == nil {
		return nil
	}

	var avail []agent.AvailableModel
	var err error
	if s.agent.IsRunning(conv.ID) || allowSpawn {
		queryCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		avail, err = s.agent.ListAvailableModels(queryCtx, s.conversationSpec(conv))
		cancel()
		if err == nil {
			s.streamMu.Lock()
			s.ownerExtCache[conv.Owner] = avail
			s.streamMu.Unlock()
		}
	}
	if len(avail) == 0 {
		s.streamMu.Lock()
		avail = append([]agent.AvailableModel(nil), s.ownerExtCache[conv.Owner]...)
		s.streamMu.Unlock()
	}
	if len(avail) == 0 {
		return nil
	}

	ownerLabel := conv.Owner
	if s.roster != nil && conv.Owner != "" && conv.Owner != "household" {
		ownerLabel = s.roster.DisplayName(conv.Owner)
	}
	sourceLabel := "From " + ownerLabel

	known := make(map[string]bool, len(baseCatalog)*2)
	for _, entry := range baseCatalog {
		known[strings.ToLower(entry.Provider+"/"+entry.ModelID)] = true
		if entry.Preset != "" {
			known[strings.ToLower(entry.Provider+"/"+entry.Preset)] = true
		}
	}

	var out []models.CatalogModel
	for _, am := range avail {
		if strings.EqualFold(am.ModelID, "smart") {
			continue
		}
		key := strings.ToLower(am.Provider + "/" + am.ModelID)
		if known[key] {
			continue
		}
		known[key] = true
		out = append(out, models.CatalogModel{
			Alias:          am.Provider + "/" + am.ModelID,
			DisplayName:    am.DisplayName,
			Provider:       am.Provider,
			ModelID:        am.ModelID,
			Kind:           "extension",
			Source:         sourceLabel,
			SupportsImages: am.SupportsImages,
			ThinkingLevels: am.ThinkingLevels,
		})
	}
	return out
}

func (s *Service) SetSharedModel(ctx context.Context, modelAlias string, force bool) (ModelsState, error) {
	return s.models.SwitchSharedModel(ctx, modelAlias, force)
}

func (s *Service) SetConversationModel(ctx context.Context, memberID, conversationID, modelAlias, thinkingLevel string, force bool) (store.Conversation, error) {
	conv, err := s.GetConversation(ctx, memberID, conversationID)
	if err != nil {
		return store.Conversation{}, err
	}
	return s.applyConversationModelChange(ctx, memberID, conv, modelAlias, thinkingLevel, force)
}

func (s *Service) applyConversationModelChange(ctx context.Context, memberID string, conv store.Conversation, modelAlias, thinkingLevel string, force bool) (store.Conversation, error) {
	level := strings.ToLower(strings.TrimSpace(thinkingLevel))
	if level != "" && !thinking.Valid(level) {
		return store.Conversation{}, fmt.Errorf("%w: invalid thinking level %q", ErrInvalidInput, thinkingLevel)
	}

	st, err := s.models.Status(ctx)
	if err != nil {
		return store.Conversation{}, err
	}
	extModels := s.extensionModelsForConversation(ctx, conv, st.Catalog, false)
	previous := s.resolveActiveModelForConversation(ctx, conv, extModels)

	alias := strings.TrimSpace(modelAlias)
	var override *string
	setModel := false
	var targetProvider, targetModelID string

	if alias != "" {
		setModel = true
		if strings.EqualFold(alias, "shared") {
			override = nil
			boot := s.models.Bootstrap(ctx)
			targetProvider = boot.SharedProvider
			targetModelID = boot.SharedModelID
		} else {
			resolved, ok := s.models.ResolveModel(alias, extModels)
			if !ok {
				// Retry once with live extension models if the owner's agent hasn't been queried yet.
				extModels = s.extensionModelsForConversation(ctx, conv, st.Catalog, true)
				resolved, ok = s.models.ResolveModel(alias, extModels)
			}
			if !ok {
				if len(s.cfg.Models.Catalog) == 0 && !s.models.HasSmartProxy() {
					// No catalog configured: allow arbitrary model override string for dev/tests.
					override = &alias
				} else {
					return store.Conversation{}, fmt.Errorf("%w: %s", models.ErrUnknownModel, alias)
				}
			} else {
				if resolved.Kind == "shared" && s.models.HasSmartProxy() {
					if _, err := s.models.SwitchSharedModel(ctx, resolved.Alias, force); err != nil {
						return store.Conversation{}, err
					}
					override = nil
					boot := s.models.Bootstrap(ctx)
					targetProvider = boot.SharedProvider
					targetModelID = boot.SharedModelID
				} else {
					val := resolved.Alias
					override = &val
					targetProvider = resolved.Provider
					targetModelID = resolved.ModelID
				}
			}
		}
	}

	changed := conv
	if setModel {
		changed.ModelOverride = override
	}
	target := s.resolveActiveModelForConversation(ctx, changed, extModels)
	levelModel := previous.Alias
	if conv.ThinkingModel != nil {
		levelModel = *conv.ThinkingModel
	}
	newModel := !strings.EqualFold(levelModel, target.Alias)
	newLevel := level
	isVoice := conv.Origin == "voice_live" || conv.Origin == "voice_delegation"
	if newLevel == "" && newModel && (conv.ThinkingModel != nil || !isVoice) {
		newLevel = s.DefaultThinkingLevel(ctx, memberID, target)
	}
	thinkingModel := ""
	if newLevel != "" {
		thinkingModel = target.Alias
	}
	if err := s.store.UpdateConversationModel(ctx, conv.ID, override, setModel, newLevel, thinkingModel); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return store.Conversation{}, ErrNotFound
		}
		return store.Conversation{}, err
	}

	s.rememberThinkingLevel(ctx, memberID, target, level)

	if target.Kind == "shared" && (newModel || !strings.EqualFold(previous.Alias, target.Alias)) {
		mu := s.group.lockFor(conv.ID)
		mu.Lock()
		s.closeIdleAgent(ctx, conv.ID)
		mu.Unlock()
	}
	updated, err := s.store.GetConversation(ctx, conv.ID)
	if err != nil {
		return store.Conversation{}, err
	}

	if s.agent != nil && s.agent.IsRunning(conv.ID) {
		if setModel && targetProvider != "" && targetModelID != "" {
			_ = s.agent.SetModel(ctx, conv.ID, targetProvider, targetModelID)
		}
		if newLevel != "" {
			_ = s.agent.SetThinkingLevel(ctx, conv.ID, models.MapThinkingLevel(target, newLevel))
		}
	}

	s.publishConvEvent(ctx, events.TypeConversationUpdated, updated.ID, updated.Participants, updated)
	return updated, nil
}

func (s *Service) resolveActiveModelForConversation(ctx context.Context, conv store.Conversation, extModels []models.CatalogModel) models.CatalogModel {
	st, err := s.models.Status(ctx)
	if err != nil {
		return models.CatalogModel{}
	}
	st.Catalog = append(st.Catalog, extModels...)
	return activeModel(st, conv)
}

func (s *Service) checkVisionForAttachments(ctx context.Context, conv store.Conversation, attachmentIDs []string) error {
	if len(attachmentIDs) == 0 {
		return nil
	}
	// If neither smart-proxy nor a model catalog is configured, do not block attachments.
	if s.models == nil || !s.models.HasConfiguredModels() {
		return nil
	}

	st, err := s.models.Status(ctx)
	if err != nil {
		return nil
	}
	extModels := s.extensionModelsForConversation(ctx, conv, st.Catalog, false)
	all := append(st.Catalog, extModels...)

	var activeSupportsImages bool
	var activeModel, activeDisplay string

	if conv.ModelOverride != nil && strings.TrimSpace(*conv.ModelOverride) != "" {
		ov := strings.TrimSpace(*conv.ModelOverride)
		activeModel = ov
		activeDisplay = ov
		if m, ok := findModelInSlice(all, ov); ok {
			activeSupportsImages = m.SupportsImages
			activeDisplay = m.DisplayName
		} else {
			// Unknown custom override without metadata: do not block blindly.
			return nil
		}
	} else {
		activeSupportsImages = st.SupportsImages
		activeModel = st.SharedModel
		activeDisplay = st.SharedModelDisplayName
	}

	if activeSupportsImages {
		return nil
	}

	var visionModels []models.CatalogModel
	for _, m := range all {
		if m.SupportsImages {
			visionModels = append(visionModels, m)
		}
	}
	if visionModels == nil {
		visionModels = []models.CatalogModel{}
	}

	return ModelLacksVisionError{
		ActiveModel:       activeModel,
		ActiveDisplayName: activeDisplay,
		VisionModels:      visionModels,
	}
}

func (s *Service) handleModelSlashCommand(ctx context.Context, memberID string, conv store.Conversation, fields []string) (SendMessageResult, error) {
	var model string
	var force bool
	for _, tok := range fields[1:] {
		switch lower := strings.ToLower(tok); {
		case lower == "--force" || lower == "-f":
			force = true
		case model == "":
			model = tok
		default:
			return SendMessageResult{}, fmt.Errorf("%w: usage: /model <name>. To change the thinking level, use /thinking <level>", ErrInvalidInput)
		}
	}
	if model == "" {
		return s.postCommandNotice(ctx, conv, "model", s.describeActiveModel(ctx, memberID, conv))
	}
	updated, err := s.SetConversationModel(ctx, memberID, conv.ID, model, "", force)
	if level := strings.ToLower(model); errors.Is(err, models.ErrUnknownModel) && thinking.Valid(level) {
		return SendMessageResult{}, fmt.Errorf("%w. To change the thinking level, use /thinking %s", err, level)
	}
	if err != nil {
		return SendMessageResult{}, err
	}
	return s.postCommandNotice(ctx, updated, "model", s.describeActiveModel(ctx, memberID, updated))
}

func (s *Service) handleThinkingSlashCommand(ctx context.Context, memberID string, conv store.Conversation, fields []string) (SendMessageResult, error) {
	if len(fields) > 2 {
		return SendMessageResult{}, fmt.Errorf("%w: usage: /thinking <level>", ErrInvalidInput)
	}
	st, err := s.modelsStateInternal(ctx, memberID, conv.ID, false)
	if err != nil {
		return SendMessageResult{}, err
	}
	available := strings.Join(st.ConversationThinkingLevels, ", ")
	if len(fields) == 1 {
		return s.postCommandNotice(ctx, conv, "thinking", fmt.Sprintf("Thinking level: %s. Available for %s: %s", st.ThinkingLevel, st.ConversationModelDisplayName, available))
	}
	level := strings.ToLower(fields[1])
	if !slices.Contains(st.ConversationThinkingLevels, level) {
		return SendMessageResult{}, fmt.Errorf("%w: thinking level %q is not available for %s. Available: %s", ErrInvalidInput, fields[1], st.ConversationModelDisplayName, available)
	}
	updated, err := s.SetConversationModel(ctx, memberID, conv.ID, "", level, false)
	if err != nil {
		return SendMessageResult{}, err
	}
	return s.postCommandNotice(ctx, updated, "thinking", "Thinking level: "+level)
}

func (s *Service) postCommandNotice(ctx context.Context, conv store.Conversation, action, notice string) (SendMessageResult, error) {
	msg, err := s.store.CreateMessage(ctx, store.CreateMessageParams{
		ConversationID:    conv.ID,
		SenderKind:        "system",
		SenderDisplayName: "System",
		BodyMarkdown:      notice,
		SentToAgent:       true,
	})
	if err != nil {
		return SendMessageResult{}, err
	}
	s.publishConvEvent(ctx, events.TypeMessageCreated, conv.ID, conv.Participants, msg)
	return SendMessageResult{Action: action, Message: &msg, Conversation: &conv}, nil
}

func (s *Service) BootstrapForAgent(ctx context.Context, _ agent.CallbackScope) models.BootstrapPayload {
	if s.models == nil {
		return models.BootstrapPayload{}
	}
	return s.models.Bootstrap(ctx)
}

func (s *Service) SwitchModelForAgent(ctx context.Context, scope agent.CallbackScope, req AgentSwitchModelRequest) (AgentSwitchModelResponse, error) {
	conv, err := s.store.GetConversation(ctx, scope.ConversationID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return AgentSwitchModelResponse{}, ErrNotFound
		}
		return AgentSwitchModelResponse{}, err
	}

	modelRef := strings.TrimSpace(req.Model)
	level := strings.ToLower(strings.TrimSpace(req.Thinking))
	if modelRef == "" && level == "" {
		return AgentSwitchModelResponse{}, fmt.Errorf("%w: model or thinking is required", ErrInvalidInput)
	}
	if level != "" && !thinking.Valid(level) {
		return AgentSwitchModelResponse{}, fmt.Errorf("%w: invalid thinking level %q", ErrInvalidInput, req.Thinking)
	}

	st, err := s.models.Status(ctx)
	if err != nil {
		return AgentSwitchModelResponse{}, err
	}
	extModels := s.extensionModelsForConversation(ctx, conv, st.Catalog, false)

	// Thinking-only update without changing model.
	if modelRef == "" {
		active := s.resolveActiveModelForConversation(ctx, conv, extModels)
		if err := s.store.UpdateConversationModel(ctx, conv.ID, nil, false, level, thinkingModelAfter(conv, active.Alias)); err != nil {
			return AgentSwitchModelResponse{}, err
		}
		updated, err := s.store.GetConversation(ctx, conv.ID)
		if err == nil {
			s.publishConvEvent(ctx, events.TypeConversationUpdated, updated.ID, updated.Participants, updated)
		}
		agentThink := models.MapThinkingLevel(active, level)
		return AgentSwitchModelResponse{
			Kind:               active.Kind,
			Model:              active.Alias,
			DisplayName:        active.DisplayName,
			ThinkingLevel:      level,
			AgentThinkingLevel: agentThink,
			ApplyInAgent:       true,
			SupportsImages:     active.SupportsImages,
			Message:            fmt.Sprintf("Thinking level set to %s.", level),
		}, nil
	}

	// Returning explicitly to "shared".
	if strings.EqualFold(modelRef, "shared") {
		boot := s.models.Bootstrap(ctx)
		following := conv
		following.ModelOverride = nil
		active := activeModel(st, following)
		if level == "" {
			level = s.defaultForAgentSwitch(ctx, conv, active)
		}
		if err := s.store.UpdateConversationModel(ctx, conv.ID, nil, true, level, thinkingModelAfter(conv, active.Alias)); err != nil {
			return AgentSwitchModelResponse{}, err
		}
		updated, err := s.store.GetConversation(ctx, conv.ID)
		if err == nil {
			s.publishConvEvent(ctx, events.TypeConversationUpdated, updated.ID, updated.Participants, updated)
		}
		var agentThink string
		if level != "" {
			agentThink = models.MapThinkingLevel(active, level)
		}
		return AgentSwitchModelResponse{
			Kind:               "shared",
			Model:              st.SharedModel,
			DisplayName:        st.SharedModelDisplayName,
			Provider:           boot.SharedProvider,
			ModelID:            boot.SharedModelID,
			ThinkingLevel:      level,
			AgentThinkingLevel: agentThink,
			ApplyInAgent:       conv.ModelOverride != nil || agentThink != "",
			SupportsImages:     st.SupportsImages,
			Message:            fmt.Sprintf("Conversation now follows the Shared Model (%s).", st.SharedModelDisplayName),
		}, nil
	}

	resolved, ok := s.models.ResolveModel(modelRef, extModels)
	if !ok {
		extModels = s.extensionModelsForConversation(ctx, conv, st.Catalog, true)
		resolved, ok = s.models.ResolveModel(modelRef, extModels)
	}
	if !ok {
		return AgentSwitchModelResponse{}, fmt.Errorf("%w: %s", models.ErrUnknownModel, modelRef)
	}

	if level == "" {
		level = s.defaultForAgentSwitch(ctx, conv, resolved)
	}
	thinkingModel := thinkingModelAfter(conv, resolved.Alias)
	var agentThink string
	if level != "" {
		agentThink = models.MapThinkingLevel(resolved, level)
	}

	if resolved.Kind == "shared" && s.models.HasSmartProxy() {
		boot := s.models.Bootstrap(ctx)
		wasOverridden := conv.ModelOverride != nil && *conv.ModelOverride != ""

		// In voice_live, delay the Shared Model swap so Atty finishes speaking cleanly.
		if scope.Origin == "voice_live" {
			delay := s.cfg.Voice.ModelSwapDelay.Duration
			if delay <= 0 {
				delay = 3 * time.Second
			}
			if _, err := s.models.ScheduleDelayedSharedSwitchForConversation(ctx, conv.ID, delay, resolved.Alias, req.Force); err != nil {
				return AgentSwitchModelResponse{}, err
			}
			_ = s.store.UpdateConversationModel(ctx, conv.ID, nil, true, level, thinkingModel)
			if updated, err := s.store.GetConversation(ctx, conv.ID); err == nil {
				s.publishConvEvent(ctx, events.TypeConversationUpdated, updated.ID, updated.Participants, updated)
			}
			return AgentSwitchModelResponse{
				Kind:               "shared",
				Model:              resolved.Alias,
				DisplayName:        resolved.DisplayName,
				Provider:           boot.SharedProvider,
				ModelID:            boot.SharedModelID,
				ThinkingLevel:      level,
				AgentThinkingLevel: agentThink,
				ApplyInAgent:       wasOverridden || agentThink != "",
				Delayed:            true,
				DelayMS:            delay.Milliseconds(),
				Switching:          true,
				SupportsImages:     resolved.SupportsImages,
				Message:            fmt.Sprintf("Switching the Shared Model to %s shortly.", resolved.DisplayName),
			}, nil
		}

		newState, err := s.models.SwitchSharedModelForConversation(ctx, conv.ID, resolved.Alias, req.Force)
		if err != nil {
			return AgentSwitchModelResponse{}, err
		}
		_ = s.store.UpdateConversationModel(ctx, conv.ID, nil, true, level, thinkingModel)
		if updated, err := s.store.GetConversation(ctx, conv.ID); err == nil {
			s.publishConvEvent(ctx, events.TypeConversationUpdated, updated.ID, updated.Participants, updated)
		}
		msg := fmt.Sprintf("Shared Model is now %s.", resolved.DisplayName)
		if newState.Switching {
			msg = fmt.Sprintf("Loading Shared Model %s now.", resolved.DisplayName)
		}
		return AgentSwitchModelResponse{
			Kind:               "shared",
			Model:              resolved.Alias,
			DisplayName:        resolved.DisplayName,
			Provider:           boot.SharedProvider,
			ModelID:            boot.SharedModelID,
			ThinkingLevel:      level,
			AgentThinkingLevel: agentThink,
			ApplyInAgent:       wasOverridden || agentThink != "",
			Switching:          newState.Switching,
			SupportsImages:     resolved.SupportsImages,
			Message:            msg,
		}, nil
	}

	// Per-Conversation or Member extension model: persist override and instruct extension to update the active model.
	overrideVal := resolved.Alias
	if err := s.store.UpdateConversationModel(ctx, conv.ID, &overrideVal, true, level, thinkingModel); err != nil {
		return AgentSwitchModelResponse{}, err
	}
	if updated, err := s.store.GetConversation(ctx, conv.ID); err == nil {
		s.publishConvEvent(ctx, events.TypeConversationUpdated, updated.ID, updated.Participants, updated)
	}
	return AgentSwitchModelResponse{
		Kind:               resolved.Kind,
		Model:              resolved.Alias,
		DisplayName:        resolved.DisplayName,
		Provider:           resolved.Provider,
		ModelID:            resolved.ModelID,
		ThinkingLevel:      level,
		AgentThinkingLevel: agentThink,
		ApplyInAgent:       true,
		SupportsImages:     resolved.SupportsImages,
		Message:            fmt.Sprintf("Switched this Conversation to %s.", resolved.DisplayName),
	}, nil
}

func (s *Service) handleAgentModelChanged(ctx context.Context, conv store.Conversation, evt agent.Event) {
	if s.models == nil {
		return
	}
	var setModel bool
	var override *string
	if evt.ModelID != "" {
		if strings.EqualFold(evt.ModelID, "smart") && s.models.HasSmartProxy() {
			setModel = true
			override = nil
		} else {
			query := evt.ModelID
			if evt.ModelProvider != "" {
				query = evt.ModelProvider + "/" + evt.ModelID
			}
			extModels := s.extensionModelsForConversation(ctx, conv, nil, false)
			if resolved, ok := s.models.ResolveModel(query, extModels); ok {
				if resolved.Kind == "shared" && s.models.HasSmartProxy() {
					setModel = true
					override = nil
				} else {
					val := resolved.Alias
					setModel = true
					override = &val
				}
			} else {
				val := query
				setModel = true
				override = &val
			}
		}
	}

	level := strings.ToLower(strings.TrimSpace(evt.ThinkingLevel))
	if !thinking.Valid(level) {
		level = ""
	}
	if level != "" && conv.ThinkingModel != nil {
		changed := conv
		if setModel {
			changed.ModelOverride = override
		}
		// Asking the agent for its models here would wait for the process that sent this event.
		model := s.resolveActiveModelForConversation(ctx, changed, nil)
		// The agent reports its own name for the level, and adjusts it when the model changes.
		// Neither is a choice to remember.
		if !strings.EqualFold(*conv.ThinkingModel, model.Alias) || level == models.MapThinkingLevel(model, conv.ThinkingLevel) {
			level = ""
		}
	}
	if setModel || level != "" {
		_ = s.store.UpdateConversationModel(ctx, conv.ID, override, setModel, level, "")
	}
	if updated, err := s.store.GetConversation(ctx, conv.ID); err == nil {
		s.publishConvEvent(ctx, events.TypeConversationUpdated, updated.ID, updated.Participants, updated)
	}
}

func findModelInSlice(list []models.CatalogModel, ref string) (models.CatalogModel, bool) {
	for _, m := range list {
		if strings.EqualFold(m.Alias, ref) ||
			(m.Preset != "" && strings.EqualFold(m.Preset, ref)) ||
			strings.EqualFold(m.Provider+"/"+m.ModelID, ref) {
			return m, true
		}
	}
	return models.CatalogModel{}, false
}
