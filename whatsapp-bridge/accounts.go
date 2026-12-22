package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mdp/qrterminal"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
)

type accountConfig struct {
	id         string
	alias      string
	dir        string
	ownerJID   string
	sessionDir string
}

var validAlias = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

func legacyAccountConfigs(primary, configured string) ([]accountConfig, error) {
	if primary == "" {
		primary = "default"
	}
	if !validAlias.MatchString(primary) {
		return nil, errors.New("invalid WA_PRIMARY_ALIAS; use lowercase letters, numbers, dashes or underscores")
	}
	if configured == "" {
		configured = primary
	}
	var configs []accountConfig
	seen := map[string]bool{}
	for _, alias := range strings.Split(configured, ",") {
		alias = strings.TrimSpace(alias)
		if !validAlias.MatchString(alias) || seen[alias] {
			return nil, fmt.Errorf("invalid or duplicate account alias %q", alias)
		}
		seen[alias] = true
		dir := "store"
		if alias != primary {
			dir = filepath.Join("account-stores", alias)
		}
		configs = append(configs, accountConfig{alias: alias, dir: dir})
	}
	return configs, nil
}

func (config accountConfig) deviceDir() string {
	if config.sessionDir == "" {
		return config.dir
	}
	return filepath.Join(config.dir, config.sessionDir)
}

type bridgeMCP struct {
	accountID string
	alias     string // protected by accounts.mu
	store     *MessageStore
	session   atomic.Pointer[linkedSession]
	rest      http.Handler
}

type linkedSession struct {
	client         *whatsmeow.Client
	transport      sync.RWMutex
	container      *sqlstore.Container
	jid            types.JID
	syncStatus     *syncTracker
	refreshPending atomic.Bool
}

func (s *linkedSession) close() {
	if s == nil {
		return
	}
	s.client.Disconnect()
	_ = s.container.Close()
}

func (s *linkedSession) socketState() (bool, bool) {
	if !s.transport.TryRLock() {
		return true, false
	}
	defer s.transport.RUnlock()
	return s.client.IsConnected(), s.client.IsLoggedIn()
}

func (s *linkedSession) health() linkState {
	connected, authenticated := s.socketState()
	s.syncStatus.mu.Lock()
	defer s.syncStatus.mu.Unlock()
	link := s.syncStatus.linkState(connected, authenticated)
	link.needsPairing = s.jid.IsEmpty() || link.loggedOut
	return link
}

func (s *linkedSession) status() object {
	status := s.syncStatus.snapshot(s.socketState())
	status["needs_pairing"] = s.jid.IsEmpty() || status["logged_out"] == true
	return status
}

type accounts struct {
	ctx         context.Context
	registry    *accountRegistry
	mu          sync.RWMutex
	running     map[string]*bridgeMCP // keyed by immutable account ID
	connections *reconnectManager
}

func (a *accounts) lookup(ctx context.Context, alias string) (accountConfig, error) {
	configs, err := a.registry.list(ctx)
	if err != nil {
		return accountConfig{}, err
	}
	return chooseAccount(configs, alias)
}

func (a *accounts) account(id string) *bridgeMCP {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.running[id]
}

func (a *accounts) selectAccount(ctx context.Context, alias string) (accountConfig, *bridgeMCP, error) {
	config, err := a.lookup(ctx, alias)
	if err != nil {
		return accountConfig{}, nil, err
	}
	account := a.account(config.id)
	if account == nil {
		return accountConfig{}, nil, fmt.Errorf("account %q is registered but not loaded; use reconnect_account to pair it", config.alias)
	}
	return config, account, nil
}

func (a *accounts) describe(ctx context.Context) (object, error) {
	configs, err := a.registry.list(ctx)
	if err != nil {
		return nil, err
	}
	entries := []object{}
	var implicit any
	for _, config := range configs {
		entry := object{"id": config.id, "alias": config.alias, "phone_number": nil, "needs_pairing": nil}
		if jid, err := types.ParseJID(config.ownerJID); err == nil && jid.Server == types.DefaultUserServer {
			entry["phone_number"] = "+" + jid.User
		}
		if account := a.account(config.id); account != nil {
			session := account.session.Load()
			status := session.status()
			a.recoverSaved(config, session.health())
			entry["needs_pairing"] = status["needs_pairing"]
			entry["sync_status"] = status
		} else {
			entry["sync_status"] = object{"connection": "not_loaded"}
		}
		a.addSyncFollowUp(config, entry["sync_status"].(object))
		entries = append(entries, entry)
		if len(configs) == 1 {
			implicit = config.alias
		}
	}
	return object{"accounts": entries, "account_required": len(configs) > 1, "implicit_account": implicit}, nil
}

func (a *accounts) loadAccount(ctx context.Context, config accountConfig) (*bridgeMCP, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if account := a.running[config.id]; account != nil {
		return account, nil
	}
	logger := waLog.Stdout(config.alias, "INFO", true)
	client, container, err := openDevice(ctx, config.deviceDir(), logger)
	if err != nil {
		return nil, err
	}
	session := &linkedSession{client: client, container: container, jid: client.Store.GetJID().ToNonAD(), syncStatus: &syncTracker{}}
	if !session.jid.IsEmpty() {
		if err := a.registry.bindSession(ctx, config.id, session.jid.String(), ""); err != nil {
			session.close()
			return nil, err
		}
	}
	store, err := NewMessageStore(config.dir)
	if err != nil {
		session.close()
		return nil, err
	}
	account := &bridgeMCP{store: store, alias: config.alias, accountID: config.id}
	account.session.Store(session)
	account.rest = accountRESTHandler(account)
	observeAccount(session, store, logger)
	a.running[config.id] = account
	return account, nil
}

func (a *accounts) close() {
	for _, account := range a.running {
		account.session.Load().close()
		_ = account.store.Close()
	}
}

func sqliteURL(dir, name string, options url.Values) (string, error) {
	path, err := filepath.Abs(filepath.Join(dir, name))
	if err != nil {
		return "", err
	}
	return (&url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: options.Encode()}).String(), nil
}

func openDevice(ctx context.Context, dir string, logger waLog.Logger) (*whatsmeow.Client, *sqlstore.Container, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, nil, err
	}
	dsn, err := sqliteURL(dir, "whatsapp.db", url.Values{"_foreign_keys": {"on"}, "_busy_timeout": {"5000"}})
	if err != nil {
		return nil, nil, err
	}
	container, err := sqlstore.New(ctx, "sqlite3", dsn, logger.Sub("Session"))
	if err != nil {
		return nil, nil, err
	}
	device, err := container.GetFirstDevice(ctx)
	if err != nil {
		container.Close()
		return nil, nil, err
	}
	return newWhatsAppClient(device, logger), container, nil
}

func newWhatsAppClient(device *store.Device, logger waLog.Logger) *whatsmeow.Client {
	client := whatsmeow.NewClient(device, logger)
	// Bound websocket handshake requests without limiting the lifetime of
	// a successfully opened connection.
	httpClient := &http.Client{Timeout: 15 * time.Second}
	client.SetWebsocketHTTPClient(httpClient)
	client.SetPreLoginHTTPClient(httpClient)
	return client
}

func pairAccountFromTerminal(ctx context.Context, registry *accountRegistry, config accountConfig) error {
	client, container, err := openDevice(ctx, config.deviceDir(), waLog.Stdout(config.alias, "INFO", true))
	if err != nil {
		return err
	}
	defer container.Close()
	defer client.Disconnect()
	if config.ownerJID == "" && client.Store.GetJID().IsEmpty() {
		history, err := NewMessageStore(config.dir)
		if err != nil {
			return err
		}
		err = requireKnownOwnerForHistory(ctx, history)
		history.Close()
		if err != nil {
			return err
		}
	}
	client.PrePairCallback = func(jid types.JID, _, _ string) bool {
		if err := registry.validateNumber(ctx, config.id, jid.ToNonAD().String()); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return false
		}
		return ctx.Err() == nil
	}
	if err := pairDevice(ctx, client); err != nil {
		return err
	}
	jid := client.Store.GetJID().ToNonAD()
	if jid.IsEmpty() {
		return errors.New("WhatsApp did not report a paired number")
	}
	return registry.bindSession(ctx, config.id, jid.String(), "")
}

func pairDevice(ctx context.Context, client *whatsmeow.Client) error {
	if !client.Store.GetJID().IsEmpty() {
		fmt.Println("WhatsApp session is already paired.")
		return nil
	}
	qrChan, err := client.GetQRChannel(ctx)
	if err != nil {
		return err
	}
	if err := client.ConnectContext(ctx); err != nil {
		return err
	}
	phone := os.Getenv("WA_PAIR_PHONE")
	codeRequested := false
	for event := range qrChan {
		switch event.Event {
		case whatsmeow.QRChannelEventCode:
			if phone == "" {
				fmt.Println("Scan this QR in WhatsApp > Linked devices:")
				qrterminal.GenerateHalfBlock(event.Code, qrterminal.L, os.Stdout)
			} else if !codeRequested {
				codeRequested = true
				code, err := client.PairPhone(ctx, phone, true, whatsmeow.PairClientChrome, "Chrome (Linux)")
				if err != nil {
					return fmt.Errorf("request pairing code: %w", err)
				}
				fmt.Printf("Pairing code: %s\n", code)
			}
		case whatsmeow.QRChannelSuccess.Event:
			fmt.Println("WhatsApp pairing saved.")
			return nil
		default:
			if event.Error != nil {
				return fmt.Errorf("pairing ended with %s: %w", event.Event, event.Error)
			}
			return fmt.Errorf("pairing ended with %s", event.Event)
		}
	}
	return errors.New("pairing ended without saving a session")
}

func observeAccount(session *linkedSession, messageStore *MessageStore, logger waLog.Logger) {
	client, status := session.client, session.syncStatus
	// Saved sessions use one retry loop shared with MCP. A second retry loop
	// in whatsmeow could open a socket while a managed attempt is backing off.
	client.EnableAutoReconnect = false
	client.EmitAppStateEventsOnFullSync = true
	session.refreshPending.Store(true)
	client.AddEventHandler(func(event any) {
		if err := messageStore.observeChange(event); err != nil {
			logger.Warnf("Failed to record WhatsApp event: %v", err)
		}
		switch event := event.(type) {
		case *events.Contact, *events.PushName, *events.BusinessName:
			session.refreshPending.Store(true)
		case *events.Message:
			if event.Info.IsFromMe {
				notification := event.RawMessage.GetProtocolMessage().GetHistorySyncNotification()
				if notification != nil {
					status.announcedHistoryBatch(notification)
					return
				}
			}
			err := handleMessage(client, messageStore, event, logger)
			if err != nil {
				logger.Warnf("Failed to store message: %v", err)
			}
			status.messageProcessed(messageKey{event.Info.Chat.String(), event.Info.ID}, err)
		case *events.HistorySync:
			status.startHistoryBatch(event.Notification)
			hadStorageError := ingestHistory(client, messageStore, event, logger, status)
			status.finishHistoryBatch(event.Data, hadStorageError)
			session.refreshPending.Store(true)
		case *events.Connected:
			session.refreshPending.Store(true)
			status.observe(event)
			logger.Infof("Connected to WhatsApp")
		case *events.LoggedOut:
			status.observe(event)
			logger.Warnf("Device logged out; pair this account again")
		case *events.OfflineSyncCompleted:
			session.refreshPending.Store(true)
			status.observe(event)
		case events.PermanentDisconnect, *events.Disconnected, *events.OfflineSyncPreview,
			*events.KeepAliveTimeout, *events.KeepAliveRestored:
			status.observe(event)
		}
	})
}
