package chat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/bowmanjd/attache/internal/agent"
	"github.com/bowmanjd/attache/internal/config"
	"github.com/bowmanjd/attache/internal/events"
	"github.com/bowmanjd/attache/internal/store"
)

var (
	ErrForbidden      = errors.New("forbidden")
	ErrNotFound       = errors.New("not found")
	ErrConflict       = errors.New("conflict")
	ErrInvalidInput   = errors.New("invalid input")
	ErrUnknownCommand = errors.New("unknown command")
)

type ChannelAlreadyLinkedError struct {
	ConversationID string
}

func (e ChannelAlreadyLinkedError) Error() string {
	return fmt.Sprintf("channel already linked to conversation %s", e.ConversationID)
}

func (e ChannelAlreadyLinkedError) Unwrap() error {
	return ErrConflict
}

type CreateConversationOptions struct {
	Owner             string
	Participants      []string
	Title             string
	Origin            string
	GroupReplyMode    string
	ExternalChannelID string
}

type SendMessageRequest struct {
	Body     string
	Origin   string
	Delivery string // "", "steer", "follow_up"
	Trigger  string // "", "auto", "always", "never"
}

type BridgeMessageRequest struct {
	Body            string
	ExternalUserID  string
	DisplayName     string
	SourceMessageID string
	Trigger         string // "", "auto", "always", "never"
	Delivery        string // "", "steer", "follow_up"
}

type SendMessageResult struct {
	Action       string              `json:"action"` // "sent", "stored", "duplicate", "new_conversation", "compacted"
	Deduplicated bool                `json:"deduplicated,omitempty"`
	Message      *store.Message      `json:"message,omitempty"`
	Conversation *store.Conversation `json:"conversation,omitempty"`
}

type ModelsState struct {
	SharedModel       string                     `json:"shared_model"`
	Switching         bool                       `json:"switching"`
	Busy              bool                       `json:"busy"`
	SupportsImages    bool                       `json:"supports_images"`
	ThinkingLevels    []string                   `json:"thinking_levels"`
	Catalog           []config.ModelCatalogEntry `json:"catalog"`
	ConversationModel string                     `json:"conversation_model,omitempty"`
	ThinkingLevel     string                     `json:"thinking_level,omitempty"`
}

type Service struct {
	cfg    *config.Config
	store  *store.Store
	agent  *agent.Manager
	hub    *events.Hub
	roster *config.MemberRoster

	streamMu     sync.Mutex
	streamStatus map[string]string
	sharedModel  string
}

func NewService(cfg *config.Config, st *store.Store, mgr *agent.Manager, hub *events.Hub) *Service {
	shared := strings.TrimSpace(cfg.Models.DefaultShared)
	if shared == "" {
		for _, entry := range cfg.Models.Catalog {
			if entry.Kind == "shared" || entry.Kind == "" {
				shared = entry.Alias
				break
			}
		}
	}
	if shared == "" {
		shared = strings.TrimSpace(cfg.Pi.Model)
	}
	return &Service{
		cfg:          cfg,
		store:        st,
		agent:        mgr,
		hub:          hub,
		streamStatus: make(map[string]string),
		sharedModel:  shared,
	}
}

func (s *Service) SetAgentManager(mgr *agent.Manager) {
	s.agent = mgr
}

func (s *Service) SetRoster(roster *config.MemberRoster) {
	s.roster = roster
}

func (s *Service) IsStreaming(conversationID string) bool {
	if s.agent == nil {
		return false
	}
	return s.agent.IsStreaming(conversationID)
}

func (s *Service) CreateConversation(ctx context.Context, memberID string, title string, origin string) (store.Conversation, error) {
	return s.CreateConversationWithOptions(ctx, memberID, CreateConversationOptions{
		Owner:  memberID,
		Title:  title,
		Origin: origin,
	})
}

func (s *Service) CreateConversationWithOptions(ctx context.Context, memberID string, opts CreateConversationOptions) (store.Conversation, error) {
	owner := strings.TrimSpace(opts.Owner)
	if owner == "" {
		owner = memberID
	}
	if owner != memberID && owner != "household" {
		return store.Conversation{}, fmt.Errorf("%w: cannot create a Conversation owned by another Member", ErrForbidden)
	}
	origin := opts.Origin
	if origin == "" {
		origin = "web"
	}
	groupMode := strings.TrimSpace(opts.GroupReplyMode)
	if groupMode != "" && groupMode != "auto" && groupMode != "mentions_only" {
		return store.Conversation{}, fmt.Errorf("%w: group_reply_mode must be auto or mentions_only", ErrInvalidInput)
	}

	participants := make([]string, 0, len(opts.Participants)+1)
	if owner == "household" {
		if s.roster != nil && len(s.roster.Members) > 0 {
			participants = append(participants, s.roster.Names()...)
		}
		if memberID != "" {
			participants = append(participants, memberID)
		}
	} else {
		participants = append(participants, memberID)
		for _, p := range opts.Participants {
			p = strings.TrimSpace(p)
			if p == "" || strings.EqualFold(p, "household") {
				continue
			}
			participants = append(participants, p)
		}
	}

	conv, err := s.store.CreateConversation(ctx, store.CreateConversationParams{
		Owner:          owner,
		Title:          opts.Title,
		Origin:         origin,
		GroupReplyMode: groupMode,
		Participants:   participants,
		AddedBy:        memberID,
	})
	if err != nil {
		return store.Conversation{}, err
	}
	s.publishConvEvent(ctx, events.TypeConversationUpdated, conv.ID, conv.Participants, conv)
	return conv, nil
}

func (s *Service) CreateBridgeConversation(ctx context.Context, platform string, opts CreateConversationOptions) (store.Conversation, error) {
	channelID := strings.TrimSpace(opts.ExternalChannelID)
	if channelID == "" {
		return store.Conversation{}, fmt.Errorf("%w: external_channel_id is required for bridge tokens", ErrInvalidInput)
	}
	if existing, err := s.store.GetConversationLink(ctx, platform, channelID); err == nil {
		return store.Conversation{}, ChannelAlreadyLinkedError{ConversationID: existing.ConversationID}
	} else if !errors.Is(err, store.ErrNotFound) {
		return store.Conversation{}, err
	}

	owner := strings.TrimSpace(opts.Owner)
	if owner == "" {
		owner = "household"
	}
	groupMode := strings.TrimSpace(opts.GroupReplyMode)
	if groupMode != "" && groupMode != "auto" && groupMode != "mentions_only" {
		return store.Conversation{}, fmt.Errorf("%w: group_reply_mode must be auto or mentions_only", ErrInvalidInput)
	}

	participants := append([]string(nil), opts.Participants...)
	if owner == "household" && len(participants) == 0 && s.roster != nil {
		participants = s.roster.Names()
	}

	conv, err := s.store.CreateConversation(ctx, store.CreateConversationParams{
		Owner:          owner,
		Title:          opts.Title,
		Origin:         "bridge",
		GroupReplyMode: groupMode,
		Participants:   participants,
	})
	if err != nil {
		return store.Conversation{}, err
	}
	if err := s.store.LinkConversation(ctx, platform, channelID, conv.ID); err != nil {
		_ = s.store.DeleteConversation(ctx, conv.ID)
		if errors.Is(err, store.ErrConflict) {
			if existing, gerr := s.store.GetConversationLink(ctx, platform, channelID); gerr == nil {
				return store.Conversation{}, ChannelAlreadyLinkedError{ConversationID: existing.ConversationID}
			}
		}
		return store.Conversation{}, err
	}
	s.publishConvEvent(ctx, events.TypeConversationUpdated, conv.ID, conv.Participants, conv)
	return conv, nil
}

func (s *Service) ListBridgeConversations(ctx context.Context, platform, externalChannelID string, opts store.ConversationListOptions) ([]store.Conversation, error) {
	if ch := strings.TrimSpace(externalChannelID); ch != "" {
		link, err := s.store.GetConversationLink(ctx, platform, ch)
		if errors.Is(err, store.ErrNotFound) {
			return []store.Conversation{}, nil
		}
		if err != nil {
			return nil, err
		}
		conv, err := s.store.GetConversation(ctx, link.ConversationID)
		if errors.Is(err, store.ErrNotFound) {
			return []store.Conversation{}, nil
		}
		if err != nil {
			return nil, err
		}
		return []store.Conversation{conv}, nil
	}
	return s.store.ListLinkedConversations(ctx, platform, opts)
}

func (s *Service) GetBridgeConversation(ctx context.Context, platform, conversationID string) (store.Conversation, error) {
	linked, err := s.store.IsConversationLinkedToPlatform(ctx, conversationID, platform)
	if err != nil {
		return store.Conversation{}, err
	}
	if !linked {
		return store.Conversation{}, ErrNotFound
	}
	conv, err := s.store.GetConversation(ctx, conversationID)
	if errors.Is(err, store.ErrNotFound) {
		return store.Conversation{}, ErrNotFound
	}
	return conv, err
}

func (s *Service) ListBridgeMessages(ctx context.Context, platform, conversationID string, opts store.MessageListOptions) ([]store.Message, error) {
	if _, err := s.GetBridgeConversation(ctx, platform, conversationID); err != nil {
		return nil, err
	}
	return s.store.ListMessages(ctx, conversationID, opts)
}

func (s *Service) SendBridgeMessage(ctx context.Context, platform, conversationID string, req BridgeMessageRequest) (SendMessageResult, error) {
	conv, err := s.GetBridgeConversation(ctx, platform, conversationID)
	if err != nil {
		return SendMessageResult{}, err
	}

	body := strings.TrimSpace(req.Body)
	if body == "" {
		return SendMessageResult{}, fmt.Errorf("%w: message body cannot be empty", ErrInvalidInput)
	}
	extUserID := strings.TrimSpace(req.ExternalUserID)
	if extUserID == "" {
		return SendMessageResult{}, fmt.Errorf("%w: external_user_id is required", ErrInvalidInput)
	}
	displayName := strings.TrimSpace(req.DisplayName)

	senderKind := "outside"
	var senderID string
	if mappedMember, ok, err := s.store.LookupExternalAccount(ctx, platform, extUserID); err != nil {
		return SendMessageResult{}, err
	} else if ok && mappedMember != "" {
		senderKind = "member"
		senderID = mappedMember
		if displayName == "" {
			if s.roster != nil {
				displayName = s.roster.DisplayName(mappedMember)
			} else {
				displayName = mappedMember
			}
		}
	}
	if displayName == "" {
		return SendMessageResult{}, fmt.Errorf("%w: display_name is required for Outside Senders", ErrInvalidInput)
	}

	existingCount, err := s.store.CountMessages(ctx, conv.ID)
	if err != nil {
		return SendMessageResult{}, err
	}

	shouldTrigger := strings.ToLower(strings.TrimSpace(req.Trigger)) != "never"
	msg, created, err := s.store.CreateOrGetSourceMessage(ctx, store.CreateMessageParams{
		ConversationID:       conv.ID,
		SenderKind:           senderKind,
		SenderID:             senderID,
		SenderDisplayName:    displayName,
		BodyMarkdown:         body,
		SentToAgent:          shouldTrigger,
		SourcePlatform:       platform,
		SourceExternalUserID: extUserID,
		SourceMessageID:      strings.TrimSpace(req.SourceMessageID),
	})
	if err != nil {
		if errors.Is(err, store.ErrConflict) {
			return SendMessageResult{}, fmt.Errorf("%w: source_message_id already exists in another conversation", ErrConflict)
		}
		return SendMessageResult{}, err
	}
	if !created {
		return SendMessageResult{
			Action:       "duplicate",
			Deduplicated: true,
			Message:      &msg,
		}, nil
	}

	if existingCount == 0 && conv.TitleSource == "auto" && (conv.Title == "" || conv.Title == "New Conversation") {
		title := snippetTitle(body, 60)
		if err := s.store.UpdateConversationTitle(ctx, conv.ID, title, "auto"); err == nil {
			conv.Title = title
			s.publishConvEvent(ctx, events.TypeConversationUpdated, conv.ID, conv.Participants, conv)
		}
	}

	s.publishConvEvent(ctx, events.TypeMessageCreated, conv.ID, conv.Participants, msg)

	if !shouldTrigger {
		return SendMessageResult{
			Action:  "stored",
			Message: &msg,
		}, nil
	}

	mode := agent.DeliverySteer
	if req.Delivery == string(agent.DeliveryFollowUp) {
		mode = agent.DeliveryFollowUp
	}
	promptText := fmt.Sprintf("[%s]: %s", displayName, body)
	if err := s.agent.SendPrompt(ctx, s.conversationSpec(conv), promptText, mode); err != nil {
		return SendMessageResult{}, err
	}
	return SendMessageResult{
		Action:  "sent",
		Message: &msg,
	}, nil
}

func (s *Service) AbortBridgeConversation(ctx context.Context, platform, conversationID string) error {
	if _, err := s.GetBridgeConversation(ctx, platform, conversationID); err != nil {
		return err
	}
	return s.agent.Stop(ctx, conversationID)
}

func (s *Service) ModelsState(ctx context.Context, memberID, conversationID string) (ModelsState, error) {
	s.streamMu.Lock()
	shared := s.sharedModel
	s.streamMu.Unlock()

	catalog := append([]config.ModelCatalogEntry(nil), s.cfg.Models.Catalog...)
	if catalog == nil {
		catalog = []config.ModelCatalogEntry{}
	}
	supportsImages := false
	for _, entry := range catalog {
		if entry.Alias == shared && entry.SupportsImages != nil {
			supportsImages = *entry.SupportsImages
		}
	}

	state := ModelsState{
		SharedModel:    shared,
		Switching:      false,
		Busy:           false,
		SupportsImages: supportsImages,
		ThinkingLevels: []string{"quick", "normal", "deep", "off"},
		Catalog:        catalog,
	}

	if conversationID != "" && memberID != "" {
		conv, err := s.GetConversation(ctx, memberID, conversationID)
		if err != nil {
			return ModelsState{}, err
		}
		if conv.ModelOverride != nil && *conv.ModelOverride != "" {
			state.ConversationModel = *conv.ModelOverride
		} else {
			state.ConversationModel = shared
		}
		state.ThinkingLevel = conv.ThinkingLevel
	}

	return state, nil
}

func (s *Service) SetSharedModel(ctx context.Context, modelAlias string) (ModelsState, error) {
	alias := strings.TrimSpace(modelAlias)
	if alias == "" {
		return ModelsState{}, fmt.Errorf("%w: model is required", ErrInvalidInput)
	}
	if len(s.cfg.Models.Catalog) > 0 {
		found := false
		for _, entry := range s.cfg.Models.Catalog {
			if entry.Alias == alias {
				found = true
				break
			}
		}
		if !found {
			return ModelsState{}, fmt.Errorf("%w: unknown model %q", ErrInvalidInput, alias)
		}
	}
	s.streamMu.Lock()
	s.sharedModel = alias
	s.streamMu.Unlock()

	s.hub.Publish(events.Event{
		Type:   events.TypeSharedModelStatus,
		Global: true,
		Data: map[string]any{
			"status": "ready",
			"model":  alias,
		},
	})
	return s.ModelsState(ctx, "", "")
}

func (s *Service) SetConversationModel(ctx context.Context, memberID, conversationID, modelAlias, thinkingLevel string) (store.Conversation, error) {
	if _, err := s.GetConversation(ctx, memberID, conversationID); err != nil {
		return store.Conversation{}, err
	}
	thinking := strings.ToLower(strings.TrimSpace(thinkingLevel))
	if thinking != "" && thinking != "quick" && thinking != "normal" && thinking != "deep" && thinking != "off" {
		return store.Conversation{}, fmt.Errorf("%w: invalid thinking level %q", ErrInvalidInput, thinkingLevel)
	}

	alias := strings.TrimSpace(modelAlias)
	var override *string
	setModel := false
	if alias != "" {
		setModel = true
		if alias != "shared" {
			// Check if alias matches a shared model in the catalog; if so, switch Shared Model and clear override.
			isShared := false
			for _, entry := range s.cfg.Models.Catalog {
				if entry.Alias == alias && entry.Kind == "shared" {
					isShared = true
					break
				}
			}
			if isShared {
				if _, err := s.SetSharedModel(ctx, alias); err != nil {
					return store.Conversation{}, err
				}
				override = nil
			} else {
				override = &alias
			}
		}
	}

	if err := s.store.UpdateConversationModel(ctx, conversationID, override, setModel, thinking); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return store.Conversation{}, ErrNotFound
		}
		return store.Conversation{}, err
	}
	updated, err := s.store.GetConversation(ctx, conversationID)
	if err != nil {
		return store.Conversation{}, err
	}
	s.publishConvEvent(ctx, events.TypeConversationUpdated, updated.ID, updated.Participants, updated)
	return updated, nil
}

func (s *Service) publishConvEvent(ctx context.Context, eventType, convID string, participants []string, data any) {
	platforms, _ := s.store.ListConversationLinkPlatforms(ctx, convID)
	s.hub.Publish(events.Event{
		Type:           eventType,
		ConversationID: convID,
		Participants:   participants,
		Platforms:      platforms,
		Data:           data,
	})
}

func (s *Service) ListConversations(ctx context.Context, memberID string, opts store.ConversationListOptions) ([]store.Conversation, error) {
	return s.store.ListConversations(ctx, memberID, opts)
}

func (s *Service) GetConversation(ctx context.Context, memberID, conversationID string) (store.Conversation, error) {
	ok, err := s.store.IsParticipant(ctx, conversationID, memberID)
	if err != nil {
		return store.Conversation{}, err
	}
	if !ok {
		return store.Conversation{}, ErrNotFound
	}
	conv, err := s.store.GetConversation(ctx, conversationID)
	if errors.Is(err, store.ErrNotFound) {
		return store.Conversation{}, ErrNotFound
	}
	return conv, err
}

func (s *Service) UpdateConversation(ctx context.Context, memberID, conversationID string, title *string, archived *bool) (store.Conversation, error) {
	conv, err := s.GetConversation(ctx, memberID, conversationID)
	if err != nil {
		return store.Conversation{}, err
	}
	if title != nil {
		trimmed := strings.TrimSpace(*title)
		if trimmed == "" {
			return store.Conversation{}, fmt.Errorf("%w: title cannot be empty", ErrInvalidInput)
		}
		if err := s.store.UpdateConversationTitle(ctx, conversationID, trimmed, "manual"); err != nil {
			return store.Conversation{}, err
		}
	}
	if archived != nil {
		if conv.Owner != "household" && conv.Owner != memberID {
			return store.Conversation{}, ErrForbidden
		}
		if err := s.store.SetConversationArchived(ctx, conversationID, *archived); err != nil {
			return store.Conversation{}, err
		}
	}
	updated, err := s.store.GetConversation(ctx, conversationID)
	if err != nil {
		return store.Conversation{}, err
	}
	s.publishConvEvent(ctx, events.TypeConversationUpdated, updated.ID, updated.Participants, updated)
	return updated, nil
}

func (s *Service) DeleteConversation(ctx context.Context, memberID, conversationID string) error {
	conv, err := s.GetConversation(ctx, memberID, conversationID)
	if err != nil {
		return err
	}
	if conv.Owner != "household" && conv.Owner != memberID {
		return ErrForbidden
	}
	platforms, _ := s.store.ListConversationLinkPlatforms(ctx, conversationID)
	if s.agent != nil {
		_ = s.agent.Stop(ctx, conversationID)
	}
	if err := s.store.DeleteConversation(ctx, conversationID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return ErrNotFound
		}
		return err
	}
	s.hub.Publish(events.Event{
		Type:           events.TypeConversationUpdated,
		ConversationID: conversationID,
		Participants:   conv.Participants,
		Platforms:      platforms,
		Data:           map[string]any{"id": conversationID, "deleted": true},
	})
	return nil
}

func (s *Service) ListMessages(ctx context.Context, memberID, conversationID string, opts store.MessageListOptions) ([]store.Message, error) {
	if _, err := s.GetConversation(ctx, memberID, conversationID); err != nil {
		return nil, err
	}
	return s.store.ListMessages(ctx, conversationID, opts)
}

func (s *Service) SendMessage(ctx context.Context, memberID, conversationID string, req SendMessageRequest) (SendMessageResult, error) {
	conv, err := s.GetConversation(ctx, memberID, conversationID)
	if err != nil {
		return SendMessageResult{}, err
	}

	body := strings.TrimSpace(req.Body)
	if body == "" {
		return SendMessageResult{}, fmt.Errorf("%w: message body cannot be empty", ErrInvalidInput)
	}

	if strings.HasPrefix(body, "/") {
		return s.handleSlashCommand(ctx, memberID, conv, body, req)
	}

	return s.persistAndDispatch(ctx, memberID, conv, body, req.Delivery)
}

func (s *Service) handleSlashCommand(ctx context.Context, memberID string, conv store.Conversation, body string, req SendMessageRequest) (SendMessageResult, error) {
	fields := strings.Fields(body)
	cmd := strings.ToLower(fields[0])

	switch cmd {
	case "/new":
		newConv, err := s.CreateConversation(ctx, memberID, "", req.Origin)
		if err != nil {
			return SendMessageResult{}, err
		}
		return SendMessageResult{
			Action:       "new_conversation",
			Conversation: &newConv,
		}, nil

	case "/compact":
		if err := s.Compact(ctx, memberID, conv.ID); err != nil {
			return SendMessageResult{}, err
		}
		return SendMessageResult{
			Action: "compacted",
		}, nil

	default:
		if s.isAllowedAgentSlashCommand(cmd) {
			return s.persistAndDispatch(ctx, memberID, conv, body, req.Delivery)
		}
		return SendMessageResult{}, fmt.Errorf("%w: %s", ErrUnknownCommand, fields[0])
	}
}

func (s *Service) isAllowedAgentSlashCommand(cmd string) bool {
	if strings.HasPrefix(cmd, "/skill:") && len(cmd) > len("/skill:") {
		return true
	}
	bare := strings.TrimPrefix(cmd, "/")
	for _, allowed := range s.cfg.Pi.ExtraAllowedCommands {
		norm := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(allowed), "/"))
		if norm != "" && norm == bare {
			return true
		}
	}
	return false
}

func (s *Service) persistAndDispatch(ctx context.Context, memberID string, conv store.Conversation, body, delivery string) (SendMessageResult, error) {
	existingCount, err := s.store.CountMessages(ctx, conv.ID)
	if err != nil {
		return SendMessageResult{}, err
	}

	msg, err := s.store.CreateMessage(ctx, store.CreateMessageParams{
		ConversationID:    conv.ID,
		SenderKind:        "member",
		SenderID:          memberID,
		SenderDisplayName: memberID,
		BodyMarkdown:      body,
		SentToAgent:       true,
	})
	if err != nil {
		return SendMessageResult{}, err
	}

	// Set an immediate ~60-character title snippet on the first message.
	if existingCount == 0 && conv.TitleSource == "auto" && (conv.Title == "" || conv.Title == "New Conversation") {
		title := snippetTitle(body, 60)
		if err := s.store.UpdateConversationTitle(ctx, conv.ID, title, "auto"); err == nil {
			conv.Title = title
			s.publishConvEvent(ctx, events.TypeConversationUpdated, conv.ID, conv.Participants, conv)
		}
	}

	s.publishConvEvent(ctx, events.TypeMessageCreated, conv.ID, conv.Participants, msg)

	mode := agent.DeliverySteer
	if delivery == string(agent.DeliveryFollowUp) {
		mode = agent.DeliveryFollowUp
	}

	spec := s.conversationSpec(conv)
	if err := s.agent.SendPrompt(ctx, spec, body, mode); err != nil {
		return SendMessageResult{}, err
	}

	return SendMessageResult{
		Action:  "sent",
		Message: &msg,
	}, nil
}

func (s *Service) Abort(ctx context.Context, memberID, conversationID string) error {
	if _, err := s.GetConversation(ctx, memberID, conversationID); err != nil {
		return err
	}
	return s.agent.Stop(ctx, conversationID)
}

func (s *Service) Compact(ctx context.Context, memberID, conversationID string) error {
	conv, err := s.GetConversation(ctx, memberID, conversationID)
	if err != nil {
		return err
	}
	return s.agent.Compact(ctx, s.conversationSpec(conv))
}

func (s *Service) SlashMenuCommands(ctx context.Context, memberID, conversationID string) []agent.SlashCommand {
	cmds := []agent.SlashCommand{
		{Name: "/new", Description: "Start a new Conversation", Source: "attache"},
		{Name: "/compact", Description: "Compact Conversation context", Source: "attache"},
	}
	for _, extra := range s.cfg.Pi.ExtraAllowedCommands {
		trimmed := strings.TrimSpace(extra)
		if trimmed == "" {
			continue
		}
		if !strings.HasPrefix(trimmed, "/") {
			trimmed = "/" + trimmed
		}
		cmds = append(cmds, agent.SlashCommand{Name: trimmed, Source: "config"})
	}
	if conversationID != "" && s.agent != nil && s.agent.IsRunning(conversationID) {
		if conv, err := s.GetConversation(ctx, memberID, conversationID); err == nil {
			if agentCmds, err := s.agent.ListSlashCommands(ctx, s.conversationSpec(conv)); err == nil {
				for _, ac := range agentCmds {
					name := ac.Name
					if !strings.HasPrefix(name, "/") {
						name = "/" + name
					}
					if strings.HasPrefix(strings.ToLower(name), "/skill:") && !slices.ContainsFunc(cmds, func(c agent.SlashCommand) bool {
						return c.Name == name
					}) {
						cmds = append(cmds, agent.SlashCommand{
							Name:        name,
							Description: ac.Description,
							Source:      ac.Source,
						})
					}
				}
			}
		}
	}
	return cmds
}

func (s *Service) HandleAgentEvent(evt agent.Event) {
	ctx := context.Background()
	conv, err := s.store.GetConversation(ctx, evt.ConversationID)
	if err != nil {
		return
	}

	switch evt.Kind {
	case agent.EventConversationFile:
		if evt.ConversationFilePath != "" {
			_ = s.store.SetConversationAgentFilePath(ctx, conv.ID, evt.ConversationFilePath)
		}

	case agent.EventAnswerDelta:
		s.publishConvEvent(ctx, events.TypeAnswerDelta, conv.ID, conv.Participants, map[string]any{"delta": evt.Delta})

	case agent.EventAnswerStatus:
		s.streamMu.Lock()
		s.streamStatus[conv.ID] = evt.StatusText
		s.streamMu.Unlock()
		s.publishConvEvent(ctx, events.TypeAnswerStatus, conv.ID, conv.Participants, map[string]any{"status": evt.StatusText})

	case agent.EventQueueChanged:
		s.publishConvEvent(ctx, events.TypeQueueChanged, conv.ID, conv.Participants, map[string]any{
			"steering":  evt.SteeringCount,
			"follow_up": evt.FollowUpCount,
		})

	case agent.EventTurnCompleted:
		s.clearStreamStatus(conv.ID)
		var toolSummaryJSON string
		if evt.ToolSummary != nil && evt.ToolSummary.Count > 0 {
			if b, err := json.Marshal(evt.ToolSummary); err == nil {
				toolSummaryJSON = string(b)
			}
		}
		msg, err := s.store.CreateMessage(ctx, store.CreateMessageParams{
			ConversationID:    conv.ID,
			SenderKind:        "agent",
			SenderDisplayName: "Atty",
			BodyMarkdown:      evt.FinalText,
			ToolSummaryJSON:   toolSummaryJSON,
			SentToAgent:       true,
		})
		if err != nil {
			return
		}
		s.publishConvEvent(ctx, events.TypeMessageCompleted, conv.ID, conv.Participants, msg)

	case agent.EventTurnAborted:
		s.clearStreamStatus(conv.ID)
		var persisted *store.Message
		if strings.TrimSpace(evt.FinalText) != "" {
			if msg, err := s.store.CreateMessage(ctx, store.CreateMessageParams{
				ConversationID:    conv.ID,
				SenderKind:        "agent",
				SenderDisplayName: "Atty",
				BodyMarkdown:      evt.FinalText,
				SentToAgent:       true,
			}); err == nil {
				persisted = &msg
			}
		}
		s.publishConvEvent(ctx, events.TypeTurnAborted, conv.ID, conv.Participants, map[string]any{
			"conversation_id": conv.ID,
			"message":         persisted,
		})

	case agent.EventTurnError:
		s.clearStreamStatus(conv.ID)
		notice := evt.ErrorMessage
		if strings.TrimSpace(notice) == "" {
			notice = "Atty stopped unexpectedly."
		}
		msg, err := s.store.CreateMessage(ctx, store.CreateMessageParams{
			ConversationID:    conv.ID,
			SenderKind:        "system",
			SenderDisplayName: "System",
			BodyMarkdown:      notice,
			SentToAgent:       true,
		})
		payload := map[string]any{"message": notice}
		if err == nil {
			payload["system_message"] = msg
		}
		s.publishConvEvent(ctx, events.TypeTurnError, conv.ID, conv.Participants, payload)

	case agent.EventCompacted:
		msg, err := s.store.CreateMessage(ctx, store.CreateMessageParams{
			ConversationID:    conv.ID,
			SenderKind:        "system",
			SenderDisplayName: "System",
			BodyMarkdown:      "Conversation context compacted.",
			SentToAgent:       true,
		})
		if err == nil {
			s.publishConvEvent(ctx, events.TypeMessageCreated, conv.ID, conv.Participants, msg)
		}
	}
}

func (s *Service) clearStreamStatus(convID string) {
	s.streamMu.Lock()
	delete(s.streamStatus, convID)
	s.streamMu.Unlock()
}

func (s *Service) conversationSpec(conv store.Conversation) agent.ConversationSpec {
	var filePath string
	if conv.AgentFilePath != nil {
		filePath = *conv.AgentFilePath
	}
	var satID string
	if conv.VoiceSatelliteID != nil {
		satID = *conv.VoiceSatelliteID
	}
	return agent.ConversationSpec{
		ConversationID:       conv.ID,
		Owner:                conv.Owner,
		BrowserProfile:       conv.Owner,
		Origin:               conv.Origin,
		VoiceSatelliteID:     satID,
		AgentDir:             s.cfg.AgentDirForOwner(conv.Owner),
		ConversationFilePath: filePath,
	}
}

func snippetTitle(text string, maxRunes int) string {
	collapsed := strings.Join(strings.Fields(text), " ")
	if utf8.RuneCountInString(collapsed) <= maxRunes {
		return collapsed
	}
	runes := []rune(collapsed)
	return strings.TrimSpace(string(runes[:maxRunes-1])) + "…"
}
