package events_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/bowmanjd/attache/internal/events"
)

func TestHubPublishesBootPrefixedMonotonicIDsAndReplays(t *testing.T) {
	hub := events.NewHub(10)

	e1 := hub.Publish(events.Event{
		Type:           events.TypeMessageCreated,
		ConversationID: "conv_1",
		Participants:   []string{"alice"},
		Data:           map[string]any{"body": "one"},
	})
	e2 := hub.Publish(events.Event{
		Type:           events.TypeAnswerDelta,
		ConversationID: "conv_1",
		Participants:   []string{"alice"},
		Data:           map[string]any{"delta": "hel"},
	})
	e3 := hub.Publish(events.Event{
		Type:           events.TypeMessageCompleted,
		ConversationID: "conv_1",
		Participants:   []string{"alice"},
		Data:           map[string]any{"body": "hello"},
	})

	if !strings.HasPrefix(e1.ID, hub.BootID()+":") {
		t.Fatalf("event ID %q missing boot prefix %q", e1.ID, hub.BootID())
	}
	if e1.ID == e2.ID || e2.ID == e3.ID {
		t.Fatalf("expected unique monotonic IDs, got %q %q %q", e1.ID, e2.ID, e3.ID)
	}

	// Reconnect from e1.ID should replay e2 and e3.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sub := hub.Subscribe(ctx, "alice", events.SubscribeOptions{
		LastEventID: e1.ID,
	})
	defer sub.Close()

	got1 := recvEvent(t, sub.Events)
	got2 := recvEvent(t, sub.Events)
	if got1.ID != e2.ID || got2.ID != e3.ID {
		t.Fatalf("replay got [%s, %s], want [%s, %s]", got1.ID, got2.ID, e2.ID, e3.ID)
	}

	// Mode "final" suppresses answer_delta during replay and live delivery.
	subFinal := hub.Subscribe(ctx, "alice", events.SubscribeOptions{
		LastEventID: e1.ID,
		Mode:        "final",
	})
	defer subFinal.Close()

	gotFinal := recvEvent(t, subFinal.Events)
	if gotFinal.Type != events.TypeMessageCompleted {
		t.Fatalf("final mode got %q, want %q", gotFinal.Type, events.TypeMessageCompleted)
	}
}

func TestHubEmitsResyncWhenLastEventIDExpiredOrStaleBoot(t *testing.T) {
	hub := events.NewHub(3)
	first := hub.Publish(events.Event{Type: events.TypeMessageCreated, ConversationID: "c1", Participants: []string{"alice"}})
	for range 5 {
		hub.Publish(events.Event{Type: events.TypeMessageCreated, ConversationID: "c1", Participants: []string{"alice"}})
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Evicted event ID triggers resync.
	subExpired := hub.Subscribe(ctx, "alice", events.SubscribeOptions{LastEventID: first.ID})
	defer subExpired.Close()
	got := recvEvent(t, subExpired.Events)
	if got.Type != events.TypeResync {
		t.Fatalf("expired Last-Event-ID emitted %q, want %q", got.Type, events.TypeResync)
	}

	// Previous server boot ID triggers resync.
	subOldBoot := hub.Subscribe(ctx, "alice", events.SubscribeOptions{LastEventID: "oldboot:1"})
	defer subOldBoot.Close()
	gotOld := recvEvent(t, subOldBoot.Events)
	if gotOld.Type != events.TypeResync {
		t.Fatalf("old boot Last-Event-ID emitted %q, want %q", gotOld.Type, events.TypeResync)
	}
}

func TestHubScopesEventsByParticipantAndConversation(t *testing.T) {
	hub := events.NewHub(16)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	subBob := hub.Subscribe(ctx, "bob", events.SubscribeOptions{})
	defer subBob.Close()

	subAliceConv2 := hub.Subscribe(ctx, "alice", events.SubscribeOptions{ConversationID: "conv_2"})
	defer subAliceConv2.Close()

	hub.Publish(events.Event{Type: events.TypeMessageCreated, ConversationID: "conv_1", Participants: []string{"alice"}})
	want := hub.Publish(events.Event{Type: events.TypeMessageCreated, ConversationID: "conv_2", Participants: []string{"alice", "bob"}})

	gotBob := recvEvent(t, subBob.Events)
	if gotBob.ID != want.ID {
		t.Fatalf("bob got %q, want %q", gotBob.ID, want.ID)
	}
	gotAlice := recvEvent(t, subAliceConv2.Events)
	if gotAlice.ID != want.ID {
		t.Fatalf("alice(conv_2) got %q, want %q", gotAlice.ID, want.ID)
	}
}

func TestHubUpdatePresenceBindsPushSubscriptionID(t *testing.T) {
	hub := events.NewHub(16)
	defer hub.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sub := hub.Subscribe(ctx, "alice", events.SubscribeOptions{
		PresenceConversationID: "conv_1",
		Visible:                true,
	})
	defer sub.Close()

	if got := hub.ActivePushSubscriptions("alice", "conv_1"); len(got) != 0 {
		t.Fatalf("initial ActivePushSubscriptions = %v, want empty", got)
	}

	subID := "push_laptop_1"
	if err := hub.UpdatePresenceWithPush(sub.StreamID, "alice", "conv_1", true, &subID); err != nil {
		t.Fatalf("UpdatePresenceWithPush error = %v", err)
	}
	got := hub.ActivePushSubscriptions("alice", "conv_1")
	if len(got) != 1 || got[0] != "push_laptop_1" {
		t.Fatalf("ActivePushSubscriptions = %v, want [push_laptop_1]", got)
	}

	// Updating visibility without passing push_subscription_id preserves the bound ID.
	if err := hub.UpdatePresence(sub.StreamID, "alice", "conv_1", false); err != nil {
		t.Fatal(err)
	}
	if got := hub.ActivePushSubscriptions("alice", "conv_1"); len(got) != 0 {
		t.Fatalf("hidden tab ActivePushSubscriptions = %v, want empty", got)
	}
	if err := hub.UpdatePresence(sub.StreamID, "alice", "conv_1", true); err != nil {
		t.Fatal(err)
	}
	got = hub.ActivePushSubscriptions("alice", "conv_1")
	if len(got) != 1 || got[0] != "push_laptop_1" {
		t.Fatalf("re-visible tab ActivePushSubscriptions = %v, want [push_laptop_1]", got)
	}
}

func recvEvent(t *testing.T, ch <-chan events.Event) events.Event {
	t.Helper()
	select {
	case e := <-ch:
		return e
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for event")
		return events.Event{}
	}
}
