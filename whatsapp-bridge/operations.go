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
	"go.mau.fi/whatsmeow/types"
)

type operation struct {
	Action       string   `json:"action"`
	Chat         string   `json:"chat_jid"`
	ID           string   `json:"message_id"`
	Target       string   `json:"target_jid"`
	Participants []string `json:"participants"`
	Text         string   `json:"text"`
	Name         string   `json:"name"`
	Code         string   `json:"code"`
	Number       string   `json:"phone_number"`
	Path         string   `json:"media_path"`
	Duration     int      `json:"duration_seconds"`
	ServerID     int      `json:"server_id"`
	Count        int      `json:"limit"`
	Label        string   `json:"label_id"`
	Color        int      `json:"color"`
	Choices      []string `json:"choices"`
	Enabled      *bool    `json:"enabled"`
	Key          string   `json:"idempotency_key"`
	Preview      bool     `json:"preview"`
	Guard        string   `json:"if_unchanged_since"`
}

type targetMessage struct {
	types.MessageInfo
	Body  string
	Media string
	File  string
}

func (s *MessageStore) target(ctx context.Context, chat types.JID, id string) (targetMessage, error) {
	var m targetMessage
	m.Chat, m.ID = chat, id
	var sender string
	var timestamp int64
	err := s.db.QueryRowContext(ctx, `SELECT sender,is_from_me,unixepoch(timestamp),coalesce(content,''),coalesce(media_type,''),coalesce(filename,'') FROM visible_messages WHERE chat_jid=? AND id=?`, chat.String(), id).Scan(&sender, &m.IsFromMe, &timestamp, &m.Body, &m.Media, &m.File)
	if err != nil {
		return m, fmt.Errorf("message unavailable in selected chat: %w", err)
	}
	m.Timestamp = time.Unix(timestamp, 0)
	m.Sender, err = types.ParseJID(sender)
	if err != nil || m.Sender.User == "" {
		return m, invalid("unknown original sender")
	}
	m.IsGroup = chat.Server == types.GroupServer
	return m, nil
}

func (s *MessageStore) checkGuard(ctx context.Context, chat, guard string) error {
	if guard == "" {
		return nil
	}
	token, value, ok := strings.Cut(guard, ":")
	var valid bool
	err := s.db.QueryRowContext(ctx, `SELECT token=? AND printf('%d',cast(? AS INTEGER))=? AND cast(? AS INTEGER) BETWEEN 0 AND coalesce((SELECT max(seq) FROM changes),0)
 AND NOT EXISTS(SELECT 1 FROM changes WHERE seq>cast(? AS INTEGER) AND (chat_jid=? OR chat_jid IN (SELECT other_jid FROM contact_names WHERE jid=?)) AND kind IN ('message','edited','revoked','deleted_for_me','cleared','deleted_chat','unavailable'))
 FROM stream_identity`, token, value, value, value, value, chat, chat).Scan(&valid)
	if err != nil {
		return err
	}
	if !valid || !ok {
		return invalid("conversation changed or invalid cursor; re-read the conversation before acting")
	}
	return nil
}

func (b *bridgeMCP) localQuery(ctx context.Context, op string, req operation) (object, error) {
	session := b.session.Load()
	switch op {
	case "get_message_info":
		return b.store.messageInfo(ctx, req.Chat, req.ID)
	case "get_capabilities":
		return b.capabilities(ctx, req.Chat)
	}
	tx, err := b.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	d := reader{ctx: ctx, tx: tx}
	if req.Count == 0 {
		req.Count = 100
	}
	var rows []object
	switch op {
	case "list_actions":
		rows, err = d.rows(`SELECT * FROM (SELECT operation,chat_jid,state,result_id AS message_id,updated_at,request_key FROM agent_actions UNION ALL SELECT 'send',chat_jid,state,message_id,updated_at,request_key FROM outgoing_requests)
 WHERE (?='' OR chat_jid=?) AND (?='' OR request_key=?) ORDER BY updated_at DESC LIMIT ?`, req.Chat, req.Chat, req.Key, req.Key, req.Count)
	case "list_calls":
		rows, err = d.rows(`SELECT kind,actor,chat_jid,message_id AS call_id,occurred_ms,detail FROM changes WHERE kind LIKE 'call.%' AND (?='' OR chat_jid=?) ORDER BY seq DESC LIMIT ?`, req.Chat, req.Chat, req.Count)
	case "list_labels":
		rows, err = d.rows(`SELECT chat_jid,id AS message_id,substr(name,7) AS label_id,value FROM attributes WHERE name LIKE 'label:%' AND (?='' OR chat_jid=?) AND (?='' OR name='label:'||?) ORDER BY changed_ms DESC LIMIT ?`, req.Chat, req.Chat, req.Label, req.Label, req.Count)
	default:
		return nil, invalid("unknown local operation")
	}
	return object{"items": rows, "sync_status": session.status()}, err
}

func (b *bridgeMCP) perform(ctx context.Context, op string, r operation) (object, error) {
	session := b.session.Load()
	var chat types.JID
	var err error
	if r.Chat != "" {
		chat, err = recipientJID(r.Chat)
		if err != nil {
			return nil, err
		}
	}
	if op == "chat_action" && r.Chat == "" || op == "message_action" && (r.Chat == "" || r.ID == "") {
		return nil, invalid("target required")
	}
	if r.Chat != "" {
		r.Chat = chat.String()
	}
	if r.Key == "" {
		r.Key = rand.Text()
	}
	if r.Preview {
		preview := object{"state": "preview", "operation": op, "request": r, "idempotency_key": r.Key}
		if cursor, err := readCursor(ctx, b.store.db); err == nil {
			preview["event_cursor"] = cursor
		}
		if r.ID != "" && op != "call_action" {
			m, err := b.store.target(ctx, chat, r.ID)
			if err != nil {
				return nil, err
			}
			preview["target"] = object{"chat_jid": r.Chat, "id": r.ID, "sender": m.Sender.String(), "content": m.Body, "media_type": m.Media}
		}
		if err := b.store.checkGuard(ctx, r.Chat, r.Guard); err != nil {
			return nil, err
		}
		return preview, nil
	}
	raw, _ := json.Marshal(r)
	hash := sha256.Sum256(append([]byte(op), raw...))
	var same bool
	var state string
	var resultID sql.NullString
	err = b.store.db.QueryRowContext(ctx, "SELECT fingerprint=?,state,result_id FROM agent_actions WHERE request_key=?", hash[:], r.Key).Scan(&same, &state, &resultID)
	if err == nil {
		if !same {
			return nil, invalid("key belongs to another operation")
		}
		return object{"state": state, "replayed": true, "result_id": resultID.String, "idempotency_key": r.Key}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if session.health().connection != "connected" {
		return nil, invalid("WhatsApp connection required")
	}
	if err = b.store.checkGuard(ctx, r.Chat, r.Guard); err != nil {
		return nil, err
	}
	_, err = b.store.db.ExecContext(ctx, `INSERT INTO agent_actions(request_key,operation,chat_jid,fingerprint,state) VALUES(?,?,?,?,'unknown')`, r.Key, op+"."+r.Action, r.Chat, hash[:])
	if err != nil {
		return nil, err
	}
	result, err := b.execute(ctx, session, op, chat, r)
	if result == nil {
		result = object{}
	}
	state = "confirmed"
	if failed, ok := result["failed"].(int); ok && failed > 0 {
		state = "partial"
	}
	if err != nil {
		state = "unknown"
		var bad invalid
		if errors.As(err, &bad) {
			state = "not_applied"
		}
		result["error"] = err.Error()
	}
	result["state"], result["idempotency_key"] = state, r.Key
	id, _ := result["result_id"].(string)
	if _, err = b.store.db.Exec("UPDATE agent_actions SET state=?,result_id=?,updated_at=CURRENT_TIMESTAMP WHERE request_key=?", state, id, r.Key); err != nil {
		result["journal_error"] = err.Error()
	}
	return result, nil
}

func (b *bridgeMCP) execute(ctx context.Context, session *linkedSession, op string, chat types.JID, r operation) (object, error) {
	if ctx.Err() != nil || b.session.Load() != session {
		return nil, invalid("session changed or request cancelled")
	}
	client := session.client
	switch op {
	case "message_action", "chat_action":
		return b.conversationAction(ctx, session, chat, r)
	case "group_action":
		return groupAction(ctx, client, chat, r)
	case "channel_action":
		return channelAction(ctx, client, chat, r)
	case "account_action":
		return accountAction(ctx, client, chat, r)
	case "call_action":
		var active bool
		err := b.store.db.QueryRowContext(ctx, `SELECT kind IN ('call.offer','call.notice') FROM changes WHERE actor=? AND message_id=? AND kind LIKE 'call.%' ORDER BY seq DESC LIMIT 1`, r.Chat, r.ID).Scan(&active)
		if err != nil || !active {
			return nil, invalid("no matching incoming call")
		}
		if err := client.RejectCall(ctx, chat, r.ID); err != nil {
			return nil, err
		}
		return nil, b.store.record(change{Kind: "call.rejected", Chat: r.Chat, Actor: r.Chat, ID: r.ID, Source: "agent"})
	}
	return nil, invalid("unknown action")
}

func readCursor(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) (string, error) {
	var cursor string
	err := db.QueryRowContext(ctx, `SELECT token||':'||coalesce((SELECT max(seq) FROM changes),0) FROM stream_identity`).Scan(&cursor)
	return cursor, err
}

func resultForSend(response whatsmeow.SendResponse) object {
	return object{"result_id": response.ID, "server_id": response.ServerID, "timestamp": response.Timestamp}
}

func eventFor(r operation, session *linkedSession) change {
	return change{Kind: r.Action, Chat: r.Chat, ID: r.ID, Actor: session.jid.String(), Source: "agent", At: time.Now()}
}
