package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"rsc.io/qr"
)

const pairingWindow = 3 * time.Minute

type reconnectAttempt struct {
	id        string
	cancel    context.CancelFunc
	automatic bool
	backoff   time.Duration
	retryAt   time.Time

	mu        sync.Mutex
	state     string
	active    bool
	qr        []byte
	qrExpires time.Time
	err       string
}

func (a *reconnectAttempt) snapshot(alias string) object {
	a.mu.Lock()
	defer a.mu.Unlock()
	result := object{"account": alias, "attempt_id": a.id, "status": a.state, "active": a.active}
	if a.automatic {
		result["automatic"] = true
	}
	if !a.retryAt.IsZero() {
		result["retry_at"] = a.retryAt.UTC()
	}
	if a.err != "" {
		result["message"] = a.err
	}
	if a.state == "awaiting_qr" && time.Now().Before(a.qrExpires) {
		result["qr_url"] = "http://127.0.0.1:8080/pair/" + a.id
		result["qr_expires_at"] = a.qrExpires.UTC()
	}
	return result
}

func (a *reconnectAttempt) setQR(png []byte, ttl time.Duration) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.state == "cancelling" {
		return
	}
	a.state = "awaiting_qr"
	a.qr, a.qrExpires = png, time.Now().Add(ttl)
}

func (a *reconnectAttempt) startActivation(ctx context.Context) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if ctx.Err() != nil || a.state == "cancelling" {
		return false
	}
	a.state, a.qr = "linking", nil
	return true
}

func (a *reconnectAttempt) requestCancel(id string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if id == "" || a.id != id {
		return errors.New("cancel requires the current attempt_id")
	}
	if a.active && a.state != "linking" {
		a.state, a.qr = "cancelling", nil
		a.cancel()
	}
	return nil
}

func (a *reconnectAttempt) finish(ctx context.Context, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.active, a.qr = false, nil
	if a.automatic && err != nil {
		a.retryAt = time.Now().Add(a.backoff)
	}
	switch {
	case err == nil:
		a.state = "connected"
	case a.state == "cancelling" || errors.Is(ctx.Err(), context.Canceled):
		a.state = "cancelled"
	case errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, errPairingExpired):
		a.state = "expired"
	default:
		a.state, a.err = "failed", err.Error()
	}
}

type reconnectManager struct {
	ctx context.Context
	run func(context.Context, accountConfig, *reconnectAttempt) error
	mu  sync.Mutex
	wg  sync.WaitGroup

	unlinking map[string]bool
	attempts  map[string]*reconnectAttempt // keyed by account ID, never by alias
	closed    bool
}

func newReconnectManager(ctx context.Context, run func(context.Context, accountConfig, *reconnectAttempt) error) *reconnectManager {
	return &reconnectManager{ctx: ctx, run: run, attempts: map[string]*reconnectAttempt{}, unlinking: make(map[string]bool)}
}

func (m *reconnectManager) request(config accountConfig, action, attemptID string, connected bool) (object, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.ctx.Err() != nil {
		return nil, errors.New("bridge is shutting down")
	}
	if m.unlinking[config.id] {
		return nil, errors.New("account is being unlinked")
	}
	attempt := m.attempts[config.id]
	if action == "cancel" {
		if attempt == nil {
			return nil, errors.New("no reconnect attempt for this account")
		}
		if err := attempt.requestCancel(attemptID); err != nil {
			return nil, err
		}
		return attempt.snapshot(config.alias), nil
	}
	automatic := action == "recover"
	backoff := 5 * time.Second
	if attempt != nil {
		status := attempt.snapshot(config.alias)
		if action == "status" && attemptID != "" && attemptID != attempt.id {
			return nil, errors.New("attempt_id does not match latest attempt")
		}
		if action == "status" && attemptID == "" && status["active"] != true && (status["status"] == "connected") != connected {
			current := "disconnected"
			if connected {
				current = "connected"
			}
			return object{"account": config.alias, "status": current, "active": false, "last_attempt": status}, nil
		}
		if action == "status" || status["active"] == true {
			return status, nil
		}
		// The previous attempt is inactive and its fields are now immutable.
		if automatic && !attempt.retryAt.IsZero() {
			if time.Now().Before(attempt.retryAt) {
				return status, nil
			}
			backoff = min(2*attempt.backoff, time.Minute)
		}
	}
	if connected {
		return object{"account": config.alias, "status": "connected", "active": false}, nil
	}
	if action == "status" {
		return object{"account": config.alias, "status": "idle", "active": false}, nil
	}
	ctx, cancel := context.WithTimeout(m.ctx, pairingWindow)
	attempt = &reconnectAttempt{
		id: newAccountID(), state: "connecting", active: true, cancel: cancel,
		automatic: automatic, backoff: backoff,
	}
	m.attempts[config.id] = attempt
	m.wg.Go(func() {
		defer cancel()
		err := m.run(ctx, config, attempt)
		attempt.finish(ctx, err)
		if automatic && err != nil && ctx.Err() == nil {
			fmt.Printf("Account %s automatic reconnect failed: %v\n", config.alias, err)
		}
	})
	return attempt.snapshot(config.alias), nil
}

func (m *reconnectManager) close() {
	m.mu.Lock()
	m.closed = true
	for _, attempt := range m.attempts {
		attempt.cancel()
	}
	m.mu.Unlock()
	m.wg.Wait()
}

func (m *reconnectManager) serveQR(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	// QR links are short-lived capabilities for the local machine.
	if r.Host != "127.0.0.1:8080" || r.Header.Get("Origin") != "" {
		http.NotFound(w, r)
		return
	}
	var png []byte
	m.mu.Lock()
	for _, attempt := range m.attempts {
		if attempt.id == r.PathValue("token") {
			attempt.mu.Lock()
			if attempt.state == "awaiting_qr" && time.Now().Before(attempt.qrExpires) {
				png = attempt.qr
			}
			attempt.mu.Unlock()
			break
		}
	}
	m.mu.Unlock()
	if len(png) == 0 {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Write(png)
}

var errPairingExpired = errors.New("the QR pairing window expired")

// Only the service and validated MCP calls may schedule saved-session
// recovery. "recover" is internal, outside the public tool's action enum.
func (a *accounts) recoverSaved(config accountConfig, status linkState) bool {
	if status.needsPairing || status.loggedOut || status.blocked != "" {
		return false
	}
	switch status.connection {
	case "disconnected", "unresponsive", "authenticating":
		attempt, err := a.connections.request(config, "recover", "", false)
		return err == nil && attempt["active"] == true
	default:
		return false
	}
}

func (a *accounts) maintainConnections() {
	var nextRefresh time.Time
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for a.ctx.Err() == nil {
		refresh := time.Now().After(nextRefresh)
		if refresh {
			nextRefresh = time.Now().Add(5 * time.Minute)
		}
		a.mu.RLock()
		configs := make([]accountConfig, 0, len(a.running))
		for id, account := range a.running {
			configs = append(configs, accountConfig{id: id, alias: account.alias})
		}
		a.mu.RUnlock()
		for _, config := range configs {
			if account := a.account(config.id); account != nil {
				session := account.session.Load()
				status := session.health()
				if !status.needsPairing && (session.refreshPending.Swap(false) || refresh) {
					if err := account.store.refreshContacts(a.ctx, session.client); err != nil {
						fmt.Printf("Contact refresh failed: %v\n", err)
					}
				}
				// Allow one transient missed ping to recover on its own. Compare
				// wall time here so time spent hibernating counts too.
				last := status.lastOK
				if status.connection == "unresponsive" && !last.IsZero() && time.Since(last) < time.Minute {
					continue
				}
				a.recoverSaved(config, status)
			}
		}
		select {
		case <-a.ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// An MCP request can stop waiting without cancelling the shared attempt.
// Give a newly authenticated socket a moment to report its offline queue.
// Long imports remain visible to callers through sync_status.
func (a *accounts) prepareAccount(ctx context.Context, config accountConfig, account *bridgeMCP) {
	status := account.session.Load().health()
	if !a.recoverSaved(config, status) {
		return
	}
	wait, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-wait.Done():
			return
		case <-ticker.C:
		}
		status = account.session.Load().health()
		if status.connection == "connected" {
			if status.offline != "unknown" {
				return
			}
			continue
		}
		attempt, err := a.connections.request(config, "status", "", false)
		if err != nil || attempt["active"] != true || status.needsPairing {
			return
		}
	}
}

// Automatic attempts only reuse an existing linked device. In particular, a
// logout during a dial must never turn a background retry into a QR flow.
func (a *accounts) reconnect(ctx context.Context, config accountConfig, attempt *reconnectAttempt) error {
	account, err := a.loadAccount(ctx, config)
	if err != nil {
		return err
	}
	session := account.session.Load()
	status := session.health()
	if attempt.automatic && status.blocked != "" {
		return errors.New("automatic reconnection stopped by WhatsApp")
	}
	if !status.needsPairing {
		if status.connection == "connected" {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := session.connect(a.ctx, attempt.automatic); err != nil {
			return fmt.Errorf("could not connect the saved session: %w", err)
		}
		if waitForSession(ctx, session, 15*time.Second) {
			return nil
		}
		if !session.health().loggedOut {
			return errors.New("the saved session did not reconnect; check the network")
		}
	}
	if attempt.automatic {
		return errors.New("the saved session needs pairing")
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return a.pairReplacement(ctx, config, attempt, account, session)
}

// Use the service context so a successful connection outlives the request.
// IsConnected takes the socket lock through the entire handshake. Expose an
// authenticating state during that time so local reads can still time out.
func (s *linkedSession) connect(ctx context.Context, automatic bool) error {
	s.transport.Lock()
	defer s.transport.Unlock()
	if s.client.IsConnected() {
		if s.syncStatus.snapshot(true, s.client.IsLoggedIn())["connection"] != "unresponsive" {
			return nil
		}
		s.client.Disconnect()
		s.syncStatus.observe(&events.Disconnected{})
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if s.jid.IsEmpty() || !s.syncStatus.beginLogin(automatic) {
		return errors.New("session unavailable")
	}
	err := s.client.ConnectContext(ctx)
	if errors.Is(err, whatsmeow.ErrAlreadyConnected) {
		return nil
	}
	return err
}

func waitForSession(ctx context.Context, session *linkedSession, timeout time.Duration) bool {
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		status := session.health()
		if status.loggedOut || status.blocked != "" {
			return false
		}
		if status.connection == "connected" {
			return true
		}
		if status.connection == "disconnected" {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-timer.C:
			status = session.health()
			if status.connection == "authenticating" {
				session.transport.Lock()
				session.client.Disconnect()
				session.syncStatus.observe(&events.Disconnected{})
				session.transport.Unlock()
			}
			return status.connection == "connected"
		case <-ticker.C:
		}
	}
}

func (a *accounts) pairReplacement(ctx context.Context, config accountConfig, attempt *reconnectAttempt, account *bridgeMCP, previous *linkedSession) error {
	if config.ownerJID == "" && previous.jid.IsEmpty() {
		if err := requireKnownOwnerForHistory(ctx, account.store); err != nil {
			return err
		}
	}
	relativeDir := filepath.Join("sessions", attempt.id)
	dir := filepath.Join(config.dir, relativeDir)
	client, container, err := openDevice(ctx, dir, waLog.Noop)
	if err != nil {
		_ = os.RemoveAll(dir)
		return err
	}
	adopted := false
	defer func() {
		client.Disconnect()
		if !adopted {
			_ = container.Close()
			_ = os.RemoveAll(dir)
		}
	}()

	var rejection atomic.Pointer[error]
	client.DisableLoginAutoReconnect = true
	client.EnableAutoReconnect = false
	client.PrePairCallback = func(jid types.JID, _, _ string) bool {
		err := a.registry.validateNumber(ctx, config.id, jid.ToNonAD().String())
		if err != nil {
			rejection.Store(&err)
		}
		return err == nil && ctx.Err() == nil
	}
	jid, err := scanPairingQR(ctx, client, attempt)
	if err != nil {
		if rejected := rejection.Load(); rejected != nil {
			return *rejected
		}
		return err
	}
	if !attempt.startActivation(ctx) {
		return ctx.Err()
	}
	client.Disconnect()
	device, err := container.GetFirstDevice(ctx)
	if err != nil {
		return err
	}
	if device.GetJID().ToNonAD() != jid {
		return errors.New("new session did not save the verified number")
	}
	if err := a.registry.bindSession(ctx, config.id, jid.String(), relativeDir); err != nil {
		return err
	}

	logger := waLog.Stdout(config.alias, "INFO", true)
	session := &linkedSession{client: newWhatsAppClient(device, logger), container: container, jid: jid, syncStatus: &syncTracker{initialHistoryAt: time.Now()}}
	observeAccount(session, account.store, logger)
	previous.close()
	account.session.Store(session)
	adopted = true
	if err := session.connect(a.ctx, false); err != nil {
		return fmt.Errorf("pairing saved; connection failed: %w", err)
	}
	if !waitForSession(ctx, session, 15*time.Second) {
		return errors.New("pairing saved; waiting for WhatsApp to connect. Try again to reuse the new session")
	}
	return nil
}

func scanPairingQR(ctx context.Context, client *whatsmeow.Client, attempt *reconnectAttempt) (types.JID, error) {
	events, err := client.GetQRChannel(ctx)
	if err != nil {
		return types.EmptyJID, err
	}
	if err := client.ConnectContext(ctx); err != nil {
		return types.EmptyJID, err
	}
	for {
		select {
		case <-ctx.Done():
			return types.EmptyJID, ctx.Err()
		case event, open := <-events:
			if !open {
				return types.EmptyJID, errors.New("WhatsApp closed the pairing session")
			}
			switch event.Event {
			case whatsmeow.QRChannelEventCode:
				image, err := qr.Encode(event.Code, qr.M)
				if err != nil {
					return types.EmptyJID, errors.New("could not render the WhatsApp QR code")
				}
				attempt.setQR(image.PNG(), event.Timeout)
			case whatsmeow.QRChannelSuccess.Event:
				jid := client.Store.GetJID().ToNonAD()
				if jid.IsEmpty() {
					return types.EmptyJID, errors.New("WhatsApp did not report a paired number")
				}
				return jid, nil
			case whatsmeow.QRChannelTimeout.Event:
				return types.EmptyJID, errPairingExpired
			default:
				return types.EmptyJID, fmt.Errorf("WhatsApp pairing ended with %s", event.Event)
			}
		}
	}
}

func requireKnownOwnerForHistory(ctx context.Context, store *MessageStore) error {
	var hasHistory bool
	if err := store.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM chats) OR EXISTS(SELECT 1 FROM messages) OR EXISTS(SELECT 1 FROM message_reactions)`).Scan(&hasHistory); err != nil {
		return err
	}
	if hasHistory {
		return errors.New("this legacy history has no verified number; use a separate alias to pair safely")
	}
	return nil
}
