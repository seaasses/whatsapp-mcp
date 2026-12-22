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
	Cursor        string
	ExactChat     bool   `json:"exact_chat"`
	WithStatus    bool   `json:"with_status"`
	Linked        string `json:"-"`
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
	links        map[string]string
	linkedChat   string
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
	if q.Chat != "" && !q.ExactChat && op == "list_messages" {
		q.Linked = d.linkedChat
	}
	if q.JID != "" {
		linked, err := d.linked(q.JID)
		if err != nil {
			return nil, err
		}
		q.Linked = linked
	}
	switch op {
	case "list_messages", "get_message_context", "get_last_interaction":
		return d.history(op, q)
	case "search_contacts":
		return d.rows(`WITH candidates AS (
 SELECT jid,name,phone_number,linked_jid,nickname,full_name,profile,business,
 row_number() OVER (PARTITION BY coalesce(phone_number,jid) ORDER BY julianday(last_message_time) DESC,jid) AS choice
 FROM directory WHERE (jid LIKE '%@s.whatsapp.net' OR jid LIKE '%@lid') AND
 (instr(fold(name),?)>0 OR instr(fold(coalesce(full_name,'')),?)>0 OR instr(fold(coalesce(profile,'')),?)>0 OR instr(fold(coalesce(business,'')),?)>0 OR instr(jid,?)>0 OR (?!='' AND instr(phone_number,?)>0)))
 SELECT jid,name,phone_number,linked_jid,nickname,full_name,profile,business FROM candidates WHERE choice=1 ORDER BY name,jid LIMIT 50`, fold(q.Query), fold(q.Query), fold(q.Query), fold(q.Query), q.Query, phoneDigits(q.Query), phoneDigits(q.Query))
	}
	base := `SELECT c.jid,c.name,c.linked_jid,c.phone_number,c.nickname,replace(c.last_message_time,' ','T') AS last_message_time,`
	if q.Last {
		base += `m.content AS last_message,m.sender AS last_sender,cast(m.is_from_me AS integer) AS last_is_from_me
 FROM directory c LEFT JOIN messages m ON m.rowid=(SELECT rowid FROM messages WHERE chat_jid=c.jid ORDER BY julianday(timestamp) DESC,id DESC LIMIT 1) `
	} else {
		base += `NULL AS last_message,NULL AS last_sender,NULL AS last_is_from_me FROM directory c `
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
		number := phoneDigits(q.Sender)
		if number == "" {
			return nil, invalid("Expected a complete phone number")
		}
		return first(d.rows(base+"WHERE c.phone_number=? ORDER BY julianday(c.last_message_time) DESC,c.jid LIMIT 1", number))
	case "get_contact_chats":
		if q.JID == "" {
			return nil, invalid("Missing jid")
		}
		base += `WHERE c.jid IN (?,?) OR EXISTS (SELECT 1 FROM messages x WHERE x.chat_jid=c.jid AND x.sender IN (?,?,?,?)) `
		args = []any{q.JID, q.Linked, q.JID, strings.Split(q.JID, "@")[0], q.Linked, strings.Split(q.Linked, "@")[0]}
	case "list_chats":
		if q.Query != "" {
			base += "WHERE instr(fold(coalesce(c.name,'')),?)>0 OR instr(c.jid,?)>0 OR instr(fold(coalesce(c.full_name,'')),?)>0 OR instr(fold(coalesce(c.profile,'')),?)>0 "
			args = []any{fold(q.Query), q.Query, fold(q.Query), fold(q.Query)}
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
