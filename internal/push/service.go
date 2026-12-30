package push

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	webpush "github.com/SherClockHolmes/webpush-go"

	"github.com/bowmanjd/attache/internal/events"
	"github.com/bowmanjd/attache/internal/store"
)

const (
	vapidPublicStateKey  = "vapid_public_key"
	vapidPrivateStateKey = "vapid_private_key"
	defaultTTLSeconds    = 86400
	defaultSubscriber    = "attache@localhost"
	previewMaxRunes      = 150
)

const (
	KindGroupMessage       = "group_message"
	KindAgentAnswer        = "agent_answer"
	KindBrowserHelpRequest = "browser_help_request"
	KindParticipantAdded   = "participant_added"
	KindReminder           = "reminder"
)

var (
	ErrInvalidInput = errors.New("invalid push subscription")
	ErrNotFound     = errors.New("push subscription not found")
)

type Options struct {
	Store      *store.Store
	Hub        *events.Hub
	HTTPClient *http.Client
	Subscriber string
	TTL        int
}

type SubscribeRequest struct {
	Label    string
	Endpoint string
	P256DH   string
	Auth     string
}

type Payload struct {
	Kind              string `json:"kind"`
	Title             string `json:"title"`
	Sender            string `json:"sender"`
	ConversationTitle string `json:"conversation_title"`
	Body              string `json:"body"`
	ConversationID    string `json:"conversation_id"`
	URL               string `json:"url"`
	Tag               string `json:"tag"`
}

type Service struct {
	store      *store.Store
	hub        *events.Hub
	httpClient *http.Client
	subscriber string
	ttl        int
	publicKey  string
	privateKey string

	// answerRecipients, when set, picks who hears about an answer.
	answerRecipients func(ctx context.Context, conv store.Conversation) []string

	mu                 sync.Mutex
	suppressNextAnswer map[string]bool
}

func New(ctx context.Context, opts Options) (*Service, error) {
	if opts.Store == nil {
		return nil, errors.New("push service requires store")
	}

	pub, pubOK, err := opts.Store.GetGatewayState(ctx, vapidPublicStateKey)
	if err != nil {
		return nil, fmt.Errorf("load vapid public key: %w", err)
	}
	priv, privOK, err := opts.Store.GetGatewayState(ctx, vapidPrivateStateKey)
	if err != nil {
		return nil, fmt.Errorf("load vapid private key: %w", err)
	}

	if !pubOK || !privOK || strings.TrimSpace(pub) == "" || strings.TrimSpace(priv) == "" {
		priv, pub, err = webpush.GenerateVAPIDKeys()
		if err != nil {
			return nil, fmt.Errorf("generate vapid keys: %w", err)
		}
		if err := opts.Store.SetGatewayState(ctx, vapidPublicStateKey, pub); err != nil {
			return nil, fmt.Errorf("persist vapid public key: %w", err)
		}
		if err := opts.Store.SetGatewayState(ctx, vapidPrivateStateKey, priv); err != nil {
			return nil, fmt.Errorf("persist vapid private key: %w", err)
		}
	}

	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	ttl := opts.TTL
	if ttl <= 0 {
		ttl = defaultTTLSeconds
	}

	return &Service{
		store:              opts.Store,
		hub:                opts.Hub,
		httpClient:         client,
		subscriber:         normalizeSubscriber(opts.Subscriber),
		ttl:                ttl,
		publicKey:          pub,
		privateKey:         priv,
		suppressNextAnswer: make(map[string]bool),
	}, nil
}

// SetAnswerRecipients sets the function behind AnswerRecipients. Call it before
// the server starts.
func (s *Service) SetAnswerRecipients(fn func(ctx context.Context, conv store.Conversation) []string) {
	s.answerRecipients = fn
}

// AnswerRecipients returns the Participants to notify about an answer in conv.
func (s *Service) AnswerRecipients(ctx context.Context, conv store.Conversation) []string {
	if s == nil || s.answerRecipients == nil {
		return conv.Participants
	}
	return s.answerRecipients(ctx, conv)
}

func (s *Service) PublicKey() string {
	if s == nil {
		return ""
	}
	return s.publicKey
}

func (s *Service) ListSubscriptions(ctx context.Context, memberID string) ([]store.PushSubscription, error) {
	subs, err := s.store.ListPushSubscriptions(ctx, memberID)
	if err != nil {
		return nil, err
	}
	if subs == nil {
		return []store.PushSubscription{}, nil
	}
	return subs, nil
}

func (s *Service) Subscribe(ctx context.Context, memberID string, req SubscribeRequest) (store.PushSubscription, error) {
	endpoint := strings.TrimSpace(req.Endpoint)
	p256dh := strings.TrimSpace(req.P256DH)
	authKey := strings.TrimSpace(req.Auth)
	if endpoint == "" || p256dh == "" || authKey == "" {
		return store.PushSubscription{}, fmt.Errorf("%w: endpoint, p256dh, and auth are required", ErrInvalidInput)
	}
	parsed, err := url.Parse(endpoint)
	if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Host == "" {
		return store.PushSubscription{}, fmt.Errorf("%w: endpoint must be a valid http or https URL", ErrInvalidInput)
	}

	return s.store.UpsertPushSubscription(ctx, store.UpsertPushSubscriptionParams{
		MemberID: memberID,
		Label:    strings.TrimSpace(req.Label),
		Endpoint: endpoint,
		P256DH:   p256dh,
		Auth:     authKey,
	})
}

func (s *Service) Unsubscribe(ctx context.Context, memberID, subscriptionID string) error {
	err := s.store.DeletePushSubscriptionForMember(ctx, subscriptionID, memberID)
	if errors.Is(err, store.ErrNotFound) {
		return ErrNotFound
	}
	return err
}

// MarkBrowserHelpTurn marks that the current turn in convID already sent a
// browser-help notification so the turn's Atty-answer notification is suppressed.
func (s *Service) MarkBrowserHelpTurn(convID string) {
	if s == nil || convID == "" {
		return
	}
	s.mu.Lock()
	s.suppressNextAnswer[convID] = true
	s.mu.Unlock()
}

// ConsumeAnswerSuppression reports whether the current turn's Atty-answer
// notification should be skipped and clears the suppression flag.
func (s *Service) ConsumeAnswerSuppression(convID string) bool {
	if s == nil || convID == "" {
		return false
	}
	return s.consumeAnswerSuppression(convID)
}

// ClearTurnSuppression resets any pending browser-help answer suppression for convID.
func (s *Service) ClearTurnSuppression(convID string) {
	if s == nil || convID == "" {
		return
	}
	s.mu.Lock()
	delete(s.suppressNextAnswer, convID)
	s.mu.Unlock()
}

// NotifyGroupMessage notifies every other Participant of a group Conversation.
func (s *Service) NotifyGroupMessage(ctx context.Context, conv store.Conversation, msg store.Message) {
	if s == nil || isVoiceOrigin(conv.Origin) {
		return
	}
	if len(conv.Participants) < 2 {
		return
	}

	senderMemberID := ""
	if msg.SenderKind == "member" && msg.SenderID != nil {
		senderMemberID = *msg.SenderID
	}

	recipients := make([]string, 0, len(conv.Participants))
	for _, memberID := range conv.Participants {
		if senderMemberID != "" && memberID == senderMemberID {
			continue
		}
		recipients = append(recipients, memberID)
	}
	if len(recipients) == 0 {
		return
	}

	sender := strings.TrimSpace(msg.SenderDisplayName)
	if sender == "" {
		sender = "Member"
	}
	preview := previewText(msg.BodyMarkdown)
	if preview == "" && len(msg.Attachments) > 0 {
		if len(msg.Attachments) == 1 {
			preview = "Sent an image"
		} else {
			preview = fmt.Sprintf("Sent %d images", len(msg.Attachments))
		}
	}

	s.deliver(ctx, conv, recipients, buildPayload(KindGroupMessage, conv, sender, preview))
}

// NotifyAgentAnswer notifies all Participants when Atty finishes an answer,
// unless a request_user_driven_browsing notification already replaced this turn.
func (s *Service) NotifyAgentAnswer(ctx context.Context, conv store.Conversation, msg store.Message) {
	if s == nil {
		return
	}
	if s.consumeAnswerSuppression(conv.ID) {
		return
	}
	if isVoiceOrigin(conv.Origin) {
		return
	}
	if len(conv.Participants) == 0 {
		return
	}

	preview := previewText(msg.BodyMarkdown)
	if preview == "" {
		preview = "Finished answering."
	}
	s.deliver(ctx, conv, conv.Participants, buildPayload(KindAgentAnswer, conv, "Atty", preview))
}

// NotifyBrowserHelpRequest notifies Participants when Atty requests User-Driven
// Browsing and suppresses the Atty-answer notification for the rest of that turn.
func (s *Service) NotifyBrowserHelpRequest(ctx context.Context, conv store.Conversation, msg store.Message) {
	if s == nil {
		return
	}
	s.MarkBrowserHelpTurn(conv.ID)
	s.DeliverBrowserHelpRequest(ctx, conv, msg)
}

// DeliverBrowserHelpRequest delivers the browser-help push notification without
// modifying turn answer-suppression state. Callers dispatching asynchronously
// must call MarkBrowserHelpTurn synchronously beforehand so fast turn completion
// does not race with suppression.
func (s *Service) DeliverBrowserHelpRequest(ctx context.Context, conv store.Conversation, msg store.Message) {
	if s == nil {
		return
	}

	var recipients []string
	if isVoiceOrigin(conv.Origin) {
		if conv.Owner == "" || conv.Owner == "household" {
			return
		}
		recipients = []string{conv.Owner}
	} else {
		recipients = conv.Participants
	}
	if len(recipients) == 0 {
		return
	}

	preview := previewText(msg.BodyMarkdown)
	if preview == "" {
		preview = "Atty needs your help in the browser."
	}
	s.deliver(ctx, conv, recipients, buildPayload(KindBrowserHelpRequest, conv, "Atty", preview))
}

// NotifyParticipantsAdded notifies newly added Members that they joined a Conversation.
func (s *Service) NotifyParticipantsAdded(ctx context.Context, conv store.Conversation, actorMemberID, actorDisplayName string, addedMembers []string) {
	if s == nil || isVoiceOrigin(conv.Origin) || len(addedMembers) == 0 {
		return
	}
	recipients := make([]string, 0, len(addedMembers))
	for _, memberID := range addedMembers {
		if memberID == "" || memberID == actorMemberID {
			continue
		}
		recipients = append(recipients, memberID)
	}
	if len(recipients) == 0 {
		return
	}

	actor := strings.TrimSpace(actorDisplayName)
	if actor == "" {
		actor = actorMemberID
	}
	if actor == "" {
		actor = "Someone"
	}
	body := previewText(fmt.Sprintf("%s added you to %s", actor, conversationTitle(conv)))
	s.deliver(ctx, conv, recipients, buildPayload(KindParticipantAdded, conv, actor, body))
}

func (s *Service) consumeAnswerSuppression(convID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.suppressNextAnswer[convID] {
		delete(s.suppressNextAnswer, convID)
		return true
	}
	return false
}

// Delivery lists the devices, by label, whose push service accepted or refused a
// notification. Accepted does not mean that the device showed it.
type Delivery struct {
	Accepted []string
	Refused  []string
}

// NotifyReminder sends a message that a script asked for and returns what
// happened on each Member's devices. Each one stays a separate notification, unlike chat messages.
func (s *Service) NotifyReminder(ctx context.Context, conv store.Conversation, recipients []string, msg store.Message) map[string]Delivery {
	if s == nil {
		return nil
	}
	payload := buildPayload(KindReminder, conv, "Atty", previewText(msg.BodyMarkdown))
	payload.Title = "Atty"
	payload.Tag = fmt.Sprintf("attache-msg-%d", msg.ID)
	return s.deliver(ctx, conv, recipients, payload)
}

// deliver counts a device that is showing the Conversation as accepted.
func (s *Service) deliver(ctx context.Context, conv store.Conversation, recipients []string, payload Payload) map[string]Delivery {
	out := make(map[string]Delivery)
	rawPayload, err := json.Marshal(payload)
	if err != nil {
		return out
	}
	urgency := webpush.UrgencyNormal
	if payload.Kind == KindReminder {
		urgency = webpush.UrgencyHigh // a sleeping phone may hold back anything less
	}

	seenMember := make(map[string]struct{}, len(recipients))
	for _, memberID := range recipients {
		if memberID == "" {
			continue
		}
		if _, dup := seenMember[memberID]; dup {
			continue
		}
		seenMember[memberID] = struct{}{}

		muted, err := s.store.IsParticipantMuted(ctx, conv.ID, memberID)
		if err == nil && muted {
			continue
		}

		activeSubs := make(map[string]struct{})
		if s.hub != nil {
			for _, id := range s.hub.ActivePushSubscriptions(memberID, conv.ID) {
				activeSubs[id] = struct{}{}
			}
		}

		subs, err := s.store.ListPushSubscriptions(ctx, memberID)
		if err != nil || len(subs) == 0 {
			continue
		}

		var devices Delivery
		for _, sub := range subs {
			if _, suppressed := activeSubs[sub.ID]; suppressed || s.sendOne(ctx, sub, rawPayload, urgency) {
				devices.Accepted = append(devices.Accepted, sub.Label)
			} else {
				devices.Refused = append(devices.Refused, sub.Label)
			}
		}
		out[memberID] = devices
	}
	return out
}

func (s *Service) sendOne(ctx context.Context, sub store.PushSubscription, payload []byte, urgency webpush.Urgency) bool {
	resp, err := webpush.SendNotificationWithContext(ctx, payload, &webpush.Subscription{
		Endpoint: sub.Endpoint,
		Keys: webpush.Keys{
			P256dh: sub.P256DH,
			Auth:   sub.Auth,
		},
	}, &webpush.Options{
		HTTPClient:      s.httpClient,
		Subscriber:      s.subscriber,
		TTL:             s.ttl,
		Urgency:         urgency,
		VAPIDPublicKey:  s.publicKey,
		VAPIDPrivateKey: s.privateKey,
	})
	if err != nil {
		// A request error repeats the endpoint, which lets anyone reach the device.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		slog.Warn("could not send a notification", "member", sub.MemberID, "device", sub.Label, "error", err)
		return false
	}
	reason, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
	_ = resp.Body.Close()
	if resp.StatusCode < 300 {
		return true
	}
	expired := resp.StatusCode == http.StatusGone || resp.StatusCode == http.StatusNotFound
	if expired {
		_ = s.store.DeletePushSubscriptionByID(ctx, sub.ID)
	}
	slog.Warn("a notification was refused", "member", sub.MemberID, "device", sub.Label,
		"status", resp.StatusCode, "reason", strings.TrimSpace(string(reason)), "device_removed", expired)
	return false
}

func buildPayload(kind string, conv store.Conversation, sender, body string) Payload {
	title := conversationTitle(conv)
	displayTitle := fmt.Sprintf("%s — %s", sender, title)
	if kind == KindParticipantAdded {
		displayTitle = title
	}
	return Payload{
		Kind:              kind,
		Title:             displayTitle,
		Sender:            sender,
		ConversationTitle: title,
		Body:              body,
		ConversationID:    conv.ID,
		URL:               "/c/" + conv.ID,
		Tag:               "attache-conv-" + conv.ID,
	}
}

func conversationTitle(conv store.Conversation) string {
	title := strings.TrimSpace(conv.Title)
	if title == "" {
		return "Conversation"
	}
	return title
}

func isVoiceOrigin(origin string) bool {
	return origin == "voice_delegation" || origin == "voice_live"
}

func normalizeSubscriber(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return defaultSubscriber
	}
	// webpush-go prepends "mailto:" to any subscriber that does not begin with "https:".
	if strings.HasPrefix(strings.ToLower(s), "mailto:") {
		return strings.TrimSpace(s[len("mailto:"):])
	}
	if strings.HasPrefix(s, "https://") {
		return s
	}
	if strings.HasPrefix(s, "http://") {
		return defaultSubscriber
	}
	return s
}

func previewText(raw string) string {
	collapsed := strings.Join(strings.Fields(raw), " ")
	runes := []rune(collapsed)
	if len(runes) <= previewMaxRunes {
		return collapsed
	}
	return strings.TrimSpace(string(runes[:previewMaxRunes-1])) + "…"
}
