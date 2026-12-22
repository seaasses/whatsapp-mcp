package main

import (
	"cmp"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"time"
)

var notes = []string{"Local synced history only; missing messages and metadata do not imply absence in WhatsApp.", "not_captured means reply/mention/forwarding metadata was not captured; null is unknown.", "reply_to is an explicit WhatsApp quote, never inferred from proximity. quoted is the snapshot at reply time; message is the stored parent.", "Only observed changes are available. Use get_message_info for receipts, poll votes and structured content.", "Listing messages reuses saved audio transcripts in media.transcription. Message content may be the caption or a type placeholder.", "Chronological order uses message timestamps; equal timestamps use IDs for deterministic ordering, not proven send order."}

const projection = `SELECT m.id,m.chat_jid,m.sender,coalesce(m.content,'') AS content,replace(m.timestamp,' ','T') AS timestamp,
julianday(m.timestamp) AS stamp,m.is_from_me,m.edited_ms,m.expires_at,EXISTS(SELECT 1 FROM attributes a WHERE a.chat_jid=m.chat_jid AND a.id=m.id AND a.name='star' AND a.value='true') AS starred,nullif(m.media_type,'') AS media_type,m.filename,m.file_length,m.file_sha256 FROM visible_messages m `
const newest = " ORDER BY stamp DESC,m.chat_jid DESC,m.id DESC "

// Prefer the LID copy when linked histories contain the same event. The
// predicate runs before pagination, preserving independent IDs in other chats.
const uniqueEvent = ` AND (m.chat_jid NOT LIKE '%@s.whatsapp.net' OR NOT EXISTS (
 SELECT 1 FROM contact_names x JOIN visible_messages copy ON copy.chat_jid=x.jid AND copy.id=m.id
 WHERE x.other_jid=m.chat_jid AND x.jid LIKE '%@lid' AND copy.is_from_me=m.is_from_me)) `

type messageKey struct{ chat, id string }

func key(m object) messageKey { return messageKey{m["chat_jid"].(string), m["id"].(string)} }

func (d *reader) history(op string, q readRequest) (any, error) {
	d.names = map[string]string{}
	d.links = map[string]string{}
	d.users = map[string]string{}
	names, err := d.rows("SELECT jid,name,linked_jid FROM directory WHERE name IS NOT NULL AND name!=''")
	if err != nil {
		return nil, err
	}
	for _, n := range names {
		jid, name := n["jid"].(string), n["name"].(string)
		d.names[jid] = name
		if link, ok := n["linked_jid"].(string); ok && !q.ExactChat {
			d.links[jid] = link
			d.links[link] = jid
		}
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
		rows, err := d.rows(projection+"WHERE (m.chat_jid IN (?,?) OR m.sender IN (?,?,?,?))"+uniqueEvent+newest+"LIMIT 1", q.JID, q.Linked, q.JID, strings.Split(q.JID, "@")[0], q.Linked, strings.Split(q.Linked, "@")[0])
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
	m["starred"] = m["starred"] == int64(1)
	m["sender_name"] = d.sender(m["sender"], m["is_from_me"])
	delete(m, "stamp")
	delete(m, "filename")
	delete(m, "file_length")
	delete(m, "file_sha256")
}

// Pass keys in one JSON parameter to avoid SQLite's variable limit on
// large pages. Keep the same snapshot for parents outside the page.
func (d *reader) enrich(items []object) error {
	if len(items) == 0 {
		return nil
	}
	keys := make([][2]string, 0, len(items))
	seen := map[messageKey]bool{}
	for _, item := range items {
		k := key(item)
		if !seen[k] {
			keys = append(keys, [2]string{k.chat, k.id})
			seen[k] = true
		}
	}
	raw, err := json.Marshal(keys)
	if err != nil {
		return err
	}
	const wanted = `WITH wanted(chat,id) AS (SELECT json_extract(value,'$[0]'),json_extract(value,'$[1]') FROM json_each(?)) `
	metaRows, err := d.rows(wanted+`SELECT x.chat_jid,x.id,x.metadata_json FROM wanted w CROSS JOIN message_metadata x ON x.chat_jid=w.chat AND x.id=w.id`, string(raw))
	if err != nil {
		return err
	}
	metadata := map[messageKey]string{}
	for _, row := range metaRows {
		metadata[key(row)] = row["metadata_json"].(string)
	}
	parents, err := d.rows(wanted+projection+` WHERE (m.chat_jid,m.id) IN
 (SELECT x.reply_to_chat_jid,x.reply_to_id FROM wanted w CROSS JOIN message_metadata x ON x.chat_jid=w.chat AND x.id=w.id WHERE x.reply_to_id!='')`, string(raw))
	if err != nil {
		return err
	}
	previews := map[messageKey]object{}
	for _, parent := range parents {
		d.preview(parent)
		previews[key(parent)] = parent
	}
	reactionRows, err := d.rows(wanted+`SELECT x.chat_jid,x.message_id AS id,x.sender,x.is_from_me,x.emoji,x.timestamp_ms FROM wanted w CROSS JOIN message_reactions x ON x.chat_jid=w.chat AND x.message_id=w.id WHERE x.emoji!='' ORDER BY x.timestamp_ms,x.sender`, string(raw))
	if err != nil {
		return err
	}
	byMessage := map[messageKey][]object{}
	for _, r := range reactionRows {
		k := key(r)
		delete(r, "chat_jid")
		delete(r, "id")
		byMessage[k] = append(byMessage[k], r)
	}
	transcripts := map[string]transcript{}
	selection := currentTranscriptKey("")
	rows, err := d.tx.QueryContext(d.ctx, wanted+`SELECT sha256,id,transcription,model,backend,device FROM audio_transcripts WHERE language=? AND model_selection=? AND version=? AND sha256 IN (
 SELECT lower(hex(m.file_sha256)) FROM wanted w CROSS JOIN visible_messages m ON m.id=w.id AND m.chat_jid=w.chat WHERE m.file_sha256 IS NOT NULL)`, string(raw), selection.language, selection.selection, transcriptVersion)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var digest string
		var t transcript
		if err := rows.Scan(&digest, &t.ID, &t.Text, &t.Model, &t.Backend, &t.Device); err != nil {
			return err
		}
		transcripts[digest] = t
	}
	if err := rows.Err(); err != nil {
		return err
	}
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
					if t, ok := transcripts[sha]; ok {
						t.attach(media, true)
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
		if entry, ok := metadata[k]; ok {
			var data MessageMetadata
			if err := json.Unmarshal([]byte(entry), &data); err != nil {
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
				if parent, ok := previews[messageKey{ref.ChatJID, ref.ID}]; ok {
					reply["message"] = parent
					reply["resolution"] = "stored"
				} else if ref.Quoted != nil {
					var hidden bool
					err := d.tx.QueryRowContext(d.ctx, `SELECT EXISTS(SELECT 1 FROM messages WHERE chat_jid=? AND id=?) OR EXISTS(SELECT 1 FROM revisions WHERE chat_jid=? AND id=? AND removed)`, ref.ChatJID, ref.ID, ref.ChatJID, ref.ID).Scan(&hidden)
					if err != nil {
						return err
					}
					if hidden {
						delete(reply, "quoted")
						reply["resolution"] = "unavailable"
					} else {
						reply["resolution"] = "quoted_only"
					}
				} else {
					reply["resolution"] = "missing"
				}
			}
		}
		reactions := []object{}
		for _, reaction := range byMessage[k] {
			r := maps.Clone(reaction)
			reactions = append(reactions, r)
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
	chat := m["chat_jid"].(string)
	predicate := "m.chat_jid=?"
	args := []any{chat}
	if other := d.links[chat]; other != "" {
		predicate = "m.chat_jid IN (?,?) AND m.id!=?" + uniqueEvent
		args = append(args, other, m["id"])
	}
	args = append(args, m["stamp"], m["id"], n)
	rows, err := d.rows(projection+"WHERE "+predicate+" AND (julianday(m.timestamp),m.id) "+op+" (?,?) ORDER BY stamp "+order+",m.id "+order+" LIMIT ?", args...)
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
	lookup := "WHERE m.id=? AND m.chat_jid=?"
	args := []any{q.ID, q.Chat}
	if q.Chat == "" {
		lookup = "WHERE m.id=?"
		args = []any{q.ID}
		if !q.ExactChat {
			lookup += uniqueEvent
		}
	}
	rows, err := d.rows(projection+lookup+" LIMIT 2", args...)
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
	d.linkedChat = d.links[key(target).chat]
	query := projection + `JOIN message_metadata x ON m.id=x.id AND m.chat_jid=x.chat_jid
 WHERE x.reply_to_id=? AND x.reply_to_chat_jid IN (?,?)`
	if d.linkedChat != "" {
		query += uniqueEvent
	}
	replies, err := d.rows(query+" ORDER BY stamp,m.chat_jid,m.id LIMIT ?", q.ID, target["chat_jid"], d.linkedChat, q.Replies+1)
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
	if !q.ExactChat {
		sql += uniqueEvent
	}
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
		if q.Linked == "" {
			sql += " AND m.chat_jid=?"
			args = append(args, q.Chat)
		} else {
			sql += " AND m.chat_jid IN (?,?)"
			args = append(args, q.Chat, q.Linked)
		}
	}
	if q.Sender != "" {
		sender := q.Sender
		if !strings.Contains(sender, "@") {
			sender = phoneDigits(sender) + "@s.whatsapp.net"
		}
		linked, err := d.linked(sender)
		if err != nil {
			return nil, err
		}
		sql += " AND m.sender IN (?,?,?,?)"
		args = append(args, sender, linked, strings.Split(sender, "@")[0], strings.Split(linked, "@")[0])
	}
	switch q.Filter {
	case "mentions", "replies":
		expr, values := selfFilter(q.Filter, q.Self)
		sql += " AND " + expr
		args = append(args, values...)
	case "media":
		sql += " AND m.media_type!=''"
	case "reactions":
		sql += " AND EXISTS(SELECT 1 FROM message_reactions r WHERE r.chat_jid=m.chat_jid AND r.message_id=m.id AND r.emoji!='')"
	case "status":
		sql += " AND m.chat_jid='status@broadcast'"
	case "", "all":
	default:
		return nil, invalid("invalid message filter")
	}
	if q.Starred != nil {
		sql += " AND starred=?"
		args = append(args, *q.Starred)
	}
	if q.Label != "" {
		sql += " AND EXISTS(SELECT 1 FROM attributes a WHERE a.chat_jid=m.chat_jid AND a.id=m.id AND a.name=? AND a.value='true')"
		args = append(args, "label:"+q.Label)
	}
	if q.HasLink {
		sql += " AND (instr(lower(m.content),'https://')>0 OR instr(lower(m.content),'http://')>0)"
	}
	if q.Filename != "" {
		sql += " AND instr(fold(coalesce(m.filename,'')),?)>0"
		args = append(args, fold(q.Filename))
	}
	if q.Mention != "" {
		sql += ` AND EXISTS(SELECT 1 FROM message_metadata x,json_each(x.metadata_json,'$.mentions') a WHERE x.chat_jid=m.chat_jid AND x.id=m.id AND a.value=?)`
		args = append(args, q.Mention)
	}
	if q.Kind != "" {
		sql += ` AND EXISTS(SELECT 1 FROM message_metadata x WHERE x.chat_jid=m.chat_jid AND x.id=m.id AND json_extract(x.metadata_json,'$.message_type')=?)`
		args = append(args, q.Kind)
	}
	if q.ReplyID != "" {
		sql += " AND EXISTS(SELECT 1 FROM message_metadata x WHERE x.chat_jid=m.chat_jid AND x.id=m.id AND x.reply_to_id=?)"
		args = append(args, q.ReplyID)
	}
	if q.Query != "" {
		key := currentTranscriptKey("")
		sql += ` AND (instr(fold(coalesce(m.content,'')),?)>0 OR (m.file_sha256 IS NOT NULL AND EXISTS (
        SELECT 1 FROM audio_transcripts t WHERE t.sha256=lower(hex(m.file_sha256)) AND t.language=? AND t.model_selection=? AND t.version=? AND instr(fold(t.transcription),?)>0)))`
		args = append(args, fold(q.Query), key.language, key.selection, transcriptVersion, fold(q.Query))
	}
	if q.MediaType != nil {
		sql += " AND m.media_type=?"
		args = append(args, *q.MediaType)
	}
	if q.IsFromMe != nil {
		sql += " AND m.is_from_me=?"
		args = append(args, *q.IsFromMe)
	}
	type cursor struct {
		Stamp    float64
		Chat, ID string
	}
	if q.Cursor != "" {
		var c cursor
		raw, err := base64.RawURLEncoding.DecodeString(q.Cursor)
		if err != nil || json.Unmarshal(raw, &c) != nil || c.Chat == "" || c.ID == "" || q.Page != 0 {
			return nil, invalid("invalid cursor or cursor combined with page")
		}
		sql += " AND (julianday(m.timestamp),m.chat_jid,m.id)<(?,?,?)"
		args = append(args, c.Stamp, c.Chat, c.ID)
	}
	offset := int64(q.Page) * int64(q.Limit)
	matches, err := d.rows(sql+newest+"LIMIT ? OFFSET ?", append(args, q.Limit+1, offset)...)
	if err != nil {
		return nil, err
	}
	more := len(matches) > q.Limit
	var next, nextCursor any
	if more {
		matches = matches[:q.Limit]
		if q.Cursor == "" {
			next = q.Page + 1
		}
		last := matches[len(matches)-1]
		raw, _ := json.Marshal(cursor{last["stamp"].(float64), key(last).chat, key(last).id})
		nextCursor = base64.RawURLEncoding.EncodeToString(raw)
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
			if len(items) >= 500 && (q.Left > 0 || q.Right > 0) {
				truncated = true
				break
			}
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
	return object{"messages": items, "notes": notes, "order": "chronological", "selection": "newest_matches_first_paginated", "page": q.Page, "limit": q.Limit, "has_more": more, "next_page": next, "next_cursor": nextCursor, "matched_count": len(matches), "returned_count": len(items), "context_truncated": truncated}, nil
}
