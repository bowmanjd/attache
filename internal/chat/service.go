package chat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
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
	"github.com/bowmanjd/attache/internal/models"
	"github.com/bowmanjd/attache/internal/progress"
	"github.com/bowmanjd/attache/internal/prompts"
	"github.com/bowmanjd/attache/internal/push"
	"github.com/bowmanjd/attache/internal/store"
	"github.com/bowmanjd/attache/internal/transcript"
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

type ConversationPatch struct {
	Title          *string
	Archived       *bool
	GroupReplyMode *string
	Owner          *string
}

type SendMessageRequest struct {
	Body          string
	AttachmentIDs []string
	Origin        string
	Delivery      string // "", "steer", "follow_up"
	Trigger       string // "", "auto", "always", "never"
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

type Service struct {
	cfg        *config.Config
	store      *store.Store
	agent      *agent.Manager
	hub        *events.Hub
	models     *models.Manager
	prompts    *prompts.Library
	push       *push.Service
	roster     *config.MemberRoster
	transcript *transcript.Writer
	httpClient *http.Client

	bgCtx       context.Context
	bgCancel    context.CancelFunc
	bgWG        sync.WaitGroup
	bgMu        sync.Mutex
	bgClosed    bool
	cleanupOnce sync.Once
	group       *groupCoordinator

	turnObserver func(TurnEnd)

	streamMu      sync.Mutex
	streamStatus  map[string]string
	activity      map[string]*streamActivity
	turnStart     map[string]string // Conversation ID to the event ID just before its running turn
	ownerExtCache map[string][]agent.AvailableModel
}

func NewService(cfg *config.Config, st *store.Store, mgr *agent.Manager, hub *events.Hub) *Service {
	bgCtx, bgCancel := context.WithCancel(context.Background())
	svc := &Service{
		cfg:           cfg,
		store:         st,
		agent:         mgr,
		hub:           hub,
		prompts:       prompts.New(cfg.PromptsDir),
		transcript:    transcript.New(cfg.Transcripts),
		httpClient:    &http.Client{Timeout: 15 * time.Second},
		bgCtx:         bgCtx,
		bgCancel:      bgCancel,
		group:         newGroupCoordinator(),
		streamStatus:  make(map[string]string),
		activity:      make(map[string]*streamActivity),
		turnStart:     make(map[string]string),
		ownerExtCache: make(map[string][]agent.AvailableModel),
	}
	svc.models = models.NewManager(cfg.Models, models.Options{
		Hub:                          hub,
		AgentBaseURL:                 cfg.Pi.BaseURL,
		AgentAPIKey:                  cfg.Pi.APIKey,
		AgentModel:                   cfg.Pi.Model,
		AgentProvider:                cfg.Pi.Provider,
		VoiceBusyCooldown:            cfg.Voice.BusyCooldown.Duration,
		ActiveConversations:          svc.hasActiveConversations,
		ActiveConversationsExcluding: svc.hasActiveConversationsExcluding,
	})
	if hub != nil && st != nil {
		hub.SetParticipantsLookup(func(conversationID string) []string {
			parts, err := st.ListParticipants(bgCtx, conversationID)
			if err != nil {
				return nil
			}
			return parts
		})
	}
	return svc
}

// Close cancels and waits for background tasks such as auto-titling before store shutdown.
func (s *Service) Close() {
	if s == nil {
		return
	}
	if s.models != nil {
		s.models.Close()
	}
	if s.group != nil {
		s.group.close()
	}
	s.bgMu.Lock()
	s.bgClosed = true
	s.bgMu.Unlock()
	s.bgCancel()
	s.bgWG.Wait()
}

// goRun runs fn in the background, or drops it once Close has begun.
func (s *Service) goRun(fn func()) {
	s.bgMu.Lock()
	defer s.bgMu.Unlock()
	if s.bgClosed {
		return
	}
	s.bgWG.Add(1)
	go func() {
		defer s.bgWG.Done()
		fn()
	}()
}

func (s *Service) SetAgentManager(mgr *agent.Manager) {
	s.agent = mgr
}

func (s *Service) SetRoster(roster *config.MemberRoster) {
	s.roster = roster
}

func (s *Service) SetPushService(p *push.Service) {
	s.push = p
}

func (s *Service) PushService() *push.Service {
	return s.push
}

func (s *Service) dispatchPush(fn func(ctx context.Context)) {
	if s == nil || s.push == nil {
		return
	}
	s.goRun(func() {
		pushCtx, cancel := context.WithTimeout(s.bgCtx, 15*time.Second)
		defer cancel()
		fn(pushCtx)
	})
}

func (s *Service) RosterMembers() []config.MemberEntry {
	if s.roster == nil {
		return nil
	}
	return append([]config.MemberEntry(nil), s.roster.Members...)
}

func (s *Service) MemberDisplayName(memberID string) string {
	if s.roster != nil {
		if dn := s.roster.DisplayName(memberID); dn != "" {
			return dn
		}
	}
	return memberID
}

func (s *Service) ListMemberSentMessages(ctx context.Context, memberID, conversationID string, limit int) ([]string, error) {
	if _, err := s.GetConversation(ctx, memberID, conversationID); err != nil {
		return nil, err
	}
	return s.store.ListMemberSentMessages(ctx, conversationID, memberID, limit)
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

	level, thinkingModel := s.newConversationThinking(ctx, memberID)
	conv, err := s.store.CreateConversation(ctx, store.CreateConversationParams{
		Owner:          owner,
		Title:          opts.Title,
		Origin:         origin,
		ThinkingLevel:  level,
		ThinkingModel:  thinkingModel,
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
	page, err := s.ListBridgeMessagesPage(ctx, platform, conversationID, opts)
	if err != nil {
		return nil, err
	}
	return page.Messages, nil
}

func (s *Service) ListBridgeMessagesPage(ctx context.Context, platform, conversationID string, opts store.MessageListOptions) (store.MessagePage, error) {
	if _, err := s.GetBridgeConversation(ctx, platform, conversationID); err != nil {
		return store.MessagePage{}, err
	}
	return s.store.ListMessagesPage(ctx, conversationID, opts)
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
		SentToAgent:          false,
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

	if !shouldTrigger {
		s.publishConvEvent(ctx, events.TypeMessageCreated, conv.ID, conv.Participants, msg)
		if len(conv.Participants) >= 2 {
			convCopy := conv
			msgCopy := msg
			s.dispatchPush(func(pctx context.Context) {
				s.push.NotifyGroupMessage(pctx, convCopy, msgCopy)
			})
		}
		return SendMessageResult{
			Action:  "stored",
			Message: &msg,
		}, nil
	}

	if _, err := s.dispatchUnsentAndSend(ctx, conv, req.Delivery, true, false); err != nil {
		return SendMessageResult{}, err
	}
	msg.SentToAgent = true
	s.publishConvEvent(ctx, events.TypeMessageCreated, conv.ID, conv.Participants, msg)
	if len(conv.Participants) >= 2 {
		convCopy := conv
		msgCopy := msg
		s.dispatchPush(func(pctx context.Context) {
			s.push.NotifyGroupMessage(pctx, convCopy, msgCopy)
		})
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

func (s *Service) CountUnreadConversations(ctx context.Context, memberID, scope string) (int, error) {
	return s.store.CountUnreadConversations(ctx, memberID, scope)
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
	if err != nil {
		return store.Conversation{}, err
	}
	if unread, lastRead, err := s.store.UnreadCountForMember(ctx, conversationID, memberID); err == nil {
		conv.UnreadCount = unread
		conv.LastReadMessageID = lastRead
	}
	if muted, err := s.store.IsParticipantMuted(ctx, conversationID, memberID); err == nil {
		conv.Muted = muted
	}
	return conv, nil
}

func (s *Service) UpdateConversation(ctx context.Context, memberID, conversationID string, title *string, archived *bool) (store.Conversation, error) {
	return s.UpdateConversationFields(ctx, memberID, conversationID, ConversationPatch{
		Title:    title,
		Archived: archived,
	})
}

func (s *Service) UpdateConversationFields(ctx context.Context, memberID, conversationID string, patch ConversationPatch) (store.Conversation, error) {
	conv, err := s.GetConversation(ctx, memberID, conversationID)
	if err != nil {
		return store.Conversation{}, err
	}
	if patch.Owner != nil {
		if strings.TrimSpace(*patch.Owner) != conv.Owner {
			return store.Conversation{}, fmt.Errorf("%w: conversation owner is immutable", ErrForbidden)
		}
	}
	if patch.Title != nil {
		trimmed := strings.TrimSpace(*patch.Title)
		if trimmed == "" {
			return store.Conversation{}, fmt.Errorf("%w: title cannot be empty", ErrInvalidInput)
		}
		if err := s.store.UpdateConversationTitle(ctx, conversationID, trimmed, "manual"); err != nil {
			return store.Conversation{}, err
		}
	}
	if patch.GroupReplyMode != nil {
		mode := strings.TrimSpace(*patch.GroupReplyMode)
		if mode != "auto" && mode != "mentions_only" {
			return store.Conversation{}, fmt.Errorf("%w: group_reply_mode must be auto or mentions_only", ErrInvalidInput)
		}
		if err := s.store.SetConversationGroupReplyMode(ctx, conversationID, mode); err != nil {
			return store.Conversation{}, err
		}
	}
	if patch.Archived != nil {
		if conv.Owner != "household" && conv.Owner != memberID {
			return store.Conversation{}, ErrForbidden
		}
		if err := s.store.SetConversationArchived(ctx, conversationID, *patch.Archived); err != nil {
			return store.Conversation{}, err
		}
	}
	updated, err := s.GetConversation(ctx, memberID, conversationID)
	if err != nil {
		return store.Conversation{}, err
	}
	s.syncTranscript(ctx, updated)
	s.publishConvEvent(ctx, events.TypeConversationUpdated, updated.ID, updated.Participants, updated)
	return updated, nil
}

func (s *Service) AddParticipants(ctx context.Context, actorMemberID, conversationID string, memberIDs []string) (store.Conversation, []string, error) {
	conv, err := s.GetConversation(ctx, actorMemberID, conversationID)
	if err != nil {
		return store.Conversation{}, nil, err
	}
	if conv.Owner != "household" && conv.Owner != actorMemberID {
		return store.Conversation{}, nil, fmt.Errorf("%w: only the Conversation owner can add Participants", ErrForbidden)
	}
	if len(memberIDs) == 0 {
		return store.Conversation{}, nil, fmt.Errorf("%w: at least one member is required", ErrInvalidInput)
	}

	cleaned := make([]string, 0, len(memberIDs))
	for _, raw := range memberIDs {
		m := strings.TrimSpace(raw)
		if m == "" {
			continue
		}
		if strings.EqualFold(m, "household") {
			return store.Conversation{}, nil, fmt.Errorf("%w: household cannot be added as a Participant", ErrInvalidInput)
		}
		if s.roster != nil && len(s.roster.Members) > 0 {
			entry, ok := s.roster.LookupMember(m)
			if !ok {
				return store.Conversation{}, nil, fmt.Errorf("%w: unknown Member %q", ErrInvalidInput, m)
			}
			m = entry.Name
		}
		cleaned = append(cleaned, m)
	}
	if len(cleaned) == 0 {
		return store.Conversation{}, nil, fmt.Errorf("%w: at least one valid member is required", ErrInvalidInput)
	}

	oldParticipants := append([]string(nil), conv.Participants...)
	added, err := s.store.AddParticipants(ctx, conversationID, cleaned, actorMemberID)
	if err != nil {
		return store.Conversation{}, nil, err
	}
	updated, err := s.GetConversation(ctx, actorMemberID, conversationID)
	if err != nil {
		return store.Conversation{}, nil, err
	}
	s.syncTranscript(ctx, updated)

	audience := unionStrings(oldParticipants, updated.Participants)
	s.publishConvEvent(ctx, events.TypeParticipantsChanged, updated.ID, audience, map[string]any{
		"conversation_id": updated.ID,
		"participants":    updated.Participants,
		"added":           added,
		"actor":           actorMemberID,
	})
	s.publishConvEvent(ctx, events.TypeConversationUpdated, updated.ID, audience, updated)
	if len(added) > 0 {
		convCopy := updated
		addedCopy := append([]string(nil), added...)
		actorName := s.MemberDisplayName(actorMemberID)
		s.dispatchPush(func(pctx context.Context) {
			s.push.NotifyParticipantsAdded(pctx, convCopy, actorMemberID, actorName, addedCopy)
		})
	}
	return updated, added, nil
}

func (s *Service) RemoveParticipant(ctx context.Context, actorMemberID, conversationID, targetMemberID string) (store.Conversation, error) {
	conv, err := s.GetConversation(ctx, actorMemberID, conversationID)
	if err != nil {
		return store.Conversation{}, err
	}
	target := strings.TrimSpace(targetMemberID)
	if target == "" {
		return store.Conversation{}, fmt.Errorf("%w: member is required", ErrInvalidInput)
	}
	if conv.Owner == "household" {
		return store.Conversation{}, fmt.Errorf("%w: cannot remove Participants from a household Conversation", ErrForbidden)
	}
	if conv.Owner != actorMemberID {
		return store.Conversation{}, fmt.Errorf("%w: only the Conversation owner can remove Participants", ErrForbidden)
	}
	if target == conv.Owner {
		return store.Conversation{}, fmt.Errorf("%w: Conversation owner cannot be removed; delete the Conversation instead", ErrForbidden)
	}

	oldParticipants := append([]string(nil), conv.Participants...)
	if err := s.store.RemoveParticipant(ctx, conversationID, target); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return store.Conversation{}, ErrNotFound
		}
		return store.Conversation{}, err
	}
	updated, err := s.GetConversation(ctx, actorMemberID, conversationID)
	if err != nil {
		return store.Conversation{}, err
	}
	s.syncTranscript(ctx, updated)

	audience := unionStrings(oldParticipants, updated.Participants)
	s.publishConvEvent(ctx, events.TypeParticipantsChanged, updated.ID, audience, map[string]any{
		"conversation_id": updated.ID,
		"participants":    updated.Participants,
		"removed":         target,
		"actor":           actorMemberID,
	})
	s.publishConvEvent(ctx, events.TypeConversationUpdated, updated.ID, audience, updated)
	return updated, nil
}

func (s *Service) LeaveConversation(ctx context.Context, memberID, conversationID string) error {
	conv, err := s.GetConversation(ctx, memberID, conversationID)
	if err != nil {
		return err
	}
	if conv.Owner == "household" {
		return fmt.Errorf("%w: cannot leave a household Conversation", ErrForbidden)
	}
	if conv.Owner == memberID {
		return fmt.Errorf("%w: Conversation owner cannot leave without deleting the Conversation", ErrForbidden)
	}

	oldParticipants := append([]string(nil), conv.Participants...)
	if err := s.store.RemoveParticipant(ctx, conversationID, memberID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return ErrNotFound
		}
		return err
	}
	updated, err := s.store.GetConversation(ctx, conversationID)
	if err != nil {
		return err
	}
	s.syncTranscript(ctx, updated)

	audience := unionStrings(oldParticipants, updated.Participants)
	s.publishConvEvent(ctx, events.TypeParticipantsChanged, updated.ID, audience, map[string]any{
		"conversation_id": updated.ID,
		"participants":    updated.Participants,
		"left":            memberID,
		"actor":           memberID,
	})
	s.publishConvEvent(ctx, events.TypeConversationUpdated, updated.ID, audience, updated)
	return nil
}

func (s *Service) SetConversationMuted(ctx context.Context, memberID, conversationID string, muted bool) (bool, error) {
	if _, err := s.GetConversation(ctx, memberID, conversationID); err != nil {
		return false, err
	}
	if err := s.store.SetParticipantMuted(ctx, conversationID, memberID, muted); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return false, ErrNotFound
		}
		return false, err
	}
	s.hub.Publish(events.Event{
		Type:           events.TypeConversationUpdated,
		ConversationID: conversationID,
		Participants:   []string{memberID},
		Data: map[string]any{
			"id":    conversationID,
			"muted": muted,
		},
	})
	return muted, nil
}

// NotifyBrowserHelpRequest records a browser_help_request notice in the Conversation
// and delivers the push notification that replaces that turn's Atty-answer notification.
func (s *Service) NotifyBrowserHelpRequest(ctx context.Context, conversationID, body string) (store.Message, error) {
	conv, err := s.store.GetConversation(ctx, conversationID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return store.Message{}, ErrNotFound
		}
		return store.Message{}, err
	}
	text := strings.TrimSpace(body)
	if text == "" {
		text = "Atty needs your help in the browser."
	}
	msg, err := s.store.CreateMessage(ctx, store.CreateMessageParams{
		ConversationID:    conv.ID,
		SenderKind:        "system",
		SenderDisplayName: "Atty",
		BodyMarkdown:      text,
		EventKind:         "browser_help_request",
		SentToAgent:       true,
	})
	if err != nil {
		return store.Message{}, err
	}
	if updatedConv, err := s.store.GetConversation(ctx, conv.ID); err == nil {
		conv = updatedConv
		s.syncTranscript(ctx, conv)
	}
	s.publishConvEvent(ctx, events.TypeMessageCreated, conv.ID, conv.Participants, msg)
	if s.push != nil {
		s.push.MarkBrowserHelpTurn(conv.ID)
		convCopy := conv
		msgCopy := msg
		s.dispatchPush(func(pctx context.Context) {
			s.push.DeliverBrowserHelpRequest(pctx, convCopy, msgCopy)
		})
	}
	return msg, nil
}

func (s *Service) MarkConversationRead(ctx context.Context, memberID, conversationID string, lastReadMessageID int64) (int64, int, error) {
	if _, err := s.GetConversation(ctx, memberID, conversationID); err != nil {
		return 0, 0, err
	}
	if lastReadMessageID <= 0 {
		return 0, 0, fmt.Errorf("%w: last_read_message_id must be a positive integer", ErrInvalidInput)
	}
	effective, unread, err := s.store.MarkConversationRead(ctx, conversationID, memberID, lastReadMessageID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return 0, 0, ErrNotFound
		}
		return 0, 0, err
	}
	// Notify only this Member's open tabs so sidebars clear unread badges without emitting read receipts to others.
	s.hub.Publish(events.Event{
		Type:           events.TypeConversationUpdated,
		ConversationID: conversationID,
		Participants:   []string{memberID},
		Data: map[string]any{
			"id":                   conversationID,
			"last_read_message_id": effective,
			"unread_count":         unread,
		},
	})
	return effective, unread, nil
}

func (s *Service) MarkConversationLatestRead(ctx context.Context, memberID, conversationID string) (int64, int, error) {
	if _, err := s.GetConversation(ctx, memberID, conversationID); err != nil {
		return 0, 0, err
	}
	latestID, err := s.store.LatestMessageID(ctx, conversationID)
	if err != nil || latestID <= 0 {
		return 0, 0, err
	}
	return s.MarkConversationRead(ctx, memberID, conversationID, latestID)
}

func unionStrings(a, b []string) []string {
	out := make([]string, 0, len(a)+len(b))
	seen := make(map[string]struct{}, len(a)+len(b))
	for _, s := range a {
		if _, ok := seen[s]; !ok {
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}
	for _, s := range b {
		if _, ok := seen[s]; !ok {
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}
	return out
}

func (s *Service) DeleteConversation(ctx context.Context, memberID, conversationID string) error {
	conv, err := s.GetConversation(ctx, memberID, conversationID)
	if err != nil {
		return err
	}
	if conv.Owner != "household" && conv.Owner != memberID {
		return ErrForbidden
	}
	return s.hardDeleteConversation(ctx, conv)
}

func (s *Service) hardDeleteConversation(ctx context.Context, conv store.Conversation) error {
	conversationID := conv.ID
	platforms, _ := s.store.ListConversationLinkPlatforms(ctx, conversationID)
	attachmentPaths, _ := s.store.ListConversationAttachmentPaths(ctx, conversationID)

	var agentFilePath string
	if conv.AgentFilePath != nil {
		agentFilePath = *conv.AgentFilePath
	}
	if s.group != nil {
		s.group.cancelConversation(conversationID)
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

	s.eraseDeleted(ctx, conversationID)

	if agentFilePath != "" {
		_ = os.Remove(agentFilePath)
	}
	if err := agent.RemoveWorkerSessions(s.cfg.WorkerSessionsDir(), conversationID, time.Time{}, time.Time{}); err != nil {
		slog.Warn("could not delete what workers did", "conversation_id", conversationID, "error", err)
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
		Platforms:      platforms,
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

func (s *Service) conversationMessage(ctx context.Context, memberID, conversationID string, messageID int64) (store.Conversation, store.Message, error) {
	conv, err := s.GetConversation(ctx, memberID, conversationID)
	if err != nil {
		return store.Conversation{}, store.Message{}, err
	}
	msg, err := s.store.GetMessage(ctx, messageID)
	if errors.Is(err, store.ErrNotFound) || (err == nil && msg.ConversationID != conv.ID) {
		return store.Conversation{}, store.Message{}, ErrNotFound
	}
	return conv, msg, err
}

// GetMessage returns one Message of a Conversation that the Member can open.
func (s *Service) GetMessage(ctx context.Context, memberID, conversationID string, messageID int64) (store.Message, error) {
	_, msg, err := s.conversationMessage(ctx, memberID, conversationID, messageID)
	return msg, err
}

func (s *Service) MessageSteps(ctx context.Context, memberID, conversationID string, messageID int64) ([]agent.Step, error) {
	conv, msg, err := s.conversationMessage(ctx, memberID, conversationID, messageID)
	if err != nil {
		return nil, err
	}
	if msg.SenderKind != "agent" || (msg.SourcePlatform != nil && *msg.SourcePlatform == sourceReminder) {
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

	return s.persistAndDispatch(ctx, memberID, conv, body, req.AttachmentIDs, req.Delivery, req.Trigger)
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
		return s.handleModelSlashCommand(ctx, memberID, conv, fields)

	case "/thinking":
		return s.handleThinkingSlashCommand(ctx, memberID, conv, fields)

	default:
		if s.isAllowedAgentSlashCommand(cmd) {
			return s.persistAndDispatch(ctx, memberID, conv, body, req.AttachmentIDs, req.Delivery, "always")
		}
		return SendMessageResult{}, fmt.Errorf("%w: %s", ErrUnknownCommand, fields[0])
	}
}

func (s *Service) describeActiveModel(ctx context.Context, memberID string, conv store.Conversation) string {
	if s.models != nil {
		if st, err := s.models.Status(ctx); err == nil {
			s.populateConversationModelFields(ctx, &st, memberID, conv)
			level := st.ThinkingLevel
			if conv.ModelOverride != nil && strings.TrimSpace(*conv.ModelOverride) != "" {
				return fmt.Sprintf("Active model for this Conversation: %s (thinking: %s)", st.ConversationModelDisplayName, level)
			}
			if st.ConversationModelDisplayName != "" {
				return fmt.Sprintf("Active Shared Model: %s (thinking: %s)", st.ConversationModelDisplayName, level)
			}
		}
	}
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

func (s *Service) persistAndDispatch(ctx context.Context, memberID string, conv store.Conversation, body string, attachmentIDs []string, delivery, trigger string) (SendMessageResult, error) {
	// Vision check runs before persisting the message so uploaded attachment_ids
	// stay unlinked and intact on disk for retry when the active model lacks vision.
	if err := s.checkVisionForAttachments(ctx, conv, attachmentIDs); err != nil {
		return SendMessageResult{}, err
	}
	existingCount, err := s.store.CountMessages(ctx, conv.ID)
	if err != nil {
		return SendMessageResult{}, err
	}

	triggerMode := strings.ToLower(strings.TrimSpace(trigger))
	if triggerMode != "" && triggerMode != "auto" && triggerMode != "always" && triggerMode != "never" {
		return SendMessageResult{}, fmt.Errorf("%w: trigger must be auto, always, or never", ErrInvalidInput)
	}

	isShared := len(conv.Participants) >= 2
	wasArchived := conv.ArchivedAt != nil
	msg, err := s.store.CreateMessage(ctx, store.CreateMessageParams{
		ConversationID:    conv.ID,
		SenderKind:        "member",
		SenderID:          memberID,
		SenderDisplayName: s.MemberDisplayName(memberID),
		BodyMarkdown:      body,
		SentToAgent:       false,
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
			s.publishConvEvent(ctx, events.TypeConversationUpdated, conv.ID, conv.Participants, conv)
		}
	}

	triggerImmediately := false
	switch triggerMode {
	case "never":
	case "always":
		triggerImmediately = true
	default:
		triggerImmediately = !isShared || isExplicitGroupTrigger(body)
		// Until a second person writes, a shared Conversation is one person talking to Atty.
		if !triggerImmediately && conv.GroupReplyMode == "auto" && !mentionsOtherParticipant(body, memberID, conv.Participants) {
			senders, err := s.store.CountDistinctSenders(ctx, conv.ID)
			if err != nil {
				return SendMessageResult{}, err
			}
			triggerImmediately = senders < 2
		}
	}

	if triggerImmediately {
		if _, err := s.dispatchUnsentAndSend(ctx, conv, delivery, isShared, true); err != nil {
			return SendMessageResult{}, err
		}
		msg.SentToAgent = true
		s.publishConvEvent(ctx, events.TypeMessageCreated, conv.ID, conv.Participants, msg)
		if isShared {
			convCopy := conv
			msgCopy := msg
			s.dispatchPush(func(pctx context.Context) {
				s.push.NotifyGroupMessage(pctx, convCopy, msgCopy)
			})
		}
		return SendMessageResult{
			Action:  "sent",
			Message: &msg,
		}, nil
	}

	s.publishConvEvent(ctx, events.TypeMessageCreated, conv.ID, conv.Participants, msg)
	if isShared {
		convCopy := conv
		msgCopy := msg
		s.dispatchPush(func(pctx context.Context) {
			s.push.NotifyGroupMessage(pctx, convCopy, msgCopy)
		})
	}

	if triggerMode != "never" && isShared && conv.GroupReplyMode == "auto" && decisionEndpointURL(s.cfg.GroupDecision.URL) != "" {
		if s.IsStreaming(conv.ID) {
			s.evaluateGroupMessageNow(conv.ID, memberID, msg.SenderDisplayName, msg.ID, delivery)
		} else {
			s.scheduleGroupDebounce(conv.ID, memberID, msg.SenderDisplayName, msg.ID, delivery)
		}
	}

	return SendMessageResult{
		Action:  "stored",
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
		{Name: "/thinking", Description: "View or change the thinking level", Source: "attache"},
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
	skillDirs = append(skillDirs, s.cfg.DefaultSkillsDir())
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
		s.markTurnStart(conv.ID)
		s.streamMu.Lock()
		if strings.TrimSpace(evt.Delta) != "" {
			delete(s.streamStatus, conv.ID)
			act := s.activityLocked(conv.ID)
			act.step++
			act.answer++
		}
		s.streamMu.Unlock()
		s.publishConvEvent(ctx, events.TypeAnswerDelta, conv.ID, conv.Participants, map[string]any{"delta": evt.Delta})

	case agent.EventAnswerStatus:
		s.markTurnStart(conv.ID)
		activity := progress.Activity(evt.ToolName, evt.ToolCommand)
		status := progress.Parse(s.prompts.Render("progress-phrases", nil)).Status(activity, evt.StatusText)
		s.streamMu.Lock()
		act := s.activityLocked(conv.ID)
		act.step++
		act.thinking = ""
		if evt.ToolName == "" && s.streamStatus[conv.ID] != "" && time.Since(act.foundAt) < foundShownTime {
			status = s.streamStatus[conv.ID]
		}
		s.streamStatus[conv.ID] = status
		s.streamMu.Unlock()
		s.publishConvEvent(ctx, events.TypeAnswerStatus, conv.ID, conv.Participants, map[string]any{"status": status, "tool": activity})

	case agent.EventThinkingDelta:
		s.noteThinking(conv.ID, evt.Delta)

	case agent.EventToolFinished:
		s.noteToolResult(conv.ID, progress.Activity(evt.ToolName, evt.ToolCommand), evt.ToolOutput)

	case agent.EventQueueChanged:
		s.publishConvEvent(ctx, events.TypeQueueChanged, conv.ID, conv.Participants, map[string]any{
			"steering":  evt.SteeringCount,
			"follow_up": evt.FollowUpCount,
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
		s.publishConvEvent(ctx, events.TypeMessageCompleted, conv.ID, conv.Participants, msg)
		helpRequested := s.push != nil && s.push.ConsumeAnswerSuppression(conv.ID)
		if s.push != nil && !helpRequested {
			convCopy := conv
			// Decide now, because the end of this turn also ends a research task.
			convCopy.Participants = s.push.AnswerRecipients(ctx, conv)
			msgCopy := msg
			s.dispatchPush(func(pctx context.Context) {
				s.push.NotifyAgentAnswer(pctx, convCopy, msgCopy)
			})
		}
		s.maybeStartAutoTitle(ctx, conv, evt.FinalText)
		s.observeTurnEnd(TurnEnd{ConversationID: conv.ID, Outcome: TurnCompleted, HelpRequested: helpRequested})

	case agent.EventTurnAborted:
		s.clearStreamStatus(conv.ID)
		if s.push != nil {
			s.push.ClearTurnSuppression(conv.ID)
		}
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
		s.publishConvEvent(ctx, events.TypeTurnAborted, conv.ID, conv.Participants, map[string]any{
			"conversation_id": conv.ID,
			"message":         persisted,
		})
		s.observeTurnEnd(TurnEnd{ConversationID: conv.ID, Outcome: TurnAborted})

	case agent.EventTurnError:
		s.clearStreamStatus(conv.ID)
		if s.push != nil {
			s.push.ClearTurnSuppression(conv.ID)
		}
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
		s.publishConvEvent(ctx, events.TypeTurnError, conv.ID, conv.Participants, payload)
		s.observeTurnEnd(TurnEnd{ConversationID: conv.ID, Outcome: TurnFailed})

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

	case agent.EventModelChanged:
		s.handleAgentModelChanged(ctx, conv, evt)
	}
}

// StreamStatus returns what Atty is doing now, or "" when idle or answering.
func (s *Service) StreamStatus(convID string) string {
	s.streamMu.Lock()
	defer s.streamMu.Unlock()
	return s.streamStatus[convID]
}

func (s *Service) clearStreamStatus(convID string) {
	s.streamMu.Lock()
	delete(s.streamStatus, convID)
	delete(s.activity, convID)
	delete(s.turnStart, convID)
	s.streamMu.Unlock()
}

func (s *Service) markTurnStart(convID string) {
	s.streamMu.Lock()
	defer s.streamMu.Unlock()
	if _, ok := s.turnStart[convID]; !ok {
		s.turnStart[convID] = s.hub.CurrentID()
	}
}

// ReplayCursor returns the event ID from which a newly opened page must replay
// events to show the running turn in full. Without a running turn, that is the latest event.
func (s *Service) ReplayCursor(convID string) string {
	s.streamMu.Lock()
	defer s.streamMu.Unlock()
	if id, ok := s.turnStart[convID]; ok {
		return id
	}
	return s.hub.CurrentID()
}

// agentModel returns the model and thinking level that the agent starts with.
// They are empty where the agent's own defaults apply.
func (s *Service) agentModel(conv store.Conversation) (provider, modelID, level string) {
	if s.models == nil || !s.models.HasConfiguredModels() {
		if conv.Origin == "voice_live" {
			level = conv.ThinkingLevel
		}
		return "", "", level
	}
	if conv.ModelOverride != nil && strings.TrimSpace(*conv.ModelOverride) != "" {
		if m, ok := s.models.ResolveModel(*conv.ModelOverride, nil); ok {
			provider = m.Provider
			modelID = m.ModelID
		} else if p, mid, ok := strings.Cut(strings.TrimSpace(*conv.ModelOverride), "/"); ok {
			provider = p
			modelID = mid
		}
	} else if s.models.HasSmartProxy() {
		boot := s.models.Bootstrap(context.Background())
		provider = boot.SharedProvider
		modelID = boot.SharedModelID
	}
	return provider, modelID, conv.ThinkingLevel
}

// ModelForWorker returns the model and thinking level of a Conversation, for an
// isolated worker. A worker cannot use a model from a Member's own extension, and
// gets the default model instead.
func (s *Service) ModelForWorker(ctx context.Context, conversationID string) (provider, modelID, level string, err error) {
	conv, err := s.GetConversationInternal(ctx, conversationID)
	if err != nil {
		return "", "", "", err
	}
	if s.models != nil && conv.ModelOverride != nil {
		if _, ok := s.models.ResolveModel(*conv.ModelOverride, nil); !ok {
			conv.ModelOverride = nil
		}
	}
	provider, modelID, level = s.agentModel(conv)
	return provider, modelID, level, nil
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

	provider, modelID, piThinking := s.agentModel(conv)

	systemPromptName := "web-system"
	switch conv.Origin {
	case "voice_live":
		systemPromptName = "voice-live-system"
	case "voice_delegation":
		systemPromptName = "voice-delegation-system"
	}

	promptVars := prompts.Vars{"MemberName": "", "MemberList": "", "SatelliteID": satID}
	if len(conv.Participants) > 1 {
		names := make([]string, len(conv.Participants))
		for i, p := range conv.Participants {
			names[i] = s.MemberDisplayName(p)
		}
		promptVars["MemberList"] = strings.Join(names, ", ")
	} else if conv.Owner != "household" {
		promptVars["MemberName"] = s.MemberDisplayName(conv.Owner)
	}

	return agent.ConversationSpec{
		ConversationID:       conv.ID,
		Owner:                conv.Owner,
		BrowserProfile:       conv.Owner,
		Origin:               conv.Origin,
		VoiceSatelliteID:     satID,
		AgentDir:             s.cfg.AgentDirForOwner(conv.Owner),
		ConversationFilePath: filePath,
		Provider:             provider,
		ModelID:              modelID,
		ThinkingLevel:        piThinking,
		AppendSystemPrompt:   s.prompts.Render(systemPromptName, promptVars),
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
	var firstUserID int64
	for _, m := range msgs {
		if fromPerson(m) {
			firstUser, firstUserID = m.BodyMarkdown, m.ID
			break
		}
	}
	if firstUser == "" {
		return
	}

	modelName := strings.TrimSpace(s.cfg.Models.TitleModel)
	convID := conv.ID

	s.goRun(func() {
		generated, err := s.requestAutoTitle(s.bgCtx, endpoint, modelName, firstUser, assistantReply)
		if err != nil || generated == "" {
			return
		}
		// The message may have been deleted while the title was being written.
		if _, err := s.store.GetMessage(s.bgCtx, firstUserID); err != nil {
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
		s.publishConvEvent(ctx, events.TypeConversationUpdated, updatedConv.ID, updatedConv.Participants, updatedConv)
	})
}

func (s *Service) requestAutoTitle(ctx context.Context, endpoint, model, userMsg, assistantMsg string) (string, error) {
	reqPayload := map[string]any{
		"model":       model,
		"temperature": 0.2,
		"max_tokens":  32,
		"messages": []map[string]string{
			{
				"role":    "system",
				"content": s.prompts.Render("conversation-title", nil),
			},
			{
				"role":    "user",
				"content": fmt.Sprintf("User: %s\nAssistant: %s", snippetTitle(userMsg, 400), snippetTitle(assistantMsg, 400)),
			},
		},
	}
	title, _, err := s.askTitleModel(ctx, endpoint, reqPayload)
	return cleanGeneratedTitle(title), err
}

// askTitleModel sends one chat completion request and reports whether the reply
// was cut off at its token limit.
func (s *Service) askTitleModel(ctx context.Context, endpoint string, payload map[string]any) (reply string, truncated bool, err error) {
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return "", false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return "", false, err
	}
	req.Header.Set("Content-Type", "application/json")
	if strings.TrimSpace(s.cfg.Pi.APIKey) != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(s.cfg.Pi.APIKey))
	}

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return "", false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return "", false, fmt.Errorf("title model HTTP %d", resp.StatusCode)
	}

	var parsed struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&parsed); err != nil {
		return "", false, err
	}
	if len(parsed.Choices) == 0 {
		return "", false, nil
	}
	return parsed.Choices[0].Message.Content, parsed.Choices[0].FinishReason == "length", nil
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
