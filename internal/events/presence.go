package events

import (
	"slices"
	"strings"
	"time"
)

func (h *Hub) SetPresenceGrace(d time.Duration) {
	h.mu.Lock()
	h.presenceGrace = d
	h.mu.Unlock()
}

func (h *Hub) SetParticipantsLookup(fn func(conversationID string) []string) {
	h.mu.Lock()
	h.participantsLookup = fn
	h.mu.Unlock()
}

func (h *Hub) Close() {
	h.mu.Lock()
	h.closed = true
	for k, timer := range h.graceTimers {
		timer.Stop()
		delete(h.graceTimers, k)
	}
	h.mu.Unlock()
}

// UpdatePresence updates the visible Conversation of an active SSE stream without reconnecting it.
func (h *Hub) UpdatePresence(streamID, memberID, conversationID string, visible bool) error {
	return h.UpdatePresenceWithPush(streamID, memberID, conversationID, visible, nil)
}

// UpdatePresenceWithPush updates the visible Conversation and optionally binds
// or updates the device push_subscription_id of an active SSE stream.
func (h *Hub) UpdatePresenceWithPush(streamID, memberID, conversationID string, visible bool, pushSubscriptionID *string) error {
	streamID = strings.TrimSpace(streamID)
	convID := strings.TrimSpace(conversationID)

	var notifyConvs []string

	h.mu.Lock()
	sub, ok := h.subscribers[streamID]
	if !ok || sub.closed || sub.memberID != memberID {
		h.mu.Unlock()
		return ErrStreamNotFound
	}

	if pushSubscriptionID != nil {
		sub.pushSubscriptionID = strings.TrimSpace(*pushSubscriptionID)
	}

	oldConv := sub.activeConvID
	var prevOld, prevNew []string
	if oldConv != "" {
		prevOld = h.presentMembersLocked(oldConv)
	}
	if convID != "" && convID != oldConv {
		prevNew = h.presentMembersLocked(convID)
	}

	sub.activeConvID = convID
	sub.visible = visible && convID != ""

	// Explicit visibility or navigation changes take effect immediately (no disconnect grace).
	if oldConv != "" && (oldConv != convID || !sub.visible) {
		h.cancelGraceLocked(memberID, oldConv)
	}
	if sub.visible && convID != "" {
		h.cancelGraceLocked(memberID, convID)
	}

	if oldConv != "" {
		afterOld := h.presentMembersLocked(oldConv)
		if !slices.Equal(prevOld, afterOld) {
			notifyConvs = append(notifyConvs, oldConv)
		}
	}
	if convID != "" && convID != oldConv {
		afterNew := h.presentMembersLocked(convID)
		if !slices.Equal(prevNew, afterNew) {
			notifyConvs = append(notifyConvs, convID)
		}
	}
	h.mu.Unlock()

	for _, id := range notifyConvs {
		h.publishPresenceChanged(id)
	}
	return nil
}

// PresentMembers returns the sorted list of Members currently viewing conversationID
// visibly, including Members within the disconnect grace window.
func (h *Hub) PresentMembers(conversationID string) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.presentMembersLocked(conversationID)
}

// IsStreamVisible reports whether the given SSE stream is currently visible on conversationID.
func (h *Hub) IsStreamVisible(streamID, conversationID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	sub, ok := h.subscribers[streamID]
	if !ok || sub.closed {
		return false
	}
	return sub.visible && sub.activeConvID == conversationID
}

// ActivePushSubscriptions returns the sorted push_subscription_ids for live visible tabs
// of memberID viewing conversationID (excluding disconnected grace entries).
func (h *Hub) ActivePushSubscriptions(memberID, conversationID string) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	seen := make(map[string]struct{})
	var out []string
	for _, sub := range h.subscribers {
		if sub.closed || !sub.visible || sub.memberID != memberID || sub.activeConvID != conversationID {
			continue
		}
		if sub.pushSubscriptionID == "" {
			continue
		}
		if _, dup := seen[sub.pushSubscriptionID]; !dup {
			seen[sub.pushSubscriptionID] = struct{}{}
			out = append(out, sub.pushSubscriptionID)
		}
	}
	slices.Sort(out)
	return out
}

func (h *Hub) presentMembersLocked(conversationID string) []string {
	if conversationID == "" {
		return nil
	}
	seen := make(map[string]struct{})
	for _, sub := range h.subscribers {
		if !sub.closed && sub.visible && sub.activeConvID == conversationID && sub.memberID != "" {
			seen[sub.memberID] = struct{}{}
		}
	}
	for k := range h.graceTimers {
		if k.conversationID == conversationID {
			seen[k.memberID] = struct{}{}
		}
	}
	if len(seen) == 0 {
		return []string{}
	}
	out := make([]string, 0, len(seen))
	for m := range seen {
		out = append(out, m)
	}
	slices.Sort(out)
	return out
}

func (h *Hub) hasLiveVisibleStreamLocked(memberID, conversationID string) bool {
	for _, sub := range h.subscribers {
		if !sub.closed && sub.visible && sub.memberID == memberID && sub.activeConvID == conversationID {
			return true
		}
	}
	return false
}

func (h *Hub) cancelGraceLocked(memberID, conversationID string) {
	key := presenceKey{memberID: memberID, conversationID: conversationID}
	if timer, ok := h.graceTimers[key]; ok {
		timer.Stop()
		delete(h.graceTimers, key)
	}
}

func (h *Hub) startGraceLocked(memberID, conversationID string) {
	key := presenceKey{memberID: memberID, conversationID: conversationID}
	if prev, ok := h.graceTimers[key]; ok {
		prev.Stop()
	}
	var timer *time.Timer
	timer = time.AfterFunc(h.presenceGrace, func() {
		h.mu.Lock()
		if h.closed || h.graceTimers[key] != timer {
			h.mu.Unlock()
			return
		}
		delete(h.graceTimers, key)
		stillPresent := h.hasLiveVisibleStreamLocked(memberID, conversationID)
		h.mu.Unlock()

		if !stillPresent {
			h.publishPresenceChanged(conversationID)
		}
	})
	h.graceTimers[key] = timer
}

func (h *Hub) publishPresenceChanged(conversationID string) {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	lookup := h.participantsLookup
	members := h.presentMembersLocked(conversationID)
	h.mu.Unlock()

	var participants []string
	if lookup != nil {
		participants = lookup(conversationID)
	}
	h.Publish(Event{
		Type:           TypePresenceChanged,
		ConversationID: conversationID,
		Participants:   participants,
		Data: map[string]any{
			"conversation_id": conversationID,
			"members":         members,
		},
	})
}
