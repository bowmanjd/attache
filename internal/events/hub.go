package events

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

var ErrStreamNotFound = errors.New("stream not found")

const DefaultPresenceGrace = 10 * time.Second

// All 15 Attaché SSE event types.
const (
	TypeConnected           = "connected"
	TypeMessageCreated      = "message_created"
	TypeAnswerDelta         = "answer_delta"
	TypeAnswerStatus        = "answer_status"
	TypeMessageCompleted    = "message_completed"
	TypeMessagesDeleted     = "messages_deleted"
	TypeTurnAborted         = "turn_aborted"
	TypeTurnError           = "turn_error"
	TypeQueueChanged        = "queue_changed"
	TypeConversationUpdated = "conversation_updated"
	TypeParticipantsChanged = "participants_changed"
	TypePresenceChanged     = "presence_changed"
	TypeSharedModelStatus   = "shared_model_status"
	TypeBrowserStatus       = "browser_status"
	TypeResync              = "resync"
)

const defaultRingCapacity = 2048
const subscriberBufferSize = 128

// Event is an Attaché-domain event distributed to JSON and HTML SSE clients.
type Event struct {
	ID             string   `json:"id,omitempty"`
	Seq            uint64   `json:"-"`
	Type           string   `json:"type"`
	ConversationID string   `json:"conversation_id,omitempty"`
	Participants   []string `json:"-"`
	Platforms      []string `json:"-"`
	Global         bool     `json:"-"`
	Data           any      `json:"data,omitempty"`
}

type SubscribeOptions struct {
	ConversationID         string
	PresenceConversationID string
	PushSubscriptionID     string
	Visible                bool
	Platform               string // non-empty for bridge subscribers; restricts stream strictly to linked Conversations
	Mode                   string // "" or "final" (suppresses answer_delta)
	LastEventID            string
	Internal               bool // internal gateway subscribers bypass member participant filtering
}

type Subscription struct {
	StreamID string
	Events   <-chan Event
	closeFn  func()
}

func (s *Subscription) Close() {
	if s != nil && s.closeFn != nil {
		s.closeFn()
	}
}

type subscriber struct {
	id                 string
	memberID           string
	opts               SubscribeOptions
	activeConvID       string
	visible            bool
	pushSubscriptionID string
	ch                 chan Event
	closed             bool
}

type presenceKey struct {
	memberID       string
	conversationID string
}

type Hub struct {
	mu                 sync.Mutex
	bootID             string
	nextSeq            uint64
	ringCap            int
	ring               []Event
	subscribers        map[string]*subscriber
	presenceGrace      time.Duration
	participantsLookup func(conversationID string) []string
	graceTimers        map[presenceKey]*time.Timer
	closed             bool
}

func NewHub(ringCapacity int) *Hub {
	if ringCapacity <= 0 {
		ringCapacity = defaultRingCapacity
	}
	return &Hub{
		bootID:        randomHex(6),
		ringCap:       ringCapacity,
		ring:          make([]Event, 0, ringCapacity),
		subscribers:   make(map[string]*subscriber),
		presenceGrace: DefaultPresenceGrace,
		graceTimers:   make(map[presenceKey]*time.Timer),
	}
}

func (h *Hub) BootID() string {
	return h.bootID
}

// Publish records an event in the ring buffer with a boot-prefixed monotonic ID
// and fans it out non-blockingly to every matching subscriber.
func (h *Hub) Publish(evt Event) Event {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.nextSeq++
	evt.Seq = h.nextSeq
	evt.ID = fmt.Sprintf("%s:%d", h.bootID, evt.Seq)

	if len(h.ring) == h.ringCap {
		copy(h.ring, h.ring[1:])
		h.ring[len(h.ring)-1] = evt
	} else {
		h.ring = append(h.ring, evt)
	}

	for _, sub := range h.subscribers {
		if sub.closed || !matchesSubscriber(sub, evt) {
			continue
		}
		select {
		case sub.ch <- evt:
		default:
			// Slow subscriber dropped an event: try to signal resync without blocking Publish.
			select {
			case <-sub.ch:
			default:
			}
			select {
			case sub.ch <- Event{
				ID:   evt.ID,
				Type: TypeResync,
				Data: map[string]any{"reason": "buffer_overflow"},
			}:
			default:
			}
		}
	}

	return evt
}

// Forget removes a Conversation's past events, so they are no longer sent to
// streams that reconnect. Publish an event afterwards that makes those streams refresh.
func (h *Hub) Forget(conversationID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ring = slices.DeleteFunc(h.ring, func(evt Event) bool { return evt.ConversationID == conversationID })
}

// Subscribe opens a new SSE subscription, replaying missed events from the ring
// buffer when LastEventID is valid or emitting a resync event when expired/unknown.
func (h *Hub) Subscribe(ctx context.Context, memberID string, opts SubscribeOptions) *Subscription {
	streamID := "stream_" + randomHex(8)
	ch := make(chan Event, subscriberBufferSize)
	presConvID := strings.TrimSpace(opts.PresenceConversationID)
	sub := &subscriber{
		id:                 streamID,
		memberID:           memberID,
		opts:               opts,
		activeConvID:       presConvID,
		visible:            opts.Visible && presConvID != "",
		pushSubscriptionID: strings.TrimSpace(opts.PushSubscriptionID),
		ch:                 ch,
	}

	h.mu.Lock()
	var prevPresent []string
	if memberID != "" && sub.visible && sub.activeConvID != "" {
		prevPresent = h.presentMembersLocked(sub.activeConvID)
	}

	var initial []Event
	if strings.TrimSpace(opts.LastEventID) != "" {
		replay, needResync, reason := h.replayLocked(sub, opts.LastEventID)
		if needResync {
			initial = []Event{{
				ID:   h.currentIDLocked(),
				Type: TypeResync,
				Data: map[string]any{"reason": reason},
			}}
		} else {
			initial = replay
		}
	}
	h.subscribers[streamID] = sub
	var presenceNotifyConv string
	if memberID != "" && sub.visible && sub.activeConvID != "" {
		h.cancelGraceLocked(memberID, sub.activeConvID)
		afterPresent := h.presentMembersLocked(sub.activeConvID)
		if !slices.Equal(prevPresent, afterPresent) {
			presenceNotifyConv = sub.activeConvID
		}
	}
	for _, e := range initial {
		select {
		case ch <- e:
		default:
			// Ring replay larger than subscriber buffer; fall back to resync.
			discardBufferedEvents(ch)
			ch <- Event{
				ID:   h.currentIDLocked(),
				Type: TypeResync,
				Data: map[string]any{"reason": "replay_overflow"},
			}
			break
		}
	}
	h.mu.Unlock()

	if presenceNotifyConv != "" {
		h.publishPresenceChanged(presenceNotifyConv)
	}

	var once sync.Once
	closeFn := func() {
		once.Do(func() {
			var notifyImmediately string
			h.mu.Lock()
			if s, ok := h.subscribers[streamID]; ok {
				wasVisible := s.visible
				convID := s.activeConvID
				mid := s.memberID
				s.closed = true
				delete(h.subscribers, streamID)
				close(s.ch)

				if wasVisible && convID != "" && mid != "" && !h.hasLiveVisibleStreamLocked(mid, convID) {
					if h.presenceGrace <= 0 || h.closed {
						notifyImmediately = convID
					} else {
						h.startGraceLocked(mid, convID)
					}
				}
			}
			h.mu.Unlock()

			if notifyImmediately != "" {
				h.publishPresenceChanged(notifyImmediately)
			}
		})
	}

	go func() {
		<-ctx.Done()
		closeFn()
	}()

	return &Subscription{
		StreamID: streamID,
		Events:   ch,
		closeFn:  closeFn,
	}
}

// CurrentID returns the ID of the latest event. Subscribing with it as
// LastEventID delivers every later event.
func (h *Hub) CurrentID() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.currentIDLocked()
}

func (h *Hub) currentIDLocked() string {
	return fmt.Sprintf("%s:%d", h.bootID, h.nextSeq)
}

func (h *Hub) replayLocked(sub *subscriber, lastEventID string) (events []Event, needResync bool, reason string) {
	boot, seqStr, ok := strings.Cut(strings.TrimSpace(lastEventID), ":")
	if !ok || boot != h.bootID {
		return nil, true, "boot_mismatch"
	}
	lastSeq, err := strconv.ParseUint(seqStr, 10, 64)
	if err != nil {
		return nil, true, "invalid_event_id"
	}
	if lastSeq > h.nextSeq {
		return nil, true, "unknown_event_id"
	}
	if lastSeq == h.nextSeq {
		return nil, false, ""
	}
	if len(h.ring) == 0 {
		return nil, true, "expired"
	}
	// If the event right after lastSeq has already been evicted, replay is incomplete.
	oldestSeq := h.ring[0].Seq
	if lastSeq+1 < oldestSeq {
		return nil, true, "expired"
	}

	for _, evt := range h.ring {
		if evt.Seq <= lastSeq {
			continue
		}
		if matchesSubscriber(sub, evt) {
			events = append(events, evt)
		}
	}
	return events, false, ""
}

func matchesSubscriber(sub *subscriber, evt Event) bool {
	if sub.opts.Mode == "final" && evt.Type == TypeAnswerDelta {
		return false
	}
	if sub.opts.Internal {
		if sub.opts.ConversationID != "" {
			return evt.ConversationID == sub.opts.ConversationID
		}
		return true
	}
	if sub.opts.Platform != "" {
		if sub.opts.ConversationID != "" && evt.ConversationID != sub.opts.ConversationID {
			return false
		}
		return len(evt.Platforms) > 0 && slices.Contains(evt.Platforms, sub.opts.Platform)
	}
	if evt.Global {
		return true
	}
	if sub.opts.ConversationID != "" && evt.ConversationID != "" && evt.ConversationID != sub.opts.ConversationID {
		return false
	}
	if len(evt.Participants) > 0 && !slices.Contains(evt.Participants, sub.memberID) {
		return false
	}
	return true
}

func discardBufferedEvents(ch chan Event) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(fmt.Sprintf("crypto/rand failed: %v", err))
	}
	return hex.EncodeToString(b)
}
