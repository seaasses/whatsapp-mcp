package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"testing"

	"go.mau.fi/whatsmeow/types"
)

func TestMCPFixture(t *testing.T) {
	path := os.Getenv("WA_TEST_DB")
	if path == "" {
		t.Skip("started by integration tests")
	}
	db, err := sql.Open("whatsapp_history", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	second := os.Getenv("WA_TEST_DB_SECOND")
	aliases := "default"
	if second != "" {
		aliases += ",work"
	}
	if os.Getenv("WA_TEST_EMPTY_REGISTRY") == "1" {
		aliases = ""
	}
	ctx := context.Background()
	registry, err := openAccountRegistry(ctx, t.TempDir(), "", aliases)
	if err != nil {
		t.Fatal(err)
	}
	defer registry.db.Close()
	configs, err := registry.list(ctx)
	if err != nil {
		t.Fatal(err)
	}
	configured := &accounts{registry: registry, running: map[string]*bridgeMCP{}}
	configured.connections = newReconnectManager(ctx, func(context.Context, accountConfig, *reconnectAttempt) error {
		return errPairingExpired
	})
	defer configured.connections.close()
	for _, config := range configs {
		history := db
		if config.alias == "work" {
			history, err = sql.Open("whatsapp_history", "file:"+second+"?mode=ro")
			if err != nil {
				t.Fatal(err)
			}
			defer history.Close()
		}
		account := &bridgeMCP{store: &MessageStore{db: history}}
		session := &linkedSession{syncStatus: &syncTracker{}}
		if os.Getenv("WA_TEST_SAVED_SESSION") == "1" {
			session.jid = types.NewJID("123", types.DefaultUserServer)
		}
		account.session.Store(session)
		configured.running[config.id] = account
	}

	s := httptest.NewServer(mcpHandler(configured))
	defer s.Close()
	fmt.Println(s.URL)
	io.Copy(io.Discard, os.Stdin)
}
func TestMCPAudio(t *testing.T) {
	path := os.Getenv("WA_TEST_AUDIO")
	if path == "" {
		t.Skip("optional local audio fixture")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(data)
	store, err := NewMessageStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	r := store.mediaResult(t.Context(), "audio", path, hex.EncodeToString(digest[:]))
	if r["transcription"] == nil || r["file_path"] != path {
		t.Fatal(r["transcription_error"])
	}
}
