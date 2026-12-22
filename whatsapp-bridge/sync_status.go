package main

import (
	"crypto/sha256"
	"database/sql"
	"fmt"
	"sync"
	"time"

	waProto "go.mau.fi/whatsmeow/binary/proto"
	waHistory "go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/types/events"
)

// The tracker records what this linked device has observed in this process.
type observedHistoryBatch struct {
	seenAt   time.Time
	received bool
}

const historyBatchWait = 2 * time.Minute

// Match the announced payload to the download event without exposing a media
// URL or retaining the history payload in the status tracker.
func historyBatchKey(notification *waProto.HistorySyncNotification) ([32]byte, bool) {
	if notification == nil {
		return [32]byte{}, false
	}
	if hash := notification.GetFileSHA256(); len(hash) > 0 {
		return sha256.Sum256(hash), true
	}
	if payload := notification.GetInitialHistBootstrapInlinePayload(); len(payload) > 0 {
		return sha256.Sum256(payload), true
	}
	if path := notification.GetDirectPath(); path != "" {
		return sha256.Sum256([]byte(path)), true
	}
	return [32]byte{}, false
}

// Progress applies to an individual stream, not to the phone's whole history.
type fullHistoryImport struct {
	chunks   map[uint32]bool
	last     *uint32
	progress *uint32
}

func (h *fullHistoryImport) observe(data *waHistory.HistorySync, stored bool) {
	if data.GetSyncType() != waHistory.HistorySync_FULL || data.ChunkOrder == nil || data.Progress == nil {
		return
	}
	chunk, progress := data.GetChunkOrder(), data.GetProgress()
	_, sawStart := h.chunks[0]
	if h.chunks == nil || (chunk == 0 && sawStart) {
		h.chunks, h.last, h.progress = map[uint32]bool{}, nil, nil
	}
	h.chunks[chunk] = stored
	if h.progress == nil || progress > *h.progress {
		h.progress = &progress
	}
	if progress == 100 {
		h.last = &chunk
	}
}

func (h *fullHistoryImport) complete() bool {
	if h.last == nil || uint64(len(h.chunks)) < uint64(*h.last)+1 {
		return false
	}
	// Require the explicit beginning and every chunk through the 100% marker.
	for i := uint64(0); i <= uint64(*h.last); i++ {
		if !h.chunks[uint32(i)] {
			return false
		}
	}
	return true
}

type syncTracker struct {
	loggedOut          bool
	recoveryBlocked    string
	awaitingLogin      bool
	mu                 sync.Mutex
	offlinePhase       string
	offlineEvents      int
	offlineCompletedAt time.Time
	historyInProgress  int
	historyBatches     map[[32]byte]observedHistoryBatch
	lastHistoryBatchAt time.Time
	initialHistoryAt   time.Time
	fullHistory        fullHistoryImport
	keepaliveTimedOut  bool
	lastKeepaliveOK    time.Time
	lastMessageEventAt time.Time
	lastStorageErrorAt time.Time
	pendingWrites      map[messageKey]bool
}

// IsLoggedIn can still reflect the previous socket until authentication.
// The caller holds s.mu.
func (s *syncTracker) clearConnection() {
	s.awaitingLogin = true
	s.offlinePhase = ""
	s.offlineEvents = 0
	s.offlineCompletedAt = time.Time{}
	s.keepaliveTimedOut = false
	s.lastKeepaliveOK = time.Time{}
	s.fullHistory = fullHistoryImport{}
}

func (s *syncTracker) beginLogin(automatic bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loggedOut || (automatic && s.recoveryBlocked != "") {
		return false
	}
	s.clearConnection()
	s.recoveryBlocked = ""
	return true
}

func (s *syncTracker) observe(event any) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, loggedOut := event.(*events.LoggedOut); loggedOut {
		s.loggedOut = true
	}
	switch event := event.(type) {
	case *events.Connected:
		s.awaitingLogin = false
		s.recoveryBlocked = ""
		s.keepaliveTimedOut = false
	case *events.Disconnected, events.PermanentDisconnect:
		if reason, ok := event.(events.PermanentDisconnect); ok && !s.loggedOut {
			s.recoveryBlocked = reason.PermanentDisconnectDescription()
		}
		s.clearConnection()
	case *events.OfflineSyncPreview:
		s.awaitingLogin = false
		s.offlinePhase = "receiving"
		s.offlineEvents = event.Total
		s.offlineCompletedAt = time.Time{}
	case *events.OfflineSyncCompleted:
		s.awaitingLogin = false
		s.offlinePhase = "delivered"
		s.offlineEvents = event.Count
		s.offlineCompletedAt = time.Now()
	case *events.KeepAliveTimeout:
		s.keepaliveTimedOut = true
		s.lastKeepaliveOK = event.LastSuccess
	case *events.KeepAliveRestored:
		s.keepaliveTimedOut = false
		s.lastKeepaliveOK = time.Now()
	}
}

func (s *syncTracker) recordWrite(key messageKey, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil {
		delete(s.pendingWrites, key)
		return
	}
	if s.pendingWrites == nil {
		s.pendingWrites = map[messageKey]bool{}
	}
	s.pendingWrites[key] = true
	s.lastStorageErrorAt = time.Now()
}

func (s *syncTracker) messageProcessed(key messageKey, err error) {
	s.recordWrite(key, err)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil {
		s.lastMessageEventAt = time.Now()
	}
}

func (s *syncTracker) announcedHistoryBatch(notification *waProto.HistorySyncNotification) {
	key, ok := historyBatchKey(notification)
	if !ok {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.historyBatches == nil {
		s.historyBatches = map[[32]byte]observedHistoryBatch{}
	}
	// A small download can be delivered by Whatsmeow before its announcement
	// reaches our message handler. Keep the received entry in that case.
	if _, exists := s.historyBatches[key]; !exists {
		s.historyBatches[key] = observedHistoryBatch{seenAt: time.Now()}
	}
}

func (s *syncTracker) startHistoryBatch(notification *waProto.HistorySyncNotification) {
	key, ok := historyBatchKey(notification)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.historyInProgress++
	if ok {
		if s.historyBatches == nil {
			s.historyBatches = map[[32]byte]observedHistoryBatch{}
		}
		s.historyBatches[key] = observedHistoryBatch{seenAt: time.Now(), received: true}
	}
}

func (s *syncTracker) finishHistoryBatch(data *waHistory.HistorySync, hadStorageError bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.historyInProgress--
	s.lastHistoryBatchAt = time.Now()
	if data != nil {
		s.fullHistory.observe(data, !hadStorageError)
	}
	if hadStorageError {
		s.lastStorageErrorAt = s.lastHistoryBatchAt
	}
}

func statusTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UTC()
}

type linkState struct {
	connection   string
	offline      string
	loggedOut    bool
	needsPairing bool
	blocked      string
	lastOK       time.Time
}

// Caller holds the tracker's mutex.
func (s *syncTracker) linkState(connected, authenticated bool) linkState {
	connection := "connected"
	switch {
	case s.loggedOut || !connected:
		connection = "disconnected"
	case !authenticated || s.awaitingLogin:
		connection = "authenticating"
	case s.keepaliveTimedOut:
		connection = "unresponsive"
	}

	offlinePhase := s.offlinePhase
	if offlinePhase == "" || !connected || !authenticated {
		offlinePhase = "unknown"
	}
	return linkState{connection: connection, offline: offlinePhase, loggedOut: s.loggedOut, blocked: s.recoveryBlocked, lastOK: s.lastKeepaliveOK.UTC()}
}

func (s *syncTracker) snapshot(connected, authenticated bool) object {
	s.mu.Lock()
	defer s.mu.Unlock()

	link := s.linkState(connected, authenticated)
	connection, offlinePhase := link.connection, link.offline
	var offlineCount, offlineCompleted any
	if offlinePhase != "unknown" {
		offlineCount = s.offlineEvents
		offlineCompleted = statusTime(s.offlineCompletedAt)
	}
	waiting, unconfirmed := 0, 0
	now := time.Now()
	for key, batch := range s.historyBatches {
		switch {
		case batch.received:
			if now.Sub(batch.seenAt) > 2*historyBatchWait {
				delete(s.historyBatches, key)
			}
		case now.Sub(batch.seenAt) < historyBatchWait:
			waiting++
		default:
			unconfirmed++
			// This timeout reports uncertainty. It does not mean the server has
			// failed the download, and a later delivery resolves it normally.
		}
	}
	historyImport := "no_active_batch_observed"
	switch {
	case s.historyInProgress > 0:
		historyImport = "processing"
	case waiting > 0:
		historyImport = "awaiting_batches"
	case unconfirmed > 0:
		historyImport = "unconfirmed_batches"
	case s.fullHistory.complete():
		historyImport = "observed_full_stream_imported"
	case s.fullHistory.progress != nil && now.Sub(s.lastHistoryBatchAt) < historyBatchWait:
		historyImport = "awaiting_batches"
	case !s.initialHistoryAt.IsZero() && now.Sub(s.initialHistoryAt) < historyBatchWait:
		historyImport = "awaiting_initial_history"
	case s.fullHistory.progress != nil:
		historyImport = "unconfirmed_batches"
	}
	syncState := "unconfirmed"
	switch {
	case connection == "disconnected" || connection == "unresponsive":
		syncState = "offline"
	case connection == "authenticating" || offlinePhase == "receiving" ||
		historyImport == "processing" || historyImport == "awaiting_batches" || historyImport == "awaiting_initial_history":
		syncState = "in_progress"
	case offlinePhase == "delivered" && historyImport == "observed_full_stream_imported" && len(s.pendingWrites) == 0:
		syncState = "observed_import_complete"
	}
	result := object{
		"sync_state":                      syncState,
		"full_history_reported_progress":  s.fullHistory.progress,
		"history_batches_waiting":         waiting,
		"history_batches_unconfirmed":     unconfirmed,
		"history_import":                  historyImport,
		"history_completeness":            "unverified",
		"logged_out":                      s.loggedOut,
		"checked_at":                      time.Now().UTC(),
		"connection":                      connection,
		"offline_sync":                    offlinePhase,
		"offline_sync_reported_events":    offlineCount,
		"offline_sync_completed_at":       offlineCompleted,
		"history_batches_in_progress":     s.historyInProgress,
		"last_history_batch_at":           statusTime(s.lastHistoryBatchAt),
		"last_message_event_processed_at": statusTime(s.lastMessageEventAt),
		"pending_storage_errors":          len(s.pendingWrites),
		"last_storage_error_at":           statusTime(s.lastStorageErrorAt),
		"last_keepalive_observed_ok_at":   statusTime(s.lastKeepaliveOK),
	}
	if s.recoveryBlocked != "" {
		result["recovery_blocked"] = s.recoveryBlocked
	}
	return result
}

// Publish the next step as data in addition to the instructions from MCP initialize.
func (a *accounts) addSyncFollowUp(config accountConfig, status object) {
	switch status["connection"] {
	case "disconnected", "unresponsive", "authenticating", "not_loaded":
	default:
		return
	}

	if a.connections != nil {
		attempt, err := a.connections.request(config, "status", "", false)
		if err == nil && attempt["automatic"] == true && status["needs_pairing"] == false && status["recovery_blocked"] == nil {
			if attempt["active"] == true {
				status["recovery"] = "reconnecting"
			} else if retry, ok := attempt["retry_at"].(time.Time); ok && time.Now().Before(retry) {
				status["recovery"] = "backoff"
				status["retry_at"] = retry
			}
			return
		}
		if err == nil && attempt["active"] == true && attempt["automatic"] != true {
			status["next_action"] = object{
				"type":       "check_reconnect_status",
				"tool":       "reconnect_account",
				"arguments":  object{"account": config.alias, "action": "status"},
				"attempt_id": attempt["attempt_id"],
			}
			return
		}
	}

	if status["needs_pairing"] != true && status["logged_out"] != true && status["connection"] != "not_loaded" {
		return
	}
	status["next_action"] = object{
		"type":                       "ask_to_reconnect",
		"reason":                     "pairing_required",
		"requires_user_confirmation": true,
		"tool":                       "reconnect_account",
		"arguments":                  object{"account": config.alias, "action": "start"},
	}
}

// Read coverage in the same SQLite snapshot as the returned messages.
// Ignore search filters and pagination so an old match isn't mistaken for an old store.
func (d *reader) latestLocalMessage(chat string) (any, error) {
	query := "SELECT strftime('%Y-%m-%dT%H:%M:%fZ', max(julianday(timestamp))) FROM visible_messages"
	var args []any
	if chat != "" {
		query += " WHERE chat_jid IN (?,?)"
		args = append(args, chat, d.linkedChat)
	}
	var timestamp sql.NullString
	if err := d.tx.QueryRowContext(d.ctx, query, args...).Scan(&timestamp); err != nil {
		return nil, fmt.Errorf("read local message coverage: %w", err)
	}
	if !timestamp.Valid {
		return nil, nil
	}
	return timestamp.String, nil
}
