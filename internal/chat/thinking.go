package chat

import (
	"context"
	"log/slog"
	"slices"
	"strings"

	"github.com/bowmanjd/attache/internal/events"
	"github.com/bowmanjd/attache/internal/models"
	"github.com/bowmanjd/attache/internal/store"
	"github.com/bowmanjd/attache/internal/thinking"
)

// ThinkingSetting is one model's row on the settings page.
type ThinkingSetting struct {
	Model       string
	DisplayName string
	Levels      []string
	// Default is the level the Member fixed for new Conversations. Empty means last used.
	Default string
	// LastUsed is the level that "last used" gives now.
	LastUsed string
}

// ThinkingSettings lists the models that offer a choice of thinking levels.
func (s *Service) ThinkingSettings(ctx context.Context, memberID string) ([]ThinkingSetting, error) {
	st, err := s.models.Status(ctx)
	if err != nil {
		return nil, err
	}
	prefs, err := s.store.GetThinkingPreferences(ctx, memberID)
	if err != nil {
		return nil, err
	}
	var out []ThinkingSetting
	for _, m := range st.Catalog {
		if len(m.ThinkingLevels) < 2 {
			continue
		}
		row := ThinkingSetting{Model: m.Alias, DisplayName: m.DisplayName, Levels: m.ThinkingLevels}
		if p := prefs[m.Alias]; slices.Contains(m.ThinkingLevels, p.Default) {
			row.Default = p.Default
		}
		row.LastUsed = thinking.Nearest(thinking.Normalize(prefs[m.Alias].LastUsed), m.ThinkingLevels)
		out = append(out, row)
	}
	return out, nil
}

// SaveThinkingDefaults stores the level each model starts with. An empty level means last used.
func (s *Service) SaveThinkingDefaults(ctx context.Context, memberID string, levels map[string]string) error {
	settings, err := s.ThinkingSettings(ctx, memberID)
	if err != nil {
		return err
	}
	for model, level := range levels {
		i := slices.IndexFunc(settings, func(t ThinkingSetting) bool { return t.Model == model })
		if i < 0 || (level != "" && !slices.Contains(settings[i].Levels, level)) {
			return ErrInvalidInput
		}
	}
	return s.store.SetThinkingDefaults(ctx, memberID, levels)
}

// DefaultThinkingLevel returns the level a Member's new Conversation starts with on a model.
func (s *Service) DefaultThinkingLevel(ctx context.Context, memberID string, model models.CatalogModel) string {
	prefs, err := s.store.GetThinkingPreferences(ctx, memberID)
	if err != nil {
		slog.Warn("could not read thinking preferences", "error", err)
	}
	p := prefs[model.Alias]
	level := p.Default
	if level == "" {
		level = p.LastUsed
	}
	return thinking.Nearest(thinking.Normalize(level), model.ThinkingLevels)
}

func (s *Service) rememberThinkingLevel(ctx context.Context, memberID string, model models.CatalogModel, level string) {
	if memberID == "" || model.Alias == "" || len(model.ThinkingLevels) < 2 || !slices.Contains(model.ThinkingLevels, level) {
		return
	}
	if err := s.store.SetLastThinkingLevel(ctx, memberID, model.Alias, level); err != nil {
		slog.Warn("could not remember the thinking level", "error", err)
	}
}

// activeModel returns the model that answers the next message. While a switch is
// under way, that is the model being loaded.
func activeModel(st ModelsState, conv store.Conversation) models.CatalogModel {
	if conv.ModelOverride != nil && strings.TrimSpace(*conv.ModelOverride) != "" {
		ov := strings.TrimSpace(*conv.ModelOverride)
		if m, ok := findModelInSlice(st.Catalog, ov); ok {
			return m
		}
		return models.CatalogModel{Alias: ov, DisplayName: ov, ModelID: ov, Kind: "conversation", ThinkingLevels: slices.Clone(thinking.Standard)}
	}
	alias := st.SharedModel
	if st.Switching && st.SwitchingTo != "" {
		alias = st.SwitchingTo
	}
	if m, ok := findModelInSlice(st.Catalog, alias); ok {
		return m
	}
	return models.CatalogModel{
		Alias:          st.SharedModel,
		DisplayName:    st.SharedModelDisplayName,
		SupportsImages: st.SupportsImages,
		ThinkingLevels: st.ThinkingLevels,
	}
}

// activeModelKnown is false while another program switches the Shared Model,
// because Attaché cannot tell which model will be loaded.
func activeModelKnown(st ModelsState, conv store.Conversation) bool {
	return conv.ModelOverride != nil || !st.Switching || st.SwitchingTo != ""
}

// thinkingLevel returns the level for a Conversation's next message from memberID:
// the Conversation's own level if it was chosen for this model, or else the Member's default.
func (s *Service) thinkingLevel(ctx context.Context, memberID string, conv store.Conversation, model models.CatalogModel) string {
	if conv.ThinkingModel != nil && !strings.EqualFold(*conv.ThinkingModel, model.Alias) {
		return s.DefaultThinkingLevel(ctx, memberID, model)
	}
	return thinking.Nearest(thinking.Normalize(conv.ThinkingLevel), model.ThinkingLevels)
}

// newConversationThinking returns the level and model to store with a new Conversation.
func (s *Service) newConversationThinking(ctx context.Context, memberID string) (level, model string) {
	if s.models == nil || !s.models.HasConfiguredModels() {
		return "", ""
	}
	st, err := s.models.Status(ctx)
	if err != nil {
		return "", ""
	}
	active := activeModel(st, store.Conversation{})
	return s.DefaultThinkingLevel(ctx, memberID, active), active.Alias
}

// updateThinkingForModel gives a Conversation the sender's default level when its
// model changed since the last message. The caller must hold the Conversation's group lock.
func (s *Service) updateThinkingForModel(ctx context.Context, memberID string, conv store.Conversation) {
	if conv.ThinkingModel == nil || s.models == nil || !s.models.HasConfiguredModels() || s.IsStreaming(conv.ID) {
		return
	}
	st, err := s.models.Status(ctx)
	if err != nil || !activeModelKnown(st, conv) {
		return
	}
	if alias := activeModel(st, conv).Alias; alias == "" || strings.EqualFold(*conv.ThinkingModel, alias) {
		return
	}
	st.Catalog = append(st.Catalog, s.extensionModelsForConversation(ctx, conv, st.Catalog, false)...)
	model := activeModel(st, conv)
	level := s.DefaultThinkingLevel(ctx, memberID, model)
	if err := s.store.UpdateConversationModel(ctx, conv.ID, nil, false, level, model.Alias); err != nil {
		slog.Warn("could not update the thinking level", "error", err)
		return
	}
	if model.Kind == "shared" {
		s.closeIdleAgent(ctx, conv.ID)
	} else if s.agent != nil {
		_ = s.agent.SetThinkingLevel(ctx, conv.ID, models.MapThinkingLevel(model, level))
	}
	if updated, err := s.store.GetConversation(ctx, conv.ID); err == nil {
		s.publishConvEvent(ctx, events.TypeConversationUpdated, updated.ID, updated.Participants, updated)
	}
}

// closeIdleAgent makes the next message start a new agent process. Every Shared Model has the
// same name in the agent, so a running process would keep the levels of the previous one.
func (s *Service) closeIdleAgent(ctx context.Context, conversationID string) {
	if s.agent == nil || !s.agent.IsRunning(conversationID) || s.agent.IsStreaming(conversationID) {
		return
	}
	path, err := s.agent.CloseConversation(ctx, conversationID)
	if err != nil {
		slog.Warn("could not close the agent process", "error", err)
		return
	}
	if path != "" {
		_ = s.store.SetConversationAgentFilePath(ctx, conversationID, path)
	}
}

// lastSender returns the Member who wrote the newest message, or the owner.
func (s *Service) lastSender(ctx context.Context, conv store.Conversation) string {
	msgs, err := s.store.ListMessages(ctx, conv.ID, store.MessageListOptions{Limit: 20})
	if err == nil {
		if sender := lastMemberSender(msgs); sender != "" {
			return sender
		}
	}
	return conv.Owner
}

func lastMemberSender(msgs []store.Message) string {
	for _, m := range slices.Backward(msgs) {
		if m.SenderKind == "member" && m.SenderID != nil && *m.SenderID != "" {
			return *m.SenderID
		}
	}
	return ""
}

// defaultForAgentSwitch returns the level for a model that Atty switches to when the
// person did not name one. Empty keeps the current level.
func (s *Service) defaultForAgentSwitch(ctx context.Context, conv store.Conversation, model models.CatalogModel) string {
	if conv.ThinkingModel == nil || strings.EqualFold(*conv.ThinkingModel, model.Alias) {
		return ""
	}
	return s.DefaultThinkingLevel(ctx, s.lastSender(ctx, conv), model)
}

// thinkingModelAfter keeps a level that applies to any model, such as live voice's "off", that way.
func thinkingModelAfter(conv store.Conversation, alias string) string {
	if conv.ThinkingModel == nil {
		return ""
	}
	return alias
}
