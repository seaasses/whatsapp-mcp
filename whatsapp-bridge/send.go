package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

type SendMessageRequest struct {
	richFields
	Guard     string `json:"if_unchanged_since,omitempty"`
	Recipient string `json:"recipient"`
	Message   string `json:"message"`
	MediaPath string `json:"media_path,omitempty"`
	ReplyID   string `json:"reply_to_message_id,omitempty"`
	ReplyChat string `json:"reply_to_chat_jid,omitempty"`
	Key       string `json:"idempotency_key,omitempty"`
	Preview   bool   `json:"preview,omitempty"`
	Voice     bool   `json:"-"`
}

type sendClient interface {
	GenerateMessageID() types.MessageID
	Upload(context.Context, []byte, whatsmeow.MediaType) (whatsmeow.UploadResponse, error)
	SendMessage(context.Context, types.JID, *waProto.Message, ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error)
}

const outgoingSchema = `CREATE TABLE IF NOT EXISTS outgoing_requests (
 request_key TEXT PRIMARY KEY, fingerprint BLOB NOT NULL, chat_jid TEXT NOT NULL,
 message_id TEXT NOT NULL, state TEXT NOT NULL, updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
);`

func recipientJID(value string) (types.JID, error) {
	value = strings.TrimSpace(value)
	if !strings.Contains(value, "@") {
		number := phoneDigits(value)
		if number == "" {
			return types.EmptyJID, errors.New("use a complete phone number or chat JID")
		}
		return types.NewJID(number, types.DefaultUserServer), nil
	}
	jid, err := types.ParseJID(value)
	if err != nil || jid.User == "" || jid.Server == "" || jid.String() != value {
		return types.EmptyJID, errors.New("invalid recipient JID")
	}
	return jid, nil
}

// Build the quote from the account's own history. Callers cannot supply a
// different author's identity or fabricated quote text.
func (s *MessageStore) quote(ctx context.Context, req SendMessageRequest, chat types.JID, own types.JID) (*waProto.ContextInfo, error) {
	if req.ReplyID == "" {
		if req.ReplyChat != "" {
			return nil, errors.New("missing reply_to_message_id")
		}
		return nil, nil
	}
	if req.Private {
		var err error
		chat, err = recipientJID(req.ReplyChat)
		if err != nil {
			return nil, err
		}
	}
	if req.ReplyChat != "" && req.ReplyChat != chat.String() {
		return nil, errors.New("use the quoted message's original chat JID as recipient")
	}
	var sender, content, kind, name string
	var mine bool
	err := s.db.QueryRowContext(ctx, `SELECT sender,is_from_me,coalesce(content,''),coalesce(media_type,''),coalesce(filename,'') FROM visible_messages WHERE chat_jid=? AND id=?`, chat.String(), req.ReplyID).Scan(&sender, &mine, &content, &kind, &name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errors.New("quoted message not found in recipient chat")
	}
	if err != nil {
		return nil, err
	}
	if mine {
		sender = own.ToNonAD().String()
	} else if chat.Server == types.DefaultUserServer || chat.Server == types.HiddenUserServer {
		sender = chat.String()
	}
	author, err := types.ParseJID(sender)
	if err != nil || author.User == "" || author.Server == types.GroupServer || !strings.Contains(sender, "@") {
		return nil, errors.New("unknown original author")
	}
	q := &waProto.Message{}
	switch kind {
	case "image":
		q.ImageMessage = &waProto.ImageMessage{Caption: &content}
	case "video":
		q.VideoMessage = &waProto.VideoMessage{Caption: &content}
	case "document":
		q.DocumentMessage = &waProto.DocumentMessage{FileName: &name, Caption: &content}
	case "audio":
		q.AudioMessage = &waProto.AudioMessage{PTT: proto.Bool(true)}
	case "sticker":
		q.StickerMessage = &waProto.StickerMessage{}
	default:
		q.Conversation = &content
	}
	ctxInfo := &waProto.ContextInfo{StanzaID: &req.ReplyID, Participant: proto.String(author.ToNonAD().String()), QuotedMessage: q}
	if req.Private {
		ctxInfo.RemoteJID = &req.ReplyChat
	}
	return ctxInfo, nil
}

func (b *bridgeMCP) send(ctx context.Context, req SendMessageRequest) (object, error) {
	session := b.session.Load()
	own := session.jid
	if session.client != nil && session.client.Store != nil && strings.HasSuffix(req.Recipient, "@lid") {
		if lid := session.client.Store.GetLID(); !lid.IsEmpty() {
			own = lid.ToNonAD()
		}
	}
	var transport sendClient = session.client
	if strings.HasSuffix(req.Recipient, "@newsletter") {
		transport = &channelSender{Client: session.client}
	}
	return b.store.send(ctx, req, transport, own, func() bool { return b.session.Load() == session && session.health().connection == "connected" })
}

func (s *MessageStore) send(ctx context.Context, req SendMessageRequest, client sendClient, own types.JID, ready func() bool) (object, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	chat, err := recipientJID(req.Recipient)
	if err != nil {
		return nil, err
	}
	if req.Message == "" && req.MediaPath == "" && req.Kind == "" {
		return nil, errors.New("missing message or file")
	}
	if req.Key == "" {
		req.Key = rand.Text()
	}
	if len(req.Key) > 200 {
		return nil, errors.New("idempotency key too long")
	}
	result := object{"idempotency_key": req.Key, "chat_jid": chat.String(), "success": false}
	fields := []any{chat.String(), req.Message, req.MediaPath, req.ReplyID, req.ReplyChat, req.Voice}
	if req.Kind != "" || req.Parent != "" || req.Forward || req.Private || len(req.Mentions) > 0 {
		fields = append(fields, req.richFields, req.Private, req.Forward)
	}
	fingerprintData, _ := json.Marshal(fields)
	fingerprint := sha256.Sum256(fingerprintData)
	if !req.Preview {
		var matches bool
		var state, id string
		err = s.db.QueryRowContext(ctx, "SELECT fingerprint=?,state,message_id FROM outgoing_requests WHERE request_key=?", fingerprint[:], req.Key).Scan(&matches, &state, &id)
		if err == nil {
			if !matches {
				return nil, errors.New("key already used for a different request")
			}
			result["state"], result["message_id"], result["replayed"] = state, id, true
			result["success"] = state == "confirmed"
			result["message"] = "Existing request: " + state
			return result, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	guardChat := chat.String()
	if req.Private {
		guardChat = req.SourceChat
	}
	if err := s.checkGuard(ctx, guardChat, req.Guard); err != nil {
		return nil, err
	}
	quote, err := s.quote(ctx, req, chat, own)
	if err != nil {
		return nil, err
	}
	if quote != nil {
		result["reply_to"] = object{"id": req.ReplyID, "chat_jid": guardChat, "sender": quote.GetParticipant(), "content": extractTextContent(quote.QuotedMessage), "message_type": messageType(quote.QuotedMessage)}
	}
	if req.Forward || len(req.Mentions) > 0 {
		if quote == nil {
			quote = &waProto.ContextInfo{}
		}
		if req.Forward {
			quote.IsForwarded = proto.Bool(true)
			quote.ForwardingScore = proto.Uint32(1)
		}
		users, err := userJIDs(req.Mentions)
		if err != nil {
			return nil, err
		}
		for _, user := range users {
			quote.MentionedJID = append(quote.MentionedJID, user.String())
		}
	}
	if req.Preview {
		result["content"] = req.Message
		result["details"] = req.richFields
		result["media_path"] = req.MediaPath
		result["event_cursor"], err = readCursor(ctx, s.db)
		if err != nil {
			return nil, err
		}
		var name string
		if err := s.db.QueryRowContext(ctx, "SELECT coalesce(name,'') FROM directory WHERE jid=?", chat.String()).Scan(&name); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		result["recipient_name"], result["state"], result["success"] = name, "preview", true
		return result, nil
	}
	fail := func(err error) (object, error) {
		result["state"], result["message"] = "not_sent", err.Error()
		return result, nil
	}
	if !ready() {
		return fail(errors.New("WhatsApp is not connected"))
	}
	msg, err := outgoingMessage(ctx, client, req, quote)
	if err != nil {
		return fail(err)
	}
	if !ready() {
		return fail(errors.New("connection changed before sending"))
	}
	if err := s.checkGuard(ctx, guardChat, req.Guard); err != nil {
		return fail(err)
	}
	if req.Parent != "" {
		attachAlbum(req, msg, chat)
	}
	id := client.GenerateMessageID()
	// Reserve before dispatch. A crash or timeout leaves an uncertain outcome
	// that must never be retried automatically.
	inserted, err := s.db.ExecContext(ctx, `INSERT INTO outgoing_requests(request_key,fingerprint,chat_jid,message_id,state) VALUES(?,?,?,?,'unknown') ON CONFLICT(request_key) DO NOTHING`, req.Key, fingerprint[:], chat.String(), id)
	if err != nil {
		return fail(err)
	}
	if n, _ := inserted.RowsAffected(); n == 0 {
		return nil, errors.New("request already reserved, check send status using the same key")
	}
	result["message_id"] = id
	if err = ctx.Err(); err == nil {
		err = s.checkGuard(ctx, guardChat, req.Guard)
	}
	if err != nil {
		_, _ = s.db.Exec("DELETE FROM outgoing_requests WHERE request_key=? AND message_id=?", req.Key, id)
		return fail(err)
	}
	resp, err := client.SendMessage(ctx, chat, msg, whatsmeow.SendRequestExtra{ID: id})
	if err != nil {
		result["state"], result["message"] = "unknown", "Delivery uncertain. Check this request before retrying: "+err.Error()
		return result, nil
	}
	if resp.ServerID > 0 {
		result["server_id"] = resp.ServerID
	}
	if resp.ID != "" {
		id = resp.ID
	}
	result["state"], result["success"], result["message_id"] = "confirmed", true, id
	result["message"] = fmt.Sprintf("Message sent to %s", chat)
	if _, err := s.db.Exec("UPDATE outgoing_requests SET state='confirmed',message_id=?,updated_at=CURRENT_TIMESTAMP WHERE request_key=?", id, req.Key); err != nil {
		result["confirmation_error"] = err.Error()
	}
	stamp := resp.Timestamp
	if stamp.IsZero() {
		stamp = time.Now()
	}
	if err := s.ingestFrom("agent", id, chat.String(), own.ToNonAD().String(), "", stamp, true, msg); err != nil {
		result["history_error"] = err.Error()
	}
	return result, nil
}
