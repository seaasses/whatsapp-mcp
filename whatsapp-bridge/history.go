package main

import (
	"cmp"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
)

var notes = []string{"Local synced history only; missing messages and metadata do not imply absence in WhatsApp.", "not_captured means reply/mention/forwarding metadata was not captured; null is unknown.", "reply_to is an explicit WhatsApp quote, never inferred from proximity. quoted is the snapshot at reply time; message is the stored parent.", "Reactions include only observed updates. Read receipts, delivery status, edits and deletions are not tracked.", "Listing messages reuses saved audio transcripts in media.transcription. Message content may be the caption or a type placeholder.", "Chronological order uses message timestamps; equal timestamps use IDs for deterministic ordering, not proven send order."}

const projection = `SELECT m.id,m.chat_jid,m.sender,coalesce(m.content,'') AS content,replace(m.timestamp,' ','T') AS timestamp,
julianday(m.timestamp) AS stamp,m.is_from_me,nullif(m.media_type,'') AS media_type,m.filename,m.file_length,m.file_sha256 FROM messages m `
const newest = " ORDER BY stamp DESC,m.chat_jid DESC,m.id DESC "

type messageKey struct{ chat, id string }

func key(m object) messageKey { return messageKey{m["chat_jid"].(string), m["id"].(string)} }

func (d *reader) history(op string, q readRequest) (any, error) {
	d.names = map[string]string{}
	d.users = map[string]string{}
	names, err := d.rows("SELECT jid,name FROM chats WHERE name IS NOT NULL AND name!=''")
	if err != nil {
		return nil, err
	}
	for _, n := range names {
		jid, name := n["jid"].(string), n["name"].(string)
		d.names[jid] = name
		if !strings.HasSuffix(jid, "@g.us") {
			user := strings.Split(jid, "@")[0]
			if old, ok := d.users[user]; ok && old != name {
				d.users[user] = ""
			} else {
				d.users[user] = name
			}
		}
	}
	switch op {
	case "get_last_interaction":
		if q.JID == "" {
			return nil, invalid("Missing jid")
		}
		rows, err := d.rows(projection+"WHERE m.chat_jid=? OR m.sender IN (?,?)"+newest+"LIMIT 1", q.JID, q.JID, strings.Split(q.JID, "@")[0])
		if err != nil || len(rows) == 0 {
			return nil, err
		}
		return rows[0], d.enrich(rows)
	case "get_message_context":
		return d.context(q)
	}
	return d.list(q)
}

func (d *reader) sender(sender, me any) any {
	if me == true {
		return "Me"
	}
	jid, _ := sender.(string)
	if name := d.names[jid]; name != "" {
		return name
	}
	if name := d.users[strings.Split(jid, "@")[0]]; name != "" {
		return name
	}
	return nil
}
func (d *reader) preview(m object) {
	m["sender_name"] = d.sender(m["sender"], m["is_from_me"])
	delete(m, "stamp")
	delete(m, "filename")
	delete(m, "file_length")
	delete(m, "file_sha256")
}
func (d *reader) enrich(items []object) error {
	for _, m := range items {
		k := key(m)
		if kind, ok := m["media_type"].(string); ok {
			filename, _ := m["filename"].(string)
			digest, _ := m["file_sha256"].([]byte)
			if cacheName := mediaCacheName(kind, filename, digest); kind != "document" && cacheName != "" {
				filename = cacheName
			}
			media := object{"type": kind, "filename": filename, "file_size_bytes": m["file_length"], "content_available": false, "download_with": object{"message_id": k.id, "chat_jid": k.chat}}
			m["media"] = media
			if len(digest) == sha256.Size {
				sha := hex.EncodeToString(digest)
				media["sha256"] = sha
				if isAudioMedia(kind, filename) {
					t, err := currentTranscriptKey(sha).lookup(d.ctx, d.tx)
					if err == nil {
						t.attach(media, true)
					} else if !errors.Is(err, sql.ErrNoRows) {
						return err
					}
				}
			}
		}
		d.preview(m)
		m["chat_name"] = nil
		if name, ok := d.names[k.chat]; ok {
			m["chat_name"] = name
		}
		m["is_group"] = strings.HasSuffix(k.chat, "@g.us")
		m["metadata_status"] = "not_captured"
		m["message_type"] = m["media_type"]
		if m["message_type"] == nil {
			m["message_type"] = "unknown"
		}
		m["reply_to"], m["mentions"], m["is_forwarded"] = nil, nil, nil
		meta, err := d.rows("SELECT metadata_json FROM message_metadata WHERE chat_jid=? AND id=?", k.chat, k.id)
		if err != nil {
			return err
		}
		if len(meta) > 0 {
			var data MessageMetadata
			if err := json.Unmarshal([]byte(meta[0]["metadata_json"].(string)), &data); err != nil {
				return err
			}
			raw, err := json.Marshal(data)
			if err != nil {
				return err
			}
			if err := json.Unmarshal(raw, &m); err != nil {
				return err
			}
			m["metadata_status"] = "captured"
			if ref := data.ReplyTo; ref != nil {
				reply := m["reply_to"].(map[string]any)
				reply["sender_name"] = d.sender(ref.Sender, false)
				parent, err := d.rows(projection+"WHERE m.chat_jid=? AND m.id=?", ref.ChatJID, ref.ID)
				if err != nil {
					return err
				}
				if len(parent) > 0 {
					d.preview(parent[0])
					reply["message"] = parent[0]
					reply["resolution"] = "stored"
				} else if ref.Quoted != nil {
					reply["resolution"] = "quoted_only"
				} else {
					reply["resolution"] = "missing"
				}
			}
		}
		reactions, err := d.rows(`SELECT sender,is_from_me,emoji,timestamp_ms FROM message_reactions WHERE chat_jid=? AND message_id=? AND emoji!='' ORDER BY timestamp_ms,sender`, k.chat, k.id)
		if err != nil {
			return err
		}
		for _, r := range reactions {
			r["sender_name"] = d.sender(r["sender"], r["is_from_me"])
			t := time.UnixMilli(r["timestamp_ms"].(int64)).UTC()
			layout := "2006-01-02T15:04:05"
			if t.Nanosecond() != 0 {
				layout += ".000000"
			}
			r["timestamp"] = t.Format(layout) + "+00:00"
			delete(r, "timestamp_ms")
		}
		m["reactions"] = reactions
	}
	return nil
}

func (d *reader) neighbors(m object, n int, previous bool) ([]object, error) {
	if n == 0 {
		return []object{}, nil
	}
	op, order := ">", "ASC"
	if previous {
		op, order = "<", "DESC"
	}
	rows, err := d.rows(projection+"WHERE m.chat_jid=? AND (julianday(m.timestamp),m.id) "+op+" (?,?) ORDER BY stamp "+order+",m.id "+order+" LIMIT ?", m["chat_jid"], m["stamp"], m["id"], n)
	if previous {
		slices.Reverse(rows)
	}
	return rows, err
}

func (d *reader) context(q readRequest) (any, error) {
	left, right := 5, 5
	if len(q.Before) > 0 && json.Unmarshal(q.Before, &left) != nil || len(q.After) > 0 && json.Unmarshal(q.After, &right) != nil || left < 0 || left > 50 || right < 0 || right > 50 || q.Replies < 0 || q.Replies > 100 {
		return nil, invalid("Invalid context bounds")
	}
	rows, err := d.rows(projection+"WHERE m.id=? AND (?='' OR m.chat_jid=?) LIMIT 2", q.ID, q.Chat, q.Chat)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, invalid("Message not found in local history")
	}
	if len(rows) > 1 {
		return nil, invalid("Message ID is ambiguous; provide chat_jid")
	}
	target := rows[0]
	prev, err := d.neighbors(target, left, true)
	if err != nil {
		return nil, err
	}
	next, err := d.neighbors(target, right, false)
	if err != nil {
		return nil, err
	}
	replies, err := d.rows(projection+`JOIN message_metadata x ON m.id=x.id AND m.chat_jid=x.chat_jid
 WHERE x.reply_to_id=? AND x.reply_to_chat_jid=? ORDER BY stamp,m.chat_jid,m.id LIMIT ?`, q.ID, target["chat_jid"], q.Replies+1)
	if err != nil {
		return nil, err
	}
	more := len(replies) > q.Replies
	if more {
		replies = replies[:q.Replies]
	}
	if err := d.enrich(slices.Concat(rows, prev, next, replies)); err != nil {
		return nil, err
	}
	return object{"message": target, "before": prev, "after": next, "replies": replies, "has_more_replies": more, "notes": notes}, nil
}

func (d *reader) list(q readRequest) (any, error) {
	if q.Left < 0 || q.Left > 20 || q.Right < 0 || q.Right > 20 {
		return nil, invalid("Invalid context bounds")
	}
	sql := projection + "WHERE 1=1"
	args := []any{}
	for _, bound := range []struct {
		raw json.RawMessage
		op  string
	}{{q.After, ">"}, {q.Before, "<"}} {
		if len(bound.raw) == 0 {
			continue
		}
		var s string
		if json.Unmarshal(bound.raw, &s) != nil {
			return nil, invalid("Invalid date")
		}
		if s != "" {
			if _, err := time.Parse(time.RFC3339, strings.Replace(s, " ", "T", 1)); err != nil {
				return nil, invalid("Expected ISO-8601 with timezone")
			}
			sql += " AND julianday(m.timestamp) " + bound.op + " julianday(?)"
			args = append(args, s)
		}
	}
	if q.Chat != "" {
		sql += " AND m.chat_jid=?"
		args = append(args, q.Chat)
	}
	if q.Sender != "" {
		sql += " AND substr(m.sender,1,instr(m.sender||'@','@')-1)=?"
		args = append(args, strings.Split(q.Sender, "@")[0])
	}
	if q.Query != "" {
		sql += " AND instr(lower(m.content),lower(?))>0"
		args = append(args, q.Query)
	}
	if q.MediaType != nil {
		sql += " AND m.media_type=?"
		args = append(args, *q.MediaType)
	}
	if q.IsFromMe != nil {
		sql += " AND m.is_from_me=?"
		args = append(args, *q.IsFromMe)
	}
	offset := int64(q.Page) * int64(q.Limit)
	matches, err := d.rows(sql+newest+"LIMIT ? OFFSET ?", append(args, q.Limit+1, offset)...)
	if err != nil {
		return nil, err
	}
	more := len(matches) > q.Limit
	var next any
	if more {
		matches = matches[:q.Limit]
		next = q.Page + 1
	}
	items := slices.Clone(matches)
	seen := map[messageKey]bool{}
	for _, m := range matches {
		seen[key(m)] = true
		m["is_match"] = true
	}
	truncated := false
	if q.Context {
		for _, m := range matches {
			for i, n := range []int{q.Left, q.Right} {
				rows, err := d.neighbors(m, n, i == 0)
				if err != nil {
					return nil, err
				}
				for _, r := range rows {
					if seen[key(r)] {
						continue
					}
					if len(items) >= 500 {
						truncated = true
						continue
					}
					seen[key(r)] = true
					r["is_match"] = false
					items = append(items, r)
				}
			}
		}
	}
	slices.SortFunc(items, func(a, b object) int {
		return cmp.Or(cmp.Compare(a["stamp"].(float64), b["stamp"].(float64)), cmp.Compare(key(a).chat, key(b).chat), cmp.Compare(key(a).id, key(b).id))
	})
	if err := d.enrich(items); err != nil {
		return nil, err
	}
	return object{"messages": items, "notes": notes, "order": "chronological", "selection": "newest_matches_first_paginated", "page": q.Page, "limit": q.Limit, "has_more": more, "next_page": next, "matched_count": len(matches), "returned_count": len(items), "context_truncated": truncated}, nil
}
