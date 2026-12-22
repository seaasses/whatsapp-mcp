package main

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

//go:embed agent.sql
var agentSchema string

type change struct {
	Kind   string
	Chat   string
	ID     string
	Actor  string
	Source string
	At     time.Time
	Detail object
}

func (e change) save(tx *sql.Tx) error {
	if e.Source == "" {
		e.Source = "live"
	}
	if e.At.IsZero() {
		e.At = time.Now()
	}
	raw, err := json.Marshal(e.Detail)
	if err != nil {
		return err
	}
	_, err = tx.Exec(`INSERT OR IGNORE INTO changes(kind,chat_jid,message_id,actor,source,occurred_ms,observed_ms,detail)
 VALUES(?,?,?,?,?,?,?,?)`, e.Kind, e.Chat, e.ID, e.Actor, e.Source, e.At.UnixMilli(), time.Now().UnixMilli(), string(raw))
	return err
}

func (s *MessageStore) update(fn func(*sql.Tx) error) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *MessageStore) record(e change) error { return s.update(e.save) }

func setAttribute(tx *sql.Tx, chat, id, name string, value any, at time.Time) (bool, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return false, err
	}
	result, err := tx.Exec(`INSERT INTO attributes(chat_jid,id,name,value,changed_ms) VALUES(?,?,?,?,?)
 ON CONFLICT(chat_jid,id,name) DO UPDATE SET value=excluded.value,changed_ms=excluded.changed_ms
 WHERE excluded.changed_ms>=attributes.changed_ms`, chat, id, name, string(raw), at.UnixMilli())
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n > 0, err
}

func (s *MessageStore) revise(e change, body string, removed bool) error {
	if e.ID == "" {
		return errors.New("update missing message ID")
	}
	return s.update(func(tx *sql.Tx) error {
		var linked string
		err := tx.QueryRow("SELECT other_jid FROM contact_names WHERE jid=?", e.Chat).Scan(&linked)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		changed := false
		for _, jid := range []string{e.Chat, linked} {
			if jid == "" {
				continue
			}
			r, err := tx.Exec(`INSERT INTO revisions(chat_jid,id,changed_ms,removed,body) VALUES(?,?,?,?,?)
 ON CONFLICT(chat_jid,id) DO UPDATE SET changed_ms=excluded.changed_ms,removed=excluded.removed,body=excluded.body
 WHERE revisions.removed=0 AND (excluded.removed OR excluded.changed_ms>revisions.changed_ms)`, jid, e.ID, e.At.UnixMilli(), removed, body)
			if err != nil {
				return err
			}
			n, _ := r.RowsAffected()
			changed = changed || n > 0
		}
		if !changed {
			return nil
		}
		return e.save(tx)
	})
}

type eventQuery struct {
	Cursor  string `json:"cursor"`
	Chat    string `json:"chat_jid"`
	Kind    string `json:"kind"`
	Source  string `json:"source"`
	Limit   int    `json:"limit"`
	Timeout int    `json:"timeout_seconds"`
}

func (s *MessageStore) readEvents(ctx context.Context, q eventQuery, wait bool) (object, error) {
	var token string
	if err := s.db.QueryRowContext(ctx, "SELECT token FROM stream_identity").Scan(&token); err != nil {
		return nil, err
	}
	if q.Limit == 0 {
		q.Limit = 100
	}
	if q.Limit < 1 || q.Limit > 500 || q.Timeout < 0 || q.Timeout > 60 {
		return nil, invalid("invalid event bounds")
	}
	if q.Timeout == 0 {
		q.Timeout = 20
	}
	var after int64
	if q.Cursor != "" && q.Cursor != "latest" {
		prefix, value, ok := strings.Cut(q.Cursor, ":")
		n, err := strconv.ParseInt(value, 10, 64)
		if !ok || prefix != token || err != nil || n < 0 {
			return nil, invalid("invalid or foreign cursor; rebuild state and obtain the latest cursor")
		}
		after = n
	}
	if q.Cursor == "latest" {
		if err := s.db.QueryRowContext(ctx, "SELECT coalesce(max(seq),0) FROM changes").Scan(&after); err != nil {
			return nil, err
		}
	}
	deadline := time.Now().Add(time.Duration(q.Timeout) * time.Second)
	for {
		page, err := s.eventPage(ctx, token, q, after)
		if err != nil {
			return nil, err
		}
		if !wait || len(page["events"].([]object)) > 0 || time.Now().After(deadline) {
			return page, nil
		}
		after = page["through"].(int64)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
}

func (s *MessageStore) eventPage(ctx context.Context, token string, q eventQuery, after int64) (object, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var through int64
	if err := tx.QueryRow("SELECT coalesce(max(seq),0) FROM changes").Scan(&through); err != nil {
		return nil, err
	}
	if through < after {
		return nil, invalid("cursor ahead of this store; rebuild state")
	}
	d := reader{ctx: ctx, tx: tx}
	query := "SELECT seq,kind,chat_jid,message_id,actor,source,occurred_ms,observed_ms,detail FROM changes WHERE seq>?"
	args := []any{after}
	if q.Chat != "" {
		linked, err := d.linked(q.Chat)
		if err != nil {
			return nil, err
		}
		query += " AND (chat_jid=? OR (chat_jid=? AND chat_jid!=''))"
		args = append(args, q.Chat, linked)
	}
	if q.Kind != "" {
		query += " AND kind=?"
		args = append(args, q.Kind)
	}
	if q.Source != "" {
		query += " AND source=?"
		args = append(args, q.Source)
	}
	rows, err := d.rows(query+" ORDER BY seq LIMIT ?", append(args, q.Limit+1)...)
	if err != nil {
		return nil, err
	}
	more := len(rows) > q.Limit
	if more {
		rows = rows[:q.Limit]
		through = rows[len(rows)-1]["seq"].(int64)
	}
	for _, r := range rows {
		var detail object
		if err := json.Unmarshal([]byte(r["detail"].(string)), &detail); err != nil {
			return nil, err
		}
		r["detail"] = detail
	}
	return object{"events": rows, "through": through, "next_cursor": fmt.Sprintf("%s:%d", token, through), "has_more": more, "coverage": "observed_since_journal_creation"}, nil
}

func (s *MessageStore) messageInfo(ctx context.Context, chat, id string) (object, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	d := reader{ctx: ctx, tx: tx}
	state, err := d.rows(`SELECT m.id,m.chat_jid,m.is_from_me,m.sender,replace(m.timestamp,' ','T') AS timestamp,
 r.changed_ms,coalesce(r.removed,0) AS removed,l.expires AS expires_at,
 EXISTS(SELECT 1 FROM visible_messages v WHERE v.chat_jid=m.chat_jid AND v.id=m.id) AS visible
 FROM messages m LEFT JOIN revisions r ON r.chat_jid=m.chat_jid AND r.id=m.id
 LEFT JOIN lifetime l ON l.chat_jid=m.chat_jid AND l.id=m.id WHERE m.chat_jid=? AND m.id=?`, chat, id)
	if err != nil {
		return nil, err
	}
	if len(state) == 0 {
		var changed int64
		if err := tx.QueryRowContext(ctx, "SELECT changed_ms FROM revisions WHERE chat_jid=? AND id=? AND removed=1", chat, id).Scan(&changed); err == nil {
			return object{"chat_jid": chat, "id": id, "visible": false, "removed": true, "changed_ms": changed}, nil
		}
		return nil, invalid("message not found")
	}
	result := state[0]
	linked, err := d.linked(chat)
	if err != nil {
		return nil, err
	}
	receipts, err := d.rows(`SELECT DISTINCT kind,actor,occurred_ms FROM changes WHERE chat_jid IN (?,?) AND message_id=? AND kind LIKE 'receipt.%' ORDER BY occurred_ms`, chat, linked, id)
	if err != nil {
		return nil, err
	}
	result["receipts"] = receipts
	result["coverage"] = "observed receipts only; missing means unknown"
	if result["visible"] == int64(1) {
		attrs, err := d.rows("SELECT name,value,changed_ms FROM attributes WHERE chat_jid=? AND id=? ORDER BY changed_ms", chat, id)
		if err != nil {
			return nil, err
		}
		for _, attr := range attrs {
			var v any
			if err = json.Unmarshal([]byte(attr["value"].(string)), &v); err != nil {
				return nil, err
			}
			attr["value"] = v
		}
		result["attributes"] = attrs
	}
	return result, nil
}
