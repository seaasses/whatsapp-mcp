package main

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
)

func handleMessage(client *whatsmeow.Client, store *MessageStore, msg *events.Message, logger waLog.Logger) error {
	chat := msg.Info.Chat
	raw := msg.RawMessage
	if raw == nil {
		raw = msg.Message
	}
	if raw == nil {
		return nil
	}
	var name string
	if chat.Server == types.GroupServer {
		if err := store.db.QueryRow("SELECT name FROM chats WHERE jid=?", chat.String()).Scan(&name); errors.Is(err, sql.ErrNoRows) || name == "" {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if group, err := client.GetGroupInfo(ctx, chat); err == nil {
				name = group.Name
			}
		}
	} else if !msg.Info.IsFromMe && chat.Server != types.NewsletterServer {
		name = msg.Info.PushName
	}
	return store.ingest(msg.Info.ID, chat.String(), msg.Info.Sender.ToNonAD().String(), name, msg.Info.Timestamp, msg.Info.IsFromMe, raw)
}

func handleHistorySync(client *whatsmeow.Client, store *MessageStore, sync *events.HistorySync, logger waLog.Logger) bool {
	return ingestHistory(client, store, sync, logger, nil)
}

func ingestHistory(client *whatsmeow.Client, store *MessageStore, sync *events.HistorySync, logger waLog.Logger, status *syncTracker) bool {
	var stored, skipped, rejected int
	for _, conversation := range sync.Data.GetConversations() {
		chat, err := types.ParseJID(conversation.GetID())
		if err != nil || chat.User == "" {
			rejected++
			continue
		}
		name := conversation.GetDisplayName()
		if name == "" {
			name = conversation.GetName()
		}
		for _, item := range conversation.GetMessages() {
			web := item.GetMessage()
			if web.GetMessage() == nil {
				skipped++
				continue
			}
			if web.GetMessageTimestamp() == 0 || web.GetKey().GetID() == "" {
				rejected++
				continue
			}
			event, err := client.ParseWebMessage(chat, web)
			if err != nil {
				rejected++
				continue
			}
			if messageType(event.Message) == "protocol" || messageType(event.RawMessage) == "protocol" {
				skipped++
				continue
			}
			err = store.ingest(web.GetKey().GetID(), chat.String(), event.Info.Sender.ToNonAD().String(), name, event.Info.Timestamp, event.Info.IsFromMe, event.RawMessage)
			if status != nil {
				status.recordWrite(messageKey{chat.String(), web.GetKey().GetID()}, err)
			}
			if err != nil {
				logger.Warnf("History write failed: %v", err)
				rejected++
				continue
			}
			stored++
		}
	}
	logger.Infof("History sync complete. Stored %d, skipped %d, rejected %d", stored, skipped, rejected)
	return rejected != 0
}
