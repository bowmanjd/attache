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
	ErrInvalidInput   = errors.New("invalid input")
	ErrUnknownCommand = errors.New("unknown command")
)

type SendMessageRequest struct {
	Body     string
	Origin   string
	Delivery string // "", "steer", "follow_up"
}

type SendMessageResult struct {
	Action       string              `json:"action"` // "sent", "new_conversation", "compacted"
	Message      *store.Message      `json:"message,omitempty"`
	Conversation *store.Conversation `json:"conversation,omitempty"`
}

type Service struct {
	cfg   *config.Config
	store *store.Store
	agent *agent.Manager
	hub   *events.Hub

	streamMu     sync.Mutex
	streamStatus map[string]string
}

func NewService(cfg *config.Config, st *store.Store, mgr *agent.Manager, hub *events.Hub) *Service {
	return &Service{
		cfg:          cfg,
		store:        st,
		agent:        mgr,
		hub:          hub,
		streamStatus: make(map[string]string),
	}
}

func (s *Service) SetAgentManager(mgr *agent.Manager) {
	s.agent = mgr
}

func (s *Service) IsStreaming(conversationID string) bool {
	if s.agent == nil {
		return false
	}
	return s.agent.IsStreaming(conversationID)
}

func (s *Service) CreateConversation(ctx context.Context, memberID string, title string, origin string) (store.Conversation, error) {
	if origin == "" {
		origin = "web"
	}
	conv, err := s.store.CreateConversation(ctx, store.CreateConversationParams{
		Owner:        memberID,
		Title:        title,
		Origin:       origin,
		Participants: []string{memberID},
		AddedBy:      memberID,
	})
	if err != nil {
		return store.Conversation{}, err
	}
	s.hub.Publish(events.Event{
		Type:           events.TypeConversationUpdated,
		ConversationID: conv.ID,
		Participants:   conv.Participants,
		Data:           conv,
	})
	return conv, nil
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
	s.hub.Publish(events.Event{
		Type:           events.TypeConversationUpdated,
		ConversationID: updated.ID,
		Participants:   updated.Participants,
		Data:           updated,
	})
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
			s.hub.Publish(events.Event{
				Type:           events.TypeConversationUpdated,
				ConversationID: conv.ID,
				Participants:   conv.Participants,
				Data:           conv,
			})
		}
	}

	s.hub.Publish(events.Event{
		Type:           events.TypeMessageCreated,
		ConversationID: conv.ID,
		Participants:   conv.Participants,
		Data:           msg,
	})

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
		s.hub.Publish(events.Event{
			Type:           events.TypeAnswerDelta,
			ConversationID: conv.ID,
			Participants:   conv.Participants,
			Data:           map[string]any{"delta": evt.Delta},
		})

	case agent.EventAnswerStatus:
		s.streamMu.Lock()
		s.streamStatus[conv.ID] = evt.StatusText
		s.streamMu.Unlock()
		s.hub.Publish(events.Event{
			Type:           events.TypeAnswerStatus,
			ConversationID: conv.ID,
			Participants:   conv.Participants,
			Data:           map[string]any{"status": evt.StatusText},
		})

	case agent.EventQueueChanged:
		s.hub.Publish(events.Event{
			Type:           events.TypeQueueChanged,
			ConversationID: conv.ID,
			Participants:   conv.Participants,
			Data: map[string]any{
				"steering":  evt.SteeringCount,
				"follow_up": evt.FollowUpCount,
			},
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
		s.hub.Publish(events.Event{
			Type:           events.TypeMessageCompleted,
			ConversationID: conv.ID,
			Participants:   conv.Participants,
			Data:           msg,
		})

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
		s.hub.Publish(events.Event{
			Type:           events.TypeTurnAborted,
			ConversationID: conv.ID,
			Participants:   conv.Participants,
			Data: map[string]any{
				"conversation_id": conv.ID,
				"message":         persisted,
			},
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
		s.hub.Publish(events.Event{
			Type:           events.TypeTurnError,
			ConversationID: conv.ID,
			Participants:   conv.Participants,
			Data:           payload,
		})

	case agent.EventCompacted:
		msg, err := s.store.CreateMessage(ctx, store.CreateMessageParams{
			ConversationID:    conv.ID,
			SenderKind:        "system",
			SenderDisplayName: "System",
			BodyMarkdown:      "Conversation context compacted.",
			SentToAgent:       true,
		})
		if err == nil {
			s.hub.Publish(events.Event{
				Type:           events.TypeMessageCreated,
				ConversationID: conv.ID,
				Participants:   conv.Participants,
				Data:           msg,
			})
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
