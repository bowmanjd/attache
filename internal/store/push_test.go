package store_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/bowmanjd/attache/internal/store"
)

func TestGatewayStatePersistence(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "attache.db")

	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}

	if _, ok, err := st.GetGatewayState(ctx, "vapid_public_key"); err != nil {
		t.Fatalf("GetGatewayState missing error = %v", err)
	} else if ok {
		t.Fatal("expected vapid_public_key to be absent initially")
	}

	if err := st.SetGatewayState(ctx, "vapid_public_key", "pub-123"); err != nil {
		t.Fatalf("SetGatewayState() error = %v", err)
	}
	if err := st.SetGatewayState(ctx, "vapid_private_key", "priv-456"); err != nil {
		t.Fatalf("SetGatewayState() error = %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	reopened, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("reopen store error = %v", err)
	}
	defer reopened.Close()

	pub, ok, err := reopened.GetGatewayState(ctx, "vapid_public_key")
	if err != nil || !ok || pub != "pub-123" {
		t.Fatalf("GetGatewayState(vapid_public_key) = (%q, %v, %v), want (pub-123, true, nil)", pub, ok, err)
	}
	priv, ok, err := reopened.GetGatewayState(ctx, "vapid_private_key")
	if err != nil || !ok || priv != "priv-456" {
		t.Fatalf("GetGatewayState(vapid_private_key) = (%q, %v, %v), want (priv-456, true, nil)", priv, ok, err)
	}
}

func TestPushSubscriptionsCRUDAndOwnership(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "attache.db"))
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer st.Close()

	sub1, err := st.UpsertPushSubscription(ctx, store.UpsertPushSubscriptionParams{
		MemberID: "alice",
		Label:    "Alice Phone",
		Endpoint: "https://push.example/device-1",
		P256DH:   "p256dh-1",
		Auth:     "auth-1",
	})
	if err != nil {
		t.Fatalf("UpsertPushSubscription(sub1) error = %v", err)
	}
	if sub1.ID == "" || sub1.Label != "Alice Phone" {
		t.Fatalf("unexpected sub1: %+v", sub1)
	}

	// Re-registering the same endpoint for the same Member updates keys/label and preserves ID.
	sub1Updated, err := st.UpsertPushSubscription(ctx, store.UpsertPushSubscriptionParams{
		MemberID: "alice",
		Label:    "Alice Pixel",
		Endpoint: "https://push.example/device-1",
		P256DH:   "p256dh-1b",
		Auth:     "auth-1b",
	})
	if err != nil {
		t.Fatalf("UpsertPushSubscription(update) error = %v", err)
	}
	if sub1Updated.ID != sub1.ID || sub1Updated.Label != "Alice Pixel" || sub1Updated.P256DH != "p256dh-1b" {
		t.Fatalf("expected preserved ID and updated fields, got %+v", sub1Updated)
	}

	sub2, err := st.UpsertPushSubscription(ctx, store.UpsertPushSubscriptionParams{
		MemberID: "alice",
		Label:    "Alice Laptop",
		Endpoint: "https://push.example/device-2",
		P256DH:   "p256dh-2",
		Auth:     "auth-2",
	})
	if err != nil {
		t.Fatalf("UpsertPushSubscription(sub2) error = %v", err)
	}

	// Re-registering an endpoint under a different Member transfers the endpoint with a fresh ID.
	bobSub, err := st.UpsertPushSubscription(ctx, store.UpsertPushSubscriptionParams{
		MemberID: "bob",
		Label:    "Shared Desktop",
		Endpoint: "https://push.example/device-2",
		P256DH:   "p256dh-bob",
		Auth:     "auth-bob",
	})
	if err != nil {
		t.Fatalf("UpsertPushSubscription(bob transfer) error = %v", err)
	}
	if bobSub.ID == sub2.ID {
		t.Fatalf("expected fresh subscription ID when endpoint changes owner, got same %q", bobSub.ID)
	}

	aliceSubs, err := st.ListPushSubscriptions(ctx, "alice")
	if err != nil {
		t.Fatalf("ListPushSubscriptions(alice) error = %v", err)
	}
	if len(aliceSubs) != 1 || aliceSubs[0].ID != sub1.ID {
		t.Fatalf("aliceSubs = %+v, want only sub1", aliceSubs)
	}

	// Bob cannot delete Alice's subscription.
	if err := st.DeletePushSubscriptionForMember(ctx, sub1.ID, "bob"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("DeletePushSubscriptionForMember(bob on alice) = %v, want ErrNotFound", err)
	}

	// Alice deletes her own subscription.
	if err := st.DeletePushSubscriptionForMember(ctx, sub1.ID, "alice"); err != nil {
		t.Fatalf("DeletePushSubscriptionForMember(alice) error = %v", err)
	}
	aliceSubs, err = st.ListPushSubscriptions(ctx, "alice")
	if err != nil {
		t.Fatalf("ListPushSubscriptions after delete error = %v", err)
	}
	if len(aliceSubs) != 0 {
		t.Fatalf("expected 0 alice subscriptions after delete, got %d", len(aliceSubs))
	}

	// System cleanup deletes by ID directly (used for 410/404 responses).
	if err := st.DeletePushSubscriptionByID(ctx, bobSub.ID); err != nil {
		t.Fatalf("DeletePushSubscriptionByID error = %v", err)
	}
	bobSubs, err := st.ListPushSubscriptions(ctx, "bob")
	if err != nil {
		t.Fatalf("ListPushSubscriptions(bob) error = %v", err)
	}
	if len(bobSubs) != 0 {
		t.Fatalf("expected 0 bob subscriptions after DeletePushSubscriptionByID, got %d", len(bobSubs))
	}
}

func TestParticipantMuteIsolationAndUnreadPreservation(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "attache.db"))
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer st.Close()

	conv, err := st.CreateConversation(ctx, store.CreateConversationParams{
		Owner:        "alice",
		Title:        "Family Trip",
		Origin:       "web",
		Participants: []string{"alice", "bob"},
	})
	if err != nil {
		t.Fatalf("CreateConversation error = %v", err)
	}

	// Bob posts a message so Alice has 1 unread message.
	if _, err := st.CreateMessage(ctx, store.CreateMessageParams{
		ConversationID:    conv.ID,
		SenderKind:        "member",
		SenderID:          "bob",
		SenderDisplayName: "Bob",
		BodyMarkdown:      "Where should we go?",
		SentToAgent:       false,
	}); err != nil {
		t.Fatalf("CreateMessage error = %v", err)
	}

	// Mute for Alice only.
	if err := st.SetParticipantMuted(ctx, conv.ID, "alice", true); err != nil {
		t.Fatalf("SetParticipantMuted(alice, true) error = %v", err)
	}
	aliceMuted, err := st.IsParticipantMuted(ctx, conv.ID, "alice")
	if err != nil || !aliceMuted {
		t.Fatalf("IsParticipantMuted(alice) = (%v, %v), want (true, nil)", aliceMuted, err)
	}
	bobMuted, err := st.IsParticipantMuted(ctx, conv.ID, "bob")
	if err != nil || bobMuted {
		t.Fatalf("IsParticipantMuted(bob) = (%v, %v), want (false, nil)", bobMuted, err)
	}
	// Non-participant returns ErrNotFound.
	if err := st.SetParticipantMuted(ctx, conv.ID, "carol", true); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("SetParticipantMuted(carol) = %v, want ErrNotFound", err)
	}

	// Muting does not affect Alice's unread count and is visible in ListConversations.
	aliceConvs, err := st.ListConversations(ctx, "alice", store.ConversationListOptions{})
	if err != nil || len(aliceConvs) != 1 {
		t.Fatalf("ListConversations(alice) = (%+v, %v)", aliceConvs, err)
	}
	if !aliceConvs[0].Muted || aliceConvs[0].UnreadCount != 1 {
		t.Fatalf("alice conv muted=%v unread=%d, want muted=true unread=1", aliceConvs[0].Muted, aliceConvs[0].UnreadCount)
	}

	bobConvs, err := st.ListConversations(ctx, "bob", store.ConversationListOptions{})
	if err != nil || len(bobConvs) != 1 {
		t.Fatalf("ListConversations(bob) = (%+v, %v)", bobConvs, err)
	}
	if bobConvs[0].Muted {
		t.Fatalf("bob conv muted=%v, want false", bobConvs[0].Muted)
	}
}
