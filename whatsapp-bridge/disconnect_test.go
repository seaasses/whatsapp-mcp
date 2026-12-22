package main

import (
	"context"
	"errors"
	"testing"

	"go.mau.fi/whatsmeow/types"
)

func TestUnlinkAcknowledgement(t *testing.T) {
	session := &linkedSession{jid: types.NewJID("123", types.DefaultUserServer), syncStatus: &syncTracker{}}
	offline := errors.New("offline")
	if err := session.unlink(t.Context(), func(context.Context) error { return offline }); !errors.Is(err, offline) || session.health().needsPairing {
		t.Fatal("failed logout should retain the saved session")
	}
	if err := session.unlink(t.Context(), func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if !session.health().needsPairing || session.syncStatus.beginLogin(true) {
		t.Fatal("logout allowed automatic recovery")
	}
}

func TestUnlinkExcludesOnlyThisAccount(t *testing.T) {
	m := newReconnectManager(t.Context(), func(ctx context.Context, _ accountConfig, _ *reconnectAttempt) error { <-ctx.Done(); return ctx.Err() })
	defer m.close()
	config := accountConfig{id: "one", alias: "one"}
	if err := m.beginUnlink(config); err != nil {
		t.Fatal(err)
	}
	defer m.endUnlink(config.id)
	for _, action := range []string{"recover", "start"} {
		if _, err := m.request(config, action, "", false); err == nil {
			t.Fatal("concurrent reconnect")
		}
	}
	other := accountConfig{id: "two", alias: "two"}
	if _, err := m.request(other, "start", "", false); err != nil {
		t.Fatal(err)
	}
	if err := m.beginUnlink(other); err == nil {
		m.endUnlink(other.id)
		t.Fatal("unlink overlapped pairing")
	}
	if (delegation{Scopes: []string{"read", "write"}}).authorize("disconnect_account", nil) == nil {
		t.Fatal("non-admin could unlink")
	}
}
