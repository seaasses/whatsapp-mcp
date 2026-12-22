package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func waitAttempt(t *testing.T, m *reconnectManager, config accountConfig, state string) object {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
		status, err := m.request(config, "status", "", false)
		if err != nil {
			t.Fatal(err)
		}
		if status["status"] == state {
			return status
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("attempt did not enter %s", state)
	return nil
}

func TestReconnectKeepsOneAttemptPerAccountUntilCleanup(t *testing.T) {
	cleanup := make(chan struct{})
	manager := newReconnectManager(t.Context(), func(ctx context.Context, _ accountConfig, a *reconnectAttempt) error {
		a.setQR([]byte("test PNG"), time.Minute)
		<-ctx.Done()
		<-cleanup
		return ctx.Err()
	})
	t.Cleanup(func() {
		close(cleanup)
		manager.close()
	})
	personal := accountConfig{id: "person-1", alias: "pessoal"}
	work := accountConfig{id: "person-2", alias: "trabalho"}
	first, err := manager.request(personal, "start", "", false)
	if err != nil {
		t.Fatal(err)
	}
	pairing := waitAttempt(t, manager, personal, "awaiting_qr")
	path := "/pair/" + first["attempt_id"].(string)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /pair/{token}", manager.serveQR)
	getQR := func() int {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080"+path, nil))
		return w.Code
	}
	if pairing["qr_url"] != "http://127.0.0.1:8080"+path || getQR() != http.StatusOK {
		t.Fatalf("missing active QR: %v", pairing)
	}
	personal.alias = "casa"
	same, err := manager.request(personal, "start", "", false)
	if err != nil || same["attempt_id"] != first["attempt_id"] {
		t.Fatalf("renamed account opened another attempt: %v (%v)", same, err)
	}
	another, err := manager.request(work, "start", "", false)
	if err != nil || another["attempt_id"] == first["attempt_id"] {
		t.Fatalf("other account did not get an independent attempt: %v (%v)", another, err)
	}
	if _, err := manager.request(personal, "cancel", another["attempt_id"].(string), false); err == nil {
		t.Fatal("cancel accepted another account's attempt ID")
	}
	cancelled, err := manager.request(personal, "cancel", first["attempt_id"].(string), false)
	if err != nil || cancelled["status"] != "cancelling" || getQR() != http.StatusNotFound {
		t.Fatalf("QR stayed live during cancellation: %v (%v)", cancelled, err)
	}
	stillSame, err := manager.request(personal, "start", "", false)
	if err != nil || stillSame["attempt_id"] != first["attempt_id"] {
		t.Fatalf("new attempt started before prior cleanup: %v (%v)", stillSame, err)
	}
	cleanup <- struct{}{}
	waitAttempt(t, manager, personal, "cancelled")
	retry, err := manager.request(personal, "start", "", false)
	if err != nil || retry["attempt_id"] == first["attempt_id"] {
		t.Fatalf("could not retry after cancellation: %v (%v)", retry, err)
	}
}

func TestReconnectCanRetryAfterFailureOrExpiry(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
	}{
		{"failed", errors.New("network error")},
		{"expired", errPairingExpired},
	} {
		t.Run(test.name, func(t *testing.T) {
			manager := newReconnectManager(t.Context(), func(context.Context, accountConfig, *reconnectAttempt) error {
				return test.err
			})
			defer manager.close()
			config := accountConfig{id: "account-id", alias: "pessoal"}
			first, err := manager.request(config, "start", "", false)
			if err != nil {
				t.Fatal(err)
			}
			waitAttempt(t, manager, config, test.name)
			retry, err := manager.request(config, "start", "", false)
			if err != nil || retry["attempt_id"] == first["attempt_id"] {
				t.Fatalf("could not retry after %s: %v (%v)", test.name, retry, err)
			}
		})
	}
}

func TestReplacementSessionKeepsHistoryAndRejectsAnotherNumber(t *testing.T) {
	ctx := t.Context()
	registry, err := openAccountRegistry(ctx, filepath.Join(t.TempDir(), "account-stores"), "pessoal", "pessoal,trabalho")
	if err != nil {
		t.Fatal(err)
	}
	defer registry.db.Close()
	configs, err := registry.list(ctx)
	if err != nil {
		t.Fatal(err)
	}
	personal, err := chooseAccount(configs, "pessoal")
	if err != nil {
		t.Fatal(err)
	}
	work, err := chooseAccount(configs, "trabalho")
	if err != nil {
		t.Fatal(err)
	}
	if err := registry.bindSession(ctx, personal.id, "111@s.whatsapp.net", ""); err != nil {
		t.Fatal(err)
	}
	if err := registry.validateNumber(ctx, personal.id, "222@s.whatsapp.net"); err == nil {
		t.Fatal("pairing accepted a different number for existing history")
	}
	if err := registry.bindSession(ctx, personal.id, "222@s.whatsapp.net", "sessions/wrong"); err == nil {
		t.Fatal("registry adopted mismatched session")
	}
	if err := registry.bindSession(ctx, work.id, "111@s.whatsapp.net", "sessions/wrong"); err == nil {
		t.Fatal("registry allowed the same number under another alias")
	}
	if err := registry.bindSession(ctx, personal.id, "111@s.whatsapp.net", "sessions/approved"); err != nil {
		t.Fatal(err)
	}
	configs, err = registry.list(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got, err := chooseAccount(configs, "pessoal")
	if err != nil || got.id != personal.id || got.dir != personal.dir ||
		got.deviceDir() != filepath.Join(personal.dir, "sessions", "approved") {
		t.Fatalf("promotion changed history storage: %+v (%v)", got, err)
	}
}

// Optional smoke test. It requests a QR from WhatsApp without scanning it or
// signing out any linked device.
func TestReconnectLiveQR(t *testing.T) {
	if os.Getenv("WA_TEST_LIVE_QR") != "1" {
		t.Skip("optional network smoke test")
	}
	t.Chdir(t.TempDir())
	registry, err := openAccountRegistry(t.Context(), "account-stores", "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer registry.db.Close()
	config, err := registry.add(t.Context(), "qr-test")
	if err != nil {
		t.Fatal(err)
	}
	app := &accounts{ctx: t.Context(), registry: registry, running: map[string]*bridgeMCP{}}
	app.connections = newReconnectManager(t.Context(), app.reconnect)
	defer app.close()
	defer app.connections.close()
	if _, err := app.connections.request(config, "start", "", false); err != nil {
		t.Fatal(err)
	}

	var state object
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); {
		state, err = app.connections.request(config, "status", "", false)
		if err != nil || state["active"] == false {
			t.Fatalf("pairing ended before QR: %v (%v)", state, err)
		}
		if state["qr_url"] != nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	link, ok := state["qr_url"].(string)
	if !ok {
		t.Fatalf("no QR issued: %v", state)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /pair/{token}", app.connections.serveQR)
	r := httptest.NewRequest(http.MethodGet, link, nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("QR image response: %d", w.Code)
	}
	if _, err := app.connections.request(config, "cancel", state["attempt_id"].(string), false); err != nil {
		t.Fatal(err)
	}
	waitAttempt(t, app.connections, config, "cancelled")
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	if w.Code != http.StatusNotFound {
		t.Fatalf("cancelled QR image is still available: %d", w.Code)
	}
}

func TestAutomaticRecoverySharesDialAndBoundsReadWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		session := &linkedSession{jid: types.NewJID("123", types.DefaultUserServer), syncStatus: &syncTracker{}}
		account := &bridgeMCP{}
		account.session.Store(session)
		config := accountConfig{id: "a", alias: "personal"}
		var calls int
		manager := newReconnectManager(t.Context(), func(ctx context.Context, _ accountConfig, attempt *reconnectAttempt) error {
			calls++
			if !attempt.automatic {
				t.Error("read started an interactive attempt")
			}
			session.transport.Lock()
			defer session.transport.Unlock()
			<-ctx.Done()
			return ctx.Err()
		})
		defer manager.close()
		app := &accounts{connections: manager}
		start := time.Now()
		go app.prepareAccount(t.Context(), config, account)
		synctest.Wait()
		status := session.status()
		app.addSyncFollowUp(config, status)
		if status["recovery"] != "reconnecting" || status["next_action"] != nil {
			t.Fatalf("unexpected follow-up during handshake: %v", status)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		app.prepareAccount(ctx, config, account)
		app.prepareAccount(t.Context(), config, account)
		synctest.Wait()
		attempt, err := manager.request(config, "status", "", false)
		if err != nil || calls != 1 || attempt["active"] != true || time.Since(start) != 8*time.Second {
			t.Fatalf("shared attempt lost or blocked local read: %v, calls=%d, elapsed=%v", attempt, calls, time.Since(start))
		}
	})
}

func TestRecoveryBackoffAndPairingBoundary(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		manager := newReconnectManager(t.Context(), func(context.Context, accountConfig, *reconnectAttempt) error {
			calls++
			return errors.New("network down")
		})
		defer manager.close()
		app := &accounts{connections: manager}
		config := accountConfig{id: "a", alias: "personal"}
		for _, status := range []object{
			{"connection": "disconnected", "needs_pairing": true},
			{"connection": "not_loaded"},
			{"connection": "connected", "needs_pairing": false, "offline_sync": "receiving"},
			{"connection": "disconnected", "needs_pairing": false, "recovery_blocked": "stream replaced"},
		} {
			if app.recoverSaved(config, status) {
				t.Fatalf("unexpected auto-recovery: %v", status)
			}
		}
		for i, seconds := range []time.Duration{5, 10, 20, 40, 60, 60} {
			status := object{"connection": "unresponsive", "needs_pairing": false}
			app.recoverSaved(config, status)
			synctest.Wait()
			app.recoverSaved(config, status)
			synctest.Wait()
			app.addSyncFollowUp(config, status)
			delay := seconds * time.Second
			if calls != i+1 || status["next_action"] != nil || status["recovery"] != "backoff" || status["retry_at"] != time.Now().Add(delay).UTC() {
				t.Fatalf("retry ignored backoff: %v, calls=%d", status, calls)
			}
			time.Sleep(delay)
		}
	})
}

func TestAutomaticAttemptNeverPairsAfterLogout(t *testing.T) {
	session := &linkedSession{jid: types.NewJID("123", types.DefaultUserServer), syncStatus: &syncTracker{}}
	account := &bridgeMCP{}
	account.session.Store(session)
	app := &accounts{ctx: t.Context(), running: map[string]*bridgeMCP{"a": account}}
	session.syncStatus.observe(&events.LoggedOut{})
	err := app.reconnect(t.Context(), accountConfig{id: "a"}, &reconnectAttempt{automatic: true})
	if err == nil || session.status()["needs_pairing"] != true {
		t.Fatal("logout must end automatic recovery")
	}
}

func TestLoginWaitsForNewSocketAndHonorsPermanentFailures(t *testing.T) {
	tracker := &syncTracker{}
	tracker.observe(&events.OfflineSyncCompleted{Count: 5})
	tracker.observe(&events.KeepAliveTimeout{})
	tracker.observe(&events.Disconnected{})
	tracker.beginLogin(true)
	status := tracker.snapshot(true, true)
	if status["connection"] != "authenticating" || status["offline_sync"] != "unknown" {
		t.Fatalf("reused authentication or sync from a previous socket: %v", status)
	}
	tracker.observe(&events.OfflineSyncPreview{Total: 2})
	tracker.observe(&events.Connected{})
	status = tracker.snapshot(true, true)
	if status["connection"] != "connected" || status["sync_state"] != "in_progress" {
		t.Fatalf("missed delivery in progress: %v", status)
	}
	tracker.observe(&events.StreamReplaced{})
	if tracker.snapshot(false, false)["recovery_blocked"] != "stream replaced" {
		t.Fatal("must not take over another client's session")
	}
}
