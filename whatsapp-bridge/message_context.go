package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/mattn/go-sqlite3"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// Store only agent-useful metadata, never media keys, thumbnails or raw payloads.
type ReplyReference struct {
	ID      string         `json:"id"`
	ChatJID string         `json:"chat_jid"`
	Sender  string         `json:"sender,omitempty"`
	Quoted  *QuotedPreview `json:"quoted,omitempty"`
}

type QuotedPreview struct {
	Content     string `json:"content"`
	MessageType string `json:"message_type"`
}

type MessageMetadata struct {
	MessageType     string          `json:"message_type"`
	ReplyTo         *ReplyReference `json:"reply_to,omitempty"`
	Mentions        []string        `json:"mentions"`
	IsForwarded     bool            `json:"is_forwarded"`
	ForwardingScore uint32          `json:"forwarding_score,omitempty"`
	IsEphemeral     bool            `json:"is_ephemeral"`
	IsViewOnce      bool            `json:"is_view_once"`
	Expiration      uint32          `json:"expiration_seconds,omitempty"`
	MimeType        string          `json:"mime_type,omitempty"`
	Duration        uint32          `json:"duration_seconds,omitempty"`
	IsVoiceNote     bool            `json:"is_voice_note,omitempty"`
}

func (store *MessageStore) initContextSchema() error {
	_, err := store.db.Exec(`
		CREATE TABLE IF NOT EXISTS message_metadata (
			id TEXT NOT NULL, chat_jid TEXT NOT NULL, metadata_json TEXT NOT NULL,
			reply_to_id TEXT, reply_to_chat_jid TEXT,
			PRIMARY KEY (id, chat_jid)
		);
		CREATE INDEX IF NOT EXISTS message_reply_idx ON message_metadata(reply_to_chat_jid, reply_to_id);
		CREATE INDEX IF NOT EXISTS message_timeline_idx ON messages(chat_jid, timestamp, id);
		CREATE INDEX IF NOT EXISTS message_time_jd ON messages(chat_jid,julianday(timestamp),id);
        CREATE INDEX IF NOT EXISTS global_time_jd ON messages(julianday(timestamp),chat_jid,id);
        CREATE TABLE IF NOT EXISTS message_reactions (
			chat_jid TEXT NOT NULL, message_id TEXT NOT NULL, sender TEXT NOT NULL,
			is_from_me BOOLEAN NOT NULL, emoji TEXT NOT NULL, timestamp_ms INTEGER NOT NULL,
			PRIMARY KEY (chat_jid, message_id, sender)
		);
	`)
	return err
}

func unwrapMessage(msg *waProto.Message) (*waProto.Message, bool, bool) {
	ephemeral, viewOnce := false, false
	for depth := 0; msg != nil && depth < 16; depth++ {
		var inner *waProto.Message
		switch {
		case msg.GetDeviceSentMessage() != nil:
			inner = msg.GetDeviceSentMessage().GetMessage()
		case msg.GetEphemeralMessage() != nil:
			ephemeral = true
			inner = msg.GetEphemeralMessage().GetMessage()
		case msg.GetViewOnceMessage() != nil:
			viewOnce = true
			inner = msg.GetViewOnceMessage().GetMessage()
		case msg.GetViewOnceMessageV2() != nil:
			viewOnce = true
			inner = msg.GetViewOnceMessageV2().GetMessage()
		case msg.GetViewOnceMessageV2Extension() != nil:
			viewOnce = true
			inner = msg.GetViewOnceMessageV2Extension().GetMessage()
		case msg.GetDocumentWithCaptionMessage() != nil:
			inner = msg.GetDocumentWithCaptionMessage().GetMessage()
		case msg.GetLottieStickerMessage() != nil:
			inner = msg.GetLottieStickerMessage().GetMessage()
		}
		if inner == nil {
			break
		}
		msg = inner
	}
	return msg, ephemeral, viewOnce
}

// Inspect only immediate content fields. Never recurse into quoted messages,
// whose own reply/forwarding context belongs to a different message.
func extractContextInfo(msg *waProto.Message) *waProto.ContextInfo {
	if msg == nil {
		return nil
	}
	var result *waProto.ContextInfo
	msg.ProtoReflect().Range(func(fd protoreflect.FieldDescriptor, value protoreflect.Value) bool {
		if fd.Kind() != protoreflect.MessageKind || fd.IsList() || fd.IsMap() {
			return true
		}
		if content, ok := value.Message().Interface().(interface{ GetContextInfo() *waProto.ContextInfo }); ok {
			result = content.GetContextInfo()
		}
		return result == nil
	})
	return result
}

func messageType(msg *waProto.Message) string {
	if msg == nil {
		return "unknown"
	}
	switch {
	case msg.GetConversation() != "" || msg.GetExtendedTextMessage() != nil:
		return "text"
	case msg.GetImageMessage() != nil:
		return "image"
	case msg.GetVideoMessage() != nil:
		return "video"
	case msg.GetAudioMessage() != nil:
		return "audio"
	case msg.GetDocumentMessage() != nil:
		return "document"
	case msg.GetStickerMessage() != nil:
		return "sticker"
	case msg.GetLocationMessage() != nil || msg.GetLiveLocationMessage() != nil:
		return "location"
	case msg.GetContactMessage() != nil || msg.GetContactsArrayMessage() != nil:
		return "contact"
	case msg.GetAlbumMessage() != nil:
		return "album"
	case msg.GetOrderMessage() != nil:
		return "order"
	case msg.GetEventMessage() != nil:
		return "event"
	case msg.GetPollUpdateMessage() != nil:
		return "vote"
	case msg.GetReactionMessage() != nil:
		return "reaction"
	case msg.GetProtocolMessage() != nil || msg.GetEditedMessage() != nil:
		return "protocol"
	case msg.GetPollCreationMessage() != nil || msg.GetPollCreationMessageV2() != nil || msg.GetPollCreationMessageV3() != nil:
		return "poll"
	case msg.GetInteractiveMessage() != nil || msg.GetButtonsMessage() != nil || msg.GetListMessage() != nil || msg.GetTemplateMessage() != nil:
		return "interactive"
	case msg.GetButtonsResponseMessage() != nil || msg.GetListResponseMessage() != nil || msg.GetTemplateButtonReplyMessage() != nil || msg.GetInteractiveResponseMessage() != nil:
		return "interactive_response"
	default:
		return "unknown"
	}
}

func extractMessageMetadata(raw *waProto.Message, chatJID string) (*waProto.Message, MessageMetadata) {
	msg, ephemeral, viewOnce := unwrapMessage(raw)
	meta := MessageMetadata{MessageType: messageType(msg), Mentions: []string{}, IsEphemeral: ephemeral, IsViewOnce: viewOnce}
	if ctx := extractContextInfo(msg); ctx != nil {
		meta.Mentions = append(meta.Mentions, ctx.GetMentionedJID()...)
		meta.IsForwarded = ctx.GetIsForwarded()
		meta.ForwardingScore = ctx.GetForwardingScore()
		meta.Expiration = ctx.GetExpiration()
		if ctx.GetStanzaID() != "" {
			parentChat := ctx.GetRemoteJID()
			if parentChat == "" {
				parentChat = chatJID
			}
			meta.ReplyTo = &ReplyReference{ID: ctx.GetStanzaID(), ChatJID: parentChat, Sender: ctx.GetParticipant()}
			if quote := ctx.GetQuotedMessage(); quote != nil {
				quote, _, _ = unwrapMessage(quote)
				meta.ReplyTo.Quoted = &QuotedPreview{Content: extractTextContent(quote), MessageType: messageType(quote)}
			}
		}
	}
	switch {
	case msg.GetImageMessage() != nil:
		meta.MimeType = msg.GetImageMessage().GetMimetype()
	case msg.GetVideoMessage() != nil:
		meta.MimeType = msg.GetVideoMessage().GetMimetype()
		meta.Duration = msg.GetVideoMessage().GetSeconds()
	case msg.GetAudioMessage() != nil:
		meta.MimeType = msg.GetAudioMessage().GetMimetype()
		meta.Duration = msg.GetAudioMessage().GetSeconds()
		meta.IsVoiceNote = msg.GetAudioMessage().GetPTT()
	case msg.GetDocumentMessage() != nil:
		meta.MimeType = msg.GetDocumentMessage().GetMimetype()
	case msg.GetStickerMessage() != nil:
		meta.MimeType = msg.GetStickerMessage().GetMimetype()
	}
	return msg, meta
}

// Both history sync and live delivery use the same decoder and atomic write.
func (store *MessageStore) StoreIncoming(id, chatJID, sender string, timestamp time.Time, isFromMe bool, raw *waProto.Message) error {
	return store.ingest(id, chatJID, sender, "", timestamp, isFromMe, raw)
}

func (store *MessageStore) ingest(id, chatJID, sender, name string, timestamp time.Time, isFromMe bool, raw *waProto.Message) error {
	return store.ingestFrom("live", id, chatJID, sender, name, timestamp, isFromMe, raw)
}

func (store *MessageStore) ingestFrom(source, id, chatJID, sender, name string, timestamp time.Time, isFromMe bool, raw *waProto.Message) error {
	if chatJID == "" || timestamp.IsZero() {
		return errors.New("missing message identity or timestamp")
	}
	msg, meta := extractMessageMetadata(raw, chatJID)
	if inner := msg.GetEditedMessage().GetMessage(); inner != nil {
		msg = inner
	}
	if control := msg.GetProtocolMessage(); control != nil && control.Type != nil && control.GetKey().GetID() != "" {
		at := timestamp
		if control.GetTimestampMS() > 0 {
			at = time.UnixMilli(control.GetTimestampMS())
		}
		e := change{Chat: chatJID, ID: control.GetKey().GetID(), Actor: sender, Source: source, At: at}
		switch control.GetType() {
		case waProto.ProtocolMessage_REVOKE:
			e.Kind = "revoked"
			return store.revise(e, "", true)
		case waProto.ProtocolMessage_MESSAGE_EDIT:
			e.Kind = "edited"
			return store.revise(e, extractTextContent(control.GetEditedMessage()), false)
		}
	}
	if id == "" {
		return errors.New("empty message ID")
	}
	if meta.IsViewOnce || meta.Expiration > 0 && timestamp.Add(time.Duration(meta.Expiration)*time.Second).Before(time.Now()) {
		return store.revise(change{Kind: "unavailable", Chat: chatJID, ID: id, Actor: sender, Source: source, At: timestamp}, "", true)
	}
	if msg == nil || meta.MessageType == "protocol" {
		return nil
	}
	store.writeMu.Lock()
	defer store.writeMu.Unlock()
	for attempt := 0; ; attempt++ {
		err := store.ingestOnce(source, id, chatJID, sender, name, timestamp, isFromMe, msg, meta)
		var sqliteErr sqlite3.Error
		if attempt >= 2 || !errors.As(err, &sqliteErr) || (sqliteErr.Code != sqlite3.ErrBusy && sqliteErr.Code != sqlite3.ErrLocked) {
			return err
		}
		time.Sleep(time.Duration(attempt+1) * 50 * time.Millisecond)
	}
}

func (store *MessageStore) ingestOnce(source, id, chatJID, sender, name string, timestamp time.Time, isFromMe bool, msg *waProto.Message, meta MessageMetadata) error {
	tx, err := store.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := storeChat(tx, chatJID, name, timestamp); err != nil {
		return err
	}
	if reaction := msg.GetReactionMessage(); reaction != nil {
		if reaction.GetKey().GetID() == "" {
			return nil
		}
		ts := reaction.GetSenderTimestampMS()
		if ts == 0 {
			ts = timestamp.UnixMilli()
		}
		// Empty emoji is a tombstone: an older sync must not resurrect a removed reaction.
		result, err := tx.Exec(`INSERT INTO message_reactions
			(chat_jid, message_id, sender, is_from_me, emoji, timestamp_ms) VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT(chat_jid, message_id, sender) DO UPDATE SET
			emoji=excluded.emoji, timestamp_ms=excluded.timestamp_ms, is_from_me=excluded.is_from_me
			WHERE excluded.timestamp_ms > message_reactions.timestamp_ms`,
			chatJID, reaction.GetKey().GetID(), sender, isFromMe, reaction.GetText(), ts)
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n > 0 {
			e := change{Kind: "reaction", Chat: chatJID, ID: reaction.GetKey().GetID(), Actor: sender, Source: source, At: time.UnixMilli(ts), Detail: object{"emoji": reaction.GetText(), "mine": isFromMe}}
			if err := e.save(tx); err != nil {
				return err
			}
		}
		return tx.Commit()
	}
	content := extractTextContent(msg)
	mediaType, filename, url, mediaKey, sha, encSHA, length := extractMediaInfo(msg)
	if content == "" && mediaType == "" {
		content = fmt.Sprintf("[%s message]", meta.MessageType)
	}
	if meta.Expiration > 0 {
		if _, err := tx.Exec("INSERT OR IGNORE INTO lifetime(chat_jid,id,expires) VALUES(?,?,?)", chatJID, id, timestamp.Unix()+int64(meta.Expiration)); err != nil {
			return err
		}
	}
	var existing string
	err = tx.QueryRow("SELECT metadata_json FROM message_metadata WHERE chat_jid=? AND id=?", chatJID, id).Scan(&existing)
	if err == nil {
		var old MessageMetadata
		if err := json.Unmarshal([]byte(existing), &old); err != nil {
			return err
		}
		if meta.MessageType == "unknown" || (meta.MessageType == "text" && old.MimeType != "") {
			meta.MessageType = old.MessageType
		}
		if len(meta.Mentions) == 0 && len(old.Mentions) > 0 {
			meta.Mentions = old.Mentions
		}
		meta.IsForwarded = meta.IsForwarded || old.IsForwarded
		meta.IsViewOnce = meta.IsViewOnce || old.IsViewOnce
		meta.IsEphemeral = meta.IsEphemeral || old.IsEphemeral
		if meta.ReplyTo == nil {
			meta.ReplyTo = old.ReplyTo
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	} else {
		var exists bool
		err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM messages WHERE id=? AND chat_jid IN (?,(SELECT other_jid FROM contact_names WHERE jid=?))) OR EXISTS(SELECT 1 FROM revisions WHERE chat_jid=? AND id=? AND removed=1)`, id, chatJID, chatJID, chatJID, id).Scan(&exists)
		if err != nil {
			return err
		}
		if !exists {
			e := change{Kind: "message", Chat: chatJID, ID: id, Actor: sender, Source: source, At: timestamp, Detail: object{"mine": isFromMe, "type": meta.MessageType}}
			if err = e.save(tx); err != nil {
				return err
			}
		}
	}
	if order := msg.GetOrderMessage(); order != nil && order.GetToken() != "" {
		if _, err = tx.Exec("INSERT OR REPLACE INTO order_references(chat_jid,id,order_id,token) VALUES(?,?,?,?)", chatJID, id, order.GetOrderID(), order.GetToken()); err != nil {
			return err
		}
	}
	if structured := structuredContent(msg); structured != nil {
		if _, err := setAttribute(tx, chatJID, id, "content", structured, timestamp); err != nil {
			return err
		}
	}
	data, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	_, err = tx.Exec(`INSERT INTO messages
		(id, chat_jid, sender, content, timestamp, is_from_me, media_type, filename, url, media_key, file_sha256, file_enc_sha256, file_length)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id, chat_jid) DO UPDATE SET
		sender=coalesce(nullif(excluded.sender,''),messages.sender),
        content=CASE WHEN excluded.content IN ('','[unknown message]') AND messages.content!='' THEN messages.content ELSE excluded.content END,
        media_type=coalesce(nullif(excluded.media_type,''),messages.media_type),
		filename=COALESCE(NULLIF(messages.filename, ''), excluded.filename), url=coalesce(nullif(excluded.url,''),messages.url),media_key=coalesce(excluded.media_key,messages.media_key),
		file_sha256=coalesce(excluded.file_sha256,messages.file_sha256), file_enc_sha256=coalesce(excluded.file_enc_sha256,messages.file_enc_sha256), file_length=coalesce(nullif(excluded.file_length,0),messages.file_length)`,
		id, chatJID, sender, content, timestamp, isFromMe, mediaType, filename, url, mediaKey, sha, encSHA, length)
	if err != nil {
		return err
	}
	var replyID, replyChat string
	if meta.ReplyTo != nil {
		replyID, replyChat = meta.ReplyTo.ID, meta.ReplyTo.ChatJID
	}
	_, err = tx.Exec(`INSERT INTO message_metadata(id, chat_jid, metadata_json, reply_to_id, reply_to_chat_jid)
		VALUES (?, ?, ?, ?, ?) ON CONFLICT(id, chat_jid) DO UPDATE SET
		metadata_json=json_patch(message_metadata.metadata_json,excluded.metadata_json),
        reply_to_id=coalesce(nullif(excluded.reply_to_id,''),message_metadata.reply_to_id),
        reply_to_chat_jid=coalesce(nullif(excluded.reply_to_chat_jid,''),message_metadata.reply_to_chat_jid)`,
		id, chatJID, string(data), replyID, replyChat)
	if err != nil {
		return err
	}
	if isFromMe {
		if _, err := tx.Exec("UPDATE outgoing_requests SET state='confirmed',updated_at=CURRENT_TIMESTAMP WHERE state='unknown' AND message_id=? AND chat_jid=?", id, chatJID); err != nil {
			return err
		}
	}
	return tx.Commit()
}
