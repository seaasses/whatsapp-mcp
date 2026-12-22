package main

import (
	"context"
	"testing"
	"time"

	waProto "go.mau.fi/whatsmeow/binary/proto"
	waHistory "go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

func TestSyncStatusDistinguishesConnectionFromDeliveryAndStorage(t *testing.T) {
	var tracker syncTracker
	tracker.observe(&events.OfflineSyncPreview{Total: 15})
	tracker.startHistoryBatch(nil)
	tracker.observe(&events.OfflineSyncCompleted{Count: 15})

	status := tracker.snapshot(true, true)
	if status["connection"] != "connected" || status["offline_sync"] != "delivered" ||
		status["history_batches_in_progress"] != 1 || status["history_import"] != "processing" ||
		status["history_completeness"] != "unverified" {
		t.Fatalf("completed offline delivery hid writes in progress: %v", status)
	}
	tracker.finishHistoryBatch(nil, true)
	tracker.observe(&events.KeepAliveTimeout{LastSuccess: time.Now().Add(-time.Minute)})
	status = tracker.snapshot(true, true)
	if status["connection"] != "unresponsive" || status["history_batches_in_progress"] != 0 ||
		status["last_storage_error_at"] == nil || status["history_import"] != "no_active_batch_observed" ||
		status["history_completeness"] != "unverified" {
		t.Fatalf("missed keepalive or storage failure: %v", status)
	}
	tracker.observe(&events.KeepAliveRestored{})
	if status := tracker.snapshot(true, true); status["connection"] != "connected" {
		t.Fatalf("connection did not recover: %v", status)
	}
	tracker.observe(&events.Disconnected{})
	if status := tracker.snapshot(true, true); status["offline_sync"] != "unknown" {
		t.Fatalf("reconnection reused the previous offline sync state: %v", status)
	}
}

func TestSyncFollowUpAsksOnlyWhenDisconnectedAndIdle(t *testing.T) {
	manager := newReconnectManager(t.Context(), func(ctx context.Context, _ accountConfig, _ *reconnectAttempt) error {
		<-ctx.Done()
		return ctx.Err()
	})
	defer manager.close()
	accounts := &accounts{connections: manager}
	config := accountConfig{id: "id", alias: "pessoal"}
	healthy := object{"connection": "connected", "offline_sync": "receiving"}
	accounts.addSyncFollowUp(config, healthy)
	if healthy["next_action"] != nil {
		t.Fatalf("sync still receiving should not ask to reconnect: %v", healthy)
	}
	offline := object{"connection": "disconnected", "logged_out": true}
	accounts.addSyncFollowUp(config, offline)
	action := offline["next_action"].(object)
	if action["type"] != "ask_to_reconnect" || action["reason"] != "pairing_required" {
		t.Fatalf("should ask the user about pairing again: %v", action)
	}
	started, err := manager.request(config, "start", "", false)
	if err != nil {
		t.Fatal(err)
	}
	accounts.addSyncFollowUp(config, offline)
	action = offline["next_action"].(object)
	if action["type"] != "check_reconnect_status" || action["attempt_id"] != started["attempt_id"] {
		t.Fatalf("should check the existing attempt: %v", action)
	}
}

func TestHistoryAnnouncementsRemainSeparateFromOfflineDelivery(t *testing.T) {
	var tracker syncTracker
	notification := &waProto.HistorySyncNotification{FileSHA256: []byte("test")}
	tracker.announcedHistoryBatch(notification)
	tracker.observe(&events.OfflineSyncCompleted{})
	status := tracker.snapshot(true, true)
	if status["history_import"] != "awaiting_batches" || status["history_batches_waiting"] != 1 ||
		status["offline_sync"] != "delivered" || status["history_completeness"] != "unverified" {
		t.Fatalf("offline delivery hid an announced history batch: %v", status)
	}
	key, _ := historyBatchKey(notification)
	tracker.historyBatches[key] = observedHistoryBatch{seenAt: time.Now().Add(-3 * time.Minute)}
	status = tracker.snapshot(true, true)
	if status["history_import"] != "unconfirmed_batches" || status["history_batches_unconfirmed"] != 1 {
		t.Fatalf("the pending batch should be reported as unconfirmed: %v", status)
	}
	tracker.startHistoryBatch(notification)
	tracker.announcedHistoryBatch(notification)
	status = tracker.snapshot(true, true)
	if status["history_import"] != "processing" || status["history_batches_unconfirmed"] != 0 ||
		status["history_batches_waiting"] != 0 {
		t.Fatalf("late or repeated announcement should not reopen a downloaded batch: %v", status)
	}
	tracker.finishHistoryBatch(nil, false)
	status = tracker.snapshot(true, true)
	if status["history_import"] != "no_active_batch_observed" || status["history_completeness"] != "unverified" {
		t.Fatalf("batch completion must not imply complete history: %v", status)
	}
}

func TestFreshPairingWaitsForHistoryEvenAfterEmptyOfflineDelivery(t *testing.T) {
	tracker := &syncTracker{initialHistoryAt: time.Now()}
	tracker.observe(&events.OfflineSyncCompleted{Count: 0})
	status := tracker.snapshot(true, true)
	if status["sync_state"] != "in_progress" || status["history_import"] != "awaiting_initial_history" {
		t.Fatalf("empty offline delivery prematurely ended initial sync: %v", status)
	}
	tracker.initialHistoryAt = time.Now().Add(-3 * time.Minute)
	status = tracker.snapshot(true, true)
	if status["sync_state"] != "unconfirmed" {
		t.Fatalf("silence was treated as completion: %v", status)
	}
}

func TestFullStreamRequiresStoredChunksThroughWhatsAppCompletionMarker(t *testing.T) {
	var tracker syncTracker
	tracker.observe(&events.OfflineSyncCompleted{})
	batch := func(order, progress uint32, failed bool) {
		tracker.startHistoryBatch(nil)
		tracker.finishHistoryBatch(&waHistory.HistorySync{
			SyncType: waHistory.HistorySync_FULL.Enum(), ChunkOrder: proto.Uint32(order), Progress: proto.Uint32(progress),
		}, failed)
	}
	batch(0, 20, false)
	batch(2, 100, false)
	if status := tracker.snapshot(true, true); status["sync_state"] != "in_progress" {
		t.Fatalf("100 percent progress hid a missing chunk: %v", status)
	}
	tracker.lastHistoryBatchAt = time.Now().Add(-3 * time.Minute)
	if status := tracker.snapshot(true, true); status["sync_state"] != "unconfirmed" {
		t.Fatalf("silence did not leave the missing chunk unconfirmed: %v", status)
	}
	batch(1, 60, false)
	status := tracker.snapshot(true, true)
	if status["sync_state"] != "observed_import_complete" || status["history_completeness"] != "unverified" {
		t.Fatalf("observed completion was not distinguished from history completeness: %v", status)
	}
	// A new full stream starts and prevents the preceding completion from being reused.
	batch(0, 10, false)
	batch(1, 100, true)
	if status := tracker.snapshot(true, true); status["sync_state"] == "observed_import_complete" {
		t.Fatalf("a failed batch was treated as complete: %v", status)
	}
}
