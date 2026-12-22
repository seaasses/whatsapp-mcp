package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
)

type object = map[string]any
type invalid string

func (i invalid) Error() string { return string(i) }

type readRequest struct {
	Query         string
	JID           string
	Chat          string  `json:"chat_jid"`
	Sender        string  `json:"sender_phone_number"`
	MediaType     *string `json:"media_type"`
	IsFromMe      *bool   `json:"is_from_me"`
	ID            string  `json:"message_id"`
	Sort          string  `json:"sort_by"`
	Last          bool    `json:"include_last_message"`
	Context       bool    `json:"include_context"`
	Limit, Page   int
	Before, After json.RawMessage
	Left          int `json:"context_before"`
	Right         int `json:"context_after"`
	Replies       int `json:"replies_limit"`
}

type reader struct {
	ctx          context.Context
	tx           *sql.Tx
	names, users map[string]string
}

// Only explicit projections are used. Media credentials stay in SQLite.
func (d *reader) rows(query string, args ...any) ([]object, error) {
	rows, err := d.tx.QueryContext(d.ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	out := []object{}
	vals := make([]any, len(cols))
	ptr := make([]any, len(cols))
	for i := range vals {
		ptr[i] = &vals[i]
	}
	for rows.Next() {
		if err := rows.Scan(ptr...); err != nil {
			return nil, err
		}
		item := object{}
		for i, k := range cols {
			item[k] = vals[i]
		}
		out = append(out, item)
	}
	return out, rows.Err()
}
func first(rows []object, err error) (any, error) {
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return rows[0], nil
}

func (d *reader) read(op string, q readRequest) (any, error) {
	maxLimit := 100
	if op == "list_messages" {
		maxLimit = 10_000
	}
	if q.Limit < 1 || q.Limit > maxLimit || q.Page < 0 || q.Page > 1000000 {
		return nil, invalid("Invalid limit or page")
	}
	switch op {
	case "list_messages", "get_message_context", "get_last_interaction":
		return d.history(op, q)
	case "search_contacts":
		pattern := "%" + q.Query + "%"
		return d.rows(`SELECT jid,name,substr(jid,1,instr(jid||'@','@')-1) AS phone_number FROM chats
 WHERE (name LIKE ? OR jid LIKE ?) AND jid NOT LIKE '%@g.us' ORDER BY name,jid LIMIT 50`, pattern, pattern)
	}
	base := `SELECT c.jid,c.name,replace(c.last_message_time,' ','T') AS last_message_time,`
	if q.Last {
		base += `m.content AS last_message,m.sender AS last_sender,cast(m.is_from_me AS integer) AS last_is_from_me
 FROM chats c LEFT JOIN messages m ON m.rowid=(SELECT rowid FROM messages WHERE chat_jid=c.jid AND timestamp=c.last_message_time ORDER BY id DESC LIMIT 1) `
	} else {
		base += `NULL AS last_message,NULL AS last_sender,NULL AS last_is_from_me FROM chats c `
	}
	args := []any{}
	switch op {
	case "get_chat":
		if q.Chat == "" {
			return nil, invalid("Missing chat_jid")
		}
		return first(d.rows(base+"WHERE c.jid=?", q.Chat))
	case "get_direct_chat_by_contact":
		if q.Sender == "" {
			return nil, invalid("Missing sender_phone_number")
		}
		return first(d.rows(base+"WHERE c.jid LIKE ? AND c.jid NOT LIKE '%@g.us' LIMIT 1", "%"+q.Sender+"%"))
	case "get_contact_chats":
		if q.JID == "" {
			return nil, invalid("Missing jid")
		}
		base += `WHERE c.jid=? OR EXISTS (SELECT 1 FROM messages x WHERE x.chat_jid=c.jid AND x.sender IN (?,?)) `
		args = []any{q.JID, q.JID, strings.Split(q.JID, "@")[0]}
	case "list_chats":
		if q.Query != "" {
			base += "WHERE c.name LIKE ? OR c.jid LIKE ? "
			pattern := "%" + q.Query + "%"
			args = []any{pattern, pattern}
		}
	}
	order := "c.last_message_time DESC"
	if q.Sort == "name" {
		order = "c.name"
	} else if q.Sort != "" && q.Sort != "last_active" {
		return nil, invalid("Invalid sort_by")
	}
	return d.rows(base+"ORDER BY "+order+",c.jid LIMIT ? OFFSET ?", append(args, q.Limit, q.Page*q.Limit)...)
}
