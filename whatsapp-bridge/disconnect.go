package main

import (
	"context"
	"errors"
	"time"

	"go.mau.fi/whatsmeow/types/events"
)

// Reserve the immutable account ID while WhatsApp removes the device. Other
// accounts can reconnect normally, and shutdown waits for the logout result.
func (m *reconnectManager) beginUnlink(config accountConfig) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.ctx.Err() != nil {
		return errors.New("bridge is shutting down")
	}
	if m.unlinking[config.id] {
		return errors.New("account is being unlinked")
	}
	if attempt := m.attempts[config.id]; attempt != nil && attempt.snapshot(config.alias)["active"] == true {
		return errors.New("finish or cancel the active connection attempt before unlinking")
	}
	m.unlinking[config.id] = true
	m.wg.Add(1)
	return nil
}

func (m *reconnectManager) endUnlink(id string) {
	m.mu.Lock()
	delete(m.unlinking, id)
	m.mu.Unlock()
	m.wg.Done()
}

func (a *accounts) disconnectAccount(ctx context.Context, config accountConfig, preview bool) (object, error) {
	if !preview {
		if err := a.connections.beginUnlink(config); err != nil {
			return nil, err
		}
		defer a.connections.endUnlink(config.id)
	}
	result := object{"account": config.alias, "id": config.id, "history_retained": true}
	account := a.account(config.id)
	if account == nil {
		if config.ownerJID != "" {
			return nil, errors.New("account not loaded; cannot verify device state")
		}
		result["status"] = "not_paired"
		return result, nil
	}
	session := account.session.Load()
	status := session.status()
	result["sync_status"] = status
	if preview {
		result["status"] = "preview"
		return result, nil
	}
	if status["needs_pairing"] == true {
		result["status"] = "not_paired"
		return result, nil
	}
	if status["connection"] != "connected" {
		return nil, errors.New("WhatsApp must be connected to confirm unlinking; retry after recovery")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Complete local credential removal even if the MCP caller goes away.
	logoutCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if err := session.unlink(logoutCtx, session.client.Logout); err != nil {
		return nil, err
	}
	result["status"] = "unlinked"
	result["sync_status"] = session.status()
	if err := account.store.record(change{Kind: "logged_out", Source: "agent"}); err != nil {
		result["journal_error"] = err.Error()
	}
	return result, nil
}

func (s *linkedSession) unlink(ctx context.Context, logout func(context.Context) error) error {
	s.transport.Lock()
	defer s.transport.Unlock()
	if err := logout(ctx); err != nil {
		return err
	}
	// Logout only emits LoggedOut when initiated by another device.
	s.syncStatus.observe(&events.LoggedOut{})
	return nil
}
