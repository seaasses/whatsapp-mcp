package main

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"go.mau.fi/whatsmeow/types"
)

type backfillRequest struct {
	Chat      string `json:"chat_jid"`
	RequestID string `json:"request_id"`
	After     string `json:"after"`
	Count     int    `json:"count"`
}

const backfillSchema = `CREATE TABLE IF NOT EXISTS history_requests(
 request_id TEXT PRIMARY KEY,chat_jid TEXT NOT NULL,anchor_id TEXT NOT NULL,anchor_time TIMESTAMP NOT NULL,
 lower_bound TEXT NOT NULL, requested_count INTEGER NOT NULL,created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
);`

func (b *bridgeMCP) backfill(ctx context.Context, r backfillRequest) (object, error) {
	session := b.session.Load()
	if r.Chat == "" {
		return nil, errors.New("missing chat JID")
	}
	if r.RequestID != "" {
		return b.store.backfillStatus(ctx, r.Chat, r.RequestID)
	}
	if r.Count == 0 {
		r.Count = 50
	}
	if r.Count < 1 || r.Count > 100 {
		return nil, errors.New("count must be 1 to 100")
	}
	if r.After != "" {
		after, err := time.Parse(time.RFC3339, r.After)
		if err != nil {
			after, err = time.ParseInLocation("2006-01-02 15:04:05", r.After, time.Local)
		}
		if err != nil {
			return nil, errors.New("invalid lower bound")
		}
		r.After = after.Format(time.RFC3339)
	}
	chat, err := types.ParseJID(r.Chat)
	if err != nil || chat.User == "" {
		return nil, errors.New("invalid chat JID")
	}
	var info types.MessageInfo
	info.Chat = chat
	err = b.store.db.QueryRowContext(ctx, `SELECT id,is_from_me,timestamp FROM visible_messages WHERE chat_jid=? AND (?='' OR julianday(timestamp)>julianday(?)) ORDER BY julianday(timestamp),id LIMIT 1`, r.Chat, r.After, r.After).Scan(&info.ID, &info.IsFromMe, &info.Timestamp)
	if err != nil {
		return nil, err
	}
	if session.health().connection != "connected" {
		return nil, errors.New("waiting for WhatsApp connection")
	}
	response, err := session.client.SendPeerMessage(ctx, session.client.BuildHistorySyncRequest(&info, r.Count))
	if err != nil {
		return nil, err
	}
	_, err = b.store.db.Exec(`INSERT INTO history_requests(request_id,chat_jid,anchor_id,anchor_time,lower_bound,requested_count) VALUES(?,?,?,?,?,?)`, response.ID, r.Chat, info.ID, info.Timestamp, r.After, r.Count)
	if err != nil {
		return nil, err
	}
	return b.store.backfillStatus(ctx, r.Chat, response.ID)
}

// Progress is measured against this request's chat and anchor only. A late
// import may advance multiple requests, so avoid inferring batch completion.
func (s *MessageStore) backfillStatus(ctx context.Context, chat, id string) (object, error) {
	var anchor, after string
	var stamp, created time.Time
	var count int
	err := s.db.QueryRowContext(ctx, `SELECT anchor_id,anchor_time,lower_bound,requested_count,created_at FROM history_requests WHERE chat_jid=? AND request_id=?`, chat, id).Scan(&anchor, &stamp, &after, &count, &created)
	if err != nil {
		return nil, err
	}
	var oldest sql.NullString
	var added int
	err = s.db.QueryRowContext(ctx, `SELECT strftime('%Y-%m-%dT%H:%M:%SZ',min(julianday(timestamp))),count(*) FROM visible_messages WHERE chat_jid=? AND (?='' OR julianday(timestamp)>julianday(?)) AND julianday(timestamp)<julianday(?)`, chat, after, after, stamp).Scan(&oldest, &added)
	if err != nil {
		return nil, err
	}
	state := "waiting"
	if added > 0 {
		state = "progress"
	} else if time.Since(created) > 2*time.Minute {
		state = "unconfirmed"
	}
	return object{"chat": chat, "request_id": id, "anchor_id": anchor, "anchor_time": stamp, "count": count, "older_messages": added, "oldest": oldest.String, "state": state}, nil
}
