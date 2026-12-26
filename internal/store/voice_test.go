package store_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/bowmanjd/attache/internal/store"
)

func TestVoiceTaskCRUDAndSpeakerVisibility(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "attache.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	aliceConv, err := st.CreateConversation(ctx, store.CreateConversationParams{
		Owner:            "alice",
		Title:            "Alice errands",
		Origin:           "voice_delegation",
		VoiceSatelliteID: "assist_satellite.kitchen",
		Participants:     []string{"alice"},
	})
	if err != nil {
		t.Fatalf("CreateConversation alice: %v", err)
	}

	bobConv, err := st.CreateConversation(ctx, store.CreateConversationParams{
		Owner:            "bob",
		Title:            "Bob notes",
		Origin:           "voice_delegation",
		VoiceSatelliteID: "assist_satellite.office",
		Participants:     []string{"bob"},
	})
	if err != nil {
		t.Fatalf("CreateConversation bob: %v", err)
	}

	houseConv, err := st.CreateConversation(ctx, store.CreateConversationParams{
		Owner:            "household",
		Title:            "Family dinner",
		Origin:           "voice_delegation",
		VoiceSatelliteID: "assist_satellite.kitchen",
		Participants:     []string{"alice", "bob"},
	})
	if err != nil {
		t.Fatalf("CreateConversation household: %v", err)
	}

	aliceTask, err := st.CreateVoiceTask(ctx, store.CreateVoiceTaskParams{
		ConversationID: aliceConv.ID,
		SatelliteID:    "assist_satellite.kitchen",
		Status:         "running",
	})
	if err != nil {
		t.Fatalf("CreateVoiceTask alice: %v", err)
	}
	if aliceTask.ID == "" || aliceTask.Status != "running" || aliceTask.Owner != "alice" {
		t.Fatalf("unexpected aliceTask: %+v", aliceTask)
	}

	bobTask, err := st.CreateVoiceTask(ctx, store.CreateVoiceTaskParams{
		ConversationID: bobConv.ID,
		SatelliteID:    "assist_satellite.office",
		Status:         "waiting_for_model",
	})
	if err != nil {
		t.Fatalf("CreateVoiceTask bob: %v", err)
	}

	houseTask, err := st.CreateVoiceTask(ctx, store.CreateVoiceTaskParams{
		ConversationID: houseConv.ID,
		SatelliteID:    "assist_satellite.kitchen",
		Status:         "running",
	})
	if err != nil {
		t.Fatalf("CreateVoiceTask household: %v", err)
	}

	// Update aliceTask to completed with summary.
	summary := "Picked up milk and bread."
	completedAt := store.NowRFC3339()
	updated, err := st.UpdateVoiceTask(ctx, aliceTask.ID, store.UpdateVoiceTaskParams{
		Status:      "completed",
		Summary:     &summary,
		CompletedAt: &completedAt,
	})
	if err != nil {
		t.Fatalf("UpdateVoiceTask: %v", err)
	}
	if updated.Status != "completed" || updated.Summary == nil || *updated.Summary != summary || updated.CompletedAt == nil {
		t.Fatalf("unexpected updated task: %+v", updated)
	}

	// Lookup by task_id and conversation_id with visibility enforcement.
	gotByTaskID, err := st.GetVoiceTaskVisibleTo(ctx, "alice", aliceTask.ID)
	if err != nil || gotByTaskID.ID != aliceTask.ID {
		t.Fatalf("alice lookup own task_id: got=%+v err=%v", gotByTaskID, err)
	}
	gotByConvID, err := st.GetVoiceTaskVisibleTo(ctx, "alice", houseConv.ID)
	if err != nil || gotByConvID.ID != houseTask.ID {
		t.Fatalf("alice lookup household conv_id: got=%+v err=%v", gotByConvID, err)
	}
	if _, err := st.GetVoiceTaskVisibleTo(ctx, "alice", bobTask.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("alice must not see bob's task, got err=%v", err)
	}
	if _, err := st.GetVoiceTaskVisibleTo(ctx, "household", aliceTask.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("household speaker must not see alice's task, got err=%v", err)
	}
	if got, err := st.GetVoiceTaskVisibleTo(ctx, "household", houseTask.ID); err != nil || got.ID != houseTask.ID {
		t.Fatalf("household speaker should see household task: got=%+v err=%v", got, err)
	}

	// List all visible tasks: alice sees alice + household (2); household sees household only (1).
	aliceList, err := st.ListVoiceTasksVisibleTo(ctx, "alice", false, 10)
	if err != nil {
		t.Fatalf("ListVoiceTasksVisibleTo alice: %v", err)
	}
	if len(aliceList) != 2 {
		t.Fatalf("expected 2 tasks for alice, got %d: %+v", len(aliceList), aliceList)
	}
	// Active task (houseTask) should be sorted before completed task (aliceTask).
	if aliceList[0].ID != houseTask.ID || aliceList[1].ID != aliceTask.ID {
		t.Fatalf("expected active household task first, got %+v", aliceList)
	}

	// Active-only filter for alice should return only houseTask (aliceTask is completed).
	aliceActive, err := st.ListVoiceTasksVisibleTo(ctx, "alice", true, 10)
	if err != nil {
		t.Fatalf("ListVoiceTasksVisibleTo alice active: %v", err)
	}
	if len(aliceActive) != 1 || aliceActive[0].ID != houseTask.ID {
		t.Fatalf("expected 1 active task for alice, got %+v", aliceActive)
	}

	houseList, err := st.ListVoiceTasksVisibleTo(ctx, "household", false, 10)
	if err != nil {
		t.Fatalf("ListVoiceTasksVisibleTo household: %v", err)
	}
	if len(houseList) != 1 || houseList[0].ID != houseTask.ID {
		t.Fatalf("expected 1 task for household, got %+v", houseList)
	}
}

func TestVoiceBindingsCRUDRebindCascadeAndWebNotice(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "attache.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	houseConv, err := st.CreateConversation(ctx, store.CreateConversationParams{
		Owner:            "household",
		Title:            "Live voice stub",
		Origin:           "voice_live",
		VoiceSatelliteID: "assist_satellite.kitchen",
		ThinkingLevel:    "off",
		Participants:     []string{"alice", "bob"},
	})
	if err != nil {
		t.Fatalf("CreateConversation household: %v", err)
	}
	if houseConv.ThinkingLevel != "off" {
		t.Fatalf("ThinkingLevel = %q, want off", houseConv.ThinkingLevel)
	}

	aliceConv, err := st.CreateConversation(ctx, store.CreateConversationParams{
		Owner:            "alice",
		Title:            "Alice live voice",
		Origin:           "voice_live",
		VoiceSatelliteID: "assist_satellite.kitchen",
		ThinkingLevel:    "off",
		Participants:     []string{"alice"},
	})
	if err != nil {
		t.Fatalf("CreateConversation alice: %v", err)
	}

	// Upsert initial binding with is_stub = true.
	b1, err := st.UpsertVoiceBinding(ctx, store.UpsertVoiceBindingParams{
		HAConversationID: "ha-conv-1",
		SatelliteID:      "assist_satellite.kitchen",
		ConversationID:   houseConv.ID,
		IsStub:           true,
	})
	if err != nil {
		t.Fatalf("UpsertVoiceBinding: %v", err)
	}
	if b1.HAConversationID != "ha-conv-1" || b1.ConversationID != houseConv.ID || !b1.IsStub {
		t.Fatalf("unexpected binding b1: %+v", b1)
	}
	if b1.SatelliteID == nil || *b1.SatelliteID != "assist_satellite.kitchen" {
		t.Fatalf("unexpected satellite_id: %v", b1.SatelliteID)
	}

	// Lookup by ha_conversation_id and by conversation_id.
	got, err := st.GetVoiceBinding(ctx, "ha-conv-1")
	if err != nil || got.ConversationID != houseConv.ID {
		t.Fatalf("GetVoiceBinding: got=%+v err=%v", got, err)
	}
	byConv, err := st.GetVoiceBindingByConversationID(ctx, houseConv.ID)
	if err != nil || byConv.HAConversationID != "ha-conv-1" {
		t.Fatalf("GetVoiceBindingByConversationID: got=%+v err=%v", byConv, err)
	}

	// Clear stub flag.
	if err := st.SetVoiceBindingStub(ctx, "ha-conv-1", false); err != nil {
		t.Fatalf("SetVoiceBindingStub: %v", err)
	}
	got, err = st.GetVoiceBinding(ctx, "ha-conv-1")
	if err != nil || got.IsStub {
		t.Fatalf("expected IsStub=false after update, got=%+v err=%v", got, err)
	}

	// Rebind ha-conv-1 to aliceConv.
	b2, err := st.UpsertVoiceBinding(ctx, store.UpsertVoiceBindingParams{
		HAConversationID: "ha-conv-1",
		SatelliteID:      "assist_satellite.kitchen",
		ConversationID:   aliceConv.ID,
		IsStub:           false,
	})
	if err != nil {
		t.Fatalf("UpsertVoiceBinding rebind: %v", err)
	}
	if b2.ConversationID != aliceConv.ID || b2.IsStub {
		t.Fatalf("unexpected rebound binding: %+v", b2)
	}
	if _, err := st.GetVoiceBindingByConversationID(ctx, houseConv.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("old houseConv should no longer be bound, got err=%v", err)
	}

	// First-web-message channel notice is consumed exactly once per Conversation.
	first, err := st.ConsumeVoiceWebNotice(ctx, aliceConv.ID)
	if err != nil || !first {
		t.Fatalf("first ConsumeVoiceWebNotice = (%v, %v), want (true, nil)", first, err)
	}
	second, err := st.ConsumeVoiceWebNotice(ctx, aliceConv.ID)
	if err != nil || second {
		t.Fatalf("second ConsumeVoiceWebNotice = (%v, %v), want (false, nil)", second, err)
	}

	// Deleting aliceConv cascades to voice_bindings and cleans up the web notice key.
	if err := st.DeleteConversation(ctx, aliceConv.ID); err != nil {
		t.Fatalf("DeleteConversation alice: %v", err)
	}
	if _, err := st.GetVoiceBinding(ctx, "ha-conv-1"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected voice_binding to cascade delete, got err=%v", err)
	}
}
