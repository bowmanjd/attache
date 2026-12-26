package chat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/bowmanjd/attache/internal/agent"
	"github.com/bowmanjd/attache/internal/config"
	"github.com/bowmanjd/attache/internal/events"
	"github.com/bowmanjd/attache/internal/store"
	"github.com/bowmanjd/attache/internal/transcript"
)

var (
	ErrForbidden      = errors.New("forbidden")
	ErrNotFound       = errors.New("not found")
	ErrInvalidInput   = errors.New("invalid input")
	ErrUnknownCommand = errors.New("unknown command")
)

type SendMessageRequest struct {
	Body          string
	AttachmentIDs []string
	Origin        string
	Delivery      string // "", "steer", "follow_up"
}

type SendMessageResult struct {
	Action       string              `json:"action"` // "sent", "new_conversation", "compacted"
	Message      *store.Message      `json:"message,omitempty"`
	Conversation *store.Conversation `json:"conversation,omitempty"`
}

type Service struct {
	cfg        *config.Config
	store      *store.Store
	agent      *agent.Manager
	hub        *events.Hub
	transcript *transcript.Writer
	httpClient *http.Client

	bgCtx       context.Context
	bgCancel    context.CancelFunc
	bgWG        sync.WaitGroup
	cleanupOnce sync.Once

	streamMu     sync.Mutex
	streamStatus map[string]string
}

func NewService(cfg *config.Config, st *store.Store, mgr *agent.Manager, hub *events.Hub) *Service {
	bgCtx, bgCancel := context.WithCancel(context.Background())
	return &Service{
		cfg:          cfg,
		store:        st,
		agent:        mgr,
		hub:          hub,
		transcript:   transcript.New(cfg.Transcripts),
		httpClient:   &http.Client{Timeout: 15 * time.Second},
		bgCtx:        bgCtx,
		bgCancel:     bgCancel,
		streamStatus: make(map[string]string),
	}
}

// Close cancels and waits for background tasks such as auto-titling before store shutdown.
func (s *Service) Close() {
	if s == nil {
		return
	}
	s.bgCancel()
	s.bgWG.Wait()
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
	s.syncTranscript(ctx, updated)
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

	attachmentPaths, _ := s.store.ListConversationAttachmentPaths(ctx, conversationID)

	var agentFilePath string
	if conv.AgentFilePath != nil {
		agentFilePath = *conv.AgentFilePath
	}
	if s.agent != nil {
		if closedPath, err := s.agent.CloseConversation(ctx, conversationID); err == nil && closedPath != "" {
			agentFilePath = closedPath
		}
	}

	if err := s.store.DeleteConversation(ctx, conversationID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return ErrNotFound
		}
		return err
	}

	if agentFilePath != "" {
		_ = os.Remove(agentFilePath)
	}
	for _, p := range attachmentPaths {
		_ = os.Remove(p)
	}
	if s.transcript != nil {
		_ = s.transcript.Delete(conv)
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
	page, err := s.ListMessagesPage(ctx, memberID, conversationID, opts)
	if err != nil {
		return nil, err
	}
	return page.Messages, nil
}

func (s *Service) ListMessagesPage(ctx context.Context, memberID, conversationID string, opts store.MessageListOptions) (store.MessagePage, error) {
	if _, err := s.GetConversation(ctx, memberID, conversationID); err != nil {
		return store.MessagePage{}, err
	}
	return s.store.ListMessagesPage(ctx, conversationID, opts)
}

func (s *Service) MessageSteps(ctx context.Context, memberID, conversationID string, messageID int64) ([]agent.Step, error) {
	conv, err := s.GetConversation(ctx, memberID, conversationID)
	if err != nil {
		return nil, err
	}
	msg, err := s.store.GetMessage(ctx, messageID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if msg.ConversationID != conversationID {
		return nil, ErrNotFound
	}
	if msg.SenderKind != "agent" {
		return []agent.Step{}, nil
	}
	if conv.AgentFilePath == nil || *conv.AgentFilePath == "" {
		return []agent.Step{}, nil
	}

	var traceToken string
	if msg.ToolSummaryJSON != nil && *msg.ToolSummaryJSON != "" {
		var summary agent.ToolSummary
		if err := json.Unmarshal([]byte(*msg.ToolSummaryJSON), &summary); err == nil {
			traceToken = summary.TraceToken
		}
	}
	turnIdx, err := s.store.AssistantTurnIndex(ctx, conversationID, messageID)
	if err != nil {
		return nil, err
	}
	steps, err := agent.ReadTurnSteps(*conv.AgentFilePath, traceToken, turnIdx)
	if err != nil {
		return nil, err
	}
	if steps == nil {
		steps = []agent.Step{}
	}
	return steps, nil
}

func (s *Service) SendMessage(ctx context.Context, memberID, conversationID string, req SendMessageRequest) (SendMessageResult, error) {
	conv, err := s.GetConversation(ctx, memberID, conversationID)
	if err != nil {
		return SendMessageResult{}, err
	}

	body := strings.TrimSpace(req.Body)
	if body == "" && len(req.AttachmentIDs) == 0 {
		return SendMessageResult{}, fmt.Errorf("%w: message body or attachments required", ErrInvalidInput)
	}

	if strings.HasPrefix(body, "/") {
		return s.handleSlashCommand(ctx, memberID, conv, body, req)
	}

	return s.persistAndDispatch(ctx, memberID, conv, body, req.AttachmentIDs, req.Delivery)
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

	case "/model":
		notice := s.describeActiveModel(conv)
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
		s.hub.Publish(events.Event{
			Type:           events.TypeMessageCreated,
			ConversationID: conv.ID,
			Participants:   conv.Participants,
			Data:           msg,
		})
		return SendMessageResult{
			Action:  "model",
			Message: &msg,
		}, nil

	default:
		if s.isAllowedAgentSlashCommand(cmd) {
			return s.persistAndDispatch(ctx, memberID, conv, body, req.AttachmentIDs, req.Delivery)
		}
		return SendMessageResult{}, fmt.Errorf("%w: %s", ErrUnknownCommand, fields[0])
	}
}

func (s *Service) describeActiveModel(conv store.Conversation) string {
	if conv.ModelOverride != nil && strings.TrimSpace(*conv.ModelOverride) != "" {
		return fmt.Sprintf("Active model for this Conversation: %s", strings.TrimSpace(*conv.ModelOverride))
	}
	if s.cfg != nil {
		if m := strings.TrimSpace(s.cfg.Models.DefaultShared); m != "" {
			return fmt.Sprintf("Active Shared Model: %s", m)
		}
		if m := strings.TrimSpace(s.cfg.Pi.Model); m != "" {
			return fmt.Sprintf("Active model: %s", m)
		}
	}
	return "Active model: default configured model."
}

func (s *Service) isAllowedAgentSlashCommand(cmd string) bool {
	if strings.HasPrefix(cmd, "/skill:") && len(cmd) > len("/skill:") {
		return true
	}
	bare := strings.TrimPrefix(cmd, "/")
	for _, allowed := range s.cfg.Pi.AllExtraSlashCommands() {
		norm := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(allowed), "/"))
		if norm != "" && norm == bare {
			return true
		}
	}
	return false
}

func (s *Service) persistAndDispatch(ctx context.Context, memberID string, conv store.Conversation, body string, attachmentIDs []string, delivery string) (SendMessageResult, error) {
	existingCount, err := s.store.CountMessages(ctx, conv.ID)
	if err != nil {
		return SendMessageResult{}, err
	}

	wasArchived := conv.ArchivedAt != nil
	msg, err := s.store.CreateMessage(ctx, store.CreateMessageParams{
		ConversationID:    conv.ID,
		SenderKind:        "member",
		SenderID:          memberID,
		SenderDisplayName: memberID,
		BodyMarkdown:      body,
		SentToAgent:       true,
		AttachmentIDs:     attachmentIDs,
		ExpectedUploader:  memberID,
	})
	if err != nil {
		switch {
		case errors.Is(err, store.ErrAttachmentForbidden):
			return SendMessageResult{}, fmt.Errorf("%w: %s", ErrForbidden, err.Error())
		case errors.Is(err, store.ErrAttachmentNotFound), errors.Is(err, store.ErrAttachmentAlreadyLinked):
			return SendMessageResult{}, fmt.Errorf("%w: %s", ErrInvalidInput, err.Error())
		default:
			return SendMessageResult{}, err
		}
	}

	convUpdated := wasArchived
	// Set an immediate ~60-character title snippet on the first message.
	if existingCount == 0 && conv.TitleSource == "auto" && (conv.Title == "" || conv.Title == "New Conversation") {
		titleSrc := body
		if titleSrc == "" && len(msg.Attachments) > 0 {
			if len(msg.Attachments) == 1 {
				titleSrc = "Image attachment"
			} else {
				titleSrc = fmt.Sprintf("%d image attachments", len(msg.Attachments))
			}
		}
		title := snippetTitle(titleSrc, 60)
		if err := s.store.UpdateConversationTitle(ctx, conv.ID, title, "auto"); err == nil {
			convUpdated = true
		}
	}

	if updatedConv, err := s.store.GetConversation(ctx, conv.ID); err == nil {
		conv = updatedConv
		s.syncTranscript(ctx, conv)
		if convUpdated {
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

	var agentImages []agent.ImageAttachment
	for _, att := range msg.Attachments {
		raw, err := os.ReadFile(att.StoragePath)
		if err != nil {
			return SendMessageResult{}, fmt.Errorf("read attachment %s: %w", att.ID, err)
		}
		agentImages = append(agentImages, agent.ImageAttachment{
			MimeType: att.MimeType,
			Data:     raw,
		})
	}

	spec := s.conversationSpec(conv)
	if err := s.agent.SendPrompt(ctx, spec, body, mode, agentImages...); err != nil {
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
		{Name: "/model", Description: "View or switch the active model", Source: "attache"},
		{Name: "/compact", Description: "Compact Conversation context", Source: "attache"},
	}
	addUnique := func(cmd agent.SlashCommand) {
		name := strings.TrimSpace(cmd.Name)
		if name == "" {
			return
		}
		if !strings.HasPrefix(name, "/") {
			name = "/" + name
		}
		cmd.Name = name
		if !slices.ContainsFunc(cmds, func(c agent.SlashCommand) bool {
			return strings.EqualFold(c.Name, cmd.Name)
		}) {
			cmds = append(cmds, cmd)
		}
	}

	for _, extra := range s.cfg.Pi.AllExtraSlashCommands() {
		addUnique(agent.SlashCommand{Name: extra, Source: "config"})
	}

	// Discover installed skills from shared skills_dir and owner's agent skills directory
	// so /skill:name entries appear even before a pi subprocess is spawned.
	skillDirs := make([]string, 0, 2)
	if strings.TrimSpace(s.cfg.Pi.SkillsDir) != "" {
		skillDirs = append(skillDirs, s.cfg.Pi.SkillsDir)
	}
	var conv *store.Conversation
	if conversationID != "" {
		if c, err := s.GetConversation(ctx, memberID, conversationID); err == nil {
			conv = &c
			if agentDir := s.cfg.AgentDirForOwner(c.Owner); agentDir != "" {
				skillDirs = append(skillDirs, filepath.Join(agentDir, "skills"))
			}
		}
	} else if memberID != "" {
		if agentDir := s.cfg.AgentDirForOwner(memberID); agentDir != "" {
			skillDirs = append(skillDirs, filepath.Join(agentDir, "skills"))
		}
	}
	for _, dir := range skillDirs {
		for _, sc := range discoverDiskSkills(dir) {
			addUnique(sc)
		}
	}

	if conv != nil && s.agent != nil && s.agent.IsRunning(conversationID) {
		if agentCmds, err := s.agent.ListSlashCommands(ctx, s.conversationSpec(*conv)); err == nil {
			for _, ac := range agentCmds {
				name := strings.TrimSpace(ac.Name)
				if !strings.HasPrefix(name, "/") {
					name = "/" + name
				}
				if strings.HasPrefix(strings.ToLower(name), "/skill:") {
					addUnique(agent.SlashCommand{
						Name:        name,
						Description: ac.Description,
						Source:      ac.Source,
					})
				}
			}
		}
	}
	return cmds
}

func discoverDiskSkills(dir string) []agent.SlashCommand {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []agent.SlashCommand
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") {
			continue
		}
		if e.IsDir() {
			skillFile := filepath.Join(dir, e.Name(), "SKILL.md")
			raw, err := os.ReadFile(skillFile)
			if err != nil {
				continue
			}
			name, desc := parseSkillFrontmatter(string(raw), e.Name())
			out = append(out, agent.SlashCommand{
				Name:        "/skill:" + name,
				Description: desc,
				Source:      "skill",
			})
			continue
		}
		if strings.HasSuffix(strings.ToLower(e.Name()), ".md") {
			raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
			if err != nil {
				continue
			}
			stem := strings.TrimSuffix(e.Name(), filepath.Ext(e.Name()))
			name, desc := parseSkillFrontmatter(string(raw), stem)
			out = append(out, agent.SlashCommand{
				Name:        "/skill:" + name,
				Description: desc,
				Source:      "skill",
			})
		}
	}
	return out
}

func parseSkillFrontmatter(content, fallbackName string) (name, desc string) {
	name = fallbackName
	normalized := strings.ReplaceAll(content, "\r\n", "\n")
	if !strings.HasPrefix(normalized, "---\n") {
		return name, ""
	}
	rest := strings.TrimPrefix(normalized, "---\n")
	endIdx := strings.Index(rest, "\n---")
	if endIdx < 0 {
		return name, ""
	}
	for _, line := range strings.Split(rest[:endIdx], "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		val := strings.Trim(strings.TrimSpace(v), `"'`)
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "name":
			if val != "" {
				name = val
			}
		case "description":
			desc = val
		}
	}
	return name, desc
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
		if evt.ConversationFilePath != "" {
			_ = s.store.SetConversationAgentFilePath(ctx, conv.ID, evt.ConversationFilePath)
		}
		var toolSummaryJSON string
		if evt.ToolSummary != nil && (evt.ToolSummary.Count > 0 || evt.ToolSummary.HasThinking) {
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
		if updatedConv, err := s.store.GetConversation(ctx, conv.ID); err == nil {
			conv = updatedConv
			s.syncTranscript(ctx, conv)
		}
		s.hub.Publish(events.Event{
			Type:           events.TypeMessageCompleted,
			ConversationID: conv.ID,
			Participants:   conv.Participants,
			Data:           msg,
		})
		s.maybeStartAutoTitle(ctx, conv, evt.FinalText)

	case agent.EventTurnAborted:
		s.clearStreamStatus(conv.ID)
		if evt.ConversationFilePath != "" {
			_ = s.store.SetConversationAgentFilePath(ctx, conv.ID, evt.ConversationFilePath)
		}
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
				if updatedConv, err := s.store.GetConversation(ctx, conv.ID); err == nil {
					s.syncTranscript(ctx, updatedConv)
				}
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
			if updatedConv, err := s.store.GetConversation(ctx, conv.ID); err == nil {
				s.syncTranscript(ctx, updatedConv)
			}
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

func (s *Service) syncTranscript(ctx context.Context, conv store.Conversation) {
	if s.transcript == nil || !s.transcript.Enabled(conv) {
		return
	}
	msgs, err := s.store.ListAllMessages(ctx, conv.ID)
	if err != nil {
		return
	}
	if len(msgs) == 0 {
		// Avoid creating empty transcript files before the first message unless one already exists.
		if _, err := os.Stat(s.transcript.Path(conv)); err != nil {
			return
		}
	}
	_ = s.transcript.Write(conv, msgs)
}

func (s *Service) maybeStartAutoTitle(ctx context.Context, conv store.Conversation, assistantReply string) {
	endpoint := s.cfg.TitleEndpointURL()
	if endpoint == "" || conv.TitleSource != "auto" {
		return
	}
	assistantCount, err := s.store.CountAssistantMessages(ctx, conv.ID)
	if err != nil || assistantCount != 1 {
		return
	}
	msgs, err := s.store.ListMessages(ctx, conv.ID, store.MessageListOptions{Limit: 10})
	if err != nil {
		return
	}
	var firstUser string
	for _, m := range msgs {
		if m.SenderKind == "member" || m.SenderKind == "outside" {
			firstUser = m.BodyMarkdown
			break
		}
	}
	if firstUser == "" {
		return
	}

	modelName := strings.TrimSpace(s.cfg.Models.TitleModel)
	convID := conv.ID

	s.bgWG.Add(1)
	go func() {
		defer s.bgWG.Done()
		generated, err := s.requestAutoTitle(s.bgCtx, endpoint, modelName, firstUser, assistantReply)
		if err != nil || generated == "" {
			return
		}
		updated, err := s.store.UpdateConversationAutoTitle(s.bgCtx, convID, generated)
		if err != nil || !updated {
			return
		}
		updatedConv, err := s.store.GetConversation(s.bgCtx, convID)
		if err != nil {
			return
		}
		s.syncTranscript(s.bgCtx, updatedConv)
		s.hub.Publish(events.Event{
			Type:           events.TypeConversationUpdated,
			ConversationID: updatedConv.ID,
			Participants:   updatedConv.Participants,
			Data:           updatedConv,
		})
	}()
}

func (s *Service) requestAutoTitle(ctx context.Context, endpoint, model, userMsg, assistantMsg string) (string, error) {
	reqPayload := map[string]any{
		"model":       model,
		"temperature": 0.2,
		"max_tokens":  32,
		"messages": []map[string]string{
			{
				"role":    "system",
				"content": "Write a concise 3 to 6 word title summarizing this conversation. Return only the plain title text with no quotes, markdown, or trailing punctuation.",
			},
			{
				"role":    "user",
				"content": fmt.Sprintf("User: %s\nAssistant: %s", snippetTitle(userMsg, 400), snippetTitle(assistantMsg, 400)),
			},
		},
	}
	bodyBytes, err := json.Marshal(reqPayload)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if strings.TrimSpace(s.cfg.Pi.APIKey) != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(s.cfg.Pi.APIKey))
	}

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return "", fmt.Errorf("title model HTTP %d", resp.StatusCode)
	}

	var parsed struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&parsed); err != nil {
		return "", err
	}
	if len(parsed.Choices) == 0 {
		return "", nil
	}
	return cleanGeneratedTitle(parsed.Choices[0].Message.Content), nil
}

func cleanGeneratedTitle(raw string) string {
	line := strings.TrimSpace(raw)
	if idx := strings.IndexAny(line, "\r\n"); idx >= 0 {
		line = strings.TrimSpace(line[:idx])
	}
	line = strings.Trim(line, `"'`+"`*")
	line = strings.TrimRight(line, ".:;!?")
	line = strings.Join(strings.Fields(line), " ")
	if line == "" {
		return ""
	}
	return snippetTitle(line, 80)
}

func snippetTitle(text string, maxRunes int) string {
	collapsed := strings.Join(strings.Fields(text), " ")
	if utf8.RuneCountInString(collapsed) <= maxRunes {
		return collapsed
	}
	runes := []rune(collapsed)
	return strings.TrimSpace(string(runes[:maxRunes-1])) + "…"
}
